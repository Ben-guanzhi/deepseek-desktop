package main

// smokeServices smoke 测试的装配结果（main.go 重建稿的测试辅助——
// 原 setup 定义在被覆写的 main.go 中，契约从 smoke_test.go 用法推断重建）。
type smokeServices struct {
	store *SessionStore
	chat  *ChatService
}

// setup 组装 smoke 测试依赖（与 NewApp 的生产装配同一模式，但用隔离 ctx
// 且不启动 Wails 运行时——GUI 端到端在无头沙箱中不可行）。
// store 经 ctx.Register 登记 dispose：ctx.Close（smoke_test 的 defer）时关闭 DB，
// 早于 testing 的 TempDir 清理。
func setup(ctx *AppContext) (*smokeServices, error) {
	settingsSvc := NewSettingsService()
	store, err := NewSessionStore()
	if err != nil {
		return nil, err
	}
	ctx.Register("settings", settingsProvider(settingsSvc), nil, nil)
	ctx.Register("sessionStore", store, nil, func() { _ = store.Close() })
	chat := NewChatService(ctx)
	return &smokeServices{store: store, chat: chat}, nil
}
