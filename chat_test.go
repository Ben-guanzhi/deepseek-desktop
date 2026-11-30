package main

import "testing"

// 编译期断言：*SettingsService 与 *scopedSettings 均实现 settingsProvider。
var _ settingsProvider = (*SettingsService)(nil)
var _ settingsProvider = (*scopedSettings)(nil)

// mockSettingsProvider 测试用：返回固定设置。
type mockSettingsProvider struct{ s Settings }

func (m mockSettingsProvider) GetSettings() Settings { return m.s }

func TestExtractAPIError(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		status int
		want   string
	}{
		{"标准错误结构", `{"error":{"message":"Authentication Fails","type":"authentication_error"}}`, 401, "Authentication Fails"},
		{"非 JSON 响应", `<html>Bad Gateway</html>`, 502, "API 返回 502: <html>Bad Gateway</html>"},
		{"空响应", "", 500, "API 返回 500"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := extractAPIError(c.body, c.status)
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestSettingsValidation(t *testing.T) {
	isolatedHome(t)
	s := NewSettingsService()
	if err := s.SaveSettings(Settings{APIKey: ""}); err == nil {
		t.Error("空 API Key 应当被拒绝")
	}
}

// TestScopedSettingsOverride 验证请求级设置覆盖（右偏：override 覆盖 base）。
// 对应论文 §3.2 Σinter：拦截器返回值覆盖组件提供的值。
func TestScopedSettingsOverride(t *testing.T) {
	base := mockSettingsProvider{s: Settings{
		APIKey:  "sk-1",
		Model:   "deepseek-chat",
		BaseURL: "https://a.com",
	}}

	// 覆盖模型：非覆盖字段保留
	scoped := &scopedSettings{base: base, override: ChatOverride{Model: "deepseek-reasoner"}}
	got := scoped.GetSettings()
	if got.Model != "deepseek-reasoner" {
		t.Fatalf("overridden model = %q, want deepseek-reasoner", got.Model)
	}
	if got.APIKey != "sk-1" || got.BaseURL != "https://a.com" {
		t.Fatalf("uncovered fields should be preserved: %+v", got)
	}

	// 覆盖地址：模型保留
	scoped2 := &scopedSettings{base: base, override: ChatOverride{BaseURL: "https://b.com"}}
	got2 := scoped2.GetSettings()
	if got2.BaseURL != "https://b.com" {
		t.Fatalf("overridden baseURL = %q, want https://b.com", got2.BaseURL)
	}
	if got2.Model != "deepseek-chat" {
		t.Fatalf("model should be preserved: %q", got2.Model)
	}

	// 无覆盖：完全透传
	scoped3 := &scopedSettings{base: base, override: ChatOverride{}}
	got3 := scoped3.GetSettings()
	if got3.Model != "deepseek-chat" || got3.APIKey != "sk-1" || got3.BaseURL != "https://a.com" {
		t.Fatalf("no override should pass through: %+v", got3)
	}
}

// TestChatScopedInterception 验证隔离上下文 + 右偏拦截器接线：
// 读取隔离层得到覆盖后的设置，且不泄漏到共享设置（对应论文 §3.2 Σinter/Σiso）。
func TestChatScopedInterception(t *testing.T) {
	isolatedHome(t)
	s := NewSettingsService()
	if err := s.SaveSettings(Settings{
		APIKey:  "sk-test",
		Model:   "deepseek-chat",
		BaseURL: "https://api.deepseek.com",
	}); err != nil {
		t.Fatal(err)
	}
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", s)
	cs := NewChatService(ctx)

	// 模拟 StreamChatScoped 的隔离 + 拦截设置
	iso := ctx.Isolate()
	defer iso.Close()
	iso.Intercept("settings", func(key string, value any) any {
		base, ok := value.(settingsProvider)
		if !ok {
			return value
		}
		return &scopedSettings{base: base, override: ChatOverride{Model: "deepseek-reasoner"}}
	})

	// 隔离层读取：得到覆盖后的设置
	p, err := cs.settingsService(iso)
	if err != nil {
		t.Fatalf("settingsService(iso): %v", err)
	}
	got := p.GetSettings()
	if got.Model != "deepseek-reasoner" {
		t.Fatalf("isolated model = %q, want deepseek-reasoner", got.Model)
	}
	if got.APIKey != "sk-test" || got.BaseURL != "https://api.deepseek.com" {
		t.Fatalf("isolated uncovered fields should be preserved: %+v", got)
	}

	// 共享设置不受影响（Σiso：子层写不泄漏，拦截仅作用于隔离层）
	shared, err := cs.settingsService(ctx)
	if err != nil {
		t.Fatalf("settingsService(ctx): %v", err)
	}
	if got := shared.GetSettings(); got.Model != "deepseek-chat" {
		t.Fatalf("shared model should be unaffected, got %q", got.Model)
	}
}
