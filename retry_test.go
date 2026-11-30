package main

// 自动重试（P6 / Pi retry.*）回归测试。
//
// 核心断言是**安全边界**：工具执行过就绝不重试（bash 有副作用，重跑必然出错）。
// 这类「不做什么」的约束比「做什么」更容易在后续改动中被破坏，所以逐条钉住。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestIsRetryableError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"429 限流", &APIError{Status: http.StatusTooManyRequests, Msg: "rate limited"}, true},
		{"500", &APIError{Status: 500, Msg: "boom"}, true},
		{"502 网关", &APIError{Status: 502, Msg: "bad gateway"}, true},
		{"503", &APIError{Status: 503, Msg: "unavailable"}, true},
		{"400 参数错", &APIError{Status: 400, Msg: "bad request"}, false},
		{"401 鉴权", &APIError{Status: 401, Msg: "unauthorized"}, false},
		{"404", &APIError{Status: 404, Msg: "not found"}, false},
		{"建连失败", fmt.Errorf("网络请求失败: %w", errors.New("connection refused")), true},
		// 流式中段失败：用户已看到半成品，重试会重复
		{"流中断", fmt.Errorf("读取响应流中断: %w", context.Canceled), false},
		{"用户取消", context.Canceled, false},
		{"超时", context.DeadlineExceeded, false},
		{"上下文溢出", fmt.Errorf("prompt is too long: max %d", 100), false},
		{"普通错误", errors.New("something odd"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isRetryableError(c.err); got != c.want {
				t.Fatalf("isRetryableError(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}
}

func TestRetryDelayExponentialWithCap(t *testing.T) {
	base := 1000
	// full jitter（审计 B12）：延迟在 [0, 指数上界] 内均匀分布——断言上界而非精确值
	cases := []struct {
		name    string
		attempt int
		wantMax time.Duration
	}{
		{"attempt 0 上界 1s", 0, time.Second},
		{"attempt 1 上界 2s", 1, 2 * time.Second},
		{"attempt 2 上界 4s", 2, 4 * time.Second},
		{"attempt 99 截到上限", 99, retryMaxDelay},
	}
	for _, c := range cases {
		got := retryDelay(c.attempt, base)
		if got < 0 || got > c.wantMax {
			t.Fatalf("retryDelay(%d)=%v 应在 [0, %v] 内", c.attempt, got, c.wantMax)
		}
	}
	// 非法 base 回退默认（上界 1s）
	if got := retryDelay(0, 0); got > time.Second {
		t.Fatalf("base=0 应回退默认 1s 上界，实际 %v", got)
	}
	// 抖动确实生效：大量采样应产生多样的延迟值
	seen := map[time.Duration]bool{}
	for i := 0; i < 1000; i++ {
		seen[retryDelay(2, base)] = true
	}
	if len(seen) < 3 {
		t.Fatalf("full jitter 应产生多样的延迟，1000 次采样只有 %d 种", len(seen))
	}
}

// TestRunTurnWithRetryRetriesTransient 可重试错误按配置次数重试后成功。
func TestRunTurnWithRetriesTransient(t *testing.T) {
	st := &retryState{}
	calls := 0
	settings := Settings{RetryEnabled: true, RetryMaxAttempts: 3, RetryBaseDelayMs: 1}
	err := runTurnWithRetry(context.Background(), func() error {
		calls++
		if calls < 3 {
			return &APIError{Status: 503, Msg: "unavailable"}
		}
		return nil
	}, st, settings, nil, "")
	if err != nil {
		t.Fatalf("第 3 次应成功: %v", err)
	}
	if calls != 3 || st.attempts != 2 {
		t.Fatalf("应调用 3 次（重试 2 次），实际 calls=%d attempts=%d", calls, st.attempts)
	}
}

// TestRunTurnWithRetryGivesUpAfterMax 超过上限后放弃。
func TestRunTurnWithRetryGivesUpAfterMax(t *testing.T) {
	st := &retryState{}
	calls := 0
	settings := Settings{RetryEnabled: true, RetryMaxAttempts: 2, RetryBaseDelayMs: 1}
	err := runTurnWithRetry(context.Background(), func() error {
		calls++
		return &APIError{Status: 500, Msg: "boom"}
	}, st, settings, nil, "")
	if err == nil {
		t.Fatal("应返回错误")
	}
	if calls != 3 { // 首次 + 2 次重试
		t.Fatalf("应调用 3 次，实际 %d", calls)
	}
}

// TestRunTurnWithRetryNoRetryWithoutTools 工具执行过 → 绝不重试。
// 这是本特性最重要的安全断言。
func TestRunTurnWithRetryNoRetryWithoutTools(t *testing.T) {
	st := &retryState{toolsRun: 1} // 已有工具执行
	calls := 0
	settings := Settings{RetryEnabled: true, RetryMaxAttempts: 5, RetryBaseDelayMs: 1}
	err := runTurnWithRetry(context.Background(), func() error {
		calls++
		return &APIError{Status: 503, Msg: "unavailable"}
	}, st, settings, nil, "")
	if err == nil {
		t.Fatal("应返回错误")
	}
	if calls != 1 {
		t.Fatalf("工具执行过必须只调用 1 次，实际 %d", calls)
	}
}

// TestRunTurnWithRetryNoRetryWhenDisabled 关闭开关后不重试。
func TestRunTurnWithRetryNoRetryWhenDisabled(t *testing.T) {
	st := &retryState{}
	calls := 0
	settings := Settings{RetryEnabled: false, RetryMaxAttempts: 5, RetryBaseDelayMs: 1}
	err := runTurnWithRetry(context.Background(), func() error {
		calls++
		return &APIError{Status: 503, Msg: "unavailable"}
	}, st, settings, nil, "")
	if err == nil || calls != 1 {
		t.Fatalf("关闭重试应只调用 1 次，实际 %d err=%v", calls, err)
	}
}

// TestRunTurnWithRetryNoRetryOnNonRetryable 非可重试错误不重试。
func TestRunTurnWithRetryNoRetryOnNonRetryable(t *testing.T) {
	st := &retryState{}
	calls := 0
	settings := Settings{RetryEnabled: true, RetryMaxAttempts: 5, RetryBaseDelayMs: 1}
	err := runTurnWithRetry(context.Background(), func() error {
		calls++
		return &APIError{Status: 400, Msg: "bad request"}
	}, st, settings, nil, "")
	if err == nil || calls != 1 {
		t.Fatalf("400 不该重试，实际 calls=%d", calls)
	}
}

// TestRunTurnWithRetryStopsOnContextCancel 退避期间取消应立即返回。
func TestRunTurnWithRetryStopsOnContextCancel(t *testing.T) {
	st := &retryState{}
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	settings := Settings{RetryEnabled: true, RetryMaxAttempts: 5, RetryBaseDelayMs: 60000}
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	err := runTurnWithRetry(ctx, func() error {
		calls++
		return &APIError{Status: 503, Msg: "unavailable"}
	}, st, settings, nil, "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("应返回 context.Canceled，实际 %v", err)
	}
	if calls != 1 {
		t.Fatalf("取消后不应再发起请求，实际 %d 次", calls)
	}
}

// TestRetrySettingsClamp 设置持久化时钳制到安全区间。
func TestRetrySettingsClamp(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	svc := NewSettingsService()
	cfg := svc.GetSettings()
	if !cfg.RetryEnabled || cfg.RetryMaxAttempts != defaultRetryMaxAttempts ||
		cfg.RetryBaseDelayMs != defaultRetryBaseDelayMs {
		t.Fatalf("默认值不对: %+v", cfg)
	}
	// 非法值应被钳制
	cfg.RetryMaxAttempts = 999
	cfg.RetryBaseDelayMs = 1
	if err := svc.SaveSettings(cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	got := NewSettingsService().GetSettings()
	if got.RetryMaxAttempts != 10 {
		t.Fatalf("RetryMaxAttempts 应钳到 10，实际 %d", got.RetryMaxAttempts)
	}
	if got.RetryBaseDelayMs != 100 {
		t.Fatalf("RetryBaseDelayMs 应钳到 100，实际 %d", got.RetryBaseDelayMs)
	}
}
