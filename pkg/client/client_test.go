package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
	"github.com/open-dingtalk/ipaas-agent/pkg/plugins"
	"github.com/spf13/viper"
)

// proxySecret 出现在代理地址的密码位上，任何错误文案和日志里都不应该再看到它。
const proxySecret = "proxy-secret-marker"

func TestParseProxy(t *testing.T) {
	t.Run("留空表示不配置代理", func(t *testing.T) {
		for _, raw := range []string{"", "   ", "\t\n"} {
			got, err := parseProxy(raw)
			if err != nil || got != (proxySetting{}) {
				t.Fatalf("parseProxy(%q) = %+v, %v；应返回零值", raw, got, err)
			}
		}
	})

	t.Run("支持的写法", func(t *testing.T) {
		for _, tc := range []struct{ raw, address, display string }{
			{"http://127.0.0.1:7890", "http://127.0.0.1:7890", "http://127.0.0.1:7890"},
			{"socks5://127.0.0.1:1080", "socks5://127.0.0.1:1080", "socks5://127.0.0.1:1080"},
			{"  http://proxy.internal:3128  ", "http://proxy.internal:3128", "http://proxy.internal:3128"},
			// 协议大小写不敏感，net/url 会统一成小写
			{"HTTP://proxy.internal:3128", "HTTP://proxy.internal:3128", "http://proxy.internal:3128"},
			// 不写端口时由 SDK 按协议取默认端口
			{"http://proxy.internal", "http://proxy.internal", "http://proxy.internal"},
			{"http://[fd00::1]:3128", "http://[fd00::1]:3128", "http://[fd00::1]:3128"},
			// 账号密码、路径、查询串只留在 address 里，display 一概不带
			{"http://user:" + proxySecret + "@proxy.internal:3128", "http://user:" + proxySecret + "@proxy.internal:3128", "http://proxy.internal:3128"},
			{"socks5://user:" + proxySecret + "@10.0.0.8:1080/path?token=" + proxySecret, "socks5://user:" + proxySecret + "@10.0.0.8:1080/path?token=" + proxySecret, "socks5://10.0.0.8:1080"},
		} {
			got, err := parseProxy(tc.raw)
			if err != nil {
				t.Fatalf("parseProxy(%q) 报错: %v", tc.raw, err)
			}
			if got.address != tc.address || got.display != tc.display {
				t.Fatalf("parseProxy(%q) = %+v；期望 address=%q display=%q", tc.raw, got, tc.address, tc.display)
			}
			if strings.Contains(got.display, proxySecret) || strings.Contains(got.display, "user") {
				t.Fatalf("display 不能带账号密码: %q", got.display)
			}
		}
	})

	t.Run("WebSocket 这一步走不通的协议在启动时就拒绝", func(t *testing.T) {
		for _, scheme := range []string{"https", "socks5h", "socks4", "socks4a"} {
			_, err := parseProxy(scheme + "://user:" + proxySecret + "@127.0.0.1:7890")
			if err == nil {
				t.Fatalf("%s 代理应被拒绝", scheme)
			}
			if !strings.Contains(err.Error(), "不支持的代理协议 "+scheme) || !strings.Contains(err.Error(), "http 或 socks5") {
				t.Fatalf("%s 的错误文案应指出协议并给出可用选项: %v", scheme, err)
			}
			if strings.Contains(err.Error(), proxySecret) || strings.Contains(err.Error(), "user") {
				t.Fatalf("错误文案不能带账号密码: %v", err)
			}
		}
	})

	t.Run("不合法的写法只给固定文案", func(t *testing.T) {
		for _, tc := range []struct {
			raw  string
			want error
		}{
			// url.Parse 直接失败，原始错误里带着整个原串
			{"http://user:" + proxySecret + "@host:port-not-number", errProxyMalformed},
			{"http://user:" + proxySecret + " @host:7890", errProxyMalformed},
			{"127.0.0.1:7890", errProxyMalformed},
			// 少了 //，地址落进 Opaque
			{"http:127.0.0.1:7890", errProxyMalformed},
			// 没有主机
			{"http://:7890", errProxyMalformed},
			{"http://", errProxyMalformed},
			// 端口超范围
			{"http://127.0.0.1:0", errProxyMalformed},
			{"http://127.0.0.1:65536", errProxyMalformed},
			// 漏写协议：会被解析成 scheme=user / scheme=localhost，不能把它当协议名回显
			{"user:" + proxySecret + "@host:7890", errProxyNoScheme},
			{"localhost:7890", errProxyNoScheme},
			{"proxy.internal", errProxyNoScheme},
			{"//proxy.internal:3128", errProxyNoScheme},
			{"ftp://proxy.internal:21", errProxyNoScheme},
		} {
			got, err := parseProxy(tc.raw)
			if !errors.Is(err, tc.want) {
				t.Fatalf("parseProxy(%q) 的错误 = %v；期望 %v", tc.raw, err, tc.want)
			}
			if got != (proxySetting{}) {
				t.Fatalf("parseProxy(%q) 出错时不应返回配置: %+v", tc.raw, got)
			}
			if strings.Contains(err.Error(), proxySecret) {
				t.Fatalf("错误文案泄露了代理密码: %v", err)
			}
		}
	})
}

// captureClientLog 把 Log1 的输出临时换成内存缓冲区，用来断言日志内容。
func captureClientLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	previous := logger.Log1.Out
	logger.Log1.SetOutput(&buffer)
	t.Cleanup(func() { logger.Log1.SetOutput(previous) })
	return &buffer
}

// stallingProxy 起一个 HTTP 代理：
//   - "取接入点"的 POST 直接由它应答（代理与源站合一，省掉真实的转发）；
//   - WebSocket 的 CONNECT 收下后一声不吭，模拟"代理接了连接却不转发"。
//
// 返回代理地址（host:port）以及两类请求各自收到的次数。
func stallingProxy(t *testing.T) (addr string, endpointRequests, connectRequests *atomic.Int32) {
	t.Helper()
	endpointRequests, connectRequests = new(atomic.Int32), new(atomic.Int32)
	release := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			connectRequests.Add(1)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			<-release
			_ = conn.Close()
			return
		}
		if r.URL.Path != "/v1.0/gateway/connections/open" {
			http.NotFound(w, r)
			return
		}
		endpointRequests.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"endpoint":"ws://stream.invalid/connect","ticket":"ticket-for-test"}`)
	}))
	// Cleanup 后进先出：先放开被挂住的连接，再关服务器。
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	return strings.TrimPrefix(server.URL, "http://"), endpointRequests, connectRequests
}

func setAuthConfig(t *testing.T, proxy string) {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("auth.clientID", "client-id-for-test")
	viper.Set("auth.clientSecret", "client-secret-for-test")
	// 走代理时这个域名不会被真的解析，请求由 stallingProxy 应答。
	viper.Set("auth.openAPIHost", "http://openapi.invalid")
	viper.Set("auth.proxy", proxy)
}

func setConnectTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	previous := connectTimeout
	connectTimeout = d
	t.Cleanup(func() { connectTimeout = previous })
}

// 代理接受了 CONNECT 却不转发时，SDK 自己没有任何超时（代理拨号器不带握手超时）。
// 这条用例守的是 start 里给 Start 套的建连时限：去掉它，这里会一直卡到测试超时。
func TestStartTimesOutWhenProxyStallsHandshake(t *testing.T) {
	proxyAddr, endpointRequests, connectRequests := stallingProxy(t)
	setAuthConfig(t, "http://proxyuser:"+proxySecret+"@"+proxyAddr)
	setConnectTimeout(t, 400*time.Millisecond)
	logs := captureClientLog(t)

	c := NewClient(nil, plugins.NewPluginManager())
	type result struct {
		err     error
		elapsed time.Duration
	}
	done := make(chan result, 1)
	go func() {
		began := time.Now()
		err := c.start(context.Background())
		done <- result{err, time.Since(began)}
	}()

	var got result
	select {
	case got = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("代理挂住握手时 start 没有按建连时限返回")
	}

	if got.err == nil {
		t.Fatal("握手没完成，start 不应该返回成功")
	}
	if !errors.Is(got.err, context.DeadlineExceeded) && !strings.Contains(got.err.Error(), "timeout") {
		t.Fatalf("应当是超时类错误: %v", got.err)
	}
	if !strings.Contains(got.err.Error(), "建连超过 400ms 仍未完成") {
		t.Fatalf("错误文案应说明是建连时限到期: %v", got.err)
	}
	if got.elapsed < 300*time.Millisecond || got.elapsed > 5*time.Second {
		t.Fatalf("应在建连时限附近返回，实际耗时 %s", got.elapsed)
	}
	if endpointRequests.Load() != 1 || connectRequests.Load() != 1 {
		t.Fatalf("应当取到接入点后卡在 WebSocket 的 CONNECT 上: endpoint=%d connect=%d",
			endpointRequests.Load(), connectRequests.Load())
	}
	if c.connected() {
		t.Fatal("建连失败后不应留下连接")
	}

	// 再失败一次：代理没变，"使用代理"只提示一次，而且只有协议和主机。
	if err := c.start(context.Background()); err == nil {
		t.Fatal("第二次也应该超时")
	} else if strings.Contains(err.Error(), proxySecret) {
		t.Fatalf("错误文案泄露了代理密码: %v", err)
	}
	if strings.Contains(got.err.Error(), proxySecret) {
		t.Fatalf("错误文案泄露了代理密码: %v", got.err)
	}
	output := logs.String()
	if strings.Contains(output, proxySecret) || strings.Contains(output, "proxyuser") {
		t.Fatalf("日志泄露了代理账号或密码:\n%s", output)
	}
	if n := strings.Count(output, "使用代理连接钉钉开放平台"); n != 1 {
		t.Fatalf("代理没变时只应提示一次，实际 %d 次:\n%s", n, output)
	}
	if !strings.Contains(output, "http://"+proxyAddr) {
		t.Fatalf("日志应记录脱敏后的代理地址 http://%s:\n%s", proxyAddr, output)
	}
}

// 进程退出导致的失败不应被说成"建连超过时限"。
//
// 这里让"取接入点"这一步挂住再取消：这一步由 net/http 发起，ctx 取消会立刻生效。
// （WebSocket 库在代理 CONNECT 阶段只认连接上的读写期限、不响应 ctx 取消，
// 所以那个阶段的取消要等到建连时限到期才返回；进程退出时没有人等这个 goroutine，不影响退出。）
func TestStartReportsCancelNotTimeout(t *testing.T) {
	requested := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case requested <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	setAuthConfig(t, "")
	viper.Set("auth.openAPIHost", server.URL)
	setConnectTimeout(t, 30*time.Second)
	captureClientLog(t)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	c := NewClient(nil, plugins.NewPluginManager())
	go func() { done <- c.start(ctx) }()

	select {
	case <-requested:
	case <-time.After(5 * time.Second):
		t.Fatal("没有等到取接入点的请求")
	}
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消后应返回 context.Canceled，实际 %v", err)
		}
		if strings.Contains(err.Error(), "建连超过") {
			t.Fatalf("取消不应被报告成建连超时: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("取消后 start 没有及时返回")
	}
	if c.connected() {
		t.Fatal("取消后不应留下连接")
	}
}

// 代理配置不合法时不发起任何网络请求，错误和日志里都不带原串。
func TestStartRejectsInvalidProxyWithoutLeaking(t *testing.T) {
	proxyAddr, endpointRequests, connectRequests := stallingProxy(t)
	logs := captureClientLog(t)

	for _, tc := range []struct {
		name, proxy, want string
	}{
		{"不支持的协议", "https://proxyuser:" + proxySecret + "@" + proxyAddr, "不支持的代理协议 https"},
		{"解析失败", "http://proxyuser:" + proxySecret + "@" + proxyAddr + "x", errProxyMalformed.Error()},
		{"漏写协议", "proxyuser:" + proxySecret + "@" + proxyAddr, errProxyNoScheme.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setAuthConfig(t, tc.proxy)
			c := NewClient(nil, plugins.NewPluginManager())
			err := c.start(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("期望错误包含 %q，实际 %v", tc.want, err)
			}
			if strings.Contains(err.Error(), proxySecret) || strings.Contains(err.Error(), "proxyuser") {
				t.Fatalf("错误文案泄露了代理账号或密码: %v", err)
			}
			if c.connected() {
				t.Fatal("代理不合法时不应建立连接")
			}
		})
	}

	if endpointRequests.Load() != 0 || connectRequests.Load() != 0 {
		t.Fatalf("代理不合法时不应发出任何请求: endpoint=%d connect=%d",
			endpointRequests.Load(), connectRequests.Load())
	}
	if output := logs.String(); strings.Contains(output, proxySecret) || strings.Contains(output, "proxyuser") {
		t.Fatalf("日志泄露了代理账号或密码:\n%s", output)
	}
}

func TestAnnounceProxyOnlyOnChange(t *testing.T) {
	logs := captureClientLog(t)
	c := NewClient(nil, plugins.NewPluginManager())

	// 一直没配代理：什么都不提示
	c.announceProxy("")
	c.announceProxy("")
	if logs.Len() != 0 {
		t.Fatalf("没配置代理时不应有提示:\n%s", logs.String())
	}

	c.announceProxy("http://127.0.0.1:7890")
	c.announceProxy("http://127.0.0.1:7890")
	c.announceProxy("socks5://127.0.0.1:1080")
	c.announceProxy("")
	c.announceProxy("")

	output := logs.String()
	if n := strings.Count(output, "使用代理连接钉钉开放平台"); n != 2 {
		t.Fatalf("两个不同的代理各提示一次，实际 %d 次:\n%s", n, output)
	}
	if n := strings.Count(output, "auth.proxy 已清空"); n != 1 {
		t.Fatalf("清空代理应提示一次，实际 %d 次:\n%s", n, output)
	}
	for _, want := range []string{"http://127.0.0.1:7890", "socks5://127.0.0.1:1080"} {
		if !strings.Contains(output, want) {
			t.Fatalf("日志缺少 %s:\n%s", want, output)
		}
	}
}
