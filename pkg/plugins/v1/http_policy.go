package v1

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-dingtalk/ipaas-agent/pkg/config"
)

const (
	DefaultHTTPTimeout   = 10 * time.Second
	MaxHTTPTimeout       = 55 * time.Second
	MaxHTTPResponseBytes = 10 << 20
	maxHTTPRedirects     = 10
)

// 在毫秒域比较后再换算，避免超大入参使 time.Duration 溢出。
func NormalizeHTTPTimeout(timeoutMs int) time.Duration {
	if timeoutMs <= 0 {
		return DefaultHTTPTimeout
	}
	if timeoutMs >= int(MaxHTTPTimeout/time.Millisecond) {
		return MaxHTTPTimeout
	}
	return time.Duration(timeoutMs) * time.Millisecond
}

func ReadLimitedBody(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, MaxHTTPResponseBytes+1))
	if err != nil {
		return nil, SanitizeHTTPError(err)
	}
	if len(body) > MaxHTTPResponseBytes {
		return nil, fmt.Errorf("LOCAL_AGENT_RESPONSE_TOO_LARGE: 内网响应体超过 %d 字节上限", MaxHTTPResponseBytes)
	}
	return body, nil
}

var defaultPrivateNets = func() []*net.IPNet {
	var nets []*net.IPNet
	for _, cidr := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"} {
		_, n, _ := net.ParseCIDR(cidr)
		nets = append(nets, n)
	}
	return nets
}()

var lookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		ips = append(ips, a.IP)
	}
	return ips, nil
}

type targetPolicy struct {
	allowTargets []string
	transport    *http.Transport
	lookupIP     func(context.Context, string) ([]net.IP, error)
}

var currentHTTPPolicy atomic.Pointer[targetPolicy]
var httpPolicyMu sync.Mutex

func init() {
	currentHTTPPolicy.Store(newTargetPolicy(nil))
}

func ReloadHTTPPolicy() error {
	httpPolicyMu.Lock()
	defer httpPolicyMu.Unlock()
	cfg := config.Snapshot()
	entries, err := parseAllowTargets(cfg.Get("plugins.http.allow_targets"))
	if err != nil {
		return err
	}
	// 校验完成才发布；新请求只能取得新策略对应的池，在途请求继续使用旧快照。
	previous := currentHTTPPolicy.Swap(newTargetPolicy(entries))
	previous.transport.CloseIdleConnections()
	return nil
}

func parseAllowTargets(raw interface{}) ([]string, error) {
	var entries []string
	switch value := raw.(type) {
	case nil:
	case []string:
		entries = append(entries, value...)
	case []interface{}:
		for _, entry := range value {
			text, ok := entry.(string)
			if !ok {
				return nil, fmt.Errorf("plugins.http.allow_targets 必须是字符串列表")
			}
			entries = append(entries, text)
		}
	default:
		return nil, fmt.Errorf("plugins.http.allow_targets 必须是字符串列表")
	}
	for i, entry := range entries {
		entry = strings.TrimSpace(entry)
		entries[i] = entry
		if net.ParseIP(entry) != nil {
			continue
		}
		if _, _, err := net.ParseCIDR(entry); err == nil {
			continue
		}
		// "10.0.0.256"、"192.168.1" 这类写错的 IP 按字符规则也算合法主机名，
		// 不拦下来就会被当成一个永远匹配不到的域名静默接受，配置的人以为放行了、实际没有。
		if looksLikeIPv4(entry) {
			return nil, fmt.Errorf("plugins.http.allow_targets[%d] 看起来是 IPv4 地址但不合法（每段应为 0-255，共四段）", i)
		}
		if !validTargetHostname(entry) {
			return nil, fmt.Errorf("plugins.http.allow_targets[%d] 必须是主机名、IP 或 CIDR（不支持通配符、端口和 URL）", i)
		}
	}
	return entries, nil
}

// looksLikeIPv4 判断条目是否只由数字和点组成。调用前已排除合法 IP，
// 所以命中即"想写 IP 但写错了"；真实主机名的顶级域不会是纯数字。
func looksLikeIPv4(entry string) bool {
	hasDigit := false
	for _, r := range entry {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case r != '.':
			return false
		}
	}
	return hasDigit
}

func validTargetHostname(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' {
				return false
			}
		}
	}
	return true
}

func CheckTargetAllowed(ctx context.Context, rawURL string) error {
	return currentHTTPPolicy.Load().checkTargetAllowed(ctx, rawURL)
}

func (p *targetPolicy) checkTargetAllowed(ctx context.Context, rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("LOCAL_AGENT_TARGET_FORBIDDEN: 非法的目标 URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("LOCAL_AGENT_TARGET_FORBIDDEN: 不支持的协议")
	}
	host := u.Hostname()
	if isMetadataIP(net.ParseIP(host)) {
		return fmt.Errorf("LOCAL_AGENT_TARGET_FORBIDDEN: 不允许访问元数据地址")
	}
	if len(p.allowTargets) > 0 {
		if !p.targetMatchesAllowList(ctx, host, p.allowTargets) {
			return fmt.Errorf("LOCAL_AGENT_TARGET_FORBIDDEN: 目标 %s 不在 allow_targets 白名单内", host)
		}
		if net.ParseIP(host) == nil {
			if ips, err := p.lookupIP(ctx, host); err == nil && len(ips) > 0 {
				for _, ip := range ips {
					if p.checkIPAllowed(ctx, host, ip) == nil {
						return nil
					}
				}
				return fmt.Errorf("LOCAL_AGENT_TARGET_FORBIDDEN: 目标 %s 解析到白名单不允许的地址", host)
			}
		}
		return nil
	}

	ips, err := p.lookupIP(ctx, host)
	if err != nil || len(ips) == 0 {
		return &targetError{message: fmt.Sprintf("LOCAL_AGENT_TARGET_FORBIDDEN: 无法解析目标主机 %s", host), cause: err}
	}
	// 任一地址通过即放行，与白名单模式、建连阶段同口径。
	// 此前这里要求全部地址通过：双栈域名的 A 记录在内网、AAAA 记录是公网段时会被整体拒绝，
	// 而建连阶段本来就只会连校验通过的那个地址（见 DialContext），预检更严并不增加安全性，只会误杀。
	var firstErr error
	for _, ip := range ips {
		err := p.checkIPAllowed(ctx, host, ip)
		if err == nil {
			return nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (p *targetPolicy) targetMatchesAllowList(ctx context.Context, host string, allowTargets []string) bool {
	hostIP := net.ParseIP(host)
	var resolved []net.IP
	if hostIP != nil {
		resolved = []net.IP{hostIP}
	}
	for _, entry := range allowTargets {
		if strings.EqualFold(entry, host) {
			return true
		}
		if strings.Contains(entry, "/") {
			_, n, err := net.ParseCIDR(entry)
			if err != nil {
				continue
			}
			if resolved == nil {
				resolved, _ = p.lookupIP(ctx, host)
			}
			for _, ip := range resolved {
				if n.Contains(ip) {
					return true
				}
			}
			continue
		}
		if entryIP := net.ParseIP(entry); entryIP != nil {
			if resolved == nil {
				resolved, _ = p.lookupIP(ctx, host)
			}
			for _, ip := range resolved {
				if ip.Equal(entryIP) {
					return true
				}
			}
		}
	}
	return false
}

// metadataIPs 是各云厂商实例元数据 / 凭据服务的固定地址。
//
// 这些地址能换出实例角色的临时凭据，无论哪种模式都不允许访问，白名单里写了也不放行。
// 默认模式下它们大多本来就不在私网段里，这份名单主要防的是白名单模式下配了大网段
// （例如 100.64.0.0/10、169.254.0.0/16、0.0.0.0/0）时被一并放行。
var metadataIPs = func() []net.IP {
	var ips []net.IP
	for _, s := range []string{
		"169.254.169.254", // AWS / GCP / Azure / OpenStack 等通用元数据地址
		"169.254.170.2",   // AWS ECS 任务凭据
		"169.254.170.23",  // AWS EKS Pod Identity 凭据端点，能换出 Pod 所绑角色的临时凭据
		"fd00:ec2::254",   // AWS IPv6 元数据
		"fd00:ec2::23",    // AWS EKS Pod Identity 凭据端点（IPv6）。它在 fc00::/7 内，默认模式会判成私网放行，必须显式拒绝
		"fd20:ce::254",    // GCP IPv6-only 实例元数据。它在 fc00::/7 内，默认模式会判成私网放行，必须显式拒绝
		"100.100.100.200", // 阿里云 ECS 元数据
		"169.254.0.23",    // 腾讯云 CVM 元数据
		"168.63.129.16",   // Azure WireServer
	} {
		ips = append(ips, net.ParseIP(s))
	}
	return ips
}()

func isMetadataIP(ip net.IP) bool {
	for _, m := range metadataIPs {
		if ip.Equal(m) {
			return true
		}
	}
	return false
}

func isPrivateIP(ip net.IP) bool {
	if isMetadataIP(ip) {
		return false
	}
	for _, n := range defaultPrivateNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func checkIPAllowed(ctx context.Context, targetHost string, ip net.IP) error {
	return currentHTTPPolicy.Load().checkIPAllowed(ctx, targetHost, ip)
}

func (p *targetPolicy) checkIPAllowed(ctx context.Context, targetHost string, ip net.IP) error {
	if isMetadataIP(ip) {
		return fmt.Errorf("LOCAL_AGENT_TARGET_FORBIDDEN: 不允许访问元数据地址")
	}
	if len(p.allowTargets) == 0 {
		if !isPrivateIP(ip) {
			return fmt.Errorf("LOCAL_AGENT_TARGET_FORBIDDEN: 建连目标 %s 非私网地址", ip)
		}
		return nil
	}
	if p.targetMatchesAllowList(ctx, ip.String(), p.allowTargets) {
		return nil
	}
	for _, entry := range p.allowTargets {
		if strings.EqualFold(entry, targetHost) && isPrivateIP(ip) {
			return nil
		}
	}
	return fmt.Errorf("LOCAL_AGENT_TARGET_FORBIDDEN: 建连目标 %s 不在白名单内", ip)
}

func newTargetPolicy(entries []string) *targetPolicy {
	p := &targetPolicy{allowTargets: entries, lookupIP: lookupIP}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	p.transport = &http.Transport{
		MaxIdleConns:        100,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, fmt.Errorf("LOCAL_AGENT_TARGET_FORBIDDEN: 非法连接地址")
			}
			ips, err := p.lookupIP(ctx, host)
			if err != nil || len(ips) == 0 {
				return nil, &targetError{message: fmt.Sprintf("LOCAL_AGENT_TARGET_FORBIDDEN: 无法解析建连目标 %s", host), cause: err}
			}
			// 建连时重新解析并逐个地址复核，是防 DNS 重绑定的核心防线：
			// 预检时域名解析到内网地址，真正建连时再解析可能已经换成回环 / 公网 / 元数据地址。
			// 策略拒绝与拨号失败分开记：有地址通过了策略却没连上时，要把真实的拨号错误
			// （连接被拒、超时）还给调用方，不能被列表里另一个地址的"不在白名单内"盖掉。
			var policyErr, dialErr error
			for _, ip := range ips {
				if err := p.checkIPAllowed(ctx, host, ip); err != nil {
					if policyErr == nil {
						policyErr = err
					}
					continue
				}
				// 拨号固定已校验 IP，不让 Dialer 再次解析主机名。
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				dialErr = err
			}
			if dialErr != nil {
				return nil, dialErr
			}
			return nil, policyErr
		},
	}
	return p
}

type policyTransport struct{}

func (policyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	p := currentHTTPPolicy.Load()
	if err := p.checkTargetAllowed(req.Context(), req.URL.String()); err != nil {
		return nil, err
	}
	return p.transport.RoundTrip(req)
}

func (policyTransport) CloseIdleConnections() {
	CloseIdleHTTPConnections()
}

func CloseIdleHTTPConnections() {
	currentHTTPPolicy.Load().transport.CloseIdleConnections()
}

// 跨主机重定向时按名称剔除敏感/自定义鉴权头：http.Client 只自动剔除部分标准头，
// X-Api-Key 等自定义头会被原样复制给重定向目标，内网 302 可借此把密钥带给另一台主机。
var sensitiveRedirectHeaderParts = []string{
	"auth", "token", "key", "secret", "cookie", "credential", "password", "passwd", "signature", "session",
}

func stripSensitiveRedirectHeaders(req *http.Request, via []*http.Request) {
	if len(via) == 0 {
		return
	}
	// 同主机也要看协议：https 被降级到 http 时凭据会明文上线。Go 的 shouldCopyHeaderOnRedirect
	// 对 Authorization 只判域名/子域、不判协议，其余头（X-Api-Key 等）无条件复制，
	// 所以"同 Host 就保留"会把降级跳转漏掉。升级（http→https）不剥，凭据不会因此暴露。
	// 比的是最初那一跳（via[0]）：https→http→http 的后续跳仍属降级链路。
	downgraded := via[0].URL.Scheme == "https" && req.URL.Scheme == "http"
	if req.URL.Host == via[0].URL.Host && !downgraded {
		return
	}
	for name := range req.Header {
		lower := strings.ToLower(name)
		for _, part := range sensitiveRedirectHeaderParts {
			if strings.Contains(lower, part) {
				req.Header.Del(name)
				break
			}
		}
	}
}

func NewPolicyHTTPClient() *http.Client {
	return &http.Client{
		Transport: policyTransport{},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxHTTPRedirects {
				return fmt.Errorf("LOCAL_AGENT_REDIRECT_LIMIT: 超过 %d 次重定向上限", maxHTTPRedirects)
			}
			stripSensitiveRedirectHeaders(req, via)
			return nil
		},
	}
}

type sanitizedHTTPError struct {
	message string
	cause   error
}

func (e *sanitizedHTTPError) Error() string { return e.message }
func (e *sanitizedHTTPError) Unwrap() error { return e.cause }

// url.Error 和重定向解析错误都可能带原始凭据，不能仅清理外层 URL。
func SanitizeHTTPError(err error) error {
	if err == nil {
		return nil
	}
	message := "HTTP 请求失败"
	cause := err
	for {
		u, ok := cause.(*url.Error)
		if !ok {
			break
		}
		cause = u.Err
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		message = "HTTP 请求超时"
	case errors.Is(err, context.Canceled):
		message = "HTTP 请求已取消"
	case strings.HasPrefix(cause.Error(), "LOCAL_AGENT_"):
		message = cause.Error()
	}
	return &sanitizedHTTPError{message: message, cause: err}
}
