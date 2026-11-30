package main

// goal 三工具（D1 / DSH_ALIGNMENT_RC3，对齐 DSH `dsh-tool-goal`）：
//
//   create_goal —— 创建持久目标（armed 自动续跑）
//   get_goal    —— 读取当前目标（含 revision，供 CAS 更新）
//   update_goal —— compare-and-set 更新（edit/pause/resume/complete/blocked/clear）
//
// 语义对齐 DSH（见 goalstore.go 头注释）：每会话一个当前目标、revision CAS、
// blocked 携带稳定策略码 + 解释、轮次上限耗尽 → blocked(budget-exhausted)。
//
// 工具结果形态：JSON（目标全字段）或中文错误说明（fail informative）——
// 模型可解析 JSON 的 revision 做后续 update，也可从错误文本直接理解下一步。

import (
	"context"
	"fmt"
	"time"
)

// execGoalTool goal 三工具的统一入口（按 call.Name 分派）。
func execGoalTool(ctx context.Context, call ToolCall, o toolExecOpts) (string, error) {
	if o.store == nil {
		return "", fmt.Errorf("会话存储不可用")
	}
	sid := o.sessionID
	if sid == "" {
		return "", fmt.Errorf("缺少会话标识")
	}
	_ = ctx
	switch call.Name {
	case "create_goal":
		objective := argString(call.Arguments, "objective")
		maxRounds := int(argInt(call.Arguments, "maxGoalRounds"))
		goalID := genIDForGoal()
		g, err := o.store.CreateGoal(sid, goalID, objective, maxRounds)
		if err != nil {
			return "错误：" + err.Error(), nil
		}
		// create 成功 → armed（对齐 DSH：create 显式启动自动续跑）
		if o.armGoal != nil {
			o.armGoal()
		}
		return "目标已创建（自动续跑已启动）。\n" + goalJSON(g), nil
	case "get_goal":
		g, err := o.store.GetGoal(sid)
		if err != nil {
			return "错误：" + err.Error(), nil
		}
		if g == nil {
			return "会话当前没有目标。可用 create_goal 创建一个（长任务跨轮续跑时使用；常规单轮工作不需要）。", nil
		}
		return goalJSON(g), nil
	case "update_goal":
		goalID := argString(call.Arguments, "goal_id")
		action := argString(call.Arguments, "action")
		revision := argInt(call.Arguments, "revision")
		objective := argString(call.Arguments, "objective")
		maxRounds := int(argInt(call.Arguments, "maxGoalRounds"))
		blockedCode := argString(call.Arguments, "blocked_code")
		blockedReason := argString(call.Arguments, "blocked_reason")
		g, err := o.store.UpdateGoal(sid, goalID, action, int64(revision), objective, maxRounds, blockedCode, blockedReason)
		if err != nil {
			return "错误：" + err.Error(), nil
		}
		if g == nil {
			// clear：解除续跑
			if o.disarmGoal != nil {
				o.disarmGoal()
			}
			return "目标已清除。", nil
		}
		switch action {
		case GoalActionPause, GoalActionComplete, GoalActionBlocked:
			// 这三个动作都解除自动续跑（对齐 DSH：pause/complete/block 全部 disarm）
			if o.disarmGoal != nil {
				o.disarmGoal()
			}
		case GoalActionResume:
			// resume 重 arm（对齐 DSH：resume 重启续跑）
			if o.armGoal != nil {
				o.armGoal()
			}
		}
		return "目标已更新（action=" + action + "）。\n" + goalJSON(g), nil
	default:
		return "", fmt.Errorf("未知 goal 工具: %s", call.Name)
	}
}

// genIDForGoal 目标 id（复用会话 id 生成器：时间戳 + 随机字节）。
func genIDForGoal() string {
	id, err := genID()
	if err != nil {
		return fmt.Sprintf("goal-%d", time.Now().UnixMilli())
	}
	return id
}
