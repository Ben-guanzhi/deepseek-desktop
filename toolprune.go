package main

// 工具结果修剪（GAP_PLAN A8，对齐 DSH `dsh-compaction-tool-result-pruner`）。
//
// ── 定位：压缩的第 0 级 ─────────────────────────────────────────────────
// 上下文超预算时，先做**确定性修剪**（零 LLM 成本），仍不够再走 LLM 摘要：
//
//   超预算 → ① 修剪长工具结果的中间跨度（本文件，零成本）
//           → ② 仍超 → LLM 摘要压缩（compaction.go，要一次模型调用）
//
// 为什么值得单独做一级：一次 `go build` 或大文件读取可能产生 50–200KB 的工具结果，
// 它们**在历史里已经看过了**，但整段重发既贵又挤占窗口。
// 修剪是**确定性**的（同输入同输出），不引入模型的不确定性，
// 也不需要为「回收一点空间」付出一次 LLM 调用。
//
// ── 非破坏性 ───────────────────────────────────────────────────────────
// 修剪只作用于**发给模型的那份副本**（contextSource），
// **不改存储**——本地历史、导出、undo 看到的都是原文。
// 这与 context_edit 的「投影」思路一致：存储是权威，发送是投影。
//
// ── 边界（如实记录）─────────────────────────────────────────────────────
//   · 只修剪**历史**消息（默认保护最近 4 条）——最近的结果模型还在用；
//   · 短消息不修剪（< 2000 字符）：收益小、伤害可读性；
//   · 保留首尾各 25%，中间替换为标记——模型仍能看到「这段输出讲的是什么」
//     以及结尾的结论/错误信息（错误常在末尾）。

import (
	"fmt"
	"log"
	"strings"
)

const (
	// pruneMinChars 低于此长度的消息不修剪（收益不足以抵消可读性损失）。
	pruneMinChars = 2000
	// pruneKeepRatio 保留首尾各占原长的比例（中间被替换为标记）。
	pruneKeepRatio = 0.25
	// pruneProtectRecent 保护最近 N 条消息不被修剪。
	pruneProtectRecent = 4
	// pruneMarker 替换中间跨度的标记（与 DSH 一致）。
	pruneMarker = "\n\n[... tool result middle pruned ...]\n\n"
)

// pruneLongResults 对超预算的消息列表做确定性修剪，返回**新切片**与是否发生修剪。
//
// budget 是预算 token 数（通常是 window - reserve）。
// 只在「估算超预算」时动手；逐轮削减最长的那条，直到达标或无可修剪。
func pruneLongResults(msgs []ChatMessage, budget int) ([]ChatMessage, bool) {
	if len(msgs) == 0 || estimateMessages(msgs) <= budget {
		return msgs, false
	}
	out := make([]ChatMessage, len(msgs))
	copy(out, msgs)

	// 长度一律按 **rune** 计：与 pruneMiddle 的守卫保持一致。
	// 混用字节数会出 bug——中文内容 6000 字节只有 2000 rune，
	// 外层按字节判定「还够长」、内层按 rune 判定「不必再剪」，
	// 于是同一条被无限次选中且原样返回（实测挂死）。
	//
	// 增量维护 token 估算与 rune 长度（审计 B10，2026-11-16）：修复前每轮对
	// 全部消息重扫 rune 长度 + 全量重估 token——最坏 O(迭代数 × 全表字节)。
	// 改为增量后每轮只付「被剪那条」的代价；循环结构、选中规则与输出
	// 与旧实现**逐位一致**。
	runeLens := make([]int, len(out))
	tokens := 0
	for i, m := range out {
		runeLens[i] = len([]rune(m.Content))
		tokens += estimateTokens(m.Content)
	}
	initialTokens := tokens
	for tokens > budget {
		bestIdx := -1
		bestLen := 0
		for i := 0; i < len(out)-pruneProtectRecent; i++ {
			// 已带修剪标记的内容跳过（审计 E3，2026-11-17）：历史轮次的工具结果
			// 可能已被上一轮修剪过——再剪只会把「首尾 25%」再砍半，标记本身
			// 重复嵌套，信息量趋零。hasPrunedMarker 由死代码转为生产守卫。
			if runeLens[i] >= pruneMinChars && runeLens[i] > bestLen && !hasPrunedMarker(out[i].Content) {
				bestLen = runeLens[i]
				bestIdx = i
			}
		}
		if bestIdx < 0 {
			break // 无可修剪
		}
		before := out[bestIdx].Content
		out[bestIdx].Content = pruneMiddle(before)
		if out[bestIdx].Content == before {
			// 无进展保护：pruneMiddle 认为已足够短（或内容异常），
			// 继续选它只会空转。直接终止整个修剪。
			break
		}
		tokens -= estimateTokens(before)
		tokens += estimateTokens(out[bestIdx].Content)
		runeLens[bestIdx] = len([]rune(out[bestIdx].Content))
	}
	if tokens == initialTokens {
		return msgs, false
	}
	return out, true
}

// pruneMiddle 把字符串中间替换为标记，保留首尾。
func pruneMiddle(s string) string {
	// 按 rune 计数避免切断多字节字符（中文/emoji 常见）。
	runes := []rune(s)
	if len(runes) < pruneMinChars {
		return s
	}
	keep := int(float64(len(runes)) * pruneKeepRatio)
	if keep < 1 {
		keep = 1
	}
	head := string(runes[:keep])
	tail := string(runes[len(runes)-keep:])
	return head + pruneMarker + tail
}

// applyLevelZeroPruning 是压缩第 0 级的**唯一入口**（chat.go 调用它）。
//
// 抽成函数而不是把逻辑写在 chat.go 的闭包里：
// 压缩是「两级」决策（先修剪、不够再摘要），这段判断值得被单测覆盖，
// 而闭包内的代码无法直接测。返回 (发给模型的消息, 是否发生了修剪)。
func (c *ChatService) applyLevelZeroPruning(msgs []ChatMessage, settings Settings) ([]ChatMessage, bool) {
	if !settings.CompactionEnabled {
		return msgs, false
	}
	window, reserve, _ := compactionLimits(settings, settings.Model)
	budget := window - reserve
	if budget <= 0 || estimateMessages(msgs) <= budget {
		return msgs, false
	}
	pruned, ok := pruneLongResults(msgs, budget)
	if !ok {
		return msgs, false
	}
	before, _ := pruneStats(msgs, msgs)
	_, after := pruneStats(msgs, pruned)
	log.Printf("工具结果修剪：%d → %d 字符（确定性，压缩第 0 级）", before, after)
	return pruned, true
}

// needsLevelOneCompaction 判断修剪后是否仍需 LLM 摘要（第 1 级）。
func needsLevelOneCompaction(msgs []ChatMessage, settings Settings) bool {
	if !settings.CompactionEnabled {
		return false
	}
	window, reserve, _ := compactionLimits(settings, settings.Model)
	return estimateMessages(msgs) > window-reserve
}

// formatPruneNotice 生成给用户/模型的说明（解释为什么输出里出现标记）。
func formatPruneNotice(originalLen, prunedLen int) string {
	return fmt.Sprintf("（较早的工具输出已精简：约 %d 字符 → %d 字符，中间段以 [...] 代替；"+
		"本地历史仍保留完整内容）", originalLen, prunedLen)
}

// estimateMessages 估算消息列表的 token 数（复用既有 estimator）。
func estimateMessages(msgs []ChatMessage) int {
	total := 0
	for _, m := range msgs {
		total += estimateTokens(m.Content)
	}
	return total
}

// pruneStats 统计一次修剪前后的字符数（用于日志/说明）。
func pruneStats(before, after []ChatMessage) (int, int) {
	sum := func(ms []ChatMessage) int {
		n := 0
		for _, m := range ms {
			n += len(m.Content)
		}
		return n
	}
	return sum(before), sum(after)
}

// hasPrunedMarker 判断文本里是否已带修剪标记（审计 E3 接入生产：pruneLongResults
// 的候选筛选跳过已剪过的内容——重复修剪只会嵌套标记、抹掉残余信息）。
func hasPrunedMarker(s string) bool {
	return strings.Contains(s, "[... tool result middle pruned ...]")
}
