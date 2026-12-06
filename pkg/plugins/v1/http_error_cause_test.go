package v1

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
)

// captureHTTPLog 把 Log1 的输出接到内存里，用来断言本地日志里写了什么、没写什么。
func captureHTTPLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	previous := logger.Log1.Out
	logger.Log1.SetOutput(&output)
	t.Cleanup(func() { logger.Log1.SetOutput(previous) })
	return &output
}

// closedLoopbackPort 返回一个刚刚关闭的本机端口：对它建连会立刻得到 connection refused。
func closedLoopbackPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	ln.Close()
	return port
}

func TestTargetForLog(t *testing.T) {
	cases := map[string]string{
		"http://user:review-password-marker@10.0.0.1:8080/api?access_token=review-token-marker": "http://10.0.0.1:8080",
		"https://erp.internal/path/with/review-path-marker":                                     "https://erp.internal",
		"http://[fd00::1]:8080/x": "http://[fd00::1]:8080",
		"not a url":               "（无法解析的 URL）",
		"://review-token-marker":  "（无法解析的 URL）",
		"":                        "（无法解析的 URL）",
	}
	for rawURL, want := range cases {
		got := TargetForLog(rawURL)
		if got != want {
			t.Errorf("TargetForLog(%q) = %q, want %q", rawURL, got, want)
		}
		if strings.Contains(got, "marker") {
			t.Errorf("TargetForLog(%q) 泄露了 URL 里的敏感部分: %q", rawURL, got)
		}
	}
}

// 归类只认错误类型：认不出的类型、以及文本里可能回显 URL / 请求内容的错误，原文一个字都不能进日志。
func TestHTTPErrorCauseNeverEchoesFreeText(t *testing.T) {
	const marker = "review-token-marker"
	for name, err := range map[string]error{
		"url.Error 带账号密码与 token":  &url.Error{Op: "Get", URL: "http://user:" + marker + "@host/?token=" + marker, Err: errors.New("boom " + marker)},
		"重定向 Location 解析失败":       &url.Error{Op: "Get", URL: "http://host", Err: fmt.Errorf("failed to parse Location header %q", marker)},
		"非法 method":               fmt.Errorf("net/http: invalid method %q", marker),
		"嵌套 url.Error":            &url.Error{Op: "Get", URL: "http://a/" + marker, Err: &url.Error{Op: "parse", URL: marker, Err: errors.New(marker)}},
		"SanitizeHTTPError 包过的错误": SanitizeHTTPError(&url.Error{Op: "Get", URL: "http://host/?k=" + marker, Err: errors.New(marker)}),
	} {
		cause := HTTPErrorCause(err)
		if strings.Contains(cause, marker) {
			t.Errorf("%s: 归类结果回显了原始文本: %q", name, cause)
		}
		if !strings.Contains(cause, "未归类的错误") {
			t.Errorf("%s: 认不出的错误应只记类型名, got %q", name, cause)
		}
	}
	if got := HTTPErrorCause(nil); got != "" {
		t.Errorf("nil 错误应返回空串, got %q", got)
	}
}

func TestHTTPErrorCauseSyntheticTypes(t *testing.T) {
	dnsErr := &net.DNSError{Err: "no such host", Name: "erp.internal", IsNotFound: true}
	cases := []struct {
		name string
		err  error
		want []string
	}{
		{"超时", &url.Error{Op: "Get", URL: "http://h", Err: context.DeadlineExceeded}, []string{"超过本次调用的超时时间"}},
		{"取消", &url.Error{Op: "Get", URL: "http://h", Err: context.Canceled}, []string{"请求被取消"}},
		{"DNS", &url.Error{Op: "Get", URL: "http://h", Err: dnsErr}, []string{"DNS 解析失败", "host=erp.internal", "notFound=true"}},
		{
			"解析失败带底层原因",
			&url.Error{Op: "Get", URL: "http://h", Err: &targetError{message: "LOCAL_AGENT_TARGET_FORBIDDEN: 无法解析目标主机 erp.internal", cause: dnsErr}},
			[]string{"LOCAL_AGENT_TARGET_FORBIDDEN: 无法解析目标主机 erp.internal", "底层原因: DNS 解析失败", "notFound=true"},
		},
		{"策略拒绝", &url.Error{Op: "Get", URL: "http://h", Err: errors.New("LOCAL_AGENT_TARGET_FORBIDDEN: 建连目标 127.0.0.1 非私网地址")}, []string{"建连目标 127.0.0.1 非私网地址"}},
		{"对端提前断开", &url.Error{Op: "Get", URL: "http://h", Err: io.EOF}, []string{"对端在返回完整响应前关闭了连接"}},
		{"响应体读到一半断开", io.ErrUnexpectedEOF, []string{"对端在返回完整响应前关闭了连接"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// 原始错误与 SanitizeHTTPError 包过的错误必须归到同一类：两条调用路径各传其一
			for _, err := range []error{c.err, SanitizeHTTPError(c.err)} {
				cause := HTTPErrorCause(err)
				for _, want := range c.want {
					if !strings.Contains(cause, want) {
						t.Fatalf("cause = %q, 缺少 %q", cause, want)
					}
				}
			}
		})
	}
}

// 解析失败带的底层原因只进本地日志，不能改变回传给调用方的文案：
// 解析阶段超时仍然回 LOCAL_AGENT_TARGET_FORBIDDEN，不能被 errors.Is 改判成"HTTP 请求超时"。
func TestTargetErrorCauseDoesNotChangeResponseMessage(t *testing.T) {
	const message = "LOCAL_AGENT_TARGET_FORBIDDEN: 无法解析目标主机 erp.internal"
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled} {
		safe := SanitizeHTTPError(&url.Error{Op: "Get", URL: "http://erp.internal", Err: &targetError{message: message, cause: cause}})
		if safe.Error() != message {
			t.Fatalf("回传文案被底层原因 %v 改写: %q", cause, safe.Error())
		}
	}
}

// 用真实的失败走一遍：返回给调用方的仍是固定文案，本地日志里能分出连接被拒、证书不被信任、
// 协议写错、超时、域名解析不到，并且不含 URL 里的账号、密码、token。
func TestHandleHTTPRequestFailureLogsDistinctCause(t *testing.T) {
	allowLoopback(t)

	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			time.Sleep(500 * time.Millisecond)
		}
		fmt.Fprint(w, "ok")
	}))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer secure.Close()

	withSecrets := func(base string) string {
		return strings.Replace(base, "://", "://user:review-password-marker@", 1) + "?access_token=review-token-marker"
	}
	cases := []struct {
		name        string
		url         string
		timeout     int
		wantMessage string
		wantInLog   []string
	}{
		{
			name:        "连接被拒",
			url:         withSecrets("http://127.0.0.1:" + closedLoopbackPort(t) + "/api"),
			timeout:     2000,
			wantMessage: "HTTP 请求失败",
			wantInLog:   []string{"网络错误: op=dial", "connection refused", "target=\"http://127.0.0.1:"},
		},
		{
			name:        "证书不被信任",
			url:         withSecrets(secure.URL + "/api"),
			timeout:     2000,
			wantMessage: "HTTP 请求失败",
			wantInLog:   []string{"TLS 证书校验失败", "target=\"https://127.0.0.1:"},
		},
		{
			name:        "https 打到明文端口",
			url:         withSecrets(strings.Replace(plain.URL, "http://", "https://", 1) + "/api"),
			timeout:     2000,
			wantMessage: "HTTP 请求失败",
			wantInLog:   []string{"明文 HTTP 响应"},
		},
		{
			name:        "超时",
			url:         withSecrets(plain.URL + "/slow"),
			timeout:     100,
			wantMessage: "HTTP 请求超时",
			wantInLog:   []string{"超过本次调用的超时时间"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			output := captureHTTPLog(t)
			_, err := HandleHTTPRequest(context.Background(), HTTPRequest{Method: http.MethodGet, URL: c.url, Timeout: c.timeout})
			if err == nil {
				t.Fatal("期望请求失败")
			}
			if err.Error() != c.wantMessage {
				t.Fatalf("回传文案应保持固定, got %q, want %q", err.Error(), c.wantMessage)
			}
			logged := output.String()
			for _, want := range c.wantInLog {
				if !strings.Contains(logged, want) {
					t.Fatalf("本地日志缺少 %q:\n%s", want, logged)
				}
			}
			for _, secret := range []string{"review-password-marker", "review-token-marker"} {
				if strings.Contains(logged+err.Error(), secret) {
					t.Fatalf("日志或回传文案泄露了 %s:\n%s", secret, logged)
				}
			}
		})
	}
}

func TestHandleHTTPRequestDNSFailureLogsCause(t *testing.T) {
	resetAllowTargets(t)
	origLookup := lookupIP
	t.Cleanup(func() { lookupIP = origLookup })
	lookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	if err := ReloadHTTPPolicy(); err != nil {
		t.Fatal(err)
	}

	output := captureHTTPLog(t)
	_, err := HandleHTTPRequest(context.Background(), HTTPRequest{
		Method: http.MethodGet, URL: "http://user:review-password-marker@erp.internal/api?access_token=review-token-marker", Timeout: 2000,
	})
	if err == nil || err.Error() != "LOCAL_AGENT_TARGET_FORBIDDEN: 无法解析目标主机 erp.internal" {
		t.Fatalf("回传文案应保持不变, got %v", err)
	}
	logged := output.String()
	for _, want := range []string{"DNS 解析失败", "host=erp.internal", "notFound=true", "target=\"http://erp.internal\""} {
		if !strings.Contains(logged, want) {
			t.Fatalf("本地日志缺少 %q:\n%s", want, logged)
		}
	}
	if strings.Contains(logged, "marker") {
		t.Fatalf("日志泄露了 URL 里的凭据:\n%s", logged)
	}
}
