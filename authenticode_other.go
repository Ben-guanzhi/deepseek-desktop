//go:build !windows

package main

// 非 Windows 平台的 Authenticode 占位。
//
// 本项目是 Windows 单平台应用（Wails + WebView2），因此这里只提供
// 一个诚实的「不支持」实现，而不是静默返回 true（那会造成「已校验」的错觉）。

import "runtime"

// verifyAuthenticode 在非 Windows 平台始终返回「不支持」。
func verifyAuthenticode(path string) (bool, string) {
	return false, "Authenticode 校验仅支持 Windows（当前平台：" + runtime.GOOS + "）"
}
