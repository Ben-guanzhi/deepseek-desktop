package main

// P0-2 回归测试：上下文压缩（阈值、切点、摘要格式、持久化、降级、幂等）。
//
// 验收对应 ROADMAP.md「阶段 P0 · P0-2」：
//   ① 超阈值触发压缩，发给模型的条数显著下降且首条为摘要
//   ② 摘要后最近 N token 逐字保留
//   ③ Enabled=false / 未超阈值时为空操作（行为与压缩引入前一致）
//   ④ 摘要失败不阻塞，且**不写入**压缩条目（降级为原样发送）
//   ⑤ 手动压缩幂等
//   ⑥ 切点从不落在 tool result 上

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ─────────────── 纯函数 ───────────────

// TestEstimateTokens 估算应单调、区分 ASCII 与 CJK、空串为 0。
func TestEstimateTokens(t *testing.T) {
	if got := estimateTokens(""); got != 0 {
		t.Fatalf("空串应估 0，实际 %d", got)
	}
	ascii := estimateTokens(strings.Repeat("a", 400))
	cjk := estimateTokens(strings.Repeat("中", 400))
	if ascii <= 0 || cjk <= 0 {
		t.Fatalf("估算不应为 0: ascii=%d cjk=%d", ascii, cjk)
	}
	// CJK 每字符 token 更多（1.5 字符/token vs 4 字符/token）
	if cjk <= ascii {
		t.Fatalf("CJK 估算应高于等长 ASCII: cjk=%d ascii=%d", cjk, ascii)
	}
	// 单调性
	s := ""
	prev := 0
	for i := 0; i < 20; i++ {
		s += strings.Repeat("x", 40)
		cur := estimateTokens(s)
		if cur < prev {
			t.Fatalf("估算应单调不减: %d → %d", prev, cur)
		}
		prev = cur
	}
}

// TestResolveContextWindow 手动配置 > 按模型覆盖 > 静态表 > 保守默认。
func TestResolveContextWindow(t *testing.T) {
	cases := []struct {
		name     string
		settings Settings
		model    string
		want     int
	}{
		{"手动配置优先", Settings{CompactionContextWindow: 100000, CompactionModelOverrides: map[string]int{"m": 50000}}, "m", 100000},
		{"按模型覆盖", Settings{CompactionModelOverrides: map[string]int{"m": 50000}}, "m", 50000},
		{"静态表 deepseek-chat", Settings{}, "deepseek-chat", 65536},
		{"静态表 deepseek-reasoner", Settings{}, "deepseek-reasoner", 65536},
		{"provider/model 后缀匹配", Settings{}, "deepseek/deepseek-chat", 65536},
		{"未知模型保守默认", Settings{}, "unknown-model-x", defaultFallbackContextWindow},
	}
	for _, c := range cases {
		if got := resolveContextWindow(c.settings, c.model); got != c.want {
			t.Errorf("%s: got %d want %d", c.name, got, c.want)
		}
	}
}

// TestCompactionLimitsClamp 配置异常时必须被钳制，不能出现「永不压缩」或除零。
func TestCompactionLimitsClamp(t *testing.T) {
	// reserve 小于下限 → 抬到下限（但不吃满窗口）
	_, reserve, _ := compactionLimits(Settings{CompactionReserveTokens: 1, CompactionContextWindow: 64000}, "deepseek-chat")
	if reserve < 1024 {
		t.Fatalf("reserve 应被抬到 >=1024，实际 %d", reserve)
	}
	// keep 超过 window-reserve → 钳制
	window, reserve, keep := compactionLimits(Settings{
		CompactionContextWindow: 2000, CompactionReserveTokens: 1000, CompactionKeepRecentTokens: 999999,
	}, "x")
	if keep > window-reserve {
		t.Fatalf("keep=%d 不应超过 window-reserve=%d", keep, window-reserve)
	}
	// reserve 不可吃满窗口
	window2, reserve2, _ := compactionLimits(Settings{CompactionContextWindow: 1500, CompactionReserveTokens: 5000}, "x")
	if reserve2 >= window2 {
		t.Fatalf("reserve=%d 不应 >= window=%d", reserve2, window2)
	}
}

// TestNeedsCompaction 阈值判定。
func TestNeedsCompaction(t *testing.T) {
	if needsCompaction(100, 1000, 100) {
		t.Fatal("100 < 900 不应压缩")
	}
	if !needsCompaction(901, 1000, 100) {
		t.Fatal("901 > 900 应压缩")
	}
}

// TestFindCutPointPrefersUserBoundary 切点应落在 user 消息上（保留完整轮次）。
func TestFindCutPointPrefersUserBoundary(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "user", Content: strings.Repeat("a", 400)},      // 100 tokens
		{Role: "assistant", Content: strings.Repeat("a", 400)}, // 100
		{Role: "user", Content: strings.Repeat("a", 400)},      // 100
		{Role: "assistant", Content: strings.Repeat("a", 400)}, // 100
		{Role: "user", Content: strings.Repeat("a", 400)},      // 100
	}
	cut, split := findCutPoint(msgs, 200)
	if cut <= 0 {
		t.Fatalf("应找到切点，实际 %d", cut)
	}
	if msgs[cut].Role != "user" {
		t.Fatalf("切点应落在 user 上，实际 role=%q cut=%d", msgs[cut].Role, cut)
	}
	if split {
		t.Fatalf("存在 user 边界时不应标记 split")
	}
	// 保留部分应 <= 预算附近（允许因为对齐 user 边界而多留）
	kept := messagesTokenEstimate(msgs[cut:])
	if kept < 200 {
		t.Fatalf("保留 token 应 >= 预算 200，实际 %d", kept)
	}
}

// TestFindCutPointNeverCutsToolResult 绝不把 tool result 与它的 tool call 拆开。
func TestFindCutPointNeverCutsToolResult(t *testing.T) {
	// 构造：预算刚好落在 tool 消息上
	msgs := []ChatMessage{
		{Role: "user", Content: strings.Repeat("a", 200)},      // 50
		{Role: "assistant", Content: strings.Repeat("a", 200)}, // 50
		{Role: "tool", Content: strings.Repeat("a", 200)},      // 50  ← 预算边界
		{Role: "user", Content: strings.Repeat("a", 200)},      // 50
		{Role: "assistant", Content: strings.Repeat("a", 200)}, // 50
	}
	cut, _ := findCutPoint(msgs, 120)
	if cut > 0 && msgs[cut].Role == "tool" {
		t.Fatalf("切点绝不能落在 tool result 上（cut=%d）", cut)
	}
	// 若无法安全切分（前方没有 user 边界），必须返回 0 表示放弃压缩
	if cut < 0 || cut > len(msgs) {
		t.Fatalf("cut 越界: %d", cut)
	}
}

// TestFindCutPointZeroBudget 预算为 0 或空列表时不做任何压缩。
func TestFindCutPointZeroBudget(t *testing.T) {
	if cut, split := findCutPoint(nil, 1000); cut != 0 || split {
		t.Fatalf("空列表应返回 0,false，实际 %d,%v", cut, split)
	}
	msgs := []ChatMessage{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "yo"}}
	if cut, _ := findCutPoint(msgs, 0); cut != 0 {
		t.Fatalf("零预算应返回 0，实际 %d", cut)
	}
}

// TestSerializeConversation tool result 截断 2000 字符，reasoning 不参与。
func TestSerializeConversation(t *testing.T) {
	long := strings.Repeat("z", 5000)
	msgs := []ChatMessage{
		{Role: "user", Content: "问题"},
		{Role: "assistant", Content: "回答"},
		{Role: "tool", Content: long},
	}
	out := serializeConversation(msgs)
	if !strings.Contains(out, "[User]: 问题") || !strings.Contains(out, "[Assistant]: 回答") {
		t.Fatalf("角色前缀不符: %s", out)
	}
	if !strings.Contains(out, "[Tool result]: ") {
		t.Fatalf("缺少 tool 前缀: %s", out)
	}
	if !strings.Contains(out, "truncated") {
		t.Fatalf("超长 tool result 应被截断并标注: %s", out)
	}
	if len(out) > 2600 {
		t.Fatalf("截断后仍过长: %d", len(out))
	}
}

// TestFileListParseAndMerge 累计文件追踪（Pi 的 cumulative file tracking）。
func TestFileListParseAndMerge(t *testing.T) {
	prev := "摘要\n\n<read-files>\na.go\nb.go\n</read-files>\n\n<modified-files>\nb.go\n</modified-files>"
	cur := "新摘要\n\n<read-files>\nb.go\nc.go\n</read-files>\n\n<modified-files>\nc.go\n</modified-files>"
	read, modified := mergeSummaryFileLists(prev, cur)
	if got := sortedStrings(read); strings.Join(got, ",") != "a.go,b.go,c.go" {
		t.Fatalf("read 合并应为 a,b,c，实际 %v", read)
	}
	if got := sortedStrings(modified); strings.Join(got, ",") != "b.go,c.go" {
		t.Fatalf("modified 合并应为 b,c，实际 %v", modified)
	}
	// 补齐到摘要文本
	out := appendFileListsToSummary("纯摘要", read, modified)
	if !strings.Contains(out, "<read-files>") || !strings.Contains(out, "<modified-files>") {
		t.Fatalf("应补齐文件清单块: %s", out)
	}
	// 已有清单块时不重复追加
	out2 := appendFileListsToSummary(prev, read, modified)
	if strings.Count(out2, "<read-files>") != 1 {
		t.Fatalf("不应重复追加清单块: %s", out2)
	}
}

// TestIsContextOverflow 溢出错误识别（决定是否触发 compact-and-retry）。
func TestIsContextOverflow(t *testing.T) {
	yes := []string{
		"This model's maximum context length is 65536 tokens",
		"context_length_exceeded",
		"input is too long for this model",
		"exceeds the maximum context window",
	}
	for _, s := range yes {
		if !isContextOverflow(s) {
			t.Errorf("应识别为溢出: %q", s)
		}
	}
	no := []string{"invalid api key", "rate limited", "网络请求失败"}
	for _, s := range no {
		if isContextOverflow(s) {
			t.Errorf("不应识别为溢出: %q", s)
		}
	}
}

// ─────────────── 端到端（httptest 摘要服务） ───────────────

// compactionHarness 构造带 settings + sessionStore 的 ChatService。
// baseURL 指向 httptest 摘要服务（同时充当「聊天端点」，因为摘要走 /chat/completions）。
type compactionHarness struct {
	svc      *ChatService
	store    *SessionStore
	ctx      *AppContext
	session  string
	settings Settings
}

func newCompactionHarness(t *testing.T, baseURL string, settings Settings) *compactionHarness {
	t.Helper()
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := NewAppContext()
	t.Cleanup(func() { ctx.Close() })
	mock := mockSettingsProvider{s: settings}
	ctx.Set("settings", mock)
	ctx.Set("sessionStore", store)

	id, err := store.CreateSession()
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return &compactionHarness{
		svc:      NewChatService(ctx),
		store:    store,
		ctx:      ctx,
		session:  id,
		settings: settings,
	}
}

// fillMessages 追加 n 条长消息，模拟长会话。
func (h *compactionHarness) fillMessages(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		content := fmt.Sprintf("msg-%03d ", i) + strings.Repeat("a", 200)
		if err := h.store.AppendMessage(h.session, role, content, "", i == 0); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}
}

// summaryServer 返回一个固定摘要的 httptest 服务；captured 记录最后一次请求体。
func summaryServer(t *testing.T, status int, summary string) (*httptest.Server, *string) {
	t.Helper()
	var captured string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		captured = string(raw)
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
			return
		}
		resp := map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": summary}},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv, &captured
}

// echoPromptSummaryServer 返回「与 prompt 等长」的摘要（x 串）——模拟摘要模型
// 反复产出无收益摘要的空转场景（Claude Code thrashing 检测）。
func echoPromptSummaryServer(t *testing.T) (*httptest.Server, *string) {
	t.Helper()
	var captured string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		captured = string(raw)
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &req)
		prompt := ""
		if n := len(req.Messages); n > 0 {
			prompt = req.Messages[n-1].Content
		}
		// ASCII 'x'，并补足余量抵消 prompt 前缀开销：
		// tokens(summary) > tokensBefore → 投影零收益（no_gain）。
		summary := strings.Repeat("x", (estimateTokens(prompt)+64)*4)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": summary}}},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &captured
}

// compactionTestSettings 小窗口设置，让少量消息即可触发压缩。
func compactionTestSettings() Settings {
	return Settings{
		Model:                      "test-model",
		CompactionEnabled:          true,
		CompactionContextWindow:    2000,
		CompactionReserveTokens:    1024,
		CompactionKeepRecentTokens: 200,
	}
}

// TestCompactionEndToEnd ① 超阈值 → 压缩 → 上下文显著变短且首条为摘要。
func TestCompactionEndToEnd(t *testing.T) {
	srv, captured := summaryServer(t, http.StatusOK,
		"## Goal\n完成认证迁移\n\n## Next Steps\n1. 更新回调\n\n<modified-files>\nauth.go\n</modified-files>")
	h := newCompactionHarness(t, srv.URL, compactionTestSettings())
	h.fillMessages(t, 40)

	before, err := h.store.contextView(h.session)
	if err != nil {
		t.Fatalf("contextView: %v", err)
	}
	beforeTokens := entriesTokenEstimate(before.Entries) + estimateTokens(before.Summary)
	if beforeTokens <= 2000-1024 {
		t.Fatalf("前置条件不成立：应超过阈值，实际 %d tokens", beforeTokens)
	}
	if len(before.Entries) != 40 {
		t.Fatalf("压缩前应有 40 条，实际 %d", len(before.Entries))
	}

	out, err := h.svc.compactContext(h.session, "threshold", srv.URL, "", "test-model", h.settings, false)
	if err != nil {
		t.Fatalf("compactContext: %v", err)
	}
	if !out.Compacted {
		t.Fatalf("应发生压缩: %+v", out)
	}
	if out.TokensAfter >= out.TokensBefore {
		t.Fatalf("压缩后 token 应减少: %d → %d", out.TokensBefore, out.TokensAfter)
	}
	if out.MessagesKept >= 40 {
		t.Fatalf("保留条数应显著减少，实际 %d", out.MessagesKept)
	}

	// 发给模型的上下文：首条必须是摘要 system 消息
	after, err := h.store.contextView(h.session)
	if err != nil {
		t.Fatalf("contextView after: %v", err)
	}
	if !strings.Contains(after.Summary, "完成认证迁移") {
		t.Fatalf("摘要未持久化: %q", after.Summary)
	}
	msgs := after.contextMessages()
	if len(msgs) == 0 || msgs[0].Role != "system" || !strings.Contains(msgs[0].Content, "压缩摘要") {
		t.Fatalf("首条应为摘要 system 消息，实际 %+v", msgs[0])
	}
	if len(msgs) >= 41 {
		t.Fatalf("发给模型的条数应下降（含摘要），实际 %d", len(msgs))
	}
	// 摘要请求必须带上结构化指令
	if !strings.Contains(*captured, "## Progress") || !strings.Contains(*captured, "## Next Steps") {
		t.Fatalf("摘要请求缺少结构化模板: %s", *captured)
	}
	// 压缩条目仍保留文件清单
	if after.Compaction == nil || after.Compaction.FirstKeptUID == "" {
		t.Fatalf("压缩条目应记录 first_kept_uid: %+v", after.Compaction)
	}
	if !strings.Contains(after.Summary, "<modified-files>") {
		t.Fatalf("摘要应保留文件清单: %s", after.Summary)
	}
}

// TestCompactionKeepsRecentVerbatim ② 最近保留的消息必须逐字不变。
func TestCompactionKeepsRecentVerbatim(t *testing.T) {
	srv, _ := summaryServer(t, http.StatusOK, "## Goal\n摘要")
	h := newCompactionHarness(t, srv.URL, compactionTestSettings())
	h.fillMessages(t, 40)

	full, err := h.store.GetMessages(h.session)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if _, err := h.svc.compactContext(h.session, "threshold", srv.URL, "", "test-model", h.settings, false); err != nil {
		t.Fatalf("compactContext: %v", err)
	}
	view, err := h.store.contextView(h.session)
	if err != nil {
		t.Fatalf("contextView: %v", err)
	}
	// 保留的消息应是 full 的**尾部**，且内容逐字一致
	kept := len(view.Entries)
	if kept == 0 || kept >= len(full) {
		t.Fatalf("保留条数异常: kept=%d total=%d", kept, len(full))
	}
	for i := 0; i < kept; i++ {
		want := full[len(full)-kept+i].Content
		got := view.Effective[view.Entries[i].UID]
		if got != want {
			t.Fatalf("第 %d 条保留消息被改写:\n want=%q\n  got=%q", i, want, got)
		}
	}
}

// TestCompactionBelowThresholdNoop ③ 未超阈值时不压缩、不请求、不写条目。
func TestCompactionBelowThresholdNoop(t *testing.T) {
	srv, captured := summaryServer(t, http.StatusOK, "不应被调用")
	h := newCompactionHarness(t, srv.URL, compactionTestSettings())
	h.fillMessages(t, 3) // 远低于阈值

	out, err := h.svc.compactContext(h.session, "threshold", srv.URL, "", "test-model", h.settings, false)
	if err != nil {
		t.Fatalf("compactContext: %v", err)
	}
	if out.Compacted {
		t.Fatalf("未超阈值不应压缩: %+v", out)
	}
	if *captured != "" {
		t.Fatalf("未超阈值不应发起摘要请求: %s", *captured)
	}
	raw, _ := h.store.GetMessagesRaw(h.session)
	if len(raw) != 3 {
		t.Fatalf("不应写入压缩条目，raw=%d", len(raw))
	}
}

// TestCompactionFailureDoesNotPersist ④ 摘要失败 → 返回错误、不写条目、原样可用。
func TestCompactionFailureDoesNotPersist(t *testing.T) {
	srv, _ := summaryServer(t, http.StatusInternalServerError, "")
	h := newCompactionHarness(t, srv.URL, compactionTestSettings())
	h.fillMessages(t, 40)

	before, _ := h.store.GetMessagesRaw(h.session)
	out, err := h.svc.compactContext(h.session, "threshold", srv.URL, "", "test-model", h.settings, false)
	if err == nil {
		t.Fatalf("服务端 500 时应返回错误: %+v", out)
	}
	after, _ := h.store.GetMessagesRaw(h.session)
	if len(after) != len(before) {
		t.Fatalf("失败时不应写入压缩条目: %d → %d", len(before), len(after))
	}
	// 上下文仍可用（降级为原样发送）
	view, verr := h.store.contextView(h.session)
	if verr != nil {
		t.Fatalf("contextView: %v", verr)
	}
	if view.Summary != "" {
		t.Fatalf("失败后不应有摘要: %q", view.Summary)
	}
	if len(view.Entries) != 40 {
		t.Fatalf("失败后应保留全部消息，实际 %d", len(view.Entries))
	}
}

// TestManualCompactionIdempotent ⑤ 手动压缩在无可压缩内容时是空操作。
func TestManualCompactionIdempotent(t *testing.T) {
	srv, captured := summaryServer(t, http.StatusOK, "## Goal\n摘要")
	h := newCompactionHarness(t, srv.URL, compactionTestSettings())
	h.fillMessages(t, 40)

	if _, err := h.svc.compactContext(h.session, "manual", srv.URL, "", "test-model", h.settings, true); err != nil {
		t.Fatalf("首次手动压缩: %v", err)
	}
	afterFirst, _ := h.store.GetMessagesRaw(h.session)
	n1 := len(afterFirst)
	*captured = ""

	// 第二次：保留部分已在预算内 → 无可压缩内容
	out, err := h.svc.compactContext(h.session, "manual", srv.URL, "", "test-model", h.settings, true)
	if err != nil {
		t.Fatalf("二次手动压缩: %v", err)
	}
	if out.Compacted {
		t.Fatalf("无可压缩内容时应为空操作: %+v", out)
	}
	if *captured != "" {
		t.Fatalf("空操作不应发起摘要请求")
	}
	afterSecond, _ := h.store.GetMessagesRaw(h.session)
	if len(afterSecond) != n1 {
		t.Fatalf("空操作不应新增条目: %d → %d", n1, len(afterSecond))
	}
}

// TestCompactionIncrementalUsesPreviousSummary 再次压缩时把旧摘要作为增量上下文传入。
func TestCompactionIncrementalUsesPreviousSummary(t *testing.T) {
	srv, captured := summaryServer(t, http.StatusOK, "## Goal\n第一次摘要")
	h := newCompactionHarness(t, srv.URL, compactionTestSettings())
	h.fillMessages(t, 40)

	if _, err := h.svc.compactContext(h.session, "threshold", srv.URL, "", "test-model", h.settings, false); err != nil {
		t.Fatalf("首次压缩: %v", err)
	}
	// 再堆积足够多的新消息
	for i := 0; i < 40; i++ {
		content := fmt.Sprintf("more-%03d ", i) + strings.Repeat("b", 200)
		if err := h.store.AppendMessage(h.session, "user", content, "", false); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}
	*captured = ""
	out, err := h.svc.compactContext(h.session, "threshold", srv.URL, "", "test-model", h.settings, false)
	if err != nil {
		t.Fatalf("二次压缩: %v", err)
	}
	if !out.Compacted {
		t.Fatalf("应再次压缩: %+v", out)
	}
	if !strings.Contains(*captured, "Earlier summary") {
		t.Fatalf("增量压缩应携带旧摘要: %s", *captured)
	}
	// 最新压缩生效：只有一条摘要
	view, _ := h.store.contextView(h.session)
	if strings.Count(view.Summary, "## Goal") != 1 {
		t.Fatalf("摘要应只有一份（最新），实际 %q", view.Summary)
	}
}

// TestCompactionContextEditStillApplies 压缩后追加的编辑仍作用于被保留消息。
func TestCompactionContextEditStillApplies(t *testing.T) {
	srv, _ := summaryServer(t, http.StatusOK, "## Goal\n摘要")
	h := newCompactionHarness(t, srv.URL, compactionTestSettings())
	h.fillMessages(t, 40)
	if _, err := h.svc.compactContext(h.session, "threshold", srv.URL, "", "test-model", h.settings, false); err != nil {
		t.Fatalf("压缩: %v", err)
	}
	view, err := h.store.contextView(h.session)
	if err != nil {
		t.Fatalf("contextView: %v", err)
	}
	if len(view.Entries) == 0 {
		t.Fatal("应有保留消息")
	}
	// 编辑投影视图里的最后一条
	msgs, _ := h.store.GetMessages(h.session)
	lastIdx := len(msgs) - 1
	if err := h.store.EditMessage(h.session, lastIdx, "压缩后编辑的内容"); err != nil {
		t.Fatalf("EditMessage: %v", err)
	}
	view2, err := h.store.contextView(h.session)
	if err != nil {
		t.Fatalf("contextView after edit: %v", err)
	}
	found := false
	for _, e := range view2.Entries {
		if view2.Effective[e.UID] == "压缩后编辑的内容" {
			found = true
		}
	}
	if !found {
		t.Fatalf("压缩后的编辑未生效于上下文")
	}
}

// TestGetContextStats 供 UI 的用量统计必须反映压缩前后变化。
func TestGetContextStats(t *testing.T) {
	srv, _ := summaryServer(t, http.StatusOK, "## Goal\n摘要")
	settings := compactionTestSettings()
	h := newCompactionHarness(t, srv.URL, settings)
	h.fillMessages(t, 40)

	st, err := h.svc.GetContextStats(h.session, "test-model")
	if err != nil {
		t.Fatalf("GetContextStats: %v", err)
	}
	if st.ContextWindow != 2000 || st.MessageCount != 40 {
		t.Fatalf("统计不符: %+v", st)
	}
	if !st.NeedsCompaction {
		t.Fatalf("应提示需要压缩: %+v", st)
	}
	if _, err := h.svc.compactContext(h.session, "threshold", srv.URL, "", "test-model", settings, false); err != nil {
		t.Fatalf("压缩: %v", err)
	}
	st2, err := h.svc.GetContextStats(h.session, "test-model")
	if err != nil {
		t.Fatalf("GetContextStats after: %v", err)
	}
	if !st2.Compacted {
		t.Fatalf("压缩后应标记 Compacted: %+v", st2)
	}
	if st2.TokensUsed >= st.TokensUsed {
		t.Fatalf("压缩后 token 应下降: %d → %d", st.TokensUsed, st2.TokensUsed)
	}
	if st2.NeedsCompaction {
		t.Fatalf("压缩后不应仍提示需要压缩: %+v", st2)
	}
	if st2.SummaryTokens <= 0 {
		t.Fatalf("摘要 token 应 > 0: %+v", st2)
	}
}

// TestSettingsCompactionDefaults 旧配置文件（无压缩字段）应默认启用压缩。
func TestSettingsCompactionDefaults(t *testing.T) {
	isolatedHome(t)
	s := NewSettingsService()
	got := s.GetSettings()
	if !got.CompactionEnabled {
		t.Fatalf("默认应启用压缩: %+v", got)
	}
	if got.CompactionReserveTokens != defaultCompactionReserveTokens {
		t.Fatalf("默认 reserve 应为 %d，实际 %d", defaultCompactionReserveTokens, got.CompactionReserveTokens)
	}
	if got.CompactionKeepRecentTokens != defaultCompactionKeepRecentTokens {
		t.Fatalf("默认 keep 应为 %d，实际 %d", defaultCompactionKeepRecentTokens, got.CompactionKeepRecentTokens)
	}

	// 显式关闭必须被尊重（reserve>0 表示该配置块已写过）
	cfg := got
	cfg.CompactionEnabled = false
	cfg.CompactionReserveTokens = defaultCompactionReserveTokens
	if err := s.SaveSettings(cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	reloaded := NewSettingsService().GetSettings()
	if reloaded.CompactionEnabled {
		t.Fatalf("显式关闭后不应被默认值覆盖: %+v", reloaded)
	}
}

// ─────────────── thrashing 检测（Claude Code 对齐） ───────────────

// TestCompactionThrashDetector 阈值状态机：有收益清零、低收益累计到上限暂停、
// 手动压缩解除。
func TestCompactionThrashDetector(t *testing.T) {
	var st compactionThrash
	if st.shouldBlock() {
		t.Fatal("初始不应暂停")
	}
	// 交替有收益/低收益：低收益计数必须清零，永不暂停
	for i := 0; i < 10; i++ {
		st.record(true)
		st.record(false)
	}
	if st.shouldBlock() || st.consecutiveLow != 0 {
		t.Fatalf("有收益应清零: %+v", st)
	}
	// 连续低收益达到上限 → 暂停
	for i := 0; i < thrashMaxConsecutiveLowGain; i++ {
		st.record(true)
	}
	if !st.shouldBlock() {
		t.Fatalf("连续低收益 %d 次应暂停: %+v", thrashMaxConsecutiveLowGain, st)
	}
	st.clear()
	if st.shouldBlock() || st.consecutiveLow != 0 {
		t.Fatalf("clear 应完全复位: %+v", st)
	}
}

// TestCompactionThrashBlocksAutoAndReleasesOnManual 端到端：
// 摘要模型连续产出无收益摘要（摘要 ≈ 被替换历史长度）→ 自动压缩两次后暂停
// （第三次不再请求模型）；手动压缩仍可执行并解除暂停。
func TestCompactionThrashBlocksAutoAndReleasesOnManual(t *testing.T) {
	// 摘要长度 ≈ prompt 长度（即 ≥ 被替换历史）→ 每轮零净收益：thrash 检测必须
	// 在连续 2 次低收益后暂停自动压缩，且暂停期间不再请求摘要模型。
	srv, captured := echoPromptSummaryServer(t)
	h := newCompactionHarness(t, srv.URL, compactionTestSettings())

	// 两次自动压缩都得到零收益摘要（摘要 ≈ prompt 长度）→ 都不落盘（no_gain），
	// 且第 2 次后暂停自动压缩。
	for round := 1; round <= thrashMaxConsecutiveLowGain; round++ {
		h.fillMessages(t, 20)
		before, err := h.store.contextView(h.session)
		if err != nil {
			t.Fatalf("contextView: %v", err)
		}
		if beforeTokens := entriesTokenEstimate(before.Entries) + estimateTokens(before.Summary); beforeTokens <= 2000-1024 {
			t.Fatalf("round %d 前置条件不成立：应超阈值，实际 %d tokens", round, beforeTokens)
		}
		out, err := h.svc.compactContext(h.session, "threshold", srv.URL, "", "test-model", h.settings, false)
		if err != nil {
			t.Fatalf("round %d compactContext: %v", round, err)
		}
		if out.Compacted || out.Reason != "no_gain" {
			t.Fatalf("round %d 零收益应跳过落盘: %+v", round, out)
		}
	}
	// 零收益不落盘：只有 2 轮 × 20 条原始消息，没有任何压缩条目
	rawAfter, _ := h.store.GetMessagesRaw(h.session)
	if want := thrashMaxConsecutiveLowGain * 20; len(rawAfter) != want {
		t.Fatalf("no_gain 不应写入压缩条目: raw=%d, want %d", len(rawAfter), want)
	}
	if !h.svc.thrashBlocked(h.session) {
		t.Fatalf("连续 %d 次低收益后应暂停自动压缩", thrashMaxConsecutiveLowGain)
	}

	// 暂停期间：自动压缩短路返回，不发起任何模型请求
	*captured = ""
	h.fillMessages(t, 10)
	out, err := h.svc.compactContext(h.session, "threshold", srv.URL, "", "test-model", h.settings, false)
	if err != nil {
		t.Fatalf("暂停期间 compactContext: %v", err)
	}
	if out.Compacted || out.Reason != "thrash_blocked" {
		t.Fatalf("暂停期间应短路: %+v", out)
	}
	if *captured != "" {
		t.Fatalf("暂停期间不应请求摘要模型: %s", *captured)
	}

	// 手动压缩不受暂停限制，且成功后解除
	manual, err := h.svc.compactContext(h.session, "manual", srv.URL, "", "test-model", h.settings, true)
	if err != nil {
		t.Fatalf("manual compactContext: %v", err)
	}
	if !manual.Compacted {
		t.Fatalf("手动压缩应执行: %+v", manual)
	}
	if h.svc.thrashBlocked(h.session) {
		t.Fatal("手动压缩成功后应解除暂停")
	}
}
