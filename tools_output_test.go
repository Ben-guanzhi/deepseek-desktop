package main

// P1-2 / P1-3 / P5-6 回归测试：powershell 工具、tool_output 上限、Light 主题设置。

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ─────────────── P1-2 powershell ───────────────

// TestPowerShellToolRegistered 工具定义里必须有 powershell（Windows-only 产品的必备项）。
func TestPowerShellToolRegistered(t *testing.T) {
	defs := ToolDefinition()
	found := false
	for _, d := range defs {
		fn, _ := d["function"].(map[string]any)
		if fn == nil {
			continue
		}
		if name, _ := fn["name"].(string); name == "powershell" {
			found = true
			params, _ := fn["parameters"].(map[string]any)
			props, _ := params["properties"].(map[string]any)
			if _, ok := props["command"]; !ok {
				t.Fatalf("powershell 应含 command 参数: %+v", props)
			}
			if _, ok := props["timeout"]; !ok {
				t.Fatalf("powershell 应含 timeout 参数: %+v", props)
			}
		}
	}
	if !found {
		t.Fatal("工具定义缺少 powershell")
	}
}

// TestPowerShellExecutes 在 Windows 上能真正执行 PS 命令；非 Windows 返回明确错误。
func TestPowerShellExecutes(t *testing.T) {
	if !isWindows() {
		_, err := execPowershellWithProgress(ToolCall{Arguments: map[string]any{"command": "Get-Date"}},
			alwaysConfirm, "", nil)
		if err == nil || !strings.Contains(err.Error(), "仅 Windows") {
			t.Fatalf("非 Windows 应返回明确错误，实际 %v", err)
		}
		return
	}
	call := ToolCall{Arguments: map[string]any{"command": "Write-Output 'ps-ok'"}}
	out, err := execPowershellWithProgress(call, alwaysConfirm, "", nil)
	if err != nil {
		t.Fatalf("powershell 执行失败: %v", err)
	}
	if !strings.Contains(out, "ps-ok") {
		t.Fatalf("输出应含 ps-ok，实际 %q", out)
	}
}

// TestPowerShellRejected 用户拒绝时不执行。
func TestPowerShellRejected(t *testing.T) {
	if !isWindows() {
		t.Skip("仅 Windows")
	}
	out, err := execPowershellWithProgress(ToolCall{Arguments: map[string]any{"command": "Write-Output x"}},
		denyConfirm, "", nil)
	if err != nil {
		t.Fatalf("拒绝不应返回错误: %v", err)
	}
	if !strings.Contains(out, "用户拒绝") {
		t.Fatalf("应说明被拒绝，实际 %q", out)
	}
}

// TestPowerShellTimeoutKillsTree 超时应返回**非 nil** 错误（不能让模型误以为成功）。
func TestPowerShellTimeoutKillsTree(t *testing.T) {
	if !isWindows() {
		t.Skip("仅 Windows")
	}
	call := ToolCall{Arguments: map[string]any{
		"command": "Start-Sleep -Seconds 5",
		"timeout": 1,
	}}
	start := timeNow()
	_, err := execPowershellWithProgress(call, alwaysConfirm, "", nil)
	if err == nil {
		t.Fatal("超时应返回错误")
	}
	if !strings.Contains(err.Error(), "超时") {
		t.Fatalf("错误应说明超时，实际 %v", err)
	}
	if elapsed := sinceMS(start); elapsed > 4000 {
		t.Fatalf("超时应快速终止，实际 %dms", elapsed)
	}
}

// TestPowerShellDispatchedViaExecuteTool 别名与分发正确（powershell / pwsh）。
func TestPowerShellDispatchedViaExecuteTool(t *testing.T) {
	if !isWindows() {
		t.Skip("仅 Windows")
	}
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "powershell",
		Arguments: map[string]any{"command": "Write-Output 'via-dispatch'"}}, alwaysConfirm, "")
	if err != nil {
		t.Fatalf("ExecuteTool(powershell): %v", err)
	}
	if !strings.Contains(out, "via-dispatch") {
		t.Fatalf("分发输出不符: %q", out)
	}
	out2, err := ExecuteTool(ToolCall{ID: "2", Name: "pwsh",
		Arguments: map[string]any{"command": "Write-Output 'alias'"}}, alwaysConfirm, "")
	if err != nil {
		t.Fatalf("ExecuteTool(pwsh 别名): %v", err)
	}
	if !strings.Contains(out2, "alias") {
		t.Fatalf("别名分发输出不符: %q", out2)
	}
}

// ─────────────── P1-3 tool_output 上限 ───────────────

// TestToolOutputLimitsDefault 默认 2000 行 / 51200 字节。
func TestToolOutputLimitsDefault(t *testing.T) {
	resetToolOutputLimits()
	lines, bytes := currentToolOutputLimits()
	if lines != defaultToolOutputMaxLines || bytes != defaultToolOutputMaxBytes {
		t.Fatalf("默认上限不符: lines=%d bytes=%d", lines, bytes)
	}
}

// TestToolOutputLimitsClamp 非法配置被钳制到安全区间。
func TestToolOutputLimitsClamp(t *testing.T) {
	resetToolOutputLimits()
	t.Cleanup(resetToolOutputLimits)

	SetToolOutputLimits(0, 0) // 非法 → 默认
	lines, bytes := currentToolOutputLimits()
	if lines != defaultToolOutputMaxLines || bytes != defaultToolOutputMaxBytes {
		t.Fatalf("非法值应回退默认，实际 lines=%d bytes=%d", lines, bytes)
	}

	SetToolOutputLimits(-5, -1)
	lines, bytes = currentToolOutputLimits()
	if lines <= 0 || bytes <= 0 {
		t.Fatalf("负数应回退默认，实际 lines=%d bytes=%d", lines, bytes)
	}

	SetToolOutputLimits(1<<30, 1<<30) // 超大 → 钳制
	lines, bytes = currentToolOutputLimits()
	if lines > 100000 || bytes > 4<<20 {
		t.Fatalf("超大值应被钳制，实际 lines=%d bytes=%d", lines, bytes)
	}
}

// TestTruncateOutputFollowsLimit 配置变小后截断更早生效。
func TestTruncateOutputFollowsLimit(t *testing.T) {
	resetToolOutputLimits()
	t.Cleanup(resetToolOutputLimits)

	long := strings.Repeat("a", 100000)
	// 默认：命令行输出压到 maxBytes/3 ≈ 17066
	out := truncateOutput(long)
	if len(out) >= len(long) {
		t.Fatalf("默认应截断，实际长度 %d", len(out))
	}
	if !strings.Contains(out, "输出截断") {
		t.Fatalf("应带截断标记")
	}

	// 调小到 4096 → 截到 ~1365（下限 4096 生效）
	SetToolOutputLimits(100, 4096)
	small := truncateOutput(long)
	if len(small) > 4200 {
		t.Fatalf("上限调小后应更早截断，实际长度 %d", len(small))
	}
	if len(small) >= len(out) {
		t.Fatalf("调小后应比默认更短: small=%d default=%d", len(small), len(out))
	}
}

// TestSettingsPersistToolOutputLimits 设置往返保留上限并推送到工具层。
func TestSettingsPersistToolOutputLimits(t *testing.T) {
	isolatedHome(t)
	resetToolOutputLimits()
	t.Cleanup(resetToolOutputLimits)

	s := NewSettingsService()
	cfg := s.GetSettings()
	cfg.UseGateway = true
	cfg.ToolOutputMaxLines = 500
	cfg.ToolOutputMaxBytes = 8192
	if err := s.SaveSettings(cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	// 立即生效
	lines, bytes := currentToolOutputLimits()
	if lines != 500 || bytes != 8192 {
		t.Fatalf("保存后应推送上限，实际 lines=%d bytes=%d", lines, bytes)
	}
	// 重启后仍保留
	reloaded := NewSettingsService().GetSettings()
	if reloaded.ToolOutputMaxLines != 500 || reloaded.ToolOutputMaxBytes != 8192 {
		t.Fatalf("重载后上限丢失: %+v", reloaded)
	}
	lines, bytes = currentToolOutputLimits()
	if lines != 500 || bytes != 8192 {
		t.Fatalf("重载后应推送上限，实际 lines=%d bytes=%d", lines, bytes)
	}
}

// ─────────────── P5-6 主题 ───────────────

// TestThemeDefaultSystem 未配置时默认跟随系统。
func TestThemeDefaultSystem(t *testing.T) {
	isolatedHome(t)
	s := NewSettingsService()
	if got := s.GetSettings().Theme; got != themeSystem {
		t.Fatalf("默认主题应为 %q，实际 %q", themeSystem, got)
	}
}

// TestThemePersistAndValidate 合法主题持久化；非法值回退 system。
func TestThemePersistAndValidate(t *testing.T) {
	isolatedHome(t)
	s := NewSettingsService()

	for _, theme := range []string{themeDark, themeLight} {
		cfg := s.GetSettings()
		cfg.Theme = theme
		if err := s.SaveSettings(cfg); err != nil {
			t.Fatalf("SaveSettings(%s): %v", theme, err)
		}
		if got := NewSettingsService().GetSettings().Theme; got != theme {
			t.Fatalf("主题 %q 应被持久化，实际 %q", theme, got)
		}
	}

	cfg := s.GetSettings()
	cfg.Theme = "neon" // 非法
	if err := s.SaveSettings(cfg); err != nil {
		t.Fatalf("SaveSettings(非法): %v", err)
	}
	if got := NewSettingsService().GetSettings().Theme; got != themeSystem {
		t.Fatalf("非法主题应回退 system，实际 %q", got)
	}
}

// TestThemeCSSHasLightTokens Light 主题必须覆盖全部深色令牌（否则会出现不可读的混搭）。
func TestThemeCSSHasLightTokens(t *testing.T) {
	css, err := os.ReadFile(filepath.Join("frontend", "public", "style.css"))
	if err != nil {
		t.Skipf("读取 style.css 失败（可能在 go test 工作目录之外）: %v", err)
	}
	text := string(css)
	if !strings.Contains(text, `:root[data-theme="light"]`) {
		t.Fatal("style.css 缺少 light 主题块")
	}
	// 取 :root 默认块的颜色令牌，确认 light 块都覆盖了
	rootStart := strings.Index(text, ":root {")
	if rootStart < 0 {
		t.Fatal("style.css 缺少 :root 块")
	}
	rootRel := strings.Index(text[rootStart:], "}")
	if rootRel < 0 {
		t.Fatal(":root 块未闭合")
	}
	rootEnd := rootStart + rootRel
	defaults := parseCSSVars(text[rootStart:rootEnd])

	lightIdx := strings.Index(text, `:root[data-theme="light"]`)
	if lightIdx < 0 {
		t.Fatal("light 主题块位置异常")
	}
	rel := strings.Index(text[lightIdx:], "}")
	if rel < 0 {
		t.Fatal("light 主题块未闭合")
	}
	lightEnd := lightIdx + rel
	lights := parseCSSVars(text[lightIdx:lightEnd])

	var missing []string
	for name := range defaults {
		// 只校验颜色/覆盖类令牌，跳过 radius/font
		if strings.HasPrefix(name, "--radius") {
			continue
		}
		if _, ok := lights[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("light 主题缺少令牌（会出现混搭配色）: %v", missing)
	}
}

// parseCSSVars 从 CSS 片段里解析 --name: value; 声明。
func parseCSSVars(block string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "--") {
			continue
		}
		colon := strings.Index(line, ":")
		if colon < 0 {
			continue
		}
		name := strings.TrimSpace(line[:colon])
		value := strings.TrimSpace(strings.TrimSuffix(line[colon+1:], ";"))
		out[name] = value
	}
	return out
}

// 小工具（统一计时入口，便于将来替换来源）。
func timeNow() int64            { return time.Now().UnixMilli() }
func sinceMS(start int64) int64 { return time.Now().UnixMilli() - start }

// 确保 context 包被使用（执行器接受 ctx 的调用路径）。
var _ = context.Background
