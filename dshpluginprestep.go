package main

// P2-1 agent/pre-step 载荷序列化（PLUGIN_HOSTING_EVAL.md §5.6 P2）。
//
// reqMessage 含 json.RawMessage content 与 tool_calls——桥接面用简化视图：
// {role, content(字符串或字符串数组), tool_calls?}。工具调用消息的 content 为 null，
// 序列化成 "" 并保留 tool_calls 原样（插件改写 tool_calls 属 P3 面，P2 只透传）。

import (
	"encoding/json"
	"strings"
)

// serializeReqMessages reqMessage → 桥接简化视图。
func serializeReqMessages(msgs []reqMessage) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		entry := map[string]any{"role": m.Role}
		var text string
		_ = json.Unmarshal(m.Content, &text) // 字符串形态
		if text == "" {
			// 多模态数组形态：拼接文本段（图像段以 [image] 占位）
			var parts []map[string]any
			if json.Unmarshal(m.Content, &parts) == nil && len(parts) > 0 {
				var sb strings.Builder
				for _, p := range parts {
					if t, ok := p["text"].(string); ok {
						sb.WriteString(t)
					} else if _, isImg := p["image_url"]; isImg {
						sb.WriteString("[image]")
					}
				}
				text = sb.String()
			}
		}
		entry["content"] = text
		if len(m.ToolCalls) > 0 {
			entry["tool_calls"] = m.ToolCalls
			entry["tool_call_id"] = m.ToolCallID
		} else if m.ToolCallID != "" {
			entry["tool_call_id"] = m.ToolCallID
		}
		out = append(out, entry)
	}
	return out
}

// deserializeReqMessages 桥接简化视图 → reqMessage（插件改写后的消息序列）。
// content 统一为字符串形态（插件改写场景是文本级）；role 非法条目丢弃；
// 全部丢弃时返回 nil（调用方按原 conversation 继续——fail-open）。
func deserializeReqMessages(entries []any) ([]reqMessage, error) {
	out := make([]reqMessage, 0, len(entries))
	for _, raw := range entries {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		switch role {
		case "user", "assistant", "system", "tool":
		default:
			continue
		}
		content, _ := m["content"].(string)
		data, err := json.Marshal(content)
		if err != nil {
			continue
		}
		entry := reqMessage{Role: role, Content: data}
		// tool_calls 透传（插件不改写；保留 assistant 工具调用消息的完整性）
		if tcs, ok := m["tool_calls"].([]any); ok && len(tcs) > 0 {
			if b, err := json.Marshal(tcs); err == nil {
				var wires []toolCallWire
				if json.Unmarshal(b, &wires) == nil {
					entry.ToolCalls = wires
				}
			}
		}
		if tcid, ok := m["tool_call_id"].(string); ok {
			entry.ToolCallID = tcid
		}
		out = append(out, entry)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}
