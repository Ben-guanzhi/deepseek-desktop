package main

// Shell 命令扫描器（ROADMAP P3-1，对齐 OpenCode 的 shell scanner）。
//
// 目标：复合命令 `git status && rm -rf /` 拆成子命令逐条匹配权限；
// 无法安全解析（动态求值、引号不闭合）时**返回错误而不是执行**——
// 对齐 OpenCode scanner 的「语法畸形 → scanner error」与 Pi 扩展文档的
// 「门禁处理器在无法做出安全判断时必须 fail closed」。
//
// 设计取舍（与 OpenCode 的差异）：OpenCode 内置 Bash/Zsh/POSIX sh/PowerShell 的
// 完整语法扫描器；本项目不引第三方解析器，做**保守的分词 + 危险构造检测**——
// 宁可对少数复杂命令误报（返回错误让用户手跑），绝不对动态求值放行。
// 这与该扫描器的角色一致：它是**权限层的辅助**，真正的安全边界仍是
// 逐次确认 + 工作区 containment。

import (
	"strings"
)

// shellScanError 无法安全解析的命令。
type shellScanError struct{ Cmd string }

func (e *shellScanError) Error() string {
	return "无法安全解析命令（存在动态求值或未闭合引号），已拒绝执行：" + e.Cmd
}

// dangerousShellTokens 出现即拒绝的构造（任何 shell 方言）。
// 这些构造会在权限层看不到的地方执行任意代码，必须 fail closed。
var dangerousShellTokens = []string{
	"$(",    // 命令替换（POSIX）
	"`",     // 反引号命令替换
	"eval ", // eval 任意串
	"${",    // 变量展开（可能藏命令）
}

// windowsOnlyDangerousTokens Windows 命令行的动态执行构造。
var windowsOnlyDangerousTokens = []string{
	"invoke-expression",
	"iex ",
	"start ", // start 可拉起任意程序/后台进程
	"| iex",
}

// scanShellCommand 把命令拆为子命令列表；无法安全解析时返回错误。
//
// 拆分规则：按 `&&`、`||`、`;`、`|`、**换行（\n/\r）、单个 `&`** 顶层分隔
// （忽略引号内的分隔符）。
//
// 为什么换行和单个 `&` 必须算分隔符（2026-11-13 审计 A1）：
//   - 执行器把原始命令交给 `cmd /c <raw>` 与 `powershell -Command <raw>`，
//     两者都把换行当**命令分隔符**，cmd 还把单个 `&` 当**无条件分隔符**——
//     若扫描器不拆分，`git status\nrm -rf x` 会作为单个子命令去匹配 allow 规则，
//     而 glob 的 `*` 跨 `\n` 匹配（permissions.go globMatchSimple 逐字节）→ 整条
//     免确认放行、shell 却执行两段。**解析成功 ≠ 语义安全**。
//   - 按分隔符处理只会更严格（拆出的子命令逐条过权限），方向 fail-closed：
//     PS 反引号续行符本就被危险 token 拒绝；heredoc 正文行会被当作独立子命令
//     逐条求权限（过严可接受，过松不可接受）。
//
// PowerShell 的 `;` 同样适用；`&&` 在 PS7 可用，在 5.1 中会被识别为
// 未预期的 token——按「拆分」处理不会更危险（拆出来的子命令仍逐条过权限）。
func scanShellCommand(command string) ([]string, error) {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return nil, &shellScanError{Cmd: command}
	}

	lower := strings.ToLower(trimmed)
	if isWindows() {
		for _, tok := range windowsOnlyDangerousTokens {
			if strings.Contains(lower, tok) {
				return nil, &shellScanError{Cmd: command}
			}
		}
	}
	for _, tok := range dangerousShellTokens {
		if strings.Contains(trimmed, tok) {
			return nil, &shellScanError{Cmd: command}
		}
	}
	// eval 作为独立词（避免误伤 "evaluate" 之类文件名参数）
	if containsWord(lower, "eval") {
		return nil, &shellScanError{Cmd: command}
	}
	// 引号必须配对（单/双各自闭合）
	if strings.Count(trimmed, `"`)%2 != 0 || strings.Count(trimmed, `'`)%2 != 0 {
		return nil, &shellScanError{Cmd: command}
	}
	// cmd 的 for /f 循环含变量替换，无法静态分析
	if isWindows() && (strings.Contains(lower, "for /f") || strings.Contains(lower, "for %")) {
		return nil, &shellScanError{Cmd: command}
	}
	// PowerShell 的循环/脚本块也无法静态分析
	for _, kw := range []string{"foreach-object", "invoke-expression", "scriptblock"} {
		if strings.Contains(lower, kw) {
			return nil, &shellScanError{Cmd: command}
		}
	}

	// 顶层拆分（忽略引号内的分隔符）
	var subs []string
	var current strings.Builder
	var quote byte
	flush := func() {
		s := strings.TrimSpace(current.String())
		if s != "" {
			subs = append(subs, s)
		}
		current.Reset()
	}
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		switch {
		case quote != 0:
			if ch == quote {
				quote = 0
			}
			current.WriteByte(ch)
		case ch == '"' || ch == '\'':
			quote = ch
			current.WriteByte(ch)
		case ch == '&' && i+1 < len(trimmed) && trimmed[i+1] == '&':
			flush()
			i++ // 跳过第二个 &
		case ch == '&':
			// 单个 `&`：cmd 的无条件分隔符、PowerShell 的调用运算符——
			// 按分隔符处理（拆分只会更严格，见函数注释 A1）。
			flush()
		case ch == '|' && i+1 < len(trimmed) && trimmed[i+1] == '|':
			flush()
			i++
		case ch == '|' || ch == ';':
			flush()
		case ch == '\n' || ch == '\r':
			// 换行是 cmd /c 与 powershell -Command 的命令分隔符（A1）：
			// 必须拆分，否则 `*` 跨换行匹配会让第二段免确认执行。
			flush() // 不写入 current（与 `;` 同款，但不落字节）
		default:
			current.WriteByte(ch)
		}
	}
	flush()
	if len(subs) == 0 {
		return nil, &shellScanError{Cmd: command}
	}
	return subs, nil
}

// containsWord 判断词（两侧为边界：行首/空格/分隔符）。
func containsWord(s, word string) bool {
	idx := 0
	for {
		i := strings.Index(s[idx:], word)
		if i < 0 {
			return false
		}
		i += idx
		before := byte(' ')
		if i > 0 {
			before = s[i-1]
		}
		after := byte(' ')
		if i+len(word) < len(s) {
			after = s[i+len(word)]
		}
		if isBoundary(before) && isBoundary(after) {
			return true
		}
		idx = i + 1
	}
}

// isBoundary 词边界字符。
func isBoundary(b byte) bool {
	switch b {
	case ' ', '\t', '(', ')', ';', '|', '&', 0:
		return true
	}
	return false
}
