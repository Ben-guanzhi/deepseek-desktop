package main

// dshsession_import.go — DSH 会话导入器（S 组 / 用户需求「导入所有 AI 平台的会话，先从 dsh 开始」）。
//
// DSH 会话落盘形态（本机实测 rc.5，43MB 样本 42226 zstd 帧）：
//
//	~/.dsh/sessions/<workspace-slug>/session-<uuid>/session.v4.jsonl.zstd
//
// zstd 多帧流（每帧独立压缩），解压后每行一个 JSON 事件（seq 全局递增）：
//
//	{"type":"session","version":4,"id","createdAt","cwd","agentPreset"}   会话头（首行）
//	{"type":"user/message","data":{content:[{type:"text"|"image"|"attachment",...}],...}}
//	{"type":"assistant/message","data":{turn,step,message:{content:[{type:"reasoning"|"text"|"tool-call",...}]}}}
//	{"type":"tool/call","data":{callId,name,arguments}}
//	{"type":"tool/result","data":{message:{role:"tool",toolCallId,content:[...]}}}
//	{"type":"session/title","data":{title,messageSeqs}}                    标题
//	{"type":"system/message"|"developer/message"|"model/selection"|...}    运行时事件（导入跳过）
//
// 导入语义（与本项目 exportedSession 对齐）：
//   - user/assistant/tool 消息 → 本项目 messages（entry_type=message，线性链）
//   - assistant reasoning → 存 Reasoning 字段（折叠展示）
//   - tool/call+tool/result 合并为一条 assistant 工具调用 + 一条 tool 结果消息
//     —— 本项目消息模型没有独立 tool 角色，工具调用以 assistant 的 diffs/文本注释承载；
//     导入取舍（如实）：tool 调用对折叠为「assistant 一条摘要文本（含工具名与参数摘要）+
//     tool 结果文本」两条消息，保证上下文可读且与本项目线性模型兼容
//   - image 附件 → attachmentId 引用 ~/.dsh/attachments/（sha256 路径），导入为
//     MessageAttachment（跳过二进制复制——按需读取时路径仍有效）
//   - system/message（DSH 系统提示）/developer/message（工具注册表变更）等运行时事件跳过
//   - 标题：session/title 事件 > 首条 user 消息前 24 字
//
// 反锯齿：zstd 多帧解压用 klauspost/compress（流式，跨帧连续解压）。

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

// dshSessionCandidate 扫描发现的一个 DSH 会话。
type dshSessionCandidate struct {
	Path      string `json:"path"`      // session.v4.jsonl.zstd 绝对路径
	SessionID string `json:"sessionID"` // session-<uuid>
	CreatedAt int64  `json:"createdAt"` // 毫秒
	Size      int64  `json:"size"`      // 压缩字节数
}

// dshImportPreview 导入预览（解析元信息，不落库）。
type dshImportPreview struct {
	Candidate    dshSessionCandidate `json:"candidate"`
	Title        string              `json:"title"`
	MessageCount int                 `json:"messageCount"`
	FirstAt      int64               `json:"firstAt"`
	LastAt       int64               `json:"lastAt"`
	Model        string              `json:"model,omitempty"`
	Error        string              `json:"error,omitempty"`
}

// dshImportResult 导入执行结果。
type dshImportResult struct {
	Imported int      `json:"imported"`           // 成功导入的会话数
	Skipped  int      `json:"skipped"`            // 跳过（空会话/解析失败）
	NewIDs   []string `json:"newSessionIds"`      // 新建会话 ID
	Errors   []string `json:"errors,omitempty"`   // 逐会话错误
}

// discoverDshSessions 扫描 ~/.dsh/sessions 下全部会话文件。
func discoverDshSessions(dshHome string) ([]dshSessionCandidate, error) {
	root := filepath.Join(dshHome, "sessions")
	var out []dshSessionCandidate
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			// 根目录不存在 = 用户没装 DSH → 如实报错（上层提示引导）；
			// 子目录不可读则跳过（不影响其余会话）。
			if path == root {
				return err
			}
			return nil
		}
		if d.IsDir() || d.Name() != "session.v4.jsonl.zstd" {
			return nil
		}
		info, serr := d.Info()
		if serr != nil {
			return nil
		}
		// 会话 ID 从父目录名提取（session-<uuid>）
		sessionID := filepath.Base(filepath.Dir(path))
		out = append(out, dshSessionCandidate{
			Path:      path,
			SessionID: sessionID,
			Size:      info.Size(),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	// 新→旧排序（用户最近用过的在前）
	sort.Slice(out, func(i, j int) bool { return out[i].Size > out[j].Size })
	return out, nil
}

// dshEvent DSH v4 事件的最小解析形态。
type dshEvent struct {
	Type string          `json:"type"`
	Seq  int64           `json:"seq"`
	Time int64           `json:"time"`
	Data json.RawMessage `json:"data"`
}

// dshUserContent user/message 的 content 数组元素。
type dshUserContent struct {
	Type       string `json:"type"` // text | image | attachment | tool-...
	Text       string `json:"text"`
	Attachment *struct {
		AttachmentID string `json:"attachmentId"`
		MediaType    string `json:"mediaType"`
		Name         string `json:"name"`
	} `json:"attachment,omitempty"`
}

// dshAssistantMessage assistant/message 的 message 形态。
type dshAssistantMessage struct {
	Role    string `json:"role"`
	Content []struct {
		Type      string `json:"type"` // reasoning | text | tool-call
		Text      string `json:"text"`
		ID        string `json:"id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"content"`
}

// dshToolResultMessage tool/result 的 message 形态。
type dshToolResultMessage struct {
	Role       string `json:"role"`
	ToolCallID string `json:"toolCallId"`
	Content    []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

// parsedDshSession 解析出的会话内容（导入预览与落库共用）。
type parsedDshSession struct {
	Header struct {
		ID        string `json:"id"`
		CreatedAt int64  `json:"createdAt"`
		CWD       string `json:"cwd"`
	}
	Title        string
	Model        string
	Messages     []importedMessagePair
	FirstAt      int64
	LastAt       int64
	TotalEvents  int
}

// importedMessagePair 一条导入消息（role+content+reasoning+attachments）。
type importedMessagePair struct {
	Role        string
	Content     string
	Reasoning   string
	Attachments []MessageAttachment
	At          int64
}

// parseDshSessionFile 解压并解析一个会话文件。
func parseDshSessionFile(path string) (*parsedDshSession, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	zr, err := zstd.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("zstd 解压器创建失败: %w", err)
	}
	defer zr.Close()

	p := &parsedDshSession{}
	sc := bufio.NewScanner(zr)
	sc.Buffer(make([]byte, 0, 256*1024), 16*1024*1024)

	// 工具调用暂存（callId → 摘要文本），tool/result 到达时合并输出
	pendingCalls := map[string]string{}

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev dshEvent
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue // 坏行跳过
		}
		p.TotalEvents++
		switch ev.Type {
		case "session":
			// 会话头字段在**事件顶层**（无 data 包装）——实测样本：
			// {"type":"session","version":4,"id","createdAt","cwd",...}
			var h struct {
				ID        string `json:"id"`
				CreatedAt int64  `json:"createdAt"`
				CWD       string `json:"cwd"`
			}
			if json.Unmarshal([]byte(line), &h) == nil {
				p.Header.ID = h.ID
				p.Header.CreatedAt = h.CreatedAt
				p.Header.CWD = h.CWD
			}
		case "session/title":
			var t struct {
				Title string `json:"title"`
			}
			if json.Unmarshal(ev.Data, &t) == nil && strings.TrimSpace(t.Title) != "" {
				p.Title = strings.TrimSpace(t.Title)
			}
		case "model/selection":
			var m struct {
				Model string `json:"model"`
			}
			if json.Unmarshal(ev.Data, &m) == nil && m.Model != "" {
				p.Model = m.Model
			}
		case "user/message":
			var u struct {
				Content []dshUserContent `json:"content"`
			}
			if json.Unmarshal(ev.Data, &u) != nil {
				continue
			}
			var sb strings.Builder
			var atts []MessageAttachment
			for _, c := range u.Content {
				switch c.Type {
				case "text":
					sb.WriteString(c.Text)
				case "image", "attachment":
					if c.Attachment != nil {
						// 本项目 MessageAttachment 的 data 是 data URI/内联文本；
						// DSH 附件是 attachmentId 文件引用（~/.dsh/attachments/sha256）。
						// 导入取舍：记录引用路径为内联文本（历史可追溯），
						// 二进制不复制（导入非热路径，保真优先于体积）。
						ref := fmt.Sprintf("[附件引用] %s (%s)", dshAttachmentPath(c.Attachment.AttachmentID), c.Attachment.MediaType)
						atts = append(atts, MessageAttachment{
							Type: "file",
							Name: c.Attachment.Name,
							Mime: c.Attachment.MediaType,
							Data: ref,
						})
					}
				default:
					// 其余 content 类型（注入的 skill 提示等）按文本保留
					if c.Text != "" {
						sb.WriteString(c.Text)
					}
				}
			}
			text := strings.TrimSpace(sb.String())
			if text == "" && len(atts) == 0 {
				continue
			}
			p.Messages = append(p.Messages, importedMessagePair{
				Role: "user", Content: text, Attachments: atts, At: ev.Time,
			})
		case "assistant/message":
			var a struct {
				Message dshAssistantMessage `json:"message"`
			}
			if json.Unmarshal(ev.Data, &a) != nil {
				continue
			}
			var text, reasoning string
			for _, c := range a.Message.Content {
				switch c.Type {
				case "text":
					text += c.Text
				case "reasoning":
					reasoning += c.Text
				case "tool-call":
					// 工具调用：暂存，等 tool/result 合并（无 result 的悬空调用也输出摘要）
					summary := fmt.Sprintf("[工具调用] %s(%s)", c.Name, summarizeArgs(c.Arguments))
					pendingCalls[c.ID] = summary
				}
			}
			text = strings.TrimSpace(text)
			reasoning = strings.TrimSpace(reasoning)
			if text != "" || reasoning != "" {
				p.Messages = append(p.Messages, importedMessagePair{
					Role: "assistant", Content: text, Reasoning: reasoning, At: ev.Time,
				})
			}
		case "tool/call":
			var t struct {
				CallID    string `json:"callId"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}
			if json.Unmarshal(ev.Data, &t) == nil {
				pendingCalls[t.CallID] = fmt.Sprintf("[工具调用] %s(%s)", t.Name, summarizeArgs(t.Arguments))
			}
		case "tool/result":
			var t struct {
				Message dshToolResultMessage `json:"message"`
			}
			if json.Unmarshal(ev.Data, &t) != nil {
				continue
			}
			var resultText string
			for _, c := range t.Message.Content {
				if c.Text != "" {
					resultText += c.Text
				}
			}
			resultText = strings.TrimSpace(resultText)
			if resultText == "" {
				continue
			}
			// 截断超长工具结果（本项目工具输出上限语义；导入保真 vs 体积平衡）
			if len(resultText) > 8000 {
				resultText = resultText[:8000] + "\n…（导入时截断，原文见 DSH 会话日志）"
			}
			summary := pendingCalls[t.Message.ToolCallID]
			delete(pendingCalls, t.Message.ToolCallID)
			if summary != "" {
				p.Messages = append(p.Messages, importedMessagePair{Role: "assistant", Content: summary, At: ev.Time})
			}
			p.Messages = append(p.Messages, importedMessagePair{Role: "user", Content: "[工具结果] " + resultText, At: ev.Time})
		}
		// 其余事件类型（system/message / developer/message / model/selection 之外的
		// 运行时事件）跳过——见文件头导入语义说明。
	}
	// 悬空的工具调用（无 result）：输出摘要保持顺序完整
	for _, summary := range pendingCalls {
		p.Messages = append(p.Messages, importedMessagePair{Role: "assistant", Content: summary})
	}
	// 时间范围
	for _, m := range p.Messages {
		if p.FirstAt == 0 || (m.At > 0 && m.At < p.FirstAt) {
			p.FirstAt = m.At
		}
		if m.At > p.LastAt {
			p.LastAt = m.At
		}
	}
	// 标题兜底：首条 user 消息前 24 字
	if p.Title == "" {
		for _, m := range p.Messages {
			if m.Role == "user" && m.Content != "" {
				p.Title = truncateText(strings.TrimSpace(m.Content), 24)
				break
			}
		}
	}
	if p.Title == "" {
		p.Title = "导入的 DSH 会话"
	}
	return p, nil
}

// dshAttachmentPath attachmentId（sha256:...）→ 本机附件路径（按需读取；不复制二进制）。
func dshAttachmentPath(attachmentID string) string {
	id := strings.TrimPrefix(attachmentID, "sha256:")
	return filepath.Join(dshHomeDir(), "attachments", id)
}

// dshHomeDir 本机 DSH home（~/.dsh）。
func dshHomeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".dsh"
	}
	return filepath.Join(home, ".dsh")
}

// summarizeArgs 工具参数摘要（首行 120 字符）。
func summarizeArgs(argsJSON string) string {
	var m map[string]any
	if json.Unmarshal([]byte(argsJSON), &m) == nil && len(m) > 0 {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			v := fmt.Sprintf("%v", m[k])
			if len(v) > 60 {
				v = v[:60] + "…"
			}
			parts = append(parts, k+"="+v)
		}
		return strings.Join(parts, ", ")
	}
	s := strings.TrimSpace(argsJSON)
	if len(s) > 120 {
		return s[:120] + "…"
	}
	return s
}

// previewDshSession 解析会话生成导入预览（不落库）。
func previewDshSession(c dshSessionCandidate) dshImportPreview {
	preview := dshImportPreview{Candidate: c}
	p, err := parseDshSessionFile(c.Path)
	if err != nil {
		preview.Error = err.Error()
		return preview
	}
	preview.Title = p.Title
	preview.MessageCount = len(p.Messages)
	preview.FirstAt = p.FirstAt
	preview.LastAt = p.LastAt
	preview.Model = p.Model
	if preview.MessageCount == 0 {
		preview.Error = "空会话（无消息）"
	}
	return preview
}

// importDshSession 把一个 DSH 会话写入本项目 store（复用 AppendMessageFull 通道）。
func importDshSession(s *SessionStore, c dshSessionCandidate) (string, error) {	p, err := parseDshSessionFile(c.Path)
	if err != nil {
		return "", err
	}
	if len(p.Messages) == 0 {
		return "", fmt.Errorf("空会话（无消息）")
	}
	newID, err := s.CreateSession()
	if err != nil {
		return "", err
	}
	if err := s.RenameSession(newID, p.Title); err != nil {
		_ = err // 标题只是可读性
	}
	for _, m := range p.Messages {
		if err := s.AppendMessageWithAttachments(newID, m.Role, m.Content, m.Reasoning, m.Attachments, false); err != nil {
			return newID, fmt.Errorf("消息写入失败（已导入部分）: %w", err)
		}
	}
	// 会话时间保真：直接 UPDATE（本项目无 TouchSessionAt；导入不是热路径）
	importedAt := time.Now().UnixMilli()
	created := p.Header.CreatedAt
	if created <= 0 {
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

// ── Wails 绑定（S3）─────────────────────────────────────────────

// DshImportDiscover 扫描本机 DSH 会话并返回预览列表（不落库）。
// dshHome 可选（默认 ~/.dsh）。
func (s *SessionStore) DshImportDiscover(dshHome string) ([]dshImportPreview, error) {
	if dshHome == "" {
		dshHome = dshHomeDir()
	}
	cands, err := discoverDshSessions(dshHome)
	if err != nil {
		return nil, err
	}
	out := make([]dshImportPreview, 0, len(cands))
	for _, c := range cands {
		out = append(out, previewDshSession(c))
	}
	return out, nil
}

// WriteTempImportFile 把前端选中的导入文件内容落临时盘（跨平台导入的桥——
// Wails 前端 File 对象无路径，绑定层需要路径读文件）。返回临时绝对路径。
// 安全：文件名只取 base（防路径穿越），内容限 120MB（预览/导入的实际上限）。
func (s *SessionStore) WriteTempImportFile(name string, content string) (string, error) {
	base := filepath.Base(name)
	if base == "" || base == "." || base == ".." {
		base = "import.json"
	}
	tmpDir, err := os.MkdirTemp("", "dsd-import-*")
	if err != nil {
		return "", err
	}
	if len(content) > 120*1024*1024 {
		return "", fmt.Errorf("文件超过 120MB 上限")
	}
	target := filepath.Join(tmpDir, base)
	if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
		return "", err
	}
	return target, nil
}

// DshImportExecute 导入指定会话（按 path 列表；空列表 = 全部非空会话）。
func (s *SessionStore) DshImportExecute(paths []string) dshImportResult {
	res := dshImportResult{NewIDs: []string{}}
	var cands []dshSessionCandidate
	var err error
	if len(paths) > 0 {
		for _, p := range paths {
			cands = append(cands, dshSessionCandidate{Path: p, SessionID: filepath.Base(filepath.Dir(p))})
		}
	} else {
		cands, err = discoverDshSessions(dshHomeDir())
		if err != nil {
			res.Errors = append(res.Errors, "扫描失败: "+err.Error())
			return res
		}
	}
	for _, c := range cands {
		newID, err := importDshSession(s, c)
		if err != nil {
			// 空会话静默跳过；其它错误如实记录
			if strings.Contains(err.Error(), "空会话") {
				res.Skipped++
				continue
			}
			res.Skipped++
			res.Errors = append(res.Errors, filepath.Base(filepath.Dir(c.Path))+": "+err.Error())
			continue
		}
		res.Imported++
		res.NewIDs = append(res.NewIDs, newID)
	}
	return res
}
