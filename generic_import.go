package main

// generic_import.go — 通用会话导入兜底（V 组 / SESSION_IMPORT.md §3.3 最后一个平台）。
//
// 宽容解析：任何「消息列表」形态的 JSON/JSONL 都尝试导入——
//   ① JSON 数组：[{role, content}, ...]
//   ② JSON 包装：{messages:[...]} / {conversations:[...]}（每个 conversation 一个会话）
//   ③ JSONL：每行一个 {role, content}（单会话）
// 字段别名（真实导出格式五花八门）：role: role/sender/from；content: content/text/message；
//   时间: timestamp/create_time/created_at（秒/毫秒/ISO8601 统一探测）。
//
// role 归一：user/human → user；assistant/bot/AI/model → assistant；
//   system → assistant（本项目模型层无独立 system 角色，导入为 assistant 前缀标注）；
//   tool/function → 折叠为「[工具结果] …」user 消息。
//
// 分辨失败条件（如实）：没有 messages/数组形态，或全部条目 role+content 都缺失 → 报错。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// parseGenericImportFile 宽容解析入口。
func parseGenericImportFile(path string) ([]*parsedChatgptConversation, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimPrefix(string(data), "\uFEFF")

	// 先试 JSONL（每行一个对象；非 JSONL 的多行 JSON 首行解析必失败 → 走整体解析）
	if convs := parseGenericJSONL(trimmed); len(convs) > 0 {
		return convs, nil
	}

	// 整体 JSON
	var probe any
	if err := json.Unmarshal([]byte(trimmed), &probe); err != nil {
		return nil, fmt.Errorf("不是 JSON/JSONL 会话文件: %w", err)
	}
	switch v := probe.(type) {
	case []any:
		// 数组 = 一个会话的消息序列
		p := genericMessagesToConversation(v, "")
		if p == nil {
			return nil, fmt.Errorf("数组元素缺少 role/content 字段")
		}
		return []*parsedChatgptConversation{p}, nil
	case map[string]any:
		// 包装形态：messages / conversations
		if msgs, ok := v["messages"].([]any); ok {
			p := genericMessagesToConversation(msgs, genericTitle(v))
			if p == nil {
				return nil, fmt.Errorf("messages 元素缺少 role/content 字段")
			}
			return []*parsedChatgptConversation{p}, nil
		}
		if convs, ok := v["conversations"].([]any); ok {
			return genericConversationsList(convs)
		}
		return nil, fmt.Errorf("未识别的 JSON 形态（预期数组 / {messages} / {conversations}）")
	default:
		return nil, fmt.Errorf("不是会话文件（顶层应为数组或对象）")
	}
}

// parseGenericJSONL 每行一个 {role, content} 的单会话 JSONL。
func parseGenericJSONL(trimmed string) []*parsedChatgptConversation {
	lines := strings.Split(trimmed, "\n")
	// 预检：首行必须能解析出对象（排除多行 JSON 的续行）
	first := strings.TrimSpace(lines[0])
	if first == "" || !strings.HasPrefix(first, "{") {
		return nil
	}
	var probe map[string]any
	if json.Unmarshal([]byte(first), &probe) != nil {
		return nil
	}
	p := &parsedChatgptConversation{Title: "导入的会话"}
	ok := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil {
			continue // 坏行跳过
		}
		role := genericRole(m)
		content, reasoning := genericContentPair(m)
		if content == "" {
			continue
		}
		ok = true
		p.Messages = append(p.Messages, importedMessagePair{
			Role: role, Content: content, Reasoning: reasoning, At: genericTime(m),
		})
	}
	if !ok {
		return nil
	}
	p.MessageCount = len(p.Messages)
	deriveGenericTimes(p)
	if p.Title == "导入的会话" {
		p.Title = genericTitleFromMessages(p.Messages)
	}
	return []*parsedChatgptConversation{p}
}

// genericConversationsList {conversations:[...]}——每个元素可能自带 messages/chat_messages，
// 否则整个元素当一条消息（宽容）。
func genericConversationsList(items []any) ([]*parsedChatgptConversation, error) {
	var out []*parsedChatgptConversation
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		// 有 messages/chat_messages 字段 → 子会话
		hasSub := false
		for _, key := range []string{"messages", "chat_messages"} {
			if msgs, ok := m[key].([]any); ok && len(msgs) > 0 {
				if p := genericMessagesToConversation(msgs, genericTitle(m)); p != nil {
					out = append(out, p)
				}
				hasSub = true
				break
			}
		}
		if hasSub {
			continue
		}
		// 单消息形态 → 聚为一个会话的补充（宽容处理：单独成会话）
		role := genericRole(m)
		contentText, contentReasoning := genericContentPair(m)
		if contentText != "" {
			p := &parsedChatgptConversation{Title: genericTitle(m), Messages: []importedMessagePair{
				{Role: role, Content: contentText, Reasoning: contentReasoning, At: genericTime(m)},
			}}
			p.MessageCount = 1
			deriveGenericTimes(p)
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("conversations 中无可导入的消息")
	}
	return out, nil
}

// genericMessagesToConversation 消息数组 → 会话（空/全非法返回 nil）。
func genericMessagesToConversation(items []any, title string) *parsedChatgptConversation {
	p := &parsedChatgptConversation{Title: title}
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role := genericRole(m)
		content, reasoning := genericContentPair(m)
		if content == "" {
			continue
		}
		p.Messages = append(p.Messages, importedMessagePair{
			Role: role, Content: content, Reasoning: reasoning, At: genericTime(m),
		})
	}
	if len(p.Messages) == 0 {
		return nil
	}
	p.MessageCount = len(p.Messages)
	deriveGenericTimes(p)
	if p.Title == "" {
		p.Title = genericTitleFromMessages(p.Messages)
	}
	return p
}

// genericRole role 字段归一（别名探测）。
func genericRole(m map[string]any) string {
	raw := ""
	for _, key := range []string{"role", "sender", "from"} {
		if s, ok := m[key].(string); ok && s != "" {
			raw = strings.ToLower(strings.TrimSpace(s))
			break
		}
	}
	switch raw {
	case "user", "human":
		return "user"
	case "assistant", "bot", "ai", "model", "chatgpt", "claude", "deepseek":
		return "assistant"
	case "system":
		return "assistant" // 系统消息导入为 assistant 前缀（本模型层无独立 system 角色）
	case "tool", "function":
		return "tool"
	case "":
		return "assistant" // 无 role 的条目按 assistant（宽容）
	default:
		return raw
	}
}

// genericContentPair content + reasoning 字段宽容提取（reasoning 识别对象形态的
// thinking_chain/reasoning/thinking 子字段——与 DeepSeek exporter 语义对齐）。
func genericContentPair(m map[string]any) (string, string) {
	reasoning := ""

	for _, key := range []string{"content", "text", "message"} {
		raw, ok := m[key]
		if !ok {
			continue
		}
		switch v := raw.(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v), reasoning
			}
		case []any:
			// 多模态数组：text 段拼接
			var parts []string
			for _, seg := range v {
				switch s := seg.(type) {
				case string:
					parts = append(parts, s)
				case map[string]any:
					if t, ok := s["text"].(string); ok && t != "" {
						parts = append(parts, t)
					}
				}
			}
			if joined := strings.TrimSpace(strings.Join(parts, "\n")); joined != "" {
				return joined, reasoning
			}
		case map[string]any:
			// 对象形态：final_answer/text 为主文，thinking_chain/reasoning/thinking 为思考
			for _, sub := range []string{"thinking_chain", "reasoning", "thinking"} {
				if t, ok := v[sub].(string); ok && strings.TrimSpace(t) != "" {
					reasoning = strings.TrimSpace(t)
					break
				}
			}
			for _, sub := range []string{"final_answer", "text", "content"} {
				if t, ok := v[sub].(string); ok && strings.TrimSpace(t) != "" {
					return strings.TrimSpace(t), reasoning
				}
			}
			return "", reasoning
		}
	}
	return "", reasoning
}

// genericTime 时间字段宽容探测（秒/毫秒/ISO8601）。
func genericTime(m map[string]any) int64 {
	for _, key := range []string{"timestamp", "create_time", "created_at", "time"} {
		raw, ok := m[key]
		if !ok {
			continue
		}
		switch v := raw.(type) {
		case float64:
			if v <= 0 {
				continue
			}
			if v < 100000000000 {
				return int64(v * 1000) // 秒
			}
			return int64(v) // 毫秒
		case string:
			if t := parseClaudeTime(v); t > 0 {
				return t
			}
		}
	}
	return 0
}

// genericTitle 从包装对象提取标题。
func genericTitle(m map[string]any) string {
	for _, key := range []string{"title", "name", "conversation_title"} {
		if s, ok := m[key].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// genericTitleFromMessages 首条 user 消息前 24 字。
func genericTitleFromMessages(msgs []importedMessagePair) string {
	for _, m := range msgs {
		if m.Role == "user" && m.Content != "" {
			return truncateText(strings.TrimSpace(m.Content), 24)
		}
	}
	return "导入的会话"
}

// deriveGenericTimes 时间范围。
func deriveGenericTimes(p *parsedChatgptConversation) {
	for _, m := range p.Messages {
		if p.FirstAt == 0 || (m.At > 0 && m.At < p.FirstAt) {
			p.FirstAt = m.At
		}
		if m.At > p.LastAt {
			p.LastAt = m.At
		}
	}
}

// ── 落库 + 绑定（V1）────────────────────────────────────────────

// importGenericConversation 落库（工具角色折叠为 user 前缀消息）。
func importGenericConversation(s *SessionStore, p *parsedChatgptConversation) (string, error) {
	if p == nil || len(p.Messages) == 0 {
		return "", fmt.Errorf("空会话（无消息）")
	}
	// tool 角色折叠（与 DSH/ChatGPT 导入同构——本项目消息层无 tool 角色）
	var final []importedMessagePair
	for _, m := range p.Messages {
		if m.Role == "tool" {
			resultText := m.Content
			// 截断超长工具结果（与 DSH/ChatGPT 导入的 8000 字阈值一致）
			if len(resultText) > 8000 {
				resultText = resultText[:8000] + "\n…（导入时截断）"
			}
			final = append(final, importedMessagePair{Role: "user", Content: "[工具结果] " + resultText, At: m.At})
			continue
		}
		if m.Role == "system" {
			final = append(final, importedMessagePair{Role: "assistant", Content: "[系统] " + m.Content, At: m.At})
			continue
		}
		final = append(final, m)
	}
	p.Messages = final
	return importChatgptConversation(s, p)
}

// genericImportPreview 通用导入预览。
type genericImportPreview struct {
	Path           string `json:"path"`
	Title          string `json:"title"`
	MessageCount   int    `json:"messageCount"`
	FirstAt        int64  `json:"firstAt"`
	LastAt         int64  `json:"lastAt"`
	ConversationID string `json:"conversationId,omitempty"`
	Error          string `json:"error,omitempty"`
}

// GenericImportPreviewFile 宽容解析一个会话文件返回预览。
func (s *SessionStore) GenericImportPreviewFile(path string) ([]genericImportPreview, error) {
	convs, err := parseGenericImportFile(path)
	if err != nil {
		return nil, err
	}
	out := make([]genericImportPreview, 0, len(convs))
	for _, c := range convs {
		item := genericImportPreview{
			Path: path, Title: c.Title, MessageCount: c.MessageCount,
			FirstAt: c.FirstAt, LastAt: c.LastAt, ConversationID: c.ConvID,
		}
		if c.MessageCount == 0 {
			item.Error = "空会话（无消息）"
		}
		out = append(out, item)
	}
	sortPreviewByLastAt(out)
	return out, nil
}

// GenericImportExecute 导入（按文件）。
func (s *SessionStore) GenericImportExecute(paths []string) dshImportResult {
	res := dshImportResult{NewIDs: []string{}}
	for _, path := range paths {
		convs, err := parseGenericImportFile(path)
		if err != nil {
			res.Errors = append(res.Errors, filepath.Base(path)+": "+err.Error())
			continue
		}
		for _, c := range convs {
			newID, err := importGenericConversation(s, c)
			if err != nil {
				if strings.Contains(err.Error(), "空会话") {
					res.Skipped++
					continue
				}
				res.Skipped++
				res.Errors = append(res.Errors, c.Title+": "+err.Error())
				continue
			}
			res.Imported++
			res.NewIDs = append(res.NewIDs, newID)
		}
	}
	return res
}

