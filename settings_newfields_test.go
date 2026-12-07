package main

// M2 配置面往返保真测试（审计 L 组后续，2026-11-19）：
// compactionEnabled / instructionGlobs / externalPlugins 三个新面进设置 JSON 的
// 往返必须保真——前端 saveSettings 经 SaveSettings(new SettingsModel(draft))，
// 缺字段会被绑定模型缺省值/后端缺省值覆盖（compactionEnabled 绑定缺省 false
// 与后端默认 true 语义相反，任何漏传都是静默关压缩）。

import (
	"strings"
	"testing"
)

func TestSaveSettingsRoundTripNewFields(t *testing.T) {
	isolatedHome(t)
	svc := NewSettingsService()

	guard := true
	in := Settings{
		APIKey:                  "sk-test",
		Model:                   "deepseek-chat",
		BaseURL:                 defaultBaseURL,
		UseGateway:              false,
		CompactionEnabled:       false, // 显式关闭（用户在 UI 关掉的形态）
		InstructionGlobs:        []string{"docs/**/*.md", "AGENTS.md"},
		ExternalPlugins:         []ExternalPluginConfig{{Name: "p1", Command: "C:\\p.exe", Args: []string{"--json"}, Enabled: true}},
		ObservationGuardEnabled: &guard,
	}
	if err := svc.SaveSettings(in); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	got := svc.GetSettings()
	if got.CompactionEnabled != false {
		t.Fatalf("显式关闭的 compaction 应保真（false），实际 %v", got.CompactionEnabled)
	}
	if len(got.InstructionGlobs) != 2 || got.InstructionGlobs[0] != "docs/**/*.md" {
		t.Fatalf("instructionGlobs 应保真: %+v", got.InstructionGlobs)
	}
	if len(got.ExternalPlugins) != 1 || got.ExternalPlugins[0].Name != "p1" {
		t.Fatalf("externalPlugins 应保真: %+v", got.ExternalPlugins)
	}
	if got.ObservationGuardEnabled == nil || !*got.ObservationGuardEnabled {
		t.Fatalf("observationGuard 指针应保真: %+v", got.ObservationGuardEnabled)
	}

	// 二次保存为「未设置」形态：nil 指针 / 空切片 → 后端语义（压缩保持、清空列表）
	in2 := got
	in2.ObservationGuardEnabled = nil
	in2.InstructionGlobs = nil
	in2.ExternalPlugins = nil
	if err := svc.SaveSettings(in2); err != nil {
		t.Fatalf("SaveSettings 2: %v", err)
	}
	got2 := svc.GetSettings()
	if got2.CompactionEnabled != false {
		t.Fatalf("显式 false 在第二次保存后仍应为 false（nil 指针仅 observationGuard 用）: %v", got2.CompactionEnabled)
	}
	if len(got2.InstructionGlobs) != 0 {
		t.Fatalf("空列表应清空 globs: %+v", got2.InstructionGlobs)
	}
}

// TestJSONRoundTripNewFields 直接验证 Settings JSON 编解码不含丢字段的口径分歧
// （前端 SettingsModel 构造 → JSON → Go 解码的等价路径）。
func TestJSONRoundTripNewFields(t *testing.T) {
	src := `{"apiKey":"sk","model":"m","baseURL":"b","useGateway":false,
		"compactionEnabled":true,
		"instructionGlobs":["docs/**/*.md"],
		"externalPlugins":[{"name":"p","command":"c.exe","enabled":true,"events":["tool_call"]}],
		"observationGuardEnabled":true}`
	var st Settings
	if err := jsonUnmarshalStrict([]byte(src), &st); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if st.CompactionEnabled != true || len(st.InstructionGlobs) != 1 || len(st.ExternalPlugins) != 1 {
		t.Fatalf("JSON 往返丢字段: %+v", st)
	}
	if st.ExternalPlugins[0].Events == nil || len(st.ExternalPlugins[0].Events) != 1 {
		t.Fatalf("externalPlugins 内层字段也应保真: %+v", st.ExternalPlugins)
	}
	// 序列化回 JSON 应保留字段（前端 SaveSettings 的反向路径）
	encoded := string(mustJSON(st))
	if !strings.Contains(encoded, `"compactionEnabled":true`) || !strings.Contains(encoded, "docs/**/*.md") {
		t.Fatalf("序列化应含新字段: %s", encoded)
	}
}
