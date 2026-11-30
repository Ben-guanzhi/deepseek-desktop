package main

// 性能画像：给热路径加 benchmark。
//
// 这些函数都在**每轮请求**或**每次工具调用**的路径上：
//   - estimateTokens / entriesTokenEstimate：每轮构建上下文时逐条估算
//   - findCutPoint / serializeConversation / buildCompactionPrompt：压缩路径
//   - computeDiff：每次写/编辑工具调用
//   - ftsQuery / globMatchPattern：搜索与权限判定
//   - activeBranch：每次读会话都要遍历树
//
// 用 `go test -bench=. -benchmem -cpuprofile=cpu.out -memprofile=mem.out` 采集。

import (
	"fmt"
	"strings"
	"testing"
)

func benchText(chars int) string {
	// 混合 ASCII 与中文，贴近真实对话（中文按 1.5 字符/token 估算）
	if chars%3 == 0 {
		return strings.Repeat("分布式系统的一致性模型与工程实践 ", chars/40)
	}
	return strings.Repeat("the quick brown fox jumps over the lazy dog ", chars/42)
}

func BenchmarkEstimateTokens(b *testing.B) {
	s := benchText(2000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		estimateTokens(s)
	}
}

func BenchmarkEntriesTokenEstimate(b *testing.B) {
	entries := make([]StoredEntry, 200)
	for i := range entries {
		entries[i] = StoredEntry{Role: "user", Content: benchText(300)}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		entriesTokenEstimate(entries)
	}
}

func BenchmarkFindCutPoint(b *testing.B) {
	msgs := make([]ChatMessage, 400)
	for i := range msgs {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs[i] = ChatMessage{Role: role, Content: benchText(200)}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		findCutPoint(msgs, 2000)
	}
}

func BenchmarkSerializeConversation(b *testing.B) {
	msgs := make([]ChatMessage, 200)
	for i := range msgs {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs[i] = ChatMessage{Role: role, Content: benchText(300)}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		serializeConversation(msgs)
	}
}

func BenchmarkBuildCompactionPrompt(b *testing.B) {
	prev := strings.Repeat("summary line ", 200)
	conv := strings.Repeat("conversation line ", 2000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buildCompactionPrompt(prev, conv)
	}
}

func BenchmarkComputeDiff(b *testing.B) {
	oldText := strings.Repeat("line of code\n", 5000)
	// 10% 行改动，模拟真实编辑
	lines := strings.Split(oldText, "\n")
	for i := 0; i < len(lines); i += 10 {
		lines[i] = lines[i] + " // modified"
	}
	newText := strings.Join(lines, "\n")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		computeDiff(oldText, newText)
	}
}

func BenchmarkFTSQuery(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ftsQuery("分布式 一致性")
	}
}

func BenchmarkGlobMatchPattern(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		globMatchPattern("src/**/*.go", "src/internal/update/updater.go")
	}
}

func BenchmarkPricingMatchRule(b *testing.B) {
	t := PricingTable{Rules: []PriceRule{
		{Match: "deepseek-*", InputPerMTok: 0.2, OutputPerMTok: 0.8, Currency: "CNY"},
		{Match: "*", InputPerMTok: 0.1, OutputPerMTok: 0.5, Currency: "CNY"},
	}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		t.matchRule("deepseek-chat")
	}
}

// BenchmarkActiveBranchTraversal 模拟长会话（树遍历的最坏情况：线性链）。
//
// 规模固定为 2000 条：5000 条时每次调用分配 ~5.4 MB，配合默认 benchtime
// 会让 benchmark 自身产生数 GB 的分配压力（实测触发过 OOM），
// 反而测不准。用 `-benchtime=200x` 固定迭代次数更稳。
func BenchmarkActiveBranchTraversal(b *testing.B) {
	entries := make([]StoredEntry, 2000)
	parent := ""
	for i := range entries {
		uid := fmt.Sprintf("uid-%d", i)
		entries[i] = StoredEntry{UID: uid, ParentID: parent, EntryType: EntryMessage, Role: "user", Content: "x"}
		parent = uid
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		activeBranch(entries, "")
	}
}
