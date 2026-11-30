package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// 可选的本机 Pi CLI 子进程集成（Phase 2）。
//
// Pi（https://github.com/earendil-works/pi）是 Node 实现的 coding agent。启用 UsePiCLI 后，
// 对话不再走内置 Go 工具循环，而是以工作区为 cwd 调用：
//
//	pi --mode json --no-session
//
// 并把 prompt 经 stdin 传入（避免 Windows 命令行长度限制）。Pi 的 JSONL 事件流中，
// text_delta / thinking_delta 分别转发为 chat:delta / chat:reasoning 事件，前端可像
// 内置模型一样增量渲染。Pi 自己执行工具，因此不经过本应用的逐次确认门禁（UI 已注明）。
//
// 注意：JSON/RPC 模式把 stdout 保留给协议记录，诊断信息在 stderr；此处只在失败时读取 stderr。

// piStreamKind 区分 Pi 输出块类型。
type piStreamKind int

const (
	piTextDelta piStreamKind = iota
	piThinkingDelta
)

// piStreamEvent 一条转发给 UI 的 Pi 输出增量。
type piStreamEvent struct {
	Kind  piStreamKind
	Delta string
}

// piJSONEvent Pi --mode json 的 JSONL 事件（只声明本应用关心的字段）。
// 详见 Pi docs/json.md。
type piJSONEvent struct {
	Type string `json:"type"`
	// AssistantMessageEvent 是 message_update 的内嵌增量事件。
	AssistantMessageEvent struct {
		Type  string `json:"type"` // text_delta | thinking_delta | ...
		Delta string `json:"delta"`
	} `json:"assistantMessageEvent"`
	// Message 在 message_end 中携带权威消息；stopReason=error 时 errorMessage 有值。
	Message struct {
		Role         string `json:"role"`
		StopReason   string `json:"stopReason"`
		ErrorMessage string `json:"errorMessage"`
	} `json:"message"`
	ErrorMessage string `json:"errorMessage"`
	FinalError   string `json:"finalError"`
}

// resolvePiBinary 解析 Pi 可执行文件：
//   - 空 → 默认 "pi"
//   - 含路径分隔符/绝对路径 → 原样校验存在性
//   - 纯文件名 → 从 PATH 查找（Windows 会匹配 .cmd/.bat/.exe）
func resolvePiBinary(setting string) (string, error) {
	bin := strings.TrimSpace(setting)
	if bin == "" {
		bin = defaultPiBinary
	}
	if strings.ContainsAny(bin, `/\`) || filepath.IsAbs(bin) {
		if _, err := filepath.Abs(bin); err != nil {
			return "", fmt.Errorf("Pi 路径无效：%w", err)
		}
		if _, err := exec.LookPath(bin); err != nil {
			return "", fmt.Errorf("未找到 Pi 可执行文件 %q：请安装 Pi（npm i -g @earendil-works/pi-coding-agent）或在设置中填写绝对路径", bin)
		}
		return bin, nil
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return "", fmt.Errorf("未在 PATH 中找到 %q：请安装 Pi（npm i -g @earendil-works/pi-coding-agent）或在设置中填写绝对路径", bin)
	}
	return path, nil
}

// newPiCommand 构造可跨平台执行的 Pi 命令。
// Windows 上 npm 全局安装通常生成 .cmd（CreateProcess 不能直接执行批处理），需要经 cmd /c；
// PowerShell 脚本则经 powershell -File 执行。
// 注意：这里不用 exec.CommandContext —— 其默认 Cancel 只杀直接子进程（cmd.exe），
// 会先于 taskkill 破坏进程树关系；取消由 runPiStream 的 watcher 统一 killProcessTree。
func newPiCommand(bin string, args []string) *exec.Cmd {
	var cmd *exec.Cmd
	if isWindows() {
		switch strings.ToLower(filepath.Ext(bin)) {
		case ".cmd", ".bat":
			cmd = exec.Command("cmd", append([]string{"/c", bin}, args...)...)
		case ".ps1":
			cmd = exec.Command("powershell", append([]string{"-NoProfile", "-ExecutionPolicy", "Bypass", "-File", bin}, args...)...)
		default:
			cmd = exec.Command(bin, args...)
		}
	} else {
		cmd = exec.Command(bin, args...)
	}
	prepareProcessGroup(cmd)
	return cmd
}

// parsePiJSONLine 解析一行 JSONL；非 JSON / 无关注事件返回 ok=false。
func parsePiJSONLine(line string) (piJSONEvent, bool) {
	line = strings.TrimRight(line, "\r\n")
	line = strings.TrimSpace(line)
	if line == "" {
		return piJSONEvent{}, false
	}
	var ev piJSONEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil || ev.Type == "" {
		return piJSONEvent{}, false
	}
	return ev, true
}

// killProcessTree 终止进程及其子进程（Pi CLI 与内置 bash 工具共用）。
// Windows 下 npm 的 pi / cmd.exe 包装会留下孙进程继续持有 stdout 管道，
// 导致读取方阻塞到子进程自行结束；因此用 taskkill /T 结束整棵进程树。
// 非 Windows 用进程组（Setpgid 由调用方设置）负 pid 信号终止整组。
func killProcessTree(cmd *exec.Cmd) {
	killWholeTree(cmd)
}

// runPiStream 启动 Pi 并把事件流回传给 onEvent。
// prompt 经 stdin 传入；workDir 为工作区（Pi 的 cwd，决定其项目配置与工具作用范围）。
// 返回错误包括：启动失败、进程非零退出、Pi 事件流报告的错误。
func runPiStream(ctx context.Context, bin, prompt, workDir string, onEvent func(piStreamEvent)) error {
	// 对话历史可能超过 Windows 命令行长度限制，经 stdin 传入；
	// 同时提供一个简短的 positional prompt，确保 Pi 有明确的“首条消息”。
	args := []string{"--mode", "json", "--no-session", "--", "请根据标准输入中的对话记录，回复最后一条用户消息。"}
	cmd := newPiCommand(bin, args)
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.Stdin = strings.NewReader(prompt)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("无法读取 Pi 输出：%w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("无法启动 Pi（%s）：%w", bin, err)
	}

	// 取消时杀死整棵进程树（含 cmd.exe 的子进程）。
	runDone := make(chan struct{})
	defer close(runDone)
	go func() {
		select {
		case <-ctx.Done():
			killProcessTree(cmd)
		case <-runDone:
		}
	}()

	var reportedErr string
	reader := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			ev, ok := parsePiJSONLine(line)
			if ok {
				switch ev.Type {
				case "message_update":
					switch ev.AssistantMessageEvent.Type {
					case "text_delta":
						if ev.AssistantMessageEvent.Delta != "" && onEvent != nil {
							onEvent(piStreamEvent{Kind: piTextDelta, Delta: ev.AssistantMessageEvent.Delta})
						}
					case "thinking_delta":
						if ev.AssistantMessageEvent.Delta != "" && onEvent != nil {
							onEvent(piStreamEvent{Kind: piThinkingDelta, Delta: ev.AssistantMessageEvent.Delta})
						}
					}
				case "message_end":
					if ev.Message.StopReason == "error" && ev.Message.ErrorMessage != "" {
						reportedErr = ev.Message.ErrorMessage
					}
				case "auto_retry_end":
					if ev.FinalError != "" {
						reportedErr = ev.FinalError
					}
				}
				if ev.ErrorMessage != "" && reportedErr == "" {
					reportedErr = ev.ErrorMessage
				}
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				// stdout 读取失败时终止进程树，避免悬挂。
				killProcessTree(cmd)
			}
			break
		}
	}

	waitErr := cmd.Wait()
	if reportedErr != "" {
		return fmt.Errorf("%s", reportedErr)
	}
	if ctx.Err() != nil {
		return fmt.Errorf("Pi 请求已取消：%w", ctx.Err())
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return fmt.Errorf("Pi 进程异常退出：%w", waitErr)
		}
		return fmt.Errorf("Pi 进程异常退出：%v（stderr：%s）", waitErr, truncatePiText(msg, 2000))
	}
	return nil
}

// buildPiPrompt 把对话历史压平成 Pi 的一次性 prompt。
// Pi 的 JSON 模式按单次调用工作，本应用会话历史需显式注入；附件中的文本内联，
// 图片在 CLI 文本模式下无法传递（给出省略说明）。
func buildPiPrompt(messages []ChatMessage) string {
	renderBody := func(m ChatMessage) string {
		body := strings.TrimSpace(m.Content)
		var extras []string
		for _, a := range m.Attachments {
			switch a.Type {
			case "image":
				extras = append(extras, fmt.Sprintf("[图片附件 %s：Pi 命令行文本模式不支持内联图片，已省略]", a.Name))
			default:
				extras = append(extras, fmt.Sprintf("[附件 %s]\n%s", a.Name, a.Data))
			}
		}
		if len(extras) > 0 {
			if body != "" {
				body += "\n\n"
			}
			body += strings.Join(extras, "\n\n")
		}
		return body
	}

	if len(messages) == 1 {
		// 单条消息：直接作为 prompt，避免多余的转录包装。
		return renderBody(messages[0])
	}
	parts := make([]string, 0, len(messages))
	for _, m := range messages {
		role := m.Role
		if role == "" {
			role = "user"
		}
		parts = append(parts, fmt.Sprintf("[%s]\n%s", role, renderBody(m)))
	}
	if len(parts) == 0 {
		return ""
	}
	return "以下是此前的对话记录：\n\n" + strings.Join(parts, "\n\n") +
		"\n\n请基于以上对话，回复最后一条用户消息。"
}

// truncatePiText 限制 stderr 等诊断文本长度。
func truncatePiText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// streamViaPi 使用本机 Pi CLI 完成一轮对话（UsePiCLI 模式）。
// Pi 自带模型配置与工具执行，不需要本应用的 DeepSeek API Key / 内置工具定义。
// ctx 由 StopChat / 应用关闭取消，取消时 CommandContext 会杀死 Pi 子进程。
func (c *ChatService) streamViaPi(ctx context.Context, app *application.App, settings Settings, messages []ChatMessage, workspacePath string) error {
	bin, err := resolvePiBinary(settings.PiBinary)
	if err != nil {
		app.Event.Emit("chat:error", err.Error())
		return err
	}
	prompt := buildPiPrompt(messages)
	if strings.TrimSpace(prompt) == "" {
		err := fmt.Errorf("消息内容为空")
		app.Event.Emit("chat:error", err.Error())
		return err
	}
	err = runPiStream(ctx, bin, prompt, workspacePath, func(ev piStreamEvent) {
		if ev.Kind == piThinkingDelta {
			app.Event.Emit("chat:reasoning", chatDelta{Delta: ev.Delta})
			return
		}
		app.Event.Emit("chat:delta", chatDelta{Delta: ev.Delta})
	})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			// 用户主动停止：按正常结束处理，保留已生成的部分内容。
			app.Event.Emit("chat:done", "")
			return nil
		}
		app.Event.Emit("chat:error", err.Error())
		return err
	}
	app.Event.Emit("chat:done", "")
	return nil
}
