package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// withSpillDir 把应用数据目录指到临时目录，避免测试写进真实用户目录。
func withSpillDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(homeEnv, dir)
	return dir
}

// TestSpillToolOutputUnderLimitUntouched 未超限的输出不应产生任何落盘文件。
func TestSpillToolOutputUnderLimitUntouched(t *testing.T) {
	withSpillDir(t)
	resetToolOutputLimits()

	in := strings.Repeat("a", truncateLimit()-10)
	if got := spillToolOutput(in); got != in {
		t.Fatalf("未超限输出被改动：len %d -> %d", len(in), len(got))
	}
	dir := filepath.Join(os.Getenv(homeEnv), "deepseek-desktop", toolOutputDirName)
	if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
		t.Fatalf("未超限却产生了落盘文件：%v", entries)
	}
}

// TestSpillToolOutputWritesFullPath 超限输出应落盘，且结果里带完整文件路径。
func TestSpillToolOutputWritesFullPath(t *testing.T) {
	withSpillDir(t)
	resetToolOutputLimits()

	in := strings.Repeat("b", truncateLimit()*3)
	out := spillToolOutput(in)

	if len(out) >= len(in) {
		t.Fatalf("结果未被截断：%d >= %d", len(out), len(in))
	}
	if !strings.Contains(out, "输出截断") {
		t.Fatalf("结果缺少截断标记：%q", out[len(out)-60:])
	}
	// 结果格式为「…已存至 <绝对路径>]」，取出路径并去掉收尾括号。
	idx := strings.LastIndex(out, "已存至 ")
	if idx < 0 {
		t.Fatalf("结果缺少落盘路径：%q", out[len(out)-80:])
	}
	path := strings.TrimSuffix(strings.TrimSpace(out[idx+len("已存至 "):]), "]")
	if !filepath.IsAbs(path) {
		t.Fatalf("落盘路径不是绝对路径：%s", path)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取落盘文件失败 %s: %v", path, err)
	}
	if string(got) != in {
		t.Fatalf("落盘内容与原始输出不一致：got %d bytes want %d", len(got), len(in))
	}
}

// TestSpillToolOutputOversizedNotSpilled 超过 spillMaxBytes 的输出只截断、不落盘，
// 避免超大输出把磁盘吃满。
func TestSpillToolOutputOversizedNotSpilled(t *testing.T) {
	withSpillDir(t)
	resetToolOutputLimits()

	in := strings.Repeat("c", spillMaxBytes+1024)
	out := spillToolOutput(in)
	if strings.Contains(out, "已存至 ") {
		t.Fatalf("超大输出不应落盘：%q", out[len(out)-80:])
	}
	if !strings.Contains(out, "输出截断") {
		t.Fatalf("超大输出仍应保留截断标记：%q", out[len(out)-60:])
	}
}

// TestPruneSpillFilesByCount 数量超限时淘汰最旧的文件，保留最新的一批。
func TestPruneSpillFilesByCount(t *testing.T) {
	dir := t.TempDir()
	// 文件名自带时间序（字典序 == 时间序）
	total := spillKeepFiles + 5
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("2026-01-01T00-00-%03d-0000.txt", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := pruneSpillFiles(dir); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != spillKeepFiles {
		t.Fatalf("淘汰后剩 %d 个文件，期望 %d", len(entries), spillKeepFiles)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	wantNewest := fmt.Sprintf("2026-01-01T00-00-%03d-", total-1)
	if !strings.HasPrefix(names[0], wantNewest) {
		t.Fatalf("最旧的文件未被淘汰，最新文件是 %s，期望前缀 %s", names[0], wantNewest)
	}
}

// TestPruneSpillFilesKeepsNonTxt 非 .txt 文件不应被清理逻辑触碰。
func TestPruneSpillFilesKeepsNonTxt(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "important.dat")
	if err := os.WriteFile(keep, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := pruneSpillFiles(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("非 .txt 文件被误删：%v", err)
	}
}

// TestSpillToolOutputFailsSafeWhenDirUnwritable 目录不可用时退化为纯截断。
func TestSpillToolOutputFailsSafeWhenDirUnwritable(t *testing.T) {
	// 指向一个「文件」而不是目录，让 MkdirAll 失败
	tmp := t.TempDir()
	blocker := filepath.Join(tmp, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(homeEnv, blocker)
	resetToolOutputLimits()

	in := strings.Repeat("d", truncateLimit()*2)
	out := spillToolOutput(in)
	if strings.Contains(out, "已存至 ") {
		t.Fatalf("目录不可用时不应落盘：%q", out[len(out)-80:])
	}
	if !strings.Contains(out, "输出截断") {
		t.Fatalf("应退化为纯截断：%q", out[len(out)-60:])
	}
}

// TestSpillToolOutputRespectsLimitChange 上限调小后，同一份输出会触发落盘。
func TestSpillToolOutputRespectsLimitChange(t *testing.T) {
	withSpillDir(t)
	// 把上限压到很小（min clamp 后 limit=4096）
	SetToolOutputLimits(50, 12000)
	defer resetToolOutputLimits()

	in := strings.Repeat("e", 20000)
	out := spillToolOutput(in)
	if !strings.Contains(out, "已存至 ") {
		t.Fatalf("上限调小后应触发落盘：%q", out[len(out)-80:])
	}
}
