package main

// agent teams（GAP_PLAN B2b）回归测试。
//
// 覆盖：
//   1. 参数解析（对象数组 / 字符串数组 / 各种错误）
//   2. 共享目标注入与成员 prompt 构造
//   3. 端到端：mock SSE → 团队创建 → 有界并发 → 全部 settle → 汇总（按 Seq 顺序）
//   4. 汇总确定性：完成顺序与任务顺序不同时，结果仍按 Seq
//   5. 部分失败：一个成员失败 → partial + failedCount
//   6. 取消：pending/running 成员全部 cancelled，团队 cancelled
//   7. 单层约束：团队成员（子代理）看不到 team_create
//   8. 上限：超过 maxTeamMembers 拒绝
//   9. 终态 first-wins：取消不被后续失败覆盖
//  10. 事件：team:settled 载荷
//  11. 工具执行体的参数校验

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// teamTestHarness 构造可跑真实 streamChat 的服务（mock SSE 网关）。
// tweak 可选：在创建 ChatService 前改写设置（例如 UseTools=true 以捕获 tools 字段）。
func teamTestHarness(t *testing.T, handler http.HandlerFunc, tweak ...func(*Settings)) (*ChatService, *SessionStore) {
	t.Helper()
	setupTestApp(t)
	isolatedHome(t)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := NewAppContext()
	t.Cleanup(func() { ctx.Close() })
	settings := Settings{
		APIKey: "test", BaseURL: srv.URL, Model: "test-model",
		UseGateway: false, UseTools: false, CompactionEnabled: false,
		TeamEnabled: true,
	}
	for _, fn := range tweak {
		fn(&settings)
	}
	ctx.Set("settings", mockSettingsProvider{s: settings})
	ctx.Set("sessionStore", store)
	c := NewChatService(ctx)
	RegisterTeamHost(c)
	RegisterSubagentHost(c)
	t.Cleanup(func() { RegisterTeamHost(nil); RegisterSubagentHost(nil) })
	return c, store
}

// sseHandler 返回一段文本增量然后结束。
func sseHandler(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n", body)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}
}

// resetTeamRegistries 清空全局注册表（测试间隔离）。
func resetTeamRegistries() {
	subagentRegistry.mu.Lock()
	subagentRegistry.byID = map[string]*subagentState{}
	subagentRegistry.order = nil
	subagentRegistry.mu.Unlock()
	subagentSettleHooks.mu.Lock()
	subagentSettleHooks.hooks = map[string][]func(subagentState){}
	subagentSettleHooks.mu.Unlock()
	teamRegistry.mu.Lock()
	teamRegistry.byID = map[string]*teamState{}
	teamRegistry.order = nil
	teamRegistry.mu.Unlock()
}

// waitTeamSettled 等团队全部成员 settle（不依赖 team.state，直接看成员）。
func waitTeamSettled(t *testing.T, teamID string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if allTeamMembersSettled(teamID) {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("团队 %s 未在 %v 内全部 settle", teamID, timeout)
}

// ─────────────── 1. 参数解析 ───────────────

func TestParseTeamTasks(t *testing.T) {
	tasks, err := parseTeamTasks([]any{
		map[string]any{"label": "前端", "prompt": "改 UI"},
		map[string]any{"prompt": "改 API"},
		"写测试",
	})
	if err != nil {
		t.Fatalf("parseTeamTasks: %v", err)
	}
	if len(tasks) != 3 {
		t.Fatalf("应有 3 个任务，实际 %d", len(tasks))
	}
	if tasks[0].Label != "前端" || tasks[0].Prompt != "改 UI" {
		t.Fatalf("第 1 个解析错误: %+v", tasks[0])
	}
	if tasks[1].Label != "" || tasks[1].Prompt != "改 API" {
		t.Fatalf("第 2 个解析错误: %+v", tasks[1])
	}
	if tasks[2].Prompt != "写测试" {
		t.Fatalf("第 3 个解析错误: %+v", tasks[2])
	}
}

func TestParseTeamTasksErrors(t *testing.T) {
	cases := []struct {
		name string
		raw  any
	}{
		{"非数组", "not an array"},
		{"空数组", []any{}},
		{"对象缺 prompt", []any{map[string]any{"label": "x"}}},
		{"空字符串元素", []any{"   "}},
		{"不支持的元素类型", []any{42}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseTeamTasks(tc.raw); err == nil {
				t.Fatal("应报错")
			}
		})
	}
	// []map[string]any 也要支持（绑定层可能这么解）
	if _, err := parseTeamTasks([]map[string]any{{"prompt": "ok"}}); err != nil {
		t.Fatalf("[]map 形式应支持: %v", err)
	}
}

// ─────────────── 2. 共享目标注入 ───────────────

func TestBuildTeamMemberPrompt(t *testing.T) {
	p := buildTeamMemberPrompt("重构登录模块", "后端", "改 API", 3)
	for _, want := range []string{"重构登录模块", "后端", "改 API", "共 3 位", "只专注"} {
		if !strings.Contains(p, want) {
			t.Fatalf("成员 prompt 应含 %q，实际: %s", want, p)
		}
	}
}

// ─────────────── 3. 端到端 ───────────────

func TestTeamEndToEnd(t *testing.T) {
	resetTeamRegistries()
	var mu sync.Mutex
	hits := 0
	c, store := teamTestHarness(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		sseHandler("团队结果")(w, r)
	})
	parent, _ := store.CreateSession()

	tasks := []TeamTask{
		{Label: "甲", Prompt: "任务一"},
		{Label: "乙", Prompt: "任务二"},
		{Label: "丙", Prompt: "任务三"},
	}
	teamID, err := c.CreateTeam(context.Background(), parent, "共享目标", tasks)
	if err != nil {
		t.Fatalf("CreateTeam: %v", err)
	}
	// 立即返回；初始状态 running
	st, err := c.TeamStatus(teamID)
	if err != nil {
		t.Fatalf("TeamStatus: %v", err)
	}
	if st["state"] != "running" {
		t.Fatalf("初始状态应为 running，实际 %v", st["state"])
	}
	if st["memberCount"] != 3 {
		t.Fatalf("应有 3 个成员，实际 %v", st["memberCount"])
	}

	waitTeamSettled(t, teamID, 20*time.Second)

	res, err := c.TeamResults(teamID)
	if err != nil {
		t.Fatalf("TeamResults: %v", err)
	}
	if settled, _ := res["settled"].(bool); !settled {
		t.Fatal("全员 settle 后 settled 应为 true")
	}
	if res["state"] != "done" {
		t.Fatalf("应全部成功 → done，实际 %v（failedCount=%v）", res["state"], res["failedCount"])
	}
	results, _ := res["results"].([]TeamMemberResult)
	if len(results) != 3 {
		t.Fatalf("汇总应有 3 条，实际 %d", len(results))
	}
	for i, r := range results {
		if r.Seq != i || r.Label != tasks[i].Label {
			t.Fatalf("汇总顺序应按 Seq/任务顺序，第 %d 条: %+v", i, r)
		}
		if !strings.Contains(r.Result, "团队结果") {
			t.Fatalf("第 %d 条结果应含模型输出: %+v", i, r)
		}
	}
	// 每个成员都是真实子会话，父子关系在 DB 里
	for _, r := range results {
		p, err := store.ParentSessionID(r.ChildID)
		if err != nil || p != parent {
			t.Fatalf("成员 %s 的父会话应为 %s，实际 %q err=%v", r.ChildID, parent, p, err)
		}
	}
	mu.Lock()
	n := hits
	mu.Unlock()
	if n != 3 {
		t.Fatalf("应有 3 次模型请求，实际 %d", n)
	}
}

// ─────────────── 4. 汇总确定性（完成顺序 ≠ 任务顺序）───────────────

func TestTeamAggregationIsDeterministic(t *testing.T) {
	resetTeamRegistries()
	// 让第一个请求慢、后面的快：完成顺序与 Seq 相反。
	var mu sync.Mutex
	n := 0
	c, store := teamTestHarness(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		idx := n
		mu.Unlock()
		if idx == 1 {
			time.Sleep(300 * time.Millisecond)
		}
		sseHandler(fmt.Sprintf("结果%d", idx))(w, r)
	})
	parent, _ := store.CreateSession()
	teamID, err := c.CreateTeam(context.Background(), parent, "目标", []TeamTask{
		{Label: "A", Prompt: "一"}, {Label: "B", Prompt: "二"},
	})
	if err != nil {
		t.Fatalf("CreateTeam: %v", err)
	}
	waitTeamSettled(t, teamID, 20*time.Second)
	res, _ := c.TeamResults(teamID)
	results, _ := res["results"].([]TeamMemberResult)
	if len(results) != 2 {
		t.Fatalf("应有 2 条，实际 %d", len(results))
	}
	// 无论谁先完成，Seq 0 一定是「A」，Seq 1 一定是「B」
	if results[0].Seq != 0 || results[0].Label != "A" || results[1].Seq != 1 || results[1].Label != "B" {
		t.Fatalf("汇总顺序应稳定按 Seq: %+v", results)
	}
}

// ─────────────── 5. 部分失败 ───────────────

func TestTeamPartialFailure(t *testing.T) {
	resetTeamRegistries()
	// 让某个成员的请求失败（500）。用请求计数决定谁失败。
	var mu sync.Mutex
	n := 0
	c, store := teamTestHarness(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		idx := n
		mu.Unlock()
		if idx == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
			return
		}
		sseHandler("ok")(w, r)
	})
	parent, _ := store.CreateSession()
	teamID, err := c.CreateTeam(context.Background(), parent, "目标", []TeamTask{
		{Label: "A", Prompt: "一"}, {Label: "B", Prompt: "二"},
	})
	if err != nil {
		t.Fatalf("CreateTeam: %v", err)
	}
	waitTeamSettled(t, teamID, 20*time.Second)
	res, _ := c.TeamResults(teamID)
	if res["state"] != "partial" {
		t.Fatalf("有一个失败 → partial，实际 %v", res["state"])
	}
	if failed, _ := res["failedCount"].(int); failed != 1 {
		t.Fatalf("failedCount 应为 1，实际 %v", failed)
	}
}

// ─────────────── 6. 取消 ───────────────

func TestTeamCancel(t *testing.T) {
	resetTeamRegistries()
	// 不挂住 HTTP handler（httptest.Server.Close 会等所有 handler 返回，
	// 若 handler 阻塞在 r.Context().Done()，取消后连接未必立刻断开 → 测试挂死）。
	// 用一个「慢但会返回」的 handler 保证取消时仍有成员在跑。
	c, store := teamTestHarness(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(3 * time.Second)
		sseHandler("ok")(w, r)
	})
	parent, _ := store.CreateSession()
	teamID, err := c.CreateTeam(context.Background(), parent, "目标", []TeamTask{
		{Label: "A", Prompt: "一"}, {Label: "B", Prompt: "二"},
		{Label: "C", Prompt: "三"}, {Label: "D", Prompt: "四"},
	})
	if err != nil {
		t.Fatalf("CreateTeam: %v", err)
	}
	// 等调度器至少启动前 2 个
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if countTeamRunning(teamID) >= maxConcurrentTeamMembers {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := c.CancelTeam(teamID); err != nil {
		t.Fatalf("CancelTeam: %v", err)
	}
	st, _ := c.TeamStatus(teamID)
	if st["state"] != "cancelled" {
		t.Fatalf("团队应为 cancelled，实际 %v", st["state"])
	}
	// 全部成员终态，且没有被后续 failed 覆盖（first-wins）
	res, _ := c.TeamResults(teamID)
	results, _ := res["results"].([]TeamMemberResult)
	for _, r := range results {
		if r.State != "cancelled" {
			t.Fatalf("成员应为 cancelled（first-wins），实际 %s: %+v", r.State, r)
		}
	}
	// 等一会儿，确认没有成员被 goroutine 的失败路径改写
	time.Sleep(400 * time.Millisecond)
	for _, r := range results {
		st2, _ := getSubagent(r.ChildID)
		if st2.State != "cancelled" {
			t.Fatalf("取消后状态被覆盖: %+v", st2)
		}
	}
}

// ─────────────── 7. 单层约束 ───────────────

func TestTeamMembersAreSingleLevel(t *testing.T) {
	resetTeamRegistries()
	// 用 capture 网关截获请求体，验证团队成员的工具清单里没有 team_create。
	// 必须 UseTools=true：否则请求体里根本没有 tools 字段，断言是空洞的。
	var mu sync.Mutex
	var bodies [][]byte
	c, store := teamTestHarness(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		sseHandler("ok")(w, r)
	}, func(s *Settings) { s.UseTools = true })
	parent, _ := store.CreateSession()
	teamID, err := c.CreateTeam(context.Background(), parent, "目标", []TeamTask{
		{Label: "A", Prompt: "一"},
	})
	if err != nil {
		t.Fatalf("CreateTeam: %v", err)
	}
	waitTeamSettled(t, teamID, 20*time.Second)
	mu.Lock()
	got := append([][]byte(nil), bodies...)
	mu.Unlock()
	if len(got) == 0 {
		t.Fatal("应至少捕获一次请求体")
	}
	// 先证明请求体里确实有工具清单（否则下面的断言没有意义）
	if !strings.Contains(string(got[0]), `"tools"`) {
		t.Fatalf("请求体应含 tools 字段: %s", got[0])
	}
	for _, b := range got {
		if strings.Contains(string(b), `"team_create"`) {
			t.Fatalf("团队成员（子代理）不应拿到 team_create: %s", b)
		}
		if strings.Contains(string(b), `"spawn_agent"`) {
			t.Fatalf("团队成员（子代理）不应拿到 spawn_agent: %s", b)
		}
	}
}

// ─────────────── 8. 上限 / 参数校验 ───────────────

func TestTeamMemberLimit(t *testing.T) {
	resetTeamRegistries()
	c, store := teamTestHarness(t, sseHandler("ok"))
	parent, _ := store.CreateSession()
	tasks := make([]TeamTask, maxTeamMembers+1)
	for i := range tasks {
		tasks[i] = TeamTask{Prompt: fmt.Sprintf("任务%d", i)}
	}
	if _, err := c.CreateTeam(context.Background(), parent, "目标", tasks); err == nil {
		t.Fatal("超过成员上限应报错")
	}
	if _, err := c.CreateTeam(context.Background(), parent, "", []TeamTask{{Prompt: "x"}}); err == nil {
		t.Fatal("空目标应报错")
	}
	if _, err := c.CreateTeam(context.Background(), parent, "目标", nil); err == nil {
		t.Fatal("空任务列表应报错")
	}
	// 中途失败（第 2 个任务为空）不应留下 pending 成员泄漏
	_, err := c.CreateTeam(context.Background(), parent, "目标", []TeamTask{
		{Label: "A", Prompt: "有效"}, {Label: "B", Prompt: "   "},
	})
	if err == nil {
		t.Fatal("第 2 个任务为空应报错")
	}
	subagentRegistry.mu.RLock()
	leaked := 0
	for _, s := range subagentRegistry.byID {
		if s.State == "pending" || s.State == "running" {
			leaked++
		}
	}
	subagentRegistry.mu.RUnlock()
	if leaked != 0 {
		t.Fatalf("创建失败后不应留下 pending/running 成员，实际 %d 个", leaked)
	}
}

// ─────────────── 9. 终态 first-wins ───────────────

func TestFinalizeSubagentFirstWins(t *testing.T) {
	resetTeamRegistries()
	subagentRegistry.mu.Lock()
	subagentRegistry.byID["x"] = &subagentState{ChildID: "x", ParentID: "p", State: "running", Notify: false}
	subagentRegistry.mu.Unlock()
	finalizeSubagent("x", "cancelled", "取消", "")
	finalizeSubagent("x", "failed", "稍后的失败", "")
	st, _ := getSubagent("x")
	if st.State != "cancelled" || st.Err != "取消" {
		t.Fatalf("first-wins 应保持 cancelled，实际 %+v", st)
	}
}

// ─────────────── 10. 事件 ───────────────

func TestTeamSettledEvent(t *testing.T) {
	setupTestApp(t)
	col := newCollector(t, "team:settled")
	emitTeamSettled(application.Get(), TeamSettledEvent{
		ParentSessionID: "p", TeamID: "t", State: "done", MemberCount: 3, FailedCount: 0,
	})
	data, ok := col.waitFor("team:settled", 3*time.Second)
	if !ok {
		t.Fatal("未收到 team:settled 事件")
	}
	switch ev := data.(type) {
	case TeamSettledEvent:
		if ev.TeamID != "t" || ev.State != "done" || ev.MemberCount != 3 {
			t.Fatalf("事件负载不符: %+v", ev)
		}
	case map[string]any:
		if ev["teamID"] != "t" || ev["state"] != "done" {
			t.Fatalf("事件负载不符: %+v", ev)
		}
	default:
		t.Fatalf("事件负载类型异常: %T", data)
	}
}

// ─────────────── 11. 工具执行体 ───────────────

func TestTeamToolValidation(t *testing.T) {
	resetTeamRegistries()
	RegisterTeamHost(nil)
	RegisterSubagentHost(nil)
	t.Cleanup(func() { RegisterTeamHost(nil); RegisterSubagentHost(nil) })

	if _, err := execTeamCreate(context.Background(), ToolCall{Arguments: map[string]any{}}, toolExecOpts{}); err == nil {
		t.Fatal("宿主未注册/缺 goal 应报错")
	}
	c, store := teamTestHarness(t, sseHandler("ok"))
	_ = store
	RegisterTeamHost(c)
	parent, _ := store.CreateSession()

	if _, err := execTeamCreate(context.Background(), ToolCall{Arguments: map[string]any{"goal": "g"}}, toolExecOpts{sessionID: parent}); err == nil {
		t.Fatal("缺 tasks 应报错")
	}
	if _, err := execTeamStatus(context.Background(), ToolCall{Arguments: map[string]any{}}, toolExecOpts{sessionID: parent}); err == nil {
		t.Fatal("缺 id 应报错")
	}
	if _, err := execTeamResults(context.Background(), ToolCall{Arguments: map[string]any{}}, toolExecOpts{sessionID: parent}); err == nil {
		t.Fatal("缺 id 应报错")
	}
	if _, err := execTeamCancel(context.Background(), ToolCall{Arguments: map[string]any{}}, toolExecOpts{sessionID: parent}); err == nil {
		t.Fatal("缺 id 应报错")
	}
}

// TestTeamCreateToolReturnsConciseResult bounded output：不塞任务全文。
func TestTeamCreateToolReturnsConciseResult(t *testing.T) {
	resetTeamRegistries()
	c, store := teamTestHarness(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(3 * time.Second)
		sseHandler("ok")(w, r)
	})
	parent, _ := store.CreateSession()
	out, err := execTeamCreate(context.Background(), ToolCall{Arguments: map[string]any{
		"goal":  "很长的共享目标",
		"tasks": []any{map[string]any{"label": "A", "prompt": "一个非常非常长的任务描述ABCDEFGHIJKLMNOPQRSTUVWXYZ"}},
	}}, toolExecOpts{sessionID: parent})
	if err != nil {
		t.Fatalf("execTeamCreate: %v", err)
	}
	if strings.Contains(out, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
		t.Fatal("工具结果不应回显任务全文（bounded output）")
	}
	if !strings.Contains(out, "team_status") || !strings.Contains(out, "team_results") {
		t.Fatalf("工具结果应给出取结果的指针，实际: %s", out)
	}
	// 清理：取消掉挂住的团队，避免泄漏 goroutine
	teamRegistry.mu.RLock()
	ids := append([]string(nil), teamRegistry.order...)
	teamRegistry.mu.RUnlock()
	for _, id := range ids {
		_ = c.CancelTeam(id)
	}
}
