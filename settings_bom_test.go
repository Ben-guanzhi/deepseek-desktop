package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestStripUTF8BOM 覆盖剥离逻辑的三种输入：带 BOM、不带 BOM、仅 BOM。
func TestStripUTF8BOM(t *testing.T) {
	plain := []byte(`{"model":"m"}`)
	withBOM := append(append([]byte{}, utf8BOM...), plain...)

	if got := stripUTF8BOM(withBOM); string(got) != string(plain) {
		t.Fatalf("带 BOM 未被剥离: %q", got)
	}
	if got := stripUTF8BOM(plain); string(got) != string(plain) {
		t.Fatalf("无 BOM 时不应改动: %q", got)
	}
	if got := stripUTF8BOM(utf8BOM); len(got) != 0 {
		t.Fatalf("仅 BOM 应得空串，得到 %q", got)
	}
	// 只剥开头：正文中间的 0xEF 0xBB 0xBF 不能被误删（否则会破坏内容）。
	mid := append(append([]byte("a"), utf8BOM...), []byte("b")...)
	if got := stripUTF8BOM(mid); string(got) != string(mid) {
		t.Fatalf("stripUTF8BOM 不应改动正文中间的 BOM 序列: %q", got)
	}
}

// TestSettingsLoadToleratesBOM 是本次修复的核心回归：
// 用户用记事本/PowerShell 5.1 保存的 config.json 带 UTF-8 BOM 时，
// 设置必须**正常生效**，而不是静默退回默认值。
func TestSettingsLoadToleratesBOM(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DEEPSEEK_DESKTOP_HOME", dir)

	want := Settings{
		APIKey:     "sk-bom-test",
		Model:      "aggregate/deepseek-v4-pro",
		BaseURL:    "https://api.deepseek.com",
		UseGateway: true,
		UseTools:   true,
		Theme:      themeDark,
	}
	body, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	// 写入时显式加上 BOM，模拟记事本行为。
	// 注意：appDir() 会在 homeEnv 之下再拼一层 "deepseek-desktop"。
	path := filepath.Join(dir, "deepseek-desktop", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(append([]byte{}, utf8BOM...), body...), 0o600); err != nil {
		t.Fatal(err)
	}

	svc := &SettingsService{}
	svc.load()
	got := svc.GetSettings()

	if got.Model != want.Model {
		t.Fatalf("带 BOM 的配置未生效：model=%q 期望 %q", got.Model, want.Model)
	}
	if got.APIKey != want.APIKey {
		t.Fatalf("带 BOM 的配置未生效：apiKey=%q", got.APIKey)
	}
	if got.Theme != themeDark {
		t.Fatalf("带 BOM 的配置未生效：theme=%q", got.Theme)
	}
	if msg := svc.SettingsLoadError(); msg != "" {
		t.Fatalf("带 BOM 的合法配置不应报解析错误，得到: %s", msg)
	}
}

// TestSettingsLoadReportsCorruptConfig 验证真正损坏的 config.json
// 不再「静默用默认值」：退回默认值的同时必须留下可读的原因。
func TestSettingsLoadReportsCorruptConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DEEPSEEK_DESKTOP_HOME", dir)

	path := filepath.Join(dir, "deepseek-desktop", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{ this is not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	svc := &SettingsService{}
	svc.load()

	// 退回默认值，保证应用仍可启动（不能因配置损坏而不可用）。
	if got := svc.GetSettings().Model; got != defaultModel {
		t.Fatalf("损坏配置应退回默认 model=%q，得到 %q", defaultModel, got)
	}
	// 但原因必须可读，否则用户无法自查。
	msg := svc.SettingsLoadError()
	if msg == "" {
		t.Fatal("损坏的 config.json 必须记录解析错误，不能静默忽略")
	}
	if !strings.Contains(msg, "config.json") {
		t.Fatalf("错误信息应指明是 config.json，得到: %s", msg)
	}
}
