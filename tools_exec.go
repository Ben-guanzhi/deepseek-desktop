package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// execRead 读取文件（Pi read 语义）：1-indexed offset、limit 行数，
// 输出按 2000 行 / 50KB 截断，并给出续读提示。
func execRead(call ToolCall, confirm ConfirmFunc, workDir string, opts ...toolExecOpt) (string, error) {
	o := resolveExecOpts(opts)
	path, err := checkToolPath(workDir, argString(call.Arguments, "path"))
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("read 缺少 path")
	}
	if !confirm("read", path) {
		return "用户拒绝了读取文件： " + path, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		// D2：读缺失的路径也登记「确认不存在」——授权带守卫的创建
		//（对齐 DSH：Reading a missing path authorizes guarded creation）。
		if os.IsNotExist(err) && o.sessionID != "" {
			observeRead(o.sessionID, path, false, nil)
		}
		return "", err
	}
	// D2：登记观察状态（read-before-edit 守卫的「已读」凭据）。
	observeRead(o.sessionID, path, true, data)
	text := string(data)
	lines := strings.Split(text, "\n")

	offset := argInt(call.Arguments, "offset")
	limit := argInt(call.Arguments, "limit")
	start := 0
	if offset > 0 {
		start = offset - 1
	}
	if start >= len(lines) {
		return "", fmt.Errorf("Offset %d is beyond end of file (%d lines total)", offset, len(lines))
	}
	end := len(lines)
	if limit > 0 && start+limit < end {
		end = start + limit
	}
	selected := strings.Join(lines[start:end], "\n")

	out, truncated, outputLines := truncateHead(selected, readPageMaxLines, readPageMaxBytes)
	if truncated {
		endLine := start + outputLines
		out += fmt.Sprintf("\n\n[Showing lines %d-%d of %d. Use offset=%d to continue.]",
			start+1, endLine, len(lines), endLine+1)
	} else if limit > 0 && end < len(lines) {
		out += fmt.Sprintf("\n\n[%d more lines in file. Use offset=%d to continue.]",
			len(lines)-end, end+1)
	}
	return out, nil
}

// execWrite 整文件写入（Pi write 语义）：自动创建父目录，覆盖已有文件。
//
// P1-1：写入走每文件 mutation queue。**确认在队列外**——否则用户思考 60s 期间
// 会一直按住该文件的锁，阻塞同轮其它工具。
// P1-4：改动前后内容生成 diff，经可选 onDiff 回调上报。
func execWrite(call ToolCall, confirm ConfirmFunc, workDir string, opts ...toolExecOpt) (string, error) {
	o := resolveExecOpts(opts)
	path, err := checkToolPath(workDir, argString(call.Arguments, "path"))
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("write 缺少 path")
	}
	if _, ok := call.Arguments["content"]; !ok {
		return "", fmt.Errorf("write 缺少 content")
	}
	content := argRawString(call.Arguments, "content")
	if !confirm("write", path) {
		return "用户拒绝了写入文件： " + path, nil
	}
	// D2：read-before-edit 守卫（对齐 DSH fs-observation-policy）。
	// 未读过/版本失配 → 拒绝并引导先读；读时不存在且现在仍不存在 → 新建放行。
	// 现存文件被外部创建/已变的场景 fail informative。
	if ObservationGuardFlag() && o.sessionID != "" {
		switch st := checkObserved(o.sessionID, path); st {
		case obsUnseen, obsCreatedElsewhere, obsVersionStale:
			if _, rerr := os.Stat(path); rerr == nil || st != obsVersionStale {
				return observationDeny("write", path, st), nil
			}
			// 文件已消失（obsVersionStale 且现在也不存在）：视为「读时存在、写入时已删」
			// → 创建同样是覆盖语义，要求重读
			return observationDeny("write", path, st), nil
		}
	}
	var oldText string
	if err := mutationQueueFor(o).withFileMutationQueue(path, func() error {
		if prev, rerr := os.ReadFile(path); rerr == nil {
			oldText = string(prev)
			// P2-2：在写入前记录前像（同一临界区，保证与写入原子对应）
			if o.onSnapshot != nil {
				o.onSnapshot(path, true, prev, fileModeOf(path))
			}
		} else if os.IsNotExist(rerr) && o.onSnapshot != nil {
			o.onSnapshot(path, false, nil, 0)
		}
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			if merr := os.MkdirAll(dir, 0o755); merr != nil {
				return merr
			}
		}
		return os.WriteFile(path, []byte(content), 0o644)
	}); err != nil {
		return "", err
	}
	if o.onDiff != nil {
		if d := makeToolDiff(path, oldText, content); d != nil {
			o.onDiff(*d)
		}
	}
	// D2：写入后刷新观察（新内容成为已读版本——模型继续 edit 无需重读）
	observeRead(o.sessionID, path, true, []byte(content))
	if oldText == "" {
		return fmt.Sprintf("Successfully wrote to %s（新建，%s）", path, diffSummaryPlain(content, "")), nil
	}
	return fmt.Sprintf("Successfully wrote to %s（%s）", path, diffSummaryPlain(content, oldText)), nil
}

// diffSummaryPlain 无 hunks 时的一行摘要（保持工具结果可读）。
func diffSummaryPlain(newText, oldText string) string {
	added, removed := countLines(newText), countLines(oldText)
	if oldText == "" {
		return fmt.Sprintf("+%d 行", added)
	}
	return fmt.Sprintf("+%d/-%d 行", added, removed)
}

// execWriteFileCompat 旧 write_file 语义（向后兼容）：content 整写，
// 或 old_string/new_string 替换首次匹配。
// P1-4：读改写前后内容生成 diff。
func execWriteFileCompat(call ToolCall, confirm ConfirmFunc, workDir string, opts ...toolExecOpt) (string, error) {
	o := resolveExecOpts(opts)
	path, err := checkToolPath(workDir, argString(call.Arguments, "path"))
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("write_file 缺少 path")
	}
	content := argRawString(call.Arguments, "content")
	oldStr := argRawString(call.Arguments, "old_string")
	newStr := argRawString(call.Arguments, "new_string")
	_, hasContent := call.Arguments["content"]
	if oldStr == "" && !hasContent {
		return "", fmt.Errorf("write_file 需提供 content（整写）或 old_string+new_string（编辑）")
	}
	if !confirm("write_file", path) {
		return "用户拒绝了写入文件： " + path, nil
	}
	// 读改写整体入队（P1-1）：否则两次并发替换会各读原文、互相覆盖。
	var finalContent, prevContent string
	if err := mutationQueueFor(o).withFileMutationQueue(path, func() error {
		if prev, rerr := os.ReadFile(path); rerr == nil {
			prevContent = string(prev)
			if o.onSnapshot != nil {
				o.onSnapshot(path, true, prev, fileModeOf(path))
			}
		} else if os.IsNotExist(rerr) && o.onSnapshot != nil {
			o.onSnapshot(path, false, nil, 0)
		}
		if oldStr != "" {
			if !strings.Contains(prevContent, oldStr) {
				return fmt.Errorf("write_file old_string 未在文件中找到: %s", path)
			}
			finalContent = strings.Replace(prevContent, oldStr, newStr, 1)
		} else {
			finalContent = content
		}
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			if merr := os.MkdirAll(dir, 0o755); merr != nil {
				return merr
			}
		}
		return os.WriteFile(path, []byte(finalContent), 0o644)
	}); err != nil {
		return "", err
	}
	if o.onDiff != nil {
		if d := makeToolDiff(path, prevContent, finalContent); d != nil {
			o.onDiff(*d)
		}
	}
	return fmt.Sprintf("已写入 %d 字节到 %s（%s）", len(finalContent), path,
		diffSummaryPlain(finalContent, prevContent)), nil
}

// editOp 一次精确替换。
type editOp struct {
	oldText string
	newText string
}

// parseEdits 解析 edit 的 edits 参数，兼容多种模型输出形态：
//   - 标准数组 [{"oldText","newText"}, ...]
//   - edits 为 JSON 字符串
//   - 单个对象
//   - 顶层 oldText/newText 或 old_string/new_string
func parseEdits(args map[string]any) []editOp {
	if args == nil {
		return nil
	}
	var ops []editOp

	addFromMap := func(m map[string]any) {
		old := argRawString(m, "oldText")
		if old == "" {
			old = argRawString(m, "old_string")
		}
		neu := argRawString(m, "newText")
		if _, ok := m["newText"]; !ok {
			neu = argRawString(m, "new_string")
		}
		if old != "" {
			ops = append(ops, editOp{old, neu})
		}
	}

	if raw, ok := args["edits"]; ok {
		switch v := raw.(type) {
		case string:
			var parsed []map[string]any
			if json.Unmarshal([]byte(v), &parsed) == nil {
				for _, m := range parsed {
					addFromMap(m)
				}
			} else {
				var single map[string]any
				if json.Unmarshal([]byte(v), &single) == nil {
					addFromMap(single)
				}
			}
		case map[string]any:
			addFromMap(v)
		case []any:
			for _, it := range v {
				if m, ok := it.(map[string]any); ok {
					addFromMap(m)
				}
			}
		}
	}

	// 顶层单编辑形式
	if len(ops) == 0 {
		addFromMap(args)
	}
	return ops
}

// execEdit 精确文本替换（Pi edit 语义）：
//   - 每个 oldText 必须在原文唯一且互不重叠
//   - 所有替换都基于原始文件匹配（非增量）
//   - 保留 BOM 与原始换行风格（CRLF/LF）
func execEdit(call ToolCall, confirm ConfirmFunc, workDir string, opts ...toolExecOpt) (string, error) {
	o := resolveExecOpts(opts)
	path, err := checkToolPath(workDir, argString(call.Arguments, "path"))
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("edit 缺少 path")
	}
	ops := parseEdits(call.Arguments)
	if len(ops) == 0 {
		return "", fmt.Errorf("edit 需要至少一个 edits[] 替换（oldText/newText）")
	}
	if !confirm("edit", path) {
		return "用户拒绝了编辑文件： " + path, nil
	}
	// D2：read-before-edit 守卫（edit 天然针对已存在文件——未读/版本失配一律拒绝）。
	if ObservationGuardFlag() && o.sessionID != "" {
		if st := checkObserved(o.sessionID, path); st != obsVersionMatch && st != obsStillMissing {
			return observationDeny("edit", path, st), nil
		}
	}

	// P1-1：整个 read-modify-write 窗口入队（确认已在队列外完成）。
	// 否则同一轮的两个 edit 会各自读到原文、各自计算、后写覆盖前写。
	var summary string
	var prevRaw, finalText string
	err = mutationQueueFor(o).withFileMutationQueue(path, func() error {
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return fmt.Errorf("Could not edit file: %s. %v.", path, rerr)
		}
		prevRaw = string(raw)
		// P2-2：写入前记录前像
		if o.onSnapshot != nil {
			o.onSnapshot(path, true, raw, fileModeOf(path))
		}
		bom, body := splitBOM(string(raw))
		crlf := strings.Contains(body, "\r\n")
		norm := strings.ReplaceAll(body, "\r\n", "\n")

		type span struct {
			start, end int
			newText    string
		}
		spans := make([]span, 0, len(ops))
		for _, op := range ops {
			if op.oldText == "" {
				return fmt.Errorf("edit 的 oldText 不能为空")
			}
			count := strings.Count(norm, op.oldText)
			if count == 0 {
				return fmt.Errorf("Could not find edits[].oldText in %s", path)
			}
			if count > 1 {
				return fmt.Errorf("Found %d matches for edits[].oldText in %s; make it unique", count, path)
			}
			idx := strings.Index(norm, op.oldText)
			spans = append(spans, span{idx, idx + len(op.oldText), op.newText})
		}
		sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
		for i := 1; i < len(spans); i++ {
			if spans[i].start < spans[i-1].end {
				return fmt.Errorf("edits 在 %s 中存在重叠，请合并相邻改动", path)
			}
		}

		var sb strings.Builder
		prev := 0
		for _, s := range spans {
			sb.WriteString(norm[prev:s.start])
			sb.WriteString(s.newText)
			prev = s.end
		}
		sb.WriteString(norm[prev:])
		result := sb.String()
		if crlf {
			result = strings.ReplaceAll(result, "\n", "\r\n")
		}
		result = bom + result

		if werr := os.WriteFile(path, []byte(result), 0o644); werr != nil {
			return werr
		}
		summary = generateEditSummary(path, norm, result)
		// P1-4：记录本次改动的结构化 diff（原始前后内容，含 BOM/CRLF；
		// computeDiff 内部会归一 CRLF，避免整文件都显示为改动）。
		finalText = result
		return nil
	})
	if err != nil {
		return "", err
	}
	if o.onDiff != nil {
		if d := makeToolDiff(path, prevRaw, finalText); d != nil {
			o.onDiff(*d)
		}
	}
	// D2：编辑后刷新观察（新内容成为已读版本——模型继续 edit 无需重读）
	observeRead(o.sessionID, path, true, []byte(finalText))
	return fmt.Sprintf("Successfully replaced %d block(s) in %s（%s）.\n\n%s",
		len(ops), path, diffSummaryPlain(finalText, prevRaw), summary), nil
}

// fileModeOf 返回文件的权限位（失败时返回 0644）。供快照保留原始权限。
func fileModeOf(path string) os.FileMode {
	if info, err := os.Stat(path); err == nil {
		return info.Mode().Perm()
	}
	return 0o644
}

// execBash 执行 shell 命令（Pi bash 语义）：工作区为 cwd，可选超时（默认 120s）。
func execBash(call ToolCall, confirm ConfirmFunc, workDir string) (string, error) {
	return execBashWithProgress(call, confirm, workDir, nil)
}

// execBashWithProgress 与 execBash 相同，但把已产生的输出增量回调给 progress
// （对应 Pi 的 tool_execution_update / partialResult）。用于 UI 实时显示长命令输出。
//
// progress 只在输出累积到一定量或节流时间到达时触发，避免每个字节都发一次事件。
func execBashWithProgress(call ToolCall, confirm ConfirmFunc, workDir string, progress func(string), opts ...toolExecOpt) (string, error) {
	return execShellCommon(call, confirm, workDir, progress, "bash", func(command string) *exec.Cmd {
		if isWindows() {
			return exec.Command("cmd", "/c", command)
		}
		return exec.Command("sh", "-c", command)
	}, opts...)
}

// execPowershellWithProgress 执行 PowerShell 命令（P1-2）。
//
// 为什么需要它：本项目是 Windows-only 产品，而 `bash` 走 `cmd /c`，无法表达
// PowerShell 特有的能力（对象管道、PSRemoting、`Get-ChildItem` 等）。Pi 也专门
// 提供 `powershell` 工具（见 PI_COMPARISON.md §1.3）。
//
// 优先用 `pwsh`（PowerShell 7+，支持 `&&`、更好的 UTF-8），回退 `powershell`
// （Windows PowerShell 5.1，系统自带）。
func execPowershellWithProgress(call ToolCall, confirm ConfirmFunc, workDir string, progress func(string), opts ...toolExecOpt) (string, error) {
	if !isWindows() {
		return "", &UnsupportedError{Feature: "powershell", Reason: "powershell 工具仅 Windows 可用"}
	}
	return execShellCommon(call, confirm, workDir, progress, "powershell", func(command string) *exec.Cmd {
		shell := "powershell"
		if _, err := exec.LookPath("pwsh"); err == nil {
			shell = "pwsh"
		}
		return exec.Command(shell, "-NoProfile", "-NonInteractive", "-Command", command)
	}, opts...)
}

// execShellCommon 是 bash / powershell 共用执行器：超时、整树终止、输出上限与增量输出。
//
// 不使用 exec.CommandContext：它只杀直接子进程（cmd.exe / powershell.exe），Windows 上
// 孙进程会继续存活并持有输出管道，导致孤儿进程泄漏与读取阻塞。改用显式超时 +
// killProcessTree（见 proctree_windows.go），且超时返回**非 nil** 错误，避免模型误以为成功。
func execShellCommon(call ToolCall, confirm ConfirmFunc, workDir string, progress func(string), toolName string, build func(command string) *exec.Cmd, opts ...toolExecOpt) (string, error) {
	o := resolveExecOpts(opts)
	command := argString(call.Arguments, "command")
	if command == "" {
		return "", fmt.Errorf("%s 缺少 command", toolName)
	}
	timeout := argInt(call.Arguments, "timeout")
	if timeout <= 0 {
		timeout = 120
	}
	if timeout > 600 {
		timeout = 600
	}
	if !confirm(toolName, command) {
		return "用户拒绝了执行命令： " + command, nil
	}

	// A7：持久 shell（低风险版：观察而非解析）。
	// 追加一段探针拿到命令执行后的 cwd + 环境变量，下次调用时应用回去。
	// 关闭时（默认）行为与引入前完全一致。
	probeMarker := ""
	shellKey := ""
	var splitter *probeSplitter
	buildFn := build
	if o.usePersistentShell {
		probeMarker = randomMarker()
		switch toolName {
		case "cmd", "bash", "run_command":
			shellKey = "cmd"
			buildFn = func(c string) *exec.Cmd {
				return exec.Command("cmd", "/c", c+probeCmd(probeMarker))
			}
		case "powershell", "pwsh":
			shellKey = "powershell"
			buildFn = func(c string) *exec.Cmd {
				args, _ := buildPersistentCmd("powershell", c, probeMarker)
				shell := "powershell"
				if _, err := exec.LookPath("pwsh"); err == nil {
					shell = "pwsh"
				}
				return exec.Command(shell, args...)
			}
		}
	}

	cmd := buildFn(command)
	prepareProcessGroup(cmd)
	if workDir != "" {
		cmd.Dir = workDir
	}
	// A7：应用会话的持久状态（cwd + 环境差集）。
	if shellKey != "" {
		st := getShellState(o.sessionID, shellKey)
		applyShellState(cmd, st)
	}
	// A4：ACL 沙箱（Windows 专属）。失败即返回错误，绝不退回无约束执行。
	if o.useAclSandbox && isWindows() {
		cleanup, err := applyAclSandboxToCmd(cmd, workDir)
		if err != nil {
			return "", fmt.Errorf("ACL 沙箱初始化失败（未以无约束方式执行）: %w", err)
		}
		defer cleanup()
	}
	// 输出上限：先写入 LimitedWriter，避免无限输出撑爆内存（CS:APP Ch 10 I/O）。
	var buf bytes.Buffer
	const maxOutput = 2 << 20
	writer := &limitedWriter{w: &buf, max: maxOutput}
	// A7：持久 shell 时把输出分流——用户输出照常，探针输出单独收集。
	var sink io.Writer = writer
	if probeMarker != "" {
		splitter = newProbeSplitter(writer, probeMarker)
		sink = splitter
	}
	if progress == nil {
		cmd.Stdout = sink
	} else {
		cmd.Stdout = &progressWriter{w: sink, progress: progress, throttle: 200 * time.Millisecond}
	}
	cmd.Stderr = cmd.Stdout
	// 审计 B2（2026-11-16）：管道兜底。taskkill /T 基于 PID 快照，孙进程漏杀时
	// 其持有的 stdout 写端会让 cmd.Wait 内部的管道拷贝永不结束——超时路径的
	// `<-done` 随之永久阻塞，工具调用挂死且超时失效。WaitDelay 让 Wait 在直接
	// 子进程退出后最多再等 5s 就返回（ErrWaitDelay），超时兜底从此有界。
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("启动命令失败: %w", err)
	}
	timer := time.NewTimer(time.Duration(timeout) * time.Second)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		timer.Stop()
		if splitter != nil {
			splitter.flush()
			// 探针若未出现（命令调用了 exit 等），不更新状态。
			updateShellStateFromProbe(splitter.probeText(), probeMarker, shellKey, o.sessionID)
		}
		if pw, ok := cmd.Stdout.(*progressWriter); ok {
			pw.flush()
		}
		out := spillToolOutput(buf.String())
		if err != nil {
			return out + fmt.Sprintf("\n[exit: %v]", err), nil
		}
		return out, nil
	case <-timer.C:
		killProcessTree(cmd)
		<-done // 回收进程，避免僵尸
		return spillToolOutput(buf.String()), fmt.Errorf("命令超时（%ds），已终止整个进程树", timeout)
	}
}

// progressWriter 在写入底层 writer 的同时，按时间节流把新增输出回调出去。
type progressWriter struct {
	w        io.Writer
	progress func(string)
	throttle time.Duration
	last     time.Time
	pending  []byte
	mu       sync.Mutex
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	if err != nil {
		return n, err
	}
	p.mu.Lock()
	p.pending = append(p.pending, b[:n]...)
	now := time.Now()
	if now.Sub(p.last) >= p.throttle {
		chunk := string(p.pending)
		p.pending = p.pending[:0]
		p.last = now
		p.mu.Unlock()
		if chunk != "" {
			p.progress(chunk)
		}
		return n, nil
	}
	p.mu.Unlock()
	return n, nil
}

// flush 把尚未回调的尾部输出发出去（命令结束时调用）。
func (p *progressWriter) flush() {
	p.mu.Lock()
	chunk := string(p.pending)
	p.pending = p.pending[:0]
	p.mu.Unlock()
	if chunk != "" {
		p.progress(chunk)
	}
}

// limitedWriter 限制写入总量（超过后静默丢弃，保证命令不会因管道满而卡死）。
type limitedWriter struct {
	w       io.Writer
	max     int
	written int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	remain := l.max - l.written
	if remain <= 0 {
		return len(p), nil
	}
	if len(p) > remain {
		_, _ = l.w.Write(p[:remain])
		l.written = l.max
		return len(p), nil
	}
	n, err := l.w.Write(p)
	l.written += n
	return n, err
}

// execLs 列出目录（Pi ls 语义）：按名排序、目录加 /、默认 500 条。
func execLs(call ToolCall, confirm ConfirmFunc, workDir string) (string, error) {
	path, err := checkToolPath(workDir, argString(call.Arguments, "path"))
	if err != nil {
		return "", err
	}
	if path == "" {
		path = workDir
	}
	if path == "" {
		path = "."
	}
	limit := argInt(call.Arguments, "limit")
	if limit <= 0 {
		limit = 500
	}
	if !confirm("ls", path) {
		return "用户拒绝了列出目录： " + path, nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return "", err
	}
	sort.Slice(entries, func(i, j int) bool {
		return strings.ToLower(entries[i].Name()) < strings.ToLower(entries[j].Name())
	})
	var names []string
	limitReached := false
	for _, e := range entries {
		if len(names) >= limit {
			limitReached = true
			break
		}
		n := e.Name()
		if e.IsDir() {
			n += "/"
		}
		names = append(names, n)
	}
	if len(names) == 0 {
		return "(empty directory)", nil
	}
	out := strings.Join(names, "\n")
	var notices []string
	if limitReached {
		notices = append(notices, fmt.Sprintf("%d entries limit reached. Use limit=%d for more", limit, limit*2))
	}
	if cut, wasTruncated, _ := truncateHead(out, 1000000000, 50*1024); wasTruncated {
		out = cut
		notices = append(notices, "50.0KB limit reached")
	}
	if len(notices) > 0 {
		out += "\n\n[" + strings.Join(notices, ". ") + "]"
	}
	return out, nil
}

// execGrep 在文件内容中搜索（Pi grep 语义的纯 Go 实现）。
func execGrep(call ToolCall, confirm ConfirmFunc, workDir string) (string, error) {
	pattern := argRawString(call.Arguments, "pattern")
	if pattern == "" {
		return "", fmt.Errorf("grep 缺少 pattern")
	}
	searchPath, perr := checkToolPath(workDir, argString(call.Arguments, "path"))
	if perr != nil {
		return "", perr
	}
	if searchPath == "" {
		searchPath = workDir
	}
	if searchPath == "" {
		searchPath = "."
	}
	globPat := argString(call.Arguments, "glob")
	ignoreCase := argBool(call.Arguments, "ignoreCase")
	literal := argBool(call.Arguments, "literal")
	contextLines := argInt(call.Arguments, "context")
	limit := argInt(call.Arguments, "limit")
	if limit <= 0 {
		limit = 100
	}

	expr := pattern
	if literal {
		expr = regexp.QuoteMeta(pattern)
	}
	if ignoreCase {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return "", fmt.Errorf("无效的正则: %v", err)
	}

	if !confirm("grep", pattern+" @ "+searchPath) {
		return "用户拒绝了搜索： " + pattern, nil
	}

	var matches []string
	addFileMatches := func(fullPath, rel string) {
		data, rerr := os.ReadFile(fullPath)
		if rerr != nil {
			return
		}
		if bytes.IndexByte(data, 0) >= 0 {
			return // 跳过二进制文件
		}
		lines := strings.Split(string(data), "\n")
		for i, line := range lines {
			if !re.MatchString(line) {
				continue
			}
			start := i - contextLines
			if start < 0 {
				start = 0
			}
			end := i + contextLines
			if end >= len(lines) {
				end = len(lines) - 1
			}
			for j := start; j <= end; j++ {
				prefix := "  "
				if j == i {
					prefix = ""
				}
				matches = append(matches, fmt.Sprintf("%s:%d:%s%s", rel, j+1, prefix, truncateLine(lines[j], 500)))
			}
			if len(matches) >= limit {
				return
			}
		}
	}

	info, statErr := os.Stat(searchPath)
	if statErr == nil && !info.IsDir() {
		addFileMatches(searchPath, filepath.Base(searchPath))
	} else {
		_ = filepath.WalkDir(searchPath, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return nil
			}
			if d.IsDir() {
				if isIgnoredDir(d.Name()) && p != searchPath {
					return fs.SkipDir
				}
				return nil
			}
			if globPat != "" && !matchFileGlob(globPat, p, searchPath) {
				return nil
			}
			rel := relPosix(p, searchPath)
			addFileMatches(p, rel)
			if len(matches) >= limit {
				return fs.SkipAll
			}
			return nil
		})
	}

	if len(matches) == 0 {
		return "No matches found", nil
	}
	if len(matches) > limit {
		matches = matches[:limit]
	}
	out := strings.Join(matches, "\n")
	if cut, wasTruncated, _ := truncateHead(out, 1000000000, 50*1024); wasTruncated {
		out = cut + "\n\n[50.0KB limit reached]"
	}
	return out, nil
}

// execFind 按 glob 查找文件（Pi find 语义的纯 Go 实现）。
func execFind(call ToolCall, confirm ConfirmFunc, workDir string) (string, error) {
	pattern := argString(call.Arguments, "pattern")
	if pattern == "" {
		return "", fmt.Errorf("find 缺少 pattern")
	}
	searchPath, perr := checkToolPath(workDir, argString(call.Arguments, "path"))
	if perr != nil {
		return "", perr
	}
	if searchPath == "" {
		searchPath = workDir
	}
	if searchPath == "" {
		searchPath = "."
	}
	limit := argInt(call.Arguments, "limit")
	if limit <= 0 {
		limit = 1000
	}
	if !confirm("find", pattern+" @ "+searchPath) {
		return "用户拒绝了查找： " + pattern, nil
	}

	var results []string
	_ = filepath.WalkDir(searchPath, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if d.IsDir() {
			if isIgnoredDir(d.Name()) && p != searchPath {
				return fs.SkipDir
			}
			return nil
		}
		rel := relPosix(p, searchPath)
		if matchFileGlob(pattern, p, searchPath) {
			results = append(results, rel)
			if len(results) >= limit {
				return fs.SkipAll
			}
		}
		return nil
	})
	if len(results) == 0 {
		return "No files found", nil
	}
	sort.Strings(results)
	out := strings.Join(results, "\n")
	if cut, wasTruncated, _ := truncateHead(out, 1000000000, 50*1024); wasTruncated {
		out = cut + "\n\n[50.0KB limit reached]"
	}
	return out, nil
}

// splitBOM 分离 UTF-8 BOM 前缀与正文。
func splitBOM(s string) (bom, body string) {
	if strings.HasPrefix(s, "\ufeff") {
		return "\ufeff", s[len("\ufeff"):]
	}
	return "", s
}

// truncateLine 把单行截断到 max 字符（用于 grep 显示）。
func truncateLine(line string, max int) string {
	r := []rune(line)
	if len(r) <= max {
		return line
	}
	return string(r[:max]) + "…"
}

// generateEditSummary 生成简洁的编辑摘要（展示改动前后的行）。
func generateEditSummary(path, oldNorm, newContent string) string {
	oldLines := strings.Split(oldNorm, "\n")
	newLines := strings.Split(strings.ReplaceAll(newContent, "\r\n", "\n"), "\n")
	if len(oldLines) == len(newLines) {
		var b strings.Builder
		changed := 0
		for i := range oldLines {
			if oldLines[i] == newLines[i] {
				continue
			}
			changed++
			if changed > 8 {
				b.WriteString("… (更多改动省略)\n")
				break
			}
			b.WriteString(fmt.Sprintf("-%d: %s\n+%d: %s\n", i+1, truncateLine(oldLines[i], 200), i+1, truncateLine(newLines[i], 200)))
		}
		if changed == 0 {
			return "(无可见改动)"
		}
		return b.String()
	}
	return fmt.Sprintf("%s: %d 行 → %d 行", path, len(oldLines), len(newLines))
}
