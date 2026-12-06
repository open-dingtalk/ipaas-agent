package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	sdkclient "github.com/open-dingtalk/dingtalk-stream-sdk-go/client"
	"github.com/open-dingtalk/ipaas-agent/pkg/plugins"
	"github.com/spf13/viper"
)

// fakeStreamServer 起一个"取接入点 + WebSocket"合一的假服务端：
//   - POST /v1.0/gateway/connections/open 返回指向自己 /connect 的 ws 地址；
//   - /connect 升级成 WebSocket，连接由调用方处置——关掉它就是模拟掉线。
//
// 返回服务地址、接入点请求次数（用来数重连了几次）以及"关掉当前所有服务端连接"的函数。
func fakeStreamServer(t *testing.T) (addr string, endpointRequests *atomic.Int32, dropConnections func()) {
	t.Helper()
	endpointRequests = new(atomic.Int32)

	var mu sync.Mutex
	var conns []*websocket.Conn
	// 服务器地址要等 NewServer 返回才知道，handler 在请求时才读它。
	var serverURL string

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1.0/gateway/connections/open" {
			endpointRequests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"endpoint":"` + strings.Replace(serverURL, "http://", "ws://", 1) +
				`/connect","ticket":"ticket-for-test"}`))
			return
		}
		if r.URL.Path != "/connect" {
			http.NotFound(w, r)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("升级 WebSocket 失败: %v", err)
			return
		}
		mu.Lock()
		conns = append(conns, conn)
		mu.Unlock()
		// 必须一直读：gorilla 靠读循环处理对端的 close/ping 控制帧。
		go func() {
			defer conn.Close()
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()
	}))
	serverURL = server.URL
	t.Cleanup(server.Close)

	return server.URL, endpointRequests, func() {
		mu.Lock()
		current := conns
		conns = nil
		mu.Unlock()
		for _, conn := range current {
			_ = conn.Close()
		}
	}
}

// setStreamAuthConfig 把 auth 指向假服务端，直连（不走代理）。
func setStreamAuthConfig(t *testing.T, openAPIHost string) {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("auth.clientID", "client-id-for-test")
	viper.Set("auth.clientSecret", "client-secret-for-test")
	viper.Set("auth.openAPIHost", openAPIHost)
	viper.Set("auth.proxy", "")
}

func setProbeInterval(t *testing.T, d time.Duration) {
	t.Helper()
	previous := livenessProbeInterval
	livenessProbeInterval = d
	t.Cleanup(func() { livenessProbeInterval = previous })
}

// waitFor 轮询等待条件成立，超时即失败。用来等 SDK 摘掉死连接、等守护循环重连成功。
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等待%s超时（%s）", what, timeout)
}

// 掉线之后必须由守护循环带期限地重连，而不是由 SDK 自己重连。
//
// 这条用例守两件事：
//  1. WithAutoReconnect(false)——去掉它，SDK 会在掉线后自己重连，第 11 步的计数就会变；
//     而 SDK 那条重连路径在走代理时没有任何握手期限，代理挂住就永远回不来。
//  2. supervise 真的会在探活发现掉线后调 start 重连——去掉它，连接数永远停在 1。
//
// 重连本身的期限由 start 里的 connectTimeout 保证，已由 TestStartTimesOutWhenProxyStallsHandshake 守住。
func TestSuperviseReconnectsAfterConnectionDrops(t *testing.T) {
	addr, endpointRequests, drop := fakeStreamServer(t)
	setStreamAuthConfig(t, addr)
	setProbeInterval(t, 20*time.Millisecond)
	logs := captureClientLog(t)

	c := NewClient(nil, plugins.NewPluginManager())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	if err := c.start(ctx); err != nil {
		t.Fatalf("首次建连失败: %v", err)
	}
	if !c.alive() {
		t.Fatal("刚建连成功，探活应当为真")
	}
	if n := endpointRequests.Load(); n != 1 {
		t.Fatalf("首次建连只应取一次接入点，实际 %d 次", n)
	}

	drop()
	waitFor(t, 10*time.Second, "SDK 摘掉死连接", func() bool { return !c.alive() })

	// 关掉 SDK 自动重连后，掉线不应该有任何人自己去重连。
	// 必须等过 SDK 的首个重连退避（3 秒 + 最多 0.6 秒抖动）才能下这个结论：
	// 只等几百毫秒的话，"还没到重连时间"和"根本不会重连"看起来一样，守不住这处修复。
	deadline := time.Now().Add(4500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if n := endpointRequests.Load(); n != 1 {
			t.Fatalf("SDK 仍在自动重连（接入点请求 %d 次），应当交给守护循环", n)
		}
		time.Sleep(20 * time.Millisecond)
	}

	done := make(chan struct{})
	go func() {
		c.supervise(ctx)
		close(done)
	}()

	waitFor(t, 15*time.Second, "守护循环重连成功", func() bool {
		return endpointRequests.Load() >= 2 && c.alive()
	})

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("ctx 取消后守护循环没有退出")
	}

	// 守护循环已退出，这时读日志缓冲才没有并发写。
	output := logs.String()
	if !strings.Contains(output, "与服务器的连接已中断，开始重连") {
		t.Fatalf("掉线应当留下一条明确的日志:\n%s", output)
	}
	if !strings.Contains(output, "连接中断后已重新连接到服务器") {
		t.Fatalf("恢复应当留下一条明确的日志:\n%s", output)
	}
}

// Connect 成功之后必须自己接着守护。这条用例不手动调 supervise，
// 守的是 Connect 里那句接管——去掉它，掉线后再没有人重连，云端会一直离线。
func TestConnectSupervisesAfterSuccess(t *testing.T) {
	addr, endpointRequests, drop := fakeStreamServer(t)
	setStreamAuthConfig(t, addr)
	// 这里刻意不调小探活间隔：守护 goroutine 由 Connect 内部启动，测试拿不到它的退出信号，
	// 用 Cleanup 改写间隔变量会与它读同一个变量构成数据竞争。用生产值（5 秒）跑真实节奏。

	c := NewClient(nil, plugins.NewPluginManager())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	if err := c.Connect(ctx); err != nil {
		t.Fatalf("首次建连失败: %v", err)
	}
	if !c.alive() {
		t.Fatal("Connect 返回成功时应当已经连上")
	}

	drop()
	waitFor(t, 30*time.Second, "Connect 接管的守护循环重连成功", func() bool {
		return endpointRequests.Load() >= 2 && c.alive()
	})
	cancel()
}

// 探活不能真的去拨号：它靠"已取消的 ctx"让取接入点那一步立刻失败。
// 这条用例守的是 alive 不产生网络请求、也不等 SDK 那 5 秒 HTTP 超时——
// 若改成普通 ctx，探活会每 5 秒打一次真实的接入点请求，掉线时还会挂住 5 秒。
func TestAliveProbeDoesNotDialWhenDisconnected(t *testing.T) {
	addr, endpointRequests, _ := fakeStreamServer(t)
	setStreamAuthConfig(t, addr)

	c := NewClient(nil, plugins.NewPluginManager())
	// 一个从未建连的 StreamClient：内部 conn 为 nil，正是掉线后的状态。
	c.streamClient = sdkclient.NewStreamClient(
		sdkclient.WithAppCredential(sdkclient.NewAppCredentialConfig("client-id-for-test", "client-secret-for-test")),
		sdkclient.WithOpenApiHost(addr),
	)

	began := time.Now()
	if c.alive() {
		t.Fatal("没有连接时探活应当为假")
	}
	if elapsed := time.Since(began); elapsed > time.Second {
		t.Fatalf("探活应当立刻返回，实际耗时 %s", elapsed)
	}
	if n := endpointRequests.Load(); n != 0 {
		t.Fatalf("探活不应发起取接入点请求，实际 %d 次", n)
	}
}
