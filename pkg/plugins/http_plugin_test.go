package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/open-dingtalk/dingtalk-stream-sdk-go/payload"
	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
	v1 "github.com/open-dingtalk/ipaas-agent/pkg/plugins/v1"
	"github.com/spf13/viper"
)

func httpFrame(t *testing.T, version string, request v1.HTTPRequest) *v1.DFWrap {
	t.Helper()
	var data interface{}
	if version == "1.0" {
		data = v1.IPaaSAgentProtocol{Headers: v1.Headers{SpecVersion: version, Type: "http"}, Body: v1.Body{HTTPRequest: request}}
	} else {
		data = map[string]interface{}{"specVersion": version, "pluginName": "http_plugin", "data": request}
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return &v1.DFWrap{DataFrame: &payload.DataFrame{Data: string(encoded)}}
}

// v1.0 经 NewSuccessDataFrameResponseV1 兼容旧服务端：response 是字符串化的 HTTPResponse；v2.0 仍是对象
func decodeHTTPResponse(t *testing.T, data, version string) v1.HTTPResponse {
	t.Helper()
	var callback struct {
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal([]byte(data), &callback); err != nil {
		t.Fatal(err)
	}
	raw := callback.Response
	if version == "1.0" {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatal(err)
		}
		raw = json.RawMessage(s)
	}
	var resp v1.HTTPResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func initHTTPTestPlugin(t *testing.T) *HTTPPlugin {
	t.Helper()
	viper.Reset()
	viper.Set("plugins.http.allow_targets", []string{"127.0.0.1"})
	p := NewHTTPPlugin()
	if err := p.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		viper.Reset()
		if err := v1.ReloadHTTPPolicy(); err != nil {
			t.Error(err)
		}
	})
	return p
}

func TestHTTPPluginProtocolsAndPolicyReload(t *testing.T) {
	p := initHTTPTestPlugin(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.Header.Get("X-Example") != "value" || string(body) != "payload" {
			t.Error("request method, header or body changed")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer server.Close()
	for _, version := range []string{"1.0", "2.0"} {
		t.Run(version, func(t *testing.T) {
			request := v1.HTTPRequest{Method: http.MethodPost, URL: server.URL, Headers: map[string]string{"X-Example": "value"}, Body: "payload", Timeout: 2000}
			response, err := p.HandleMessage(context.Background(), httpFrame(t, version, request))
			if err != nil || response == nil {
				t.Fatalf("normal request failed: %v", err)
			}
			httpResp := decodeHTTPResponse(t, response.Data, version)
			if httpResp.StatusCode != http.StatusOK {
				t.Fatalf("unexpected response: %s", response.Data)
			}
			viper.Set("plugins.http.allow_targets", []string{"10.0.0.1"})
			if err := p.Init(); err != nil {
				t.Fatal(err)
			}
			if _, err := p.HandleMessage(context.Background(), httpFrame(t, version, request)); err == nil {
				t.Fatal("revoked target still accepted")
			}
			viper.Set("plugins.http.allow_targets", []string{"127.0.0.1"})
			if err := p.Init(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHTTPPluginSecretsNotLoggedOrReturned(t *testing.T) {
	p := initHTTPTestPlugin(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "://review-location-marker")
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for _, version := range []string{"1.0", "2.0"} {
		for _, target := range []string{server.URL, closed.URL, "http://10.0.0.1"} {
			t.Run(version+"/"+target, func(t *testing.T) {
				var output bytes.Buffer
				previous := logger.Log1.Out
				logger.Log1.SetOutput(&output)
				defer logger.Log1.SetOutput(previous)
				rawURL := strings.Replace(target, "http://", "http://user:review-password-marker@", 1) + "/api?access_token=review-token-marker"
				response, err := p.HandleMessage(context.Background(), httpFrame(t, version, v1.HTTPRequest{Method: http.MethodGet, URL: rawURL, Timeout: 2000}))
				if err == nil {
					t.Fatal("expected request failure")
				}
				observed := output.String() + err.Error()
				if response != nil {
					encoded, _ := json.Marshal(response)
					observed += string(encoded)
				}
				for _, secret := range []string{"review-password-marker", "review-token-marker", "review-location-marker"} {
					if strings.Contains(observed, secret) {
						t.Fatalf("request failure exposed %s", secret)
					}
				}
			})
		}
	}
}

func TestHTTPPluginMalformedTrailerSafe(t *testing.T) {
	p := initHTTPTestPlugin(t)
	const secret = "review-trailer-marker"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, err = io.WriteString(conn, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n1\r\nx\r\n0\r\n/api?access_token="+secret+"\r\n\r\n")
		if err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	probe, err := server.Client().Get(server.URL)
	if err != nil {
		t.Fatal("fixture must reach body parsing:", err)
	}
	_, readErr := io.ReadAll(probe.Body)
	probe.Body.Close()
	if readErr == nil || !strings.Contains(readErr.Error(), secret) {
		t.Fatal("fixture must produce a body read error containing the secret")
	}
	for _, version := range []string{"1.0", "2.0"} {
		t.Run(version, func(t *testing.T) {
			var output bytes.Buffer
			previous := logger.Log1.Out
			logger.Log1.SetOutput(&output)
			defer logger.Log1.SetOutput(previous)
			response, err := p.HandleMessage(context.Background(), httpFrame(t, version, v1.HTTPRequest{Method: http.MethodGet, URL: server.URL, Timeout: 2000}))
			if err == nil {
				t.Fatal("malformed trailer must fail the request")
			}
			observed := output.String() + err.Error()
			if response != nil {
				encoded, marshalErr := json.Marshal(response)
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				observed += string(encoded)
			}
			if strings.Contains(observed, secret) {
				t.Fatal("body read error exposed the trailer secret")
			}
		})
	}
}

func TestHTTPPluginInvalidPolicyPreservesPrevious(t *testing.T) {
	p := initHTTPTestPlugin(t)
	viper.Set("plugins.http.allow_targets", map[string]interface{}{"host": "10.0.0.1"})
	if err := p.Init(); err == nil {
		t.Fatal("malformed policy must fail initialization")
	}
	if err := v1.CheckTargetAllowed(context.Background(), "http://127.0.0.1"); err != nil {
		t.Fatal("last valid policy was discarded")
	}
	if err := v1.CheckTargetAllowed(context.Background(), "http://10.0.0.1"); err == nil {
		t.Fatal("malformed policy expanded private-network access")
	}
}

// stubRoutedPlugin 是二级路由的目标插件替身，只记录被调用的次数。
type stubRoutedPlugin struct{ calls atomic.Int32 }

func (s *stubRoutedPlugin) Init() error  { return nil }
func (s *stubRoutedPlugin) Close() error { return nil }
func (s *stubRoutedPlugin) HandleMessage(context.Context, *v1.DFWrap) (*payload.DataFrameResponse, error) {
	s.calls.Add(1)
	return v1.NewSuccessDataFrameResponse(map[string]interface{}{"routed": true}), nil
}

// v1 协议的二级路由头（x-ipaas-plugin-name）指向 HTTP 插件自己时，按普通 HTTP 请求处理。
// 此前会带着同一帧重入 handleV1 无限递归，栈溢出后整个网关进程退出——一条报文就能打挂网关；
// 插件管理器未注入时则是空指针 panic。
func TestHTTPPluginV1SecondaryRouting(t *testing.T) {
	p := initHTTPTestPlugin(t)
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "direct")
	}))
	defer server.Close()

	call := func(t *testing.T, pluginName string) v1.HTTPResponse {
		t.Helper()
		request := v1.HTTPRequest{
			Method: http.MethodGet, URL: server.URL, Timeout: 2000,
			Headers: map[string]string{"X-Ipaas-Plugin-Name": pluginName},
		}
		response, err := p.HandleMessage(context.Background(), httpFrame(t, "1.0", request))
		if err != nil || response == nil {
			t.Fatalf("请求失败: %v", err)
		}
		return decodeHTTPResponse(t, response.Data, "1.0")
	}

	t.Run("插件管理器未注入", func(t *testing.T) {
		before := hits.Load()
		if resp := call(t, p.Name); resp.Body != "direct" || hits.Load() != before+1 {
			t.Fatalf("应按普通 HTTP 请求处理, got %+v", resp)
		}
	})

	stub := &stubRoutedPlugin{}
	pm := NewPluginManager()
	pm.RegisterPlugin(p.Name, p)
	pm.RegisterPlugin("stub_plugin", stub)
	p.pm = pm

	t.Run("指向 HTTP 插件自己", func(t *testing.T) {
		before := hits.Load()
		if resp := call(t, p.Name); resp.Body != "direct" || hits.Load() != before+1 {
			t.Fatalf("应按普通 HTTP 请求处理且只发一次, got %+v hits=%d", resp, hits.Load()-before)
		}
	})
	t.Run("指向不存在的插件", func(t *testing.T) {
		before := hits.Load()
		if resp := call(t, "no_such_plugin"); resp.Body != "direct" || hits.Load() != before+1 {
			t.Fatalf("应按普通 HTTP 请求处理, got %+v", resp)
		}
	})
	t.Run("指向其他插件时仍走二级路由", func(t *testing.T) {
		before := hits.Load()
		resp := call(t, "stub_plugin")
		if stub.calls.Load() != 1 || hits.Load() != before {
			t.Fatalf("应只调用目标插件, stub=%d http=%d", stub.calls.Load(), hits.Load()-before)
		}
		if resp.Body != `{"routed":true}` {
			t.Fatalf("目标插件的响应应放进 body, got %+v", resp)
		}
	})
}

// 两条协议路径失败时，本地日志都要带上可排查的原因和目标；回传给调用方的文案保持固定，
// URL 里的账号、密码、token 两边都不能出现。
func TestHTTPPluginFailureLogsCause(t *testing.T) {
	p := initHTTPTestPlugin(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // 端口已关闭，建连会立刻得到 connection refused

	for _, version := range []string{"1.0", "2.0"} {
		t.Run(version, func(t *testing.T) {
			output := captureDatabaseLogs(t)
			rawURL := "http://user:review-password-marker@" + addr + "/api?access_token=review-token-marker"
			_, err := p.HandleMessage(context.Background(), httpFrame(t, version, v1.HTTPRequest{Method: http.MethodGet, URL: rawURL, Timeout: 2000}))
			if err == nil || err.Error() != "HTTP 请求失败" {
				t.Fatalf("回传文案应保持固定, got %v", err)
			}
			logged := output.String()
			for _, want := range []string{"connection refused", "网络错误: op=dial", `target="http://` + addr + `"`} {
				if !strings.Contains(logged, want) {
					t.Fatalf("本地日志缺少 %q:\n%s", want, logged)
				}
			}
			for _, secret := range []string{"review-password-marker", "review-token-marker"} {
				if strings.Contains(logged, secret) {
					t.Fatalf("本地日志泄露了 %s:\n%s", secret, logged)
				}
			}
		})
	}
}
