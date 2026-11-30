package main

// claude_import.go — Claude 与 DeepSeek 官方导出的会话导入适配层
// （U 组 / SESSION_IMPORT.md §3 基线第三、四个平台）。
//
// ## Claude（Settings → Export Data）
//
// 新导出：{uuid, name, created_at, updated_at, chat_messages:[]}
// 消息：{uuid, sender:"human"|"assistant", text, content:[{type:"text",text}],
//        parent_message_uuid（树形；NULL_UUID = 根）, created_at(ISO8601)}
// 主线：parent_message_uuid 链（regenerate 分支不导入，与 DSH/ChatGPT 语义一致）。
// 旧导出：{messages:[{role, content}]} 线性——同一解析器兼容（无 uuid 时线性连接）。
//
// ## DeepSeek 官方导出（chat.deepseek.com → 导出按钮）
//
// 三种已知形态（逐字段宽松解析，全部收敛到 importedMessagePair）：
//   exporter：{messages:[{role, content:{thinking_chain, final_answer, search_hint}|string}], metadata:{title,model,conversation_id}}
//   chat：    {id, title, mapping:{node:{parent,children,message:{fragments:[{type:REQUEST|RESPONSE,content}]}}}}
//   conv：    {id, title, messages:[{role, raw_html|content, timestamp}]}
//
// 时间：Claude 是 ISO8601 字符串；DeepSeek 各形态秒/毫秒混用——统一探测解析。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ── Claude ────────────────────────────────────────────────────────

// claudeExportFile Claude 导出文件（单会话对象或数组）。
type claudeExportFile struct {
	UUID         string            `json:"uuid"`
	Name         string            `json:"name"`
	CreatedAt    string            `json:"created_at"`
	UpdatedAt    string            `json:"updated_at"`
	ChatMessages []claudeMessage   `json:"chat_messages"`
	Messages     []claudeLegacyMsg `json:"messages"` // 旧导出线性形态
}

// claudeMessage 新导出消息。
type claudeMessage struct {
	UUID              string `json:"uuid"`
	Sender            string `json:"sender"` // human | assistant
	Text              string `json:"text"`
	Content           []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	ParentMessageUUID string `json:"parent_message_uuid"`
	CreatedAt         string `json:"created_at"`
	Model             string `json:"model"`
}

// claudeLegacyMsg 旧导出线性消息。
type claudeLegacyMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// parseClaudeExportFile 解析 Claude 导出（单对象或数组）。
func parseClaudeExportFile(path string) ([]*parsedChatgptConversation, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimPrefix(string(data), "\uFEFF")
	var convs []claudeExportFile
	if err := json.Unmarshal([]byte(trimmed), &convs); err != nil {
		var single claudeExportFile
		if err2 := json.Unmarshal([]byte(trimmed), &single); err2 != nil {
			return nil, fmt.Errorf("不是 Claude 导出格式: %w", err)
		}
		convs = []claudeExportFile{single}
	}
	out := make([]*parsedChatgptConversation, 0, len(convs))
	for i := range convs {
		out = append(out, parseClaudeConversation(&convs[i]))
	}
	return out, nil
}

// parseClaudeConversation 提取 Claude 主线。
func parseClaudeConversation(c *claudeExportFile) *parsedChatgptConversation {
	const nullUUID = "00000000-0000-4000-8000-000000000000"
	p := &parsedChatgptConversation{Title: strings.TrimSpace(c.Name), ConvID: c.UUID}

	if len(c.ChatMessages) > 0 {
		// 新导出：uuid → node；parent_message_uuid 串联（时间序遍历即主线）。
		nodes := map[string]*claudeMessage{}
		order := []string{}
		for i := range c.ChatMessages {
			m := &c.ChatMessages[i]
			id := m.UUID
			if id == "" {
				id = fmt.Sprintf("msg_%d", i)
			}
			nodes[id] = m
			order = append(order, id)
		}
		visited := map[string]bool{}
		var walk func(id string)
		walk = func(id string) {
			if visited[id] {
				return
			}
			visited[id] = true
			m := nodes[id]
			if m == nil {
				return
			}
			role := "assistant"
			switch m.Sender {
			case "human":
				role = "user"
			case "assistant":
				role = "assistant"
			default:
				role = strings.ToLower(m.Sender)
			}
			p.Messages = append(p.Messages, importedMessagePair{
				Role: role, Content: claudeMessageText(m), At: parseClaudeTime(m.CreatedAt),
			})
			// 子节点：parent_message_uuid 指向自己的消息（时间序 = 主线序）
			for _, nextID := range order {
				if visited[nextID] {
					continue
				}
				if nodes[nextID].ParentMessageUUID == id {
					walk(nextID)
				}
			}
		}
		// 根：parent 为空或 NULL_UUID 的第一条
		for _, id := range order {
			parent := nodes[id].ParentMessageUUID
			if parent == "" || parent == nullUUID || nodes[parent] == nil {
				walk(id)
				break
			}
		}
		// 全部遍历兜底（异常 parent 指向）
		for _, id := range order {
			if !visited[id] {
				walk(id)
			}
		}
		// 会话时间
		if t := parseClaudeTime(c.CreatedAt); t > 0 {
			p.FirstAt = t
		}
		if t := parseClaudeTime(c.UpdatedAt); t > 0 {
			p.LastAt = t
		}
	} else {
		// 旧导出：线性
		for i := range c.Messages {
			m := &c.Messages[i]
			role := strings.ToLower(m.Role)
			if role == "human" {
				role = "user"
			}
			p.Messages = append(p.Messages, importedMessagePair{Role: role, Content: m.Content})
		}
	}

	// 模型：取最后一条 assistant 的 model 字段
	for i := len(c.ChatMessages) - 1; i >= 0; i-- {
		if c.ChatMessages[i].Sender == "assistant" && c.ChatMessages[i].Model != "" {
			p.Model = c.ChatMessages[i].Model
			break
		}
	}
	p.MessageCount = len(p.Messages)
	if p.Title == "" {
		for _, m := range p.Messages {
			if m.Role == "user" && m.Content != "" {
				p.Title = truncateText(strings.TrimSpace(m.Content), 24)
				break
			}
		}
	}
	if p.Title == "" {
		p.Title = "导入的 Claude 会话"
	}
	return p
}

// claudeMessageText 消息文本（text 字段优先，content[] 拼接）。
func claudeMessageText(m *claudeMessage) string {
	if strings.TrimSpace(m.Text) != "" {
		return strings.TrimSpace(m.Text)
	}
	var parts []string
	for _, c := range m.Content {
		if c.Type == "text" && c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// parseClaudeTime ISO8601 → 毫秒（失败 0）。
func parseClaudeTime(s string) int64 {
	if s == "" {
		return 0
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

// ── DeepSeek 官方导出 ─────────────────────────────────────────────

// parseDeepseekExportFile 解析 DeepSeek 导出文件（三形态探测）。
func parseDeepseekExportFile(path string) ([]*parsedChatgptConversation, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimPrefix(string(data), "\uFEFF")
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &probe); err != nil {
		return nil, fmt.Errorf("不是 DeepSeek 导出格式: %w", err)
	}
	if _, ok := probe["mapping"]; ok {
		return parseDeepseekChatForm(trimmed)
	}
	if _, ok := probe["messages"]; ok {
		// exporter（messages[].content 对象含 thinking_chain）或 conv（raw_html）
		return parseDeepseekLinearForms(trimmed)
	}
	return nil, fmt.Errorf("不是 DeepSeek 导出格式（未识别 mapping/messages）")
}

// parseDeepseekChatForm chat 形态：mapping + fragments（REQUEST/RESPONSE）。
func parseDeepseekChatForm(trimmed string) ([]*parsedChatgptConversation, error) {
	var conv struct {
		ID         string `json:"id"`
		Title      string `json:"title"`
		InsertedAt int64  `json:"inserted_at"`
		UpdatedAt  int64  `json:"updated_at"`
		Mapping    map[string]struct {
			Parent   string   `json:"parent"`
			Children []string `json:"children"`
			Message  struct {
				Fragments []struct {
					Type    string `json:"type"` // REQUEST | RESPONSE
					Content string `json:"content"`
					Text    string `json:"text"`
				} `json:"fragments"`
				Model      string `json:"model"`
				InsertedAt int64  `json:"inserted_at"`
			} `json:"message"`
		} `json:"mapping"`
	}
	if err := json.Unmarshal([]byte(trimmed), &conv); err != nil {
		return nil, fmt.Errorf("DeepSeek chat 形态解析失败: %w", err)
	}
	p := &parsedChatgptConversation{Title: strings.TrimSpace(conv.Title), ConvID: conv.ID}
	// 主线：first-child 链（chat 形态无 current_node——first-child 即主线约定）
	path := []string{}
	cur := "root"
	guard := 0
	for guard < 10000 {
		node, ok := conv.Mapping[cur]
		if !ok || len(node.Children) == 0 {
			break
		}
		cur = node.Children[0]
		if cur == "root" {
			break
		}
		path = append(path, cur)
		guard++
	}
	for _, id := range path {
		node := conv.Mapping[id]
		var text string
		role := "assistant"
		for _, frag := range node.Message.Fragments {
			content := frag.Content
			if content == "" {
				content = frag.Text
			}
			switch frag.Type {
			case "REQUEST":
				role = "user"
			case "RESPONSE":
				role = "assistant"
			}
			if content != "" {
				if text != "" {
					text += "\n\n"
				}
				text += content
			}
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		at := node.Message.InsertedAt
		if at <= 0 {
			at = conv.InsertedAt
		}
		p.Messages = append(p.Messages, importedMessagePair{Role: role, Content: text, At: at})
		if node.Message.Model != "" {
			p.Model = node.Message.Model
		}
	}
	p.MessageCount = len(p.Messages)
	if p.FirstAt == 0 && conv.InsertedAt > 0 {
		p.FirstAt = conv.InsertedAt
	}
	if p.LastAt == 0 && conv.UpdatedAt > 0 {
		p.LastAt = conv.UpdatedAt
	}
	if p.Title == "" {
		p.Title = "导入的 DeepSeek 会话"
	}
	return []*parsedChatgptConversation{p}, nil
}

// parseDeepseekLinearForms exporter / conv 线性形态。
func parseDeepseekLinearForms(trimmed string) ([]*parsedChatgptConversation, error) {
	var conv struct {
		ID       string `json:"id"`
		Title    string `json:"title"`
		Metadata struct {
			Title          string `json:"title"`
			Model          string `json:"model"`
			ConversationID string `json:"conversation_id"`
		} `json:"metadata"`
		Messages []struct {
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			RawHTML   string          `json:"raw_html"`
			Timestamp int64           `json:"timestamp"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(trimmed), &conv); err != nil {
		return nil, fmt.Errorf("DeepSeek 线性形态解析失败: %w", err)
	}
	p := &parsedChatgptConversation{ConvID: conv.Metadata.ConversationID}
	if conv.Metadata.Title != "" {
		p.Title = conv.Metadata.Title
	} else {
		p.Title = strings.TrimSpace(conv.Title)
	}
	p.Model = conv.Metadata.Model
	for i := range conv.Messages {
		m := &conv.Messages[i]
		role := strings.ToLower(m.Role)
		if role == "human" {
			role = "user"
		}
		var text, reasoning string
		var s string
		if json.Unmarshal(m.Content, &s) == nil {
			text = s
		} else {
			var obj struct {
				ThinkingChain string `json:"thinking_chain"`
				FinalAnswer   string `json:"final_answer"`
				SearchHint    string `json:"search_hint"`
			}
			if json.Unmarshal(m.Content, &obj) == nil {
				reasoning = strings.TrimSpace(obj.ThinkingChain)
				text = strings.TrimSpace(obj.FinalAnswer)
				if obj.SearchHint != "" {
					text = "**搜索:** " + obj.SearchHint + "\n\n" + text
				}
			} else if m.RawHTML != "" {
				text = stripHTMLTags(m.RawHTML)
			} else {
				text = string(m.Content)
			}
		}
		text = strings.TrimSpace(text)
		if text == "" && reasoning == "" {
			continue
		}
		at := m.Timestamp
		if at > 0 && at < 100000000000 {
			at *= 1000 // 秒 → 毫秒
		}
		p.Messages = append(p.Messages, importedMessagePair{Role: role, Content: text, Reasoning: reasoning, At: at})
	}
	p.MessageCount = len(p.Messages)
	for _, m := range p.Messages {
		if p.FirstAt == 0 || (m.At > 0 && m.At < p.FirstAt) {
			p.FirstAt = m.At
		}
		if m.At > p.LastAt {
			p.LastAt = m.At
		}
	}
	if p.Title == "" {
		for _, m := range p.Messages {
			if m.Role == "user" && m.Content != "" {
				p.Title = truncateText(strings.TrimSpace(m.Content), 24)
				break
			}
		}
	}
	if p.Title == "" {
		p.Title = "导入的 DeepSeek 会话"
	}
	return []*parsedChatgptConversation{p}, nil
}

// stripHTMLTags 去除 HTML 标签（DeepSeek conv 形态的简化处理——与解析器同款）。
func stripHTMLTags(s string) string {
	var out strings.Builder
	inTag := false
	for _, r := range s {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
		case !inTag:
			out.WriteRune(r)
		}
	}
	return out.String()
}

// ── 预览排序（泛型：各平台预览共通 LastAt）───────────────────────

type previewWithLastAt interface {
	lastAt() int64
}

// sortPreviewByLastAt 最后活动时间新→旧（插入排序——预览量小）。
func sortPreviewByLastAt[T previewWithLastAt](items []T) {
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && items[j].lastAt() > items[j-1].lastAt(); j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
}

func (x chatgptImportPreview) lastAt() int64    { return x.LastAt }
func (x claudeImportPreview) lastAt() int64     { return x.LastAt }
func (x deepseekImportPreview) lastAt() int64   { return x.LastAt }
func (x genericImportPreview) lastAt() int64    { return x.LastAt }

// ── Wails 绑定（U2/U3）────────────────────────────────────────────

// claudeImportPreview Claude 导入预览（独立类型避免绑定歧义）。
type claudeImportPreview struct {
	Path           string `json:"path"`
	Title          string `json:"title"`
	MessageCount   int    `json:"messageCount"`
	FirstAt        int64  `json:"firstAt"`
	LastAt         int64  `json:"lastAt"`
	Model          string `json:"model,omitempty"`
	ConversationID string `json:"conversationId,omitempty"`
	Error          string `json:"error,omitempty"`
}

// ClaudeImportPreviewFile 解析 Claude 导出文件返回预览。
func (s *SessionStore) ClaudeImportPreviewFile(path string) ([]claudeImportPreview, error) {
	convs, err := parseClaudeExportFile(path)
	if err != nil {
		return nil, err
	}
	out := make([]claudeImportPreview, 0, len(convs))
	for _, c := range convs {
		item := claudeImportPreview{
			Path: path, Title: c.Title, MessageCount: c.MessageCount,
			FirstAt: c.FirstAt, LastAt: c.LastAt, Model: c.Model, ConversationID: c.ConvID,
		}
		if c.MessageCount == 0 {
			item.Error = "空会话（无消息）"
		}
		out = append(out, item)
	}
	sortPreviewByLastAt(out)
	return out, nil
}

// ClaudeImportExecute 导入 Claude 会话（按文件）。
func (s *SessionStore) ClaudeImportExecute(paths []string) dshImportResult {
	res := dshImportResult{NewIDs: []string{}}
	for _, path := range paths {
		convs, err := parseClaudeExportFile(path)
		if err != nil {
			res.Errors = append(res.Errors, filepath.Base(path)+": "+err.Error())
			continue
		}
		for _, c := range convs {
			newID, err := importChatgptConversation(s, c) // 落库层复用（形态同构）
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

// deepseekImportPreview DeepSeek 导入预览。
type deepseekImportPreview struct {
	Path           string `json:"path"`
	Title          string `json:"title"`
	MessageCount   int    `json:"messageCount"`
	FirstAt        int64  `json:"firstAt"`
	LastAt         int64  `json:"lastAt"`
	Model          string `json:"model,omitempty"`
	ConversationID string `json:"conversationId,omitempty"`
	Error          string `json:"error,omitempty"`
}

// DeepseekImportPreviewFile 解析 DeepSeek 导出文件返回预览。
func (s *SessionStore) DeepseekImportPreviewFile(path string) ([]deepseekImportPreview, error) {
	convs, err := parseDeepseekExportFile(path)
	if err != nil {
		return nil, err
	}
	out := make([]deepseekImportPreview, 0, len(convs))
	for _, c := range convs {
		item := deepseekImportPreview{
			Path: path, Title: c.Title, MessageCount: c.MessageCount,
			FirstAt: c.FirstAt, LastAt: c.LastAt, Model: c.Model, ConversationID: c.ConvID,
		}
		if c.MessageCount == 0 {
			item.Error = "空会话（无消息）"
		}
		out = append(out, item)
	}
	sortPreviewByLastAt(out)
	return out, nil
}

// DeepseekImportExecute 导入 DeepSeek 会话（按文件）。
func (s *SessionStore) DeepseekImportExecute(paths []string) dshImportResult {
	res := dshImportResult{NewIDs: []string{}}
	for _, path := range paths {
		convs, err := parseDeepseekExportFile(path)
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
				res.Errors = append(res.Errors, c.Title+": "+err.Error())
				continue
			}
			res.Imported++
			res.NewIDs = append(res.NewIDs, newID)
		}
	}
	return res
}
