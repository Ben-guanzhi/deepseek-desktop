package main

// read-before-edit 文件观察守卫（D2 / DSH_ALIGNMENT_RC3，对齐 DSH
// `dsh-fs-observation-policy` 的 observed-state 语义）。
//
// 语义（与 DSH 逐条对齐，见其 README）：
//   - write / edit / delete 覆盖或修改一个文件前，模型必须先读过它：
//     未见过的路径 → FS_NOT_OBSERVED（引导先读）；
//   - 读过但文件已被外部改动（版本失配）→ FS_VERSION_MISMATCH（引导重读重试）；
//   - 读**不存在的路径**授权「带守卫的创建」：之后 write 该路径放行；
//     但若文件随后被别人创建（并发创建），write 时发现实际存在且未读过 → 仍拒绝；
//   - 观察状态按会话隔离（每会话一份已读集）、进程内存态、**不持久**——
//     resume 后须重读（DSH 同款；重启/续跑语境下旧观察不再可信）。
//
// 与 DSH 的实现差异（如实）：
//   - DSH 经 ctx.fs 的 fs/* 事件门实现（所有 fs 工具统一走）；本项目在
//     execRead/execWrite/execEdit/execBash 的关键点直接调用本文件（单体应用，
//     无 seam 层，效果等价）；
//   - DSH 发行版默认 disabled（保持向后兼容）；本项目默认**开启**——
//     read-before-write 是防「模型盲写覆盖」的实际安全增益，且设置可关
//     （Settings.ObservationGuardEnabled，默认 true）。

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"sync"
)

// observationGuard 会话 → 已读文件的版本登记。
type observationGuard struct {
	mu sync.Mutex
	// m[sessionID][path] = 读取时内容的哈希（"" = 读取时确认不存在）
	m map[string]map[string]string
}

var obsGuard = &observationGuard{m: map[string]map[string]string{}}

// contentHash 文件内容哈希（版本指纹）。
func contentHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8]) // 16 hex 足够区分版本
}

// observeRead 登记一次成功读取（execRead 成功路径调用）。
// existed=false 登记「读取时确认不存在」（授权带守卫的创建）。
func observeRead(sessionID, path string, existed bool, content []byte) {
	if sessionID == "" || path == "" {
		return
	}
	h := ""
	if existed {
		h = contentHash(content)
	}
	obsGuard.mu.Lock()
	if obsGuard.m[sessionID] == nil {
		obsGuard.m[sessionID] = map[string]string{}
	}
	obsGuard.m[sessionID][path] = h
	obsGuard.mu.Unlock()
}

// observationState 检查结果。
type observationState int

const (
	// obsUnseen 未读过（write/edit 被拒）
	obsUnseen observationState = iota
	// obsMissingWhenRead 读时确认不存在，且现在仍不存在（新建放行）
	obsStillMissing
	// obsCreatedElsewhere 读时不存在、现在存在（他人创建 → 仍拒，须先读）
	obsCreatedElsewhere
	// obsVersionMatch 读过且当前内容与读取时一致（放行）
	obsVersionMatch
	// obsVersionStale 读过但内容已变（拒绝，引导重读）
	obsVersionStale
)

// checkObserved 检查 path 的观察状态。
func checkObserved(sessionID, path string) observationState {
	obsGuard.mu.Lock()
	byPath := obsGuard.m[sessionID]
	h, seen := byPath[path]
	obsGuard.mu.Unlock()
	if !seen {
		return obsUnseen
	}
	cur, rerr := os.ReadFile(path)
	if rerr != nil {
		if os.IsNotExist(rerr) {
			if h == "" {
				return obsStillMissing // 读时确认不存在，现在仍不存在 → 新建放行
			}
			return obsVersionStale // 读时存在、现在没了（外部删除）→ 须重读
		}
		return obsVersionStale // 读取失败按已变处理（保守）
	}
	if h == "" {
		return obsCreatedElsewhere // 读时不存在、现在存在（他人创建）→ 须先读
	}
	if contentHash(cur) == h {
		return obsVersionMatch
	}
	return obsVersionStale
}

// observationGuardEnabled 进程级开关（设置加载/保存时同步，与 ACL 沙箱同一模式）。
var observationGuardOn = true

// SetObservationGuardEnabled 更新开关（设置加载/保存时调用）。
func SetObservationGuardEnabled(on bool) { observationGuardOn = on }

// ObservationGuardFlag 返回当前开关状态。
func ObservationGuardFlag() bool { return observationGuardOn }

// clearObservations 会话结束时清理（防 map 膨胀；轮次结束不清理——
// 跨轮的观察仍有效，会话删除/应用退出才是语境终点）。
func clearObservations(sessionID string) {
	if sessionID == "" {
		return
	}
	obsGuard.mu.Lock()
	delete(obsGuard.m, sessionID)
	obsGuard.mu.Unlock()
}

// observationDeny 生成拒绝文本（fail informative：引导模型先读）。
// tool 为 write/edit/delete；existed 描述文件当前是否存在于盘上。
func observationDeny(tool, path string, st observationState) string {
	switch st {
	case obsUnseen:
		return "错误（FS_NOT_OBSERVED）：写入或修改前必须先读取该文件。请先用 read 工具读取 " + path + "，再重试 " + tool + "。"
	case obsCreatedElsewhere:
		return "错误（FS_NOT_OBSERVED）：你读取时该文件不存在，但现在已被其它进程创建。请先读取当前内容，确认如何处理后再 " + tool + "。"
	case obsVersionStale:
		return "错误（FS_VERSION_MISMATCH）：该文件在你上次读取后已被修改（外部改动或你此前的其它操作）。请重新读取 " + path + " 获取最新内容，再基于新版本重试 " + tool + "。"
	}
	return "错误：文件观察状态检查未通过，请先读取 " + path + "。"
}
