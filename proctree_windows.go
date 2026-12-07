//go:build windows

package main

import (
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// prepareProcessGroup Windows 无需设置进程组：taskkill /T 即可终止整树。
func prepareProcessGroup(cmd *exec.Cmd) {}

var (
	kernel32                       = syscall.NewLazyDLL("kernel32.dll")
	procOpenProcess                = kernel32.NewProc("OpenProcess")
	procGetProcessTimes            = kernel32.NewProc("GetProcessTimes")
	procQueryFullProcessImageNameW = kernel32.NewProc("QueryFullProcessImageNameW")
	procCloseHandle                = kernel32.NewProc("CloseHandle")
)

const processQueryLimitedInformation = 0x1000

// processImageName 返回 pid 对应进程的可执行文件全路径；进程不存在返回 ""。
func processImageName(pid int) string {
	h, _, _ := procOpenProcess.Call(uintptr(processQueryLimitedInformation), 0, uintptr(pid))
	if h == 0 {
		return "" // 进程已不存在（ERROR_INVALID_PARAMETER 等）
	}
	defer procCloseHandle.Call(h)
	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	r, _, _ := procQueryFullProcessImageNameW.Call(
		h, 0,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)),
	)
	if r == 0 || size == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:size])
}

// killWholeTree 终止 cmd 及其所有子进程（Windows）。
//
// **PID 复用防护（2026-11-13，审计 A 组门禁期间实测定位）**：
// taskkill /T /F 是**按 PID** 的。目标进程退出后 PID 被系统复用时，这条命令会
// 把一个无关进程（可能是 go test 的祖先进程树）连根杀掉——表现为测试二进制
// **无任何输出地死亡（exit -1）**。这正是项目历史「1/114 偶发测试失败」（§P25，
// 当时未定位）与修复期间 5/5 稳定复现的共同根因：pi/MCP 等测试的 watcher 会
// 对**早已退出**的子进程 PID 反复 taskkill。
//
// 因此 taskkill 前做两道**实例校验**：
//  1. PID 仍存在（OpenProcess）；
//  2. 进程映像与我们启动的一致（QueryFullProcessImageName 对比 cmd.Path）——
//     不一致 = PID 已被复用，绝不 taskkill。
//
// 兜底 `cmd.Process.Kill()` 走**我们自己持有的句柄**，天然免疫 PID 复用。
func killWholeTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	img := processImageName(pid)
	if img == "" {
		// 目标 PID 已不存在：进程已退出，整树随之终结，无需 taskkill
		//（也不可 taskkill——该 PID 可能已易主）。
		_ = cmd.Process.Kill()
		return
	}
	if want := strings.ToLower(filepath.Base(cmd.Path)); want != "" {
		got := strings.ToLower(filepath.Base(img))
		if got != want && got != want+".exe" {
			// PID 已被复用为别的程序：绝不 taskkill。
			// 仍用句柄 Kill 兜底（对我们启动的那个进程实例，句柄始终正确）。
			_ = cmd.Process.Kill()
			return
		}
	}
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run()
	_ = cmd.Process.Kill()
}
