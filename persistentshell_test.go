package main

// 持久 shell（GAP_PLAN A7）回归测试。
//
// 真实功能测试：真的起进程、真的观察 cwd 与环境变量是否在调用之间保留。
// 另加探针解析与分流器的单元测试（纯逻辑，可精确断言）。

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// runShell 用持久 shell 跑一条命令（cmd）。
//
// sessionID 必须传：持久状态按会话隔离，缺失会退化成所有测试共用一份状态
// （实测踩到——后一个测试会拿到前一个测试的 cwd 而 chdir 失败）。
func runShell(t *testing.T, sessionID, workDir, command string) string {
	t.Helper()
	confirm := func(tool, detail string) bool { return true }
	out, err := execBashWithProgress(
		ToolCall{ID: "c", Name: "bash", Arguments: map[string]any{"command": command}},
		confirm, workDir, nil, withSessionID(sessionID), withPersistentShell(true))
	if err != nil {
		t.Fatalf("执行失败: %v (out=%q)", err, out)
	}
	return out
}

// TestEncodePowershellScriptSurrogatePairs（审计 B5，2026-11-16）：
// 增补平面字符（emoji）必须编码为 UTF-16 代理对——修复前截取低 16 位，
// emoji 静默变乱码。解码 -EncodedCommand 的 base64 验证往返。
func TestEncodePowershellScriptSurrogatePairs(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"ASCII", "Get-Process"},
		{"BMP 中文", "快照"},
		{"emoji 代理对", "git log 📦 done"},
		{"emoji+中文混合", "提交 ✅ 完成 🎉"},
	}
	for _, c := range cases {
		b64 := encodePowershellScript(c.in)
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Fatalf("%s: base64 解码失败: %v", c.name, err)
		}
		// 手工重组 UTF-16LE（含代理对）为 Go 字符串
		var runes []rune
		for i := 0; i+1 < len(raw); i += 2 {
			u := uint16(raw[i]) | uint16(raw[i+1])<<8
			switch {
			case u >= 0xD800 && u < 0xDC00:
				if i+3 >= len(raw) {
					t.Fatalf("%s: 代理对高位无低位跟随", c.name)
				}
				lo := uint16(raw[i+2]) | uint16(raw[i+3])<<8
				if lo < 0xDC00 || lo >= 0xE000 {
					t.Fatalf("%s: 高位代理后未跟随低位代理", c.name)
				}
				runes = append(runes, rune(0x10000+(rune(u)-0xD800)<<10+(rune(lo)-0xDC00)))
				i += 2 // 消费低位代理
			case u >= 0xDC00 && u < 0xE000:
				t.Fatalf("%s: 孤立低位代理 %04X", c.name, u)
			default:
				runes = append(runes, rune(u))
			}
		}
		if got := string(runes); got != c.in {
			t.Fatalf("%s: UTF-16 往返不一致\n in=%q\n got=%q", c.name, c.in, got)
		}
	}
}

// TestPersistentShellFlagWiring（审计 A3，2026-11-13）：
// 设置加载/保存必须同步进程级开关；chat.go runSingleTool 的接线此前被
// 损坏的注释吞掉——设置项/UI 开关都在、功能却不生效。此测试钉住布线。
func TestPersistentShellFlagWiring(t *testing.T) {
	isolatedHome(t)
	svc := NewSettingsService()
	t.Cleanup(func() { SetPersistentShellEnabled(false) })

	if PersistentShellFlag() {
		t.Fatal("默认配置下持久 shell 应关闭")
	}
	s := svc.GetSettings()
	s.PersistentShellEnabled = true
	if err := svc.SaveSettings(s); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	if !PersistentShellFlag() {
		t.Fatal("SaveSettings(PersistentShellEnabled=true) 后开关必须生效（A3 布线）")
	}
	s.PersistentShellEnabled = false
	if err := svc.SaveSettings(s); err != nil {
		t.Fatalf("SaveSettings(2): %v", err)
	}
	if PersistentShellFlag() {
		t.Fatal("SaveSettings(PersistentShellEnabled=false) 后开关必须关闭")
	}
}

// TestPersistentShellKeepsCwd cwd 跨调用保持（真实进程）。
func TestPersistentShellKeepsCwd(t *testing.T) {
	ws := t.TempDir()
	sub := filepath.Join(ws, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	sid := "sess-cwd"
	defer ClearShellState(sid)

	// 第一次：进入子目录
	runShell(t, sid, ws, `cd /d `+sub)
	// 第二次：打印当前目录
	out := runShell(t, sid, ws, "cd")
	if !strings.Contains(strings.ToLower(out), strings.ToLower(sub)) {
		t.Fatalf("cwd 应保持为子目录，实际输出 %q", out)
	}
	// 状态确实落到了 store
	st := getShellState(sid, "cmd")
	if !strings.EqualFold(st.cwd, sub) {
		t.Fatalf("状态里的 cwd 应为 %s，实际 %q", sub, st.cwd)
	}
}

// TestPersistentShellKeepsEnv 环境变量跨调用保持（真实进程）。
func TestPersistentShellKeepsEnv(t *testing.T) {
	ws := t.TempDir()
	sid := "sess-env"
	defer ClearShellState(sid)

	runShell(t, sid, ws, `set DSD_PERSIST_TEST=hello123`)
	out := runShell(t, sid, ws, `echo %DSD_PERSIST_TEST%`)
	if !strings.Contains(out, "hello123") {
		t.Fatalf("环境变量应保持，实际输出 %q", out)
	}
	st := getShellState(sid, "cmd")
	if st.envDiff["DSD_PERSIST_TEST"] != "hello123" {
		t.Fatalf("状态里的 env 应含 DSD_PERSIST_TEST，实际 %+v", st.envDiff)
	}
}

// TestPersistentShellStateIsolatedPerSession 会话之间状态隔离。
func TestPersistentShellStateIsolatedPerSession(t *testing.T) {
	ws := t.TempDir()
	a, b := filepath.Join(ws, "a"), filepath.Join(ws, "b")
	for _, d := range []string{a, b} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	defer ClearShellState("sess-a")
	defer ClearShellState("sess-b")

	runShell(t, "sess-a", ws, `cd /d `+a)
	runShell(t, "sess-b", ws, `cd /d `+b)

	outA := runShell(t, "sess-a", ws, "cd")
	outB := runShell(t, "sess-b", ws, "cd")
	if !strings.Contains(strings.ToLower(outA), strings.ToLower(a)) {
		t.Fatalf("A 的 cwd 应保持 %s，实际 %q", a, outA)
	}
	if !strings.Contains(strings.ToLower(outB), strings.ToLower(b)) {
		t.Fatalf("B 的 cwd 应保持 %s，实际 %q", b, outB)
	}
}

// TestPersistentShellOffByDefault 关闭时行为与引入前一致（不保留）。
func TestPersistentShellOffByDefault(t *testing.T) {
	ws := t.TempDir()
	sub := filepath.Join(ws, "sub2")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	confirm := func(tool, detail string) bool { return true }
	// 不开启持久 shell
	_, _ = execBashWithProgress(
		ToolCall{ID: "c1", Name: "bash", Arguments: map[string]any{"command": `cd /d ` + sub}},
		confirm, ws, nil, withPersistentShell(false))
	out, _ := execBashWithProgress(
		ToolCall{ID: "c2", Name: "bash", Arguments: map[string]any{"command": "cd"}},
		confirm, ws, nil, withPersistentShell(false))
	if strings.Contains(strings.ToLower(out), strings.ToLower(sub)) {
		t.Fatalf("关闭持久 shell 时不应保持 cwd，实际 %q", out)
	}
}

// TestProbeSplitter 分流器：用户输出与探针输出分离，且不污染结果。
func TestProbeSplitter(t *testing.T) {
	var out strings.Builder
	s := newProbeSplitter(&out, "__MARK__")
	input := "hello\nworld\n__MARK__\r\nC:\\newdir\r\nPATH=a\r\n"
	if _, err := s.Write([]byte(input)); err != nil {
		t.Fatal(err)
	}
	s.flush()

	if out.String() != "hello\nworld\n" {
		t.Fatalf("用户输出应只含前两行，实际 %q", out.String())
	}
	probe := s.probeText()
	if !strings.Contains(probe, "__MARK__") || !strings.Contains(probe, "C:\\newdir") || !strings.Contains(probe, "PATH=a") {
		t.Fatalf("探针输出应完整收集，实际 %q", probe)
	}

	// 解析探针
	cwd, env, ok := parseProbe(probe, "__MARK__")
	if !ok {
		t.Fatal("探针应可解析")
	}
	if cwd != "C:\\newdir" {
		t.Fatalf("cwd 解析不符: %q", cwd)
	}
	if env["PATH"] != "a" {
		t.Fatalf("env 解析不符: %+v", env)
	}
}

// TestProbeSplitterMarkerSplitAcrossWrites 标记跨 Write 边界也能识别。
func TestProbeSplitterMarkerSplitAcrossWrites(t *testing.T) {
	var out strings.Builder
	s := newProbeSplitter(&out, "__MARK__")
	for _, chunk := range []string{"user out\n", "__MA", "RK__\n", "C:\\x\n"} {
		if _, err := s.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	s.flush()
	if out.String() != "user out\n" {
		t.Fatalf("用户输出不符: %q", out.String())
	}
	if !strings.Contains(s.probeText(), "C:\\x") {
		t.Fatalf("探针输出不符: %q", s.probeText())
	}
}

// TestProbeSplitterMarkerOnSameLineAsOutput 标记与用户输出同行时，前缀仍归用户。
func TestProbeSplitterMarkerOnSameLineAsOutput(t *testing.T) {
	var out strings.Builder
	s := newProbeSplitter(&out, "__MARK__")
	_, _ = s.Write([]byte("prefix-no-newline__MARK__\r\nC:\\y\r\n"))
	s.flush()
	if out.String() != "prefix-no-newline" {
		t.Fatalf("同行前缀应归用户输出，实际 %q", out.String())
	}
}

// TestParseProbeMissingMarker 无标记时解析失败（调用方据此不更新状态）。
func TestParseProbeMissingMarker(t *testing.T) {
	if _, _, ok := parseProbe("no marker here", "__MARK__"); ok {
		t.Fatal("无标记应返回 ok=false")
	}
}

// TestParseProbeEmptyEnv 环境变量为空/异常行被跳过。
func TestParseProbeEmptyEnv(t *testing.T) {
	cwd, env, ok := parseProbe("__M__\r\nC:\\z\r\n\r\nBADLINE\r\nK=V\r\n", "__M__")
	if !ok {
		t.Fatal("应可解析")
	}
	if cwd != "C:\\z" {
		t.Fatalf("cwd 不符: %q", cwd)
	}
	if env["K"] != "V" || len(env) != 1 {
		t.Fatalf("异常行应被跳过: %+v", env)
	}
}

// TestEnvDiffFrom 只记与基线不同的键。
func TestEnvDiffFrom(t *testing.T) {
	base := map[string]string{"A": "1", "B": "2"}
	observed := map[string]string{"A": "1", "B": "changed", "C": "new"}
	diff := envDiffFrom(base, observed)
	if len(diff) != 2 || diff["B"] != "changed" || diff["C"] != "new" {
		t.Fatalf("差集不符: %+v", diff)
	}
}
