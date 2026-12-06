package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"github.com/open-dingtalk/dingtalk-stream-sdk-go/payload"
	"github.com/open-dingtalk/ipaas-agent/pkg/logger"
	v1 "github.com/open-dingtalk/ipaas-agent/pkg/plugins/v1"
)

var sharedHTTPClient = v1.NewPolicyHTTPClient()

// headerKeys 只记录头名称，不落鉴权头的值
func headerKeys(headers map[string]string) []string {
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	return keys
}

type HTTPPlugin struct {
	// 可以有插件自己的配置
	pm   *PluginManager
	Name string
}

func NewHTTPPlugin() *HTTPPlugin {
	return &HTTPPlugin{
		Name: "http_plugin",
	}
}

func (p *HTTPPlugin) Init() error {
	if err := v1.ReloadHTTPPolicy(); err != nil {
		return err
	}
	logger.Log1.WithField("plugin", p.Name).Info("HTTP插件已初始化")
	return nil
}

func (p *HTTPPlugin) HandleMessage(ctx context.Context, df *v1.DFWrap) (*payload.DataFrameResponse, error) {
	// 初始化 Data
	dataVersion := df.GetDataVersion()
	switch dataVersion {
	case "1.0":
		return p.handleV1(ctx, df)
	case "2.0":
		return p.handleV2(ctx, df)
	default:
		return nil, fmt.Errorf("不支持的 dataVersion: %s", dataVersion)
	}
}

func getResponseBodyStr(response interface{}) (string, error) {
	switch v := response.(type) {
	case string:
		return v, nil
	case []byte:
		return string(v), nil
	default:
		// 尝试 JSON 序列化
		data, err := json.Marshal(v)
		if err != nil {
			return "", fmt.Errorf("序列化响应失败: %v", err)
		}
		return string(data), nil
	}
}

// v1 协议兼容代码，兼容 HTTP 代理和插件
func (p *HTTPPlugin) handleV1(ctx context.Context, df *v1.DFWrap) (*payload.DataFrameResponse, error) {
	dataModel := df.GetDataModelV1()
	if dataModel == nil {
		err := fmt.Errorf("解析 v1 协议数据失败")
		return payload.NewErrorDataFrameResponse(err), err
	}

	// 二次路由插件
	for k, v := range dataModel.Body.HTTPRequest.Headers {
		if strings.ToLower(k) == "x-ipaas-plugin-name" {
			pluginName := v
			if p.pm == nil {
				break
			}
			plugin, exists := p.pm.GetPlugin(pluginName)
			// 指向本插件自己时按普通 HTTP 请求处理：继续走二级路由会带着同一帧重入 handleV1，
			// 无限递归直到栈溢出、整个进程崩溃。
			if !exists || plugin == Plugin(p) {
				break
			}

			r, err := plugin.HandleMessage(ctx, df)
			if err != nil {
				return payload.NewErrorDataFrameResponse(err), err
			}

			// 转换为 http 的响应
			resp, err := v1.GetResponseFromDataFrameResponse(r)
			if err != nil {
				return payload.NewErrorDataFrameResponse(err), err
			}

			bodyStr, err := getResponseBodyStr(resp)
			if err != nil {
				return payload.NewErrorDataFrameResponse(err), err
			}
			resp = &v1.HTTPResponse{
				StatusCode: r.Code,
				Status:     http.StatusText(r.Code),
				Proto:      "HTTP/1.1",
				Body:       bodyStr,
			}
			return v1.NewSuccessDataFrameResponseV1(resp), nil
		}
	}

	// 正常 http 请求
	resp, err := v1.HandleHTTPRequest(ctx, dataModel.Body.HTTPRequest)
	if err != nil {
		return payload.NewErrorDataFrameResponse(err), err
	}
	return v1.NewSuccessDataFrameResponseV1(resp), nil
}

// v2 仅仅处理HTTP请求，插件在外面已经被路由
func (p *HTTPPlugin) handleV2(ctx context.Context, df *v1.DFWrap) (*payload.DataFrameResponse, error) {
	// 处理 v2 版本的逻辑
	logger.Log1.Trace("处理 HTTP 的消息")
	request, err := df.GetPluginDataWithType(reflect.TypeOf(v1.HTTPRequest{}))
	if err != nil {
		return nil, err
	}
	httpRequest := request.(*v1.HTTPRequest)
	logger.Log1.WithFields(map[string]interface{}{
		"method":     httpRequest.Method,
		"timeoutMs":  httpRequest.Timeout,
		"headerKeys": headerKeys(httpRequest.Headers),
	}).Info("收到 HTTP 请求")

	timeout := v1.NormalizeHTTPTimeout(httpRequest.Timeout)
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// 开始HTTP请求
	req, err := http.NewRequestWithContext(reqCtx, httpRequest.Method, httpRequest.URL, strings.NewReader(httpRequest.Body))
	if err != nil {
		v1.LogHTTPFailure("构造 HTTP 请求失败", httpRequest.URL, err)
		return nil, v1.SanitizeHTTPError(err)
	}

	// 设置请求头
	req.Header.Set("Content-Type", httpRequest.ContentType)
	for key, value := range httpRequest.Headers {
		req.Header.Set(key, value)
	}

	// 发送请求（超时由 reqCtx 控制；建连期复核目标 IP）
	resp, err := sharedHTTPClient.Do(req)
	if err != nil {
		v1.LogHTTPFailure("HTTP 请求失败", httpRequest.URL, err)
		return nil, v1.SanitizeHTTPError(err)
	}
	defer resp.Body.Close()

	// 读取响应体（10MB 上限）
	body, err := v1.ReadLimitedBody(resp.Body)
	if err != nil {
		v1.LogHTTPFailure("读取 HTTP 响应失败", httpRequest.URL, err)
		return nil, err
	}

	// 构造响应
	headers := make(map[string]string)
	for k, v := range resp.Header {
		headers[k] = strings.Join(v, ",")
	}

	response := &v1.HTTPResponse{
		StatusCode: resp.StatusCode,
		Headers:    headers,
	}

	var content map[string]interface{}
	if err := json.Unmarshal(body, &content); err != nil {
		response.Content = string(body)
	} else {
		response.Content = content
	}

	return v1.NewSuccessDataFrameResponse(response), nil
}

func (p *HTTPPlugin) Close() error {
	// 关闭插件
	logger.Log1.WithField("plugin", p.Name).Info("插件已关闭")
	return nil
}
