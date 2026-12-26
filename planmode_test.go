package main

// 计划模式（GAP_PLAN A6）回归测试。
//
// 覆盖：
//   1. v11→v12 迁移：旧库补 plan_mode 列、版本推进、既有数据不丢
//   2. SetPlanMode/planModeOf 往返
//   3. **导出/导入保真**（P36 的教训：新会话级状态必须同步导出导入）
//   4. 指引注入：开启时注入、关闭时不注入
//   5. exit_plan_mode 的参数校验（必须 # 标题开头）
//   6. exit_plan_mode 在非计划模式下报错
//   7. 工具仅在计划模式开启时被加入工具集
//   8. firstMarkdownHeading
//   9. 审阅回填通道

import (
	"context"
	"strings"
	"testing"
)

// TestSchemaMigrationV11ToV12 旧库补 plan_mode 列，数据不丢。
func TestSchemaMigrationV11ToV12(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	sid, _ := store.CreateSession()
	_ = store.AppendMessage(sid, "user", "迁移前的消息", "", false)
	store.Close()

	dir, _ := appDir()
	dbPath := dir + string('/') + "sessions" + string('/') + "sessions.db"
	db, err := openTestDB(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_, _ = db.Exec("DROP TRIGGER IF EXISTS trg_sessions_meta_revision")
	if _, err := db.Exec("ALTER TABLE sessions DROP COLUMN plan_mode"); err != nil {
		db.Close()
		t.Fatalf("DROP COLUMN: %v", err)
	}
	if _, err := db.Exec("UPDATE schema_version SET version=11 WHERE version=?", currentSchemaVersion); err != nil {
		db.Close()
		t.Fatalf("降级版本号: %v", err)
	}
	db.Close()

	store2, err := NewSessionStore()
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer store2.Close()

	if !columnExists(store2.db, "sessions", "plan_mode") {
		t.Fatal("v11→v12 迁移后应存在 plan_mode 列")
	}
	msgs, err := store2.GetMessages(sid)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != "迁移前的消息" {
		t.Fatalf("迁移后既有消息应保留: %+v", msgs)
	}
	var ver int
	if err := store2.db.QueryRow("SELECT version FROM schema_version LIMIT 1").Scan(&ver); err != nil {
		t.Fatalf("version: %v", err)
	}
	if ver != currentSchemaVersion {
		t.Fatalf("迁移后版本应为 %d，实际 %d", currentSchemaVersion, ver)
	}
	// 历史会话默认关闭
	on, err := planModeOf(store2.db, sid)
	if err != nil {
		t.Fatalf("planModeOf: %v", err)
	}
	if on {
		t.Fatal("历史会话的计划模式应为关闭")
	}
}

// TestSetPlanModeRoundTrip 开关往返 + 缓存一致。
func TestSetPlanModeRoundTrip(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	sid, _ := store.CreateSession()

	on, err := planModeOf(store.db, sid)
	if err != nil || on {
		t.Fatalf("新会话应为关闭: on=%v err=%v", on, err)
	}
	if err := store.SetPlanMode(sid, true); err != nil {
		t.Fatalf("SetPlanMode(true): %v", err)
	}
	on, err = planModeOf(store.db, sid)
	if err != nil || !on {
		t.Fatalf("开启后应为 true: on=%v err=%v", on, err)
	}
	// 从 Session 模型也能读到
	ses, err := store.GetSession(sid)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if !ses.PlanMode {
		t.Fatal("GetSession 应读出 planMode=true")
	}
	if err := store.SetPlanMode(sid, false); err != nil {
		t.Fatalf("SetPlanMode(false): %v", err)
	}
	on, _ = planModeOf(store.db, sid)
	if on {
		t.Fatal("关闭后应为 false")
	}
}

// TestPlanModeSurvivesExportImport 导出/导入保真（P36 教训的直接应用）。
func TestPlanModeSurvivesExportImport(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	sid, _ := store.CreateSession()
	_ = store.AppendMessage(sid, "user", "内容", "", false)
	if err := store.SetPlanMode(sid, true); err != nil {
		t.Fatalf("SetPlanMode: %v", err)
	}
	exported, err := store.ExportSessionsJSON()
	if err != nil {
		t.Fatalf("ExportSessionsJSON: %v", err)
	}
	if !strings.Contains(string(exported), "planMode") {
		t.Fatal("导出 JSON 应含 planMode 字段")
	}
	store.Close()

	isolatedHome(t)
	store2, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore(2): %v", err)
	}
	defer store2.Close()
	if err := store2.ImportSessionsJSON(exported); err != nil {
		t.Fatalf("ImportSessionsJSON: %v", err)
	}
	on, err := planModeOf(store2.db, sid)
	if err != nil {
		t.Fatalf("planModeOf: %v", err)
	}
	if !on {
		t.Fatal("导入后计划模式应保持开启")
	}
}

// TestPlanGuidanceInjected 开启时注入、关闭时不注入。
func TestPlanGuidanceInjected(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	sid, _ := store.CreateSession()

	ctx := NewAppContext()
	ctx.Register("sessionStore", store, nil, nil)
	c := &ChatService{ctx: ctx}
	if g := c.sessionPlanGuidance(sid); g != "" {
		t.Fatalf("关闭时不应注入指引: %q", g)
	}
	if err := store.SetPlanMode(sid, true); err != nil {
		t.Fatalf("SetPlanMode: %v", err)
	}
	g := c.sessionPlanGuidance(sid)
	if !strings.Contains(g, "计划模式") || !strings.Contains(g, "exit_plan_mode") {
		t.Fatalf("开启时应注入指引: %q", g)
	}
}

// TestExitPlanModeValidation 参数校验：必须 # 标题开头的 markdown。
func TestExitPlanModeValidation(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	sid, _ := store.CreateSession()
	_ = store.SetPlanMode(sid, true)

	for name, plan := range map[string]string{
		"empty":     "",
		"noHeading": "just some text without a heading",
		"badPrefix": "##not-a-heading",
	} {
		_, err := execExitPlanMode(context.Background(), sid, store, nil, ToolCall{
			ID: "x", Name: "exit_plan_mode", Arguments: map[string]any{"plan": plan},
		})
		if err == nil {
			t.Errorf("%s: 应被拒绝", name)
		}
	}
}

// TestExitPlanModeRequiresPlanMode 非计划模式下不可用。
func TestExitPlanModeRequiresPlanMode(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	sid, _ := store.CreateSession()
	// 未开启计划模式
	_, err = execExitPlanMode(context.Background(), sid, store, nil, ToolCall{
		ID: "x", Name: "exit_plan_mode", Arguments: map[string]any{"plan": "# 计划\n\n步骤"},
	})
	if err == nil {
		t.Fatal("非计划模式下应报错")
	}
	if !strings.Contains(err.Error(), "仅在计划模式") {
		t.Fatalf("错误应说明仅在计划模式可用: %v", err)
	}
}

// TestExitPlanModeToolAdmittedOnlyWhenActive 工具集按状态条件包含。
func TestExitPlanModeToolAdmittedOnlyWhenActive(t *testing.T) {
	base := ToolDefinition()
	hasExit := func(defs []map[string]any) bool {
		for _, d := range defs {
			fn, _ := d["function"].(map[string]any)
			if n, _ := fn["name"].(string); n == "exit_plan_mode" {
				return true
			}
		}
		return false
	}
	if hasExit(base) {
		t.Fatal("默认工具集不应包含 exit_plan_mode（计划模式关闭）")
	}
	// 模拟计划模式下的追加逻辑
	withPlan := append(base, toolFunction("exit_plan_mode", "d", map[string]any{}, []string{"plan"}))
	if !hasExit(withPlan) {
		t.Fatal("计划模式下应包含 exit_plan_mode")
	}
}

// TestFirstMarkdownHeading 取第一个 # 标题。
func TestFirstMarkdownHeading(t *testing.T) {
	cases := map[string]string{
		"# 标题\n\n正文":       "标题",
		"前言\n\n## 第二个标题":   "第二个标题",
		"   # 带前导空格（不算标题）": "",
		"没有标题":             "",
		"#no-space（不是标题）":  "",
	}
	for in, want := range cases {
		if got := firstMarkdownHeading(in); got != want {
			t.Errorf("firstMarkdownHeading(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestPlanReviewRegistryRoundtrip 审阅回填通道（不经 UI，直接模拟前端回填）。
func TestPlanReviewRegistryRoundtrip(t *testing.T) {
	id, err := genID()
	if err != nil {
		t.Fatal(err)
	}
	ch := make(chan planReviewResult, 1)
	planReviewRegistry.mu.Lock()
	if planReviewRegistry.pending == nil {
		planReviewRegistry.pending = map[string]chan planReviewResult{}
	}
	planReviewRegistry.pending[id] = ch
	planReviewRegistry.mu.Unlock()

	// 模拟前端回填
	c := &ChatService{}
	c.RespondPlanReview(id, false, "请补充回滚方案")

	select {
	case res := <-ch:
		if res.Approved {
			t.Fatal("应为未批准")
		}
		if res.Feedback != "请补充回滚方案" {
			t.Fatalf("反馈不符: %q", res.Feedback)
		}
	default:
		t.Fatal("回填未到达")
	}

	// 回填后注册表应清理
	planReviewRegistry.mu.Lock()
	_, still := planReviewRegistry.pending[id]
	planReviewRegistry.mu.Unlock()
	if still {
		t.Fatal("回填后应清理注册表")
	}
}
