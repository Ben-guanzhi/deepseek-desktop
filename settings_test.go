package main

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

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

// TestSaveSettingsNACKKeepsLastValidConfig 验证 Envoy NACK 原则：
// 配置落盘失败时，内存设置、进程级全局开关与 OnSave 回调必须全部保持旧有效值，
// 不允许出现「磁盘旧配置 + 内存新配置」的半接受撕裂状态。
func TestSaveSettingsNACKKeepsLastValidConfig(t *testing.T) {
	isolatedHome(t)
	svc := NewSettingsService()
	good := Settings{
		UseGateway:         true,
		ToolOutputMaxLines: 123,
		ToolOutputMaxBytes: 8192,
	}
	if err := svc.SaveSettings(good); err != nil {
		t.Fatalf("保存有效配置: %v", err)
	}
	callbacks := 0
	svc.OnSave = func(Settings) { callbacks++ }

	// 用目录占位 config.json，使 os.Rename 原子替换稳定失败（跨平台，无需依赖 ACL 权限）。
	cfgPath := filepath.Join(appDirOrFatal(t), "config.json")
	if err := os.Remove(cfgPath); err != nil {
		t.Fatalf("移除配置文件: %v", err)
	}
	if err := os.Mkdir(cfgPath, 0o700); err != nil {
		t.Fatalf("创建占位目录: %v", err)
	}

	bad := good
	bad.ToolOutputMaxLines = 999
	bad.ToolOutputMaxBytes = 4 << 20
	bad.PersistentShellEnabled = true
	if err := svc.SaveSettings(bad); err == nil {
		t.Fatal("目标为目录时 SaveSettings 应返回错误")
	}
	got := svc.GetSettings()
	if got.ToolOutputMaxLines != good.ToolOutputMaxLines || got.ToolOutputMaxBytes != good.ToolOutputMaxBytes || got.PersistentShellEnabled {
		t.Fatalf("落盘失败后内存设置被改写: %+v", got)
	}
	lines, _ := currentToolOutputLimits()
	if lines != good.ToolOutputMaxLines {
		t.Fatalf("落盘失败后进程级输出上限被改写: got %d, want %d", lines, good.ToolOutputMaxLines)
	}
	if callbacks != 0 {
		t.Fatalf("落盘失败不应触发 OnSave，实际 %d 次", callbacks)
	}
}

// TestSaveSettingsConcurrentLastCommitWins 验证并发保存的提交串行化：
// 磁盘、内存与进程级开关必须始终对应同一个最后提交值，不出现相互覆盖错配。
func TestSaveSettingsConcurrentLastCommitWins(t *testing.T) {
	isolatedHome(t)
	svc := NewSettingsService()
	var last int
	svc.OnSave = func(s Settings) { last = s.ToolOutputMaxLines }

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			cfg := Settings{UseGateway: true, ToolOutputMaxLines: 100 + n}
			if err := svc.SaveSettings(cfg); err != nil {
				t.Errorf("并发保存 #%d: %v", n, err)
			}
		}(i)
	}
	wg.Wait()

	got := svc.GetSettings()
	lines, _ := currentToolOutputLimits()
	if got.ToolOutputMaxLines != last || lines != last {
		t.Fatalf("内存/全局开关与最后 OnSave 不一致: mem=%d global=%d last=%d",
			got.ToolOutputMaxLines, lines, last)
	}
	reloaded := NewSettingsService().GetSettings()
	if reloaded.ToolOutputMaxLines != last {
		t.Fatalf("磁盘与最后 OnSave 不一致: disk=%d last=%d", reloaded.ToolOutputMaxLines, last)
	}
}
