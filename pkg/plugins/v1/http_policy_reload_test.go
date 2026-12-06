package v1

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-dingtalk/ipaas-agent/pkg/config"
	"github.com/spf13/viper"
)

func TestPolicyMetadataDenied(t *testing.T) {
	resetAllowTargets(t)
	originalLookup := lookupIP
	t.Cleanup(func() { lookupIP = originalLookup })
	addresses := []string{
		"169.254.169.254", "169.254.170.2", "169.254.170.23", "fd00:ec2::254", "fd00:ec2::23",
		"fd20:ce::254", "100.100.100.200", "169.254.0.23", "168.63.129.16",
	}
	// 名单加了新地址却没补进这里时直接失败，避免新增项没有任何用例覆盖
	if len(addresses) != len(metadataIPs) {
		t.Fatalf("用例覆盖 %d 个元数据地址，名单里有 %d 个", len(addresses), len(metadataIPs))
	}
	for _, address := range addresses {
		t.Run(address, func(t *testing.T) {
			ip := net.ParseIP(address)
			lookupIP = func(context.Context, string) ([]net.IP, error) { return []net.IP{ip}, nil }
			for _, entries := range [][]string{nil, {address}, {"metadata.internal"}, {"0.0.0.0/0", "::/0"}} {
				setAllowTargets(t, entries)
				for _, host := range []string{address, "metadata.internal"} {
					rawURL := "http://" + net.JoinHostPort(host, "80") + "/latest/"
					if err := CheckTargetAllowed(context.Background(), rawURL); err == nil {
						t.Fatalf("metadata allowed for host=%s entries=%v", host, entries)
					}
					if err := checkIPAllowed(context.Background(), host, ip); err == nil {
						t.Fatal("metadata allowed at dial time")
					}
				}
			}
		})
	}
}

func TestReloadHTTPPolicyRejectsInvalidConfig(t *testing.T) {
	resetAllowTargets(t)
	setAllowTargets(t, []string{"10.0.0.1"})
	previous := currentHTTPPolicy.Load()
	for _, value := range []interface{}{
		false, 42, "10.0.0.1", map[string]interface{}{"host": "10.0.0.1"},
		[]interface{}{42}, []string{""}, []string{"10.0.0.0/99"}, []string{"http://private/api"},
		[]string{"10.0.0.256"}, []string{"192.168.1"}, []string{"10.0.0.1", "10.0.0.2."},
	} {
		viper.Set("plugins.http.allow_targets", value)
		if err := ReloadHTTPPolicy(); err == nil {
			t.Fatalf("invalid allowlist type/value %T accepted", value)
		}
		if currentHTTPPolicy.Load() != previous {
			t.Fatal("invalid reload replaced the last valid policy or its connection pool")
		}
		if err := CheckTargetAllowed(context.Background(), "http://10.2.3.4"); err == nil {
			t.Fatal("invalid reload expanded access")
		}
		if err := CheckTargetAllowed(context.Background(), "http://10.0.0.1"); err != nil {
			t.Fatal("invalid reload discarded the working policy")
		}
	}
}

func TestPolicyReloadDoesNotReuseOldPeers(t *testing.T) {
	for _, active := range []bool{false, true} {
		t.Run(fmt.Sprintf("active=%t", active), func(t *testing.T) {
			resetAllowTargets(t)
			started, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 {
					close(started)
					if active {
						<-release
					}
				}
				_, _ = io.WriteString(w, "ok")
			}))
			defer server.Close()
			defer unblock()
			originalLookup := lookupIP
			defer func() { lookupIP = originalLookup }()
			var address atomic.Value
			address.Store("127.0.0.1")
			lookupIP = func(context.Context, string) ([]net.IP, error) {
				return []net.IP{net.ParseIP(address.Load().(string))}, nil
			}
			_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
			rawURL := "http://service.internal:" + port
			setAllowTargets(t, []string{"127.0.0.1"})
			client := NewPolicyHTTPClient()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			fetch := func(client *http.Client) error {
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
				resp, err := client.Do(req)
				if err != nil {
					return err
				}
				_, err = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				return err
			}
			finished := make(chan error, 1)
			go func() { finished <- fetch(client) }()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("initial request did not reach local fixture")
			}
			if !active {
				if err := <-finished; err != nil {
					t.Fatal(err)
				}
			}
			address.Store("127.0.0.2")
			setAllowTargets(t, []string{"127.0.0.2"})
			dialErr := errors.New("new policy dial attempted")
			currentHTTPPolicy.Load().transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
				return nil, dialErr
			}
			if active {
				unblock()
				if err := <-finished; err != nil {
					t.Fatalf("in-flight request should finish under its original policy: %v", err)
				}
			}
			if err := CheckTargetAllowed(ctx, rawURL); err != nil {
				t.Fatalf("new DNS target should pass precheck: %v", err)
			}
			for _, c := range []*http.Client{client, NewPolicyHTTPClient()} {
				if err := fetch(c); !errors.Is(err, dialErr) {
					t.Fatalf("expected a new-policy dial instead of a reused peer, got %v", err)
				}
			}
			if requests.Load() != 1 {
				t.Fatalf("revoked peer received %d requests", requests.Load())
			}
		})
	}
}

func TestPolicySnapshotDuringConfigReload(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	resetAllowTargets(t)
	filename := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(filename, []byte("plugins:\n  http:\n    allow_targets: [10.0.0.1]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	viper.SetConfigFile(filename)
	viper.Set("plugins.http.allow_targets", nil)
	if err := config.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
	if err := ReloadHTTPPolicy(); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if err := config.ReloadConfig(); err != nil {
					t.Error(err)
				}
				if err := ReloadHTTPPolicy(); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	for i := 0; i < 2000; i++ {
		if err := CheckTargetAllowed(context.Background(), "http://10.0.0.1"); err != nil {
			t.Error(err)
		}
	}
	wg.Wait()
}

func TestSanitizeHTTPError(t *testing.T) {
	marker := "review-token-marker"
	for _, err := range []error{
		&url.Error{Op: "Get", URL: "http://user:" + marker + "@host/?token=" + marker, Err: context.DeadlineExceeded},
		&url.Error{Op: "Get", URL: "http://host", Err: fmt.Errorf("failed to parse Location header %q", marker)},
		fmt.Errorf("invalid method %q", marker),
	} {
		safe := SanitizeHTTPError(err)
		if strings.Contains(safe.Error(), marker) {
			t.Fatal("HTTP error exposed a secret")
		}
		if errors.Is(err, context.DeadlineExceeded) && !errors.Is(safe, context.DeadlineExceeded) {
			t.Fatal("timeout error identity was lost")
		}
	}
}

// 各云厂商文档给出的元数据 / 凭据服务地址，独立于生产名单维护。
// 上面的 TestPolicyMetadataDenied 只按长度对齐，能防"名单加了新地址却没补用例"，
// 但防不住"名单本身漏了某个厂商的地址"——漏项时长度依然相等。这里逐个断言必须被拒。
func TestMetadataDenyListCoversDocumentedEndpoints(t *testing.T) {
	documented := []string{
		"169.254.169.254", // AWS / GCP / Azure / OpenStack 通用
		"169.254.170.2",   // AWS ECS 任务凭据
		"fd00:ec2::254",   // AWS IPv6
		"fd20:ce::254",    // GCP IPv6-only 实例
		"100.100.100.200", // 阿里云 ECS
		"169.254.0.23",    // 腾讯云 CVM
		"168.63.129.16",   // Azure WireServer
	}
	for _, address := range documented {
		ip := net.ParseIP(address)
		if ip == nil {
			t.Fatalf("用例里的地址无法解析: %s", address)
		}
		if !isMetadataIP(ip) {
			t.Errorf("%s 是文档确证的元数据地址，但不在拒绝名单里", address)
		}
		// 默认模式下也必须拒：GCP 的 IPv6 地址落在 fc00::/7 内，只靠"非私网"拦不住
		if isPrivateIP(ip) {
			t.Errorf("%s 被判为私网地址，默认模式会放行", address)
		}
	}
}
