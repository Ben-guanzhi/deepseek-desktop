package main

// P0-4 回归测试：每请求 usage（SSE 解析、事件、持久化、导出导入）。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// timeSecond / timeSleep 小工具（避免在断言里散落 time 常量）。
func timeSecond() time.Duration { return time.Second }
func timeSleep(ms int)          { time.Sleep(time.Duration(ms) * time.Millisecond) }

// usageSSEServer 返回带 usage 终止帧的 SSE 服务；captured 记录请求体。
func usageSSEServer(t *testing.T, withUsage bool) (*httptest.Server, *string) {
	t.Helper()
	var captured string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 1<<20)
		n, _ := r.Body.Read(buf)
		captured = string(buf[:n])
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"hello"}}]}` + "\n\n"))
		if withUsage {
			_, _ = w.Write([]byte(`data: {"choices":[{"delta":{}}],"usage":{"prompt_tokens":120,"completion_tokens":34,"total_tokens":154,"prompt_tokens_details":{"cached_tokens":64},"completion_tokens_details":{"reasoning_tokens":10}}}` + "\n\n"))
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(srv.Close)
	return srv, &captured
}

// TestParseUsageFrame usage 帧解析：字段映射与缺省。
func TestParseUsageFrame(t *testing.T) {
	f, ok := parseSSEFrame([]string{`data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens_details":{"reasoning_tokens":2}}}`})
	if !ok {
		t.Fatal("usage 帧应可解析")
	}
	if f.usage == nil {
		t.Fatal("usage 未提取")
	}
	if f.usage.PromptTokens != 10 || f.usage.CompletionTokens != 5 || f.usage.TotalTokens != 15 {
		t.Fatalf("数值不符: %+v", f.usage)
	}
	if f.usage.CachedTokens != 4 || f.usage.ReasoningTokens != 2 {
		t.Fatalf("明细不符: %+v", f.usage)
	}
	// 无 usage 帧 → nil
	f2, _ := parseSSEFrame([]string{`data: {"choices":[{"delta":{"content":"x"}}]}`})
	if f2.usage != nil {
		t.Fatalf("无 usage 帧应为 nil，实际 %+v", f2.usage)
	}
}

// TestStreamRequestIncludesUsageOption 请求体必须带 stream_options.include_usage。
func TestStreamRequestIncludesUsageOption(t *testing.T) {
	srv, captured := usageSSEServer(t, true)
	setupTestApp(t)
	cs, _, ids := parallelHarness(t, srv.URL)
	if err := cs.StreamChat(ids[0], []ChatMessage{{Role: "user", Content: "hi"}}, ""); err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	if !strings.Contains(*captured, `"stream_options"`) || !strings.Contains(*captured, `"include_usage":true`) {
		t.Fatalf("请求应带 stream_options.include_usage: %s", *captured)
	}
}

// TestUsageEventEmitted 事件：成功请求发 chat:usage，数值正确。
func TestUsageEventEmitted(t *testing.T) {
	setupTestApp(t)
	srv, _ := usageSSEServer(t, true)
	cs, _, ids := parallelHarness(t, srv.URL)
	c := newCollector(t, "chat:usage")

	if err := cs.StreamChat(ids[0], []ChatMessage{{Role: "user", Content: "hi"}}, ""); err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	data, ok := c.waitFor("chat:usage", 2*timeSecond())
	if !ok {
		t.Fatalf("应发出 chat:usage；已收到 %v", c.names())
	}
	ev := data.(ChatUsageEvent)
	if ev.SessionID != ids[0] {
		t.Fatalf("sessionID 不符: %+v", ev)
	}
	if ev.Usage.PromptTokens != 120 || ev.Usage.CompletionTokens != 34 || ev.Usage.TotalTokens != 154 {
		t.Fatalf("usage 数值不符: %+v", ev.Usage)
	}
	if ev.Usage.CachedTokens != 64 || ev.Usage.ReasoningTokens != 10 {
		t.Fatalf("usage 明细不符: %+v", ev.Usage)
	}
	if n := c.countOf("chat:usage"); n != 1 {
		t.Fatalf("chat:usage 应恰好一次，实际 %d", n)
	}
}

// TestUsageAbsentNoEvent provider 不返回 usage → 不发事件（UI 显示「—」）。
func TestUsageAbsentNoEvent(t *testing.T) {
	setupTestApp(t)
	srv, _ := usageSSEServer(t, false)
	cs, _, ids := parallelHarness(t, srv.URL)
	c := newCollector(t, "chat:usage")

	if err := cs.StreamChat(ids[0], []ChatMessage{{Role: "user", Content: "hi"}}, ""); err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	timeSleep(200)
	if n := c.countOf("chat:usage"); n != 0 {
		t.Fatalf("无 usage 帧不应发事件，实际 %d", n)
	}
}

// TestUsagePersistsWithMessage usage 随消息持久化 + 导出导入保真。
func TestUsagePersistsWithMessage(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	id, err := store.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	usage := &usageInfo{PromptTokens: 120, CompletionTokens: 34, TotalTokens: 154, CachedTokens: 64, ReasoningTokens: 10}
	if err := store.AppendMessageWithUsage(id, "assistant", "回复", "", usage, false); err != nil {
		t.Fatalf("AppendMessageWithUsage: %v", err)
	}

	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Usage == nil || msgs[0].Usage.TotalTokens != 154 {
		t.Fatalf("usage 未持久化: %+v", msgs)
	}

	payload, err := store.ExportSessionsJSON()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), `"usage"`) {
		t.Fatalf("导出应含 usage 字段: %s", payload)
	}
	if err := store.ImportSessionsJSON(payload); err != nil {
		t.Fatalf("ImportSessionsJSON: %v", err)
	}
	after, err := store.GetMessages(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 || after[0].Usage == nil || after[0].Usage.TotalTokens != 154 {
		t.Fatalf("导入后 usage 丢失: %+v", after)
	}
}

// TestUsageJSONShape 前端契约：字段名稳定。
func TestUsageJSONShape(t *testing.T) {
	raw, err := json.Marshal(usageInfo{PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3, CachedTokens: 4, ReasoningTokens: 5})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"promptTokens", "completionTokens", "totalTokens", "cachedTokens", "reasoningTokens"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("缺少字段 %q: %s", k, raw)
		}
	}
}

// TestSessionUsageSummary 会话级聚合：多消息求和、坏行跳过、空会话为零。
func TestSessionUsageSummary(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id, err := store.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	_ = store.AppendMessageWithUsage(id, "assistant", "a", "",
		&usageInfo{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120, CachedTokens: 10}, false)
	_ = store.AppendMessageWithUsage(id, "assistant", "b", "",
		&usageInfo{PromptTokens: 50, CompletionTokens: 30, TotalTokens: 80}, false)
	// 带损坏 usage 的行：应被跳过而不是让聚合失败
	if err := store.AppendMessageFull(id, "assistant", "c", "", nil, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET usage_json='{bad' WHERE content='c'`); err != nil {
		t.Fatal(err)
	}

	sum, err := store.GetSessionUsageSummary(id)
	if err != nil {
		t.Fatalf("GetSessionUsageSummary: %v", err)
	}
	if sum.PromptTokens != 150 || sum.CompletionTokens != 50 || sum.TotalTokens != 200 {
		t.Fatalf("聚合不符: %+v", sum)
	}
	if sum.CachedTokens != 10 {
		t.Fatalf("缓存累计不符: %+v", sum)
	}
	if sum.Messages != 2 {
		t.Fatalf("带计量消息数应为 2，实际 %d", sum.Messages)
	}

	// 空会话
	id2, _ := store.CreateSession()
	empty, err := store.GetSessionUsageSummary(id2)
	if err != nil || empty.TotalTokens != 0 {
		t.Fatalf("空会话应为零: %+v err=%v", empty, err)
	}
}

// TestGetLastUsageSyncCache 审计 P0-4 竞态修复：后端同步缓存，
// 前端落盘不依赖异步 chat:usage 事件。
func TestGetLastUsageSyncCache(t *testing.T) {
	setupTestApp(t)
	srv, _ := usageSSEServer(t, true)
	cs, _, ids := parallelHarness(t, srv.URL)

	if got := cs.GetLastUsage(ids[0]); got != nil {
		t.Fatalf("轮次开始前应为空，实际 %+v", got)
	}
	if err := cs.StreamChat(ids[0], []ChatMessage{{Role: "user", Content: "hi"}}, ""); err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	got := cs.GetLastUsage(ids[0])
	if got == nil {
		t.Fatal("GetLastUsage 应返回本轮 usage（同步缓存，不依赖事件派发）")
	}
	if got.PromptTokens != 120 || got.CompletionTokens != 34 || got.TotalTokens != 154 {
		t.Fatalf("缓存数值不符: %+v", got)
	}
	// 返回的是副本：外部修改不污染缓存
	got.TotalTokens = 999
	if again := cs.GetLastUsage(ids[0]); again.TotalTokens == 999 {
		t.Fatal("GetLastUsage 应返回副本，避免调用方污染缓存")
	}
	// 其它会话互不影响
	if other := cs.GetLastUsage(ids[1]); other != nil {
		t.Fatalf("其它会话不应有 usage，实际 %+v", other)
	}
	// 新一轮开始会清空（模拟 streamChat 的 clearLastUsage）
	cs.clearLastUsage(ids[0])
	if after := cs.GetLastUsage(ids[0]); after != nil {
		t.Fatalf("clearLastUsage 后应为空，实际 %+v", after)
	}
}

// TestRecordUsageNilSafe nil usage / 空会话不应写缓存，也不 panic。
func TestRecordUsageNilSafe(t *testing.T) {
	cs := &ChatService{lastUsage: map[string]*usageInfo{}}
	cs.recordUsage("", &usageInfo{TotalTokens: 1})
	cs.recordUsage("s", nil)
	if cs.GetLastUsage("") != nil || cs.GetLastUsage("s") != nil {
		t.Fatal("空会话或 nil usage 不应写缓存")
	}
}

// TestIsZeroUsage 全零占位判定（实测 DSH 网关 miaoshou/LongCat-2.5 回全零 usage 帧）。
func TestIsZeroUsage(t *testing.T) {
	if !isZeroUsage(nil) {
		t.Fatal("nil 应视为零值")
	}
	if !isZeroUsage(&usageInfo{}) {
		t.Fatal("全零结构应被识别")
	}
	if !isZeroUsage(&usageInfo{CachedTokens: 10}) {
		t.Fatal("仅 cachedTokens 非零、三个主计数全零，仍应视为占位")
	}
	if isZeroUsage(&usageInfo{PromptTokens: 1}) {
		t.Fatal("有真实计数不应判为零")
	}
	if isZeroUsage(&usageInfo{CompletionTokens: 5}) {
		t.Fatal("有真实计数不应判为零")
	}
}

// TestSessionUsageSummarySkipsZero 会话累计应跳过全零占位行（避免「2 条消息但 total=0」）。
func TestSessionUsageSummarySkipsZero(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id, _ := store.CreateSession()
	_ = store.AppendMessageWithUsage(id, "assistant", "a", "", &usageInfo{}, false) // 全零占位
	_ = store.AppendMessageWithUsage(id, "assistant", "b", "",
		&usageInfo{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120}, false)
	sum, err := store.GetSessionUsageSummary(id)
	if err != nil {
		t.Fatalf("GetSessionUsageSummary: %v", err)
	}
	if sum.TotalTokens != 120 || sum.Messages != 1 {
		t.Fatalf("全零占位应被跳过: %+v", sum)
	}
}
