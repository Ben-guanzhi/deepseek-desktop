package main

// 外部插件（GAP_PLAN C2）：把 P5-1 的六类内部钩子经 stdio JSONL 暴露给
// 任意语言写的插件进程——「内部钩子体系升级为外部生态」。
//
// ── 形态 ───────────────────────────────────────────────────────────────
// 插件 = 一个可执行文件（配置进 settings.Plugins），长驻子进程：
//
//	宿主 → 插件：一行 JSON（HookEvent 的 JSON 视图 + name 字段）\n
//	插件 → 宿主：一行 JSON（{"block":bool,"rewrite":string,...} 或空行 = 放行）\n
//
// 与 MCP 的关系：MCP 暴露的是**能力**（工具/资源），插件暴露的是**干预点**
// （事件 + 可改写）。两者都是 stdio JSON，但协议不同——MCP 是 JSON-RPC 2.0，
// 这里是极简的单行请求/响应（插件作者不必实现 JSON-RPC 栈）。
//
// ── 安全模型 ───────────────────────────────────────────────────────────
// 插件是**用户显式配置**的本机可执行文件（与 MCP 同级信任）：
//   - 项目级不可配置（config.jsonc 白名单里没有它）——否则 clone 仓库 = 执行任意代码；
//   - 每次调用有超时（插件卡死不拖垮对话）；
//   - 插件崩溃/输出坏 JSON → 该次调用降级为「放行 + 记日志」（degrade-not-block），
//     连续失败 N 次自动停用该插件（防日志风暴）。
//
// ── 超时与生命周期 ─────────────────────────────────────────────────────
// 插件进程在 Sync 时启动、Shutdown 时整树终止（复用 prepareProcessGroup）。
// 同一插件串行调用（一次一事件）：钩子语义要求顺序观察。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// 外部插件的设置字段与全局常量。
const (
	pluginCallTimeout = 5 * time.Second // 单次钩子调用超时
	pluginMaxFailures = 5               // 连续失败 N 次自动停用
)

// ExternalPluginConfig 一个外部插件配置（settings.ExternalPlugins）。
type ExternalPluginConfig struct {
	Name    string   `json:"name"`
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
	Env     []string `json:"env,omitempty"` // KEY=VALUE
	Enabled bool     `json:"enabled"`
	// Events 可选：只订阅这些钩子（留空 = 全部六类）。
	Events []string `json:"events,omitempty"`
}

// hookEventWire 钩子事件的 JSON 视图（发给插件的一行）。
// HookEvent 本身不序列化（字段无 tag），这里显式映射。
type hookEventWire struct {
	Name              string         `json:"name"` // 钩子名
	SessionID         string         `json:"sessionId"`
	ToolName          string         `json:"toolName,omitempty"`
	ToolArgs          map[string]any `json:"toolArgs,omitempty"`
	ToolResult        string         `json:"toolResult,omitempty"`
	PromptRole        string         `json:"promptRole,omitempty"`
	PromptContent     string         `json:"promptContent,omitempty"`
	CompactionPrompt  string         `json:"compactionPrompt,omitempty"`
	CompactionSummary string         `json:"compactionSummary,omitempty"`
}

// hookOutcomeWire 插件返回的 JSON 视图（空行或空对象 = 放行不改写）。
type hookOutcomeWire struct {
	Block   bool   `json:"block,omitempty"`
	Rewrite string `json:"rewrite,omitempty"`
}

// externalPlugin 一个长驻插件进程。
type externalPlugin struct {
	cfg ExternalPluginConfig

	mu       sync.Mutex
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stdout   *bufio.Reader
	nextID   int64
	failures int
	disabled bool
	closed   bool

	// writeMu 串行化写帧（请求-响应是单行的，读侧按行配对）。
	writeMu sync.Mutex
}

// externalPluginRegistry 全部插件的宿主（并入 ChatService 生命周期）。
type externalPluginRegistry struct {
	mu      sync.Mutex
	cfgs    []ExternalPluginConfig
	plugins map[string]*externalPlugin
	dirty   bool
}

var errPluginClosed = errors.New("插件已关闭")

// NewExternalPluginRegistry 构造空注册表。
func NewExternalPluginRegistry() *externalPluginRegistry {
	return &externalPluginRegistry{plugins: map[string]*externalPlugin{}}
}

// SetConfigs 更新插件配置（settings 保存后调用）。
func (r *externalPluginRegistry) SetConfigs(cfgs []ExternalPluginConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfgs = append([]ExternalPluginConfig(nil), cfgs...)
	r.dirty = true
}

// enabledFor 返回订阅了该钩子的启用插件（Sync 惰性执行：首次调用时应用新配置）。
//
// **杀进程在锁外**（审计 B1，2026-11-16）：配置变更时被移除/改配的插件需要
// shutdown（kill + Wait，每插件最长 5.1s）——修复前在注册表锁内执行，
// 期间所有钩子分发（每次工具调用都经过本函数）被冻结最长 N×5.1s。
// 现在锁内只重建实例表、收集待关闭插件，锁外逐个关闭：各插件有独立 p.mu，
// 顺序无关；新表在锁内已就绪，并发 enabledFor 不会再引用旧实例。
func (r *externalPluginRegistry) enabledFor(name HookName) []*externalPlugin {
	var toShutdown []*externalPlugin
	r.mu.Lock()
	if r.dirty {
		// 重新构建插件实例表；被移除/改配的插件延后到锁外关闭。
		old := r.plugins
		r.plugins = map[string]*externalPlugin{}
		for _, cfg := range r.cfgs {
			if !cfg.Enabled || strings.TrimSpace(cfg.Name) == "" {
				continue
			}
			if prev, ok := old[cfg.Name]; ok {
				// 配置未变的沿用原进程（命令/参数比较）
				if samePluginConfig(prev.cfg, cfg) {
					r.plugins[cfg.Name] = prev
					continue
				}
				toShutdown = append(toShutdown, prev)
			}
			r.plugins[cfg.Name] = &externalPlugin{cfg: cfg}
		}
		for name, p := range old {
			if _, keep := r.plugins[name]; !keep {
				toShutdown = append(toShutdown, p)
			}
		}
		r.dirty = false
	}
	var out []*externalPlugin
	for _, p := range r.plugins {
		if !subscribes(p.cfg, name) {
			continue
		}
		out = append(out, p)
	}
	r.mu.Unlock()
	for _, p := range toShutdown {
		p.shutdown()
	}
	return out
}

// samePluginConfig 判断配置是否等价（沿用进程用）。
func samePluginConfig(a, b ExternalPluginConfig) bool {
	if a.Command != b.Command || a.Enabled != b.Enabled ||
		strings.Join(a.Args, "\x00") != strings.Join(b.Args, "\x00") ||
		strings.Join(a.Env, "\x00") != strings.Join(b.Env, "\x00") ||
		strings.Join(a.Events, "\x00") != strings.Join(b.Events, "\x00") {
		return false
	}
	return true
}

// subscribes 判断插件是否订阅了该钩子（Events 为空 = 全部六类）。
func subscribes(cfg ExternalPluginConfig, name HookName) bool {
	if len(cfg.Events) == 0 {
		return true
	}
	for _, e := range cfg.Events {
		if strings.EqualFold(strings.TrimSpace(e), string(name)) {
			return true
		}
	}
	return false
}

// Shutdown 关闭全部插件进程（ChatService.shutdown 调用）。
// 杀进程在锁外（审计 B1，与 enabledFor 同理）。
func (r *externalPluginRegistry) Shutdown() {
	r.mu.Lock()
	plugins := r.plugins
	r.plugins = map[string]*externalPlugin{}
	r.mu.Unlock()
	for _, p := range plugins {
		p.shutdown()
	}
}

// dispatch 把事件发给所有订阅该钩子的启用插件（Extension Host 的统一拦截入口）。
// 失败策略按钩子职责分类：
//   - 安全闸门（HookToolCall）：插件失败/超时/已自动停用 → fail-closed（Block=true 并记录原因）；
//   - 非安全钩子（session_start/turn_end/tool_result/compaction/prompt）：fail-open 记日志继续。
//
// 用户显式配置 Enabled=false 的插件不在 enabledFor 列表中（尊重显式关闭意愿，不视为故障）。
func (r *externalPluginRegistry) dispatch(ctx context.Context, name HookName, ev *HookEvent) HookOutcome {
	plugins := r.enabledFor(name)
	if len(plugins) == 0 {
		return HookOutcome{}
	}
	security := isSecurityGateHook(name)
	wire := hookEventWire{
		Name:              string(name),
		SessionID:         ev.SessionID,
		ToolName:          ev.ToolName,
		ToolArgs:          ev.ToolArgs,
		ToolResult:        ev.ToolResult,
		PromptRole:        ev.PromptRole,
		PromptContent:     ev.PromptContent,
		CompactionPrompt:  ev.CompactionPrompt,
		CompactionSummary: ev.CompactionSummary,
	}
	var final HookOutcome
	for _, p := range plugins {
		// 自动停用（连续失败达上限）的安全插件：它仍在 enabledFor 列表里但无法履职。
		p.mu.Lock()
		autoDisabled := p.disabled && !p.closed
		p.mu.Unlock()
		if autoDisabled {
			if security {
				reason := fmt.Sprintf("外部插件 %q 已自动停用（连续失败 %d 次），安全闸门 fail-closed 阻止工具执行", p.cfg.Name, pluginMaxFailures)
				log.Printf("%s（%s）", reason, name)
				return HookOutcome{Block: true, Disabled: true, BlockReason: reason, Err: errors.New(reason)}
			}
			continue
		}
		out, err := p.dispatch(ctx, wire)
		if err != nil {
			if security {
				// 门卫自身异常时放行等于绕过安全检查：fail-closed 阻断并给模型可读原因。
				log.Printf("外部插件 %q 处理安全钩子 %s 失败（fail-closed 阻断）: %v", p.cfg.Name, name, err)
				return HookOutcome{
					Block:       true,
					Err:         err,
					BlockReason: fmt.Sprintf("外部安全插件 %q 异常（%v），安全闸门按 fail-closed 阻止工具执行", p.cfg.Name, err),
				}
			}
			log.Printf("外部插件 %q 处理 %s 失败（已降级继续）: %v", p.cfg.Name, name, err)
			continue
		}
		if out.Block {
			log.Printf("外部插件 %q 阻止了 %s（tool=%s）", p.cfg.Name, name, ev.ToolName)
			out.BlockReason = strings.TrimSpace(out.BlockReason)
			return out
		}
		if out.Rewrite != "" {
			final.Rewrite = out.Rewrite
		}
	}
	return final
}

// sanitizeExternalPlugins 外部插件配置清洗（M1，对齐 sanitizeMCPServers）：
// trim 字段、丢弃空名/空命令条目、同名**后者覆盖**（声明式「后写生效」，与
// sanitizeMCPServers 一致）、Args/Env 去空白、Events 归一为已知钩子名（未知钩子
// 丢弃——后端不认识的订阅只会永远收不到事件，留着是误导）。
// 输出顺序 = 同名条目**首次**出现的位置（覆盖不改变它在配置列表中的槽位）。
func sanitizeExternalPlugins(in []ExternalPluginConfig) []ExternalPluginConfig {
	byName := map[string]ExternalPluginConfig{}
	order := []string{}
	for _, cfg := range in {
		cfg.Name = strings.TrimSpace(cfg.Name)
		cfg.Command = strings.TrimSpace(cfg.Command)
		if cfg.Name == "" || strings.ContainsAny(cfg.Name, " \t\r\n") || cfg.Command == "" {
			continue
		}
		if _, exists := byName[cfg.Name]; !exists {
			order = append(order, cfg.Name)
		}
		byName[cfg.Name] = cfg // 后者覆盖
	}
	out := make([]ExternalPluginConfig, 0, len(order))
	for _, name := range order {
		cfg := byName[name]
		args := make([]string, 0, len(cfg.Args))
		for _, a := range cfg.Args {
			if a = strings.TrimSpace(a); a != "" {
				args = append(args, a)
			}
		}
		env := make([]string, 0, len(cfg.Env))
		for _, e := range cfg.Env {
			if e = strings.TrimSpace(e); e != "" && strings.Contains(e, "=") {
				env = append(env, e)
			}
		}
		events := make([]string, 0, len(cfg.Events))
		for _, e := range cfg.Events {
			e = strings.ToLower(strings.TrimSpace(e))
			if e == "" {
				continue
			}
			if isKnownHookName(e) {
				events = append(events, e)
			}
		}
		cfg.Args = args
		cfg.Env = env
		cfg.Events = events
		out = append(out, cfg)
	}
	return out
}

// isKnownHookName 是否为已知钩子名（与 HookName 常量一致）。
func isKnownHookName(name string) bool {
	switch HookName(name) {
	case HookSessionStart, HookTurnEnd, HookToolCall, HookToolResult, HookCompaction, HookPrompt:
		return true
	}
	return false
}

// start 启动插件进程（幂等）。
//
// **整个启动过程持锁**：若只在「检查 cmd != nil」时持锁，两个 goroutine
// 会同时看到 nil、各自生成一个进程——只有最新的 stdin/stdout 被登记，
// 先前的进程成了孤儿（永不退出、句柄不释放，Shutdown 也杀不到它）。
// exec.Start 耗时可接受（一次性的），串行换来正确性。
func (p *externalPlugin) start() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errPluginClosed
	}
	if p.cmd != nil {
		return nil // 已启动（进程退出探测交给 dispatch 的失败路径）
	}

	cmd := exec.Command(p.cfg.Command, p.cfg.Args...)
	if len(p.cfg.Env) > 0 {
		cmd.Env = append(os.Environ(), p.cfg.Env...)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("plugin: 创建 stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("plugin: 创建 stdout: %w", err)
	}
	prepareProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("plugin: 启动 %q 失败: %w", p.cfg.Command, err)
	}
	p.cmd = cmd
	p.stdin = stdin
	p.stdout = bufio.NewReader(stdout)
	return nil
}

// dispatch 发送一个事件并等待响应（单行协议）。
//
// 超时 5s；超时/崩溃/坏 JSON 都降级为「放行」并计一次失败，
// 连续 pluginMaxFailures 次失败自动停用（防日志风暴）。
//
// 超时即废弃连接（审计 A5，2026-11-13）：超时/取消返回时，内层 goroutine 仍
// 阻塞在 stdout.ReadString——若复用连接，下一次 dispatch 会与这个「幽灵读者」
// 并发读同一个（非线程安全的）bufio.Reader，且到达的行被任意一方消费：
// 插件对事件 N 的响应可能被当成事件 N+1 的 Block/Rewrite 判定（安全闸门路径上
// 张冠李戴；「连续失败自动停用」只是概率性止损，前 4 次超时窗口内错配完全可能）。
// 因此超时/取消即杀进程并清空句柄（resetProcess），下次 dispatch 由 start()
// 拉起新进程——迟到的响应行随旧进程一起作废，协议永远从干净状态开始。
func (p *externalPlugin) dispatch(ctx context.Context, wire hookEventWire) (HookOutcome, error) {
	p.mu.Lock()
	if p.disabled || p.closed {
		p.mu.Unlock()
		return HookOutcome{}, errPluginClosed
	}
	p.mu.Unlock()

	if err := p.start(); err != nil {
		p.recordFailure()
		return HookOutcome{}, err
	}

	payload, err := json.Marshal(wire)
	if err != nil {
		p.recordFailure()
		return HookOutcome{}, err
	}

	// 写帧 + 读响应：同一互斥（单行协议下请求响应配对按行天然成立，
	// 串行化避免两个 goroutine 的行交错）。
	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	type result struct {
		line []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		p.mu.Lock()
		stdin, stdout := p.stdin, p.stdout
		p.mu.Unlock()
		if stdin == nil || stdout == nil {
			done <- result{nil, errPluginClosed}
			return
		}
		if _, werr := stdin.Write(append(payload, '\n')); werr != nil {
			done <- result{nil, werr}
			return
		}
		line, rerr := stdout.ReadString('\n')
		done <- result{[]byte(strings.TrimRight(line, "\r\n")), rerr}
	}()

	select {
	case <-ctx.Done():
		// 审计 A5：取消同样留下幽灵读者，必须一并废弃连接。
		p.recordFailure()
		p.resetProcess()
		return HookOutcome{}, ctx.Err()
	case <-time.After(pluginCallTimeout):
		p.recordFailure()
		p.resetProcess()
		return HookOutcome{}, fmt.Errorf("插件 %q 响应超时（%v），已废弃该连接（下次调用重建进程）", p.cfg.Name, pluginCallTimeout)
	case res := <-done:
		if res.err != nil {
			p.recordFailure()
			return HookOutcome{}, res.err
		}
		out, perr := parsePluginOutcome(res.line)
		if perr != nil {
			p.recordFailure()
			return HookOutcome{}, perr
		}
		p.recordSuccess()
		return out, nil
	}
}

// resetProcess 废弃当前插件进程连接（审计 A5）：杀进程——让仍阻塞在
// stdout.ReadString 的幽灵读者以错误退出（done 为缓冲通道，不泄漏）、
// 迟到的响应行随旧进程作废；清空 cmd/stdin/stdout，下次 dispatch 由
// start() 重新拉起。与 shutdown 不同：不改 closed/disabled——该插件只是
// 这次没赶上，不是被判死刑。调用方须持有 writeMu（与 dispatch 的超时分支
// 同一持有链：writeMu → p.mu，无反向路径，无死锁环）。
//
// **不等待进程回收**（审计 A5 修复期的实测回归）：resetProcess 位于钩子
// 分发路径上，等待会让每次超时的调用多付最长 5s（TestExternalPluginTimeout
// 的耗时上界因此被击穿）。start() 只检查 p.cmd == nil，新进程无需等旧进程
// 完全回收；被杀进程的资源由后台 goroutine Wait 兜底，不产生僵尸。
func (p *externalPlugin) resetProcess() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd == nil {
		return
	}
	cmd := p.cmd
	// 异步终止（审计 P2，2026-11-19）：taskkill /T 同步等待可能耗 1-2s
	//（挂住进程树 + Windows 句柄回收），发生在超时 dispatch 的返回路径上
	// 会让「超时响应」慢 40%（实测 5s → 7.15s）。移到后台：p.cmd 已置 nil，
	// 下次 dispatch 由 start() 拉新进程，与旧进程的终止互不依赖；
	// killProcessTree 自带 PID 复用防护，后台执行同样安全。
	go func() {
		killProcessTree(cmd)
		_ = cmd.Wait() // 回收，防僵尸
	}()
	p.cmd = nil
	p.stdin = nil
	p.stdout = nil
}

// parsePluginOutcome 解析插件的一行响应。空行/空白 = 放行。
func parsePluginOutcome(line []byte) (HookOutcome, error) {
	trimmed := strings.TrimSpace(string(line))
	if trimmed == "" {
		return HookOutcome{}, nil
	}
	var w hookOutcomeWire
	if err := json.Unmarshal([]byte(trimmed), &w); err != nil {
		return HookOutcome{}, fmt.Errorf("插件输出不是有效 JSON: %w", err)
	}
	return HookOutcome{Block: w.Block, Rewrite: w.Rewrite}, nil
}

// recordSuccess / recordFailure 连续失败计数（成功清零；达上限自动停用）。
func (p *externalPlugin) recordSuccess() {
	p.mu.Lock()
	p.failures = 0
	p.mu.Unlock()
}

func (p *externalPlugin) recordFailure() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failures++
	if p.failures >= pluginMaxFailures {
		p.disabled = true
		log.Printf("外部插件 %q 连续失败 %d 次，已自动停用", p.cfg.Name, p.failures)
	}
}

// shutdown 终止插件进程（整树）。
func (p *externalPlugin) shutdown() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.closed = true
	p.disabled = true
	if p.cmd != nil {
		killProcessTree(p.cmd)
		// Windows 上 taskkill/Process.Kill 异步回收：等待进程真正退出
		//（最多 5s），否则 TempDir 清理会撞上 exe 句柄未释放（实测 Access is denied，
		// 句柄延迟可达秒级——8 个并发启动的 goroutine 会放大这个窗口）。
		done := make(chan struct{})
		go func() { _ = p.cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
		// Wait 返回不代表 OS 已释放 exe 映射句柄；再给一点缓冲
		time.Sleep(100 * time.Millisecond)
	}
	if p.stdin != nil {
		_ = p.stdin.Close()
	}
}
