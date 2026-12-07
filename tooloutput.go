package main

// 工具输出上限（ROADMAP P1-3）。
//
// 动机：此前 `truncateOutput` 硬编码 16000 字节、`execRead` 硬编码 2000 行/50KB。
// 不同模型窗口差别很大（32k vs 200k），固定上限要么浪费上下文、要么一次工具结果
// 就把窗口吃掉。OpenCode 与 Pi 都把这类上限做成配置（`tool_output.max_lines/max_bytes`）。
//
// 设计取舍：把限制放在**进程级配置快照**里，而不是穿进每个 exec* 的参数——
// 后者需要改 8 个函数的签名与全部测试调用，收益不匹配。
// 快照由 `SettingsService` 在加载/保存时刷新（见 settings.go），
// 单实例桌面应用不存在多套并发配置，因此无一致性问题。

import (
	"sync"
)

const (
	// defaultToolOutputMaxLines 单次工具输出的默认行数上限（Pi: 2000）。
	defaultToolOutputMaxLines = 2000
	// defaultToolOutputMaxBytes 单次工具输出的默认字节上限（Pi: 51200）。
	defaultToolOutputMaxBytes = 51200
	// readPageMaxLines / readPageMaxBytes 是 read 的**单页**上限（与总输出上限解耦）。
	readPageMaxLines = 2000
	readPageMaxBytes = 50 * 1024
)

// toolOutputLimits 当前生效的输出上限（受锁保护，供并发工具并行读取）。
var toolOutputLimits = struct {
	mu       sync.RWMutex
	maxLines int
	maxBytes int
}{maxLines: defaultToolOutputMaxLines, maxBytes: defaultToolOutputMaxBytes}

// SetToolOutputLimits 更新输出上限（由设置加载/保存时调用）。
// 非法值（<=0）回退默认，并对上限做钳制，避免配置写出病态值。
func SetToolOutputLimits(maxLines, maxBytes int) {
	if maxLines <= 0 {
		maxLines = defaultToolOutputMaxLines
	}
	if maxBytes <= 0 {
		maxBytes = defaultToolOutputMaxBytes
	}
	// 上限：行数 100k 行、字节 4 MiB —— 超过这个量级已经没有「可读性」可言。
	if maxLines > 100000 {
		maxLines = 100000
	}
	if maxBytes > 4<<20 {
		maxBytes = 4 << 20
	}
	toolOutputLimits.mu.Lock()
	toolOutputLimits.maxLines = maxLines
	toolOutputLimits.maxBytes = maxBytes
	toolOutputLimits.mu.Unlock()
}

// currentToolOutputLimits 返回当前生效的上限（行数, 字节数）。
func currentToolOutputLimits() (maxLines, maxBytes int) {
	toolOutputLimits.mu.RLock()
	defer toolOutputLimits.mu.RUnlock()
	return toolOutputLimits.maxLines, toolOutputLimits.maxBytes
}

// resetToolOutputLimits 恢复默认（**仅供测试**隔离状态）。
func resetToolOutputLimits() {
	SetToolOutputLimits(defaultToolOutputMaxLines, defaultToolOutputMaxBytes)
}
