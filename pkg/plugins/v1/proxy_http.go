package v1

import (
	"context"
	"net/http"
	"strings"

	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
)

type HTTPRequest struct {
	Headers     map[string]string `json:"headers,omitempty"`
	Method      string            `json:"method,omitempty"`
	Body        string            `json:"body,omitempty"`
	ContentType string            `json:"contentType,omitempty"`
	URL         string            `json:"url,omitempty"`
	// Timeout 单位毫秒，0/缺省按默认 10s，上限 55s
	Timeout int `json:"timeout,omitempty"`
}

type HTTPResponse struct {
	Status     string            `json:"status,omitempty"`
	StatusCode int               `json:"statusCode,omitempty"`
	Proto      string            `json:"proto,omitempty"`
	Header     map[string]string `json:"header,omitempty"`
	Body       string            `json:"body,omitempty"`
	// 新版
	Headers map[string]string `json:"headers,omitempty"`
	Content interface{}       `json:"content,omitempty"`
}

var httpClient = NewPolicyHTTPClient()

// LogHTTPFailure 把一次 HTTP 调用的失败原因写进本地日志，v1 / v2 两条路径共用。
// 回传给调用方的仍是 SanitizeHTTPError 的固定文案；这里记的是 HTTPErrorCause 归类后的原因
// 和目标的 scheme://host，两者都不含凭据。
func LogHTTPFailure(stage, rawURL string, err error) {
	logger.Log1.WithFields(map[string]interface{}{
		"target": TargetForLog(rawURL),
		"cause":  HTTPErrorCause(err),
	}).Error(stage)
}

func parseHTTPAgentResponse(resp *http.Response, respv1 *HTTPResponse) error {
	body, err := ReadLimitedBody(resp.Body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	logger.Log1.Infof("HTTP 请求成功: status=%d bodyBytes=%d", resp.StatusCode, len(body))
	respv1.Status = resp.Status
	respv1.StatusCode = resp.StatusCode
	respv1.Proto = resp.Proto
	respv1.Header = make(map[string]string)
	for k, v := range resp.Header {
		respv1.Header[k] = strings.Join(v, ",")
	}
	respv1.Body = string(body)
	return nil
}

func HandleHTTPRequest(ctx context.Context, ipaasHTTPRequest HTTPRequest) (*HTTPResponse, error) {
	reqCtx, cancel := context.WithTimeout(ctx, NormalizeHTTPTimeout(ipaasHTTPRequest.Timeout))
	defer cancel()

	body := strings.NewReader(ipaasHTTPRequest.Body)
	request, err := http.NewRequestWithContext(reqCtx, ipaasHTTPRequest.Method, ipaasHTTPRequest.URL, body)
	if err != nil {
		LogHTTPFailure("构造 HTTP 请求失败", ipaasHTTPRequest.URL, err)
		return nil, SanitizeHTTPError(err)
	}

	for key, value := range ipaasHTTPRequest.Headers {
		request.Header.Set(key, value)
	}
	request.Header.Set("Content-Type", "application/json")
	if ipaasHTTPRequest.ContentType != "" {
		request.Header.Set("Content-Type", ipaasHTTPRequest.ContentType)
	}

	response, err := httpClient.Do(request)
	if err != nil {
		LogHTTPFailure("HTTP 请求失败", ipaasHTTPRequest.URL, err)
		return nil, SanitizeHTTPError(err)
	}
	defer response.Body.Close()
	var m HTTPResponse // HTTPResponse
	err = parseHTTPAgentResponse(response, &m)
	if err != nil {
		LogHTTPFailure("读取 HTTP 响应失败", ipaasHTTPRequest.URL, err)
		return nil, err
	}
	return &m, err
}
