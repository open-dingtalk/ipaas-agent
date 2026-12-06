package client

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 详报阶段的边界必须与 shouldLogRetryFailure 一致：第 6 次仍属"退避还在增长"阶段，
// 该用 stillDown 文案。写成 attempt < 常量会让第 6 次（累计约 122 秒）就提前说
// "长时间未建立、此后约每 10 次记录一条"，与用户实际等待的时长不符。
func TestLogRetryFailureVerboseBoundary(t *testing.T) {
	const stillDown = "仍未建立连接"
	const longDown = "长时间未建立连接，此后约每 %d 次记录一条"
	buffer := captureClientLog(t)

	logRetryFailure(retryLogVerboseAttempts, errors.New("boom"), time.Minute, stillDown, longDown)
	got := buffer.String()
	if !strings.Contains(got, stillDown) {
		t.Fatalf("第 %d 次失败应仍用详报文案: %s", retryLogVerboseAttempts, got)
	}
	if strings.Contains(got, "长时间未建立") {
		t.Fatalf("第 %d 次失败不应提前用降噪文案: %s", retryLogVerboseAttempts, got)
	}

	// 第 7~9 次按降噪规则根本不写日志，所以切换点用第 10 次验证。
	buffer.Reset()
	logRetryFailure(retryLogEvery, errors.New("boom"), time.Minute, stillDown, longDown)
	if !strings.Contains(buffer.String(), "长时间未建立") {
		t.Fatalf("第 %d 次失败应切换到降噪文案: %s", retryLogEvery, buffer.String())
	}
}

func TestNextRetryInterval(t *testing.T) {
	// 生产参数下的完整序列：2s 起步，每次翻倍，封顶 1 分钟
	want := []time.Duration{
		4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second,
		time.Minute, time.Minute, time.Minute,
	}
	interval := initialRetryInterval
	for i, expected := range want {
		interval = nextRetryInterval(interval, maxRetryInterval)
		if interval != expected {
			t.Fatalf("第 %d 次翻倍后应为 %s，实际 %s", i+1, expected, interval)
		}
	}
}

func TestShouldLogRetryFailure(t *testing.T) {
	var logged []int
	for attempt := 1; attempt <= 60; attempt++ {
		if shouldLogRetryFailure(attempt) {
			logged = append(logged, attempt)
		}
	}
	// 退避还在增长的前 6 次每次都记，之后每 10 次记一次
	want := []int{1, 2, 3, 4, 5, 6, 10, 20, 30, 40, 50, 60}
	if len(logged) != len(want) {
		t.Fatalf("写日志的轮次 = %v；期望 %v", logged, want)
	}
	for i := range want {
		if logged[i] != want[i] {
			t.Fatalf("写日志的轮次 = %v；期望 %v", logged, want)
		}
	}

	// 间隔封顶 1 分钟后，一天约 1440 次失败，日志应控制在 150 条以内
	// （降噪之前是每次失败两条）。
	perDay := 0
	for attempt := 1; attempt <= 1440; attempt++ {
		if shouldLogRetryFailure(attempt) {
			perDay++
		}
	}
	if perDay > 150 {
		t.Fatalf("一天 1440 次失败写了 %d 条日志，降噪没生效", perDay)
	}
}

func TestRetryLoopBacksOffUntilSuccess(t *testing.T) {
	const initial, max = 5 * time.Millisecond, 20 * time.Millisecond
	failure := errors.New("still failing")

	var calls int
	var nexts []time.Duration
	var reported []int
	began := time.Now()
	attempts, succeeded := retryLoop(context.Background(), initial, max, nil,
		func(context.Context) error {
			calls++
			if calls < 5 {
				return failure
			}
			return nil
		},
		func(attempt int, err error, next time.Duration) {
			if !errors.Is(err, failure) {
				t.Errorf("onFailure 收到的错误不对: %v", err)
			}
			reported = append(reported, attempt)
			nexts = append(nexts, next)
		})
	elapsed := time.Since(began)

	if !succeeded || attempts != 5 || calls != 5 {
		t.Fatalf("应在第 5 次成功: succeeded=%t attempts=%d calls=%d", succeeded, attempts, calls)
	}
	// 4 次失败，各回调一次；成功那次不回调
	wantNexts := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond}
	if len(nexts) != len(wantNexts) {
		t.Fatalf("onFailure 调用次数 = %d；期望 %d", len(nexts), len(wantNexts))
	}
	for i := range wantNexts {
		if nexts[i] != wantNexts[i] || reported[i] != i+1 {
			t.Fatalf("第 %d 次失败: attempt=%d next=%s；期望 attempt=%d next=%s",
				i+1, reported[i], nexts[i], i+1, wantNexts[i])
		}
	}
	// 实际等待 = 5 + 10 + 20 + 20 + 20 = 75ms；首次尝试之前也要等，不是立刻重试
	if elapsed < 70*time.Millisecond {
		t.Fatalf("退避等待不足，只用了 %s", elapsed)
	}
}

func TestRetryLoopStopsOnContextCancel(t *testing.T) {
	t.Run("等待期间取消", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var calls atomic.Int32
		done := make(chan struct{})
		var attempts int
		var succeeded bool
		go func() {
			defer close(done)
			attempts, succeeded = retryLoop(ctx, time.Hour, time.Hour, nil,
				func(context.Context) error { calls.Add(1); return nil }, nil)
		}()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("ctx 取消后 retryLoop 没有退出")
		}
		if succeeded || attempts != 0 || calls.Load() != 0 {
			t.Fatalf("等待期间取消不应再尝试: succeeded=%t attempts=%d calls=%d", succeeded, attempts, calls.Load())
		}
	})

	t.Run("尝试期间取消", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var failures int
		attempts, succeeded := retryLoop(ctx, time.Millisecond, time.Millisecond, nil,
			func(ctx context.Context) error {
				cancel()
				return ctx.Err()
			},
			func(int, error, time.Duration) { failures++ })
		if succeeded || attempts != 1 {
			t.Fatalf("取消后应立即结束: succeeded=%t attempts=%d", succeeded, attempts)
		}
		if failures != 0 {
			t.Fatal("进程退出造成的失败不应当成一次重试失败上报")
		}
	})
}

func TestRetryLoopStopsWhenAlreadyConnected(t *testing.T) {
	var calls int
	attempts, succeeded := retryLoop(context.Background(), time.Millisecond, time.Millisecond,
		func() bool { return true },
		func(context.Context) error { calls++; return nil }, nil)
	if succeeded || attempts != 0 || calls != 0 {
		t.Fatalf("别处已经连上时不应再建连: succeeded=%t attempts=%d calls=%d", succeeded, attempts, calls)
	}
}
