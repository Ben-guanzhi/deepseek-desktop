package main

// Skills（agentskills.io / Pi）回归测试。
//
// 核心断言：
//   1. **只注入元数据**（名称+描述+路径），正文不进 system prompt
//   2. 项目级 skill 需要信任；未信任时**不加载**
//   3. 同名项目优先于全局；畸形（缺 name/description）跳过
//   4. /skill 展开时正文 + 参数

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testSkillA = `---
name: review
description: 审查代码质量并给出改进建议
license: MIT
allowed-tools: read, grep
---

# 代码审查

按重要性排序，逐条给出问题。
`

const testSkillB = `---
name: refactor
description: 重构代码但保持行为不变
disable-model-invocation: true
---

# 重构

先补测试，再小步重构。
`

// testSkillPublic / testSkillSecret 让**目录名与 name 一致**，避免夹具歧义。
const testSkillPublic = `---
name: public
description: 全局公开技能
---

# 公开
`

const testSkillSecret = `---
name: secret
description: 项目级私有技能（未信任不应加载）
---

# 私有
`

const testSkillGlobalOnly = `---
name: global-only
description: 只在全局存在的技能
---

# 全局独有
`

// writeSkill 在 dir 下建一个 skill 目录并写入 SKILL.md。
func writeSkill(t *testing.T, dir, name, content string) {
	t.Helper()
	d := filepath.Join(dir, name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, skillFileName), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestDiscoverSkillsProjectOverridesGlobal 项目优先；同名只保留项目。
func TestDiscoverSkillsProjectOverridesGlobal(t *testing.T) {
	home := t.TempDir()
	t.Setenv(homeEnv, home)
	ws := t.TempDir()
	if err := TrustWorkspace(ws, true); err != nil {
		t.Fatalf("TrustWorkspace: %v", err)
	}
	globalDir := filepath.Join(home, "deepseek-desktop", skillsDirName)
	writeSkill(t, globalDir, "review", testSkillA)
	writeSkill(t, globalDir, "global-only", testSkillGlobalOnly)
	writeSkill(t, filepath.Join(ws, projectSkillsRel), "review", `---
name: review
description: 项目级审查（应覆盖全局）
---

# 项目审查
`)

	skills := discoverSkills(ws)
	if len(skills) != 2 {
		t.Fatalf("应发现 2 个技能（review + global-only），实际 %d: %+v", len(skills), skills)
	}
	byName := map[string]Skill{}
	for _, s := range skills {
		byName[s.Name] = s
	}
	if byName["review"].Source != "project" {
		t.Fatalf("同名应项目优先，实际 source=%s", byName["review"].Source)
	}
	if !strings.Contains(byName["review"].Description, "项目级") {
		t.Fatalf("项目级描述应生效，实际 %q", byName["review"].Description)
	}
	if byName["global-only"].Source != "global" {
		t.Fatalf("global-only 应为 global，实际 %s", byName["global-only"].Source)
	}
}

// TestDiscoverSkillsProjectNeedsTrust 未信任的工作区不加载项目级 skill。
func TestDiscoverSkillsProjectNeedsTrust(t *testing.T) {
	home := t.TempDir()
	t.Setenv(homeEnv, home)
	ws := t.TempDir()
	// 不调用 TrustWorkspace → 默认 ask → 未信任
	writeSkill(t, filepath.Join(ws, projectSkillsRel), "secret", testSkillSecret)
	writeSkill(t, filepath.Join(home, "deepseek-desktop", skillsDirName), "public", testSkillPublic)

	skills := discoverSkills(ws)
	for _, s := range skills {
		if s.Name == "secret" {
			t.Fatal("未信任的工作区不应加载项目级 skill")
		}
	}
	if len(skills) != 1 || skills[0].Name != "public" {
		t.Fatalf("应只加载全局 public，实际 %+v", skills)
	}
}

// TestDiscoverSkillsSkipsMalformed 缺 name 或 description 的条目跳过。
func TestDiscoverSkillsSkipsMalformed(t *testing.T) {
	home := t.TempDir()
	t.Setenv(homeEnv, home)
	dir := filepath.Join(home, "deepseek-desktop", skillsDirName)
	writeSkill(t, dir, "no-desc", "---\nname: no-desc\n---\nbody\n")
	writeSkill(t, dir, "no-name", "---\ndescription: 只有描述\n---\nbody\n")
	writeSkill(t, dir, "ok", testSkillA)
	// 没有 SKILL.md 的目录
	if err := os.MkdirAll(filepath.Join(dir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	skills := discoverSkills("")
	if len(skills) != 1 || skills[0].Name != "review" {
		t.Fatalf("应只加载合法的 review，实际 %+v", skills)
	}
}

// TestSkillFrontmatterToleratesBOM **带 BOM 的 SKILL.md 必须能解析**。
//
// 这是实机验证时踩到的真坑：PowerShell `Set-Content -Encoding UTF8` 与
// Windows 记事本都会写 BOM，而 strings.TrimSpace 不把 U+FEFF 当空白 →
// HasPrefix(content,"---") 失败 → frontmatter 整个解析不出来 → 技能被静默跳过。
func TestSkillFrontmatterToleratesBOM(t *testing.T) {
	home := t.TempDir()
	t.Setenv(homeEnv, home)
	dir := filepath.Join(home, "deepseek-desktop", skillsDirName)
	// 显式前置 BOM（用字节构造：Go 源文件本身不允许出现字面 BOM）
	bomContent := string(utf8BOM) + testSkillA
	writeSkill(t, dir, "review", bomContent)

	skills := discoverSkills("")
	if len(skills) != 1 {
		t.Fatalf("带 BOM 的 SKILL.md 应能发现，实际 %d 个: %+v", len(skills), skills)
	}
	if skills[0].Name != "review" {
		t.Fatalf("名称应为 review，实际 %q", skills[0].Name)
	}
	if !strings.Contains(skills[0].Description, "审查代码质量") {
		t.Fatalf("描述应解析出来，实际 %q", skills[0].Description)
	}
}

// TestSkillsGuidanceOnlyMetadata 注入的指引必须只含元数据，不含正文。
func TestSkillsGuidanceOnlyMetadata(t *testing.T) {
	skills := []Skill{
		{Name: "review", Description: "审查代码质量", Path: "/x/SKILL.md", Source: "global"},
		{Name: "refactor", Description: "重构", Path: "/y/SKILL.md", Source: "project", AllowedTools: []string{"read", "grep"}, DisableModelInvocation: true},
	}
	g := skillsGuidance(skills)
	if !strings.Contains(g, "**review**") || !strings.Contains(g, "审查代码质量") {
		t.Fatalf("缺少名称/描述: %s", g)
	}
	if !strings.Contains(g, "/x/SKILL.md") {
		t.Fatalf("缺少路径: %s", g)
	}
	if strings.Contains(g, "按重要性排序") {
		t.Fatalf("正文不得注入 system prompt: %s", g)
	}
	if !strings.Contains(g, "read, grep") {
		t.Fatalf("缺少 allowed-tools: %s", g)
	}
	if !strings.Contains(g, "仅可通过 /skill") {
		t.Fatalf("缺少 disable-model-invocation 提示: %s", g)
	}
	if len(g) > 800 {
		t.Fatalf("元数据指引应很短，实际 %d 字节", len(g))
	}
}

// TestExpandSkillWithArgs /skill 展开正文并追加参数。
func TestExpandSkillWithArgs(t *testing.T) {
	home := t.TempDir()
	t.Setenv(homeEnv, home)
	writeSkill(t, filepath.Join(home, "deepseek-desktop", skillsDirName), "review", testSkillA)

	body, err := expandSkill(home, "review", "src/main.go")
	if err != nil {
		t.Fatalf("ExpandSkill: %v", err)
	}
	if !strings.Contains(body, "按重要性排序") {
		t.Fatalf("正文缺失: %s", body)
	}
	if !strings.Contains(body, "src/main.go") {
		t.Fatalf("参数缺失: %s", body)
	}
	if strings.Contains(body, "---") && strings.HasPrefix(strings.TrimSpace(body), "---") {
		t.Fatalf("frontmatter 应被剥离: %s", body)
	}
}

// TestExpandSkillNotFound 未知技能报错。
func TestExpandSkillNotFound(t *testing.T) {
	home := t.TempDir()
	t.Setenv(homeEnv, home)
	if _, err := expandSkill(home, "nope", ""); err == nil {
		t.Fatal("未知技能应报错")
	}
}

// TestFindSkillCaseInsensitive 名称大小写不敏感。
func TestFindSkillCaseInsensitive(t *testing.T) {
	skills := []Skill{{Name: "Review"}, {Name: "refactor"}}
	if _, ok := FindSkill(skills, "REVIEW"); !ok {
		t.Fatal("应大小写不敏感命中")
	}
	if _, ok := FindSkill(skills, "missing"); ok {
		t.Fatal("不存在的技能不应命中")
	}
}

// TestParseSkillFrontmatterFields frontmatter 各字段解析。
func TestParseSkillFrontmatterFields(t *testing.T) {
	fm, body := parseSkillFrontmatter(testSkillB)
	if fm.Name != "refactor" || fm.Description != "重构代码但保持行为不变" {
		t.Fatalf("字段解析错: %+v", fm)
	}
	if !fm.DisableModelInvocation {
		t.Fatal("disable-model-invocation 应为 true")
	}
	if !strings.Contains(body, "先补测试") {
		t.Fatalf("正文解析错: %q", body)
	}
	// 无 frontmatter 时原样返回
	fm2, body2 := parseSkillFrontmatter("plain text")
	if fm2.Name != "" || body2 != "plain text" {
		t.Fatalf("无 frontmatter 应原样返回: %+v %q", fm2, body2)
	}
}
