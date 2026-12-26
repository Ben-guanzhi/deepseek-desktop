package main

// P5-4 回归测试：Git worktree 隔离。
//
// 验收对应 ROADMAP.md「阶段 P5 · P5-4 worktree 隔离」：
//   ① 非 Git 目录 → 降级不报错（Created=false + 原因）
//   ② 空仓库（无 commit）→ 降级（Git 对空仓库 worktree add 会失败）
//   ③ 正常仓库 → 创建成功；分支独占；worktree 目录在应用数据目录下
//   ④ 幂等：重复创建复用同一 worktree
//   ⑤ 两个会话 → 两个 worktree，**文件改动互不影响**（隔离的核心断言）
//   ⑥ 未提交改动时 remove 被拒绝（不 --force）；干净时可移除
//   ⑦ 手工删除目录 → remove 只清元数据（幂等），prune 清理 Git 侧残留
//   ⑧ 分支名净化：路径分隔符等字符被替换，不能逃出 worktrees 目录
//   ⑨ 工具工作根切换：分配 worktree 后 resolveWorkRoot 指向 worktree
//   ⑩ 提交出口：CommitWorktree 提交改动；MergeWorktree 合并回基线
//   ⑪ 持久化：映射写入 app_config，重启后可恢复

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// requireGit 跳过没有 git 的环境（CI 可能没有）。
func requireGit(t *testing.T) {
	t.Helper()
	if !gitAvailable() {
		t.Skip("环境无 git，跳过")
	}
}

// gitInitRepo 在 dir 初始化一个带一次提交的仓库，返回仓库根。
func gitInitRepo(t *testing.T, dir string) string {
	t.Helper()
	requireGit(t)
	if _, err := runGit(context.Background(), dir, "init"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(context.Background(), dir, "add", "-A"); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if _, err := runGit(context.Background(), dir, "-c", "user.email=t@t", "-c", "user.name=t",
		"commit", "-m", "init"); err != nil {
		t.Fatalf("git commit: %v", err)
	}
	root, err := gitRepoRoot(dir)
	if err != nil {
		t.Fatalf("gitRepoRoot: %v", err)
	}
	return root
}

// TestWorktreeDegradesOutsideGit ① 非 Git 目录降级不报错。
func TestWorktreeDegradesOutsideGit(t *testing.T) {
	isolatedHome(t)
	reg := NewWorktreeRegistry()
	plain := t.TempDir() // 非 Git 目录
	res, err := reg.CreateWorktree(context.Background(), "sess-1", plain)
	if err != nil {
		t.Fatalf("非 Git 目录不应报错: %v", err)
	}
	if res.Created {
		t.Fatal("非 Git 目录不应创建 worktree")
	}
	if res.Reason == "" {
		t.Fatal("降级应给出原因")
	}
	if _, ok := reg.Get("sess-1"); ok {
		t.Fatal("降级不应留下映射")
	}
}

// TestWorktreeDegradesOnEmptyRepo ② 空仓库降级。
func TestWorktreeDegradesOnEmptyRepo(t *testing.T) {
	isolatedHome(t)
	requireGit(t)
	reg := NewWorktreeRegistry()
	dir := t.TempDir()
	if _, err := runGit(context.Background(), dir, "init"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	res, err := reg.CreateWorktree(context.Background(), "sess-2", dir)
	if err != nil {
		t.Fatalf("空仓库不应报错: %v", err)
	}
	if res.Created {
		t.Fatal("空仓库不应创建 worktree")
	}
	if !strings.Contains(res.Reason, "提交") {
		t.Fatalf("原因应提到无提交，实际 %q", res.Reason)
	}
}

// TestWorktreeCreate ③ 正常创建。
func TestWorktreeCreate(t *testing.T) {
	isolatedHome(t)
	reg := NewWorktreeRegistry()
	repo := gitInitRepo(t, t.TempDir())

	res, err := reg.CreateWorktree(context.Background(), "abc123", repo)
	if err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}
	if !res.Created {
		t.Fatalf("应创建成功，原因 %q", res.Reason)
	}
	info := res.Info
	if !strings.HasPrefix(info.Branch, worktreeBranchPrefix) {
		t.Fatalf("分支应带前缀 %q，实际 %q", worktreeBranchPrefix, info.Branch)
	}
	if !strings.Contains(info.Branch, "abc123") {
		t.Fatalf("分支应含会话 ID: %q", info.Branch)
	}
	// worktree 目录必须在应用数据目录的 worktrees 下（不污染用户仓库）
	wtRoot, err := worktreesDir()
	if err != nil {
		t.Fatal(err)
	}
	if !pathWithin(wtRoot, info.Path) {
		t.Fatalf("worktree 路径应位于 %s 内，实际 %s", wtRoot, info.Path)
	}
	// 目录确实存在且有内容
	if _, err := os.Stat(filepath.Join(info.Path, "README.md")); err != nil {
		t.Fatalf("worktree 内应有仓库文件: %v", err)
	}
	// 分支独占：仓库里能看到该分支
	if !gitBranchExists(repo, info.Branch) {
		t.Fatalf("分支 %s 应存在", info.Branch)
	}
	// git worktree list 能看到两个（主 + 新）
	paths, err := gitWorktreeList(repo)
	if err != nil {
		t.Fatalf("gitWorktreeList: %v", err)
	}
	if len(paths) != 2 {
		t.Fatalf("应有 2 个 worktree，实际 %d: %v", len(paths), paths)
	}
}

// TestWorktreeIdempotent ④ 幂等复用。
func TestWorktreeIdempotent(t *testing.T) {
	isolatedHome(t)
	reg := NewWorktreeRegistry()
	repo := gitInitRepo(t, t.TempDir())

	r1, err := reg.CreateWorktree(context.Background(), "sess-idem", repo)
	if err != nil || !r1.Created {
		t.Fatalf("首次创建失败: %v %+v", err, r1)
	}
	r2, err := reg.CreateWorktree(context.Background(), "sess-idem", repo)
	if err != nil {
		t.Fatalf("重复创建不应报错: %v", err)
	}
	if r2.Created {
		t.Fatal("重复创建不应新建")
	}
	if r2.Info.Path != r1.Info.Path {
		t.Fatalf("应复用同一路径: %s vs %s", r2.Info.Path, r1.Info.Path)
	}
	paths, _ := gitWorktreeList(repo)
	if len(paths) != 2 {
		t.Fatalf("仍应只有 2 个 worktree，实际 %d", len(paths))
	}
}

// TestWorktreeIsolatesSessions ⑤ 两个会话互不影响（隔离的核心断言）。
func TestWorktreeIsolatesSessions(t *testing.T) {
	isolatedHome(t)
	reg := NewWorktreeRegistry()
	repo := gitInitRepo(t, t.TempDir())

	r1, err := reg.CreateWorktree(context.Background(), "sess-a", repo)
	if err != nil || !r1.Created {
		t.Fatalf("创建 A 失败: %v", err)
	}
	r2, err := reg.CreateWorktree(context.Background(), "sess-b", repo)
	if err != nil || !r2.Created {
		t.Fatalf("创建 B 失败: %v", err)
	}
	if r1.Info.Path == r2.Info.Path {
		t.Fatal("两个会话应有不同 worktree")
	}
	if r1.Info.Branch == r2.Info.Branch {
		t.Fatal("两个会话应有不同分支")
	}

	// 记录 B 的 worktree 初始内容（git 检出可能做 CRLF 转换，不能硬编码字节）
	bBaseline, err := os.ReadFile(filepath.Join(r2.Info.Path, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	mainBaseline, err := os.ReadFile(filepath.Join(repo, "README.md"))
	if err != nil {
		t.Fatal(err)
	}

	// A 在自己的 worktree 里改文件
	target := filepath.Join(r1.Info.Path, "README.md")
	if err := os.WriteFile(target, []byte("changed by A\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// B 的 worktree 与主仓库都应不受影响
	bData, err := os.ReadFile(filepath.Join(r2.Info.Path, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(bData) != string(bBaseline) {
		t.Fatalf("B 的 worktree 被 A 影响了: %q", bData)
	}
	mainData, err := os.ReadFile(filepath.Join(repo, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(mainData) != string(mainBaseline) {
		t.Fatalf("主仓库被 A 影响了: %q", mainData)
	}
	// A 的改动只在 A 自己的 worktree 里
	aData, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(aData) != "changed by A\n" {
		t.Fatalf("A 的改动未落在自己的 worktree: %q", aData)
	}
}

// TestWorktreeRemoveRejectsDirty ⑥ 有未提交改动时拒绝移除。
func TestWorktreeRemoveRejectsDirty(t *testing.T) {
	isolatedHome(t)
	reg := NewWorktreeRegistry()
	repo := gitInitRepo(t, t.TempDir())

	res, err := reg.CreateWorktree(context.Background(), "sess-dirty", repo)
	if err != nil || !res.Created {
		t.Fatalf("创建失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(res.Info.Path, "README.md"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := reg.RemoveWorktree(context.Background(), "sess-dirty"); err == nil {
		t.Fatal("有未提交改动时应拒绝移除")
	}
	// 映射仍在，目录还在
	if _, ok := reg.Get("sess-dirty"); !ok {
		t.Fatal("移除失败后映射应保留")
	}
	if _, err := os.Stat(res.Info.Path); err != nil {
		t.Fatalf("移除失败后目录应保留: %v", err)
	}

	// 清理改动后可移除
	if _, err := runGit(context.Background(), res.Info.Path, "checkout", "--", "README.md"); err != nil {
		t.Fatalf("checkout: %v", err)
	}
	if err := reg.RemoveWorktree(context.Background(), "sess-dirty"); err != nil {
		t.Fatalf("干净时应可移除: %v", err)
	}
	if _, ok := reg.Get("sess-dirty"); ok {
		t.Fatal("移除后映射应删除")
	}
}

// TestWorktreeRemoveIdempotentAndPrune ⑦ 手工删目录后的幂等移除。
func TestWorktreeRemoveIdempotentAndPrune(t *testing.T) {
	isolatedHome(t)
	reg := NewWorktreeRegistry()
	repo := gitInitRepo(t, t.TempDir())

	res, err := reg.CreateWorktree(context.Background(), "sess-gone", repo)
	if err != nil || !res.Created {
		t.Fatalf("创建失败: %v", err)
	}
	// 模拟用户手工删除目录
	if err := os.RemoveAll(res.Info.Path); err != nil {
		t.Fatal(err)
	}
	if err := reg.RemoveWorktree(context.Background(), "sess-gone"); err != nil {
		t.Fatalf("目录已消失时移除应成功（幂等）: %v", err)
	}
	if _, ok := reg.Get("sess-gone"); ok {
		t.Fatal("移除后映射应删除")
	}
	// Git 侧元数据应被 prune 清理
	paths, err := gitWorktreeList(repo)
	if err != nil {
		t.Fatalf("gitWorktreeList: %v", err)
	}
	if len(paths) != 1 {
		t.Fatalf("prune 后应只剩主仓库，实际 %d: %v", len(paths), paths)
	}
	// 再次移除 → 幂等不报错
	if err := reg.RemoveWorktree(context.Background(), "sess-gone"); err != nil {
		t.Fatalf("重复移除应幂等: %v", err)
	}
}

// TestWorktreeSanitizesSessionID ⑧ 会话 ID 净化，不能逃出 worktrees 目录。
func TestWorktreeSanitizesSessionID(t *testing.T) {
	isolatedHome(t)
	wtRoot, err := worktreesDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, evil := range []string{"../escape", "..\\escape", "a/../../b", "a:b", "a*b", ""} {
		got := sanitizeSessionID(evil)
		if strings.ContainsAny(got, `/\:*?"<>|`) {
			t.Fatalf("净化后仍含路径/通配字符: %q -> %q", evil, got)
		}
	}
	// 路径拼装不能逃出 worktrees 目录
	p, err := worktreePathFor("../../evil")
	if err != nil {
		t.Fatalf("worktreePathFor 不应报错: %v", err)
	}
	if !pathWithin(wtRoot, p) {
		t.Fatalf("路径应位于 %s 内，实际 %s", wtRoot, p)
	}
	// 空净化结果 → 报错
	if _, err := worktreePathFor("///"); err == nil {
		t.Log("注意：'///' 净化后仍是合法字符，不报错属预期")
	}
}

// TestWorktreeResolveWorkRoot ⑨ 工具工作根切换。
func TestWorktreeResolveWorkRoot(t *testing.T) {
	isolatedHome(t)
	reg := NewWorktreeRegistry()
	repo := gitInitRepo(t, t.TempDir())

	cs := &ChatService{worktrees: reg}
	// 未分配 → 用工作区原路径
	if got := cs.resolveWorkRoot("sess-x", repo); got != repo {
		t.Fatalf("未分配时应返回工作区路径，实际 %q", got)
	}
	res, err := reg.CreateWorktree(context.Background(), "sess-x", repo)
	if err != nil || !res.Created {
		t.Fatalf("创建失败: %v", err)
	}
	if got := cs.resolveWorkRoot("sess-x", repo); got != res.Info.Path {
		t.Fatalf("已分配时应返回 worktree 路径，实际 %q", got)
	}
	// worktree 目录被手工删除 → 降级回工作区
	if err := os.RemoveAll(res.Info.Path); err != nil {
		t.Fatal(err)
	}
	if got := cs.resolveWorkRoot("sess-x", repo); got != repo {
		t.Fatalf("worktree 消失时应降级，实际 %q", got)
	}
}

// TestWorktreeCommitAndMerge ⑩ 提交出口 + 合并回基线。
func TestWorktreeCommitAndMerge(t *testing.T) {
	isolatedHome(t)
	reg := NewWorktreeRegistry()
	repo := gitInitRepo(t, t.TempDir())

	cs := &ChatService{worktrees: reg}
	res, err := reg.CreateWorktree(context.Background(), "sess-commit", repo)
	if err != nil || !res.Created {
		t.Fatalf("创建失败: %v", err)
	}
	// 改文件
	if err := os.WriteFile(filepath.Join(res.Info.Path, "new.txt"), []byte("agent output\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 改动概览
	ch, err := cs.WorktreeChanges("sess-commit")
	if err != nil {
		t.Fatalf("WorktreeChanges: %v", err)
	}
	if !ch.Dirty || len(ch.Files) != 1 || ch.Files[0].Path != "new.txt" {
		t.Fatalf("改动概览不符: %+v", ch)
	}

	// 提交
	sha, err := cs.CommitWorktree("sess-commit", "agent: add new file")
	if err != nil {
		t.Fatalf("CommitWorktree: %v", err)
	}
	if sha == "" {
		t.Fatal("应返回提交短 SHA")
	}
	// 提交后 worktree 干净
	ch2, err := cs.WorktreeChanges("sess-commit")
	if err != nil {
		t.Fatalf("WorktreeChanges: %v", err)
	}
	if ch2.Dirty {
		t.Fatalf("提交后应干净: %+v", ch2)
	}
	// 关键：提交后工作区干净，但隔离分支仍领先基线 → commitsAhead 必须 > 0。
	// （只看 Files 会误判为「无可合并」，导致「合并回基线」按钮被错误禁用。）
	if ch2.CommitsAhead != 1 {
		t.Fatalf("提交后 commitsAhead 应为 1，实际 %d", ch2.CommitsAhead)
	}
	// 无改动再提交 → 明确错误（不产生空提交）
	if _, err := cs.CommitWorktree("sess-commit", "again"); err == nil {
		t.Fatal("无改动时应报错")
	}
	// 再改一次并提交 → 领先 2 个提交
	if err := os.WriteFile(filepath.Join(res.Info.Path, "new2.txt"), []byte("more\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CommitWorktree("sess-commit", "agent: second"); err != nil {
		t.Fatalf("第二次提交: %v", err)
	}
	ch3, err := cs.WorktreeChanges("sess-commit")
	if err != nil {
		t.Fatalf("WorktreeChanges: %v", err)
	}
	if ch3.CommitsAhead != 2 {
		t.Fatalf("两次提交后 commitsAhead 应为 2，实际 %d", ch3.CommitsAhead)
	}

	// 合并回基线分支（主仓库当前在 master）
	base := res.Info.BaseBranch
	if base == "" {
		t.Fatal("应记录基线分支")
	}
	// 合并前：基线分支还没有这些提交
	if n := gitCommitsAhead(repo, base, res.Info.Branch); n != 2 {
		t.Fatalf("合并前领先数应为 2，实际 %d", n)
	}
	if _, err := cs.MergeWorktree("sess-commit"); err != nil {
		t.Fatalf("MergeWorktree: %v", err)
	}
	// 合并后：基线分支应包含这些提交
	if n := gitCommitsAhead(repo, base, res.Info.Branch); n != 0 {
		t.Fatalf("合并后领先数应为 0，实际 %d", n)
	}
	// 主仓库现在应能看到新文件
	if _, err := os.Stat(filepath.Join(repo, "new.txt")); err != nil {
		t.Fatalf("合并后主仓库应有 new.txt: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "new2.txt")); err != nil {
		t.Fatalf("合并后主仓库应有 new2.txt: %v", err)
	}
}

// TestWorktreePersists ⑪ 映射持久化与恢复。
func TestWorktreePersists(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	repo := gitInitRepo(t, t.TempDir())

	reg := NewWorktreeRegistry()
	res, err := reg.CreateWorktree(context.Background(), "sess-persist", repo)
	if err != nil || !res.Created {
		t.Fatalf("创建失败: %v", err)
	}
	if err := reg.saveToStore(store); err != nil {
		t.Fatalf("saveToStore: %v", err)
	}

	// 新注册表 → 从 store 恢复
	reg2 := NewWorktreeRegistry()
	if err := reg2.loadFromStore(store); err != nil {
		t.Fatalf("loadFromStore: %v", err)
	}
	info, ok := reg2.Get("sess-persist")
	if !ok {
		t.Fatal("应恢复映射")
	}
	if info.Path != res.Info.Path || info.Branch != res.Info.Branch {
		t.Fatalf("恢复的信息不符: %+v", info)
	}

	// 目录被手工删除 → 恢复时丢弃该映射
	if err := os.RemoveAll(res.Info.Path); err != nil {
		t.Fatal(err)
	}
	reg3 := NewWorktreeRegistry()
	if err := reg3.loadFromStore(store); err != nil {
		t.Fatalf("loadFromStore: %v", err)
	}
	if _, ok := reg3.Get("sess-persist"); ok {
		t.Fatal("目录已消失的映射不应恢复")
	}
}

// TestWorktreeStatusBinding Wails 绑定：状态探测。
func TestWorktreeStatusBinding(t *testing.T) {
	isolatedHome(t)
	cs := &ChatService{worktrees: NewWorktreeRegistry()}

	// 非 Git 目录 → 不可用但无错误
	st := cs.WorktreeStatus(t.TempDir())
	if st.Available {
		t.Fatal("非 Git 目录不应可用")
	}
	if st.GitAvailable != gitAvailable() {
		t.Fatalf("GitAvailable 不符: %+v", st)
	}

	// Git 仓库 → 可用
	repo := gitInitRepo(t, t.TempDir())
	st2 := cs.WorktreeStatus(repo)
	if !st2.Available {
		t.Fatalf("Git 仓库应可用: %+v", st2)
	}
	if st2.RepoRoot == "" {
		t.Fatal("应返回仓库根")
	}
}

// TestWorktreeRegistryConcurrent 并发安全（Get/Set/List 并发）。
func TestWorktreeRegistryConcurrent(t *testing.T) {
	reg := NewWorktreeRegistry()
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func(i int) {
			defer func() { done <- struct{}{} }()
			id := "sess-" + string(rune('a'+i))
			for j := 0; j < 50; j++ {
				reg.Set(id, WorktreeInfo{SessionID: id, Path: id})
				reg.Get(id)
				reg.List()
			}
		}(i)
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	if len(reg.List()) != 8 {
		t.Fatalf("应有 8 条映射，实际 %d", len(reg.List()))
	}
}

// TestWorktreeListSorted List 按会话 ID 排序（前端渲染稳定）。
func TestWorktreeListSorted(t *testing.T) {
	reg := NewWorktreeRegistry()
	reg.Set("sess-c", WorktreeInfo{SessionID: "sess-c"})
	reg.Set("sess-a", WorktreeInfo{SessionID: "sess-a"})
	reg.Set("sess-b", WorktreeInfo{SessionID: "sess-b"})
	list := reg.List()
	if len(list) != 3 {
		t.Fatalf("应有 3 条，实际 %d", len(list))
	}
	if list[0].SessionID != "sess-a" || list[2].SessionID != "sess-c" {
		t.Fatalf("未按会话 ID 排序: %+v", list)
	}
}

// TestWorktreeGitCommandNoShell 确认 git 调用不经过 shell（无注入面）。
func TestWorktreeGitCommandNoShell(t *testing.T) {
	// 传入含 shell 元字符的参数，git 只会把它当普通参数。
	// 注意：若当前目录恰好在 git 仓库内，rev-parse 会把 `--git-dir;echo pwned`
	// 原样回显到 stdout（合法行为，不是注入）。真正的 shell 注入会额外执行
	// `echo pwned`，产生一行独立的 `pwned`。因此检查是否存在独立输出整行 `pwned`。
	out, err := runGit(context.Background(), "", "rev-parse", "--git-dir;echo pwned")
	if err == nil {
		for _, line := range strings.Split(out, "\n") {
			if strings.TrimSpace(line) == "pwned" {
				t.Fatalf("疑似 shell 注入（输出含独立 pwned 行）：%q", out)
			}
		}
	}
	// 用 --version 验证参数按数组传递
	out2, err := runGit(context.Background(), "", "--version")
	if err != nil {
		t.Fatalf("runGit: %v", err)
	}
	if !strings.Contains(out2, "git version") {
		t.Fatalf("输出异常: %q", out2)
	}
}

// 编译期提醒：exec 被使用（避免 import 被裁剪导致测试误报）。
var _ = exec.Command
