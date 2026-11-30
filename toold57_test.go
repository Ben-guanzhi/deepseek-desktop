package main

// D5 create_worktree + D7 present 交付物回归测试。

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ─────────────── D5 create_worktree ───────────────

// newWorktreeToolHarness 建一个真实 git 仓库 + 带回调的工具选项。
func newWorktreeToolHarness(t *testing.T) (store *SessionStore, sid, repoDir string, o toolExecOpts) {
	t.Helper()
	isolatedHome(t)
	s, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	id, err := s.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	gitInit := exec.Command("git", "init", repo)
	if out, gerr := gitInit.CombinedOutput(); gerr != nil {
		t.Fatalf("git init: %v %s", gerr, out)
	}
	cfg := exec.Command("git", "-C", repo, "config", "user.email", "t@t")
	_ = cfg.Run()
	cfg2 := exec.Command("git", "-C", repo, "config", "user.name", "t")
	_ = cfg2.Run()
	_ = os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hello"), 0o644)
	commit := exec.Command("git", "-C", repo, "add", ".")
	if out, gerr := commit.CombinedOutput(); gerr != nil {
		t.Fatalf("git add: %v %s", gerr, out)
	}
	commit2 := exec.Command("git", "-C", repo, "commit", "-m", "init")
	if out, gerr := commit2.CombinedOutput(); gerr != nil {
		t.Fatalf("git commit: %v %s", gerr, out)
	}
	return s, id, repo, toolExecOpts{
		sessionID: id,
		store:     s,
	}
}

func TestCreateWorktreeToolCreatesAndIsolates(t *testing.T) {
	store, sid, repo, base := newWorktreeToolHarness(t)
	// 共享一个 ChatService 实例（registry 状态跨两次调用保持——幂等的前提）
	ctx := NewAppContext()
	t.Cleanup(func() { ctx.Close() })
	ctx.Set("sessionStore", store)
	cs := &ChatService{ctx: ctx, runs: NewRunRegistry(1), worktrees: NewWorktreeRegistry(), hooks: NewHookRegistry()}
	o := base
	o.createWorktree = func() (WorktreeCreateResult, error) {
		return cs.CreateWorktree(sid, repo)
	}

	out, err := execCreateWorktree(context.Background(), ToolCall{Name: "create_worktree", Arguments: map[string]any{}}, o, repo)
	if err != nil {
		t.Fatalf("execCreateWorktree: %v", err)
	}
	if !strings.Contains(out, "worktree 已就绪") || !strings.Contains(out, "分支：") {
		t.Fatalf("结果应包含路径与分支信息: %q", out)
	}
	// 幂等：再次创建 → 复用（同一 ChatService，registry 有记录）
	out2, err := execCreateWorktree(context.Background(), ToolCall{Name: "create_worktree", Arguments: map[string]any{}}, o, repo)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if !strings.Contains(out2, "已存在") {
		t.Fatalf("第二次应幂等返回复用: %q", out2)
	}
	// base 参数不支持 → 如实告知
	out3, err := execCreateWorktree(context.Background(), ToolCall{Name: "create_worktree", Arguments: map[string]any{
		"base": "some-branch",
	}}, o, repo)
	if err != nil || !strings.Contains(out3, "不支持指定 base") {
		t.Fatalf("base 参数应如实告知不支持: %v %q", err, out3)
	}
	// 清理：删除 worktree（恢复隔离前状态）
	_ = cs.RemoveWorktree(sid)
}

// ─────────────── D7 present ───────────────

func TestPresentValidatesAndPersists(t *testing.T) {
	store, sid := newGoalHarness(t)
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "out.md"), []byte("# 报告"), 0o644)

	var delivered []Deliverable
	o := toolExecOpts{
		sessionID:      sid,
		store:          store,
		onDeliverables: func(items []Deliverable) { delivered = items; _ = store.SetDeliverables(sid, items) },
	}

	// 未存在的文件 → 错误（present 只声明已存在的）
	out, err := execPresent(ToolCall{Arguments: map[string]any{
		"files": []any{map[string]any{"path": filepath.Join(dir, "missing.md"), "description": "不存在"}},
	}}, o, dir)
	if err != nil {
		t.Fatalf("execPresent: %v", err)
	}
	if !strings.Contains(out, "不存在") {
		t.Fatalf("缺失文件应报错: %q", out)
	}
	// 正常声明
	out, err = execPresent(ToolCall{Arguments: map[string]any{
		"files": []any{
			map[string]any{"path": filepath.Join(dir, "out.md"), "description": "分析报告"},
		},
	}}, o, dir)
	if err != nil {
		t.Fatalf("execPresent 2: %v", err)
	}
	if !strings.Contains(out, "已声明 1 个交付文件") {
		t.Fatalf("应确认声明: %q", out)
	}
	// 越界路径 → 拒绝（错误文本含「路径越界」）
	out, err = execPresent(ToolCall{Arguments: map[string]any{
		"files": []any{map[string]any{"path": "C:/Windows/system32/config", "description": ""}},
	}}, o, dir)
	if err != nil {
		t.Fatalf("越界: %v", err)
	}
	if !strings.Contains(out, "越界") {
		t.Fatalf("越界路径应被拒（文本含「路径越界」）: %q", out)
	}
	// 持久化往返
	items, err := store.GetDeliverables(sid)
	if err != nil {
		t.Fatalf("GetDeliverables: %v", err)
	}
	if len(items) != 1 || items[0].Path != filepath.Join(dir, "out.md") || items[0].Description != "分析报告" {
		t.Fatalf("交付物应持久化: %+v", items)
	}
	// delivered 回调也收到
	if len(delivered) != 1 {
		t.Fatalf("onDeliverables 回调应被调用: %+v", delivered)
	}
}

func TestPresentMissingArgs(t *testing.T) {
	o := toolExecOpts{sessionID: "s", onDeliverables: func([]Deliverable) {}}
	if _, err := execPresent(ToolCall{Arguments: map[string]any{}}, o, ""); err == nil {
		t.Fatal("缺 files 应报错")
	}
	if _, err := execPresent(ToolCall{Arguments: map[string]any{"files": []any{}}}, o, ""); err == nil {
		t.Fatal("空 files 应报错")
	}
}
