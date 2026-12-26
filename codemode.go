package main

// Code Mode / PTC（GAP_PLAN B1，对齐 DSH `ptc-runtime` / OpenCode Code Mode / Pi codemode）。
//
// ── 解决什么 ─────────────────────────────────────────────────────────────
// 模型做批量任务时（「把 10 个文件的旧 API 换成新的」），原本需要 N 轮工具调用：
// 每轮一次请求、一次流式往返。Code Mode 让模型**写一段 JS**，在宿主里一次跑完——
// 轮数与 token 都省一个量级。
//
// ── 沙箱边界（最重要的一段）─────────────────────────────────────────────
// 脚本运行在 goja（纯 Go JS 引擎，无 CGO）里，只注入：
//   · tools.call(name, args)      —— 单次工具调用
//   · tools.callAll([...])        —— 并行工具调用（Go 侧并发，天然尊重每文件串行队列）
//   · console.log(...)            —— 输出被捕获进结果
//   · JSON / Math / 标准内建      —— 语言本身
// **不注入**：fs / net / process / require / 宿主全局对象。
// 脚本拿不到任何「绕过工具层直接动文件系统」的能力——所有副作用仍走
// 既有的权限门禁、快照、mutation queue、输出上限。
//
// ── 双执行器（DSH 的 PTC / native 可切换）────────────────────────────────
// 原生执行器 = 现有的「一次一个 tool_call」；PTC = 本文件。
// 两者共用同一套工具实现（executeToolCtx），因此**权限/快照/队列语义完全一致**——
// 这是「换执行器不换安全模型」的关键。
//
// ── 已知边界（如实记录）─────────────────────────────────────────────────
//   · v1 只提供**同步** API（tools.call / callAll）。JS 侧的 Promise 不支持
//     在 Go 函数里 await——并行由 callAll 表达（Go 侧并发），而非 JS 侧异步。
//   · 脚本必须以 `return` 结束并返回字符串；无返回时用 console.log 的输出。
//   · 脚本本身随消息持久化（审计可见），但**不缓存执行结果**——每次运行重新执行。

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
)

const (
	// codeModeDefaultTimeout 脚本默认超时（秒）。
	codeModeDefaultTimeout = 60
	// codeModeMaxOutput 脚本输出上限（字符），超出截断。
	codeModeMaxOutput = 200_000
	// codeModeMaxLog 捕获的 console.log 条数上限。
	codeModeMaxLog = 500
	// codeModeMaxCalls 单次脚本允许的工具调用总次数（防失控脚本）。
	codeModeMaxCalls = 200
	// codeModeMaxDepth goja 调用栈上限（防递归爆栈）。
	codeModeMaxDepth = 200
)

// codeModeEnv 一次 Code Mode 执行的环境（桥接到既有工具层）。
type codeModeEnv struct {
	ctx        context.Context
	sessionID  string
	store      *SessionStore
	workDir    string
	confirm    ConfirmFuncCtx
	snapshot   SnapshotSink
	onDiff     func(ToolDiff)
	sandbox    bool
	persistent bool
	subagents  *subagentRegistryTable
	clock      Clock
	// calls 计数（防失控脚本）
	callsMu sync.Mutex
	calls   int
}

// execCodeMode 运行一段 JS 脚本，返回其产出（return 值优先，其次 console.log）。
//
// 失败契约：超时/栈溢出/脚本异常 → 返回 error（degrade informative：
// 模型会看到具体错误并可以修脚本重试，而不是静默得到空结果）。
func execCodeMode(env *codeModeEnv, script string) (string, error) {
	if strings.TrimSpace(script) == "" {
		return "", fmt.Errorf("脚本为空")
	}
	timeout := time.Duration(codeModeDefaultTimeout) * time.Second
	// 尊重调用方 ctx 上已有的 deadline（取更早者）：
	// 否则外层 1.5s 的 ctx 会被这里默认的 60s 覆盖（实测超时测试跑了 60s）。
	if dl, ok := env.ctx.Deadline(); ok {
		if d := time.Until(dl); d < timeout {
			timeout = d
		}
	}
	if env.ctx == nil {
		env.ctx = context.Background()
	}

	vm := goja.New()
	// 栈深度上限：防止递归脚本把 goroutine 栈打爆
	vm.SetMaxCallStackSize(codeModeMaxDepth)

	// 捕获 console.log
	var logMu sync.Mutex
	var logs []string
	logLine := func(args ...goja.Value) {
		parts := make([]string, 0, len(args))
		for _, a := range args {
			parts = append(parts, a.String())
		}
		logMu.Lock()
		if len(logs) < codeModeMaxLog {
			logs = append(logs, strings.Join(parts, " "))
		}
		logMu.Unlock()
	}
	cons := vm.NewObject()
	_ = cons.Set("log", func(call goja.FunctionCall) goja.Value {
		logLine(call.Arguments...)
		return goja.Undefined()
	})
	_ = cons.Set("error", func(call goja.FunctionCall) goja.Value {
		logLine(append([]goja.Value{goja.Undefined()}, call.Arguments...)...)
		return goja.Undefined()
	})
	_ = vm.Set("console", cons)

	// 工具桥：tools.call / tools.callAll / tools.list
	toolsObj := vm.NewObject()
	_ = toolsObj.Set("call", func(call goja.FunctionCall) goja.Value {
		name, args, err := parseToolCallArgs(call.Arguments)
		if err != nil {
			panic(vm.ToValue(err.Error()))
		}
		out, err := env.callTool(name, args)
		if err != nil {
			// 工具错误作为「值」返回（而不是抛出）——模型需要看到错误文本继续推理，
			// 这与原生工具循环的行为一致（错误是 tool result，不是中断）。
			return vm.ToValue("工具执行错误: " + err.Error())
		}
		return vm.ToValue(out)
	})
	_ = toolsObj.Set("callAll", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 {
			panic(vm.ToValue("tools.callAll 需要一个数组参数"))
		}
		raw := call.Arguments[0].Export()
		list, ok := raw.([]interface{})
		if !ok {
			// goja 对数组可能导出为 []interface{} 或 []map[string]interface{}
			return vm.ToValue("tools.callAll 参数必须是数组")
		}
		type job = codeModeJob
		jobs := make([]job, 0, len(list))
		for i, item := range list {
			m, ok := item.(map[string]interface{})
			if !ok {
				return vm.ToValue(fmt.Sprintf("tools.callAll[%d] 必须是对象", i))
			}
			name, _ := m["name"].(string)
			args, _ := m["args"].(map[string]interface{})
			if name == "" {
				return vm.ToValue(fmt.Sprintf("tools.callAll[%d] 缺少 name", i))
			}
			jobs = append(jobs, job{name: name, args: args})
		}
		results := env.callToolsParallel(jobs)
		// 以 JSON 数组返回（模型侧再解析）
		b, _ := json.Marshal(results)
		return vm.ToValue(string(b))
	})
	_ = toolsObj.Set("list", func(call goja.FunctionCall) goja.Value {
		names := make([]string, 0, len(ToolDefinition()))
		for _, d := range ToolDefinition() {
			if fn, ok := d["function"].(map[string]any); ok {
				if n, ok := fn["name"].(string); ok {
					names = append(names, n)
				}
			}
		}
		sort.Strings(names)
		return vm.ToValue(strings.Join(names, ", "))
	})
	_ = vm.Set("tools", toolsObj)

	// 超时中断：goja 的 Interrupt 在 JS 让出控制流时生效。
	// 注意——若脚本卡在某个 Go 函数里（工具执行），中断要等该调用返回；
	// 工具本身走 ctx 超时，所以整体仍受 timeout 约束（两者取先到者）。
	timer := time.AfterFunc(timeout, func() { vm.Interrupt("脚本超时") })
	defer timer.Stop()

	// 用带超时的 ctx 包一层：工具调用会看到 deadline
	ctx, cancel := context.WithTimeout(env.ctx, timeout)
	defer cancel()
	env.ctx = ctx

	// 用 IIFE 包裹：goja 的 RunString 求值的是「程序」，顶层 `return` 是语法错误
	// （实测 "Illegal return statement"）。包成函数后 return 合法，
	// 且脚本顶层的 const/let 作用域不外泄——正合沙箱语义。
	wrapped := "(function(){\n" + script + "\n})()"
	result, err := vm.RunString(wrapped)
	if err != nil {
		// goja 的 *InterruptedError 有专门文案；其它异常给出可读信息
		if strings.Contains(err.Error(), "interrupted") {
			return "", fmt.Errorf("脚本执行超时（%ds）或被打断", int(timeout.Seconds()))
		}
		return "", fmt.Errorf("脚本执行错误: %v", err)
	}

	// 返回值优先；否则用 console.log 的输出
	var outText string
	if result != nil && !goja.IsUndefined(result) && !goja.IsNull(result) {
		outText = result.String()
	} else {
		logMu.Lock()
		outText = strings.Join(logs, "\n")
		logMu.Unlock()
	}
	if len(outText) > codeModeMaxOutput {
		outText = outText[:codeModeMaxOutput] +
			fmt.Sprintf("\n\n[脚本输出已截断：原 %d 字符，仅保留前 %d]", len(outText), codeModeMaxOutput)
	}
	return outText, nil
}

// parseToolCallArgs 解析 tools.call 的 (name, args) 两个参数。
func parseToolCallArgs(args []goja.Value) (string, map[string]any, error) {
	if len(args) == 0 {
		return "", nil, fmt.Errorf("tools.call 需要工具名")
	}
	name := strings.TrimSpace(args[0].String())
	if name == "" {
		return "", nil, fmt.Errorf("工具名为空")
	}
	out := map[string]any{}
	if len(args) > 1 && !goja.IsUndefined(args[1]) && !goja.IsNull(args[1]) {
		ex := args[1].Export()
		if m, ok := ex.(map[string]interface{}); ok {
			for k, v := range m {
				out[k] = v
			}
		} else {
			return "", nil, fmt.Errorf("tools.call 第二个参数必须是对象")
		}
	}
	return name, out, nil
}

// callTool 执行单次工具调用（经既有工具层，权限/快照/队列语义完全一致）。
func (e *codeModeEnv) callTool(name string, args map[string]any) (string, error) {
	e.callsMu.Lock()
	e.calls++
	n := e.calls
	e.callsMu.Unlock()
	if n > codeModeMaxCalls {
		return "", fmt.Errorf("工具调用次数超过上限（%d）", codeModeMaxCalls)
	}
	callID, err := genID()
	if err != nil {
		return "", fmt.Errorf("生成调用 ID 失败: %w", err)
	}
	call := ToolCall{ID: callID, Name: name, Arguments: args}
	opts := []toolExecOpt{
		withSessionID(e.sessionID),
		withStore(e.store),
		withAclSandbox(e.sandbox),
		withPersistentShell(e.persistent),
	}
	if e.subagents != nil {
		opts = append(opts, withSubagents(e.subagents))
	}
	if e.snapshot != nil {
		opts = append(opts, withSnapshotSink(e.snapshot))
	}
	if e.onDiff != nil {
		opts = append(opts, withDiffSink(e.onDiff))
	}
	return executeToolCtx(e.ctx, call, e.confirm, e.workDir, nil, opts...)
}

// execCodemode codemode 工具的执行体（从 toolExecOpts 取上下文）。
//
// 边界透传（审计 A4，2026-11-13）：workDir / 快照 sink / diff sink 必须与
// 原生执行器完全一致——文件头承诺「所有副作用仍走工具层的权限确认、快照与
// 输出上限」，缺了这三个字段，内部调用就会：workDir 为空 → containment 失效
// （绝对路径任意可达、相对路径落进程 cwd）；无快照 → /undo 对 codemode 改动全盲；
// 无 diff → 前端看不到改动评审。
func execCodemode(ctx context.Context, call ToolCall, o toolExecOpts, workDir string) (string, error) {
	script := strings.TrimSpace(argString(call.Arguments, "code"))
	if script == "" {
		script = strings.TrimSpace(argString(call.Arguments, "script"))
	}
	if script == "" {
		return "", fmt.Errorf("codemode 缺少 code 参数（JS 脚本）")
	}
	script = stripCodeFence(script)
	env := &codeModeEnv{
		ctx:        ctx,
		sessionID:  o.sessionID,
		store:      o.store,
		workDir:    workDir,
		confirm:    o.confirm,
		snapshot:   o.onSnapshot,
		onDiff:     o.onDiff,
		sandbox:    o.useAclSandbox,
		persistent: o.usePersistentShell,
		subagents:  o.subagents,
		clock:      o.clock,
	}
	return execCodeMode(env, script)
}

// stripCodeFence 去掉 ```js / ```javascript / ``` 围栏。
func stripCodeFence(s string) string {
	s = strings.TrimPrefix(s, "```js")
	s = strings.TrimPrefix(s, "```javascript")
	s = strings.TrimPrefix(s, "```JS")
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "```"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// codeModeJob 一次并行工具调用的规格。
type codeModeJob struct {
	name string
	args map[string]any
}

// callToolsParallel 并行执行多个工具调用（尊重每文件串行队列）。
func (e *codeModeEnv) callToolsParallel(jobs []codeModeJob) []map[string]any {
	results := make([]map[string]any, len(jobs))
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func(i int, name string, args map[string]any) {
			defer wg.Done()
			out, err := e.callTool(name, args)
			if err != nil {
				results[i] = map[string]any{"tool": name, "error": err.Error()}
				return
			}
			results[i] = map[string]any{"tool": name, "output": out}
		}(i, j.name, j.args)
	}
	wg.Wait()
	return results
}
