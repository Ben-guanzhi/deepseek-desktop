package main

// resourceloader_test.go — ResourceLoader 系统提示组装契约（蓝图 §4.4，Phase 4）。
//
// 钉住 P29/P41：AGENTS.md 与 instruction globs 的指引**与 UseTools 无关**，
// 关工具时仍注入；工具指引只在 UseTools=true 时出现。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTestAgents 在工作区写入 AGENTS.md，返回其内容。
func writeTestAgents(t *testing.T, dir, content string) {
	t.Helper()
	p := filepath.Join(dir, "AGENTS.md")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestSystemPromptUseToolsFalseStillInjectsGuidance P29/P41：关工具时 AGENTS.md
// 与 instruction globs 仍注入，且不出现工具指引。
func TestSystemPromptUseToolsFalseStillInjectsGuidance(t *testing.T) {
	isolatedHome(t)
	dir := t.TempDir()
	writeTestAgents(t, dir, "项目约定：用 Go 写测试，保持简洁。")
	// instruction glob：docs/*.md
	docs := filepath.Join(dir, "docs")
	if err := os.MkdirAll(docs, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docs, "notes.md"), []byte("规格说明：接口须幂等。"), 0o600); err != nil {
		t.Fatal(err)
	}

	loader := defaultResourceLoader{}
	msgs := loader.SystemPrompt(SystemPromptRequest{
		WorkRoot: dir,
		Globs:    []string{"docs/*.md"},
		UseTools: false,
	})

	joined := ""
	for _, m := range msgs {
		joined += m.Content + "\n"
	}
	if !strings.Contains(joined, "项目约定") {
		t.Fatalf("UseTools=false 时 AGENTS.md 应注入，实际: %q", joined)
	}
	if !strings.Contains(joined, "规格说明") {
		t.Fatalf("UseTools=false 时 instruction globs 应注入，实际: %q", joined)
	}
	if strings.Contains(joined, "你可以使用以下工具") {
		t.Fatalf("UseTools=false 时不应注入工具指引，实际: %q", joined)
	}
}

// TestSystemPromptUseToolsTrueIncludesToolGuidance 开工具时工具指引出现，
// 且 AGENTS.md 仍注入。
func TestSystemPromptUseToolsTrueIncludesToolGuidance(t *testing.T) {
	isolatedHome(t)
	dir := t.TempDir()
	writeTestAgents(t, dir, "项目约定：用 Go 写测试。")

	loader := defaultResourceLoader{}
	msgs := loader.SystemPrompt(SystemPromptRequest{
		WorkRoot: dir,
		UseTools: true,
	})

	joined := ""
	for _, m := range msgs {
		joined += m.Content + "\n"
	}
	if !strings.Contains(joined, "你可以使用以下工具") {
		t.Fatalf("UseTools=true 时应注入工具指引，实际: %q", joined)
	}
	if !strings.Contains(joined, "项目约定") {
		t.Fatalf("UseTools=true 时 AGENTS.md 也应注入，实际: %q", joined)
	}
}

// TestSystemPromptOrdering 固定顺序：skills → AGENTS/globs → plan → tool guidance。
func TestSystemPromptOrdering(t *testing.T) {
	isolatedHome(t)
	dir := t.TempDir()
	writeTestAgents(t, dir, "项目约定内容。")

	loader := defaultResourceLoader{}
	msgs := loader.SystemPrompt(SystemPromptRequest{
		WorkRoot:     dir,
		UseTools:     true,
		PlanGuidance: "计划模式指引内容。",
	})

	if len(msgs) != 3 {
		t.Fatalf("应返回 3 条 system（AGENTS + plan + tool），实际 %d: %+v", len(msgs), msgs)
	}
	if !strings.Contains(msgs[0].Content, "项目约定") {
		t.Fatalf("首条应为 AGENTS/globs，实际: %q", msgs[0].Content)
	}
	if !strings.Contains(msgs[1].Content, "计划模式指引内容") {
		t.Fatalf("次条应为 plan，实际: %q", msgs[1].Content)
	}
	if !strings.Contains(msgs[2].Content, "你可以使用以下工具") {
		t.Fatalf("末条应为 tool guidance，实际: %q", msgs[2].Content)
	}
}
