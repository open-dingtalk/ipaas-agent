package v1_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/open-dingtalk/dingtalk-stream-sdk-go/payload"
	v1 "github.com/open-dingtalk/ipaas-agent/pkg/plugins/v1"
	"github.com/stretchr/testify/require"
)

// wrap 用平台下发的原始 JSON 文本构造 DFWrap，和 PluginManager.HandleMessage 的做法一致。
func wrap(data string) *v1.DFWrap {
	return &v1.DFWrap{DataFrame: &payload.DataFrame{Data: data}}
}

// TestDFWrapVersionAndPluginName 固化路由规则：两个协议版本如何识别、插件名如何推导。
// 这些规则决定一条报文落到哪个插件，改错会让整类请求静默走错插件。
func TestDFWrapVersionAndPluginName(t *testing.T) {
	cases := []struct {
		name, data, version, plugin string
	}{
		{"v1 http", `{"headers":{"specVersion":"1.0","type":"http"},"body":{}}`, "1.0", "http_plugin"},
		{"v1 mysql 大小写不敏感", `{"headers":{"specVersion":"1.0","type":"MySQL"},"body":{}}`, "1.0", "proxy_mysql_plugin"},
		{"v1 未知类型回落 http", `{"headers":{"specVersion":"1.0","type":"ftp"},"body":{}}`, "1.0", "http_plugin"},
		{"v1 缺 type 回落 http", `{"headers":{"specVersion":"1.0"},"body":{}}`, "1.0", "http_plugin"},
		{"v2 指定插件", `{"specVersion":"2.0","pluginName":"mysql_plugin","data":{}}`, "2.0", "mysql_plugin"},
		{"v2 缺 pluginName 回落 http", `{"specVersion":"2.0","data":{}}`, "2.0", "http_plugin"},
		// 顶层 specVersion 是 2.0 的标志，即使 headers 里也写了版本也以顶层为准
		{"顶层版本优先于 headers", `{"specVersion":"2.0","pluginName":"version_plugin","headers":{"specVersion":"1.0","type":"mysql"}}`, "2.0", "version_plugin"},
		{"空对象", `{}`, "unknown version", "http_plugin"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			df := wrap(c.data)
			require.Equal(t, c.version, df.GetDataVersion())
			require.Equal(t, c.plugin, df.GetPluginName())
		})
	}
}

// TestDFWrapInvalidDataNeverPanics 固化坏报文的兜底：Data 为空或不是 JSON 时，
// 所有读取方法都要安全返回 nil / 错误，而不是 panic 把整个网关带崩。
func TestDFWrapInvalidDataNeverPanics(t *testing.T) {
	for _, data := range []string{"", "not json", "[1,2,3]", `"just a string"`} {
		t.Run(data, func(t *testing.T) {
			df := wrap(data)
			require.Nil(t, df.GetDataJson())
			require.Nil(t, df.GetDataModelV1())
			require.Equal(t, "unknown version", df.GetDataVersion())
			require.Equal(t, "http_plugin", df.GetPluginName())
			require.Nil(t, df.GetPluginData())
			out, err := df.GetPluginDataWithType(reflect.TypeOf(v1.HTTPRequest{}))
			require.Nil(t, out)
			require.EqualError(t, err, "no data found for version unknown version")
		})
	}
}

// TestDFWrapPluginData 覆盖 GetPluginDataWithType 的四条分支：
// 对象 data 走 marshal/unmarshal，字符串 data 直接 unmarshal，两者各自的失败文案，以及 data 缺失。
func TestDFWrapPluginData(t *testing.T) {
	t.Run("v2 对象 data", func(t *testing.T) {
		df := wrap(`{"specVersion":"2.0","pluginName":"http_plugin","data":{"method":"POST","url":"http://10.0.0.1/api","timeout":1500,"headers":{"X-Trace":"abc"}}}`)
		out, err := df.GetPluginDataWithType(reflect.TypeOf(v1.HTTPRequest{}))
		require.NoError(t, err)
		req := out.(*v1.HTTPRequest)
		require.Equal(t, "POST", req.Method)
		require.Equal(t, "http://10.0.0.1/api", req.URL)
		require.Equal(t, 1500, req.Timeout)
		require.Equal(t, map[string]string{"X-Trace": "abc"}, req.Headers)
	})

	t.Run("v2 字符串 data", func(t *testing.T) {
		df := wrap(`{"specVersion":"2.0","pluginName":"http_plugin","data":"{\"method\":\"GET\",\"url\":\"http://10.0.0.1/\"}"}`)
		out, err := df.GetPluginDataWithType(reflect.TypeOf(v1.HTTPRequest{}))
		require.NoError(t, err)
		require.Equal(t, "GET", out.(*v1.HTTPRequest).Method)
	})

	t.Run("v2 缺 data", func(t *testing.T) {
		df := wrap(`{"specVersion":"2.0","pluginName":"http_plugin"}`)
		require.Nil(t, df.GetPluginData())
		_, err := df.GetPluginDataWithType(reflect.TypeOf(v1.HTTPRequest{}))
		require.EqualError(t, err, "no data found for version 2.0")
	})

	t.Run("v2 data 字段类型不符", func(t *testing.T) {
		df := wrap(`{"specVersion":"2.0","pluginName":"http_plugin","data":{"timeout":"not-a-number"}}`)
		_, err := df.GetPluginDataWithType(reflect.TypeOf(v1.HTTPRequest{}))
		require.ErrorContains(t, err, "unmarshal error")
	})

	t.Run("v2 字符串 data 不是 JSON", func(t *testing.T) {
		df := wrap(`{"specVersion":"2.0","pluginName":"http_plugin","data":"{broken"}`)
		_, err := df.GetPluginDataWithType(reflect.TypeOf(v1.HTTPRequest{}))
		require.ErrorContains(t, err, "unmarshal string error")
	})

	t.Run("v1 从 httpRequest.body 取业务数据", func(t *testing.T) {
		df := wrap(`{"headers":{"specVersion":"1.0","type":"mysql"},"body":{"httpRequest":{"body":"{\"configKey\":\"k1\",\"sql\":\"select 1\"}"}}}`)
		type payloadBody struct {
			ConfigKey string `json:"configKey"`
			SQL       string `json:"sql"`
		}
		out, err := df.GetPluginDataWithType(reflect.TypeOf(payloadBody{}))
		require.NoError(t, err)
		require.Equal(t, &payloadBody{ConfigKey: "k1", SQL: "select 1"}, out.(*payloadBody))
	})

	t.Run("v1 body 为空字符串", func(t *testing.T) {
		df := wrap(`{"headers":{"specVersion":"1.0","type":"http"},"body":{"httpRequest":{"body":""}}}`)
		require.Equal(t, "", df.GetPluginData())
		_, err := df.GetPluginDataWithType(reflect.TypeOf(v1.HTTPRequest{}))
		require.ErrorContains(t, err, "unmarshal string error")
	})
}

// TestDFWrapV1MalformedFrameIsRejectedConsistently 锁住 GetDataModelV1 的修复：
// 平台把本应是对象的字段下发成空字符串（线上出现过的 "headers": ""）时，
// 第一次和之后每一次调用都必须一致地返回 nil。修复前第二次调用会返回一个只解析了一半的对象。
func TestDFWrapV1MalformedFrameIsRejectedConsistently(t *testing.T) {
	df := wrap(`{"headers":{"specVersion":"1.0","type":"http"},"body":{"httpRequest":{"headers":"","url":"http://10.0.0.1/"}}}`)
	require.Equal(t, "1.0", df.GetDataVersion(), "路由用的宽松解析仍能识别版本")
	require.Equal(t, "http_plugin", df.GetPluginName())
	for i := 0; i < 3; i++ {
		require.Nil(t, df.GetDataModelV1(), "第 %d 次调用必须与第一次一致", i+1)
		require.Nil(t, df.DataModelv1, "失败时不能留下半成品对象")
		require.Nil(t, df.GetPluginData())
	}
	_, err := df.GetPluginDataWithType(reflect.TypeOf(v1.HTTPRequest{}))
	require.EqualError(t, err, "no data found for version 1.0")
}

// TestSuccessDataFrameResponses 固化回包格式：v2 回对象，v1 只能回字符串（服务端旧逻辑只认字符串）。
func TestSuccessDataFrameResponses(t *testing.T) {
	t.Run("v2 对象原样回传", func(t *testing.T) {
		resp := v1.NewSuccessDataFrameResponse(map[string]interface{}{"statusCode": 200, "body": "ok"})
		require.Equal(t, 200, resp.Code)
		got, err := v1.GetResponseFromDataFrameResponse(resp)
		require.NoError(t, err)
		require.Equal(t, map[string]interface{}{"statusCode": float64(200), "body": "ok"}, got)
	})

	t.Run("v1 结构体序列化成字符串", func(t *testing.T) {
		resp := v1.NewSuccessDataFrameResponseV1(v1.HTTPResponse{StatusCode: 200, Body: "ok"})
		got, err := v1.GetResponseFromDataFrameResponse(resp)
		require.NoError(t, err)
		text, ok := got.(string)
		require.True(t, ok, "v1 的 response 必须是字符串，实际 %T", got)
		var decoded v1.HTTPResponse
		require.NoError(t, json.Unmarshal([]byte(text), &decoded))
		require.Equal(t, 200, decoded.StatusCode)
		require.Equal(t, "ok", decoded.Body)
	})

	t.Run("v1 字符串直接透传", func(t *testing.T) {
		resp := v1.NewSuccessDataFrameResponseV1("plain text")
		got, err := v1.GetResponseFromDataFrameResponse(resp)
		require.NoError(t, err)
		require.Equal(t, "plain text", got)
	})

	t.Run("回包不是 JSON 时报错", func(t *testing.T) {
		resp := payload.NewSuccessDataFrameResponse()
		resp.Data = "not json"
		_, err := v1.GetResponseFromDataFrameResponse(resp)
		require.Error(t, err)
	})
}

// GetDataJson 与 GetDataModelV1 是同一类缺陷的两个入口：解码失败前已经填进目标的键不能留下来，
// 否则同一条坏报文的路由结论取决于调用次序（首读回落 http_plugin，二读却按 2.0 执行）。
//
// 两类失败都要覆盖，但只有后者能测出"半成品"：纯语法错误（截断的 JSON）在 json.Unmarshal 的
// checkValid 预扫描阶段就被拒，目标根本不会被分配；语法合法、语义失败的报文（例如 1e999 超出
// float64）才会走到"map 已分配、部分键已填好"的路径，直接解到 &df.dataJson 就会把它留给下一次调用。
func TestDFWrapMalformedDataJsonIsRejectedConsistently(t *testing.T) {
	for _, data := range []string{
		// 语法错误：缺最后一个右花括号
		`{"specVersion":"2.0","data":{"pluginName":"http_plugin"}`,
		// 语义错误：数值溢出 float64，此时 specVersion 与 pluginName 都已解析入 map
		`{"specVersion":"2.0","big":1e999,"pluginName":"proxy_mysql_plugin"}`,
	} {
		df := wrap(data)
		for i := 0; i < 3; i++ {
			if got := df.GetDataJson(); got != nil {
				t.Fatalf("第 %d 次 GetDataJson 应返回 nil，实际 %#v", i+1, got)
			}
			if got := df.GetDataVersion(); got != "unknown version" {
				t.Fatalf("第 %d 次版本判定应一致为 unknown version，实际 %q", i+1, got)
			}
			if got := df.GetPluginName(); got != "http_plugin" {
				t.Fatalf("第 %d 次路由应一致回落 http_plugin，实际 %q", i+1, got)
			}
		}
	}
}
