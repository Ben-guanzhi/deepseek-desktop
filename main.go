package main

// main.go — Wails v3 应用入口。
//
// ⚠️ 2026-11-21 事故重建稿（审计事故记录）：原 main.go 被 X1 调研期间被中断的
// 探针脚本覆写丢失（磁盘无备份/无 git/无卷影副本），本文基于现有代码面重建：
//   - 5 个服务构造签名（settings.go/sessionstore.go/chat.go/hubservice.go/updater.go）
//   - 20 个事件注册名（frontend/bindings/events/index.js 是注册镜像——权威）
//   - ChatService 依赖注入契约（chat.go: settingsService/sessionStore 从 ctx 取）
//   - RegisterScheduler（scheduler.go）+ shutdown（chat.go 引用全局 scheduler）
//   - MCP/外部插件/权限装配面（chat.go NewChatService 自含 + main 补充外部注册）
//
// 重建后**必须**跑全量门禁（原 main 的细节如启动日志/菜单/单实例选项如有遗漏，
// 由门禁 + 前端联调发现——诚实记录于 SESSION_IMPORT.md §事故）。

import (
	"embed"
	"log"

	"github.com/wailsapp/wails/v3/pkg/application"
)

//go:embed all:frontend/dist
var assets embed.FS

func main() {
	// Phase 3：无头模式优先（--mode rpc / -p "..."），不启动 Wails 窗口。
	if mode, printArg := parseHeadless(); mode == "rpc" {
		if err := runRPC(); err != nil {
			log.Fatal(err)
		}
		return
	} else if printArg != "" {
		if err := runPrint(printArg); err != nil {
			log.Fatal(err)
		}
		return
	}

	app := NewApp()
	app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:     "deepseek-desktop",
		Width:     1280,
		Height:    800,
		MinWidth:  900,
		MinHeight: 600,
		URL:       "/",
	})

	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}

// NewApp 组装 Wails 应用（服务注册 + 事件注册 + 生命周期钩子）。
func NewApp() *application.App {
	// ── 服务实例 ──
	settingsSvc := NewSettingsService()
	// ChatService 的 ctx 依赖（settings/sessionStore）在构造前注入 AppContext——
	// 依赖声明（Dependency{Key,...}）由 ctx.Set 语义承载（appcontext.go Resolve）。
	ctx := NewAppContext()
	store, err := NewSessionStore()
	if err != nil {
		log.Fatalf("会话存储初始化失败: %v", err)
	}
	ctx.Set("settings", settingsProvider(settingsSvc))
	ctx.Set("sessionStore", store)

	chatSvc := NewChatService(ctx)
	hubSvc := NewHubService()
	updateSvc := newUpdateService()

	// 全局调度器（定时任务——toolschedule.go 引用全局 scheduler）
	RegisterScheduler(chatSvc)

	// 外部插件注册表装配（P1：stdio JSONL 钩子——ChatService 构造时已建空表，
	// settings 的 ExternalPlugins 在 SaveSettings 路径由 SetDshPluginHostEnabled 应用）
	SetDshPluginHostEnabled(settingsSvc.GetSettings().DshPluginHostEnabled,
		settingsSvc.GetSettings().DshPluginHostDir,
		settingsSvc.GetSettings().DshPluginHostNode)

	// 应用上下文注册（供后续会话期组件解析——与测试 harness 同一注册面）
	ctx.Set("chatService", chatSvc)

	// ── Wails 应用 ──
	app := application.New(application.Options{
		Name: "deepseek-desktop",
		Services: []application.Service{
			application.NewService(settingsSvc),
			application.NewService(store),
			application.NewService(chatSvc),
			application.NewService(hubSvc),
			application.NewService(updateSvc),
		},
	})

	// ── 事件注册（20 个；清单与 frontend/bindings/events/index.js 镜像）──
	application.RegisterEvent[AgentSettledEvent]("agent:settled")
	application.RegisterEvent[ToolStartEvent]("tool:start")
	application.RegisterEvent[ToolUpdateEvent]("tool:update")
	application.RegisterEvent[ToolEndEvent]("tool:end")
	application.RegisterEvent[ToolDiffEvent]("tool:diff")
	application.RegisterEvent[CompactionStartEvent]("compaction:start")
	application.RegisterEvent[CompactionEndEvent]("compaction:end")
	application.RegisterEvent[RetryEvent]("chat:retry")
	application.RegisterEvent[ChatUsageEvent]("chat:usage")
	application.RegisterEvent[toolConfirmRequest]("tool:confirm")
	application.RegisterEvent[questionRequest]("question:ask")
	application.RegisterEvent[questionAnswer]("question:answer")
	application.RegisterEvent[planReviewRequest]("plan:review")
	application.RegisterEvent[SubagentSettledEvent]("subagent:settled")
	application.RegisterEvent[TeamSettledEvent]("team:settled")
	application.RegisterEvent[RunningEvent]("chat:running")

	// ── 生命周期：应用关闭时停调度器/终止子进程/清理内存态 ──
	app.OnShutdown(func() {
		chatSvc.shutdown()
	})

	// MCP/外部插件注册表在 ChatService 构造时装配（SetMCPSource）；
	// 应用退出后进程结束，无需额外 teardown（shutdown 已覆盖）。
	return app
}
