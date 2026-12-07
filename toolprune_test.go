package main

// 工具结果修剪（GAP_PLAN A8）回归测试。
//
// 覆盖：
//   1. 超预算才修剪；不超预算原样返回
//   2. 修剪保留首尾、中间替换为标记
//   3. 保护最近 N 条不被修剪
//   4. 短消息不修剪（收益不抵可读性损失）
//   5. 多轮削减：逐轮削最长的那条，直到达标
//   6. 不修改原切片（非破坏性——只影响发给模型的副本）
//   7. 多字节字符不被切断（中文/emoji）
//   8. 无内容可修剪时返回 ok=false
//   9. pruneStats / hasPrunedMarker 辅助

import (
	"strings"
	"testing"
)

// TestPruneOnlyWhenOverBudget 不超预算不动手。
func TestPruneOnlyWhenOverBudget(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "user", Content: "短问题"},
		{Role: "assistant", Content: "短回答"},
	}
	out, ok := pruneLongResults(msgs, 100000)
	if ok {
		t.Fatal("不超预算不应修剪")
	}
	if len(out) != 2 || out[0].Content != "短问题" {
		t.Fatalf("应原样返回: %+v", out)
	}
}

// TestPruneKeepsHeadAndTail 保留首尾、中间替换为标记。
func TestPruneKeepsHeadAndTail(t *testing.T) {
	long := strings.Repeat("a", 4000)
	// 注意保护窗口：最后 pruneProtectRecent(4) 条不会被修剪，
	// 所以被剪的那条前面要留足「填充」消息。
	msgs := []ChatMessage{
		{Role: "user", Content: "问题"},
		{Role: "assistant", Content: long},
		{Role: "assistant", Content: "填充1"},
		{Role: "assistant", Content: "填充2"},
		{Role: "assistant", Content: "填充3"},
		{Role: "assistant", Content: "填充4"},
		{Role: "assistant", Content: "填充5"},
		{Role: "assistant", Content: "填充6"},
	}
	out, ok := pruneLongResults(msgs, 10)
	if !ok {
		t.Fatal("应发生修剪")
	}
	pruned := out[1].Content
	if !strings.Contains(pruned, "[... tool result middle pruned ...]") {
		t.Fatalf("应含修剪标记: %q", pruned[:200])
	}
	// 首部保留
	if !strings.HasPrefix(pruned, "aaaa") {
		t.Fatalf("应保留首部: %q", pruned[:50])
	}
	// 尾部保留
	if !strings.HasSuffix(pruned, "aaaa") {
		t.Fatalf("应保留尾部: %q", pruned[len(pruned)-50:])
	}
	// 中间被替换
	if len(pruned) >= len(long) {
		t.Fatalf("应比原文短: %d vs %d", len(pruned), len(long))
	}
}

// TestPruneProtectsRecentMessages 最近 N 条不被修剪。
func TestPruneProtectsRecentMessages(t *testing.T) {
	long := strings.Repeat("x", 5000)
	// 4 条长的 + 4 条近的（保护范围）
	msgs := []ChatMessage{
		{Role: "assistant", Content: long},
		{Role: "assistant", Content: long},
		{Role: "assistant", Content: long},
		{Role: "assistant", Content: long},
		{Role: "assistant", Content: long}, // 保护开始
		{Role: "assistant", Content: long},
		{Role: "assistant", Content: long},
		{Role: "assistant", Content: long},
	}
	out, ok := pruneLongResults(msgs, 10)
	if !ok {
		t.Fatal("应发生修剪")
	}
	// 后 4 条应原样
	for i := len(msgs) - pruneProtectRecent; i < len(msgs); i++ {
		if out[i].Content != msgs[i].Content {
			t.Fatalf("第 %d 条在保护范围内，不应被修剪", i)
		}
	}
	// 前 4 条应被修剪
	if !strings.Contains(out[0].Content, "pruned") {
		t.Fatal("第 0 条应被修剪")
	}
}

// TestPruneSkipsShortMessages 短消息不修剪。
func TestPruneSkipsShortMessages(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "assistant", Content: strings.Repeat("s", pruneMinChars-1)},
	}
	out, ok := pruneLongResults(msgs, 1)
	if ok {
		t.Fatal("只有一条短消息时不该报「修剪过」")
	}
	_ = out
}

// TestPruneIteratesUntilBudget 多轮削减直到达标。
func TestPruneIteratesUntilBudget(t *testing.T) {
	// 10 条长消息，预算很小 → 应逐轮削减
	msgs := make([]ChatMessage, 0, 12)
	for i := 0; i < 10; i++ {
		msgs = append(msgs, ChatMessage{Role: "assistant", Content: strings.Repeat("z", 8000)})
	}
	// 保护最近 4 条 → 只有前 6 条可修
	msgs = append(msgs, ChatMessage{Role: "user", Content: "最近1"})
	msgs = append(msgs, ChatMessage{Role: "assistant", Content: "最近2"})
	msgs = append(msgs, ChatMessage{Role: "user", Content: "最近3"})
	msgs = append(msgs, ChatMessage{Role: "assistant", Content: "最近4"})

	out, ok := pruneLongResults(msgs, 5)
	if !ok {
		t.Fatal("应发生修剪")
	}
	if estimateMessages(out) >= estimateMessages(msgs) {
		t.Fatal("修剪后应更小")
	}
}

// TestPruneNonDestructive 不修改原切片（本地历史/导出看到的仍是原文）。
func TestPruneNonDestructive(t *testing.T) {
	orig := strings.Repeat("q", 6000)
	msgs := []ChatMessage{
		{Role: "assistant", Content: orig},
		{Role: "assistant", Content: "b"},
		{Role: "assistant", Content: "c"},
		{Role: "assistant", Content: "d"},
		{Role: "assistant", Content: "e"},
	}
	out, ok := pruneLongResults(msgs, 5)
	if !ok {
		t.Fatal("应发生修剪")
	}
	if msgs[0].Content != orig {
		t.Fatal("原切片不应被修改（存储是权威，发送是投影）")
	}
	if out[0].Content == orig {
		t.Fatal("副本应被修剪")
	}
}

// TestPruneMiddleDoesNotSplitRunes 多字节字符不被切断。
func TestPruneMiddleDoesNotSplitRunes(t *testing.T) {
	// 全中文（每字 3 字节）
	long := strings.Repeat("中", 2000)
	msgs := []ChatMessage{
		{Role: "assistant", Content: long},
		{Role: "assistant", Content: "b"},
		{Role: "assistant", Content: "c"},
		{Role: "assistant", Content: "d"},
		{Role: "assistant", Content: "e"},
	}
	out, ok := pruneLongResults(msgs, 5)
	if !ok {
		t.Fatal("应发生修剪")
	}
	// 结果应是合法 UTF-8（能被 range 正常遍历）
	for _, r := range out[0].Content {
		if r == '�' {
			t.Fatal("不应出现替换字符（说明切断了多字节字符）")
		}
	}
}

// TestPruneNothingToDo 无可修剪内容时返回 ok=false。
func TestPruneNothingToDo(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "assistant", Content: "short"},
		{Role: "assistant", Content: "also short"},
		{Role: "assistant", Content: "still short"},
		{Role: "assistant", Content: "end"},
		{Role: "assistant", Content: "end2"},
	}
	if _, ok := pruneLongResults(msgs, 1); ok {
		t.Fatal("全是短消息时应返回 ok=false")
	}
}

// TestPruneStatsAndMarker 辅助函数。
func TestPruneStatsAndMarker(t *testing.T) {
	before := []ChatMessage{{Content: strings.Repeat("a", 100)}}
	after := []ChatMessage{{Content: "short"}}
	b, _ := pruneStats(before, before)
	_, a := pruneStats(before, after)
	if b != 100 || a != 5 {
		t.Fatalf("统计不符: %d %d", b, a)
	}
	if hasPrunedMarker("no marker") {
		t.Fatal("无标记应返回 false")
	}
	if !hasPrunedMarker(pruneMarker) {
		t.Fatal("有标记应返回 true")
	}
}

// TestPruneSkipsAlreadyPruned（审计 E3，2026-11-17）：
// 已带修剪标记的内容不再被二次修剪——历史轮次的工具结果可能已被上一轮剪过，
// 重复修剪只会嵌套标记、抹掉残余信息。
func TestPruneSkipsAlreadyPruned(t *testing.T) {
	// 一条已剪过的长消息（标记在中间）+ 一条未剪过的长消息；预算只够剪一条
	pruned := strings.Repeat("p", 1500) + pruneMarker + strings.Repeat("p", 1500)
	fresh := strings.Repeat("f", 6000)
	msgs := []ChatMessage{
		{Role: "tool", Content: pruned},
		{Role: "tool", Content: fresh},
		// 保护区的 4 条占位
		{Role: "user", Content: "u1"}, {Role: "assistant", Content: "a1"},
		{Role: "user", Content: "u2"}, {Role: "assistant", Content: "a2"},
	}
	out, changed := pruneLongResults(msgs, estimateMessages(msgs)-100)
	if !changed {
		t.Fatal("预算超限应发生修剪")
	}
	// E3 守卫验证：已剪过的 out[0] 必须原样保留（不被选中、不嵌套标记）；
	// 被剪的应是未剪过的 out[1]（剪后自然带标记）。
	if strings.Count(out[0].Content, pruneMarker) != 1 {
		t.Fatalf("已剪过的消息应原样保留（不嵌套标记），实际标记数 %d", strings.Count(out[0].Content, pruneMarker))
	}
	if !strings.Contains(out[1].Content, pruneMarker) {
		t.Fatal("被修剪的应是未剪过的那条（fresh）")
	}
	if strings.Count(out[1].Content, pruneMarker) != 1 {
		t.Fatalf("fresh 应恰好被剪一次，实际标记数 %d", strings.Count(out[1].Content, pruneMarker))
	}
}

// TestEstimateMessages estimateMessages 与 estimateTokens 一致。
func TestEstimateMessages(t *testing.T) {
	msgs := []ChatMessage{
		{Content: "hello world"},
		{Content: "another message"},
	}
	want := estimateTokens("hello world") + estimateTokens("another message")
	if got := estimateMessages(msgs); got != want {
		t.Fatalf("estimateMessages = %d, want %d", got, want)
	}
}

// ── 集成层：两级压缩决策 ──

// TestApplyLevelZeroPruningGatedBySettings 关闭时不修剪。
func TestApplyLevelZeroPruningGatedBySettings(t *testing.T) {
	c := &ChatService{}
	msgs := []ChatMessage{
		{Role: "assistant", Content: strings.Repeat("a", 8000)},
		{Role: "assistant", Content: "b"},
		{Role: "assistant", Content: "c"},
		{Role: "assistant", Content: "d"},
		{Role: "assistant", Content: "e"},
	}
	// 关闭压缩 → 原样返回
	out, ok := c.applyLevelZeroPruning(msgs, Settings{CompactionEnabled: false})
	if ok {
		t.Fatal("关闭压缩时不应修剪")
	}
	if out[0].Content != msgs[0].Content {
		t.Fatal("应原样返回")
	}
}

// TestApplyLevelZeroPruningIntegration 超预算时触发，且返回可测。
func TestApplyLevelZeroPruningIntegration(t *testing.T) {
	c := &ChatService{}
	long := strings.Repeat("x", 20000)
	msgs := []ChatMessage{
		{Role: "user", Content: "问题"},
		{Role: "assistant", Content: long},
		{Role: "assistant", Content: "填充1"},
		{Role: "assistant", Content: "填充2"},
		{Role: "assistant", Content: "填充3"},
		{Role: "assistant", Content: "填充4"},
		{Role: "assistant", Content: "填充5"},
		{Role: "assistant", Content: "填充6"},
	}
	// 极小窗口 → 必然超预算
	s := Settings{CompactionEnabled: true, CompactionContextWindow: 1000, CompactionReserveTokens: 100}
	out, ok := c.applyLevelZeroPruning(msgs, s)
	if !ok {
		t.Fatal("超预算应触发修剪")
	}
	if !strings.Contains(out[1].Content, "[... tool result middle pruned ...]") {
		t.Fatal("应含修剪标记")
	}
	if estimateMessages(out) >= estimateMessages(msgs) {
		t.Fatal("修剪后应更小")
	}
}

// TestNeedsLevelOneCompaction 两级决策：修剪达标则不需第 1 级。
func TestNeedsLevelOneCompaction(t *testing.T) {
	s := Settings{CompactionEnabled: true, CompactionContextWindow: 100000, CompactionReserveTokens: 100}
	small := []ChatMessage{{Role: "user", Content: "hi"}}
	if needsLevelOneCompaction(small, s) {
		t.Fatal("预算充足时不应需要第 1 级")
	}
	s2 := Settings{CompactionEnabled: false}
	if needsLevelOneCompaction(small, s2) {
		t.Fatal("关闭压缩时不应需要第 1 级")
	}
	s3 := Settings{CompactionEnabled: true, CompactionContextWindow: 100, CompactionReserveTokens: 10}
	big := []ChatMessage{{Role: "user", Content: strings.Repeat("x", 5000)}}
	if !needsLevelOneCompaction(big, s3) {
		t.Fatal("超预算时应需要第 1 级")
	}
}
