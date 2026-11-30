package main

// HubService 暴露 dsh-providers-hub 接入与插件管理能力给前端。
// 对应 Wails 绑定方法（勿手改 bindings/，由 wails3 generate bindings 生成）。
type HubService struct{}

// NewHubService 创建 Hub 服务。
func NewHubService() *HubService { return &HubService{} }

// DetectHubGateway 探测 DSH 本地 OpenAI 网关是否可用。
func (s *HubService) DetectHubGateway() HubGatewayStatus { return DetectHubGateway() }

// ListHubModels 拉取网关模型目录。
func (s *HubService) ListHubModels() ([]HubModel, error) { return ListHubModels() }

// ListHubReasoningEfforts 拉取各模型推理档位视图。
func (s *HubService) ListHubReasoningEfforts() ([]HubReasoningEffort, error) {
	return ListHubReasoningEfforts()
}

// ListHubAccounts 读取 DSH jet-hub 账号池（多 provider 凭证/额度，只读）。
func (s *HubService) ListHubAccounts() ([]HubAccount, error) {
	return ListHubAccounts()
}

// ListHubCheckin 读取 DSH 签到/信用领取状态（只读）。
func (s *HubService) ListHubCheckin() (*HubCheckin, error) {
	return ListHubCheckin()
}

// ListHubUsage 读取 DSH 用量统计（最近 N 天，只读）。
func (s *HubService) ListHubUsage(limitDays int) (*HubUsage, error) {
	return ListHubUsage(limitDays)
}

// ListMarketPlugins 列出市场可安装插件。
func (s *HubService) ListMarketPlugins() ([]MarketPlugin, error) { return ListMarketPlugins() }

// ListInstalledPlugins 列出已安装插件及其启用状态。
func (s *HubService) ListInstalledPlugins() ([]InstalledPlugin, error) {
	return ListInstalledPlugins()
}

// InstallPlugin 在 DSH profile 中安装插件（pnpm add）。
func (s *HubService) InstallPlugin(name, version string) error {
	return InstallPlugin(name, version)
}

// UninstallPlugin 卸载插件（pnpm remove）。
func (s *HubService) UninstallPlugin(name string) error { return UninstallPlugin(name) }

// SetPluginEnabled 启停插件（维护 dsh.profile.bundles）。
func (s *HubService) SetPluginEnabled(name string, enabled bool) error {
	return SetPluginEnabled(name, enabled)
}
