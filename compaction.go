package main

// 上下文压缩（ROADMAP P0-2）。
//
// 动机：coding agent 的会话必然很长，而本项目此前把整段 messages 全量重发——
// 几十轮后必定撞模型窗口。压缩把较早对话摘要化，保留最近 N token 原文。
//
// 算法与摘要格式对齐 Pi（packages/coding-agent/docs/compaction.md）：
//   - 触发：contextTokens > contextWindow - reserveTokens（默认 reserve=16384）
//   - 保留：最近 keepRecentTokens（默认 20000）原文
//   - 切点：绝不切在 tool result 上（必须与它的 tool call 同留）
//   - 摘要：Goal / Constraints & Preferences / Progress / Key Decisions /
//          Next Steps / Critical Context + <read-files>/<modified-files>
//   - 序列化：[User]: / [Assistant]: / [Tool result]:，thinking 省略，
//            tool result 截断 2000 字符
//
// 与 Pi 的差异（有意为之）：
//   - 不引入 tokenizer 依赖，用保守估算（宁可早压缩，不可溢出）
//   - 不做 provider 原生加密 checkpoint、后台预生成摘要、跨模型迁移
//   - 压缩结果持久化为会话树上的 compaction 条目，可审计、可被下一次压缩增量复用

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
)

const (
	defaultCompactionReserveTokens    = 16384
	defaultCompactionKeepRecentTokens = 20000
	// defaultFallbackContextWindow 取不到模型窗口时的保守值（Pi 亦强调「宁可保守」）。
	defaultFallbackContextWindow = 32768
	// summaryToolResultLimit 序列化时单条工具结果的最大字符数（Pi: 2000）。
	summaryToolResultLimit = 2000
	// compactionSummaryTimeout 摘要请求超时（非流式）。
	compactionSummaryTimeout = 120 * time.Second
)

// modelContextWindows 已知模型的上下文窗口（静态表，避免压缩决策触发网络探测）。
// provider/model 形式的网关路由 ID 会先按精确键匹配，再按最后一段模型名匹配。
var modelContextWindows = map[string]int{
	"deepseek-chat":     65536,
	"deepseek-reasoner": 65536,
	"deepseek-v3":       65536,
	"deepseek-r1":       65536,
	"gpt-4o":            128000,
	"claude-sonnet":     200000,
}

// clampInt 把 v 钳制到 [lo, hi]；v==0 时返回 def。
func clampInt(v, lo, hi, def int) int {
	if v == 0 {
		return def
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// estimateTokens 保守估算字符串的 token 数。
//
// 不引入 tokenizer 依赖（体积/性能/一致性成本高），改用可辩护的启发式：
// ASCII 约 4 字符/token，CJK 约 1.5 字符/token。估算刻意偏高（宁可早压缩）。
func estimateTokens(s string) int {
	if s == "" {
		return 0
	}
	var ascii, nonASCII int
	for _, r := range s {
		if r < 128 {
			ascii++
		} else {
			nonASCII++
		}
	}
	// ascii/4 向上取整；nonASCII * 2/3 向上取整（≈1.5 字符/token）
	return (ascii+3)/4 + (nonASCII*2+2)/3
}

// messagesTokenEstimate 估算一组 ChatMessage 的 token（含附件与每条消息的固定开销）。
func messagesTokenEstimate(msgs []ChatMessage) int {
	const perMessageOverhead = 4 // role/分隔符等
	total := 0
	for _, m := range msgs {
		total += perMessageOverhead + estimateTokens(m.Content)
		// 思维链一般不回传模型（这里不计），但附件会产生真实上下文。
		for _, a := range m.Attachments {
			switch a.Type {
			case "image":
				// 图片按视觉 token 粗估（各家差异大，取偏高的常数）
				total += 850
			default:
				total += estimateTokens(a.Data) + estimateTokens(a.Name)
			}
		}
	}
	return total
}

// entriesTokenEstimate 估算一组会话条目的 token（用于压缩前后的对比与 UI 进度）。
// entriesTokenEstimate 估算一组条目占用的 token 数。
//
// branch_summary 虽然不是 message，但 contextMessages() 会把它作为 system
// 消息注入模型上下文——**计量必须与实际发送的内容一致**，否则 composer
// 显示的占用会偏低、阈值判断会偏晚（实测漏算过）。
func entriesTokenEstimate(entries []StoredEntry) int {
	const perMessageOverhead = 4
	total := 0
	for _, e := range entries {
		if e.EntryType != EntryMessage && e.EntryType != EntryBranchSummary {
			continue
		}
		total += perMessageOverhead + estimateTokens(e.Content)
		for _, a := range e.Attachments {
			if a.Type == "image" {
				total += 850
			} else {
				total += estimateTokens(a.Data) + estimateTokens(a.Name)
			}
		}
	}
	return total
}

// resolveContextWindow 解析模型上下文窗口：手动配置 > 按模型覆盖 > 静态表 > 保守默认。
func resolveContextWindow(s Settings, model string) int {
	if s.CompactionContextWindow > 0 {
		return s.CompactionContextWindow
	}
	if w, ok := s.CompactionModelOverrides[model]; ok && w > 0 {
		return w
	}
	if w, ok := modelContextWindows[model]; ok && w > 0 {
		return w
	}
	// provider/model 形式：按最后一段匹配（如 "deepseek/deepseek-chat"）。
	if i := strings.LastIndex(model, "/"); i >= 0 && i+1 < len(model) {
		if w, ok := modelContextWindows[model[i+1:]]; ok && w > 0 {
			return w
		}
	}
	return defaultFallbackContextWindow
}

// compactionLimits 归一化压缩阈值（防止配置异常导致永不压缩或除零）。
func compactionLimits(s Settings, model string) (contextWindow, reserve, keep int) {
	contextWindow = resolveContextWindow(s, model)
	reserve = clampInt(s.CompactionReserveTokens, 1024, contextWindow/2, defaultCompactionReserveTokens)
	// 至少留出窗口的 5% 给新内容，避免 reserve 吃掉整个窗口。
	if reserve >= contextWindow {
		reserve = contextWindow / 4
	}
	keep = s.CompactionKeepRecentTokens
	if keep < 0 {
		keep = 0
	}
	// keep 不能超过「窗口 - reserve」，否则压缩后仍会溢出。
	if maxKeep := contextWindow - reserve; keep > maxKeep {
		keep = maxKeep
	}
	if keep < 0 {
		keep = 0
	}
	return contextWindow, reserve, keep
}

// needsCompaction 判断当前上下文是否需要压缩。
func needsCompaction(tokens, contextWindow, reserve int) bool {
	return tokens > contextWindow-reserve
}

// ── auto 压缩 thrashing 检测（Claude Code：auto compaction 带 thrashing 检测）──

// thrashMinGainPercent 自动压缩的有效收益下限（%）：压缩后 token 高于压缩前的
// (100-5)% 视为无收益（估算误差带内），记一次低收益。用整数比较避免浮点边界误差。
const thrashMinGainPercent = 5

// thrashMaxConsecutiveLowGain 连续低收益达到该次数时暂停自动压缩，
// 直到手动压缩或会话清空/删除——摘要模型反复产出「与被替换历史等长」的
// 摘要时，每轮都会白跑一次 LLM 且 token 不降（空转）。
const thrashMaxConsecutiveLowGain = 2

// compactionThrash 单会话的压缩空转状态（auto-only；manual/overflow 不受限）。
type compactionThrash struct {
	blocked        bool
	consecutiveLow int
}

// shouldBlock 返回是否应暂停自动压缩。
func (t *compactionThrash) shouldBlock() bool {
	return t != nil && t.blocked
}

// record 记录一次自动压缩尝试的收益：低收益累计，达到上限则暂停；
// 有收益即清零（短暂一次低收益不触发暂停）。
func (t *compactionThrash) record(lowGain bool) {
	if t == nil {
		return
	}
	if !lowGain {
		t.consecutiveLow = 0
		return
	}
	t.consecutiveLow++
	if t.consecutiveLow >= thrashMaxConsecutiveLowGain {
		t.blocked = true
	}
}

// clear 解除暂停（手动压缩 / 会话清空 / 删除）。
func (t *compactionThrash) clear() {
	if t == nil {
		return
	}
	t.blocked = false
	t.consecutiveLow = 0
}

// findCutPoint 计算压缩切点：返回 cut（messages[cut:] 原样保留）与是否切在
// user 消息跨度内部（split）。
//
// 规则（对齐 Pi）：
//   - 从末尾向前累积，直到达到 keepRecent 预算
//   - **绝不切在 tool result 上**：tool result 必须与它的 tool call 同留；
//     若边界落在 tool 上，向前收缩到最近的 user 消息；找不到则放弃压缩
//   - 优先切在 user 消息边界（保留完整的用户轮次）；若单轮跨度超预算则切在
//     assistant 上并标记 split（调用方据此生成两份摘要）
func findCutPoint(msgs []ChatMessage, keepRecent int) (cut int, split bool) {
	if len(msgs) == 0 {
		return 0, false
	}
	if keepRecent <= 0 {
		return 0, false
	}
	// 从末尾向前累积，**包含跨过预算的那一条**（Pi: "accumulating ... until
	// keepRecentTokens is reached"）。这样保留量 >= 预算，而不是刚好差一条。
	total := 0
	idx := len(msgs)
	for i := len(msgs) - 1; i >= 0; i-- {
		total += messagesTokenEstimate(msgs[i : i+1])
		idx = i
		if total >= keepRecent {
			break
		}
	}
	if idx <= 0 {
		// 整个会话都在预算内，或预算过大 → 无需压缩
		return 0, false
	}
	// 绝不切在 tool result 上：向前收缩到最近的 user 消息（含）。
	if msgs[idx].Role == "tool" {
		found := -1
		for i := idx; i >= 1; i-- {
			if msgs[i].Role == "user" {
				found = i
				break
			}
		}
		if found <= 0 {
			return 0, false // 无法安全切分 → 放弃本轮压缩
		}
		idx = found
	}
	// 优先切在 user 边界
	if msgs[idx].Role != "user" {
		found := -1
		for i := idx; i >= 1; i-- {
			if msgs[i].Role == "user" {
				found = i
				break
			}
		}
		if found >= 1 {
			idx = found
		} else {
			// 单条 user 跨度超预算：切在 assistant 上
			split = true
		}
	}
	if idx <= 0 {
		return 0, false
	}
	return idx, split
}

// serializeConversation 把消息序列化为摘要请求的纯文本（对齐 Pi 的格式）。
// thinking（Reasoning）不参与：摘要请求不需要，且会放大请求体积。
func serializeConversation(msgs []ChatMessage) string {
	var sb strings.Builder
	for _, m := range msgs {
		role := m.Role
		switch role {
		case "user":
			sb.WriteString("[User]: ")
		case "assistant":
			sb.WriteString("[Assistant]: ")
		case "tool":
			sb.WriteString("[Tool result]: ")
		default:
			sb.WriteString("[" + role + "]: ")
		}
		body := m.Content
		// rune 截断（审计 E2，2026-11-17）：修复前按字节 `body[:2000]` 可切断
		// UTF-8 多字节字符（json.Marshal 把残字节替换为 U+FFFD，摘要里出现乱码）；
		// 与 estimateTokens 的 rune 口径统一。chars 报告也改按 rune 计，语义为
		// 「字符数」而非「字节数」。
		if m.Role == "tool" {
			runes := []rune(body)
			if len(runes) > summaryToolResultLimit {
				truncated := len(runes) - summaryToolResultLimit
				body = string(runes[:summaryToolResultLimit]) +
					fmt.Sprintf("\n…[tool result truncated %d chars]", truncated)
			}
		}
		sb.WriteString(body)
		for _, a := range m.Attachments {
			if a.Type == "image" {
				sb.WriteString(fmt.Sprintf("\n[image attachment: %s]", a.Name))
			} else {
				sb.WriteString(fmt.Sprintf("\n[file attachment: %s]\n%s", a.Name, a.Data))
			}
		}
		sb.WriteString("\n\n")
	}
	return sb.String()
}

// compactionSystemPrompt 摘要请求的 system 指令（结构化、可被另一个 agent 接手）。
const compactionSystemPrompt = `You are compacting a conversation between a user and an AI coding agent.
Produce a summary that another agent could use to continue the work without the original messages.

Use EXACTLY these Markdown sections and keep them concise:

## Goal
[What the user is trying to accomplish]

## Constraints & Preferences
- [Requirements mentioned by the user]

## Progress
### Done
- [Completed work]

### In Progress
- [Current work]

### Blocked
- [Issues, if any]

## Key Decisions
- **[Decision]**: [Rationale]

## Next Steps
1. [What should happen next]

## Critical Context
- [Data needed to continue]

Then append file lists when known, exactly in this form:

<read-files>
path/to/file
</read-files>

<modified-files>
path/to/file
</modified-files>

Rules: do not invent files or decisions. Omit a section only if it would be empty.
Do not continue the conversation; output only the summary.`

// buildCompactionPrompt 组装摘要请求的用户消息：前次摘要（增量）+ 待摘要对话。
func buildCompactionPrompt(previousSummary, conversation string) string {
	var sb strings.Builder
	if strings.TrimSpace(previousSummary) != "" {
		sb.WriteString("Earlier summary of the conversation (extend it, do not repeat verbatim):\n\n")
		sb.WriteString(previousSummary)
		sb.WriteString("\n\n---\n\n")
	}
	sb.WriteString("Conversation to summarize:\n\n")
	sb.WriteString(conversation)
	return sb.String()
}

// extractFileLists 从摘要文本中解析 <read-files>/<modified-files> 清单（用于累计追踪）。
func extractFileLists(summary string) (read, modified []string) {
	read = parseFileBlock(summary, "read-files")
	modified = parseFileBlock(summary, "modified-files")
	return read, modified
}

// parseFileBlock 解析形如 <tag>\n path\n</tag> 的块。
func parseFileBlock(s, tag string) []string {
	open := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	i := strings.Index(s, open)
	if i < 0 {
		return nil
	}
	j := strings.Index(s[i+len(open):], closeTag)
	if j < 0 {
		return nil
	}
	body := s[i+len(open) : i+len(open)+j]
	var out []string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// mergeFileLists 合并两份文件清单（去重、保序）。
func mergeFileLists(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, f := range list {
			if f == "" || seen[f] {
				continue
			}
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

// summarizeConversation 用非流式请求生成摘要。
//
// 失败由调用方降级处理（不阻塞本轮对话）。
func summarizeConversation(ctx context.Context, baseURL, apiKey, model, prompt string) (string, error) {
	body := map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": compactionSystemPrompt},
			{"role": "user", "content": prompt},
		},
		"stream": false,
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	reqCtx, cancel := context.WithTimeout(ctx, compactionSummaryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, strings.TrimSuffix(baseURL, "/")+"/chat/completions", strings.NewReader(string(payload)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("摘要请求失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("摘要请求返回 %d: %s", resp.StatusCode, truncateForLog(string(raw), 400))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("解析摘要响应失败: %w", err)
	}
	if len(out.Choices) == 0 || strings.TrimSpace(out.Choices[0].Message.Content) == "" {
		return "", fmt.Errorf("摘要响应为空")
	}
	return strings.TrimSpace(out.Choices[0].Message.Content), nil
}

// truncateForLog 截断日志文本，避免把大段响应写进日志。
func truncateForLog(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// CompactionOutcome 一次压缩的结果（供 UI / 日志 / 测试断言）。
type CompactionOutcome struct {
	Compacted     bool   `json:"compacted"`
	Reason        string `json:"reason"` // threshold | manual | overflow | no_gain | thrash_blocked | none
	Summary       string `json:"summary"`
	FirstKeptUID  string `json:"firstKeptUID"`
	TokensBefore  int    `json:"tokensBefore"`
	TokensAfter   int    `json:"tokensAfter"`
	MessagesKept  int    `json:"messagesKept"`
	MessagesTotal int    `json:"messagesSummarized"`
}

// ContextStats 上下文用量视图（供前端显示进度与手动压缩）。
type ContextStats struct {
	SessionID     string `json:"sessionID"`
	Model         string `json:"model"`
	ContextWindow int    `json:"contextWindow"`
	ReserveTokens int    `json:"reserveTokens"`
	KeepTokens    int    `json:"keepTokens"`
	TokensUsed    int    `json:"tokensUsed"`
	MessageCount  int    `json:"messageCount"`
	Compacted     bool   `json:"compacted"`
	SummaryTokens int    `json:"summaryTokens"`
	// NeedsCompaction 供 UI 提示「即将压缩」。
	NeedsCompaction bool `json:"needsCompaction"`
}

// findLatestCompaction 在活动分支上找到最新的 compaction 条目。
func findLatestCompaction(branch []StoredEntry) *StoredEntry {
	var latest *StoredEntry
	for i := range branch {
		if branch[i].EntryType == EntryCompaction {
			latest = &branch[i]
		}
	}
	return latest
}

// rangeFromUID 返回 branch 中从指定 uid（含）开始的条目；uid 不存在时返回 nil,false。
func rangeFromUID(branch []StoredEntry, uid string) ([]StoredEntry, bool) {
	if uid == "" {
		return branch, true
	}
	for i, e := range branch {
		if e.UID == uid {
			return branch[i:], true
		}
	}
	return nil, false
}

// contextEntriesFor 返回「模型上下文」应包含的条目：
// 若存在压缩条目，则从它的 first_kept_uid 起；否则整个活动分支。
//
// 注意：context_edit 的生效范围是**整个分支**（压缩之后追加的编辑仍要作用于
// 被保留的消息），所以编辑集合由调用方用整个 branch 计算，而不是这个切片。
func contextEntriesFor(branch []StoredEntry) (entries []StoredEntry, summary string, comp *StoredEntry) {
	comp = findLatestCompaction(branch)
	if comp == nil {
		return branch, "", nil
	}
	rest, ok := rangeFromUID(branch, comp.FirstKeptUID)
	if !ok {
		// 压缩条目的 first_kept_uid 指向已不存在的条目（数据异常）→ 退化为整个分支
		return branch, comp.Content, comp
	}
	return rest, comp.Content, comp
}

// ContextView 模型上下文视图：压缩摘要 + 分支摘要 + 应发送的消息条目。
type ContextView struct {
	Entries []StoredEntry
	// Effective 每个条目应用 context_edit 后的内容（key 为条目 uid）。
	Effective  map[string]string
	Summary    string
	Compaction *StoredEntry
	// BranchSummaries 挂在**活动分支节点**上的分支摘要（按时间升序）。
	// 与 Summary 一样作为 system 消息注入，但来源是用户/模型显式生成的
	// 分支说明，不是对历史的压缩。
	BranchSummaries []StoredEntry
}

// contextView 构建某会话当前的模型上下文视图。
func (s *SessionStore) contextView(sessionID string) (*ContextView, error) {
	entries, err := s.loadEntries(sessionID)
	if err != nil {
		return nil, err
	}
	leaf, err := activeLeafUID(s.db, sessionID)
	if err != nil {
		return nil, err
	}
	branch := activeBranch(entries, leaf)
	sub, summary, comp := contextEntriesFor(branch)
	// 编辑集合用**整个分支**计算（压缩后追加的编辑也要生效）。
	edits := effectiveEdits(branch)
	// 分支摘要：凡父节点在活动分支上的 branch_summary 都注入。
	// 用整棵 entries 而不是 sub——压缩切点之前的摘要仍然应该可见。
	onBranch := make(map[string]bool, len(branch))
	for _, e := range branch {
		onBranch[e.UID] = true
	}
	var branchSummaries []StoredEntry
	for _, e := range entries {
		if e.EntryType != EntryBranchSummary {
			continue
		}
		if onBranch[e.ParentID] {
			branchSummaries = append(branchSummaries, e)
		}
	}
	sort.SliceStable(branchSummaries, func(i, j int) bool { return branchSummaries[i].CreatedAt < branchSummaries[j].CreatedAt })
	eff := make(map[string]string, len(sub))
	out := make([]StoredEntry, 0, len(sub))
	for _, e := range sub {
		if e.EntryType != EntryMessage {
			continue
		}
		if st, ok := edits[e.UID]; ok && st.omit {
			continue
		}
		content := e.Content
		if st, ok := edits[e.UID]; ok && st.replaced {
			content = st.content
		}
		eff[e.UID] = content
		out = append(out, e)
	}
	return &ContextView{Entries: out, Effective: eff, Summary: summary, Compaction: comp, BranchSummaries: branchSummaries}, nil
}

// contextMessages 把上下文视图转成发给模型的 ChatMessage（摘要置于最前作为 system）。
func (v *ContextView) contextMessages() []ChatMessage {
	msgs := make([]ChatMessage, 0, len(v.Entries)+1+len(v.BranchSummaries))
	if strings.TrimSpace(v.Summary) != "" {
		msgs = append(msgs, ChatMessage{
			Role:    "system",
			Content: "以下是此前对话的压缩摘要（原始消息已从上下文中省略，但仍在本地历史中）：\n\n" + v.Summary,
		})
	}
	// 分支摘要（Pi 的 branch summary）：说明「这条分支是干什么的 / 从哪分出来的」，
	// 让模型在切回该分支时能立刻恢复语境。
	for _, s := range v.BranchSummaries {
		msgs = append(msgs, ChatMessage{
			Role:    "system",
			Content: "以下是本条分支的说明（由分支摘要生成，供理解当前上下文）：\n\n" + s.Content,
		})
	}
	for _, e := range v.Entries {
		msgs = append(msgs, ChatMessage{
			Role:        e.Role,
			Content:     v.Effective[e.UID],
			Attachments: e.Attachments,
		})
	}
	return msgs
}

// stats 计算上下文用量统计。
func (v *ContextView) stats(s Settings, model string) ContextStats {
	window, reserve, keep := compactionLimits(s, model)
	used := entriesTokenEstimate(v.Entries) + estimateTokens(v.Summary)
	return ContextStats{
		Model:           model,
		ContextWindow:   window,
		ReserveTokens:   reserve,
		KeepTokens:      keep,
		TokensUsed:      used,
		MessageCount:    len(v.Entries),
		Compacted:       strings.TrimSpace(v.Summary) != "",
		SummaryTokens:   estimateTokens(v.Summary),
		NeedsCompaction: needsCompaction(used, window, reserve),
	}
}

// GetContextStats 返回会话上下文用量（Wails 绑定：前端显示进度条与「即将压缩」提示）。
// 放在 ChatService 上，因为它能经 AppContext 解析当前设置与生效模型。
func (c *ChatService) GetContextStats(sessionID, model string) (ContextStats, error) {
	if sessionID == "" {
		return ContextStats{}, fmt.Errorf("缺少会话 ID")
	}
	st, err := c.sessionStore()
	if err != nil {
		return ContextStats{}, err
	}
	settingsProvider, err := c.settingsService(c.ctx)
	if err != nil {
		return ContextStats{}, err
	}
	settings := settingsProvider.GetSettings()
	if model == "" {
		model = settings.Model
	}
	view, err := st.contextView(sessionID)
	if err != nil {
		return ContextStats{}, err
	}
	cs := view.stats(settings, model)
	cs.SessionID = sessionID
	return cs, nil
}

// GetSessionUsageSummary 返回会话的 token 累计（P0-4 补遗：会话级聚合，Wails 绑定）。
func (c *ChatService) GetSessionUsageSummary(sessionID string) (SessionUsageSummary, error) {
	if sessionID == "" {
		return SessionUsageSummary{}, fmt.Errorf("缺少会话 ID")
	}
	st, err := c.sessionStore()
	if err != nil {
		return SessionUsageSummary{}, err
	}
	return st.GetSessionUsageSummary(sessionID)
}

// appendCompaction 追加一条 compaction 条目并维护 FTS。
//
// 语义：从 firstKeptUID（含）之前的消息在**未来上下文**中被 summary 替代；
// 原始条目保留（可审计）。重复压缩时会在新切点再追加一条，投影只取最新一条。
func appendCompaction(tx *sql.Tx, sessionID, summary, firstKeptUID string, tokensBefore int) error {
	if strings.TrimSpace(summary) == "" {
		return fmt.Errorf("压缩摘要不能为空")
	}
	uid, err := genID()
	if err != nil {
		return err
	}
	// 压缩条目挂在当前活动叶子上。
	parent, err := activeLeafUID(tx, sessionID)
	if err != nil {
		return err
	}
	var kept any
	if firstKeptUID != "" {
		kept = firstKeptUID
	}
	if _, err := tx.Exec(
		`INSERT INTO messages (session_id, uid, parent_id, entry_type, first_kept_uid, tokens_before,
		                       role, content, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, 'system', ?, ?)`,
		sessionID, uid, parent, EntryCompaction, kept, tokensBefore, summary, time.Now().UnixMilli(),
	); err != nil {
		return err
	}
	// 活动叶子推进到压缩条目（与 context_edit 同因：activeBranch 向上回溯，
	// 不推进则后续查找器/上下文看不到它挂在链上的位置）。
	if _, err := tx.Exec("UPDATE sessions SET active_leaf_uid=? WHERE id=?", uid, sessionID); err != nil {
		return err
	}
	// 压缩条目本身不进入 FTS（它不是可搜索的对话消息），但其替代的消息仍保留在
	// 原始历史中且 FTS 索引未删——搜索仍能找到历史原文，这与「审计可查」一致。
	return nil
}

// sortedStrings 返回排序后的副本（用于稳定输出与测试）。
func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// mergeSummaryFileLists 把旧摘要与新摘要的文件清单合并，实现 Pi 的「累计文件追踪」。
func mergeSummaryFileLists(previous, current string) ([]string, []string) {
	prevRead, prevMod := extractFileLists(previous)
	curRead, curMod := extractFileLists(current)
	return mergeFileLists(prevRead, curRead), mergeFileLists(prevMod, curMod)
}

// appendFileListsToSummary 若摘要缺少文件清单块，则按累计结果补齐。
// 这样多次压缩后仍能保留完整文件上下文（Pi 的 cumulative file tracking）。
func appendFileListsToSummary(summary string, read, modified []string) string {
	out := summary
	if len(read) > 0 && !strings.Contains(out, "<read-files>") {
		out += "\n\n<read-files>\n" + strings.Join(read, "\n") + "\n</read-files>"
	}
	if len(modified) > 0 && !strings.Contains(out, "<modified-files>") {
		out += "\n\n<modified-files>\n" + strings.Join(modified, "\n") + "\n</modified-files>"
	}
	return out
}

// logCompactionFailure 统一记录压缩失败（不阻塞主流程）。
func logCompactionFailure(reason string, err error) {
	log.Printf("上下文压缩未完成（%s），本轮按原样发送: %v", reason, err)
}

// compactContext 执行一次上下文压缩（含摘要请求与持久化）。
//
// force=true 时忽略阈值（手动压缩 / 溢出恢复）；否则仅在超过阈值时压缩。
// 返回错误时调用方应**降级为原样发送**，绝不能因此中断本轮对话。
func (c *ChatService) compactContext(sessionID, reason, baseURL, apiKey, model string, settings Settings, force bool) (*CompactionOutcome, error) {
	if sessionID == "" {
		return &CompactionOutcome{Compacted: false, Reason: "none"}, nil
	}
	store, err := c.sessionStore()
	if err != nil {
		return nil, err
	}
	view, err := store.contextView(sessionID)
	if err != nil {
		return nil, err
	}
	window, reserve, keep := compactionLimits(settings, model)
	tokensBefore := entriesTokenEstimate(view.Entries) + estimateTokens(view.Summary)
	if !force && !needsCompaction(tokensBefore, window, reserve) {
		return &CompactionOutcome{Compacted: false, Reason: "none", TokensBefore: tokensBefore}, nil
	}
	// thrashing 检测（仅限 threshold 触发；manual/overflow 由用户显式发起不受限）：
	// 暂停期间不再白跑摘要模型，返回可区分的 reason 供日志/事件观察。
	if reason == "threshold" && c.thrashBlocked(sessionID) {
		log.Printf("上下文压缩：会话 %s 因连续低收益暂停自动压缩（thrash），需手动压缩解除", sessionID)
		return &CompactionOutcome{Compacted: false, Reason: "thrash_blocked", TokensBefore: tokensBefore}, nil
	}
	// 没有可摘要的内容（例如只有 1 条消息）→ 空操作，避免浪费一次模型调用。
	if len(view.Entries) < 2 {
		return &CompactionOutcome{Compacted: false, Reason: "none", TokensBefore: tokensBefore}, nil
	}
	// 应用 context_edit 后的有效消息序列（与 view.Entries 下标一一对应）。
	effMsgs := make([]ChatMessage, 0, len(view.Entries))
	for _, e := range view.Entries {
		effMsgs = append(effMsgs, ChatMessage{
			Role:        e.Role,
			Content:     view.Effective[e.UID],
			Attachments: e.Attachments,
		})
	}
	cut, split := findCutPoint(effMsgs, keep)
	if cut <= 0 {
		// 无法安全切分（整个会话都在保留预算内，或切点只能落在 tool result 上）
		return &CompactionOutcome{Compacted: false, Reason: "none", TokensBefore: tokensBefore}, nil
	}
	toSummarize := effMsgs[:cut]
	// split（单条 user 跨度超预算）时 Pi 会生成「历史摘要 + 跨度前缀摘要」两份再合并。
	// 本项目的持久化消息只有 user/assistant（工具结果仅在内存中），因此
	// 「历史」为空时两遍合并退化为一遍——这里显式记录该判定，便于将来扩展。
	if split {
		log.Printf("上下文压缩：切点位于 user 消息跨度内部（split span），按前缀单遍摘要")
	}
	conversation := serializeConversation(toSummarize)
	prompt := buildCompactionPrompt(view.Summary, conversation)

	// P5-1：compaction 钩子（可改写待摘要的提示；例如注入额外约束）。
	if res := c.dispatchHook(context.Background(), HookCompaction, &HookEvent{
		SessionID:        sessionID,
		CompactionPrompt: prompt,
	}); res.Rewrite != "" {
		prompt = res.Rewrite
	}

	// P0-3：压缩进度事件（开始/结束都会发，失败也发 end 并带 error）。
	app := application.Get()
	emitCompactionStart(app, sessionID, reason, tokensBefore, cut)

	summary, err := summarizeConversation(context.Background(), baseURL, apiKey, model, prompt)
	if err != nil {
		emitCompactionEnd(app, sessionID, nil, err)
		return nil, err
	}
	// P5-1：compaction 钩子（可改写摘要文本；例如脱敏或补齐文件清单）。
	if res := c.dispatchHook(context.Background(), HookCompaction, &HookEvent{
		SessionID:         sessionID,
		CompactionSummary: summary,
	}); res.Rewrite != "" {
		summary = res.Rewrite
	}

	// 累计文件追踪（Pi 的 cumulative file tracking）：合并旧摘要与新摘要的清单。
	readFiles, modifiedFiles := mergeSummaryFileLists(view.Summary, summary)
	summary = appendFileListsToSummary(summary, readFiles, modifiedFiles)

	// thrashing 检测（仅 threshold；manual/overflow 显式发起、不受限）：
	// 投影压缩后 token——与落盘后 contextView 重算同源，等价于事后实测。
	// 收益 < 5% 记一次低收益；投影零收益则**不落盘**：用等长摘要换掉逐字原文
	// 没有收益，还要让后续每轮继续白跑摘要模型（Claude Code：auto compaction thrash）。
	if reason == "threshold" {
		projected := estimateTokens(summary) + entriesTokenEstimate(view.Entries[cut:])
		lowGain := projected*100 > tokensBefore*(100-thrashMinGainPercent)
		n := c.recordThrash(sessionID, lowGain)
		if projected >= tokensBefore {
			log.Printf("上下文压缩无收益（no_gain，连续低收益 %d/%d）：会话 %s %d → 投影 %d tokens，放弃落盘",
				n, thrashMaxConsecutiveLowGain, sessionID, tokensBefore, projected)
			out := &CompactionOutcome{
				Compacted:    false,
				Reason:       "no_gain",
				TokensBefore: tokensBefore,
				TokensAfter:  projected,
			}
			emitCompactionEnd(app, sessionID, out, nil)
			return out, nil
		}
		if lowGain {
			log.Printf("上下文压缩收益不足（连续低收益 %d/%d）：会话 %s %d → 投影 %d tokens",
				n, thrashMaxConsecutiveLowGain, sessionID, tokensBefore, projected)
		}
	}

	firstKeptUID := view.Entries[cut].UID
	tx, err := store.db.Begin()
	if err != nil {
		emitCompactionEnd(app, sessionID, nil, err)
		return nil, err
	}
	defer tx.Rollback()
	if err := appendCompaction(tx, sessionID, summary, firstKeptUID, tokensBefore); err != nil {
		emitCompactionEnd(app, sessionID, nil, err)
		return nil, err
	}
	if _, err := tx.Exec("UPDATE sessions SET updated_at=? WHERE id=?", time.Now().UnixMilli(), sessionID); err != nil {
		emitCompactionEnd(app, sessionID, nil, err)
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		emitCompactionEnd(app, sessionID, nil, err)
		return nil, err
	}
	// 手动压缩成功即解除 thrash 暂停（Claude Code：手动干预恢复自动压缩）。
	if reason == "manual" {
		c.clearThrash(sessionID)
	}
	// 压缩后重新估算，供 UI / 日志使用
	after, err := store.contextView(sessionID)
	if err != nil {
		emitCompactionEnd(app, sessionID, nil, err)
		return nil, err
	}
	tokensAfter := entriesTokenEstimate(after.Entries) + estimateTokens(after.Summary)
	outcome := &CompactionOutcome{
		Compacted:     true,
		Reason:        reason,
		Summary:       summary,
		FirstKeptUID:  firstKeptUID,
		TokensBefore:  tokensBefore,
		TokensAfter:   tokensAfter,
		MessagesKept:  len(after.Entries),
		MessagesTotal: cut,
	}
	emitCompactionEnd(app, sessionID, outcome, nil)
	return outcome, nil
}

// CompactSession 手动压缩指定会话（Wails 绑定，供 composer 的「压缩上下文」按钮调用）。
// 无法压缩时返回 nil（空操作），不是错误。
func (c *ChatService) CompactSession(sessionID string) error {
	sp, err := c.settingsService(c.ctx)
	if err != nil {
		return err
	}
	settings := sp.GetSettings()
	baseURL, apiKey, _ := resolveChatEndpointFor(sp)
	outcome, err := c.compactContext(sessionID, "manual", baseURL, apiKey, settings.Model, settings, true)
	if err != nil {
		return err
	}
	if !outcome.Compacted {
		log.Printf("手动压缩：没有可压缩的内容（会话 %s）", sessionID)
	}
	return nil
}

// isContextOverflow 判断服务端错误是否为「超出上下文窗口」。
// 命中后可压缩并**重试一次**（Pi: compact-and-retry 一次）。
func isContextOverflow(msg string) bool {
	m := strings.ToLower(msg)
	for _, kw := range []string{
		"context length", "context_length", "maximum context", "too long",
		"context window", "exceeds the maximum", "max_tokens", "input is too long",
	} {
		if strings.Contains(m, kw) {
			return true
		}
	}
	return false
}
