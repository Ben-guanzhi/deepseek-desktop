package main

import "testing"

// TestSaveSettingsRequiresKeyDirect 直连模式（UseGateway=false）必须提供 API Key。
func TestSaveSettingsRequiresKeyDirect(t *testing.T) {
	isolatedHome(t)
	svc := NewSettingsService()
	err := svc.SaveSettings(Settings{APIKey: "", Model: "deepseek-chat", BaseURL: defaultBaseURL, UseGateway: false})
	if err == nil {
		t.Fatal("直连模式空 API Key 应被拒绝")
	}
	// 提供 Key 应通过
	if err := svc.SaveSettings(Settings{APIKey: "sk-test", Model: "deepseek-chat", BaseURL: defaultBaseURL, UseGateway: false}); err != nil {
		t.Fatalf("直连模式带 Key 应通过: %v", err)
	}
}

// TestSaveSettingsGatewayNoKey 网关模式（UseGateway=true）允许空 API Key（由网关管理）。
func TestSaveSettingsGatewayNoKey(t *testing.T) {
	isolatedHome(t)
	svc := NewSettingsService()
	if err := svc.SaveSettings(Settings{APIKey: "", Model: "deepseek-account/deepseek-flash", BaseURL: defaultBaseURL, UseGateway: true}); err != nil {
		t.Fatalf("网关模式空 API Key 应通过: %v", err)
	}
	// 保存后重新加载应保持 UseGateway
	svc2 := NewSettingsService()
	got := svc2.GetSettings()
	if !got.UseGateway {
		t.Fatal("UseGateway 应持久化为 true")
	}
}

// TestSaveSettingsPiDefaults Pi CLI 开关与默认可执行文件名应正确加载/持久化。
func TestSaveSettingsPiDefaults(t *testing.T) {
	isolatedHome(t)
	svc := NewSettingsService()
	got := svc.GetSettings()
	if got.UsePiCLI {
		t.Fatal("UsePiCLI 默认应为 false")
	}
	if got.PiBinary != defaultPiBinary {
		t.Fatalf("PiBinary 默认应为 %q，实际 %q", defaultPiBinary, got.PiBinary)
	}
	if err := svc.SaveSettings(Settings{UseGateway: true, UsePiCLI: true, PiBinary: ""}); err != nil {
		t.Fatalf("保存 Pi 设置: %v", err)
	}
	got = NewSettingsService().GetSettings()
	if !got.UsePiCLI {
		t.Fatal("UsePiCLI 应持久化为 true")
	}
	if got.PiBinary != defaultPiBinary {
		t.Fatalf("空 PiBinary 应回填默认值，实际 %q", got.PiBinary)
	}
}
