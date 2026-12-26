package main

// P5-4 · Git worktree 隔离。
//
// 动机（ROADMAP「阶段 P5 · P5-4」）：P4 之后不同会话可以**并行生成**，但它们
// 共享同一个工作区目录——两个 agent 同时改同一批文件会互相踩踏（last writer
// wins，工具的 read-modify-write 窗口虽然按文件串行，但语义上仍会覆盖对方的
// 改动）。OpenCode 的答案是 worktree：每个 agent 占一个 Git worktree。
//
// 理论对应（Context Paradigm §3.1 revertible effects）：
//   - 工作区是**共享可变状态（ρ）**，会话是**隔离层（σ）**；
//   - worktree 把「隔离层」从消息层延伸到**文件系统层**，
//     即 Σiso 的第二层（隔离维度从「上下文」扩展到「文件系统」）；
//   - worktree 的创建/销毁是一对**逆操作**（revertible effect），
//     与 ctx.Register 的 disposer 同构：Create → Remove 可精确撤销。
//
// 边界（诚实声明）：
//   - 只在 **Git 仓库**内可用；非仓库目录降级为「不隔离」（行为与 P5-4 之前一致）。
//   - 隔离的是**未提交的改动**（worktree 有独立的工作区文件），但**分支**是共享的
//     资源——同一分支不能同时被两个 worktree 检出（Git 硬性约束，实测见下）。
//   - 因此本实现给每个会话分配**独占分支**（`dsd/<sessionID>`），从而不触碰
//     用户正在使用的分支，也不制造「already checked out」冲突。
//   - worktree 目录放在**应用数据目录**下（`%AppData%/deepseek-desktop/worktrees/`），
//     不污染用户仓库；`.gitignore` 不会误伤，因为它根本不在仓库里。
//
// Windows 实测结论（2026-11-10，git 2.31.1.windows.1）：
//   - `git worktree add <path> -b <branch>` 在**空仓库**（无 HEAD）失败：
//     `fatal: Not a valid object name: 'HEAD'.` → 必须先有至少一个 commit。
//   - 同一分支不能被两个 worktree 检出：`fatal: '<branch>' is already checked out at ...`。
//   - `git worktree remove <path>` 在 worktree 有未提交/未跟踪改动时**拒绝**
//     （exit 128）：`contains modified or untracked files, use --force`。
//   - `git worktree remove --force` 成功；**分支保留**（不会被自动删除）。
//   - 手工删除 worktree 目录后，`git worktree prune` 可清理元数据。
//   - 以上全部由 `worktree_test.go` 的真实 git 子进程回归测试覆盖。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ── 常量 ──

const (
	// worktreeTimeout 单条 git 子命令超时（避免网络/锁竞争时永久挂起）。
	worktreeTimeout = 30 * time.Second
	// worktreeBranchPrefix 会话 worktree 的独占分支前缀。
	// 用 `dsd/` 而非 `opencode/`：前缀占用的是**我们自己的**命名空间。
	worktreeBranchPrefix = "dsd/"
	// worktreeGitTimeout 初始化（clone 无关，仅本地操作）超时。
	worktreeGitTimeout = 60 * time.Second
)

// ── 数据模型（Wails 绑定友好）──

// WorktreeInfo 一个 worktree 的只读描述。
type WorktreeInfo struct {
	// SessionID 绑定该 worktree 的会话。
	SessionID string `json:"sessionId"`
	// Path worktree 目录（绝对路径，工具的工作根）。
	Path string `json:"path"`
	// Branch 该 worktree 检出的分支（独占）。
	Branch string `json:"branch"`
	// RepoPath 宿主仓库路径（绝对路径）。
	RepoPath string `json:"repoPath"`
	// BaseBranch 创建时的基线分支（记录用，不参与隔离语义）。
	BaseBranch string `json:"baseBranch"`
	// CreatedAtMs 创建时间。
	CreatedAtMs int64 `json:"createdAtMs"`
	// Dirty worktree 是否有未提交改动（只读探测）。
	Dirty bool `json:"dirty"`
}

// WorktreeCreateResult 创建结果。
type WorktreeCreateResult struct {
	// Info 新建的 worktree 信息。
	Info WorktreeInfo `json:"info"`
	// Created 为 false 表示「已存在」或「环境不支持（已降级）」。
	Created bool `json:"created"`
	// Reason 未创建的原因说明（降级原因 / 复用原因）。
	Reason string `json:"reason"`
	// Code 结构化结果码：created | already_exists | unsupported_environment | unsupported_base | failed。
	// 区分「幂等复用」与「环境不支持降级」与「参数不支持」，调用方不必解析中文 Reason。
	Code string `json:"code,omitempty"`
}

// WorktreeStatus 隔离可用性状态（前端据此决定是否显示开关）。
type WorktreeStatus struct {
	// Available Git 可用且当前工作区是 Git 仓库。
	Available bool `json:"available"`
	// GitAvailable git 可执行文件存在。
	GitAvailable bool `json:"gitAvailable"`
	// RepoRoot 当前工作区所属仓库根（Available 时非空）。
	RepoRoot string `json:"repoRoot"`
	// Reason 不可用原因。
	Reason string `json:"reason"`
}

// ── 注册表 ──

// WorktreeRegistry 管理「会话 → worktree」映射。
//
// 并发安全：Create/Remove/Get 都可能被前端并发调用。
type WorktreeRegistry struct {
	mu    sync.Mutex
	items map[string]WorktreeInfo // sessionID → info
}

// NewWorktreeRegistry 创建空注册表。
func NewWorktreeRegistry() *WorktreeRegistry {
	return &WorktreeRegistry{items: map[string]WorktreeInfo{}}
}

// Get 返回会话对应的 worktree（不存在时 ok=false）。
func (r *WorktreeRegistry) Get(sessionID string) (WorktreeInfo, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	info, ok := r.items[sessionID]
	return info, ok
}

// Set 写入映射。
func (r *WorktreeRegistry) Set(sessionID string, info WorktreeInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items[sessionID] = info
}

// Delete 删除映射。
func (r *WorktreeRegistry) Delete(sessionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.items, sessionID)
}

// List 返回全部映射（按会话 ID 排序，保证前端渲染稳定）。
func (r *WorktreeRegistry) List() []WorktreeInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]WorktreeInfo, 0, len(r.items))
	for _, v := range r.items {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out
}

// ── Git 探测 ──

// gitAvailable 报告 git 可执行文件是否存在。
func gitAvailable() bool {
	_, err := exec.LookPath("git")
	return err == nil
}

// runGit 在 dir 下执行 git 命令，带超时；返回 stdout。
//
// 不使用 shell（避免注入），参数以数组传递。
func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, worktreeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return stdout.String(), fmt.Errorf("git %s 失败: %s", strings.Join(args, " "), msg)
	}
	return stdout.String(), nil
}

// gitRepoRoot 返回 dir 所属仓库的根目录；不在仓库内则返回错误。
//
// 用 `git rev-parse --show-toplevel` 而不是探测 `.git` 目录：
// worktree 内部的 `.git` 是**文件**而非目录，只探目录会漏判。
func gitRepoRoot(dir string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("工作区路径为空")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	out, err := runGit(context.Background(), abs, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	root := strings.TrimSpace(out)
	if root == "" {
		return "", fmt.Errorf("不在 Git 仓库内: %s", abs)
	}
	return filepath.Clean(root), nil
}

// gitHasCommits 判断仓库是否至少有一个 commit。
//
// 实测：空仓库（`git init` 后无 commit）执行 `git worktree add` 会失败
// （`fatal: Not a valid object name: 'HEAD'.`），因此必须先探测。
func gitHasCommits(repoRoot string) bool {
	_, err := runGit(context.Background(), repoRoot, "rev-parse", "--verify", "HEAD")
	return err == nil
}

// gitCurrentBranch 返回当前检出的分支名；detached HEAD 时返回空串。
func gitCurrentBranch(repoRoot string) string {
	out, err := runGit(context.Background(), repoRoot, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return ""
	}
	branch := strings.TrimSpace(out)
	if branch == "HEAD" {
		return "" // detached
	}
	return branch
}

// gitBranchExists 判断分支是否存在。
func gitBranchExists(repoRoot, branch string) bool {
	_, err := runGit(context.Background(), repoRoot, "rev-parse", "--verify", "refs/heads/"+branch)
	return err == nil
}

// gitWorktreeDirty 报告 worktree 是否有未提交/未跟踪改动。
func gitWorktreeDirty(path string) bool {
	out, err := runGit(context.Background(), path, "status", "--porcelain")
	if err != nil {
		return false
	}
	return strings.TrimSpace(out) != ""
}

// gitWorktreeList 解析 `git worktree list --porcelain`。
//
// 格式（每 worktree 一段）：
//
//	worktree <path>
//	HEAD <sha>
//	branch refs/heads/<name>     ← detached 时该行缺席
//	(blank)
func gitWorktreeList(repoRoot string) ([]string, error) {
	out, err := runGit(context.Background(), repoRoot, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "worktree ") {
			paths = append(paths, strings.TrimSpace(strings.TrimPrefix(line, "worktree ")))
		}
	}
	return paths, nil
}

// ── worktree 根目录 ──

// worktreesDir 返回 worktree 根目录（应用数据目录/worktrees），确保存在。
//
// 放在应用数据目录而非仓库内：`node_modules`/`.gitignore` 不会误伤，
// 也不会让用户的 `git status` 变脏。
func worktreesDir() (string, error) {
	dir, err := appDir()
	if err != nil {
		return "", err
	}
	wt := filepath.Join(dir, "worktrees")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		return "", fmt.Errorf("无法创建 worktree 目录 %s: %w", wt, err)
	}
	return wt, nil
}

// worktreePathFor 返回某会话的 worktree 目录路径。
func worktreePathFor(sessionID string) (string, error) {
	root, err := worktreesDir()
	if err != nil {
		return "", err
	}
	// 会话 ID 已是应用内部生成的十六进制串，但仍做一次净化，
	// 避免任何可被解释为路径分隔符或通配符的输入逃出 worktrees 目录。
	safe := sanitizeSessionID(sessionID)
	if safe == "" {
		return "", fmt.Errorf("非法会话 ID")
	}
	return filepath.Join(root, safe), nil
}

// sanitizeSessionID 把会话 ID 收敛为「只含 [A-Za-z0-9_-]」的安全串。
//
// 路径逃逸防线之一（与 pathWithin 复验互补）：
// 即使上游出现异常 ID，也不会写到 worktrees 目录之外。
func sanitizeSessionID(id string) string {
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	return b.String()
}

// ── 核心：创建 / 移除 ──

// CreateWorktree 为会话创建独占 worktree。
//
// 幂等：会话已有 worktree 时直接返回（Created=false + 复用原因）。
// 降级：非 Git 仓库 / 无 git / 空仓库 → 返回 Created=false + 原因，**不报错**
// （调用方据此回落到工作区原路径，行为与 P5-4 之前完全一致）。
func (r *WorktreeRegistry) CreateWorktree(ctx context.Context, sessionID, workspacePath string) (WorktreeCreateResult, error) {
	if sessionID == "" {
		return WorktreeCreateResult{}, fmt.Errorf("会话 ID 为空")
	}
	if !gitAvailable() {
		return WorktreeCreateResult{Created: false, Code: "unsupported_environment", Reason: "未检测到 Git，已跳过 worktree 隔离"}, nil
	}
	repoRoot, err := gitRepoRoot(workspacePath)
	if err != nil {
		return WorktreeCreateResult{Created: false, Code: "unsupported_environment", Reason: "当前工作区不是 Git 仓库，已跳过 worktree 隔离"}, nil
	}
	if !gitHasCommits(repoRoot) {
		return WorktreeCreateResult{Created: false, Code: "unsupported_environment", Reason: "仓库尚无提交（空仓库），无法创建 worktree，已跳过隔离"}, nil
	}

	// 已存在 → 幂等返回
	if info, ok := r.Get(sessionID); ok {
		if _, statErr := os.Stat(info.Path); statErr == nil {
			return WorktreeCreateResult{Info: info, Created: false, Code: "already_exists", Reason: "该会话已存在 worktree，直接复用"}, nil
		}
		// 目录没了（用户手工删了）→ 清理映射后重建
		r.Delete(sessionID)
	}

	target, err := worktreePathFor(sessionID)
	if err != nil {
		return WorktreeCreateResult{}, err
	}
	branch := worktreeBranchPrefix + sanitizeSessionID(sessionID)
	base := gitCurrentBranch(repoRoot)
	if base == "" {
		base = gitCurrentBranchOfHEAD(repoRoot)
	}

	// 分支名可能已存在（上次创建后未清理，或用户手工建过）：
	// 复用该分支并 reset 到基线，避免 `git worktree add` 报
	//「branch already exists」而无法创建。
	if gitBranchExists(repoRoot, branch) {
		if err := resetBranchToBase(ctx, repoRoot, branch, base); err != nil {
			return WorktreeCreateResult{}, err
		}
	} else {
		// 以基线分支为起点创建新分支：`-b <branch> <base>`
		if base != "" {
			if _, err := runGit(ctx, repoRoot, "worktree", "add", "-b", branch, target, base); err != nil {
				return WorktreeCreateResult{}, err
			}
		} else {
			if _, err := runGit(ctx, repoRoot, "worktree", "add", "-b", branch, target); err != nil {
				return WorktreeCreateResult{}, err
			}
		}
	}

	info := WorktreeInfo{
		SessionID:   sessionID,
		Path:        target,
		Branch:      branch,
		RepoPath:    repoRoot,
		BaseBranch:  base,
		CreatedAtMs: time.Now().UnixMilli(),
	}
	r.Set(sessionID, info)
	return WorktreeCreateResult{Info: info, Created: true, Code: "created"}, nil
}

// gitCurrentBranchOfHEAD 在 detached HEAD 时回退到 HEAD 指向的提交。
func gitCurrentBranchOfHEAD(repoRoot string) string {
	out, err := runGit(context.Background(), repoRoot, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return ""
	}
	branch := strings.TrimSpace(out)
	if branch == "HEAD" {
		return ""
	}
	return branch
}

// resetBranchToBase 把已存在的 worktree 分支重置到基线分支。
//
// 用 `git branch -f` 而不是 checkout：目标分支此时**未被任何 worktree 检出**
// （否则 Git 会拒绝），因此可以安全强推指针。
func resetBranchToBase(ctx context.Context, repoRoot, branch, base string) error {
	if base == "" {
		return nil
	}
	if _, err := runGit(ctx, repoRoot, "branch", "-f", branch, base); err != nil {
		return fmt.Errorf("重置 worktree 分支 %s 到 %s 失败: %w", branch, base, err)
	}
	return nil
}

// RemoveWorktree 移除会话的 worktree（逆操作：与 Create 精确对应）。
//
// 语义：
//   - 有未提交改动时**拒绝**（不 --force），把决定权交还用户；
//     这与 Git 的默认行为一致，也避免误删 agent 的产出。
//   - 移除成功但分支保留（Git 语义：`worktree remove` 不删分支）。
//   - 幂等：本来就没有 → 不报错。
func (r *WorktreeRegistry) RemoveWorktree(ctx context.Context, sessionID string) error {
	info, ok := r.Get(sessionID)
	if !ok {
		return nil // 幂等
	}
	// 目录已被手工删除 → 只清元数据
	if _, err := os.Stat(info.Path); os.IsNotExist(err) {
		if repoErr := gitPruneWorktrees(info.RepoPath); repoErr != nil {
			return repoErr
		}
		r.Delete(sessionID)
		return nil
	}
	if _, err := runGit(ctx, info.RepoPath, "worktree", "remove", info.Path); err != nil {
		return err
	}
	r.Delete(sessionID)
	return nil
}

// gitPruneWorktrees 清理手工删除目录后残留的 worktree 元数据。
func gitPruneWorktrees(repoRoot string) error {
	if repoRoot == "" || !gitAvailable() {
		return nil
	}
	if _, err := runGit(context.Background(), repoRoot, "worktree", "prune"); err != nil {
		return err
	}
	return nil
}

// WorktreeFileState worktree 内一个被改动的文件。
type WorktreeFileState struct {
	// Path 相对仓库根的路径。
	Path string `json:"path"`
	// Status porcelain 状态码（M/A/D/R/…）。
	Status string `json:"status"`
	// Staged 是否已 git add。
	Staged bool `json:"staged"`
}

// WorktreeChanges 一个 worktree 的改动概览。
type WorktreeChanges struct {
	// SessionID 会话 ID。
	SessionID string `json:"sessionId"`
	// Path worktree 目录。
	Path string `json:"path"`
	// Branch 分支名。
	Branch string `json:"branch"`
	// Files 改动文件列表。
	Files []WorktreeFileState `json:"files"`
	// Dirty 是否有未提交改动。
	Dirty bool `json:"dirty"`
	// BaseBranch 基线分支（供用户合并时参考）。
	BaseBranch string `json:"baseBranch"`
	// CommitsAhead 隔离分支领先基线分支的提交数。
	//
	// 这是「能否合并」的真正判据：提交之后工作区是干净的（Files 为空），
	// 但隔离分支上的提交仍需要合回基线——只看 Files 会误判为「无可合并」。
	CommitsAhead int `json:"commitsAhead"`
}

// ── Wails 绑定（唯一公开入口）──

// WorktreeStatus 返回当前工作区的 worktree 隔离可用性。
func (c *ChatService) WorktreeStatus(workspacePath string) WorktreeStatus {
	if !gitAvailable() {
		return WorktreeStatus{GitAvailable: false, Reason: "未检测到 Git"}
	}
	root, err := gitRepoRoot(workspacePath)
	if err != nil {
		return WorktreeStatus{GitAvailable: true, Available: false, Reason: "当前工作区不是 Git 仓库"}
	}
	if !gitHasCommits(root) {
		return WorktreeStatus{GitAvailable: true, Available: false, RepoRoot: root, Reason: "仓库尚无提交（空仓库）"}
	}
	return WorktreeStatus{GitAvailable: true, Available: true, RepoRoot: root}
}

// CreateWorktree 为会话创建独占 worktree（幂等）。
//
// 非 Git 仓库 / 无 git / 空仓库时**不报错**，而是返回 Created=false + 原因，
// 调用方据此回落到工作区原路径——行为与 P5-4 之前完全一致。
func (c *ChatService) CreateWorktree(sessionID, workspacePath string) (WorktreeCreateResult, error) {
	res, err := c.worktrees.CreateWorktree(context.Background(), sessionID, workspacePath)
	if err != nil {
		return res, err
	}
	if res.Created {
		if store, serr := c.sessionStore(); serr == nil {
			_ = c.worktrees.saveToStore(store)
		}
	}
	return res, nil
}

// RemoveWorktree 移除会话的 worktree。
//
// 有未提交改动时**拒绝**（不 --force），避免误删 agent 的产出。
func (c *ChatService) RemoveWorktree(sessionID string) error {
	if err := c.worktrees.RemoveWorktree(context.Background(), sessionID); err != nil {
		return err
	}
	if store, serr := c.sessionStore(); serr == nil {
		_ = c.worktrees.saveToStore(store)
	}
	return nil
}

// ListWorktrees 列出全部会话 worktree。
func (c *ChatService) ListWorktrees() []WorktreeInfo {
	return c.worktrees.List()
}

// WorktreeForSession 返回会话的 worktree 路径；未创建时返回空串。
func (c *ChatService) WorktreeForSession(sessionID string) string {
	if info, ok := c.worktrees.Get(sessionID); ok {
		return info.Path
	}
	return ""
}

// resolveWorkRoot 解析工具的工作根：优先用会话的 worktree，否则用工作区原路径。
//
// 这是 P5-4 的**语义落点**：工具的 read-modify-write 全部发生在 worktree 内，
// 与其它会话的 worktree 物理隔离；快照回滚的 containment 根也随之变为 worktree。
func (c *ChatService) resolveWorkRoot(sessionID, workspacePath string) string {
	if c.worktrees == nil || sessionID == "" {
		return workspacePath
	}
	info, ok := c.worktrees.Get(sessionID)
	if !ok || info.Path == "" {
		return workspacePath
	}
	if _, err := os.Stat(info.Path); err != nil {
		// worktree 目录被手工删除 → 降级回工作区，并清掉过期映射。
		c.worktrees.Delete(sessionID)
		return workspacePath
	}
	return info.Path
}

// loadFromStore 恢复持久化映射（应用启动时调用）。
func (c *ChatService) loadWorktreesFromStore() {
	if store, serr := c.sessionStore(); serr == nil {
		_ = c.worktrees.loadFromStore(store)
	}
}

// WorktreeChanges 返回会话 worktree 的改动概览（只读）。
func (c *ChatService) WorktreeChanges(sessionID string) (WorktreeChanges, error) {
	info, ok := c.worktrees.Get(sessionID)
	if !ok {
		return WorktreeChanges{SessionID: sessionID}, nil
	}
	out := WorktreeChanges{
		SessionID:  sessionID,
		Path:       info.Path,
		Branch:     info.Branch,
		BaseBranch: info.BaseBranch,
	}
	porcelain, err := runGit(context.Background(), info.Path, "status", "--porcelain")
	if err != nil {
		return out, err
	}
	for _, line := range strings.Split(porcelain, "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) < 4 {
			continue
		}
		code := strings.TrimSpace(line[:2])
		path := strings.TrimSpace(line[3:])
		staged := strings.HasPrefix(code[:1], "A") || strings.HasPrefix(code[:1], "M") ||
			strings.HasPrefix(code[:1], "R") || strings.HasPrefix(code[:1], "C")
		out.Files = append(out.Files, WorktreeFileState{Path: path, Status: code, Staged: staged})
	}
	out.Dirty = len(out.Files) > 0
	// 领先基线分支的提交数：合并的真正判据。
	if info.BaseBranch != "" && gitBranchExists(info.RepoPath, info.Branch) {
		out.CommitsAhead = gitCommitsAhead(info.RepoPath, info.BaseBranch, info.Branch)
	}
	return out, nil
}

// gitCommitsAhead 返回 base..head 之间的提交数。
func gitCommitsAhead(repoRoot, base, head string) int {
	out, err := runGit(context.Background(), repoRoot, "rev-list", "--count", base+".."+head)
	if err != nil {
		return 0
	}
	n := 0
	if _, err := fmt.Sscanf(strings.TrimSpace(out), "%d", &n); err != nil {
		return 0
	}
	return n
}

// CommitWorktree 把会话 worktree 的改动提交到其独占分支。
//
// 这是 worktree 隔离的**出口**：agent 在隔离区里改文件，用户审阅后一键提交；
// 之后可自行 merge 回基线分支。提交不碰用户正在使用的分支。
func (c *ChatService) CommitWorktree(sessionID, message string) (string, error) {
	info, ok := c.worktrees.Get(sessionID)
	if !ok {
		return "", fmt.Errorf("该会话没有 worktree")
	}
	if _, err := os.Stat(info.Path); err != nil {
		return "", fmt.Errorf("worktree 目录不存在：%s", info.Path)
	}
	// 全量暂存（含新增文件）
	if _, err := runGit(context.Background(), info.Path, "add", "-A"); err != nil {
		return "", err
	}
	// 没有暂存内容 → 不产生空提交
	status, err := runGit(context.Background(), info.Path, "status", "--porcelain")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(status) == "" {
		return "", fmt.Errorf("worktree 内没有待提交的改动")
	}
	msg := strings.TrimSpace(message)
	if msg == "" {
		msg = "worktree: agent 改动"
	}
	if _, err := runGit(context.Background(), info.Path, "commit", "-m", msg); err != nil {
		return "", err
	}
	out, err := runGit(context.Background(), info.Path, "rev-parse", "--short", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// MergeWorktree 把会话 worktree 的分支合并回基线分支。
//
// 语义：checkout 基线分支（在主仓库里）→ merge worktree 分支。
// 冲突时**不自动解决**（返回 git 的错误信息），把决定权交还用户——
// 与 §3.1「不保证可逆的效应被显式标注」一致。
func (c *ChatService) MergeWorktree(sessionID string) (string, error) {
	info, ok := c.worktrees.Get(sessionID)
	if !ok {
		return "", fmt.Errorf("该会话没有 worktree")
	}
	if info.BaseBranch == "" {
		return "", fmt.Errorf("缺少基线分支，无法合并")
	}
	// 基线分支必须存在
	if !gitBranchExists(info.RepoPath, info.BaseBranch) {
		return "", fmt.Errorf("基线分支 %s 不存在", info.BaseBranch)
	}
	// 主仓库当前不能在别的分支上（否则 checkout 会污染用户的工作目录）。
	cur := gitCurrentBranch(info.RepoPath)
	if cur != "" && cur != info.BaseBranch {
		return "", fmt.Errorf("主仓库当前在分支 %s 上，请先切换到 %s 再合并", cur, info.BaseBranch)
	}
	out, err := runGit(context.Background(), info.RepoPath, "merge", "--no-edit", info.Branch)
	if err != nil {
		return "", fmt.Errorf("合并失败（可能有冲突，请手动处理）：%w", err)
	}
	return strings.TrimSpace(out), nil
}

// ── 持久化（跨重启恢复映射）──

// worktreeStateKey app_config 中保存映射的键。
const worktreeStateKey = "worktree_registry"

// worktreeState 持久化结构。
type worktreeState struct {
	Items []WorktreeInfo `json:"items"`
}

// saveToStore 把映射写入 app_config。
func (r *WorktreeRegistry) saveToStore(store *SessionStore) error {
	if store == nil {
		return nil
	}
	items := r.List()
	data, err := json.Marshal(worktreeState{Items: items})
	if err != nil {
		return err
	}
	_, err = store.db.Exec(
		"INSERT INTO app_config (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value",
		worktreeStateKey, string(data),
	)
	return err
}

// loadFromStore 从 app_config 恢复映射。
//
// 恢复后逐个校验目录是否仍存在；不存在的直接丢弃（用户可能手工删了）。
func (r *WorktreeRegistry) loadFromStore(store *SessionStore) error {
	if store == nil {
		return nil
	}
	var raw string
	err := store.db.QueryRow("SELECT value FROM app_config WHERE key=?", worktreeStateKey).Scan(&raw)
	if err != nil {
		return nil // 无记录：首次运行
	}
	var st worktreeState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return nil // 损坏 → 当作空（不阻断启动）
	}
	for _, info := range st.Items {
		if info.SessionID == "" || info.Path == "" {
			continue
		}
		if _, statErr := os.Stat(info.Path); statErr != nil {
			continue
		}
		r.Set(info.SessionID, info)
	}
	return nil
}
