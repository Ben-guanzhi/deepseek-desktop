package main

// agent teams 工具执行体（GAP_PLAN B2b）。
//
// 与 B2a 的 execSpawnAgent 同构：工具层只做「参数解析 + 调宿主 + 渲染结果」，
// 真正的调度在 team.go。宿主用包级 teamHost（main.go 注册，单例安全）。

import (
	"context"
	"fmt"
	"strings"
)

// parseTeamTasks 解析 tasks 参数。
//
// 模型偶尔会把数组元素写成字符串而不是对象，所以两种都接受：
//   - [{"label":"前端","prompt":"..."}, ...]（规范形式）
//   - ["任务A", "任务B"]（退化形式，label 自动编号）
func parseTeamTasks(raw any) ([]TeamTask, error) {
	arr, ok := raw.([]any)
	if !ok {
		// 有些绑定层会把 JSON 数组解成 []map[string]any
		if mm, ok2 := raw.([]map[string]any); ok2 {
			arr = make([]any, len(mm))
			for i, m := range mm {
				arr[i] = m
			}
			ok = true
		}
	}
	if !ok {
		return nil, fmt.Errorf("tasks 必须是数组")
	}
	if len(arr) == 0 {
		return nil, fmt.Errorf("tasks 不能为空")
	}
	out := make([]TeamTask, 0, len(arr))
	for i, item := range arr {
		switch v := item.(type) {
		case map[string]any:
			prompt := ""
			if p, ok := v["prompt"].(string); ok {
				prompt = strings.TrimSpace(p)
			}
			if prompt == "" {
				if p, ok := v["task"].(string); ok {
					prompt = strings.TrimSpace(p)
				}
			}
			if prompt == "" {
				return nil, fmt.Errorf("第 %d 个成员缺少 prompt", i+1)
			}
			label := ""
			if l, ok := v["label"].(string); ok {
				label = l
			}
			out = append(out, TeamTask{Label: label, Prompt: prompt})
		case string:
			p := strings.TrimSpace(v)
			if p == "" {
				return nil, fmt.Errorf("第 %d 个成员的任务为空", i+1)
			}
			out = append(out, TeamTask{Prompt: p})
		default:
			return nil, fmt.Errorf("第 %d 个成员的 tasks 元素类型不支持（需对象或字符串）", i+1)
		}
	}
	return out, nil
}

// execTeamCreate team_create 工具：创建团队并立即返回 team ID。
func execTeamCreate(ctx context.Context, call ToolCall, o toolExecOpts) (string, error) {
	host := teamHostFor(o)
	if host == nil {
		return "", unsupportedf("team", "团队不可用（宿主未注册）")
	}
	goal := strings.TrimSpace(argString(call.Arguments, "goal"))
	if goal == "" {
		return "", fmt.Errorf("team_create 缺少 goal 参数")
	}
	tasks, err := parseTeamTasks(call.Arguments["tasks"])
	if err != nil {
		return "", err
	}
	teamID, err := host.CreateTeam(ctx, o.sessionID, goal, tasks)
	if err != nil {
		return "", err
	}
	// bounded output：只回 ID + 成员数 + 下一步怎么取结果，不塞任务全文。
	return fmt.Sprintf("团队已启动：%s（%d 个成员，共享目标，独立并行）\n"+
		"用 team_status(\"%s\") 查进度，team_results(\"%s\") 取汇总（按任务顺序）。",
		teamID, len(tasks), teamID, teamID), nil
}

// execTeamStatus team_status 工具：查团队进度。
func execTeamStatus(ctx context.Context, call ToolCall, o toolExecOpts) (string, error) {
	host := teamHostFor(o)
	if host == nil {
		return "", unsupportedf("team", "团队不可用（宿主未注册）")
	}
	id := strings.TrimSpace(argString(call.Arguments, "id"))
	if id == "" {
		return "", fmt.Errorf("team_status 缺少 id 参数")
	}
	m, err := host.TeamStatus(id)
	if err != nil {
		return "", err
	}
	return formatTeamStatus(m), nil
}

// execTeamResults team_results 工具：取团队汇总。
func execTeamResults(ctx context.Context, call ToolCall, o toolExecOpts) (string, error) {
	host := teamHostFor(o)
	if host == nil {
		return "", unsupportedf("team", "团队不可用（宿主未注册）")
	}
	id := strings.TrimSpace(argString(call.Arguments, "id"))
	if id == "" {
		return "", fmt.Errorf("team_results 缺少 id 参数")
	}
	m, err := host.TeamResults(id)
	if err != nil {
		return "", err
	}
	if settled, _ := m["settled"].(bool); !settled {
		return fmt.Sprintf("团队仍在运行中。\n%s", formatTeamStatus(m)), nil
	}
	results, _ := m["results"].([]TeamMemberResult)
	if len(results) == 0 {
		return "团队已结束，但没有产出成员结果。", nil
	}
	var b strings.Builder
	state, _ := m["state"].(string)
	b.WriteString(fmt.Sprintf("团队汇总（状态：%s，%d 个成员）：\n", state, len(results)))
	for _, r := range results {
		b.WriteString(fmt.Sprintf("\n── 成员 %d · %s [%s] ──\n", r.Seq+1, r.Label, r.State))
		switch r.State {
		case "done":
			body := strings.TrimSpace(r.Result)
			if body == "" {
				body = "（未产出文本结果）"
			}
			b.WriteString(body)
		default:
			b.WriteString(fmt.Sprintf("未成功完成：%s", r.Error))
		}
		b.WriteString("\n")
	}
	return b.String(), nil
}

// execTeamCancel team_cancel 工具：取消团队。
func execTeamCancel(ctx context.Context, call ToolCall, o toolExecOpts) (string, error) {
	host := teamHostFor(o)
	if host == nil {
		return "", unsupportedf("team", "团队不可用（宿主未注册）")
	}
	id := strings.TrimSpace(argString(call.Arguments, "id"))
	if id == "" {
		return "", fmt.Errorf("team_cancel 缺少 id 参数")
	}
	if err := host.CancelTeam(id); err != nil {
		return "", err
	}
	return fmt.Sprintf("团队 %s 已取消：运行中/等待中的成员已停止，已完成成员的结果保留。", id), nil
}

// formatTeamStatus 把团队状态 map 渲染成简洁可读文本（bounded）。
func formatTeamStatus(m map[string]any) string {
	get := func(k string) string { s, _ := m[k].(string); return s }
	state := get("state")
	members, _ := m["members"].([]map[string]any)
	var b strings.Builder
	b.WriteString(fmt.Sprintf("状态：%s · %v 个成员 · %v 个运行中", state, m["memberCount"], m["running"]))
	if goal := get("goal"); goal != "" {
		b.WriteString(fmt.Sprintf("\n目标：%s", goal))
	}
	for _, mem := range members {
		label, _ := mem["label"].(string)
		st, _ := mem["state"].(string)
		seq, _ := mem["seq"].(int)
		b.WriteString(fmt.Sprintf("\n  %d. %s — %s", seq+1, label, st))
	}
	return b.String()
}
