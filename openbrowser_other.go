//go:build !windows

package main

import (
	"os/exec"
	"runtime"
)

// openBrowserPlatform 非 Windows：xdg-open / open。
func openBrowserPlatform(rawURL string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", rawURL).Start()
	default:
		return exec.Command("xdg-open", rawURL).Start()
	}
}
