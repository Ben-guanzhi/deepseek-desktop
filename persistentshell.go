package main

// 持久 shell（GAP_PLAN A7，对齐 DSH `tool-bash-persistent` / `tool-pwsh-persistent` 的语义）。
//
// ── 解决什么 ─────────────────────────────────────────────────────────────
// 本项目的 bash/powershell 每次都是**新进程**：`cmd /c` / `powershell -Command`。
// 于是 `cd X` 下一次调用就忘了、`export VAR=1` 不保留、激活 venv 后 PATH 不保留——
// 长会话里模型必须把「进入目录 + 激活环境」重复写进每一条命令。
//
// ── 低风险实现（计划里写明的「低风险版」）────────────────────────────────
// **不起长驻进程**，而是「观察而非解析」：
//   1. 每条命令后面追加一段探针（`echo <随机标记> & cd & set` / PowerShell 等价物），
//      一次性拿到命令执行后的**最终 cwd 与环境变量**；
//   2. 把「与基线（os.Environ）的差集」记到该会话的状态里；
//   3. 下次调用时把 cwd 与 env 差集应用回去。
//
// 为什么是「观察」而不是「解析命令文本」：venv 激活脚本、`npm` 的 PATH 改动、
// `conda activate` 之类的效果**无法靠文本解析可靠捕获**；
// 而执行后 dump 一次环境变量，任何改动能被看见。
//
// ── 边界（如实记录）─────────────────────────────────────────────────────
//   · 只保留 cwd 与**环境变量的差集**，不保留其它 shell 状态（别名、函数、PS 配置文件）；
//   · 命令里若调用 `exit`（cmd/PowerShell 都会终止后续语句），探针不执行 → 该轮状态不更新；
//   · 命令若大量读取 stdin，会被追加的探针文本污染（极罕见）；
//   · 状态在**内存**里、按会话隔离，不持久化——重启后从工作区重新开始（比带着
//     上一次的陈旧 PATH 启动更安全）。

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// shellState 一个会话里一种 shell 的持久状态。
type shellState struct {
	// cwd 为空表示「用工作区」。
	cwd string
	// envDiff 相对基线（os.Environ）的差集：只存被改过的键。
	envDiff map[string]string
}

// persistentShellEnabled 进程级持久 shell 开关（审计 A3，2026-11-13）。
// 与 ACL 沙箱开关（sandbox_windows.go SetAclSandboxEnabled）同一模式：
// 设置加载/保存时同步进来，工具执行层（runSingleTool 拿不到 SettingsService）
// 由此取值。此前 chat.go 的接线行被损坏的注释吞掉——设置项/UI 开关都在、
// 功能却不生效，违反「能力缺失必须显式标注」的项目原则。
var persistentShellEnabled atomic.Bool

// SetPersistentShellEnabled 更新持久 shell 开关（设置加载/保存时调用）。
func SetPersistentShellEnabled(on bool) { persistentShellEnabled.Store(on) }

// PersistentShellFlag 返回当前持久 shell 开关状态。
func PersistentShellFlag() bool { return persistentShellEnabled.Load() }

// persistentShellStates 会话 → shell 类型 → 状态。
var persistentShellStates = struct {
	mu sync.Mutex
	m  map[string]map[string]shellState
}{m: map[string]map[string]shellState{}}

// getShellState 读会话的 shell 状态（返回副本）。
func getShellState(sessionID, shell string) shellState {
	persistentShellStates.mu.Lock()
	defer persistentShellStates.mu.Unlock()
	if byShell, ok := persistentShellStates.m[sessionID]; ok {
		return byShell[shell]
	}
	return shellState{envDiff: map[string]string{}}
}

// putShellState 写会话的 shell 状态。
func putShellState(sessionID, shell string, st shellState) {
	persistentShellStates.mu.Lock()
	defer persistentShellStates.mu.Unlock()
	if persistentShellStates.m[sessionID] == nil {
		persistentShellStates.m[sessionID] = map[string]shellState{}
	}
	persistentShellStates.m[sessionID][shell] = st
}

// ClearShellState 清空会话的持久 shell 状态（会话删除时调用）。
func ClearShellState(sessionID string) {
	persistentShellStates.mu.Lock()
	delete(persistentShellStates.m, sessionID)
	persistentShellStates.mu.Unlock()
}

// randomMarker 生成不可能与用户输出撞车的标记。
func randomMarker() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("__DSD_SHELL_%X__", b)
}

// applyShellState 把状态应用到 cmd（cwd + 环境差集）。
func applyShellState(cmd *exec.Cmd, st shellState) {
	if st.cwd != "" {
		cmd.Dir = st.cwd
	}
	if len(st.envDiff) > 0 {
		// 基线 + 差集：同键时后者生效（Windows 取最后一个）
		env := os.Environ()
		keys := make([]string, 0, len(st.envDiff))
		for k := range st.envDiff {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			env = append(env, k+"="+st.envDiff[k])
		}
		cmd.Env = env
	}
}

// probeCmd 构造 cmd 的探针后缀：打印标记、cwd、全部环境变量。
//
// **分隔符前不能留空格**：cmd 把 `&` 之前的文本整段当作上一条命令，
// 于是 `set VAR=value & echo ...` 会把 value 设成 `value `（带尾空格）——
// 实测确认。用 `command& echo ...` 可以让用户命令保持原样。
func probeCmd(marker string) string {
	return "& echo " + marker + "& cd& set"
}

// probePowershell 构造 PowerShell 的探针脚本（用 -EncodedCommand 避免引号地狱）。
func probePowershell(marker string) (script string, encoded string) {
	script = fmt.Sprintf(`
Write-Output "%s"
(Get-Location).Path
Get-ChildItem env: | ForEach-Object { $_.Key + "=" + $_.Value }
`, marker)
	return script, encodePowershellScript(script)
}

// encodePowershellScript 把脚本编码成 -EncodedCommand 用的 base64（UTF-16LE）。
//
// 用 -EncodedCommand 而不是 -Command：实测 PowerShell 在多层参数传递下
// 会吞掉脚本里的 `=` 与引号，只有编码形式能原样送达。
//
// 增补平面字符（emoji、CJK 扩展 B 等 > U+FFFF）编码为 UTF-16 **代理对**
// （审计 B5，2026-11-16）：修复前直接截取低 16 位，emoji 静默变乱码。
// range 遍历对非法 UTF-8 产出 U+FFFD，不会出现孤立代理项。
func encodePowershellScript(s string) string {
	u := make([]byte, 0, len(s)*2)
	for _, r := range s {
		if r > 0xFFFF {
			r0 := r - 0x10000
			hi := 0xD800 + (r0 >> 10)
			lo := 0xDC00 + (r0 & 0x3FF)
			u = append(u, byte(hi), byte(hi>>8), byte(lo), byte(lo>>8))
			continue
		}
		u = append(u, byte(r), byte(r>>8))
	}
	return base64.StdEncoding.EncodeToString(u)
}

// probeSplitter 把「用户输出」与「探针输出」分流。
//
// 为什么需要它：探针（`echo <marker> & cd & set`）会追加在命令之后，
// 若直接写进输出缓冲，探针内容（cwd + 全量环境变量）会**污染实时输出**，
// 并在最终结果里留下垃圾。分流后：
//   · 用户输出照常流向 UI（实时）与结果缓冲；
//   · 探针输出单独收集，用于更新会话状态。
//
// 实现要点：按行切分（Write 边界可能落在标记中间），
// 标记所在行可能带用户输出的前缀（如 `echo -n foo` 后紧跟标记），
// 此时前缀仍归用户输出。
type probeSplitter struct {
	out     io.Writer
	probe   *strings.Builder
	marker  string
	inProbe bool
	partial string
}

func newProbeSplitter(out io.Writer, marker string) *probeSplitter {
	return &probeSplitter{out: out, probe: &strings.Builder{}, marker: marker}
}

func (p *probeSplitter) Write(b []byte) (int, error) {
	p.partial += string(b)
	for {
		idx := strings.Index(p.partial, "\n")
		if idx < 0 {
			break
		}
		line := p.partial[:idx+1]
		p.partial = p.partial[idx+1:]
		if err := p.handleLine(line); err != nil {
			return 0, err
		}
	}
	// 缓冲里剩余部分若已含标记（标记后没有换行），也要处理
	if !p.inProbe && strings.Contains(p.partial, p.marker) {
		m := strings.Index(p.partial, p.marker)
		if prefix := p.partial[:m]; prefix != "" {
			if _, err := io.WriteString(p.out, prefix); err != nil {
				return 0, err
			}
		}
		p.probe.WriteString(p.partial[m:])
		p.partial = ""
		p.inProbe = true
	}
	return len(b), nil
}

func (p *probeSplitter) handleLine(line string) error {
	if p.inProbe {
		p.probe.WriteString(line)
		return nil
	}
	if i := strings.Index(line, p.marker); i >= 0 {
		if prefix := line[:i]; prefix != "" {
			if _, err := io.WriteString(p.out, prefix); err != nil {
				return err
			}
		}
		p.probe.WriteString(line[i:])
		p.inProbe = true
		return nil
	}
	_, err := io.WriteString(p.out, line)
	return err
}

// flush 把最后不足一行的残留写出去（若还在用户输出阶段）。
func (p *probeSplitter) flush() {
	if p.partial != "" && !p.inProbe {
		_, _ = io.WriteString(p.out, p.partial)
		p.partial = ""
	}
}

// probeText 返回收集到的探针输出。
func (p *probeSplitter) probeText() string { return p.probe.String() }

// parseProbe 解析探针输出：用户输出 / 新 cwd / 新环境。
//
// 返回的 env 是**完整环境**（调用方负责与基线求差集）。
func parseProbe(probeText, marker string) (cwd string, env map[string]string, ok bool) {
	idx := strings.Index(probeText, marker)
	if idx < 0 {
		return "", nil, false
	}
	// 标记之后紧跟 ` \r\n`（cmd 的 echo 会带上 & 前的空格）或 `\r\n`，
	// 先把这段空白与换行剥掉，否则切出的第一行是空串、cwd 会被解析成 ""。
	rest := strings.TrimLeft(probeText[idx+len(marker):], " \t\r\n")
	lines := strings.Split(rest, "\n")
	if len(lines) == 0 {
		return "", nil, false
	}
	// 第一行是 cwd（可能带尾部 \r）
	cwd = strings.TrimSpace(lines[0])
	env = map[string]string{}
	for _, line := range lines[1:] {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		k, v, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		env[k] = v
	}
	return cwd, env, true
}

// envDiffFrom 计算 observed 相对基线 base 的差集（只存改过的键）。
func envDiffFrom(base, observed map[string]string) map[string]string {
	diff := map[string]string{}
	for k, v := range observed {
		if bv, ok := base[k]; !ok || bv != v {
			diff[k] = v
		}
	}
	return diff
}

// envToMap os.Environ → map。
func envToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, e := range env {
		if k, v, ok := strings.Cut(e, "="); ok {
			m[k] = v
		}
	}
	return m
}

// buildPersistentCmd 构造带探针的命令行。
//
// toolName: "cmd" | "powershell"
// 返回：命令参数（供 exec.Command）、标记、以及 PowerShell 是否用 -EncodedCommand。
func buildPersistentCmd(toolName, command, marker string) (args []string, encoded bool) {
	if toolName == "cmd" {
		return []string{"/c", command + probeCmd(marker)}, false
	}
	// PowerShell：整段（用户命令 + 探针）用一个 EncodedCommand 提交，
	// 避免多层引号转义（实测 PowerShell 会吞掉内联脚本里的 `=`）。
	script := command + "\n" + fmt.Sprintf(`
Write-Output "%s"
(Get-Location).Path
Get-ChildItem env: | ForEach-Object { $_.Key + "=" + $_.Value }
`, marker)
	return []string{"-NoProfile", "-NonInteractive", "-EncodedCommand", encodePowershellScript(script)}, true
}

// updateShellStateFromProbe 用探针输出更新会话的 shell 状态。
//
// 探针未出现（例如命令调用了 exit）时返回 false，调用方不更新状态。
func updateShellStateFromProbe(probeText, marker, shellKey, sessionID string) bool {
	cwd, env, ok := parseProbe(probeText, marker)
	if !ok {
		return false
	}
	// cwd 为空或相对路径时保持原状（避免把状态搞坏）
	if cwd == "" || !isAbsPath(cwd) {
		cwd = ""
	}
	diff := envDiffFrom(envToMap(os.Environ()), env)
	if len(diff) == 0 {
		diff = nil
	}
	putShellState(sessionID, shellKey, shellState{cwd: cwd, envDiff: diff})
	return true
}

// isAbsPath 判断是否为绝对路径（Windows：X:\ 或 \\；类 Unix：/ 开头）。
func isAbsPath(p string) bool {
	if len(p) >= 2 && p[1] == ':' {
		return true
	}
	return strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "/")
}


