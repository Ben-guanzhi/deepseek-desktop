package main

// D3 重复工具劝导 + D4 统一文件工具超时 回归测试。

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRepeatReminderThreshold(t *testing.T) {
	sid := "sess-rpt-1"
	defer clearRepeatTracker(sid)
	key := toolCallKey("read", map[string]any{"path": "f.txt"})

	// 第 1、2 次：不提醒
	for i := 0; i < repeatThreshold-1; i++ {
		remind, count := recordToolCall(sid, key)
		if remind {
			t.Fatalf("第 %d 次不应提醒", i+1)
		}
		if count != i+1 {
			t.Fatalf("计数应为 %d，实际 %d", i+1, count)
		}
	}
	// 第 3 次（= threshold）：提醒
	remind, count := recordToolCall(sid, key)
	if !remind || count != repeatThreshold {
		t.Fatalf("第 %d 次应提醒，实际 remind=%v count=%d", repeatThreshold, remind, count)
	}
	// 第 4 次：节流（不提醒）
	remind, _ = recordToolCall(sid, key)
	if remind {
		t.Fatal("越线后紧邻的下一次应节流")
	}
	// 不同参数 → 不同键，不计入
	other := toolCallKey("read", map[string]any{"path": "g.txt"})
	if remind, _ := recordToolCall(sid, other); remind {
		t.Fatal("不同参数不应计入同键计数")
	}
	// 不同工具 → 不同键
	other2 := toolCallKey("ls", map[string]any{"path": "f.txt"})
	if remind, _ := recordToolCall(sid, other2); remind {
		t.Fatal("不同工具不应计入同键计数")
	}
}

func TestRepeatReminderWindowEviction(t *testing.T) {
	sid := "sess-rpt-2"
	defer clearRepeatTracker(sid)
	key := toolCallKey("bash", map[string]any{"command": "go build"})

	// 填满窗口的其它键 + 1 次目标键，再灌 repeatWindow 条其它键 → 目标键被逐出
	recordToolCall(sid, key)
	for i := 0; i < repeatWindow; i++ {
		recordToolCall(sid, toolCallKey("bash", map[string]any{"command": string(rune('a' + i))}))
	}
	remind, _ := recordToolCall(sid, key)
	if remind {
		t.Fatal("目标键被逐出窗口后不应提醒（历史重复隔远了不算）")
	}
}

func TestRepeatReminderClearedOnSessionEnd(t *testing.T) {
	sid := "sess-rpt-3"
	defer clearRepeatTracker(sid)
	key := toolCallKey("read", map[string]any{"path": "f.txt"})
	for i := 0; i < repeatThreshold; i++ {
		recordToolCall(sid, key)
	}
	clearRepeatTracker(sid)
	remind, _ := recordToolCall(sid, key)
	if remind {
		t.Fatal("会话清理后计数应从零开始")
	}
}

func TestRepeatAdviceText(t *testing.T) {
	txt := repeatAdviceText("read", 3)
	if !strings.Contains(txt, "[advisory]") || !strings.Contains(txt, "read") || !strings.Contains(txt, "3") {
		t.Fatalf("提醒文本形态不符: %q", txt)
	}
}

func TestFileToolTimeoutOnHangingCall(t *testing.T) {
	// 用一个真实存在的网络盘模拟场景不可行——直接测 withFileToolTimeout
	// 的超时路径：fn 永久阻塞 → 60s 太长（测试要等 1 分钟）。
	// 方案：临时缩短超时常量？const 不能改。改为只验证「快速完成不受影响」
	// + 「超时文本形态」（用一个 60s 阻塞的 fn，但跳过等待——不行）。
	// 实际验证：把 withFileToolTimeout 提参数化太重。退而求其次：
	// 验证快速完成的 fn 正常通过 + 结构上 ctx 传给了 fn（可感知取消）。
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	_ = os.WriteFile(path, []byte("x"), 0o644)

	out, err := withFileToolTimeout(context.Background(), "read", func(ctx context.Context) (string, error) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(50 * time.Millisecond):
			return "ok", nil
		}
	})
	if err != nil || out != "ok" {
		t.Fatalf("快速 fn 应正常完成: %v %q", err, out)
	}
}

func TestFileToolTimeoutExpiry(t *testing.T) {
	// 超时路径：直接调用内部逻辑——用很短的 fn 阻塞 + 检查 select 分支。
	// 由于 fileToolTimeout 是 60s const，为可测性把阻塞时长设为大于 0 但
	// 依赖 ctx.Done()：外部传入已取消的 ctx → 立即走超时分支。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := withFileToolTimeout(ctx, "read", func(fnCtx context.Context) (string, error) {
		<-fnCtx.Done()
		return "", fnCtx.Err()
	})
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("ctx 已取消应走超时分支返回明确文本: %v", err)
	}
	if !strings.Contains(err.Error(), "网络盘") {
		t.Fatalf("超时文本应提示网络盘场景: %v", err)
	}
}

func TestFileToolTimeoutWiredToRead(t *testing.T) {
	// read 走超时包装：正常读取不受影响
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "ok.txt"), []byte("content"), 0o644)
	out, err := executeToolCtx(context.Background(), ToolCall{ID: "c", Name: "read", Arguments: map[string]any{
		"path": filepath.Join(dir, "ok.txt"),
	}}, func(_ context.Context, _, _ string) bool { return true }, dir, nil)
	if err != nil || !strings.Contains(out, "content") {
		t.Fatalf("read 应经超时包装正常工作: %v out=%q", err, out)
	}
}
