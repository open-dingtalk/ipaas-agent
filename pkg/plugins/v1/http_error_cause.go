package v1

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
)

// targetError 是带 LOCAL_AGENT_* 稳定错误码的目标策略 / 解析失败。
//
// message 回传给调用方；cause 是触发它的底层错误（例如 DNS 报错），只给 HTTPErrorCause 写本地日志用。
// 故意不实现 Unwrap：SanitizeHTTPError 用 errors.Is 判断超时 / 取消，
// 一旦把 cause 接进错误链，"解析超时"就会被改判成"HTTP 请求超时"，改变回传给调用方的文案。
type targetError struct {
	message string
	cause   error
}

func (e *targetError) Error() string { return e.message }

// TargetForLog 只取 scheme://host[:port]，用于在失败日志里定位目标。
// userinfo、路径、查询串都可能带凭据（http://user:pass@host、?token=...），一律不落日志。
func TargetForLog(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "（无法解析的 URL）"
	}
	return u.Scheme + "://" + u.Host
}

// HTTPErrorCause 把一次 HTTP 调用的失败归类成可以安全写进本地日志的原因。
//
// 背景：回传给云端的只有 SanitizeHTTPError 给出的"HTTP 请求失败 / 超时 / 已取消"，
// 因为原始错误文本里可能带完整 URL（含账号密码、token）。但本地日志此前记的也是这句话，
// 连接被拒、DNS 解析不到、证书不被信任在日志里完全分不出来，现场无从排查。
//
// 做法是只按错误"类型"取结构化字段（操作、地址、errno、证书问题类别），
// 认不出类型的只记类型名，绝不把任意错误文本原样写出去：
// url.Error、重定向 Location 解析错误、非法 method 等文本都可能回显调用方传入的内容。
func HTTPErrorCause(err error) string {
	if err == nil {
		return ""
	}
	// SanitizeHTTPError 的产物：取回原始错误再归类
	var sanitized *sanitizedHTTPError
	if errors.As(err, &sanitized) && sanitized.cause != nil {
		err = sanitized.cause
	}
	// 剥掉 url.Error 外壳，它的文本带完整 URL
	cause := err
	for {
		u, ok := cause.(*url.Error)
		if !ok {
			break
		}
		cause = u.Err
	}
	return classifyHTTPCause(cause)
}

func classifyHTTPCause(cause error) string {
	if cause == nil {
		return "未知原因"
	}
	// 1. 本地策略 / 解析失败：文案本身只含主机名或 IP，可直接记录；有底层原因的一并归类
	var target *targetError
	if errors.As(cause, &target) {
		if target.cause != nil {
			return target.message + "；底层原因: " + classifyHTTPCause(target.cause)
		}
		return target.message
	}
	if strings.HasPrefix(cause.Error(), "LOCAL_AGENT_") {
		return cause.Error()
	}

	// 2. 超时 / 取消
	if errors.Is(cause, context.DeadlineExceeded) {
		return "超过本次调用的超时时间"
	}
	if errors.Is(cause, context.Canceled) {
		return "请求被取消（上游已放弃这次调用，或网关正在退出）"
	}

	// 3. DNS
	var dnsErr *net.DNSError
	if errors.As(cause, &dnsErr) {
		return fmt.Sprintf("DNS 解析失败: host=%s notFound=%t timeout=%t", dnsErr.Name, dnsErr.IsNotFound, dnsErr.IsTimeout)
	}

	// 4. TLS：证书问题是内网调用最常见的失败之一，单独说清楚
	var unknownAuthority x509.UnknownAuthorityError
	if errors.As(cause, &unknownAuthority) {
		return "TLS 证书校验失败: 证书由本机不信任的机构签发（自签名证书，或内网 CA 未加入本机信任库）"
	}
	var hostnameErr x509.HostnameError
	if errors.As(cause, &hostnameErr) {
		return fmt.Sprintf("TLS 证书校验失败: 证书与访问的主机名不匹配 (host=%s)", hostnameErr.Host)
	}
	var invalidCert x509.CertificateInvalidError
	if errors.As(cause, &invalidCert) {
		if invalidCert.Reason == x509.Expired {
			return "TLS 证书校验失败: 证书已过期或尚未生效（也可能是本机时间不准）"
		}
		return fmt.Sprintf("TLS 证书校验失败: 证书无效 (x509 reason=%d)", invalidCert.Reason)
	}
	// 其余证书校验失败（例如 macOS / Windows 系统校验器给出的非标准错误）：
	// 文案由证书内容和被访问的主机名组成，不含 URL 的账号、路径、查询串，可以记录。
	var verifyErr *tls.CertificateVerificationError
	if errors.As(cause, &verifyErr) && verifyErr.Err != nil {
		return "TLS 证书校验失败: " + verifyErr.Err.Error()
	}
	if errors.Is(cause, http.ErrSchemeMismatch) {
		return "对端返回的是明文 HTTP 响应，但请求用的是 https（协议或端口写错）"
	}
	var recordErr tls.RecordHeaderError
	if errors.As(cause, &recordErr) {
		return "TLS 握手失败: 对端返回的不是 TLS 数据（协议或端口写错）"
	}

	// 5. 网络层：操作、地址、errno 都是结构化字段，不含调用方传入的文本
	var opErr *net.OpError
	if errors.As(cause, &opErr) {
		// crypto/tls 把握手告警包成 Op 为 "remote error" / "local error" 的 OpError，告警文案是固定字符串
		if (opErr.Op == "remote error" || opErr.Op == "local error") && opErr.Err != nil &&
			strings.HasPrefix(opErr.Err.Error(), "tls: ") {
			return "TLS 握手失败: " + opErr.Op + ": " + opErr.Err.Error()
		}
		addr := ""
		if opErr.Addr != nil {
			addr = opErr.Addr.String()
		}
		return fmt.Sprintf("网络错误: op=%s net=%s addr=%s err=%s", opErr.Op, opErr.Net, addr, netErrText(opErr.Err))
	}

	// 6. 连接被对端提前关闭
	if errors.Is(cause, io.EOF) || errors.Is(cause, io.ErrUnexpectedEOF) {
		return "对端在返回完整响应前关闭了连接"
	}

	// 7. 认不出的类型只记类型名
	return fmt.Sprintf("未归类的错误（类型 %T）；原始文本可能回显 URL 或请求内容，不写入日志", cause)
}

// netErrText 取网络错误里可以安全记录的部分：系统调用名与 errno 文案、是否超时。
func netErrText(err error) string {
	if err == nil {
		return "未知"
	}
	var syscallErr *os.SyscallError
	if errors.As(err, &syscallErr) {
		var errno syscall.Errno
		if errors.As(syscallErr.Err, &errno) {
			return syscallErr.Syscall + ": " + errno.Error()
		}
		return syscallErr.Syscall + " 失败"
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error()
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return "i/o timeout"
	}
	return fmt.Sprintf("类型 %T", err)
}
