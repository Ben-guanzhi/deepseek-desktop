package main

// 每文件 mutation queue（ROADMAP P1-1）。
//
// 动机：一旦同一轮里的多个 tool_call 并行执行（Pi: "tool calls run in parallel
// by default"），两个工具就可能同时「读同一文件 → 各自计算 → 写回」，
// 后写的那次会静默覆盖前一次的改动（lost update）。
//
// 不做全局串行（那会毁掉并行），而是按**目标文件**串行：同一文件的整个
// read-modify-write 窗口入队，不同文件互不阻塞。
//
// 对齐 Pi 的实现细节：
//   - 已存在文件用 realpath() 规范化，使符号链接别名共享同一队列
//   - 新文件没有 realpath，回退到「父目录 realpath + 文件名」
//   - Windows 大小写不敏感：key 统一小写，避免 Foo.go 与 foo.go 各自成队
//
// 已知边界（与 Pi 一致）：本队列只串行化**写**。读与写并发时，读方仍可能看到
// 写到一半的内容（os.WriteFile 非原子）。若要消除，需要写侧原子替换 + 读侧重试，
// 属另一项改造（P2 diff/undo 会顺带处理）。

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// mutationQueueEntry 单个文件的串行化闸门 + 引用计数（用于无人使用时回收）。
type mutationQueueEntry struct {
	sem  chan struct{} // 容量 1：获取即独占
	refs int
}

// mutationQueueTable 每文件 mutation queue 的队列表（Phase 6 收编单例：
// 可注册进 AppContext，经工具链透传，取代全局旁路）。
type mutationQueueTable struct {
	mu      sync.Mutex
	entries map[string]*mutationQueueEntry
}

// mutationQueues 全局队列表（作为 AppContext 注册的默认实例；测试与独立调用用）。
// key 为规范化绝对路径。
var mutationQueues = &mutationQueueTable{entries: make(map[string]*mutationQueueEntry)}

// canonicalQueueKey 计算队列键：绝对路径 → realpath（存在时）
// → 父目录 realpath + 文件名（新文件）→ 原绝对路径（兜底）。
// Windows 上统一小写以实现大小写不敏感的同一队列。
func canonicalQueueKey(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	key := abs
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		key = real
	} else {
		// 新文件：没有 realpath，但父目录可能被符号链接指过来。
		parent := filepath.Dir(abs)
		if realParent, perr := filepath.EvalSymlinks(parent); perr == nil {
			key = filepath.Join(realParent, filepath.Base(abs))
		}
	}
	key = filepath.Clean(key)
	if isWindows() {
		key = strings.ToLower(key)
	}
	return key
}

// acquireQueue 取得（必要时创建）指定 key 的队列条目并增加引用计数。
func (t *mutationQueueTable) acquireQueue(key string) *mutationQueueEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry, ok := t.entries[key]
	if !ok {
		entry = &mutationQueueEntry{sem: make(chan struct{}, 1)}
		t.entries[key] = entry
	}
	entry.refs++
	return entry
}

// releaseQueue 释放引用；最后一个使用者离开时删除条目，避免 map 无限增长。
func (t *mutationQueueTable) releaseQueue(key string, entry *mutationQueueEntry) {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry.refs--
	if entry.refs <= 0 {
		// 只有当表里仍是同一条目时才删除（防止被并发重建后误删新条目）
		if cur, ok := t.entries[key]; ok && cur == entry {
			delete(t.entries, key)
		}
	}
}

// withFileMutationQueue 在目标文件的独占窗口内执行 fn。
//
// 保证：
//   - 同一文件（含符号链接别名、Windows 大小写变体）的 fn 串行执行
//   - 不同文件的 fn 互不阻塞
//   - fn panic 时闸门与引用计数都被释放（defer 保证），不会永久死锁
//
// path 为空时直接执行 fn（不进入队列）——无路径语义的工具无需串行化。
// Phase 6：队列表经参数注入（取代全局旁路）。
func (t *mutationQueueTable) withFileMutationQueue(path string, fn func() error) error {
	key := canonicalQueueKey(path)
	if key == "" {
		return fn()
	}
	entry := t.acquireQueue(key)
	defer t.releaseQueue(key, entry)

	// 获取独占（容量 1 的信号量）；释放用 defer 保证 panic 路径也放行。
	entry.sem <- struct{}{}
	defer func() { <-entry.sem }()

	return fn()
}

// pendingQueueCount 返回当前活跃队列条目数（测试与诊断用）。
func (t *mutationQueueTable) pendingQueueCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.entries)
}

// resetMutationQueues 清空队列表（**仅供测试**在用例之间隔离状态）。
func (t *mutationQueueTable) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.entries = make(map[string]*mutationQueueEntry)
}

// mutationQueueFor 从工具执行选项解析队列表；未注入时回退到全局默认实例
// （测试直接调用 exec* 时未走工具链透传）。
func mutationQueueFor(o toolExecOpts) *mutationQueueTable {
	if o.queues != nil {
		return o.queues
	}
	return mutationQueues
}

// fileExists 判断路径是否存在（供队列键回退策略使用）。
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
