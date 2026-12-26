package main

// clock.go — 可注入时钟与随机源（借鉴 Google gMock / Kubernetes clock.Clock 与 FoundationDB 虚拟时间）。
//
// 目的：消除业务代码对 time.Now / time.After / time.Sleep 的硬编码，使重试退避、
// 定时任务触发、团队调度轮询等时间敏感逻辑在测试中由 SimulatedClock 确定性推进，
// 不靠 sleep 等真实时间，也不产生时序 flake。
//
// 生产路径统一用 realClock{}；测试用 NewSimulatedClock 手动 Advance / Set。

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"
)

// ClockTimer 抽象 time.Timer，支持 C() 通道、Reset、Stop。
type ClockTimer interface {
	C() <-chan time.Time
	Reset(d time.Duration) bool
	Stop() bool
}

// ClockTicker 抽象 time.Ticker，支持 C() 通道与 Stop。
type ClockTicker interface {
	C() <-chan time.Time
	Stop()
}

// Clock 时钟接口：返回当前时间、创建 Timer/Ticker、Sleep。
type Clock interface {
	Now() time.Time
	Timer(d time.Duration) ClockTimer
	Ticker(d time.Duration) ClockTicker
	Sleep(ctx context.Context, d time.Duration) error
}

// realClock 生产真实时钟。
type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Timer(d time.Duration) ClockTimer { return &realClockTimer{t: time.NewTimer(d)} }

func (realClock) Ticker(d time.Duration) ClockTicker { return &realClockTicker{t: time.NewTicker(d)} }

func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type realClockTimer struct{ t *time.Timer }

func (r *realClockTimer) C() <-chan time.Time        { return r.t.C }
func (r *realClockTimer) Reset(d time.Duration) bool { return r.t.Reset(d) }
func (r *realClockTimer) Stop() bool                 { return r.t.Stop() }

type realClockTicker struct{ t *time.Ticker }

func (r *realClockTicker) C() <-chan time.Time { return r.t.C }
func (r *realClockTicker) Stop()               { r.t.Stop() }

// simTimer SimulatedClock 管理的定时器（在单调时钟队列中按到期时间触发）。
type simTimer struct {
	owner   *SimulatedClock
	ch      chan time.Time
	due     time.Time
	period  time.Duration // >0 表示 Ticker
	stopped bool
}

func (t *simTimer) C() <-chan time.Time { return t.ch }

func (t *simTimer) Reset(d time.Duration) bool {
	t.owner.mu.Lock()
	defer t.owner.mu.Unlock()
	t.due = t.owner.now.Add(d)
	t.stopped = false
	return true
}

func (t *simTimer) Stop() bool {
	t.owner.mu.Lock()
	defer t.owner.mu.Unlock()
	was := !t.stopped
	t.stopped = true
	return was
}

// SimulatedClock 虚拟时钟：Now() 只在 Advance / Set 时推进；定时器到期即把事件推入 channel。
// ch 缓冲为 1：非周期 Timer 只触发一次；Ticker 未消费时跳过补发（与 Go time.Ticker 丢拍语义一致）。
type SimulatedClock struct {
	mu     sync.Mutex
	now    time.Time
	timers map[*simTimer]struct{}
	randMu sync.Mutex
	rnd    *rand.Rand
}

// NewSimulatedClock 从 start 时刻构造虚拟时钟；同时初始化固定种子的随机源便于测试复现。
func NewSimulatedClock(start time.Time) *SimulatedClock {
	return &SimulatedClock{
		now:    start,
		timers: map[*simTimer]struct{}{},
		rnd:    rand.New(rand.NewPCG(1, 2)),
	}
}

func (s *SimulatedClock) Now() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now
}

// RandFloat64 返回本虚拟时钟绑定的确定性随机数 [0,1)（用于 full-jitter 退避测试）。
func (s *SimulatedClock) RandFloat64() float64 {
	s.randMu.Lock()
	defer s.randMu.Unlock()
	return s.rnd.Float64()
}

func (s *SimulatedClock) Timer(d time.Duration) ClockTimer {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := &simTimer{owner: s, ch: make(chan time.Time, 1), due: s.now.Add(d)}
	s.timers[t] = struct{}{}
	return t
}

type simTicker struct{ t *simTimer }

func (s *SimulatedClock) Ticker(d time.Duration) ClockTicker {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := &simTimer{owner: s, ch: make(chan time.Time, 1), due: s.now.Add(d), period: d}
	s.timers[t] = struct{}{}
	return &simTicker{t: t}
}

func (k *simTicker) C() <-chan time.Time { return k.t.C() }
func (k *simTicker) Stop()               { k.t.Stop() }

// Advance 把虚拟时间向前推进 d，触发所有到期定时器；在锁内非阻塞投递 channel。
func (s *SimulatedClock) Advance(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = s.now.Add(d)
	for t := range s.timers {
		if t.stopped {
			delete(s.timers, t)
			continue
		}
		if t.due.After(s.now) {
			continue
		}
		select {
		case t.ch <- t.due:
		default:
		}
		if t.period > 0 {
			// 推进到当前 now 之后的下一个周期点
			for !t.due.After(s.now) {
				t.due = t.due.Add(t.period)
			}
		} else {
			t.stopped = true
			delete(s.timers, t)
		}
	}
}

// Set 把虚拟时钟设置到 t（仅允许不早于当前时间，防时间倒流）。
func (s *SimulatedClock) Set(t time.Time) { s.SetTime(t) }

// SetTime 安全设置时间（内部锁）。
func (s *SimulatedClock) SetTime(t time.Time) {
	s.mu.Lock()
	cur := s.now
	s.mu.Unlock()
	if t.After(cur) {
		s.Advance(t.Sub(cur))
	}
}

// Sleep 虚拟睡眠：推进真实 goroutine 等到虚拟时钟到达目标时刻或 ctx 取消。
func (s *SimulatedClock) Sleep(ctx context.Context, d time.Duration) error {
	t := s.Timer(d)
	defer t.Stop()
	select {
	case <-t.C():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
