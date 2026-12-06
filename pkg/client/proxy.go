package client

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// 与钉钉的长连接分两步建立，两步都要经过 auth.proxy：
//
//  1. 用 net/http 向开放平台取接入点 —— 支持 http / https / socks5 / socks5h 四种代理；
//  2. 用 gorilla/websocket 拨 WebSocket —— 它把代理转给 x/net/proxy：内置 socks5 / socks5h，
//     gorilla 另外注册了 http（走 CONNECT），其余协议一律报 "proxy: unknown scheme"。
//
// 所以 https:// 或 socks4:// 这类写法第一步能过、第二步必挂，表现是"取到了接入点却永远连不上"，
// 很难从报错反推原因，所以在建连之前就拦下来。
// socks5h 是例外：底层两步都能走（x/net/proxy 里与 socks5 同一实现），这里仍然拒绝它，
// 是为了让放行的协议名唯一、报错可预期，属于口径选择而不是技术限制。
const supportedProxyHint = "应形如 http://127.0.0.1:7890 或 socks5://127.0.0.1:1080"

// 下面几条错误文案都是固定的，刻意不带用户填的原串，也不带 url.Parse 的原始错误：
// 代理地址里可以写账号密码（http://user:pass@host:port），而 url.Error 会把整个原串拼进文案，
// 这些错误最后会进 log1.txt 和控制台。
var (
	errProxyMalformed = errors.New("auth.proxy 不是合法的代理地址，" + supportedProxyHint + "（为避免泄露账号密码，不回显原始配置）")
	errProxyNoScheme  = errors.New("auth.proxy 缺少协议前缀或协议无法识别，" + supportedProxyHint)
)

// proxySetting 是校验通过后的代理配置。
type proxySetting struct {
	// address 交给 SDK 使用，可能带账号密码，任何时候都不能写进日志或错误文案。
	address string
	// display 是可以写日志、给人看的形式：协议://主机[:端口]，不含账号密码、路径和查询串。
	display string
}

// parseProxy 校验 auth.proxy 并拆出"给 SDK 用"和"给人看"两种形式。
// 留空（或只有空白）表示不配置代理，返回零值。
func parseProxy(raw string) (proxySetting, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return proxySetting{}, nil
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return proxySetting{}, errProxyMalformed
	}

	switch u.Scheme {
	case "http", "socks5":
	case "https", "socks5h", "socks4", "socks4a":
		// 只回显这几个已知的协议名。不能无条件回显 u.Scheme：
		// "user:pass@host:7890" 这种漏写协议的地址，会被解析成 scheme=user。
		return proxySetting{}, fmt.Errorf("auth.proxy 使用了不支持的代理协议 %s：与钉钉的长连接只能经 http 或 socks5 代理建立", u.Scheme)
	default:
		return proxySetting{}, errProxyNoScheme
	}

	// "http:127.0.0.1:7890"（少了 //）会落进 Opaque，"http://:7890" 则主机为空，两者都拨不出去。
	if u.Opaque != "" || u.Hostname() == "" {
		return proxySetting{}, errProxyMalformed
	}
	// url.Parse 只检查端口是不是数字，不检查范围。
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return proxySetting{}, errProxyMalformed
		}
	}

	return proxySetting{
		address: trimmed,
		display: u.Scheme + "://" + u.Host,
	}, nil
}
