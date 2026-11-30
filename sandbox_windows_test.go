//go:build windows

package main

// Windows ACL 沙箱（GAP_PLAN A4）回归测试。
//
// 这些测试是**真实功能测试**：它们实际创建受限令牌、真正启动子进程，
// 并验证「工作区内可写、工作区外不可写」。不是 mock——ACL 沙箱的全部
// 价值就在于「真的被拒」，所以测试必须真的跑。
//
// 运行环境要求：Windows + 对测试所用临时目录有完全控制权限（默认满足）。
// 测试失败即真实缺陷，不存在「跳过就算过」。

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// newTestSandbox 建工作区/外部目录并初始化沙箱。
func newTestSandbox(t *testing.T) (ws, outside string, sb *aclSandbox) {
	t.Helper()
	base := t.TempDir()
	ws = filepath.Join(base, "ws")
	outside = filepath.Join(base, "outside")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	sb, err := newAclSandbox(ws)
	if err != nil {
		t.Fatalf("newAclSandbox: %v", err)
	}
	t.Cleanup(sb.Close)
	return ws, outside, sb
}

// runSandboxed 用受限令牌跑一条 cmd 命令并返回 stdout + 错误。
func runSandboxed(t *testing.T, sb *aclSandbox, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	if err := sb.applyToCmd(cmd); err != nil {
		return "", err
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestAclSandboxGrantsAndSidStable 授权成功 + 能力 SID 跨调用稳定。
func TestAclSandboxGrantsAndSidStable(t *testing.T) {
	ws, _, sb := newTestSandbox(t)
	if !strings.HasPrefix(sb.capSIDStr, "S-1-4-") {
		t.Fatalf("能力 SID 应是 S-1-4-*，实际 %s", sb.capSIDStr)
	}
	// 诊断应报告已授权
	ok, sid, err := diagnoseAclSandbox(ws)
	if err != nil {
		t.Fatalf("diagnoseAclSandbox: %v", err)
	}
	if !ok {
		t.Fatal("新沙箱应在工作区留下能力 SID 授权")
	}
	if sid != sb.capSIDStr {
		t.Fatalf("SID 应稳定: %s vs %s", sid, sb.capSIDStr)
	}
	// 同一工作区重建沙箱，SID 必须一致（复用缓存的前提）
	sb2, err := newAclSandbox(ws)
	if err != nil {
		t.Fatalf("newAclSandbox(2): %v", err)
	}
	defer sb2.Close()
	if sb2.capSIDStr != sb.capSIDStr {
		t.Fatalf("同一工作区的能力 SID 应稳定: %s vs %s", sb.capSIDStr, sb2.capSIDStr)
	}
}

// TestAclSandboxWriteInsideAllowed 工作区内写入必须成功。
func TestAclSandboxWriteInsideAllowed(t *testing.T) {
	ws, _, sb := newTestSandbox(t)
	target := filepath.Join(ws, "inside.txt")
	// 注意：cmd 重定向不接受 exec.Command 转义后的内嵌引号（Go 用 \" 转义，
	// cmd 不认），故这里用无引号形式——临时目录路径不含空格。
	out, err := runSandboxed(t, sb, "cmd", "/c", "echo hello>"+target)
	if err != nil {
		t.Fatalf("工作区内写入应成功: %v (out=%q)", err, out)
	}
	data, rerr := os.ReadFile(target)
	if rerr != nil {
		t.Fatalf("写入的文件应存在: %v", rerr)
	}
	if !strings.Contains(string(data), "hello") {
		t.Fatalf("文件内容不符: %q", data)
	}
}

// TestAclSandboxWriteOutsideDenied 工作区外写入必须被拒——这是本特性存在的理由。
func TestAclSandboxWriteOutsideDenied(t *testing.T) {
	_, outside, sb := newTestSandbox(t)
	target := filepath.Join(outside, "outside.txt")
	out, err := runSandboxed(t, sb, "cmd", "/c", "echo hello>"+target)
	if err == nil {
		// 命令成功 = 沙箱没拦住 = 真实安全缺陷
		t.Fatalf("工作区外写入被放行（沙箱失效）: out=%q", out)
	}
	if _, statErr := os.Stat(target); statErr == nil {
		t.Fatal("工作区外不应产生文件（沙箱失效）")
	}
}

// TestAclSandboxCanStillReadSystem 受限令牌不应把读能力也砍掉。
func TestAclSandboxCanStillReadSystem(t *testing.T) {
	_, _, sb := newTestSandbox(t)
	// 读一个系统文件：Everyone 仍可读，沙箱不应把读也挡掉
	// （否则 shell 连 DLL 都加载不了，什么都跑不起来）
	out, err := runSandboxed(t, sb, "cmd", "/c", "dir", filepath.Join(os.Getenv("SystemRoot"), "System32"))
	if err != nil {
		t.Fatalf("系统目录应可读: %v (out=%q)", err, out)
	}
	if !strings.Contains(strings.ToLower(out), "system32") && len(out) == 0 {
		t.Fatalf("应列出内容: %q", out)
	}
}

// TestAclSandboxTempIsPrivate 子进程的 TMP/TEMP 指向私有临时目录。
func TestAclSandboxTempIsPrivate(t *testing.T) {
	_, _, sb := newTestSandbox(t)
	out, err := runSandboxed(t, sb, "cmd", "/c", "echo", "%TMP%")
	if err != nil {
		t.Fatalf("读取 %%TMP%% 失败: %v", err)
	}
	if !strings.Contains(out, "deepseek-acl-") {
		t.Fatalf("TMP 应指向私有临时目录，实际 %q", out)
	}
}

// TestAclSandboxRevokeAndRepair 撤销后再修复，状态随之变化。
func TestAclSandboxRevokeAndRepair(t *testing.T) {
	ws, _, sb := newTestSandbox(t)
	ok, _, err := diagnoseAclSandbox(ws)
	if err != nil || !ok {
		t.Fatalf("初始应已授权: ok=%v err=%v", ok, err)
	}
	removed, err := revokeAclSid(ws, sb.capSID)
	if err != nil {
		t.Fatalf("revokeAclSid: %v", err)
	}
	if !removed {
		t.Fatal("应移除能力 SID 的 ACE")
	}
	ok, _, err = diagnoseAclSandbox(ws)
	if err != nil {
		t.Fatalf("diagnose: %v", err)
	}
	if ok {
		t.Fatal("撤销后不应仍报已授权")
	}
	// 修复
	fixed, sid, err := repairAclSandbox(ws)
	if err != nil || !fixed {
		t.Fatalf("repairAclSandbox: fixed=%v err=%v", fixed, err)
	}
	if sid != sb.capSIDStr {
		t.Fatalf("修复应用同一 SID: %s vs %s", sid, sb.capSIDStr)
	}
}

// TestAclSandboxNoUnrestrictedFallback 令牌创建失败时不得无约束启动。
//
// 用一个不存在的工作区触发失败，验证 applyToCmd 返回错误而非静默放行。
func TestAclSandboxNoUnrestrictedFallback(t *testing.T) {
	sb := &aclSandbox{workspace: "", capSID: nil}
	cmd := exec.Command("cmd", "/c", "echo hi")
	if err := sb.applyToCmd(cmd); err == nil {
		t.Fatal("无能力 SID 时 applyToCmd 必须报错（绝不无约束启动）")
	}
}



// TestAclSandboxWiredIntoShellTool 验证开关确实接到了 shell 执行链上。
//
// 这是「实机验证模型不肯配合」时的确定性替代：直接调 execBashWithProgress
// （与真实工具调用同一入口），断言沙箱生效——
// 写工作区成功、写工作区外被拒。
func TestAclSandboxWiredIntoShellTool(t *testing.T) {
	SetAclSandboxEnabled(true)
	t.Cleanup(func() { SetAclSandboxEnabled(false) })
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}

	call := ToolCall{ID: "c1", Name: "bash", Arguments: map[string]any{
		"command": "echo inside>" + filepath.Join(ws, "ok.txt"),
	}}
	confirm := func(tool, detail string) bool { return true }
	out, err := execBashWithProgress(call, confirm, ws, nil, withAclSandbox(true))
	if err != nil {
		t.Fatalf("沙箱内执行失败: %v (out=%q)", err, out)
	}
	if _, statErr := os.Stat(filepath.Join(ws, "ok.txt")); statErr != nil {
		t.Fatalf("工作区内应写入成功: %v", statErr)
	}

	outsideTarget := filepath.Join(outside, "no.txt")
	call2 := ToolCall{ID: "c2", Name: "bash", Arguments: map[string]any{
		"command": "echo outside>" + outsideTarget,
	}}
	out2, err2 := execBashWithProgress(call2, confirm, ws, nil, withAclSandbox(true))
	if _, statErr := os.Stat(outsideTarget); statErr == nil {
		t.Fatalf("工作区外不应被写入（沙箱未生效）: out=%q err=%v", out2, err2)
	}
}

// TestAclSandboxDisabledByDefault 关闭时行为与引入前完全一致（不受限）。
func TestAclSandboxDisabledByDefault(t *testing.T) {
	SetAclSandboxEnabled(true)
	t.Cleanup(func() { SetAclSandboxEnabled(false) })
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	confirm := func(tool, detail string) bool { return true }
	outsideTarget := filepath.Join(outside, "plain.txt")
	call := ToolCall{ID: "c3", Name: "bash", Arguments: map[string]any{
		"command": "echo plain>" + outsideTarget,
	}}
	out, err := execBashWithProgress(call, confirm, ws, nil, withAclSandbox(false))
	if err != nil {
		t.Fatalf("关闭沙箱时执行失败: %v (out=%q)", err, out)
	}
	if _, statErr := os.Stat(outsideTarget); statErr != nil {
		t.Fatalf("关闭沙箱时不应拦截工作区外写入: %v", statErr)
	}
}