package plugins

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	v1 "github.com/open-dingtalk/ipaas-agent/pkg/plugins/v1"
	"github.com/spf13/viper"
)

// 假驱动：只在测试里使用的 database/sql 驱动。
//
// "结果集读到一半超时"和"某一行扫描失败"在真实数据库上没法稳定复现（要么要造几十秒的慢查询，
// 要么依赖特定表结构），而这两条路径恰恰是静默丢数据的来源，所以用假驱动把它们固定下来。
// 通过 sql_executor.go 里的 sqlOpen / sqlOpenDB 两个测试缝接入，四个插件走的仍是各自真实的取数循环。

type fakeColumn struct {
	name string
	// dbType 对应 ColumnType.DatabaseTypeName()，MSSQL 插件按它选扫描目标类型
	dbType string
	// scanType 对应 ColumnType.ScanType()，PG / Oracle 插件按它选扫描目标类型
	scanType reflect.Type
}

type fakeConnector struct {
	columns []fakeColumn
	rows    [][]driver.Value
	// rowDelay 是每取一行前的等待时间，用来模拟大结果集慢慢流出
	rowDelay time.Duration
}

func (c *fakeConnector) Connect(context.Context) (driver.Conn, error) { return &fakeConn{c: c}, nil }
func (c *fakeConnector) Driver() driver.Driver                        { return fakeDriver{} }

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("fake driver: 只支持通过 connector 打开")
}

type fakeConn struct{ c *fakeConnector }

func (*fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("fake driver: 不支持")
}
func (*fakeConn) Close() error              { return nil }
func (*fakeConn) Begin() (driver.Tx, error) { return nil, errors.New("fake driver: 不支持") }

func (fc *fakeConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &fakeRows{c: fc.c}, nil
}

type fakeRows struct {
	c    *fakeConnector
	next int
}

func (r *fakeRows) Columns() []string {
	names := make([]string, len(r.c.columns))
	for i, col := range r.c.columns {
		names[i] = col.name
	}
	return names
}

func (r *fakeRows) Close() error { return nil }

// Next 故意不看 ctx：真实驱动读的往往是已经缓冲好的数据，期限到了自己并不报错，
// 而是由 database/sql 在后台把结果集关掉——此时 rows.Next() 只是安静地返回 false，
// 错误只存在于 rows.Err() 里。这正是"半截结果当成功返回"那条路径。
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.next >= len(r.c.rows) {
		return io.EOF
	}
	if r.c.rowDelay > 0 {
		time.Sleep(r.c.rowDelay)
	}
	copy(dest, r.c.rows[r.next])
	r.next++
	return nil
}

func (r *fakeRows) ColumnTypeScanType(i int) reflect.Type { return r.c.columns[i].scanType }

func (r *fakeRows) ColumnTypeDatabaseTypeName(i int) string { return r.c.columns[i].dbType }

// useFakeDB 让随后所有插件的 GetConnection 都拿到假驱动的连接，用例结束时恢复。
func useFakeDB(t *testing.T, c *fakeConnector) {
	t.Helper()
	prevOpen, prevOpenDB := sqlOpen, sqlOpenDB
	sqlOpen = func(string, string) (*sql.DB, error) { return sql.OpenDB(c), nil }
	sqlOpenDB = func(driver.Connector) *sql.DB { return sql.OpenDB(c) }
	t.Cleanup(func() { sqlOpen, sqlOpenDB = prevOpen, prevOpenDB })
}

func fakeIntRows(n int) [][]driver.Value {
	rows := make([][]driver.Value, n)
	for i := range rows {
		rows[i] = []driver.Value{int64(i + 1)}
	}
	return rows
}

type fakeExecutorCase struct {
	name string
	p    SQLExecutor
}

func fakeExecutorCases() []fakeExecutorCase {
	return []fakeExecutorCase{
		{"mysql", NewMySQLPlugin()},
		{"mssql", NewMSSQLPlugin()},
		{"pgsql", NewPGSQLPlugin()},
		{"oracledb", NewOracleDBPlugin()},
	}
}

func fakeBody() *Body {
	return &Body{
		Host: "db.internal.example", Port: 1433, User: "u", Password: "fake-password-marker",
		Database: "d", ServiceName: "svc", SQL: "SELECT id FROM t",
	}
}

var bigintColumn = []fakeColumn{{name: "id", dbType: "BIGINT", scanType: reflect.TypeOf(int64(0))}}

// 对照组：假驱动本身能把全部行读出来，后面几个用例的失败才能归因到超时 / 取消。
func TestFakeDBReturnsAllRowsWithinDeadline(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	captureDatabaseLogs(t)
	useFakeDB(t, &fakeConnector{columns: bigintColumn, rows: fakeIntRows(100)})

	for _, tc := range fakeExecutorCases() {
		t.Run(tc.name, func(t *testing.T) {
			qr := tc.p.DoSQLExecute(context.Background(), fakeBody())
			if qr == nil || qr.Message != "success" || len(qr.Result) != 100 || len(qr.Columns) != 1 {
				t.Fatalf("对照组应完整返回 100 行: %+v", qr)
			}
		})
	}
}

// 首行在 timeout.db_ms 内返回、但读完全部行超过期限：必须整体按失败返回，
// 带稳定错误码，且不能把已读到的那部分行当成结果交出去。
// 修复前这里返回的是 Message=success 加前几十行。
func TestQueryTimeoutMidIterationFailsWithoutPartialRows(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	captureDatabaseLogs(t)
	// 配置允许的最小值就是 1000 毫秒；200 行 × 20ms 约 4 秒，期限到时大约读了 50 行
	viper.Set("timeout.db_ms", 1000)
	useFakeDB(t, &fakeConnector{columns: bigintColumn, rows: fakeIntRows(200), rowDelay: 20 * time.Millisecond})

	for _, tc := range fakeExecutorCases() {
		t.Run(tc.name, func(t *testing.T) {
			// 四个插件并行跑，整组耗时约 1 秒。假驱动与配置在父用例里设置，父用例的清理在子用例全部结束后才执行。
			t.Parallel()
			start := time.Now()
			qr := tc.p.DoSQLExecute(context.Background(), fakeBody())
			elapsed := time.Since(start)
			if qr == nil {
				t.Fatal("超时必须返回结果对象")
			}
			if !strings.HasPrefix(qr.Message, v1.DBTimeoutCode+":") {
				t.Fatalf("超时应返回 %s，实际 Message=%q", v1.DBTimeoutCode, qr.Message)
			}
			if !strings.Contains(qr.Message, "timeout.db_ms") || !strings.Contains(qr.Message, "1000") {
				t.Fatalf("超时文案应指明配置项与当前值，实际 %q", qr.Message)
			}
			if qr.Result != nil || qr.Columns != nil {
				t.Fatalf("超时不得返回部分结果，实际返回了 %d 行", len(qr.Result))
			}
			if elapsed > 3*time.Second {
				t.Fatalf("期限到了应立即返回，实际耗时 %s（说明一直读到了结果集末尾）", elapsed)
			}
		})
	}
}

// 回调的 ctx 被上游取消时，查询要跟着结束并返回"已取消"，而不是继续跑到 timeout.db_ms。
// 此前查询的父 ctx 是 context.Background()，上游取消对它没有任何作用。
func TestQueryFollowsCallerContext(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	captureDatabaseLogs(t)
	useFakeDB(t, &fakeConnector{columns: bigintColumn, rows: fakeIntRows(200), rowDelay: 20 * time.Millisecond})

	for _, tc := range fakeExecutorCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			timer := time.AfterFunc(150*time.Millisecond, cancel)
			defer timer.Stop()
			defer cancel()

			start := time.Now()
			qr := tc.p.DoSQLExecute(ctx, fakeBody())
			elapsed := time.Since(start)
			if qr == nil || !strings.HasPrefix(qr.Message, v1.DBCanceledCode+":") {
				t.Fatalf("上游取消应返回 %s，实际 %+v", v1.DBCanceledCode, qr)
			}
			if qr.Result != nil || qr.Columns != nil {
				t.Fatalf("取消不得返回部分结果，实际返回了 %d 行", len(qr.Result))
			}
			// 默认 timeout.db_ms 是 60 秒；远早于它返回才说明确实是跟着调用方 ctx 结束的
			if elapsed > 2*time.Second {
				t.Fatalf("上游取消后应立即返回，实际耗时 %s", elapsed)
			}
		})
	}
}

// 行扫描失败的处理：跳过该行继续读（历史行为，未改），但整次查询只汇总一条告警，
// 写明跳过了几行、第一处失败在第几行。此前 MySQL / PG / Oracle 完全静默，MSSQL 每行一条 Error。
//
// 这里用"NULL 写进非空类型的扫描目标"来触发扫描失败——这也是真实环境里最容易遇到的情形：
// MSSQL 按列类型、PG / Oracle 按驱动给的 ScanType 选了 int64 / string 这类不能接收 NULL 的目标，
// 于是凡含 NULL 的行都会被跳过。MySQL 的扫描目标是 interface{}，能接收 NULL，不受影响。
func TestScanFailuresAreSummarisedInOneWarning(t *testing.T) {
	columns := []fakeColumn{
		{name: "id", dbType: "BIGINT", scanType: reflect.TypeOf(int64(0))},
		{name: "name", dbType: "VARCHAR", scanType: reflect.TypeOf("")},
	}
	rows := [][]driver.Value{
		{int64(1), "a"},
		{int64(2), nil},
		{int64(3), "c"},
		{nil, "d"},
		{int64(5), "e"},
	}
	for _, tc := range fakeExecutorCases() {
		t.Run(tc.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			output := captureDatabaseLogs(t)
			useFakeDB(t, &fakeConnector{columns: columns, rows: rows})

			qr := tc.p.DoSQLExecute(context.Background(), fakeBody())
			if qr == nil || qr.Message != "success" {
				t.Fatalf("扫描失败只跳过对应行，整体仍应成功: %+v", qr)
			}
			logs := output.String()
			warnings := strings.Count(logs, "部分行扫描失败已被跳过")
			if tc.name == "mysql" {
				if len(qr.Result) != 5 || warnings != 0 {
					t.Fatalf("MySQL 能接收 NULL，应返回全部 5 行且无告警: rows=%d warnings=%d", len(qr.Result), warnings)
				}
				return
			}
			if len(qr.Result) != 3 {
				t.Fatalf("含 NULL 的 2 行被跳过后应剩 3 行，实际 %d 行", len(qr.Result))
			}
			if warnings != 1 {
				t.Fatalf("整次查询应只有一条汇总告警，实际 %d 条:\n%s", warnings, logs)
			}
			for _, want := range []string{"skipped=2", "returned=3", "firstRow=2", "converting NULL"} {
				if !strings.Contains(logs, want) {
					t.Fatalf("汇总告警缺少 %q:\n%s", want, logs)
				}
			}
			if strings.Contains(logs, "fake-password-marker") {
				t.Fatal("告警不得带出连接密码")
			}
		})
	}
}

// 超时 / 取消之外的中途错误（例如连接断开）同样要按失败返回，并保留驱动给出的原因。
func TestRowsErrorResultKeepsDriverCause(t *testing.T) {
	logs := captureDatabaseLogs(t)
	body := fakeBody()
	qr := rowsErrorResult(context.Background(), errors.New("driver: bad connection"), 7, body)
	if qr.Message != "driver: bad connection" || qr.Result != nil || qr.Columns != nil {
		t.Fatalf("中途错误应原样作为失败原因且不带结果: %+v", qr)
	}
	// 错误文本里若带出了密码，仍要走凭据兜底
	qr = rowsErrorResult(context.Background(), errors.New("login failed for "+body.Password), 0, body)
	if qr.Message != credentialScrubbedMessage {
		t.Fatalf("含凭据的中途错误应被兜底替换: %q", qr.Message)
	}
	// 回传被整条替换时，本地日志要留下打码后的原因，否则两边都无从排查
	if !strings.Contains(logs.String(), "login failed for ******") || strings.Contains(logs.String(), body.Password) {
		t.Fatalf("本地日志应保留打码后的原因且不含密码: %s", logs.String())
	}
}
