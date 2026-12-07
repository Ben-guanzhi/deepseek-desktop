package main

// headless.go — 无头运行入口（蓝图 Phase 3）。
//
// 复用同一份 Agent Core / AgentSession，不启动 Wails 窗口：
//   - --mode rpc：stdio JSONL RPC 服务器（对齐 Pi RPC）。
//   - -p "..." / --print "..." / --mode print "..."：一次性提示，打印 assistant 结果。
//
// 数据目录仍走 home.go（可用 DEEPSEEK_DESKTOP_HOME 覆盖），设置走默认配置文件。

import (
	"fmt"
	"os"
)

// parseHeadless 解析无头模式标志，返回 (mode, printArg)。
func parseHeadless() (mode, printArg string) {
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--mode" && i+1 < len(args) {
			mode = args[i+1]
			i++
			if mode == "print" && i+1 < len(args) {
				printArg = args[i+1]
				i++
			}
		} else if a == "-p" || a == "--print" {
			if i+1 < len(args) {
				printArg = args[i+1]
				i++
			}
		}
	}
	return mode, printArg
}

// runRPC 启动 stdio JSONL RPC 服务器。
func runRPC() error {
	settingsSvc := NewSettingsService()
	store, err := NewSessionStore()
	if err != nil {
		return err
	}
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", settingsProvider(settingsSvc))
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)
	srv := newRPCServer(os.Stdin, os.Stdout, cs, store, ctx)
	return srv.Serve()
}

// runPrint 执行一次提示并把 assistant 结果打印到 stdout。
func runPrint(arg string) error {
	settingsSvc := NewSettingsService()
	store, err := NewSessionStore()
	if err != nil {
		return err
	}
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", settingsProvider(settingsSvc))
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)

	id, err := store.CreateSession()
	if err != nil {
		return err
	}
	session := cs.newAgentSession()
	if err := session.Prompt(ctx, id, []ChatMessage{{Role: "user", Content: arg}}, "", ""); err != nil {
		return err
	}
	msgs, err := store.GetMessages(id)
	if err != nil {
		return err
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" && msgs[i].Content != "" {
			fmt.Println(msgs[i].Content)
			return nil
		}
	}
	return nil
}
