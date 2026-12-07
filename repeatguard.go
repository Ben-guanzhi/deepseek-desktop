package main

// D3 重复工具调用劝导（DSH_ALIGNMENT_RC3，对齐 DSH `dsh-repeat-tool-reminder`）：
// 模型对**同参数**的工具调用反复出现时，在工具结果前缀注入 advisory 提醒——
// 不阻断（对齐 DSH 的 advisory 语义），只让模型意识到自己在绕圈。
//
// 设计：
//   - 键 = tool 名 + 参数规范化序列化（同参才算重复；改了参数不算）；
//   - 滑动窗口 = 最近 repeatWindow 次调用（不限时长——长会话的历史重复
//     隔了几十次有效调用不该再提醒）；
//   - 阈值 = 窗口内第 repeatThreshold 次同键命中 → 注入提醒；
//   - 按会话隔离；提醒只注入一次（同一连击里不重复刷屏——连续命中时
//     每次都注入会挤占结果，改为「首次越线注入 + 每 3 次再注入」的节流）。
//
// 为什么是 advisory 而不是阻断（对齐 DSH）：重复调用有时是**合法的**
// （bash 命令重试、轮询构建状态），阻断会破坏合法场景；提醒让模型自行判断。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
)

const (
	// repeatWindow 滑动窗口大小（最近 N 次工具调用）。
	repeatWindow = 8
	// repeatThreshold 窗口内同键第 N 次出现 → 注入提醒。
	repeatThreshold = 3
	// repeatReinject 持续重复时每 N 次再注入一次（避免刷屏也避免提醒消失）。
	repeatReinject = 3
)

// repeatReminder 会话 → 工具调用滑动窗口。
type repeatReminder struct {
	mu sync.Mutex
	m  map[string][]string // sessionID → 最近 repeatWindow 个调用键
}

var repeatTracker = &repeatReminder{m: map[string][]string{}}

// toolCallKey 工具调用的去重键（name + 规范化参数哈希）。
func toolCallKey(name string, args map[string]any) string {
	b, _ := json.Marshal(args)
	sum := sha256.Sum256(append([]byte(name+"\x00"), b...))
	return hex.EncodeToString(sum[:8])
}

// record 记录一次调用并返回是否应注入提醒（表方法，Phase 6 收编单例）。
// 返回 (shouldRemind, count)——count 是窗口内的同键次数。
func (r *repeatReminder) record(sessionID, key string) (bool, int) {
	if sessionID == "" {
		return false, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	seq := r.m[sessionID]
	seq = append(seq, key)
	if len(seq) > repeatWindow {
		seq = seq[len(seq)-repeatWindow:]
	}
	r.m[sessionID] = seq
	count := 0
	for _, k := range seq {
		if k == key {
			count++
		}
	}
	if count < repeatThreshold {
		return false, count
	}
	// 越线后节流：第 threshold 次、以及此后每 reinject 次注入一次
	if (count-repeatThreshold)%repeatReinject == 0 {
		return true, count
	}
	return false, count
}

// clear 会话结束时清理（防 map 膨胀）。
func (r *repeatReminder) clear(sessionID string) {
	if sessionID == "" {
		return
	}
	r.mu.Lock()
	delete(r.m, sessionID)
	r.mu.Unlock()
}

// recordToolCall 记录一次调用（全局回退，测试用）。
func recordToolCall(sessionID, key string) (bool, int) {
	return repeatTracker.record(sessionID, key)
}

// clearRepeatTracker 会话结束时清理（全局回退，测试用）。
func clearRepeatTracker(sessionID string) {
	repeatTracker.clear(sessionID)
}

// repeatFor 从工具执行选项解析重复调用劝导表；未注入时回退到全局默认实例。
func repeatFor(o toolExecOpts) *repeatReminder {
	if o.repeat != nil {
		return o.repeat
	}
	return repeatTracker
}

// repeatAdviceText 生成提醒文本（注入工具结果前缀）。
func repeatAdviceText(tool string, count int) string {
	return fmt.Sprintf(
		"[advisory] 注意：这是最近 %d 次调用中第 %d 次以完全相同的参数调用 %s。"+
			"如果每次结果都一样，重复调用不会带来新信息——请检查参数是否需要调整，"+
			"或改用其它方式推进任务。结果如下：\n\n",
		repeatWindow, count, tool)
}
