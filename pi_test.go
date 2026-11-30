package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestBuildPiPromptSingle 单条消息直接作为 prompt。
func TestBuildPiPromptSingle(t *testing.T) {
	got := buildPiPrompt([]ChatMessage{{Role: "user", Content: "  修复 main.go 的 bug  "}})
	if got != "修复 main.go 的 bug" {
		t.Fatalf("单条 prompt 不符: %q", got)
	}
}

// TestBuildPiPromptHistory 多条消息应带角色转录与收尾指令。
func TestBuildPiPromptHistory(t *testing.T) {
	got := buildPiPrompt([]ChatMessage{
		{Role: "user", Content: "列出目录"},
		{Role: "assistant", Content: "有 a.go"},
		{Role: "user", Content: "改一下 a.go"},
	})
	for _, want := range []string{"[user]\n列出目录", "[assistant]\n有 a.go", "[user]\n改一下 a.go", "回复最后一条用户消息"} {
		if !strings.Contains(got, want) {
			t.Fatalf("prompt 缺少 %q:\n%s", want, got)
		}
	}
}

// TestBuildPiPromptAttachments 文本附件内联，图片给出省略说明。
func TestBuildPiPromptAttachments(t *testing.T) {
	got := buildPiPrompt([]ChatMessage{{
		Role:    "user",
		Content: "看附件",
		Attachments: []MessageAttachment{
			{Type: "file", Name: "a.txt", Data: "hello"},
			{Type: "image", Name: "b.png", Data: "data:image/png;base64,QQ=="},
		},
	}})
	if !strings.Contains(got, "[附件 a.txt]\nhello") {
		t.Fatalf("文本附件未内联: %q", got)
	}
	if !strings.Contains(got, "图片附件 b.png") || !strings.Contains(got, "已省略") {
		t.Fatalf("图片附件应注明省略: %q", got)
	}
}

// TestParsePiJSONLine 解析 Pi 的 JSONL 事件。
func TestParsePiJSONLine(t *testing.T) {
	ev, ok := parsePiJSONLine(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"Hi"}}`)
	if !ok || ev.Type != "message_update" || ev.AssistantMessageEvent.Delta != "Hi" {
		t.Fatalf("解析 text_delta 失败: %+v ok=%v", ev, ok)
	}
	if _, ok := parsePiJSONLine("not json"); ok {
		t.Fatal("非 JSON 行应被忽略")
	}
	ev, ok = parsePiJSONLine(`{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"boom"}}`)
	if !ok || ev.Message.ErrorMessage != "boom" {
		t.Fatalf("解析错误消息失败: %+v", ev)
	}
}

// TestResolvePiBinaryMissing 不存在的显式路径应给出安装引导。
func TestResolvePiBinaryMissing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "definitely-not-pi")
	_, err := resolvePiBinary(missing)
	if err == nil {
		t.Fatal("不存在的 Pi 路径应报错")
	}
	if !strings.Contains(err.Error(), "未找到 Pi 可执行文件") {
		t.Fatalf("错误应含安装引导: %v", err)
	}
}

// fakePiCommand 在临时目录创建假 Pi 可执行文件，返回其路径。
func fakePiCommand(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	if runtime.GOOS == "windows" {
		p := filepath.Join(dir, "fake-pi.cmd")
		content := "@echo off\r\n" + strings.ReplaceAll(script, "\n", "\r\n")
		if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
			t.Fatalf("写假命令: %v", err)
		}
		return p
	}
	p := filepath.Join(dir, "fake-pi.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatalf("写假命令: %v", err)
	}
	return p
}

// TestRunPiStream 验证 JSONL 增量转发与正常退出。
func TestRunPiStream(t *testing.T) {
	script := `echo {"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"Hello"}}
echo {"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"think"}}
echo {"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":" world"}}
echo {"type":"message_end","message":{"role":"assistant","stopReason":"stop"}}
echo {"type":"agent_settled","aborted":false}
`
	bin := fakePiCommand(t, script)
	var text, reasoning strings.Builder
	err := runPiStream(context.Background(), bin, "prompt", t.TempDir(), func(ev piStreamEvent) {
		switch ev.Kind {
		case piTextDelta:
			text.WriteString(ev.Delta)
		case piThinkingDelta:
			reasoning.WriteString(ev.Delta)
		}
	})
	if err != nil {
		t.Fatalf("runPiStream: %v", err)
	}
	if text.String() != "Hello world" {
		t.Fatalf("文本增量不符: %q", text.String())
	}
	if reasoning.String() != "think" {
		t.Fatalf("推理增量不符: %q", reasoning.String())
	}
}

// TestRunPiStreamEventError Pi 在事件流中报告错误时应返回该错误。
func TestRunPiStreamEventError(t *testing.T) {
	script := `echo {"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"model overloaded"}}
`
	bin := fakePiCommand(t, script)
	err := runPiStream(context.Background(), bin, "prompt", t.TempDir(), nil)
	if err == nil || !strings.Contains(err.Error(), "model overloaded") {
		t.Fatalf("应返回事件流错误: %v", err)
	}
}

// TestRunPiStreamExitError 非零退出且无事件错误时应带上 stderr。
func TestRunPiStreamExitError(t *testing.T) {
	script := `echo pi-config-broken 1>&2
exit /b 3
`
	if runtime.GOOS != "windows" {
		script = "echo pi-config-broken 1>&2\nexit 3\n"
	}
	bin := fakePiCommand(t, script)
	err := runPiStream(context.Background(), bin, "prompt", t.TempDir(), nil)
	if err == nil || !strings.Contains(err.Error(), "pi-config-broken") {
		t.Fatalf("应带上 stderr: %v", err)
	}
}

// TestRunPiStreamCanceled 取消上下文后应杀死 Pi 子进程并尽快返回。
func TestRunPiStreamCanceled(t *testing.T) {
	script := "ping -n 6 127.0.0.1 >nul\n"
	if runtime.GOOS != "windows" {
		script = "sleep 5\n"
	}
	bin := fakePiCommand(t, script)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err := runPiStream(ctx, bin, "prompt", t.TempDir(), nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("应返回 context.Canceled，实际 %v", err)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("取消后应尽快返回，实际耗时 %v", elapsed)
	}
}

// TestStopChatCancels StopChat(sessionID) 精确取消该会话的运行；未登记时为空操作。
// P4：并发控制改为每会话 run 注册表。
func TestStopChatCancels(t *testing.T) {
	c := &ChatService{runs: NewRunRegistry(2)}
	ctx, cancel := context.WithCancel(context.Background())
	if err := c.runs.Begin(ctx, "s1", cancel); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	c.StopChat("s1")
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("StopChat 未取消上下文")
	}
	c.runs.End("s1")
	c.StopChat("s1") // 未登记时不应 panic
	c.StopChat("")   // 全局停止也不应 panic
}

// TestShutdownCancelsRun 关闭时应取消并等待当前运行退出；无运行时快速返回。
func TestShutdownCancelsRun(t *testing.T) {
	c := &ChatService{runs: NewRunRegistry(2)}
	ctx, cancel := context.WithCancel(context.Background())
	if err := c.runs.Begin(ctx, "s1", cancel); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	go func() {
		<-ctx.Done()
		c.runs.End("s1")
	}()
	start := time.Now()
	c.shutdown()
	if ctx.Err() == nil {
		t.Fatal("shutdown 应取消当前运行")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("shutdown 应在取消后快速返回，实际 %v", elapsed)
	}
	// 无运行时应立即返回
	start = time.Now()
	c.shutdown()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("无运行时 shutdown 应快速返回，实际 %v", elapsed)
	}
}

// TestKillProcessTree 验证取消时能结束 cmd 包装的子进程（否则 stdout 管道不关闭）。
func TestKillProcessTree(t *testing.T) {
	script := "ping -n 6 127.0.0.1 >nul\n"
	if runtime.GOOS != "windows" {
		script = "sleep 5\n"
	}
	bin := fakePiCommand(t, script)
	cmd := newPiCommand(bin, nil)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	killProcessTree(cmd)
	buf := make([]byte, 1)
	_, readErr := stdout.Read(buf)
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		cmd.Wait()
		t.Fatalf("killProcessTree 后 stdout 未及时关闭，耗时 %v", elapsed)
	}
	_ = readErr
	_ = cmd.Wait()
}

// TestNewPiCommandWrapsCmd Windows 下 .cmd 需经 cmd /c 执行。
func TestNewPiCommandWrapsCmd(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("仅 Windows")
	}
	cmd := newPiCommand(`C:\npm\pi.cmd`, []string{"--mode", "json"})
	base := strings.ToLower(filepath.Base(cmd.Args[0]))
	if len(cmd.Args) < 4 || (base != "cmd" && base != "cmd.exe") {
		t.Fatalf("应经 cmd /c 包装: %v", cmd.Args)
	}
	if cmd.Args[1] != "/c" || cmd.Args[2] != `C:\npm\pi.cmd` {
		t.Fatalf("cmd 参数不符: %v", cmd.Args)
	}
}
