package v1

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
)

func setAllowTargets(t *testing.T, entries []string) {
	t.Helper()
	viper.Set("plugins.http.allow_targets", entries)
	if err := ReloadHTTPPolicy(); err != nil {
		t.Fatal(err)
	}
}

func resetAllowTargets(t *testing.T) {
	t.Helper()
	setAllowTargets(t, nil)
	t.Cleanup(func() { setAllowTargets(t, nil) })
}

func TestNormalizeHTTPTimeout(t *testing.T) {
	cases := []struct {
		name      string
		timeoutMs int
		want      time.Duration
	}{
		{"zero uses default", 0, DefaultHTTPTimeout},
		{"negative uses default", -100, DefaultHTTPTimeout},
		{"milliseconds semantics", 100, 100 * time.Millisecond},
		{"typical value", 5000, 5 * time.Second},
		{"exact cap", 55000, MaxHTTPTimeout},
		{"above cap clamped", 60000, MaxHTTPTimeout},
		{"far above cap clamped", 180000, MaxHTTPTimeout},
		{"huge value no overflow", 1 << 62, MaxHTTPTimeout},
		{"max int no overflow", int(^uint(0) >> 1), MaxHTTPTimeout},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := NormalizeHTTPTimeout(c.timeoutMs); got != c.want {
				t.Fatalf("NormalizeHTTPTimeout(%d) = %v, want %v", c.timeoutMs, got, c.want)
			}
		})
	}
}

func TestReadLimitedBody(t *testing.T) {
	t.Run("small body", func(t *testing.T) {
		body, err := ReadLimitedBody(strings.NewReader("hello"))
		if err != nil || string(body) != "hello" {
			t.Fatalf("got %q, %v", body, err)
		}
	})
	t.Run("exact limit allowed", func(t *testing.T) {
		data := bytes.Repeat([]byte("a"), MaxHTTPResponseBytes)
		body, err := ReadLimitedBody(bytes.NewReader(data))
		if err != nil || len(body) != MaxHTTPResponseBytes {
			t.Fatalf("len=%d err=%v", len(body), err)
		}
	})
	t.Run("over limit rejected", func(t *testing.T) {
		data := bytes.Repeat([]byte("a"), MaxHTTPResponseBytes+1)
		_, err := ReadLimitedBody(bytes.NewReader(data))
		if err == nil || !strings.Contains(err.Error(), "LOCAL_AGENT_RESPONSE_TOO_LARGE") {
			t.Fatalf("want LOCAL_AGENT_RESPONSE_TOO_LARGE, got %v", err)
		}
	})
}

func TestCheckTargetAllowedDefaultPrivateOnly(t *testing.T) {
	resetAllowTargets(t)
	cases := []struct {
		rawURL  string
		allowed bool
	}{
		{"http://10.1.2.3/api", true},
		{"http://192.168.1.10:8080/api", true},
		{"http://172.16.0.1/api", true},
		{"http://172.31.255.255/api", true},
		{"https://[fd00::1]/api", true},
		{"http://172.32.0.1/api", false},
		{"http://8.8.8.8/api", false},
		{"http://169.254.169.254/latest/meta-data", false},
		{"http://169.254.170.23/v2/credentials", false},
		// EKS Pod Identity 的 IPv6 端点落在 fc00::/7 内，不显式拒绝就会被当成私网放行
		{"http://[fd00:ec2::23]/v2/credentials", false},
		{"http://127.0.0.1/api", false},
		{"http://[::1]/api", false},
		{"ftp://10.0.0.1/api", false},
		{"not-a-url", false},
		{"http:///no-host", false},
	}
	for _, c := range cases {
		t.Run(c.rawURL, func(t *testing.T) {
			err := CheckTargetAllowed(context.Background(), c.rawURL)
			if c.allowed && err != nil {
				t.Fatalf("expected allowed, got %v", err)
			}
			if !c.allowed {
				if err == nil || !strings.Contains(err.Error(), "LOCAL_AGENT_TARGET_FORBIDDEN") {
					t.Fatalf("want LOCAL_AGENT_TARGET_FORBIDDEN, got %v", err)
				}
			}
		})
	}
}

func TestCheckTargetAllowedExplicitAllowList(t *testing.T) {
	resetAllowTargets(t)
	setAllowTargets(t, []string{"erp.internal.example", "10.20.0.0/16", "203.0.113.5"})
	cases := []struct {
		rawURL  string
		allowed bool
	}{
		{"http://erp.internal.example/api", true},
		{"http://ERP.INTERNAL.EXAMPLE/api", true},
		{"http://10.20.30.40/api", true},
		{"http://203.0.113.5/api", true},
		{"http://10.21.0.1/api", false},
		{"http://203.0.113.6/api", false},
		{"http://other.internal.example/api", false},
		{"http://10.1.2.3/api", false}, // 私网地址在显式白名单模式下也必须命中白名单
	}
	for _, c := range cases {
		t.Run(c.rawURL, func(t *testing.T) {
			err := CheckTargetAllowed(context.Background(), c.rawURL)
			if c.allowed && err != nil {
				t.Fatalf("expected allowed, got %v", err)
			}
			if !c.allowed && (err == nil || !strings.Contains(err.Error(), "LOCAL_AGENT_TARGET_FORBIDDEN")) {
				t.Fatalf("want LOCAL_AGENT_TARGET_FORBIDDEN, got %v", err)
			}
		})
	}
}

func TestPolicyClientDialControl(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer server.Close()

	doGet := func(t *testing.T) error {
		t.Helper()
		client := NewPolicyHTTPClient()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		return nil
	}

	t.Run("default rejects loopback at dial", func(t *testing.T) {
		resetAllowTargets(t)
		err := doGet(t)
		if err == nil || !strings.Contains(err.Error(), "LOCAL_AGENT_TARGET_FORBIDDEN") {
			t.Fatalf("want dial-time LOCAL_AGENT_TARGET_FORBIDDEN, got %v", err)
		}
	})

	t.Run("explicit ip entry allows loopback", func(t *testing.T) {
		resetAllowTargets(t)
		setAllowTargets(t, []string{"127.0.0.1"})
		if err := doGet(t); err != nil {
			t.Fatalf("expected success, got %v", err)
		}
	})
}

// hostname 白名单条目在建连期只放行「原目标 host 本身 + 私网 IP」，
// 不再因存在任意 hostname 条目就对任意 IP 放行（DNS 重绑定防线）。
func TestCheckIPAllowedHostnameAssociation(t *testing.T) {
	resetAllowTargets(t)
	setAllowTargets(t, []string{"erp.internal.example"})
	ctx := context.Background()

	t.Run("hostname entry does not blanket-allow public ip", func(t *testing.T) {
		err := checkIPAllowed(ctx, "erp.internal.example", net.ParseIP("169.254.169.254"))
		if err == nil || !strings.Contains(err.Error(), "LOCAL_AGENT_TARGET_FORBIDDEN") {
			t.Fatalf("metadata ip must be rejected even with hostname allowlist, got %v", err)
		}
	})
	t.Run("hostname entry allows matching private ip", func(t *testing.T) {
		if err := checkIPAllowed(ctx, "erp.internal.example", net.ParseIP("10.1.2.3")); err != nil {
			t.Fatalf("matching hostname + private ip should pass, got %v", err)
		}
	})
	t.Run("hostname entry rejects mismatched host", func(t *testing.T) {
		err := checkIPAllowed(ctx, "other.internal.example", net.ParseIP("10.1.2.3"))
		if err == nil || !strings.Contains(err.Error(), "LOCAL_AGENT_TARGET_FORBIDDEN") {
			t.Fatalf("non-matching host must be rejected, got %v", err)
		}
	})
}

// 前置校验与建连期同口径：hostname 白名单条目解析到公网/元数据地址时提前拒绝；
// 解析失败交由建连期复核，不在前置校验误杀。
func TestCheckTargetAllowedHostnamePrecheckMatchesDial(t *testing.T) {
	resetAllowTargets(t)
	setAllowTargets(t, []string{"erp.internal.example"})

	origLookup := lookupIP
	t.Cleanup(func() { lookupIP = origLookup })
	stub := func(ips []net.IP, err error) {
		lookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
			if ip := net.ParseIP(host); ip != nil {
				return []net.IP{ip}, nil
			}
			return ips, err
		}
		if err := ReloadHTTPPolicy(); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("hostname resolving to public ip rejected", func(t *testing.T) {
		stub([]net.IP{net.ParseIP("203.0.113.9")}, nil)
		err := CheckTargetAllowed(context.Background(), "http://erp.internal.example/api")
		if err == nil || !strings.Contains(err.Error(), "LOCAL_AGENT_TARGET_FORBIDDEN") {
			t.Fatalf("public resolution must be rejected at pre-check, got %v", err)
		}
	})
	t.Run("hostname resolving to metadata ip rejected", func(t *testing.T) {
		stub([]net.IP{net.ParseIP("169.254.169.254")}, nil)
		err := CheckTargetAllowed(context.Background(), "http://erp.internal.example/api")
		if err == nil || !strings.Contains(err.Error(), "LOCAL_AGENT_TARGET_FORBIDDEN") {
			t.Fatalf("metadata resolution must be rejected at pre-check, got %v", err)
		}
	})
	t.Run("hostname resolving to private ip allowed", func(t *testing.T) {
		stub([]net.IP{net.ParseIP("10.1.2.3")}, nil)
		if err := CheckTargetAllowed(context.Background(), "http://erp.internal.example/api"); err != nil {
			t.Fatalf("private resolution should pass, got %v", err)
		}
	})
	t.Run("mixed resolution with one private ip allowed", func(t *testing.T) {
		stub([]net.IP{net.ParseIP("203.0.113.9"), net.ParseIP("10.1.2.3")}, nil)
		if err := CheckTargetAllowed(context.Background(), "http://erp.internal.example/api"); err != nil {
			t.Fatalf("dial can pick the private ip, pre-check should pass, got %v", err)
		}
	})
	t.Run("resolution failure defers to dial", func(t *testing.T) {
		stub(nil, fmt.Errorf("no such host"))
		if err := CheckTargetAllowed(context.Background(), "http://erp.internal.example/api"); err != nil {
			t.Fatalf("unresolvable host should defer to dial-time check, got %v", err)
		}
	})
}

func TestCloseIdleHTTPConnections(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer server.Close()

	resetAllowTargets(t)
	setAllowTargets(t, []string{"127.0.0.1"})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("request should pass with explicit ip entry, got %v", err)
	}
	resp.Body.Close()

	CloseIdleHTTPConnections()

	// 关闭空闲连接后仍可正常发起新请求
	req2, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	resp2, err := httpClient.Do(req2)
	if err != nil {
		t.Fatalf("request after idle close should pass, got %v", err)
	}
	resp2.Body.Close()
}

// 重定向逐跳重新校验目标：302 跳向白名单外的地址必须被拒绝。
func TestPolicyClientRedirectRevalidation(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "final")
	}))
	defer target.Close()

	var redirectTo string
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTo, http.StatusFound)
	}))
	defer redirector.Close()

	doGet := func(t *testing.T) error {
		t.Helper()
		client := NewPolicyHTTPClient()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, redirector.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		return nil
	}

	t.Run("redirect to forbidden target rejected", func(t *testing.T) {
		resetAllowTargets(t)
		setAllowTargets(t, []string{"127.0.0.1"})
		redirectTo = "http://169.254.169.254/latest/meta-data"
		err := doGet(t)
		if err == nil || !strings.Contains(err.Error(), "LOCAL_AGENT_TARGET_FORBIDDEN") {
			t.Fatalf("redirect to metadata must be rejected, got %v", err)
		}
	})

	t.Run("redirect within allowlist succeeds", func(t *testing.T) {
		resetAllowTargets(t)
		setAllowTargets(t, []string{"127.0.0.1"})
		redirectTo = target.URL
		if err := doGet(t); err != nil {
			t.Fatalf("redirect within allowlist should pass, got %v", err)
		}
	})
}

// 跨主机重定向必须剔除敏感/自定义鉴权头（X-Api-Key 等会被 http.Client 原样复制）；
// 同主机保留，但 https→http 降级同样剔除（Go 复制 Authorization 时只看域名、不看协议）。
func TestStripSensitiveRedirectHeaders(t *testing.T) {
	newReq := func(host string) *http.Request {
		req, err := http.NewRequest(http.MethodGet, "http://"+host+"/path", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Api-Key", "secret-key")
		req.Header.Set("Authorization", "Bearer token")
		req.Header.Set("X-Auth-Token", "t")
		req.Header.Set("Cookie", "session=abc")
		req.Header.Set("X-Api-Secret", "s")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Request-Id", "rid")
		return req
	}

	t.Run("cross host strips credentials keeps benign", func(t *testing.T) {
		req := newReq("10.0.0.2:8080")
		stripSensitiveRedirectHeaders(req, []*http.Request{newReq("10.0.0.1:8080")})
		for _, name := range []string{"X-Api-Key", "Authorization", "X-Auth-Token", "Cookie", "X-Api-Secret"} {
			if req.Header.Get(name) != "" {
				t.Fatalf("header %s must be stripped on cross-host redirect", name)
			}
		}
		if req.Header.Get("Content-Type") != "application/json" || req.Header.Get("X-Request-Id") != "rid" {
			t.Fatal("benign headers must survive cross-host redirect")
		}
	})

	t.Run("same host keeps headers", func(t *testing.T) {
		req := newReq("10.0.0.1:8080")
		stripSensitiveRedirectHeaders(req, []*http.Request{newReq("10.0.0.1:8080")})
		if req.Header.Get("X-Api-Key") != "secret-key" {
			t.Fatal("same-host redirect must keep headers")
		}
	})

	t.Run("different port treated as cross host", func(t *testing.T) {
		req := newReq("10.0.0.1:9090")
		stripSensitiveRedirectHeaders(req, []*http.Request{newReq("10.0.0.1:8080")})
		if req.Header.Get("X-Api-Key") != "" {
			t.Fatal("different port must be treated as cross-host")
		}
	})

	t.Run("same host https to http strips credentials", func(t *testing.T) {
		req := newReq("10.0.0.1:8443")
		initial := newReq("10.0.0.1:8443")
		initial.URL.Scheme = "https"
		stripSensitiveRedirectHeaders(req, []*http.Request{initial})
		for _, name := range []string{"X-Api-Key", "Authorization", "X-Auth-Token", "Cookie", "X-Api-Secret"} {
			if req.Header.Get(name) != "" {
				t.Fatalf("header %s must be stripped on same-host https->http downgrade", name)
			}
		}
		if req.Header.Get("Content-Type") != "application/json" || req.Header.Get("X-Request-Id") != "rid" {
			t.Fatal("benign headers must survive downgrade stripping")
		}
	})

	t.Run("same host http to https keeps headers", func(t *testing.T) {
		req := newReq("10.0.0.1:8443")
		req.URL.Scheme = "https"
		stripSensitiveRedirectHeaders(req, []*http.Request{newReq("10.0.0.1:8443")})
		if req.Header.Get("X-Api-Key") != "secret-key" {
			t.Fatal("upgrade to https must keep headers")
		}
	})

	t.Run("later hops of downgrade chain keep stripping", func(t *testing.T) {
		// https -> http -> http：via[0] 仍是 https，不能因为上一跳也是 http 就把凭据放回去
		req := newReq("10.0.0.1:8080")
		initial := newReq("10.0.0.1:8080")
		initial.URL.Scheme = "https"
		stripSensitiveRedirectHeaders(req, []*http.Request{initial, newReq("10.0.0.1:8080")})
		if req.Header.Get("Authorization") != "" {
			t.Fatal("later hops of a downgrade chain must keep credentials stripped")
		}
	})

	t.Run("client CheckRedirect applies stripping", func(t *testing.T) {
		client := NewPolicyHTTPClient()
		req := newReq("10.0.0.2:8080")
		if err := client.CheckRedirect(req, []*http.Request{newReq("10.0.0.1:8080")}); err != nil {
			t.Fatal(err)
		}
		if req.Header.Get("X-Api-Key") != "" {
			t.Fatal("CheckRedirect must strip credentials on cross-host redirect")
		}
	})

	t.Run("client CheckRedirect strips on downgrade", func(t *testing.T) {
		client := NewPolicyHTTPClient()
		req := newReq("10.0.0.1:8443")
		initial := newReq("10.0.0.1:8443")
		initial.URL.Scheme = "https"
		if err := client.CheckRedirect(req, []*http.Request{initial}); err != nil {
			t.Fatal(err)
		}
		if req.Header.Get("X-Api-Key") != "" {
			t.Fatal("CheckRedirect must strip credentials on same-host downgrade")
		}
	})
}
