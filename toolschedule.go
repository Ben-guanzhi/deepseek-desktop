package main

// schedule 工具执行体（GAP_PLAN B4）。
//
// 模型可见的入口：schedule_create / schedule_list / schedule_cancel /
// schedule_delete。用户也可以直接在 UI 里管理（同一个 ChatService 绑定）。
//
// 设计要点（agent-experience）：
//   - 行为而非机制：说「到点会发生什么」，不说 DB/tick 内部；
//   - bounded output：列表只回 id/name/kind/next_run 摘要，prompt 全文按需查；
//   - 参数规则放在参数描述里（何时必填、取值范围）。

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// schedulerFor 从工具执行选项解析调度器；未注入时回退到全局默认实例。
func schedulerFor(o toolExecOpts) *Scheduler {
	if o.scheduler != nil {
		return o.scheduler
	}
	return scheduler
}

// execScheduleCreate schedule_create：登记一个到点触发的任务。
func execScheduleCreate(ctx context.Context, call ToolCall, o toolExecOpts) (string, error) {
	if schedulerFor(o) == nil {
		return "", fmt.Errorf("定时任务不可用（调度器未启动）")
	}
	prompt := strings.TrimSpace(argString(call.Arguments, "prompt"))
	name := strings.TrimSpace(argString(call.Arguments, "name"))
	kind := strings.TrimSpace(argString(call.Arguments, "kind"))
	if kind == "" {
		kind = jobKindOnce
	}
	// 可选数值参数：存在才传（nil = 未提供）
	numOpt := func(key string) *int {
		if v, ok := call.Arguments[key].(float64); ok {
			n := int(v)
			return &n
		}
		if v, ok := call.Arguments[key].(int); ok {
			n := v
			return &n
		}
		return nil
	}
	var hour, minute, interval *int
	if k := numOpt("hour"); k != nil {
		hour = k
	}
	if k := numOpt("minute"); k != nil {
		minute = k
	}
	if k := numOpt("intervalMinutes"); k != nil {
		interval = k
	}
	var runAt *int64
	if v, ok := call.Arguments["runAtMs"].(float64); ok {
		n := int64(v)
		runAt = &n
	} else if v, ok := call.Arguments["runAtMs"].(int64); ok {
		runAt = &v
	} else if kind == jobKindOnce && runAt == nil {
		// 允许模型用「N 分钟后」表达 once：delayMinutes
		if d := numOpt("delayMinutes"); d != nil && *d > 0 {
			n := time.Now().Add(time.Duration(*d) * time.Minute).UnixMilli()
			runAt = &n
		}
	}
	var maxRuns *int
	maxRuns = numOpt("maxRuns")

	id, err := schedulerFor(o).chat.CreateScheduledJob(o.sessionID, name, prompt, kind, hour, minute, interval, runAt, maxRuns)
	if err != nil {
		return "", err
	}
	jobs, _ := schedulerFor(o).chat.ListScheduledJobs()
	var next string
	for _, j := range jobs {
		if j.ID == id {
			next = formatJobNextRun(j, time.Now())
		}
	}
	return fmt.Sprintf("定时任务已登记（%s）。\n触发：%s\n用 schedule_list 查看全部任务，schedule_cancel(\"%s\") 取消。",
		id, next, id), nil
}

// execScheduleList schedule_list：列出当前会话的全部任务（bounded）。
func execScheduleList(ctx context.Context, call ToolCall, o toolExecOpts) (string, error) {
	if schedulerFor(o) == nil {
		return "", fmt.Errorf("定时任务不可用（调度器未启动）")
	}
	jobs, err := schedulerFor(o).chat.ListScheduledJobs()
	if err != nil {
		return "", err
	}
	// 只列本会话名下的（别的会话的任务与当前对话无关）
	var mine []ScheduledJob
	for _, j := range jobs {
		if j.OwnerSessionID == o.sessionID {
			mine = append(mine, j)
		}
	}
	if len(mine) == 0 {
		return "当前会话没有定时任务。", nil
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("共 %d 个定时任务：\n", len(mine)))
	now := time.Now()
	for _, j := range mine {
		state := "启用"
		if !j.Enabled {
			state = "已停用"
		}
		b.WriteString(fmt.Sprintf("\n· %s [%s/%s] %s\n  触发：%s · %s",
			shortID(j.ID), j.Kind, state, j.Name, formatJobNextRun(j, now), truncateText(j.Prompt, 80)))
	}
	return b.String(), nil
}

// execScheduleCancel schedule_cancel：停用任务（保留记录）。
func execScheduleCancel(ctx context.Context, call ToolCall, o toolExecOpts) (string, error) {
	if schedulerFor(o) == nil {
		return "", fmt.Errorf("定时任务不可用（调度器未启动）")
	}
	id := strings.TrimSpace(argString(call.Arguments, "id"))
	if id == "" {
		return "", fmt.Errorf("schedule_cancel 缺少 id 参数")
	}
	if err := schedulerFor(o).chat.CancelScheduledJob(id); err != nil {
		return "", err
	}
	return fmt.Sprintf("任务 %s 已停用（记录保留；schedule_resume 可重新启用）。", shortID(id)), nil
}

// execScheduleDelete schedule_delete：彻底删除任务。
func execScheduleDelete(ctx context.Context, call ToolCall, o toolExecOpts) (string, error) {
	if schedulerFor(o) == nil {
		return "", fmt.Errorf("定时任务不可用（调度器未启动）")
	}
	id := strings.TrimSpace(argString(call.Arguments, "id"))
	if id == "" {
		return "", fmt.Errorf("schedule_delete 缺少 id 参数")
	}
	if err := schedulerFor(o).chat.DeleteScheduledJob(id); err != nil {
		return "", err
	}
	return fmt.Sprintf("任务 %s 已删除。", shortID(id)), nil
}

// execScheduleResume schedule_resume：重新启用已停用的任务。
func execScheduleResume(ctx context.Context, call ToolCall, o toolExecOpts) (string, error) {
	if schedulerFor(o) == nil {
		return "", fmt.Errorf("定时任务不可用（调度器未启动）")
	}
	id := strings.TrimSpace(argString(call.Arguments, "id"))
	if id == "" {
		return "", fmt.Errorf("schedule_resume 缺少 id 参数")
	}
	if err := schedulerFor(o).chat.ResumeScheduledJob(id); err != nil {
		return "", err
	}
	return fmt.Sprintf("任务 %s 已重新启用。", shortID(id)), nil
}

// formatJobNextRun 人话描述下一次触发时间。
func formatJobNextRun(j ScheduledJob, now time.Time) string {
	if !j.Enabled {
		return "已停用"
	}
	next := time.UnixMilli(j.NextRunMs)
	switch j.Kind {
	case jobKindOnce:
		return "一次性 · " + next.Format("2006-01-02 15:04")
	case jobKindDaily:
		h, m := 9, 0
		if j.Hour != nil {
			h = *j.Hour
		}
		if j.Minute != nil {
			m = *j.Minute
		}
		return fmt.Sprintf("每天 %02d:%02d · 下次 %s", h, m, next.Format("01-02 15:04"))
	case jobKindInterval:
		n := 0
		if j.IntervalMinutes != nil {
			n = *j.IntervalMinutes
		}
		return fmt.Sprintf("每 %d 分钟 · 下次 %s", n, next.Format("15:04"))
	default:
		return next.Format("2006-01-02 15:04")
	}
}

// shortID 截短 ID 展示（ID 很长，界面/工具结果里取前 8 位即可辨识）。
func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}
