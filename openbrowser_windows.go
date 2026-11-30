//go:build windows

package main

import (
	"os/exec"
)

// openBrowserPlatform Windows：rundll32 打开默认浏览器（无额外依赖）。
// start 命令在 cmd 里对带 & 的 URL 有转义陷阱，rundll32 更稳。
func openBrowserPlatform(rawURL string) error {
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL).Start()
}
