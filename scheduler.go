package main

// 定时任务 scheduler（GAP_PLAN B4，对齐 DSH `dsh-schedule` + `tool-schedule`）。
//
// ── 是什么 ─────────────────────────────────────────────────────────────
// 模型（或用户）可以登记「到点做某事」的作业：一次性、每天 HH:MM、每 N 分钟。
// 到点后把作业的 prompt 作为一条用户消息在 owner 会话里跑一轮 streamChat ——
// **复用全部现有基础设施**（权限确认、压缩、快照、usage 计量、事件流），
// 结果就是普通会话历史，用户回来直接看。
//
// ── 与 B2a/B2b 的本质区别：状态归属 ────────────────────────────────────
// subagent/team 的「运行中」是运行时概念，重启后没有意义（内存注册表）；
// 而定时任务的全部意义就是「人不在时也跑」——**必须重启后仍生效**。
// 因此作业走 DB（schema v15 scheduled_jobs 表），调度器启动时从表里恢复。
// 这是 ANALYSIS §P34「状态归属」判别式的第三次应用（todo 表是第一次，
// subagent/team 内存注册表是第二次）。
//
// ── 设计边界（如实记录）──────────────────────────────────────────────
//   - 不做 cron 表达式：三种 kind（once/daily/interval）覆盖「每天早上九点
//     检查构建」「每 30 分钟巡检」这类真实需求；cron 解析器是攻击面与测试面，
//     在有真实需求前不做（与「明确不做」清单同一取舍逻辑）。
//   - 不做长任务后台化（dsh-jobs）：RunRegistry + subagent/team 已覆盖
//     「长任务后台跑」；这里只做「到点触发」。
//   - 错过的触发（应用关闭期间）：启动补跑**最近一次**错过的 once 作业
//     （防 stampede：关 3 天不补 3 天的 daily，daily/interval 只推进 next_run）。
//   - 触发不自动跑工具循环里的危险动作：prompt 进会话后一切走既有权限门禁，
//     与用户手发一条消息完全等价。

import (
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"time"
)

// jobKind 三种触发类型。
const (
	jobKindOnce     = "once"     // 到 run_at_ms 触发一次
	jobKindDaily    = "daily"    // 每天 hour:minute 触发
	jobKindInterval = "interval" // 每 interval_minutes 分钟触发
)

// schedulerTick 调度器轮询间隔。1s 精度足够（分钟级任务），
// 且让测试可以在几百毫秒内等到触发。
const schedulerTick = time.Second

// maxCatchUpWindow 补跑窗口：错过的 once 作业只补最近 24h 内的，
// 更旧的视为过期（用户大概已经不想要它了），置为 failed-by-skip。
const maxCatchUpWindow = 24 * time.Hour

// ScheduledJob 一条作业（DB 行的内存映像，绑定给前端）。
type ScheduledJob struct {
	ID              string `json:"id"`
	OwnerSessionID  string `json:"ownerSessionId"`
	Name            string `json:"name"`
	Prompt          string `json:"prompt"`
	Kind            string `json:"kind"`
	Hour            *int   `json:"hour,omitempty"`
	Minute          *int   `json:"minute,omitempty"`
	IntervalMinutes *int   `json:"intervalMinutes,omitempty"`
	RunAtMs         *int64 `json:"runAtMs,omitempty"`
	LastRunMs       int64  `json:"lastRunMs"`
	NextRunMs       int64  `json:"nextRunMs"`
	Enabled         bool   `json:"enabled"`
	RunCount        int    `json:"runCount"`
	MaxRuns         *int   `json:"maxRuns,omitempty"`
	CreatedAt       int64  `json:"createdAt"`
}

// jobStore 作业的持久化通道（SessionStore 方法见 schedstore.go）。
// 调度器自己不持 DB 指针——从 ChatService 解析，与既有组件同构。

// Scheduler 到点触发器。
type Scheduler struct {
	mu      sync.Mutex
	chat    *ChatService
	clk     Clock // 可注入时钟（nil 时取 chat.clock() 或真实时钟）
	stop    chan struct{}
	stopped chan struct{}
	started bool
	// firstTickDone expireStale 只在启动后的第一次 tick 执行（审计 F2）
	firstTickDone bool
}

func (s *Scheduler) clock() Clock {
	if s.clk != nil {
		return s.clk
	}
	if s.chat != nil {
		return s.chat.clock()
	}
	return realClock{}
}

// WithClock 设置调度器时钟（测试用 SimulatedClock 驱动，生产返回原实例）。
func (s *Scheduler) WithClock(clk Clock) *Scheduler {
	if clk != nil {
		s.clk = clk
	}
	return s
}

// scheduler 全局唯一调度器（main.go 注册；测试里可 NewScheduler 独立实例）。
var scheduler *Scheduler

// RegisterScheduler 注册全局调度器并启动 tick 循环。
// Phase 6：同时把调度器收编进 AppContext（供 GetTyped 业务解析）。
func RegisterScheduler(c *ChatService) {
	scheduler = NewScheduler(c)
	scheduler.Start()
	if c.ctx != nil {
		c.ctx.Set("scheduler", scheduler)
	}
}

// NewScheduler 构造（不启动）。
func NewScheduler(c *ChatService) *Scheduler {
	return &Scheduler{chat: c, stop: make(chan struct{}), stopped: make(chan struct{})}
}

// Start 启动 tick 循环（幂等）。启动时先做一次补跑检查。
func (s *Scheduler) Start() {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.mu.Unlock()
	go s.loop()
}

// Stop 停止 tick 循环（应用关闭时调用）。幂等。
func (s *Scheduler) Stop() {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return
	}
	s.started = false
	close(s.stop)
	s.mu.Unlock()
	<-s.stopped
}

// loop tick 主循环。
func (s *Scheduler) loop() {
	defer close(s.stopped)
	// 启动即检查一次（补跑错过的作业）
	s.tick()
	t := s.clock().Ticker(schedulerTick)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C():
			s.tick()
		}
	}
}

// tick 一轮检查：找出到点的作业、触发、推进 next_run。
//
// 单 goroutine 调用（loop 串行），无并发问题；DB 写走 store 方法（内部有锁）。
//
// 审计 F2（2026-11-17）：expireStale 从每 tick 全表扫改为**仅首 tick**执行——
// 它的意义只在启动补跑（「错过太久的 once 置为过期」），平时 next_run 不会积压
// 超过窗口，每秒全表 ListJobs 是纯浪费（J 个作业 × 每秒）。运行期过期的 once
// 作业由 fire 的到点路径处理（fire 内已停用），无需重复扫。
func (s *Scheduler) tick() {
	store, err := s.chat.sessionStore()
	if err != nil {
		return
	}
	now := s.clock().Now().UnixMilli()
	due, err := store.DueJobs(now)
	if err != nil {
		return
	}
	for _, j := range due {
		// max_runs 到顶 → 自动停用
		if j.MaxRuns != nil && j.RunCount >= *j.MaxRuns {
			_ = store.SetJobEnabled(j.ID, false)
			continue
		}
		s.fire(store, j, now)
	}
	// 一次性补跑检查：仅启动后的第一次 tick
	if !s.firstTickDone {
		s.firstTickDone = true
		s.expireStale(store, now)
	}
}

// fire 触发一个作业：推进状态（先写 DB 再跑，崩溃时不重复触发）+ 异步跑一轮。
func (s *Scheduler) fire(store *SessionStore, j ScheduledJob, now int64) {
	next := s.nextRunAfter(j, now)
	// 先推进 DB（last_run/next_run/run_count），再异步执行 ——
	// 若执行崩溃，作业不会立即重复触发（at-most-once，宁可少跑不重跑）。
	if err := store.MarkJobRan(j.ID, next); err != nil {
		return
	}
	// 一次性不重复；或 max_runs 用尽 → 立即停用。不能等下次到点才查——
	// interval 作业的 next_run 在一分钟后，那时才查会让「用完即停」晚一整轮。
	if j.Kind == jobKindOnce || (j.MaxRuns != nil && j.RunCount+1 >= *j.MaxRuns) {
		_ = store.SetJobEnabled(j.ID, false)
	}
	go s.runJob(store, j)
}

// runJob 在 owner 会话里跑一轮：prompt 落库 + streamChat。
// 与 SpawnSubagent 同一套「先落库再跑」的时序（B2a 实测踩到）。
func (s *Scheduler) runJob(store *SessionStore, j ScheduledJob) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Printf("[deepseek-desktop] 定时任务 %s panic: %v\n", j.ID, r)
		}
	}()
	sess, err := store.GetSession(j.OwnerSessionID)
	if err != nil {
		// owner 会话被删了：作业停用（不静默失败——用户看得见）
		_ = store.SetJobEnabled(j.ID, false)
		return
	}
	fullPrompt := jobPrompt(j)
	if err := store.AppendMessage(j.OwnerSessionID, "user", fullPrompt, "", false); err != nil {
		return
	}
	// streamChat 自带 runCtx / RunRegistry 登记 / 事件流；
	// 并发超限（>3 会话同时跑）会排队而非报错——定时任务容忍排队。
	_ = s.chat.streamChat(s.chat.ctx, j.OwnerSessionID, []ChatMessage{{Role: "user", Content: fullPrompt}}, "", sess.WorkspaceID)
}

// jobPrompt 渲染给模型的触发消息（模型看到的是普通用户消息）。
func jobPrompt(j ScheduledJob) string {
	var b strings.Builder
	b.WriteString("⏰ 定时任务触发")
	if j.Name != "" {
		b.WriteString("【" + j.Name + "】")
	}
	b.WriteString("\n\n" + j.Prompt)
	return b.String()
}

// nextRunAfter 计算下一次触发时间（在触发点之后）。
func (s *Scheduler) nextRunAfter(j ScheduledJob, now int64) int64 {
	switch j.Kind {
	case jobKindOnce:
		// 不再有下一次
		return 1<<62 - 1
	case jobKindDaily:
		return nextDailyMs(j.Hour, j.Minute, time.UnixMilli(now).Add(time.Minute))
	case jobKindInterval:
		n := 1
		if j.IntervalMinutes != nil && *j.IntervalMinutes > 0 {
			n = *j.IntervalMinutes
		}
		return now + int64(n)*60_000
	default:
		return 1<<62 - 1
	}
}

// nextDailyMs 计算「从 from 开始的下一个 daily HH:MM」的毫秒时间戳（本地时区）。
// 每天 0 点基准 + 偏移；若今天的时间已过则取明天。DST 由 time 包处理
// （不存在的本地时间被跳过，重复的一次取较早——与本项目调度测试同一语义）。
func nextDailyMs(hour, minute *int, from time.Time) int64 {
	h, m := 9, 0 // 默认每天 09:00
	if hour != nil {
		h = clampInt(*hour, 0, 23, 9)
	}
	if minute != nil {
		m = clampInt(*minute, 0, 59, 0)
	}
	day := time.Date(from.Year(), from.Month(), from.Day(), h, m, 0, 0, from.Location())
	if !day.After(from) {
		day = day.AddDate(0, 0, 1)
	}
	return day.UnixMilli()
}

// expireStale 启动补跑窗口之外的 once 作业置为停用（用户可看到后删掉）。
// 只在启动后的第一次 tick 意义最大；平时 next_run 不会积压到超过窗口。
func (s *Scheduler) expireStale(store *SessionStore, now int64) {
	jobs, err := store.ListJobs()
	if err != nil {
		return
	}
	for _, j := range jobs {
		if j.Kind != jobKindOnce || !j.Enabled {
			continue
		}
		if j.RunAtMs != nil && now-*j.RunAtMs > maxCatchUpWindow.Milliseconds() {
			_ = store.SetJobEnabled(j.ID, false)
		}
	}
}

// ─────────────── 绑定给前端 / 模型的操作 ───────────────

// CreateScheduledJob 登记作业（Wails 绑定；工具层也走这里）。
func (c *ChatService) CreateScheduledJob(ownerSessionID, name, prompt, kind string, hour, minute, intervalMinutes *int, runAtMs *int64, maxRuns *int) (string, error) {
	store, err := c.sessionStore()
	if err != nil {
		return "", err
	}
	if err := validateJob(kind, prompt, hour, minute, intervalMinutes, runAtMs); err != nil {
		return "", err
	}
	if _, err := store.GetSession(ownerSessionID); err != nil {
		return "", fmt.Errorf("owner 会话不存在")
	}
	id, err := genID()
	if err != nil {
		return "", err
	}
	now := c.clock().Now().UnixMilli()
	next := nextRunFor(kind, hour, minute, intervalMinutes, runAtMs, time.UnixMilli(now))
	job := ScheduledJob{
		ID: id, OwnerSessionID: ownerSessionID, Name: strings.TrimSpace(name),
		Prompt: strings.TrimSpace(prompt), Kind: kind,
		Hour: hour, Minute: minute, IntervalMinutes: intervalMinutes, RunAtMs: runAtMs,
		NextRunMs: next, Enabled: true, MaxRuns: maxRuns, CreatedAt: now,
	}
	if err := store.InsertJob(job); err != nil {
		return "", err
	}
	return id, nil
}

// nextRunFor 创建时计算首次触发时间。
func nextRunFor(kind string, hour, minute, intervalMinutes *int, runAtMs *int64, from time.Time) int64 {
	switch kind {
	case jobKindOnce:
		if runAtMs != nil {
			return *runAtMs
		}
		return from.UnixMilli() // 立即（调用方应传 runAtMs；此处兜底）
	case jobKindDaily:
		return nextDailyMs(hour, minute, from)
	case jobKindInterval:
		n := 1
		if intervalMinutes != nil && *intervalMinutes > 0 {
			n = *intervalMinutes
		}
		return from.UnixMilli() + int64(n)*60_000
	default:
		return from.UnixMilli()
	}
}

// validateJob 创建时校验（fail fast，模型能立刻看到错误并修正）。
func validateJob(kind, prompt string, hour, minute, intervalMinutes *int, runAtMs *int64) error {
	if strings.TrimSpace(prompt) == "" {
		return fmt.Errorf("作业内容（prompt）为空")
	}
	switch kind {
	case jobKindOnce:
		if runAtMs == nil {
			return fmt.Errorf("once 作业必须提供 runAtMs")
		}
	case jobKindDaily:
		if hour == nil || minute == nil {
			return fmt.Errorf("daily 作业必须提供 hour 与 minute")
		}
	case jobKindInterval:
		if intervalMinutes == nil || *intervalMinutes < 1 {
			return fmt.Errorf("interval 作业必须提供 intervalMinutes >= 1")
		}
	default:
		return fmt.Errorf("未知作业类型 %q（支持 once/daily/interval）", kind)
	}
	return nil
}

// ListScheduledJobs 列出全部作业（绑定给前端）。
func (c *ChatService) ListScheduledJobs() ([]ScheduledJob, error) {
	store, err := c.sessionStore()
	if err != nil {
		return nil, err
	}
	return store.ListJobs()
}

// CancelScheduledJob 停用一个作业（保留记录，用户可在 UI 里重新启用或删除）。
func (c *ChatService) CancelScheduledJob(jobID string) error {
	store, err := c.sessionStore()
	if err != nil {
		return err
	}
	return store.SetJobEnabled(jobID, false)
}

// DeleteScheduledJob 删除作业。
func (c *ChatService) DeleteScheduledJob(jobID string) error {
	store, err := c.sessionStore()
	if err != nil {
		return err
	}
	return store.DeleteJob(jobID)
}

// ResumeScheduledJob 重新启用已停用的作业（next_run 从现在起重算）。
func (c *ChatService) ResumeScheduledJob(jobID string) error {
	store, err := c.sessionStore()
	if err != nil {
		return err
	}
	jobs, err := store.ListJobs()
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if j.ID == jobID {
			next := nextRunFor(j.Kind, j.Hour, j.Minute, j.IntervalMinutes, j.RunAtMs, c.scheduler().clock().Now())
			return store.RescheduleJob(jobID, next)
		}
	}
	return fmt.Errorf("作业不存在: %s", jobID)
}

// jobRow 扫描辅助（避免 sql.Null* 泄漏到 ScheduledJob）。
func scanJob(row interface{ Scan(...any) error }) (ScheduledJob, error) {
	var j ScheduledJob
	var hour, minute, interval, runAt, maxRuns sql.NullInt64
	var enabled int
	if err := row.Scan(&j.ID, &j.OwnerSessionID, &j.Name, &j.Prompt, &j.Kind,
		&hour, &minute, &interval, &runAt,
		&j.LastRunMs, &j.NextRunMs, &enabled, &j.RunCount, &maxRuns, &j.CreatedAt); err != nil {
		return j, err
	}
	j.Enabled = enabled == 1
	if hour.Valid {
		v := int(hour.Int64)
		j.Hour = &v
	}
	if minute.Valid {
		v := int(minute.Int64)
		j.Minute = &v
	}
	if interval.Valid {
		v := int(interval.Int64)
		j.IntervalMinutes = &v
	}
	if runAt.Valid {
		v := runAt.Int64
		j.RunAtMs = &v
	}
	if maxRuns.Valid {
		v := int(maxRuns.Int64)
		j.MaxRuns = &v
	}
	return j, nil
}
