package main

import (
	"testing"
)

// TestUserJourneySmoke 无头模拟用户旅程（GUI 端到端在无头沙箱中不可行，以后端冒烟替代）：
//
//	启动(setup 注册服务) → 发消息(勾选"本次 R1") → 切会话 → 中文搜索 → 备份/恢复。
//
// 覆盖链路：
//  1. setup()：统一上下文注册 settings/sessionStore/chatService（组合性 Phase 5 启动回滚路径）
//  2. 发消息：CreateSession + AppendMessage
//  3. "本次 R1"：隔离上下文(Σiso) + 右偏拦截器(Σinter) 覆盖模型为 deepseek-reasoner，
//     且不泄漏到共享设置（Σiso 两层 ρ/σ 语义）
//  4. 切会话：ListSessions + GetMessages
//  5. 中文搜索："深度思考"(≥3 字符，FTS trigram) / "模型"(2 字符，LIKE 回退)
//  6. 备份/恢复：CreateBackup → ListBackups → DeleteSession(模拟恢复前变更) →
//     RestoreFromBackup → 恢复后数据与搜索可用
func TestUserJourneySmoke(t *testing.T) {
	isolatedHome(t)
	ctx := NewAppContext()
	defer ctx.Close()

	svcs, err := setup(ctx)
	if err != nil {
		t.Fatalf("setup 启动失败: %v", err)
	}
	store := svcs.store

	// --- 步骤 2：发消息（勾选"本次 R1"）---
	s1, err := store.CreateSession()
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := store.AppendMessage(s1, "user", "请解释一下深度思考的原理", "", true); err != nil {
		t.Fatalf("AppendMessage user: %v", err)
	}
	if err := store.AppendMessage(s1, "assistant", "深度思考是一种增强推理能力的模型。", "", false); err != nil {
		t.Fatalf("AppendMessage assistant: %v", err)
	}

	// --- 步骤 2b：验证"本次 R1"仅作用于隔离上下文，不泄漏到共享设置 ---
	// 共享设置（根上下文）：默认模型 deepseek-chat
	shared, err := svcs.chat.settingsService(ctx)
	if err != nil {
		t.Fatalf("settingsService(ctx): %v", err)
	}
	if got := shared.GetSettings().Model; got != defaultModel {
		t.Fatalf("共享设置模型应为默认 %q，实际 %q", defaultModel, got)
	}

	// 隔离层 + 右偏拦截器：本次 R1 覆盖为 deepseek-reasoner（复刻 StreamChatScoped 逻辑）
	iso := ctx.Isolate()
	override := ChatOverride{Model: "deepseek-reasoner"}
	iso.Intercept("settings", func(key string, value any) any {
		base, ok := value.(settingsProvider)
		if !ok {
			return value
		}
		return &scopedSettings{base: base, override: override}
	})
	scoped, err := svcs.chat.settingsService(iso)
	if err != nil {
		t.Fatalf("settingsService(iso): %v", err)
	}
	if got := scoped.GetSettings().Model; got != "deepseek-reasoner" {
		t.Fatalf("本次 R1 应覆盖模型为 deepseek-reasoner，实际 %q", got)
	}
	iso.Close()
	// 隔离层关闭后共享设置不受影响（未泄漏，Σiso 两层 ρ/σ）
	if got := shared.GetSettings().Model; got != defaultModel {
		t.Fatalf("R1 覆盖泄漏到共享设置：模型 %q", got)
	}

	// --- 步骤 3：切会话 ---
	s2, err := store.CreateSession()
	if err != nil {
		t.Fatalf("CreateSession s2: %v", err)
	}
	if err := store.AppendMessage(s2, "user", "如何训练深度学习模型", "", true); err != nil {
		t.Fatalf("AppendMessage s2: %v", err)
	}
	sessions, err := store.ListSessions()
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("切换会话后期望 2 个会话，实际 %d", len(sessions))
	}
	// 切回 s1：GetMessages 应返回 2 条，内容与顺序一致
	msgs, err := store.GetMessages(s1)
	if err != nil {
		t.Fatalf("GetMessages(s1): %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("会话 s1 期望 2 条消息，实际 %d", len(msgs))
	}
	if msgs[0].Content != "请解释一下深度思考的原理" || msgs[1].Content != "深度思考是一种增强推理能力的模型。" {
		t.Fatalf("会话 s1 消息内容与预期不符: %+v", msgs)
	}

	// --- 步骤 4：中文搜索 ---
	// >=3 字符（按 rune）：FTS5 trigram 索引
	res, err := store.SearchMessages("深度思考", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages(深度思考): %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("搜索\"深度思考\"期望 2 条，实际 %d", len(res))
	}
	// <3 字符（中文 2 字词）：LIKE 回退全扫
	res, err = store.SearchMessages("模型", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages(模型): %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("搜索\"模型\"期望 2 条，实际 %d", len(res))
	}

	// --- 步骤 5：备份/恢复 ---
	backupPath, err := store.CreateBackup()
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	backups, err := store.ListBackups()
	if err != nil {
		t.Fatalf("ListBackups: %v", err)
	}
	found := false
	for _, b := range backups {
		if b.Path == backupPath {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("ListBackups 未包含刚创建的备份 %s", backupPath)
	}

	// 模拟"恢复前变更"以验证恢复真正回滚到备份点：删除 s2
	if err := store.DeleteSession(s2); err != nil {
		t.Fatalf("DeleteSession(s2): %v", err)
	}
	sessions, err = store.ListSessions()
	if err != nil {
		t.Fatalf("ListSessions after delete: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("删除 s2 后期望 1 个会话，实际 %d", len(sessions))
	}

	// 恢复备份
	if err := store.RestoreFromBackup(backupPath); err != nil {
		t.Fatalf("RestoreFromBackup: %v", err)
	}

	// 恢复后 s2 应回来（2 个会话）
	sessions, err = store.ListSessions()
	if err != nil {
		t.Fatalf("ListSessions after restore: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("恢复后期望 2 个会话，实际 %d", len(sessions))
	}
	// 恢复后 s1 消息与搜索仍可用
	msgs, err = store.GetMessages(s1)
	if err != nil {
		t.Fatalf("GetMessages(s1) after restore: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("恢复后 s1 期望 2 条消息，实际 %d", len(msgs))
	}
	res, err = store.SearchMessages("深度思考", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages after restore: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("恢复后搜索\"深度思考\"期望 2 条，实际 %d", len(res))
	}
}
