package v1

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// stubLookup 把域名解析换成给定结果，并重建策略让它生效（策略在构造时捕获 lookupIP）。
// IP 字面量保持原样返回，与真实实现一致。
func stubLookup(t *testing.T, resolve func(host string) ([]net.IP, error)) {
	t.Helper()
	original := lookupIP
	t.Cleanup(func() { lookupIP = original })
	lookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
		if ip := net.ParseIP(host); ip != nil {
			return []net.IP{ip}, nil
		}
		return resolve(host)
	}
	if err := ReloadHTTPPolicy(); err != nil {
		t.Fatal(err)
	}
}

func parseIPs(addrs ...string) []net.IP {
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		ips = append(ips, net.ParseIP(a))
	}
	return ips
}

// 默认模式（未配置 allow_targets）：域名解析出多个地址时，任一地址在私网段内即放行，
// 与白名单模式、建连阶段同口径。此前要求全部地址通过，双栈域名（内网 A 记录 + 公网 AAAA 记录）会被整体拒绝。
func TestCheckTargetAllowedDefaultModeAnyAddressPasses(t *testing.T) {
	resetAllowTargets(t)
	cases := []struct {
		name     string
		resolved []net.IP
		wantErr  string // 空串表示应放行
	}{
		{"双栈：内网 A 记录 + 公网 AAAA 记录", parseIPs("10.1.2.3", "2408:4000::1"), ""},
		{"公网地址排在前面", parseIPs("2408:4000::1", "10.1.2.3"), ""},
		{"全部内网", parseIPs("10.1.2.3", "192.168.1.2"), ""},
		{"只有公网", parseIPs("8.8.8.8"), "建连目标 8.8.8.8 非私网地址"},
		{"全部公网，报第一个地址", parseIPs("8.8.8.8", "2408:4000::1"), "建连目标 8.8.8.8 非私网地址"},
		{"只有回环", parseIPs("127.0.0.1"), "建连目标 127.0.0.1 非私网地址"},
		{"只有元数据", parseIPs("169.254.169.254"), "不允许访问元数据地址"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stubLookup(t, func(string) ([]net.IP, error) { return c.resolved, nil })
			err := CheckTargetAllowed(context.Background(), "http://svc.internal/api")
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("应放行, got %v", err)
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), "LOCAL_AGENT_TARGET_FORBIDDEN") || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("want LOCAL_AGENT_TARGET_FORBIDDEN ... %s, got %v", c.wantErr, err)
			}
		})
	}

	t.Run("解析失败", func(t *testing.T) {
		stubLookup(t, func(host string) ([]net.IP, error) {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		})
		err := CheckTargetAllowed(context.Background(), "http://svc.internal/api")
		if err == nil || err.Error() != "LOCAL_AGENT_TARGET_FORBIDDEN: 无法解析目标主机 svc.internal" {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("解析结果为空", func(t *testing.T) {
		stubLookup(t, func(string) ([]net.IP, error) { return nil, nil })
		err := CheckTargetAllowed(context.Background(), "http://svc.internal/api")
		if err == nil || err.Error() != "LOCAL_AGENT_TARGET_FORBIDDEN: 无法解析目标主机 svc.internal" {
			t.Fatalf("got %v", err)
		}
	})
}

// DNS 重绑定：预检时域名解析到内网地址，真正建连时再解析已经换成回环 / 公网 / 元数据地址。
// 建连阶段必须对实际要连的地址重新校验并拒绝，请求不能到达对端。
//
// 这是整套目标策略里唯一挡得住重绑定的一环：预检和建连是两次独立解析，只做预检等于没做。
func TestPolicyClientRejectsDNSRebindingAtDial(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, "reached")
	}))
	defer server.Close()
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())

	cases := []struct {
		name         string
		allowTargets []string
		reboundTo    string
		wantErr      string // 空串表示应成功
	}{
		{"默认模式，换成回环", nil, "127.0.0.1", "建连目标 127.0.0.1 非私网地址"},
		{"默认模式，换成公网", nil, "203.0.113.9", "建连目标 203.0.113.9 非私网地址"},
		{"默认模式，换成元数据", nil, "169.254.169.254", "不允许访问元数据地址"},
		{"域名白名单，换成回环", []string{"rebind.internal"}, "127.0.0.1", "建连目标 127.0.0.1 不在白名单内"},
		{"域名白名单，换成公网", []string{"rebind.internal"}, "203.0.113.9", "建连目标 203.0.113.9 不在白名单内"},
		{"网段白名单，换成回环", []string{"10.0.0.0/8"}, "127.0.0.1", "建连目标 127.0.0.1 不在白名单内"},
		{"全放行网段也不放元数据", []string{"0.0.0.0/0"}, "169.254.169.254", "不允许访问元数据地址"},
		// 对照组：换成的地址本身就在白名单里时请求能到达对端，证明上面几组的"未到达"不是夹具连不通造成的
		{"对照：换成的地址在白名单内", []string{"rebind.internal", "127.0.0.1"}, "127.0.0.1", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resetAllowTargets(t)
			var rebound atomic.Bool
			stubLookup(t, func(string) ([]net.IP, error) {
				if rebound.Load() {
					return parseIPs(c.reboundTo), nil
				}
				return parseIPs("10.1.2.3"), nil
			})
			setAllowTargets(t, c.allowTargets)

			// GetConn 在预检通过之后、建连之前触发：以它为界切换解析结果，
			// 不依赖预检阶段解析了几次（不同白名单形态次数不同）。
			trace := &httptrace.ClientTrace{GetConn: func(string) { rebound.Store(true) }}
			ctx, cancel := context.WithTimeout(httptrace.WithClientTrace(context.Background(), trace), 3*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://rebind.internal:"+port+"/", nil)
			if err != nil {
				t.Fatal(err)
			}
			before := hits.Load()
			resp, err := NewPolicyHTTPClient().Do(req)
			if resp != nil {
				resp.Body.Close()
			}
			if !rebound.Load() {
				t.Fatalf("预检阶段就失败了，没有走到建连，用例无效: %v", err)
			}
			if c.wantErr == "" {
				if err != nil || hits.Load() != before+1 {
					t.Fatalf("对照组应到达对端, err=%v hits=%d", err, hits.Load()-before)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "LOCAL_AGENT_TARGET_FORBIDDEN: "+c.wantErr) {
				t.Fatalf("建连阶段应拒绝重绑定后的地址, got %v", err)
			}
			if hits.Load() != before {
				t.Fatal("被拒绝的请求到达了对端")
			}
			// 回传给调用方的文案保留稳定错误码，不被泛化成"HTTP 请求失败"
			if got := SanitizeHTTPError(err).Error(); got != "LOCAL_AGENT_TARGET_FORBIDDEN: "+c.wantErr {
				t.Fatalf("回传文案 = %q", got)
			}
		})
	}
}

// 一个域名解析出多个地址，有的被策略拒绝、有的放行但连不上时，
// 要把真实的拨号错误（连接被拒）还给调用方，不能被另一个地址的"不在白名单内"盖掉。
func TestPolicyDialReturnsDialErrorOverPolicyError(t *testing.T) {
	resetAllowTargets(t)
	dial := func(t *testing.T, resolved []net.IP, port string) (net.Conn, error) {
		t.Helper()
		stubLookup(t, func(string) ([]net.IP, error) { return resolved, nil })
		setAllowTargets(t, []string{"127.0.0.1"})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return currentHTTPPolicy.Load().transport.DialContext(ctx, "tcp", net.JoinHostPort("svc.internal", port))
	}

	for _, order := range [][]string{{"8.8.8.8", "127.0.0.1"}, {"127.0.0.1", "8.8.8.8"}} {
		t.Run("放行地址连不上/"+strings.Join(order, ","), func(t *testing.T) {
			conn, err := dial(t, parseIPs(order...), closedLoopbackPort(t))
			if err == nil {
				conn.Close()
				t.Fatal("端口已关闭，不应连上")
			}
			var opErr *net.OpError
			if !errors.As(err, &opErr) || strings.Contains(err.Error(), "LOCAL_AGENT_TARGET_FORBIDDEN") {
				t.Fatalf("应返回拨号错误, got %T %v", err, err)
			}
			if cause := HTTPErrorCause(err); !strings.Contains(cause, "connection refused") {
				t.Fatalf("日志原因应指向连接被拒, got %q", cause)
			}
		})
	}

	t.Run("没有地址通过策略", func(t *testing.T) {
		conn, err := dial(t, parseIPs("8.8.8.8", "203.0.113.9"), closedLoopbackPort(t))
		if err == nil {
			conn.Close()
			t.Fatal("不应连上")
		}
		if err.Error() != "LOCAL_AGENT_TARGET_FORBIDDEN: 建连目标 8.8.8.8 不在白名单内" {
			t.Fatalf("应返回第一个策略错误, got %v", err)
		}
	})

	t.Run("被拒绝的地址不影响放行地址建连", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		_, port, _ := net.SplitHostPort(ln.Addr().String())
		conn, err := dial(t, parseIPs("8.8.8.8", "127.0.0.1"), port)
		if err != nil {
			t.Fatalf("放行地址应连上, got %v", err)
		}
		conn.Close()
	})

	t.Run("建连目标解析失败", func(t *testing.T) {
		stubLookup(t, func(host string) ([]net.IP, error) {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		})
		_, err := currentHTTPPolicy.Load().transport.DialContext(context.Background(), "tcp", "svc.internal:80")
		if err == nil || err.Error() != "LOCAL_AGENT_TARGET_FORBIDDEN: 无法解析建连目标 svc.internal" {
			t.Fatalf("got %v", err)
		}
		if cause := HTTPErrorCause(err); !strings.Contains(cause, "DNS 解析失败") {
			t.Fatalf("日志原因应带上 DNS 报错, got %q", cause)
		}
	})
}

// 写错的 IP（段值越界、段数不对）不能被当成域名静默接受：
// 那样配置的人以为放行了某个地址，实际这条永远匹配不上。
func TestParseAllowTargetsForms(t *testing.T) {
	valid := []string{
		"10.0.0.1", "10.0.0.0/8", "fd00::1", "fd00::/8", " 10.0.0.1 ",
		"erp.internal", "erp-01.internal", "db1", "10-0-0-1.internal", "1a.2b",
	}
	for _, entry := range valid {
		if _, err := parseAllowTargets([]string{entry}); err != nil {
			t.Errorf("合法条目 %q 被拒绝: %v", entry, err)
		}
	}
	malformedIP := []string{"10.0.0.256", "192.168.1", "1.2.3.4.5", "10.0.0.1.", "999", "10..0.1"}
	for _, entry := range malformedIP {
		_, err := parseAllowTargets([]string{"10.0.0.1", entry})
		if err == nil || !strings.Contains(err.Error(), "allow_targets[1] 看起来是 IPv4 地址但不合法") {
			t.Errorf("写错的 IP %q 应被拒绝并指出位置, got %v", entry, err)
		}
	}
	notHost := []string{"", "*.internal", "erp.internal:8080", "http://erp.internal", "10.0.0.0/99", "erp internal", "-erp.internal"}
	for _, entry := range notHost {
		if _, err := parseAllowTargets([]string{entry}); err == nil {
			t.Errorf("非法条目 %q 被接受", entry)
		}
	}
}
