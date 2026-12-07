package main

// chatgpt_import.go — ChatGPT 导出会话导入适配层（T 组 / SESSION_IMPORT.md §3 基线第二平台）。
//
// ChatGPT 数据导出（Settings → Data Controls → Export，邮件 ZIP 内 conversations.json）：
//
//	顶层：会话数组（或 {conversations:[...]}；新版分片 conversations-000.json 等——
//	      文件名含 "conversations" 且 JSON 为数组/包装时按同格式处理）
//	每会话：{title, create_time, update_time, conversation_id, current_node, mapping}
//	mapping：{root:{parent:null,children:[]}, <uuid>:{parent,children[],message}}
//	message：{id, author:{role,name?}, create_time,
//	          content:{content_type, parts[], thoughts?[]},
//	          metadata:{model_slug,...}, recipient:'all'|工具名, channel, end_turn}
//
// 主线提取：从 current_node 沿 parent 回溯到 root，反转 = 活动分支线性链
// （regenerate 分支的落选答案不导入——与 DSH 导入「线性主链」语义一致）。
//
// 消息取舍（对齐 DSH 导入的取舍原则）：
//   - user（content_type text/multimodal_text）→ user 消息（parts 拼接；image_asset_pointer
//     记引用占位——ChatGPT 导出不内嵌图像二进制，asset_pointer 是 DAE 服务路径）
//   - assistant text → assistant 消息；thoughts[] → Reasoning 字段
//   - recipient!=='all' 的 assistant 节点（工具调用）→ 与后续 tool 角色结果折叠为
//     「[工具调用] name(args)」+「[工具结果] …」两条（与 DSH 导入同构）
//   - 系统注入（model_set_context / model_editable_context 伪 assistant）跳过
//   - 空占位节点（无 parts 的 assistant）跳过
//
// 时间：create_time 是 Unix 秒（浮点）→ 毫秒。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// chatgptConversation ChatGPT 导出的一个会话（最小解析形态）。
type chatgptConversation struct {
	Title          string                     `json:"title"`
	CreateTime     float64                    `json:"create_time"`
	UpdateTime     float64                    `json:"update_time"`
	ConversationID string                     `json:"conversation_id"`
	CurrentNode    string                     `json:"current_node"`
	Mapping        map[string]json.RawMessage `json:"mapping"`
}

// chatgptNode mapping 节点。
type chatgptNode struct {
	ID       string          `json:"id"`
	Parent   string          `json:"parent"`
	Children []string        `json:"children"`
	Message  *chatgptMessage `json:"message"`
}

// chatgptMessage message 形态（宽松解析——content 用原始 JSON 二次处理）。
type chatgptMessage struct {
	ID     string `json:"id"`
	Author struct {
		Role string `json:"role"`
		Name string `json:"name"`
	} `json:"author"`
	CreateTime float64         `json:"create_time"`
	Content    json.RawMessage `json:"content"`
	Metadata   struct {
		ModelSlug string `json:"model_slug"`
	} `json:"metadata"`
	Recipient string `json:"recipient"`
	Channel   string `json:"channel"`
	EndTurn   *bool  `json:"end_turn"`
}

// chatgptContent content 的结构化形态。
type chatgptContent struct {
	ContentType string            `json:"content_type"`
	Parts       []json.RawMessage `json:"parts"`
	Text        string            `json:"text"`
	Thoughts    []struct {
		Summary string `json:"summary"`
		Content string `json:"content"`
	} `json:"thoughts"`
}

// parseChatgptExportFile 解析 ChatGPT 导出文件（conversations.json / 分片）→ 预览集。
// 支持形态：数组、{conversations:[...]}。
func parseChatgptExportFile(path string) ([]*parsedChatgptConversation, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var conversations []chatgptConversation
	// 容忍 BOM
	trimmed := strings.TrimPrefix(string(data), "\uFEFF")
	// 形态 1：顶层数组
	if err := json.Unmarshal([]byte(trimmed), &conversations); err != nil {
		// 形态 2：{conversations:[...]}
		var wrap struct {
			Conversations []chatgptConversation `json:"conversations"`
		}
		if err2 := json.Unmarshal([]byte(trimmed), &wrap); err2 != nil {
			return nil, fmt.Errorf("不是 ChatGPT 导出格式（预期会话数组）: %w", err)
		}
		conversations = wrap.Conversations
	}
	out := make([]*parsedChatgptConversation, 0, len(conversations))
	for i := range conversations {
		out = append(out, parseChatgptConversation(&conversations[i]))
	}
	return out, nil
}

// parsedChatgptConversation 与 parsedDshSession 同构（落库层复用）。
type parsedChatgptConversation struct {
	Title        string
	Model        string
	Messages     []importedMessagePair
	FirstAt      int64
	LastAt       int64
	ConvID       string
	MessageCount int
}

// parseChatgptConversation 提取活动分支的线性消息链。
func parseChatgptConversation(c *chatgptConversation) *parsedChatgptConversation {
	p := &parsedChatgptConversation{Title: strings.TrimSpace(c.Title), ConvID: c.ConversationID}

	// 解析 mapping 节点（RawMessage → 结构）
	nodes := map[string]*chatgptNode{}
	for id, raw := range c.Mapping {
		var n chatgptNode
		if json.Unmarshal(raw, &n) != nil {
			continue
		}
		if n.ID == "" {
			n.ID = id
		}
		nodes[id] = &n
	}

	// 主线：current_node 沿 parent 回溯到 root，反转。
	// current_node 缺失/无效时回退：第一个有 message 的节点的 first-child 链。
	path := chatgptActivePath(nodes, c.CurrentNode)

	// 沿主线折叠工具调用对
	var pendingTool *struct {
		Name string
		Args string
		At   float64
	}
	flushTool := func(resultText string) {
		if pendingTool == nil {
			return
		}
		p.Messages = append(p.Messages, importedMessagePair{
			Role:    "assistant",
			Content: fmt.Sprintf("[工具调用] %s(%s)", pendingTool.Name, summarizeArgs(pendingTool.Args)),
			At:      msFromUnixSec(pendingTool.At),
		})
		if resultText != "" {
			if len(resultText) > 8000 {
				resultText = resultText[:8000] + "\n…（导入时截断，原文见 ChatGPT 导出）"
			}
			p.Messages = append(p.Messages, importedMessagePair{
				Role: "user", Content: "[工具结果] " + resultText,
				At: msFromUnixSec(pendingTool.At),
			})
		}
		pendingTool = nil
	}

	for _, id := range path {
		node := nodes[id]
		if node == nil || node.Message == nil {
			continue
		}
		m := node.Message
		role := strings.ToLower(m.Author.Role)
		at := msFromUnixSec(m.CreateTime)
		var ct chatgptContent
		_ = json.Unmarshal(m.Content, &ct)

		// 系统注入跳过（ChatGPT 伪 assistant 的模型上下文）
		joined := chatgptPartsText(ct)
		lower := strings.ToLower(joined)
		if strings.Contains(lower, "model_set_context") || strings.Contains(lower, "model_editable_context") {
			continue
		}

		switch role {
		case "user":
			flushTool("")
			if joined == "" {
				continue
			}
			p.Messages = append(p.Messages, importedMessagePair{Role: "user", Content: joined, At: at})
		case "assistant":
			// 工具调用节点（recipient 非 all）
			if m.Recipient != "" && m.Recipient != "all" {
				// 参数：parts[0] 是 JSON 字符串（工具入参）
				args := ""
				if len(ct.Parts) > 0 {
					var s string
					if json.Unmarshal(ct.Parts[0], &s) == nil {
						args = s
					} else {
						args = string(ct.Parts[0])
					}
				}
				// 前一个未闭合的工具调用先闭合（无结果）
				flushTool("")
				pendingTool = &struct {
					Name string
					Args string
					At   float64
				}{m.Recipient, args, m.CreateTime}
				continue
			}
			// 思考摘要 → Reasoning
			var reasoning string
			if ct.ContentType == "thoughts" {
				var parts []string
				for _, th := range ct.Thoughts {
					seg := strings.TrimSpace(th.Content)
					if seg == "" {
						seg = strings.TrimSpace(th.Summary)
					}
					if seg != "" {
						parts = append(parts, seg)
					}
				}
				reasoning = strings.Join(parts, "\n\n")
			}
			// 正文（空占位节点跳过——OpenAI 的真实占位 assistant）
			if joined == "" && reasoning == "" {
				continue
			}
			flushTool("")
			if m.Metadata.ModelSlug != "" {
				p.Model = m.Metadata.ModelSlug
			}
			p.Messages = append(p.Messages, importedMessagePair{
				Role: "assistant", Content: joined, Reasoning: reasoning, At: at,
			})
		case "tool":
			var resultText string
			if ct.Text != "" {
				resultText = ct.Text
			} else {
				resultText = joined
			}
			flushTool(resultText)
		}
	}
	// 尾部悬空工具调用
	flushTool("")

	// 时间范围
	for _, m := range p.Messages {
		if p.FirstAt == 0 || (m.At > 0 && m.At < p.FirstAt) {
			p.FirstAt = m.At
		}
		if m.At > p.LastAt {
			p.LastAt = m.At
		}
	}
	p.MessageCount = len(p.Messages)
	// 标题兜底
	if p.Title == "" {
		for _, m := range p.Messages {
			if m.Role == "user" && m.Content != "" {
				p.Title = truncateText(strings.TrimSpace(m.Content), 24)
				break
			}
		}
	}
	if p.Title == "" {
		p.Title = "导入的 ChatGPT 会话"
	}
	return p
}

// chatgptActivePath 主线路径：current_node 回溯到 root，反转。
// 回退：current_node 缺失/无效 → root 的 first-child 链（ChatGPT 主线约定）。
func chatgptActivePath(nodes map[string]*chatgptNode, currentNode string) []string {
	// 回溯
	if currentNode != "" {
		var rev []string
		cur := currentNode
		guard := 0
		for cur != "" && guard < 10000 {
			n := nodes[cur]
			if n == nil {
				break
			}
			rev = append(rev, cur)
			if n.Parent == "" || n.Parent == cur {
				break
			}
			cur = n.Parent
			guard++
		}
		if len(rev) > 0 {
			// 反转 + 过滤 root
			path := make([]string, 0, len(rev))
			for i := len(rev) - 1; i >= 0; i-- {
				if rev[i] != "root" {
					path = append(path, rev[i])
				}
			}
			if len(path) > 0 {
				return path
			}
		}
	}
	// 回退：first-child 链
	var path []string
	cur := "root"
	guard := 0
	for guard < 10000 {
		n := nodes[cur]
		if n == nil || len(n.Children) == 0 {
			break
		}
		cur = n.Children[0]
		if cur == "root" {
			break
		}
		path = append(path, cur)
		guard++
	}
	return path
}

// chatgptPartsText content.parts 拼接（字符串直取；image_asset_pointer 记占位）。
func chatgptPartsText(ct chatgptContent) string {
	if len(ct.Parts) == 0 {
		// 非 parts 形态（code/thoughts 等的 text 字段）
		return strings.TrimSpace(ct.Text)
	}
	var parts []string
	for _, raw := range ct.Parts {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			parts = append(parts, s)
			continue
		}
		// 对象 part（image_asset_pointer 等）
		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil {
			if ctType, _ := obj["content_type"].(string); ctType == "image_asset_pointer" {
				w, _ := obj["width"].(float64)
				h, _ := obj["height"].(float64)
				pointer, _ := obj["asset_pointer"].(string)
				size := ""
				if w > 0 && h > 0 {
					size = fmt.Sprintf(" (%dx%d)", int(w), int(h))
				}
				parts = append(parts, fmt.Sprintf("[图像附件%s: %s]", size, pointer))
				continue
			}
			if u, _ := obj["image_url"].(string); u != "" {
				parts = append(parts, u)
				continue
			}
			if t, _ := obj["text"].(string); t != "" {
				parts = append(parts, t)
				continue
			}
			b, _ := json.Marshal(obj)
			parts = append(parts, string(b))
			continue
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// msFromUnixSec Unix 秒（浮点）→ 毫秒。
func msFromUnixSec(sec float64) int64 {
	if sec <= 0 {
		return 0
	}
	return int64(sec * 1000)
}

// ── 落库（复用 S 组通用层）─────────────────────────────────────

// importChatgptConversation 落库一个 ChatGPT 会话。
func importChatgptConversation(s *SessionStore, p *parsedChatgptConversation) (string, error) {
	if p == nil || len(p.Messages) == 0 {
		return "", fmt.Errorf("空会话（无消息）")
	}
	newID, err := s.CreateSession()
	if err != nil {
		return "", err
	}
	if err := s.RenameSession(newID, p.Title); err != nil {
		_ = err
	}
	for _, m := range p.Messages {
		if err := s.AppendMessageWithAttachments(newID, m.Role, m.Content, m.Reasoning, m.Attachments, false); err != nil {
			return newID, fmt.Errorf("消息写入失败（已导入部分）: %w", err)
		}
	}
	importedAt := time.Now().UnixMilli()
	created := msFromUnixSec(0)
	// 会话级时间：update_time 优先（最后活动），create_time 次之
	// （conv 级时间在 parse 阶段未携带——这里从 FirstAt/LastAt 推导，保真足够）
	if p.FirstAt > 0 {
		created = p.FirstAt
	} else {
		created = importedAt
	}
	last := p.LastAt
	if last <= 0 {
		last = created
	}
	if _, err := s.db.Exec(
		"UPDATE sessions SET created_at=?, updated_at=? WHERE id=?", created, last, newID); err != nil {
		return newID, fmt.Errorf("时间回写失败（内容已导入）: %w", err)
	}
	return newID, nil
}

// chatgptImportPreview ChatGPT 导入预览（与 dshImportPreview 对齐，独立类型避免绑定歧义）。
type chatgptImportPreview struct {
	Path           string `json:"path"`
	Title          string `json:"title"`
	MessageCount   int    `json:"messageCount"`
	FirstAt        int64  `json:"firstAt"`
	LastAt         int64  `json:"lastAt"`
	Model          string `json:"model,omitempty"`
	ConversationID string `json:"conversationId,omitempty"`
	Error          string `json:"error,omitempty"`
}

// ── Wails 绑定（T3）─────────────────────────────────────────────

// ChatgptImportPreviewFile 解析一个 ChatGPT 导出文件（conversations.json / 分片）返回预览。
func (s *SessionStore) ChatgptImportPreviewFile(path string) ([]chatgptImportPreview, error) {
	convs, err := parseChatgptExportFile(path)
	if err != nil {
		return nil, err
	}
	out := make([]chatgptImportPreview, 0, len(convs))
	for _, c := range convs {
		item := chatgptImportPreview{
			Path:           path,
			Title:          c.Title,
			MessageCount:   c.MessageCount,
			FirstAt:        c.FirstAt,
			LastAt:         c.LastAt,
			Model:          c.Model,
			ConversationID: c.ConvID,
		}
		if c.MessageCount == 0 {
			item.Error = "空会话（无消息）"
		}
		out = append(out, item)
	}
	sortPreviewByLastAt(out)
	return out, nil
}

// ChatgptImportExecute 导入指定会话（按文件路径——文件内全部非空会话）。
func (s *SessionStore) ChatgptImportExecute(paths []string) dshImportResult {
	res := dshImportResult{NewIDs: []string{}}
	for _, path := range paths {
		convs, err := parseChatgptExportFile(path)
		if err != nil {
			res.Errors = append(res.Errors, filepath.Base(path)+": "+err.Error())
			continue
		}
		for _, c := range convs {
			newID, err := importChatgptConversation(s, c)
			if err != nil {
				if strings.Contains(err.Error(), "空会话") {
					res.Skipped++
					continue
				}
				res.Skipped++
				res.Errors = append(res.Errors, (c.Title + ": " + err.Error()))
				continue
			}
			res.Imported++
			res.NewIDs = append(res.NewIDs, newID)
		}
	}
	return res
}
