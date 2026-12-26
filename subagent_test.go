package main

// subagent（GAP_PLAN B2a）回归测试。
//
// 覆盖：
//   1. v12→v13 迁移：旧库补 parent_session_id、版本推进、数据不丢
//   2. SetParentSession / ParentSessionID 往返
//   3. **导出/导入保真**（P36 的教训：新会话级字段必须同步导出导入）
//   4. 单层约束：子代理的工具集不含 spawn_agent（用工具定义验证）
//   5. 实机式端到端：spawn → 状态 running → 跑完 → done + 结果文本
//   6. 失败路径：网关不可达 → failed + 错误
//   7. 取消：CancelSubagent → cancelled
//   8. 状态/结果格式化
//   9. 工具执行体的参数校验
//  10. 未知 ID 报错

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// TestSchemaMigrationV12ToV13 旧库补 parent_session_id 列，数据不丢。
func TestSchemaMigrationV12ToV13(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	sid, _ := store.CreateSession()
	_ = store.AppendMessage(sid, "user", "迁移前的消息", "", false)
	store.Close()

	dir, _ := appDir()
	dbPath := dir + "/sessions/sessions.db"
	db, err := openTestDB(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_, _ = db.Exec("DROP TRIGGER IF EXISTS trg_sessions_meta_revision")
	if _, err := db.Exec("ALTER TABLE sessions DROP COLUMN parent_session_id"); err != nil {
		db.Close()
		t.Fatalf("DROP COLUMN: %v", err)
	}
	if _, err := db.Exec("UPDATE schema_version SET version=12 WHERE version=?", currentSchemaVersion); err != nil {
		db.Close()
		t.Fatalf("降级版本号: %v", err)
	}
	db.Close()

	store2, err := NewSessionStore()
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer store2.Close()
	if !columnExists(store2.db, "sessions", "parent_session_id") {
		t.Fatal("v12→v13 迁移后应存在 parent_session_id 列")
	}
	msgs, err := store2.GetMessages(sid)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("迁移后既有消息应保留: %+v err=%v", msgs, err)
	}
	var ver int
	_ = store2.db.QueryRow("SELECT version FROM schema_version LIMIT 1").Scan(&ver)
	if ver != currentSchemaVersion {
		t.Fatalf("迁移后版本应为 %d，实际 %d", currentSchemaVersion, ver)
	}
}

// TestSetParentSessionRoundTrip 父子关系往返。
func TestSetParentSessionRoundTrip(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	parent, _ := store.CreateSession()
	child, _ := store.CreateSession()

	p, err := store.ParentSessionID(child)
	if err != nil || p != "" {
		t.Fatalf("新会话应无父: %q err=%v", p, err)
	}
	if err := store.SetParentSession(child, parent); err != nil {
		t.Fatalf("SetParentSession: %v", err)
	}
	p, err = store.ParentSessionID(child)
	if err != nil || p != parent {
		t.Fatalf("父会话应可读出: %q want %q", p, parent)
	}
}

// TestSubagentParentSurvivesExportImport 导出/导入保真（P36 教训的直接应用）。
func TestSubagentParentSurvivesExportImport(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	parent, _ := store.CreateSession()
	child, _ := store.CreateSession()
	_ = store.AppendMessage(child, "user", "子代理任务", "", false)
	_ = store.SetParentSession(child, parent)
	exported, err := store.ExportSessionsJSON()
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if !strings.Contains(string(exported), "parentSessionId") {
		t.Fatal("导出 JSON 应含 parentSessionId")
	}
	store.Close()

	isolatedHome(t)
	store2, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore(2): %v", err)
	}
	defer store2.Close()
	if err := store2.ImportSessionsJSON(exported); err != nil {
		t.Fatalf("Import: %v", err)
	}
	p, err := store2.ParentSessionID(child)
	if err != nil {
		t.Fatalf("ParentSessionID: %v", err)
	}
	if p != parent {
		t.Fatalf("导入后父子关系应保持: %q want %q", p, parent)
	}
}

// TestSubagentIsSingleLevel 单层约束：子代理会话的工具清单里不含 spawn_agent。
//
// 不是「断言基础工具集里没有 spawn」这种同义反复——而是真的跑一次 streamChat，
// 让 mock 网关截获请求体里的 tools 字段，验证父/子会话的工具集差异。
func TestSubagentIsSingleLevel(t *testing.T) {
	setupTestApp(t)
	isolatedHome(t)

	type captured struct {
		mu   sync.Mutex
		body []byte
	}
	cap := &captured{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		cap.mu.Lock()
		cap.body = b
		cap.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	store, _ := NewSessionStore()
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	settings := Settings{
		APIKey: "t", BaseURL: srv.URL, Model: "m", UseGateway: false,
		UseTools: true, SubagentEnabled: true, CompactionEnabled: false,
	}
	ctx.Set("settings", mockSettingsProvider{s: settings})
	ctx.Set("sessionStore", store)
	c := NewChatService(ctx)

	// ① 顶层会话：tools 里应有 spawn_agent
	parent, _ := store.CreateSession()
	_ = store.AppendMessage(parent, "user", "hi", "", false)
	_ = c.streamChat(ctx, parent, []ChatMessage{{Role: "user", Content: "hi"}}, "", "")
	cap.mu.Lock()
	topBody := append([]byte(nil), cap.body...)
	cap.mu.Unlock()
	if !strings.Contains(string(topBody), `"spawn_agent"`) {
		t.Fatalf("顶层会话应拿到 spawn_agent 工具，实际请求体: %s", topBody)
	}

	// ② 标记为子代理会话（DB parent_session_id 非空）
	child, _ := store.CreateSession()
	_ = store.AppendMessage(child, "user", "hi", "", false)
	if err := store.SetParentSession(child, parent); err != nil {
		t.Fatalf("SetParentSession: %v", err)
	}
	_ = c.streamChat(ctx, child, []ChatMessage{{Role: "user", Content: "hi"}}, "", "")
	cap.mu.Lock()
	childBody := append([]byte(nil), cap.body...)
	cap.mu.Unlock()
	if strings.Contains(string(childBody), `"spawn_agent"`) {
		t.Fatalf("子代理会话不应拿到 spawn_agent（单层约束），实际请求体: %s", childBody)
	}
	// 子代理仍应拿到普通工具（read 等），证明不是「一刀切关掉所有工具」
	if !strings.Contains(string(childBody), `"read"`) {
		t.Fatalf("子代理应仍可用普通工具，实际请求体: %s", childBody)
	}
}

// TestSubagentEndToEnd 实机式端到端：spawn → running → 跑完 → done + 结果。
func TestSubagentEndToEnd(t *testing.T) {
	setupTestApp(t) // streamChat 需要 Wails application（发事件）
	isolatedHome(t)
	// 模拟 SSE 网关：返回一段文本
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"CHILD-OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	settings := Settings{
		APIKey: "test", BaseURL: srv.URL, Model: "test-model",
		UseGateway: false, UseTools: false, CompactionEnabled: false,
		SubagentEnabled: true,
	}
	ctx.Set("settings", mockSettingsProvider{s: settings})
	ctx.Set("sessionStore", store)
	c := NewChatService(ctx)
	RegisterSubagentHost(c)
	t.Cleanup(func() { RegisterSubagentHost(nil) })

	parent, _ := store.CreateSession()
	child, err := c.SpawnSubagent(context.Background(), parent, "完成一个简单任务", false)
	if err != nil {
		t.Fatalf("SpawnSubagent: %v", err)
	}
	// 父子关系已建立
	p, err := store.ParentSessionID(child)
	if err != nil || p != parent {
		t.Fatalf("父子关系: %q err=%v", p, err)
	}
	// 初始状态 running
	if st, ok := getSubagent(child); !ok || st.State != "running" {
		t.Fatalf("初始状态应为 running: %+v", st)
	}
	// 等待完成（后台 goroutine）
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if st, ok := getSubagent(child); ok && st.State != "running" {
			if st.State != "done" {
				t.Fatalf("应成功完成，实际 %s: %s", st.State, st.Err)
			}
			if !strings.Contains(st.Result, "CHILD-OK") {
				t.Fatalf("结果应含模型输出: %q", st.Result)
			}
			// 结果查询可用
			m, err := c.SubagentResult(child)
			if err != nil {
				t.Fatalf("SubagentResult: %v", err)
			}
			if settled, _ := m["settled"].(bool); !settled {
				t.Fatal("完成后 settled 应为 true")
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("子代理未在 15s 内完成")
}

// TestSubagentFailurePath 失败路径：网关不可达 → failed。
func TestSubagentFailurePath(t *testing.T) {
	setupTestApp(t)
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	// 指向一个必然失败的地址
	settings := Settings{
		APIKey: "test", BaseURL: "http://127.0.0.1:1/v1", Model: "m",
		UseGateway: false, UseTools: false, CompactionEnabled: false,
		SubagentEnabled: true,
	}
	ctx.Set("settings", mockSettingsProvider{s: settings})
	ctx.Set("sessionStore", store)
	c := NewChatService(ctx)
	RegisterSubagentHost(c)
	t.Cleanup(func() { RegisterSubagentHost(nil) })

	parent, _ := store.CreateSession()
	child, err := c.SpawnSubagent(context.Background(), parent, "任务", false)
	if err != nil {
		t.Fatalf("SpawnSubagent: %v", err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if st, ok := getSubagent(child); ok && st.State != "running" {
			if st.State != "failed" {
				t.Fatalf("应为 failed，实际 %s", st.State)
			}
			if st.Err == "" {
				t.Fatal("失败应带原因")
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("子代理未在 20s 内进入终态")
}

// TestCancelSubagent 取消 → cancelled。
func TestCancelSubagent(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	settings := Settings{
		APIKey: "test", BaseURL: "http://127.0.0.1:1/v1", Model: "m",
		UseGateway: false, UseTools: false, CompactionEnabled: false,
		SubagentEnabled: true,
	}
	ctx.Set("settings", mockSettingsProvider{s: settings})
	ctx.Set("sessionStore", store)
	c := NewChatService(ctx)
	RegisterSubagentHost(c)
	t.Cleanup(func() { RegisterSubagentHost(nil) })

	parent, _ := store.CreateSession()
	child, err := c.SpawnSubagent(context.Background(), parent, "任务", false)
	if err != nil {
		t.Fatalf("SpawnSubagent: %v", err)
	}
	if err := c.CancelSubagent(child); err != nil {
		t.Fatalf("CancelSubagent: %v", err)
	}
	st, _ := getSubagent(child)
	if st.State != "cancelled" {
		t.Fatalf("应为 cancelled，实际 %s", st.State)
	}
}

// TestSubagentUnknownID 未知 ID 报错。
func TestSubagentUnknownID(t *testing.T) {
	c := &ChatService{}
	if _, err := c.SubagentStatus("nope"); err == nil {
		t.Fatal("未知 ID 应报错")
	}
	if _, err := c.SubagentResult("nope"); err == nil {
		t.Fatal("未知 ID 应报错")
	}
	if err := c.CancelSubagent("nope"); err == nil {
		t.Fatal("未知 ID 应报错")
	}
}

// TestSpawnSubagentEmptyPrompt 空任务拒绝。
func TestSpawnSubagentEmptyPrompt(t *testing.T) {
	isolatedHome(t)
	store, _ := NewSessionStore()
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{SubagentEnabled: true}})
	ctx.Set("sessionStore", store)
	c := NewChatService(ctx)
	parent, _ := store.CreateSession()
	if _, err := c.SpawnSubagent(context.Background(), parent, "   ", false); err == nil {
		t.Fatal("空任务应报错")
	}
}

// TestSubagentToolValidation 工具执行体参数校验。
func TestSubagentToolValidation(t *testing.T) {
	// 宿主未注册 → 明确报错（而不是 panic）
	if _, err := execSpawnAgent(context.Background(), ToolCall{Arguments: map[string]any{"prompt": "x"}}, toolExecOpts{}); err == nil {
		t.Fatal("宿主未注册时应报错")
	}
	RegisterSubagentHost(nil)
	t.Cleanup(func() { RegisterSubagentHost(nil) })

	if _, err := execSpawnAgent(context.Background(), ToolCall{Arguments: map[string]any{}}, toolExecOpts{}); err == nil {
		t.Fatal("缺 prompt 应报错")
	}
	if _, err := execAgentStatus(context.Background(), ToolCall{Arguments: map[string]any{}}, toolExecOpts{}); err == nil {
		t.Fatal("缺 id 应报错")
	}
	if _, err := execAgentResult(context.Background(), ToolCall{Arguments: map[string]any{}}, toolExecOpts{}); err == nil {
		t.Fatal("缺 id 应报错")
	}
}

// TestListSubagents 列举父会话的子代理。
func TestListSubagents(t *testing.T) {
	isolatedHome(t)
	store, _ := NewSessionStore()
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{SubagentEnabled: true}})
	ctx.Set("sessionStore", store)
	c := NewChatService(ctx)

	parent, _ := store.CreateSession()
	a, _ := store.CreateSession()
	b, _ := store.CreateSession()
	_ = store.SetParentSession(a, parent)
	_ = store.SetParentSession(b, parent)

	// 直接注册运行时状态（跳过真正跑一轮——那是端到端测试的事）
	subagentRegistry.mu.Lock()
	subagentRegistry.byID = map[string]*subagentState{
		a: {ChildID: a, ParentID: parent, State: "done", CreatedAt: 1},
		b: {ChildID: b, ParentID: parent, State: "running", CreatedAt: 2},
	}
	subagentRegistry.order = []string{a, b}
	subagentRegistry.mu.Unlock()

	list, err := c.ListSubagents(parent)
	if err != nil {
		t.Fatalf("ListSubagents: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("应列出 2 个子代理，实际 %d", len(list))
	}
	// 按创建时间排序
	if list[0]["childId"] != a || list[1]["childId"] != b {
		t.Fatalf("顺序应稳定: %+v", list)
	}
	// 别的父会话的子代理不应出现（另一个父 + 另一个子）
	otherParent, _ := store.CreateSession()
	otherChild, _ := store.CreateSession()
	_ = store.SetParentSession(otherChild, otherParent)
	subagentRegistry.mu.Lock()
	subagentRegistry.byID[otherChild] = &subagentState{ChildID: otherChild, ParentID: otherParent, State: "done"}
	subagentRegistry.order = append(subagentRegistry.order, otherChild)
	subagentRegistry.mu.Unlock()

	list2, _ := c.ListSubagents(parent)
	if len(list2) != 2 {
		t.Fatalf("不应混入其它父会话的子代理，实际 %d", len(list2))
	}
}

// TestSubagentSettledEvent 子代理结束时发给父会话的通知事件（B2a）。
func TestSubagentSettledEvent(t *testing.T) {
	setupTestApp(t)
	col := newCollector(t, "subagent:settled")
	emitSubagentSettled(application.Get(), SubagentSettledEvent{
		ParentSessionID: "parent-1",
		ChildSessionID:  "child-1",
		State:           "done",
		Result:          "任务完成",
	})
	data, ok := col.waitFor("subagent:settled", 3*time.Second)
	if !ok {
		t.Fatal("未收到 subagent:settled 事件")
	}
	ev, ok := data.(SubagentSettledEvent)
	if !ok {
		// Wails 也可能把注册过的事件以 map 形式投递，兼容两种
		m, mok := data.(map[string]any)
		if !mok {
			t.Fatalf("事件负载类型异常: %T", data)
		}
		if m["parentSessionID"] != "parent-1" || m["childSessionID"] != "child-1" || m["state"] != "done" {
			t.Fatalf("事件负载不符: %+v", m)
		}
		return
	}
	if ev.ParentSessionID != "parent-1" || ev.ChildSessionID != "child-1" || ev.State != "done" || ev.Result != "任务完成" {
		t.Fatalf("事件负载不符: %+v", ev)
	}
}

// TestSpawnSubagentCap 每个父会话同时最多 maxRunningSubagentsPerParent 个运行中子代理。
//
// 不真跑 3 个网关请求——直接把注册表状态置为 running，
// 验证配额闸门在「建会话之前」就拦住（不产生孤儿会话）。
func TestSpawnSubagentCap(t *testing.T) {
	isolatedHome(t)
	store, _ := NewSessionStore()
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{SubagentEnabled: true}})
	ctx.Set("sessionStore", store)
	c := NewChatService(ctx)

	parent, _ := store.CreateSession()
	// 造 maxRunningSubagentsPerParent 个 running 状态
	subagentRegistry.mu.Lock()
	subagentRegistry.byID = map[string]*subagentState{}
	subagentRegistry.order = nil
	for i := 0; i < maxRunningSubagentsPerParent; i++ {
		id := parent + "-child-" + string(rune('A'+i))
		subagentRegistry.byID[id] = &subagentState{ChildID: id, ParentID: parent, State: "running"}
		subagentRegistry.order = append(subagentRegistry.order, id)
	}
	subagentRegistry.mu.Unlock()

	before := sessionCount(t, store)
	_, err := c.SpawnSubagent(context.Background(), parent, "第三个任务", false)
	if err == nil {
		t.Fatal("达到配额上限时应报错")
	}
	if !strings.Contains(err.Error(), "上限") {
		t.Fatalf("错误应说明配额原因，实际: %v", err)
	}
	if after := sessionCount(t, store); after != before {
		t.Fatalf("超限时不应创建孤儿会话: before=%d after=%d", before, after)
	}
	// 一个结束后，配额释放（用计数函数验证，不真跑一轮避免测试依赖网关）
	first := parent + "-child-A"
	setSubagentState(first, func(s *subagentState) { s.State = "done" })
	if n := countRunningSubagents(parent); n != maxRunningSubagentsPerParent-1 {
		t.Fatalf("一个结束后运行数应减 1，实际 %d", n)
	}
}

// sessionCount 统计会话总数（测试辅助）。
func sessionCount(t *testing.T, s *SessionStore) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM sessions").Scan(&n); err != nil {
		t.Fatalf("COUNT: %v", err)
	}
	return n
}
