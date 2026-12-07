package main

// P3-2 / P3-3 回归测试：项目信任、AGENTS.md 分层指引、Prompt 模板。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ─────────────── P3-2 项目信任 ───────────────

// TestTrustDecisionPersisted 决策按规范化路径持久化（Windows 大小写不敏感）。
func TestTrustDecisionPersisted(t *testing.T) {
	dir := t.TempDir()
	// 全局隔离：trust.json 在 appDir 下
	isolatedHome(t)

	if _, ok := loadTrustStore().Decision(dir); ok {
		t.Fatal("未决策时不应有记录")
	}
	if err := TrustWorkspace(dir, true); err != nil {
		t.Fatalf("TrustWorkspace: %v", err)
	}
	trusted, ok := loadTrustStore().Decision(dir)
	if !ok || !trusted {
		t.Fatalf("应记录为已信任: trusted=%v ok=%v", trusted, ok)
	}

	// 大小写/分隔符变体应命中同一决策
	if isWindows() {
		variant := strings.ToUpper(filepath.ToSlash(dir))
		if v, ok := loadTrustStore().Decision(variant); !ok || !v {
			t.Fatalf("大小写变体应命中同一决策: v=%v ok=%v", v, ok)
		}
	}

	// 拒绝后翻转为 false
	if err := TrustWorkspace(dir, false); err != nil {
		t.Fatalf("TrustWorkspace(false): %v", err)
	}
	if trusted, _ := loadTrustStore().Decision(dir); trusted {
		t.Fatal("应翻转为未信任")
	}
}

// TestIsWorkspaceTrusted 判定链：已决策 > 默认策略；空目录不涉及。
func TestIsWorkspaceTrusted(t *testing.T) {
	isolatedHome(t)
	if !IsWorkspaceTrusted("") {
		t.Fatal("空目录（无文件访问）应视为受信任")
	}
	dir := t.TempDir()
	if IsWorkspaceTrusted(dir) {
		t.Fatal("未决策的目录默认不应受信任（default=ask）")
	}
	if err := TrustWorkspace(dir, true); err != nil {
		t.Fatal(err)
	}
	if !IsWorkspaceTrusted(dir) {
		t.Fatal("信任决策后应通过")
	}
}

// ─────────────── P3-3 AGENTS.md ───────────────

// writeAgentsFile 在 dir 下写 AGENTS.md。
func writeAgentsFile(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, agentsFileName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestAgentsCollectionNearestFirst 收集顺序：越靠近工作区越靠前。
func TestAgentsCollectionNearestFirst(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "packages", "web")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	writeAgentsFile(t, root, "root rules")
	writeAgentsFile(t, sub, "web rules")

	files := collectAgentsFiles(sub, 5)
	if len(files) != 2 {
		t.Fatalf("应收集 2 个文件，实际 %d: %v", len(files), files)
	}
	if !strings.HasSuffix(files[0], filepath.Join("packages", "web", agentsFileName)) {
		t.Fatalf("最近的应在前，实际 %v", files)
	}
	if !strings.HasSuffix(files[1], agentsFileName) {
		t.Fatalf("第二个应是根目录的，实际 %v", files)
	}
}

// TestAgentsGuidanceContent 指引包含各文件内容与来源路径。
func TestAgentsGuidanceContent(t *testing.T) {
	root := t.TempDir()
	writeAgentsFile(t, root, "- 运行 bun typecheck")
	g := agentsGuidance(root, nil)
	if !strings.Contains(g, "项目指引") || !strings.Contains(g, "运行 bun typecheck") {
		t.Fatalf("指引应含标题与正文: %q", g)
	}
	if !strings.Contains(g, agentsFileName) {
		t.Fatalf("指引应标明来源路径: %q", g)
	}
}

// TestAgentsEmptyDirNoGuidance 无 AGENTS.md 时返回空串（注入逻辑零变化）。
func TestAgentsEmptyDirNoGuidance(t *testing.T) {
	dir := t.TempDir()
	if g := agentsGuidance(dir, nil); g != "" {
		t.Fatalf("无文件应返回空串，实际 %q", g)
	}
	// 空文件也应跳过
	writeAgentsFile(t, dir, "   \n  ")
	if g := agentsGuidance(dir, nil); g != "" {
		t.Fatalf("空文件应被跳过，实际 %q", g)
	}
}

// TestAgentsOversizedSkipped 超大 AGENTS.md 被跳过（不撑爆上下文）。
func TestAgentsOversizedSkipped(t *testing.T) {
	dir := t.TempDir()
	huge := strings.Repeat("x", 3<<20) // > 2MiB
	writeAgentsFile(t, dir, huge)
	if files := collectAgentsFiles(dir, 5); len(files) != 0 {
		t.Fatalf("超大文件应被跳过，实际 %v", files)
	}
}

// ─────────────── A3：instruction globs ───────────────

// TestInstructionGlobBasic glob 命中的文件被追加到指引（AGENTS.md 之后）。
func TestInstructionGlobBasic(t *testing.T) {
	dir := t.TempDir()
	writeAgentsFile(t, dir, "agents rules")
	docs := filepath.Join(dir, "docs")
	if err := os.MkdirAll(docs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docs, "conventions.md"), []byte("docs rules"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := agentsGuidance(dir, []string{"docs/*.md"})
	if !strings.Contains(g, "agents rules") || !strings.Contains(g, "docs rules") {
		t.Fatalf("两份指引都应出现: %q", g)
	}
	// AGENTS.md 应在前（更具体）
	if strings.Index(g, "agents rules") > strings.Index(g, "docs rules") {
		t.Fatalf("AGENTS.md 应排在 glob 命中之前: %q", g)
	}
}

// TestInstructionGlobNested 支持 ** 递归匹配。
func TestInstructionGlobNested(t *testing.T) {
	dir := t.TempDir()
	// 三层深度
	nested := filepath.Join(dir, "spec", "api", "v1")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "contract.md"), []byte("deep"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 零目录段：spec/*.md 也应被 **/ 匹配（与 doublestar 语义一致）
	if err := os.WriteFile(filepath.Join(dir, "spec", "top.md"), []byte("top"), 0o600); err != nil {
		t.Fatal(err)
	}
	files := collectInstructionFiles(dir, []string{"spec/**/*.md"}, 5)
	if len(files) != 2 {
		t.Fatalf("** 应同时命中零段与深层，实际 %v", files)
	}
}

// TestInstructionGlobDoubleStarTail `dir/**` 收集该目录下全部文件。
func TestInstructionGlobDoubleStarTail(t *testing.T) {
	dir := t.TempDir()
	deep := filepath.Join(dir, "docs", "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		filepath.Join(dir, "docs", "root.md"),
		filepath.Join(deep, "leaf.md"),
	} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files := collectInstructionFiles(dir, []string{"docs/**"}, 5)
	if len(files) != 2 {
		t.Fatalf("docs/** 应收集全部文件，实际 %v", files)
	}
}

// TestInstructionGlobDeterministicOrder 同一配置的命中顺序稳定（字典序）。
func TestInstructionGlobDeterministicOrder(t *testing.T) {
	dir := t.TempDir()
	docs := filepath.Join(dir, "docs")
	if err := os.MkdirAll(docs, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"b.md", "a.md", "c.md"} {
		if err := os.WriteFile(filepath.Join(docs, n), []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	first := collectInstructionFiles(dir, []string{"docs/*.md"}, 5)
	second := collectInstructionFiles(dir, []string{"docs/*.md"}, 5)
	if len(first) != 3 {
		t.Fatalf("应命中 3 个，实际 %v", first)
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("顺序应稳定: %v vs %v", first, second)
		}
	}
	// 字典序：a < b < c
	if !strings.HasSuffix(first[0], "a.md") || !strings.HasSuffix(first[2], "c.md") {
		t.Fatalf("应按字典序: %v", first)
	}
}

// TestInstructionGlobSharedBudget glob 与 AGENTS.md 共用 5 个文件预算。
func TestInstructionGlobSharedBudget(t *testing.T) {
	root := t.TempDir()
	// 造 3 层 AGENTS.md（吃掉 3 个预算）
	cur := root
	for i := 0; i < 3; i++ {
		writeAgentsFile(t, cur, "rules")
		cur = filepath.Join(cur, "sub")
		if err := os.MkdirAll(cur, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	docs := filepath.Join(cur, "docs")
	if err := os.MkdirAll(docs, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"1.md", "2.md", "3.md"} {
		if err := os.WriteFile(filepath.Join(docs, n), []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	g := agentsGuidance(cur, []string{"docs/*.md"})
	// 5 个预算：3 个 AGENTS.md + 2 个 glob 文件
	if strings.Count(g, "### ") != 5 {
		t.Fatalf("应注入 5 份（3 AGENTS + 2 glob），实际 %d:\n%s", strings.Count(g, "### "), g)
	}
}

// TestInstructionGlobTraversalBlocked `..` 不能逃出工作区。
func TestInstructionGlobTraversalBlocked(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.md"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{"../*.md", "../**/*.md", "docs/../../outside/*.md"} {
		files := collectInstructionFiles(work, []string{g}, 5)
		for _, f := range files {
			if strings.Contains(f, "secret.md") {
				t.Fatalf("glob %q 逃逸出工作区: %v", g, files)
			}
		}
	}
}

// TestInstructionGlobOversizedSkipped 超大文件被跳过（与 AGENTS.md 同边界）。
func TestInstructionGlobOversizedSkipped(t *testing.T) {
	dir := t.TempDir()
	docs := filepath.Join(dir, "docs")
	if err := os.MkdirAll(docs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docs, "huge.md"), []byte(strings.Repeat("x", 3<<20)), 0o600); err != nil {
		t.Fatal(err)
	}
	if files := collectInstructionFiles(dir, []string{"docs/*.md"}, 5); len(files) != 0 {
		t.Fatalf("超大文件应被跳过: %v", files)
	}
}

// TestInstructionGlobEmptyAndBadPatterns 空/非法 pattern 不报错也不中断。
func TestInstructionGlobEmptyAndBadPatterns(t *testing.T) {
	dir := t.TempDir()
	writeAgentsFile(t, dir, "agents rules")
	g := agentsGuidance(dir, []string{"", "   ", "docs/[", "../x.md"})
	if !strings.Contains(g, "agents rules") {
		t.Fatalf("坏 glob 不应影响 AGENTS.md 注入: %q", g)
	}
}

// ─────────────── P3-3 Prompt 模板 ───────────────

// TestPromptTemplateDiscoveryAndOverride 项目覆盖全局同名。
func TestPromptTemplateDiscoveryAndOverride(t *testing.T) {
	isolatedHome(t)
	root := t.TempDir()
	projDir := filepath.Join(root, ".deepseek-desktop", "prompts")
	globDir := filepath.Join(appDirOr(t), "prompts")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(globDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "review.md"),
		[]byte("---\ndescription: 项目版\n---\n项目正文 $1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globDir, "review.md"),
		[]byte("全局正文"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globDir, "deploy.md"),
		[]byte("全局部署"), 0o600); err != nil {
		t.Fatal(err)
	}

	tpls := discoverPromptTemplates(root)
	if len(tpls) != 2 {
		t.Fatalf("应有 2 个模板，实际 %d: %+v", len(tpls), tpls)
	}
	byName := map[string]promptTemplate{}
	for _, tpl := range tpls {
		byName[tpl.Name] = tpl
	}
	if got := byName["review"].Body; got != "项目正文 $1" {
		t.Fatalf("项目模板应覆盖全局，实际 %q", got)
	}
	if byName["review"].Description != "项目版" {
		t.Fatalf("frontmatter description 应被解析: %+v", byName["review"])
	}
	if _, ok := byName["deploy"]; !ok {
		t.Fatal("全局模板应被发现")
	}
}

// TestPromptExpansion Pi 语法子集：$1/$@/${1:-default}/引号分组。
func TestPromptExpansion(t *testing.T) {
	cases := []struct {
		tpl  string
		args []string
		want string
	}{
		{"Review $1", []string{"src/a.go"}, "Review src/a.go"},
		{"Review $1 and $2", []string{"a", "b"}, "Review a and b"},
		{"Review $@!", []string{"a", "b"}, "Review a b!"},
		{"Focus ${1:-correctness}", nil, "Focus correctness"},
		{"Focus ${1:-correctness}", []string{"security"}, "Focus security"},
		{`Review "a b"`, []string{"x"}, `Review "a b"`}, // 未匹配 $ → 保留
		{"$ARGUMENTS", []string{"x", "y"}, "x y"},
	}
	for _, c := range cases {
		if got := expandPromptTemplate(c.tpl, c.args); got != c.want {
			t.Errorf("expand(%q,%v)=%q，期望 %q", c.tpl, c.args, got, c.want)
		}
	}
}

// TestSplitTemplateArgs 引号分组与未闭合引号保留。
func TestSplitTemplateArgs(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"a b c", []string{"a", "b", "c"}},
		{`"a b" c`, []string{"a b", "c"}},
		{`doesn't stop`, []string{"doesn't", "stop"}},
		{`"unclosed`, []string{"unclosed"}},
		{"  spaced   out  ", []string{"spaced", "out"}},
	}
	for _, c := range cases {
		got := splitTemplateArgs(c.in)
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("split(%q)=%v，期望 %v", c.in, got, c.want)
		}
	}
}

// appDirOr 测试辅助：appDir 失败时退到临时目录。
func appDirOr(t *testing.T) string {
	t.Helper()
	dir, err := appDir()
	if err != nil {
		return t.TempDir()
	}
	return dir
}
