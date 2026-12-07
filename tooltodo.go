package main

// todo 工具（A5，对齐 DSH `dsh-tool-todo` / Claude Code todoWrite / Pi）：
// 让模型维护一个**任务清单**并在 UI 上可见——长任务不跑偏的核心机制。
//
// 设计取舍（与 DSH 语义一致）：
//   - **每会话一份、整体覆盖**（last-write-wins）：模型每次调用给出**完整列表**，
//     由模型自己决定增删改。增量式 API（add/remove）会让「模型漏掉某条」变成静默丢失。
//   - **独立表而非消息条目**：清单不进消息树（不参与分支/投影）、不计 token 估算、
//     重启可见。messages 表只承载对话；把清单塞进消息会让树语义变复杂且污染投影。
//   - 工具结果回显完整清单（模型据此确认自己写对了）。
//
// 与 question 工具的关系：question 是「模型问用户」，todo 是「模型管理自己的计划」——
// 两者都让模型在长任务里保持节奏，但通道与持久化都独立。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// todoItem 一条待办。status ∈ {pending, in_progress, completed, cancelled}。
type todoItem struct {
	Text   string `json:"text"`
	Status string `json:"status"`
}

// normalizeTodoStatus 归一化状态值（大小写不敏感、容忍常见变体）。
func normalizeTodoStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "pending", "todo", "open", "":
		return "pending"
	case "in_progress", "doing", "active", "in-progress", "wip":
		return "in_progress"
	case "completed", "done", "complete", "finished":
		return "completed"
	case "cancelled", "canceled", "abandoned", "skipped":
		return "cancelled"
	default:
		return "pending"
	}
}

// parseTodoItems 从工具参数解析清单。
// 支持两种形态：
//  1. items: [{text, status}] —— 推荐
//  2. items: ["任务A", "任务B"] —— 简写（全部 pending）
//
// 也容忍顶层把数组放在 "todos" / "tasks" 键下。
func parseTodoItems(args map[string]any) ([]todoItem, error) {
	raw, ok := args["items"]
	if !ok {
		raw, ok = args["todos"]
	}
	if !ok {
		raw, ok = args["tasks"]
	}
	if !ok {
		return nil, fmt.Errorf("缺少 items 参数：请给出完整的待办清单（数组）")
	}
	arr, ok := raw.([]any)
	if !ok {
		// 容忍 JSON 字符串形态（模型偶尔给字符串）
		if s, isStr := raw.(string); isStr {
			var parsed []todoItem
			if err := json.Unmarshal([]byte(s), &parsed); err == nil && len(parsed) > 0 {
				return normalizeTodoItems(parsed), nil
			}
		}
		return nil, fmt.Errorf("items 必须是数组")
	}
	out := make([]todoItem, 0, len(arr))
	for _, v := range arr {
		switch t := v.(type) {
		case string:
			t = strings.TrimSpace(t)
			if t != "" {
				out = append(out, todoItem{Text: t, Status: "pending"})
			}
		case map[string]any:
			text, _ := t["text"].(string)
			text = strings.TrimSpace(text)
			if text == "" {
				continue
			}
			status, _ := t["status"].(string)
			out = append(out, todoItem{Text: text, Status: normalizeTodoStatus(status)})
		default:
			// 其它类型跳过而非报错：模型的偶发格式漂移不该中断整轮
			continue
		}
	}
	return out, nil
}

func normalizeTodoItems(items []todoItem) []todoItem {
	out := make([]todoItem, 0, len(items))
	for _, it := range items {
		it.Text = strings.TrimSpace(it.Text)
		if it.Text == "" {
			continue
		}
		it.Status = normalizeTodoStatus(it.Status)
		out = append(out, it)
	}
	return out
}

// renderTodoResult 把清单渲染为工具结果（回显给模型，确认写对了）。
func renderTodoResult(items []todoItem) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("待办清单已更新（共 %d 项）：\n", len(items)))
	for i, it := range items {
		mark := "☐"
		switch it.Status {
		case "in_progress":
			mark = "◐"
		case "completed":
			mark = "☑"
		case "cancelled":
			mark = "✕"
		}
		b.WriteString(fmt.Sprintf("%d. %s [%s] %s\n", i+1, mark, it.Status, it.Text))
	}
	return strings.TrimRight(b.String(), "\n")
}

// execTodo todo 工具的执行体。workDir 未用：签名与其它 exec* 对齐。
func execTodo(ctx context.Context, call ToolCall, sessionID string, store *SessionStore) (string, error) {
	items, err := parseTodoItems(call.Arguments)
	if err != nil {
		return "", err
	}
	if len(items) == 0 {
		// 显式清空：删行（而非写空数组），保持「无清单」与「空清单」语义一致
		if store != nil {
			if err := store.ClearTodoList(sessionID); err != nil {
				return "待办清单已清空（注意：删除持久化记录失败：" + err.Error() + "）", nil
			}
		}
		return "待办清单已清空。", nil
	}
	// 持久化（按会话，整体覆盖）。store 缺失（异常态）时降级：
	// 仍回显清单给模型，但明确告知未持久化——不让整轮失败。
	if store == nil {
		return renderTodoResult(items) + "\n\n（注意：当前无法持久化此清单，重启后可能丢失。）", nil
	}
	if err := store.SetTodoList(sessionID, items); err != nil {
		return renderTodoResult(items) + "\n\n（注意：清单保存失败：" + err.Error() + "）", nil
	}
	return renderTodoResult(items), nil
}
