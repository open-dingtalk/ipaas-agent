package client

import (
	"context"
	"time"
)

const (
	// 前 retryLogVerboseAttempts 次失败每次都写日志：这段时间退避间隔还在增长
	// （2s → 4s → 8s → 16s → 32s → 1min），正是用户盯着控制台排查的时候。
	retryLogVerboseAttempts = 6
	// 之后每 retryLogEvery 次失败写一条。间隔封顶在 1 分钟，相当于约 10 分钟一条，
	// 足够证明进程还在重试，又不会把没有轮转的 log1.txt 写满
	// （凭证写错这类永久性错误，原先是每分钟两条、永不停止）。
	retryLogEvery = 10
)

// shouldLogRetryFailure 判断第 attempt 次（从 1 起）重试失败要不要写日志。
//
// 这里按次数而不是按"错误文案有没有变化"来降噪：开放平台返回的错误体里带 requestId，
// 每次都不一样，按文案去重等于没去重。
func shouldLogRetryFailure(attempt int) bool {
	return attempt <= retryLogVerboseAttempts || attempt%retryLogEvery == 0
}

// nextRetryInterval 把间隔翻倍，封顶 max。
func nextRetryInterval(current, max time.Duration) time.Duration {
	next := current * 2
	if next > max {
		return max
	}
	return next
}

// retryLoop 按指数退避反复调用 attempt，直到它成功、stop() 为真或 ctx 结束。
//
//   - 每次调用前先等待；首次等 initial，之后每失败一次翻倍，封顶 max。
//   - stop 用来感知"别处已经连上了"，为真时直接结束，不算成功也不再尝试。
//   - 每次失败回调 onFailure(第几次, 错误, 下一次等多久)，由调用方决定写不写日志。
//
// 返回一共尝试了几次，以及是不是由 attempt 成功而结束。
// 写成不依赖 Client 的函数，是为了让测试能用毫秒级间隔把退避、封顶、退出条件完整跑一遍。
func retryLoop(
	ctx context.Context,
	initial, max time.Duration,
	stop func() bool,
	attempt func(context.Context) error,
	onFailure func(attempt int, err error, next time.Duration),
) (attempts int, succeeded bool) {
	interval := initial
	for {
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return attempts, false
		case <-timer.C:
		}

		if stop != nil && stop() {
			return attempts, false
		}

		attempts++
		err := attempt(ctx)
		if err == nil {
			return attempts, true
		}
		// attempt 是因为进程退出才失败的，不算一次有意义的失败，也不必再等下一轮。
		if ctx.Err() != nil {
			return attempts, false
		}

		interval = nextRetryInterval(interval, max)
		if onFailure != nil {
			onFailure(attempts, err, interval)
		}
	}
}
