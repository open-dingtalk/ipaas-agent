package v1

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/open-dingtalk/ipaas-agent/pkg/config"
)

// 数据库动作的稳定错误码，前缀与 HTTP 侧的 LOCAL_AGENT_* 保持一致。
//
// 各驱动对"超时 / 被取消"的原始文案互不相同（context deadline exceeded、i/o timeout、
// pq: canceling statement due to user request 等），调用方无法据此判断
// "是不是本地网关主动中止的、调大 timeout.db_ms 有没有用"，所以统一翻译成固定前缀。
const (
	DBTimeoutCode  = "LOCAL_AGENT_DB_TIMEOUT"
	DBCanceledCode = "LOCAL_AGENT_DB_CANCELED"
)

// dbTimeoutKey 携带本次查询实际生效的期限。
type dbTimeoutKey struct{}

// WithDBTimeout 给查询上下文加期限，同时把生效值记在上下文里供 DBContextError 生成文案。
// 必须在创建时记下而不是失败后再读配置：timeout.db_ms 可以在查询进行中被热更新，
// 那时文案会指向一个对本次查询从未生效的期限，把排障引到错误的配置值上。
func WithDBTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	queryCtx, cancel := context.WithTimeout(ctx, timeout)
	return context.WithValue(queryCtx, dbTimeoutKey{}, timeout), cancel
}

// effectiveDBMS 取本次查询生效的毫秒数。上下文里没有记录时（例如调用方自建期限）
// 退回当前配置值，至少与既有行为一致。
func effectiveDBMS(queryCtx context.Context) int {
	if queryCtx != nil {
		if timeout, ok := queryCtx.Value(dbTimeoutKey{}).(time.Duration); ok {
			return int(timeout.Milliseconds())
		}
	}
	return config.GetTimeoutConfig().DBMS
}

// DBContextError 判断一次数据库操作的失败是否由**本地网关自己的**查询上下文结束（超时 / 取消）引起。
// 是则返回带稳定错误码的错误，否则返回 nil，由调用方按普通数据库错误处理。
//
// 先看 queryCtx.Err() 再看 err 本身：驱动在上下文结束时返回的往往是自己的错误
// （连接被关、读超时、服务端取消语句），并不包装 context 的错误，只看 err 会漏判。
//
// 反过来，err 是超时**不能**单独作为判据：Go 的 net 拨号超时错误带 Is 方法，
// errors.Is(err, context.DeadlineExceeded) 对任何 i/o timeout 都成立（net.mapErr 把
// 期限错误转成 timeoutError）。而驱动自己的期限可能远短于 timeout.db_ms——
// go-mssqldb 的 DialTimeout 默认 15 秒且与本配置无关。只看 err 就会把"15 秒拨号超时"
// 说成"当前 60000 毫秒、调大 timeout.db_ms"，把排障引到完全无效的方向。
// 所以超时一律以 queryCtx 的状态为准；驱动自己的期限到了就原样返回驱动错误。
func DBContextError(queryCtx context.Context, err error) error {
	if err == nil {
		return nil
	}
	var ctxErr error
	deadlinePassed := false
	if queryCtx != nil {
		ctxErr = queryCtx.Err()
		// 期限到了但 ctx.Err() 还是 nil 的窗口真实存在：context 的到期回调在独立 goroutine 里执行，
		// 而驱动自己设在同一时刻的连接读写期限（PG 的 connect_timeout、MSSQL 的 ConnTimeout）可能先一步
		// 让 Read 返回 i/o timeout。此时只看 ctx.Err() 会把"我们主动超时"漏判成普通网络错误。
		// 只在没有被显式取消时才按期限判定，避免把上游取消说成超时。
		if deadline, ok := queryCtx.Deadline(); ok && ctxErr == nil && !time.Now().Before(deadline) {
			deadlinePassed = true
		}
	}
	switch {
	case errors.Is(ctxErr, context.Canceled), errors.Is(err, context.Canceled):
		return fmt.Errorf("%s: 数据库操作已被取消，未返回部分结果", DBCanceledCode)
	case deadlinePassed, errors.Is(ctxErr, context.DeadlineExceeded):
		return fmt.Errorf("%s: 数据库操作超过本地网关的超时时间（配置项 timeout.db_ms，本次生效 %d 毫秒），已中止，未返回部分结果",
			DBTimeoutCode, effectiveDBMS(queryCtx))
	}
	return nil
}
