package v1

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/open-dingtalk/ipaas-agent/pkg/config"
	"github.com/spf13/viper"
)

// 只在测试里用的最小 database/sql 驱动：按固定间隔吐出若干行。
// 与 pkg/plugins 的假驱动同理——"读到一半超时"在真实 MySQL 上没法稳定复现。
type slowRowsConnector struct {
	total    int
	rowDelay time.Duration
	// breakAfter > 0 时，吐出这么多行之后模拟连接中断：Next 返回一个非 EOF 的错误。
	breakAfter int
}

// errFakeConnBroken 模拟真实驱动在连接被对端断开、或被超时关闭后读下一行时返回的错误。
var errFakeConnBroken = errors.New("fake driver: invalid connection")

func (c *slowRowsConnector) Connect(context.Context) (driver.Conn, error) {
	return &slowRowsConn{c: c}, nil
}
func (c *slowRowsConnector) Driver() driver.Driver { return slowRowsDriver{} }

type slowRowsDriver struct{}

func (slowRowsDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("fake driver: 只支持通过 connector 打开")
}

type slowRowsConn struct{ c *slowRowsConnector }

func (*slowRowsConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("fake driver: 不支持")
}
func (*slowRowsConn) Close() error              { return nil }
func (*slowRowsConn) Begin() (driver.Tx, error) { return nil, errors.New("fake driver: 不支持") }

func (sc *slowRowsConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &slowRows{c: sc.c}, nil
}

type slowRows struct {
	c    *slowRowsConnector
	next int
}

func (*slowRows) Columns() []string { return []string{"id", "name"} }
func (*slowRows) Close() error      { return nil }

// 故意不看 ctx：期限到了由 database/sql 在后台关闭结果集，后续的 Scan / Next 才会感知到。
// 这条路径多数时候先被 rows.Scan 接住；只能靠 rows.Err() 发现的情形由 breakAfter 单独覆盖。
func (r *slowRows) Next(dest []driver.Value) error {
	if r.c.breakAfter > 0 && r.next >= r.c.breakAfter {
		return errFakeConnBroken
	}
	if r.next >= r.c.total {
		return io.EOF
	}
	if r.c.rowDelay > 0 {
		time.Sleep(r.c.rowDelay)
	}
	r.next++
	dest[0] = int64(r.next)
	dest[1] = []byte("row")
	return nil
}

func useSlowRows(t *testing.T, c *slowRowsConnector) {
	t.Helper()
	previous := sqlOpen
	sqlOpen = func(string, string) (*sql.DB, error) { return sql.OpenDB(c), nil }
	t.Cleanup(func() { sqlOpen = previous })
}

func legacyMySQLRequest(key string) *IPaaSAgentProtocol {
	return &IPaaSAgentProtocol{Body: Body{
		ConfigKey:    key,
		ConfigParams: map[string]string{"sql": "SELECT id, name FROM t"},
	}}
}

func setLegacyMySQLConfig() {
	viper.Set("mysql", []map[string]interface{}{{
		"config_key": "local", "addr": "db:3306", "username": "user", "password": "p", "database": "example",
	}})
}

// 对照组：期限内读完，全部行原样返回，[]byte 转成字符串。
func TestLegacyMySQLReturnsAllRows(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	setLegacyMySQLConfig()
	useSlowRows(t, &slowRowsConnector{total: 50})

	res, err := HandleMySQLProxyRequest(context.Background(), legacyMySQLRequest("local"))
	if err != nil {
		t.Fatal(err)
	}
	rows, ok := res.([]map[string]interface{})
	if !ok || len(rows) != 50 || rows[0]["id"] != int64(1) || rows[0]["name"] != "row" {
		t.Fatalf("应完整返回 50 行: %#v", res)
	}
}

// 首行在 timeout.db_ms 内返回、读完全部行超时：必须返回带稳定错误码的错误，且不带任何行。
// 修复前这里返回的是 (前几十行, nil)。
func TestLegacyMySQLTimeoutMidIterationReturnsError(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	setLegacyMySQLConfig()
	viper.Set("timeout.db_ms", 1000)
	useSlowRows(t, &slowRowsConnector{total: 200, rowDelay: 20 * time.Millisecond})

	start := time.Now()
	res, err := HandleMySQLProxyRequest(context.Background(), legacyMySQLRequest("local"))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("读到一半超时必须返回错误，实际返回了结果: %#v", res)
	}
	if !strings.HasPrefix(err.Error(), DBTimeoutCode+":") {
		t.Fatalf("超时应返回 %s，实际 %q", DBTimeoutCode, err.Error())
	}
	if res != nil {
		t.Fatalf("超时不得返回部分结果: %#v", res)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("期限到了应立即返回，实际耗时 %s", elapsed)
	}
}

// 读到一半连接中断：驱动的 Next 返回错误时，database/sql 的 rows.Next() 只是返回 false，
// 循环正常结束，错误只留在 rows.Err() 里。循环后不检查的话，已读到的 10 行会被当成完整结果返回。
func TestLegacyMySQLBrokenConnectionMidIterationReturnsError(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	setLegacyMySQLConfig()
	useSlowRows(t, &slowRowsConnector{total: 50, breakAfter: 10})

	res, err := HandleMySQLProxyRequest(context.Background(), legacyMySQLRequest("local"))
	if err == nil {
		t.Fatalf("读到一半连接中断必须返回错误，实际返回了结果: %#v", res)
	}
	if !errors.Is(err, errFakeConnBroken) {
		t.Fatalf("与期限无关的错误应原样返回，实际 %q", err.Error())
	}
	if res != nil {
		t.Fatalf("连接中断不得返回部分结果: %#v", res)
	}
}

// 回调 ctx 被上游取消时查询随之结束。
func TestLegacyMySQLFollowsCallerContext(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	setLegacyMySQLConfig()
	useSlowRows(t, &slowRowsConnector{total: 200, rowDelay: 20 * time.Millisecond})

	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(150*time.Millisecond, cancel)
	defer timer.Stop()
	defer cancel()

	start := time.Now()
	res, err := HandleMySQLProxyRequest(ctx, legacyMySQLRequest("local"))
	if err == nil || !strings.HasPrefix(err.Error(), DBCanceledCode+":") || res != nil {
		t.Fatalf("上游取消应返回 %s 且不带结果: res=%#v err=%v", DBCanceledCode, res, err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("上游取消后应立即返回，实际耗时 %s", elapsed)
	}
}

// 找不到配置必须是错误。此前返回 (nil, nil)，调用方看到的是"成功、结果为 null"。
func TestLegacyMySQLMissingConfigIsAnError(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	setLegacyMySQLConfig()
	useSlowRows(t, &slowRowsConnector{total: 1})

	res, err := HandleMySQLProxyRequest(context.Background(), legacyMySQLRequest("no-such-key"))
	if err == nil || res != nil || !strings.Contains(err.Error(), "no-such-key") {
		t.Fatalf("找不到配置应返回带配置键的错误: res=%#v err=%v", res, err)
	}
}

// 坏报文（协议体为空）只让本次调用失败，不能 panic。
func TestLegacyMySQLNilProtocolIsAnError(t *testing.T) {
	res, err := HandleMySQLProxyRequest(context.Background(), nil)
	if err == nil || res != nil {
		t.Fatalf("协议体为空应返回错误: res=%#v err=%v", res, err)
	}
}

func TestDBContextError(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)

	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	driverErr := errors.New("driver: bad connection")

	if DBContextError(expired, nil) != nil {
		t.Fatal("没有错误时不应生成超时错误")
	}
	if DBContextError(context.Background(), driverErr) != nil {
		t.Fatal("与期限无关的错误不应被改写")
	}
	// 驱动常把超时包装成各自的文案（i/o timeout、bad connection），所以先看 ctx 再看 err
	if got := DBContextError(expired, driverErr); got == nil || !strings.HasPrefix(got.Error(), DBTimeoutCode+":") {
		t.Fatalf("ctx 已到期应归为超时: %v", got)
	}
	if got := DBContextError(canceled, driverErr); got == nil || !strings.HasPrefix(got.Error(), DBCanceledCode+":") {
		t.Fatalf("ctx 已取消应归为取消: %v", got)
	}
	// 错误本身是超时、但本地网关的期限没到：不能算成 db_ms 超时，
	// 否则会把驱动自己的短期限说成"调大 timeout.db_ms 就能解决"。
	if got := DBContextError(context.Background(), context.DeadlineExceeded); got != nil {
		t.Fatalf("本地期限未到时不应改写成 db_ms 超时: %v", got)
	}
}

// dialIOTimeout 复刻 net 拨号超时错误的匹配语义：Go 的 net.timeoutError 带 Is 方法，
// errors.Is(err, context.DeadlineExceeded) 对它成立（net.mapErr 把期限错误转成 timeoutError）。
// 真实内层类型不导出，这里按同一语义构造，外层同样用 *net.OpError 包装（驱动用 %w 包它）。
type dialIOTimeout struct{}

func (dialIOTimeout) Error() string     { return "i/o timeout" }
func (dialIOTimeout) Is(err error) bool { return err == context.DeadlineExceeded }

// go-mssqldb 的 DialTimeout 默认 15 秒，与 timeout.db_ms 无关（mssqlConfig 只补 ConnTimeout）。
// 防火墙 DROP 掉 SYN 时拨号在 15 秒被切断，而 db_ms 默认 60 秒远未到期。
// 按"err 是不是超时"判定就会回云端"当前 60000 毫秒、调大 timeout.db_ms"——调大无效，误导排障。
func TestDBContextErrorDoesNotClaimDriverDialTimeout(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("timeout.db_ms", 60000)

	queryCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dialErr := &net.OpError{Op: "dial", Net: "tcp", Err: dialIOTimeout{}}
	if !errors.Is(dialErr, context.DeadlineExceeded) {
		t.Fatal("用例构造的错误应命中 errors.Is(DeadlineExceeded)，否则覆盖不到这条路径")
	}
	if got := DBContextError(queryCtx, dialErr); got != nil {
		t.Fatalf("本地期限未到，驱动自己的拨号超时不应被说成 db_ms 超时: %v", got)
	}
	// 本地期限真的到了，同一个错误仍要归为超时（驱动错误不包装 context 错误，只看 err 会漏判）
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	if got := DBContextError(expired, dialErr); got == nil || !strings.HasPrefix(got.Error(), DBTimeoutCode+":") {
		t.Fatalf("本地期限已到应归为超时: %v", got)
	}
}

// 超时文案必须报本次查询生效的期限，而不是失败那一刻的配置值：
// timeout.db_ms 可以在查询进行中被热更新，现读配置会指向一个对本次查询从未生效的数字。
func TestDBContextErrorReportsTimeoutUsedByThisQuery(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("timeout.db_ms", 30000)

	// 父上下文已到期，子查询上下文立刻进入 DeadlineExceeded，
	// 但记录在上下文里的生效值仍是创建时读到的 30 秒。
	parent, cancelParent := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelParent()
	queryCtx, cancel := WithDBTimeout(parent, config.GetTimeoutConfig().DBTimeout())
	defer cancel()

	// 查询进行中把配置改成另一个值
	viper.Set("timeout.db_ms", 90000)

	got := DBContextError(queryCtx, errors.New("driver: bad connection"))
	if got == nil || !strings.HasPrefix(got.Error(), DBTimeoutCode+":") {
		t.Fatalf("本地期限已到应归为超时: %v", got)
	}
	if !strings.Contains(got.Error(), "30000") {
		t.Fatalf("文案应报本次查询生效的 30000 毫秒: %v", got)
	}
	if strings.Contains(got.Error(), "90000") {
		t.Fatalf("文案不应报热更新后的配置值: %v", got)
	}
}
