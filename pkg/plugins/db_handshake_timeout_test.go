package plugins

import (
	"context"
	"net"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/microsoft/go-mssqldb/msdsn"
	"github.com/spf13/viper"

	v1 "github.com/open-dingtalk/ipaas-agent/pkg/plugins/v1"
)

// silentPeer 起一个"接了 TCP 连接但永远不回话"的对端，返回其地址。
// 防火墙黑洞、端口被别的服务占用、数据库进程卡死时，客户端看到的就是这种对端：
// 拨号成功，握手的第一个响应永远等不到。
func silentPeer(t *testing.T) (host string, port int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// 子测试是并行的，父测试函数体返回后它们才开始跑，监听器必须用 Cleanup 而不是 defer 关闭
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// 连接保持打开且不读不写，随监听器一起在进程退出时回收
			t.Cleanup(func() { conn.Close() })
		}
	}()
	h, p, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err = strconv.Atoi(p)
	if err != nil {
		t.Fatal(err)
	}
	return h, port
}

// timeout.db_ms 必须管住握手阶段：对端不回话时，四种数据库都要在期限附近以稳定错误码返回。
//
// 这条用例守护三处修复：
//   - MSSQL：驱动的 prelogin / login 不看 ctx，靠 mssqlConfig 补的连接级读写期限兜底
//     （没有它时这里会一直挂到测试超时）；
//   - PG：靠 pgDSN 里的 connect_timeout 给握手设期限；
//   - 两者的 i/o timeout 与 ctx 到期几乎同时发生，靠 DBContextError 的期限判定归为超时。
func TestHandshakeAgainstSilentPeerHonoursDBTimeout(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	captureDatabaseLogs(t)
	viper.Set("timeout.db_ms", 1000)
	host, port := silentPeer(t)

	for _, tc := range fakeExecutorCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := &Body{
				Host: host, Port: FlexInt(port), User: "u", Password: "handshake-password-marker",
				Database: "d", ServiceName: "svc", SQL: "SELECT 1",
			}
			done := make(chan *QueryResult, 1)
			start := time.Now()
			go func() { done <- tc.p.DoSQLExecute(context.Background(), body) }()
			select {
			case qr := <-done:
				elapsed := time.Since(start)
				if !strings.HasPrefix(qr.Message, v1.DBTimeoutCode+":") {
					t.Fatalf("握手超时应返回 %s，实际: %q", v1.DBTimeoutCode, qr.Message)
				}
				if qr.Result != nil || qr.Columns != nil {
					t.Fatalf("超时不应带结果: %+v", qr)
				}
				if elapsed < 900*time.Millisecond || elapsed > 5*time.Second {
					t.Fatalf("应在 timeout.db_ms（1 秒）附近返回，实际 %s", elapsed)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("握手阶段没有受 timeout.db_ms 约束：10 秒仍未返回")
			}
		})
	}
}

// 连接级读写期限：默认取 timeout.db_ms；用户在 less_common_parameters 里显式配置时以用户为准。
func TestMSSQLConfigConnTimeout(t *testing.T) {
	body := &Body{Host: "db", Port: 1433, User: "sa", Password: "password-marker", Database: "example"}

	cfg, err := mssqlConfig(body, "", 7*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConnTimeout != 7*time.Second {
		t.Fatalf("未显式配置时应取 timeout.db_ms: %s", cfg.ConnTimeout)
	}
	// 只补期限，不能动其它连接参数
	plain, err := msdsn.Parse(mssqlDSN(body, ""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != plain.Host || cfg.Port != plain.Port || cfg.User != plain.User || cfg.Password != plain.Password ||
		cfg.Database != plain.Database || cfg.DialTimeout != plain.DialTimeout || cfg.Encryption != plain.Encryption {
		t.Fatal("补连接期限时改动了其它连接参数")
	}

	explicit, err := mssqlConfig(body, "connection timeout=3", 7*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if explicit.ConnTimeout != 3*time.Second {
		t.Fatalf("显式配置的 connection timeout 应优先: %s", explicit.ConnTimeout)
	}
}

// less_common_parameters 写错时，回传的是固定文案，驱动给出的真实原因只进本地日志。
// 此前原因两边都没有：encrypt=disabled（应为 disable）只能得到一句"连接参数无效"。
func TestMSSQLParseCauseIsLoggedLocallyOnly(t *testing.T) {
	logs := captureDatabaseLogs(t)
	p := NewMSSQLPlugin()
	p.LessCommonParameters = "encrypt=disabled"
	body := &Body{Host: "db", Port: 1433, User: "sa", Password: "parse-password-marker", Database: "example"}

	db, err := p.GetConnection(body)
	if db != nil || err != ErrConnParamsInvalid {
		t.Fatalf("解析失败应返回固定诊断: db=%v err=%v", db, err)
	}
	if !strings.Contains(logs.String(), "invalid encrypt 'disabled'") {
		t.Fatalf("本地日志应包含驱动给出的原因: %s", logs.String())
	}
	if strings.Contains(logs.String(), body.Password) {
		t.Fatal("本地日志不应出现密码")
	}
}

// PG 握手期限：向上取整到秒，至少 1 秒（lib/pq 的 connect_timeout 以秒为单位，0 表示不限）。
func TestPGDSNConnectTimeout(t *testing.T) {
	body := &Body{Host: "db", Port: 5432, User: "u", Password: "p", Database: "d"}
	cases := []struct {
		timeout time.Duration
		want    string
	}{
		{60 * time.Second, " connect_timeout=60"},
		{1500 * time.Millisecond, " connect_timeout=2"},
		{time.Second, " connect_timeout=1"},
		{10 * time.Millisecond, " connect_timeout=1"},
		{0, " connect_timeout=1"},
	}
	for _, c := range cases {
		if dsn := pgDSN(body, c.timeout); !strings.HasSuffix(dsn, c.want) {
			t.Errorf("pgDSN(%s) = %q, 期望以 %q 结尾", c.timeout, dsn, c.want)
		}
	}
}

// Oracle 取数阶段的期限：驱动在 rows.Next() 取后续批次时不看 ctx，只认 URL 里的 TIMEOUT（秒）。
// 不带时默认 10 分钟，远超 timeout.db_ms。SID 等原有参数不能被挤掉。
func TestOracleDSNTimeout(t *testing.T) {
	body := &Body{Host: "db", Port: 1521, User: "u", Password: "p", ServiceName: "svc", SID: "ORCL"}
	cases := []struct {
		timeout time.Duration
		want    string
	}{
		{60 * time.Second, "60"},
		{1500 * time.Millisecond, "2"},
		{10 * time.Millisecond, "1"},
		{0, "1"},
	}
	for _, c := range cases {
		u, err := url.Parse(oracleDSN(body, c.timeout))
		if err != nil {
			t.Fatal(err)
		}
		if got := u.Query().Get("TIMEOUT"); got != c.want {
			t.Errorf("oracleDSN(%s) TIMEOUT = %q, 期望 %q", c.timeout, got, c.want)
		}
		if got := u.Query().Get("SID"); got != "ORCL" {
			t.Errorf("SID 不应丢失: %q", got)
		}
	}
	// 没有 SID 时只带 TIMEOUT
	u, err := url.Parse(oracleDSN(&Body{Host: "db", Port: 1521, ServiceName: "svc"}, time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if u.Query().Has("SID") || u.Query().Get("TIMEOUT") != "1" {
		t.Errorf("无 SID 时的参数不符合预期: %s", u.RawQuery)
	}
}
