package main

import (
	"fmt"
	"os"
	"path/filepath"
)

// 数据目录环境变量覆盖。Windows 的 os.UserConfigDir() 只认 %AppData%，
// 单靠 XDG_CONFIG_HOME 无法在测试里隔离；统一从此处解析，测试与真实运行
// 走同一份逻辑，避免测试把会话写进真实用户目录。
const homeEnv = "DEEPSEEK_DESKTOP_HOME"

// appDir 返回应用数据目录（%AppData%/deepseek-desktop 或覆盖值），并确保存在。
func appDir() (string, error) {
	if dir := os.Getenv(homeEnv); dir != "" {
		dir = filepath.Join(dir, "deepseek-desktop")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("无法创建数据目录 %s: %w", dir, err)
		}
		return dir, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	dir = filepath.Join(dir, "deepseek-desktop")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("无法创建数据目录 %s: %w", dir, err)
	}
	return dir, nil
}

// webviewUserDataPath 返回 WebView2 的用户数据目录（应用数据目录/webview）。
//
// Wails v3 的默认值是 %AppData%\<exeName>——当 exe 被复制/改名（哪怕只是
// 换个文件名）时，会指向一个新的 profile 目录；若旧 profile 的 LOCK 残留
// 或同名目录被其它实例占用，控制器创建会以 800700aa / 8000ffff 失败。
// 显式指到应用数据目录下的固定子目录，行为可预期且与其它应用隔离。
//
// 取不到应用数据目录时返回空串 → Wails 回退到默认行为（不因此启动失败）。
func webviewUserDataPath() string {
	dir, err := appDir()
	if err != nil {
		return ""
	}
	p := filepath.Join(dir, "webview")
	if err := os.MkdirAll(p, 0o700); err != nil {
		return ""
	}
	return p
}
