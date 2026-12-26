package main

// P1-1 回归测试：每文件 mutation queue + 同轮工具并行。
//
// 验收对应 ROADMAP.md「阶段 P1 · P1-1」：
//   ① 同一轮两个 edit 打同一文件，结果等于两次顺序编辑（不丢改动）
//   ② 不同文件并行执行（总耗时 ≈ max 而非 sum）
//   ③ 符号链接别名命中同一队列
//   ④ 队列在 panic 时释放（defer 保证，不死锁、不泄漏）

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ─────────────── 队列本身 ───────────────

// TestSameFileSerialized ① 同一文件的 read-modify-write 必须串行，否则丢更新。
func TestSameFileSerialized(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	path := filepath.Join(dir, "counter.txt")
	if err := os.WriteFile(path, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}

	const writers = 8
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := mutationQueues.withFileMutationQueue(path, func() error {
				// 故意在读写之间留出时间窗：不加队列时这里必定丢更新
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				time.Sleep(2 * time.Millisecond)
				return os.WriteFile(path, append(data, []byte(fmt.Sprintf("%d", i))...), 0o600)
			})
			if err != nil {
				t.Errorf("writer %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	final, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(final) != writers {
		t.Fatalf("并发写应无丢失：期望 %d 字节，实际 %d（%q）", writers, len(final), final)
	}
	// 且每次写入恰好一次
	seen := map[byte]int{}
	for _, b := range final {
		seen[b]++
	}
	for i := 0; i < writers; i++ {
		if seen[byte('0'+i)] != 1 {
			t.Fatalf("写入 %d 出现 %d 次（应恰好 1 次）: %q", i, seen[byte('0'+i)], final)
		}
	}
	if n := mutationQueues.pendingQueueCount(); n != 0 {
		t.Fatalf("队列条目应在引用归零后回收，实际残留 %d", n)
	}
}

// TestDifferentFilesParallel ② 不同文件的窗口互不阻塞（总耗时 ≈ max）。
func TestDifferentFilesParallel(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	const files = 3
	const work = 200 * time.Millisecond

	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < files; i++ {
		p := filepath.Join(dir, fmt.Sprintf("f%d.txt", i))
		wg.Add(1)
		go func(p string) {
			defer wg.Done()
			_ = mutationQueues.withFileMutationQueue(p, func() error {
				time.Sleep(work)
				return os.WriteFile(p, []byte("x"), 0o600)
			})
		}(p)
	}
	wg.Wait()
	elapsed := time.Since(start)

	// 串行需要 ~600ms；并行应接近 200ms。留 120ms 余量吸收 CI/满载抖动
	// （仍然远小于串行的 600ms，断言依然有区分度）。
	if elapsed >= time.Duration(files)*work-120*time.Millisecond {
		t.Fatalf("不同文件应并行：耗时 %v（串行约 %v）", elapsed, time.Duration(files)*work)
	}
}

// TestSymlinkAliasSameQueue ③ 符号链接别名必须命中同一队列。
// Windows 创建符号链接需要开发者模式/管理员，失败则跳过（不是代码缺陷）。
func TestSymlinkAliasSameQueue(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	real := filepath.Join(dir, "real.txt")
	if err := os.WriteFile(real, []byte("base"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "alias.txt")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("环境不支持符号链接（Windows 需开发者模式）: %v", err)
	}

	k1 := canonicalQueueKey(real)
	k2 := canonicalQueueKey(link)
	if k1 != k2 {
		t.Fatalf("符号链接别名应共享队列键:\n real=%q\n link=%q", k1, k2)
	}

	// 并发经两个路径名写同一文件，仍应串行（无丢更新）
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		p := real
		if i%2 == 1 {
			p = link
		}
		wg.Add(1)
		go func(p string) {
			defer wg.Done()
			_ = mutationQueues.withFileMutationQueue(p, func() error {
				data, _ := os.ReadFile(p)
				time.Sleep(2 * time.Millisecond)
				return os.WriteFile(p, append(data, 'z'), 0o600)
			})
		}(p)
	}
	wg.Wait()
	data, _ := os.ReadFile(real)
	if len(data) != len("base")+4 {
		t.Fatalf("经符号链接的并发写应串行：期望 %d 字节，实际 %d", len("base")+4, len(data))
	}
}

// TestNewFileQueueKeyUsesParentRealpath 新文件（无 realpath）应走父目录 realpath。
func TestNewFileQueueKeyUsesParentRealpath(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(dir, "linkdir")
	if err := os.Symlink(sub, linkDir); err != nil {
		t.Skipf("环境不支持目录符号链接: %v", err)
	}
	k1 := canonicalQueueKey(filepath.Join(sub, "new.txt"))
	k2 := canonicalQueueKey(filepath.Join(linkDir, "new.txt"))
	if k1 != k2 {
		t.Fatalf("新文件应通过父目录 realpath 归一:\n %q\n %q", k1, k2)
	}
}

// TestQueueReleasedOnPanic ④ fn panic 后闸门必须释放，否则该文件永久死锁。
func TestQueueReleasedOnPanic(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	path := filepath.Join(dir, "p.txt")

	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("应捕获 panic")
			}
		}()
		_ = mutationQueues.withFileMutationQueue(path, func() error {
			panic("boom")
		})
	}()

	// 再次进入同一文件：若未释放会永久阻塞
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = mutationQueues.withFileMutationQueue(path, func() error { return nil })
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("panic 后队列未释放（死锁）")
	}
	if n := mutationQueues.pendingQueueCount(); n != 0 {
		t.Fatalf("panic 后队列条目应回收，实际残留 %d", n)
	}
}

// TestEmptyPathRunsInline 空路径不进队列（无路径语义的工具）。
func TestEmptyPathRunsInline(t *testing.T) {
	mutationQueues.reset()
	ran := false
	if err := mutationQueues.withFileMutationQueue("", func() error { ran = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("空路径应直接执行")
	}
	if n := mutationQueues.pendingQueueCount(); n != 0 {
		t.Fatalf("空路径不应创建队列条目，实际 %d", n)
	}
}

// ─────────────── 工具层集成 ───────────────

// TestConcurrentEditsSameFileWin ①（集成）并行两个 edit 打同一文件：都成功且不丢改动。
func TestConcurrentEditsSameFileWin(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	path := filepath.Join(dir, "code.txt")
	if err := os.WriteFile(path, []byte("line1\nline2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = execEdit(ToolCall{Arguments: map[string]any{
			"path":  path,
			"edits": []any{map[string]any{"oldText": "line1", "newText": "LINE1"}},
		}}, alwaysConfirm, dir)
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = execEdit(ToolCall{Arguments: map[string]any{
			"path":  path,
			"edits": []any{map[string]any{"oldText": "line2", "newText": "LINE2"}},
		}}, alwaysConfirm, dir)
	}()
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("edit %d 失败: %v", i, err)
		}
	}
	final, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(final)
	if got != "LINE1\nLINE2\n" {
		t.Fatalf("两处并行编辑都应生效，实际 %q", got)
	}
}

// TestConcurrentWriteFileCompatNoLostUpdate write_file 的 old_string 读改写必须整体入队。
func TestConcurrentWriteFileCompatNoLostUpdate(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	path := filepath.Join(dir, "doc.md")
	if err := os.WriteFile(path, []byte("A B"), 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = execWriteFileCompat(ToolCall{Arguments: map[string]any{
			"path": path, "old_string": "A", "new_string": "AA",
		}}, alwaysConfirm, dir)
	}()
	go func() {
		defer wg.Done()
		_, _ = execWriteFileCompat(ToolCall{Arguments: map[string]any{
			"path": path, "old_string": "B", "new_string": "BB",
		}}, alwaysConfirm, dir)
	}()
	wg.Wait()
	final, _ := os.ReadFile(path)
	if string(final) != "AA BB" {
		t.Fatalf("两次替换都应保留，实际 %q", final)
	}
}

// ─────────────── 同轮并行执行 ───────────────

// TestToolBatchParallel ②（集成）同一轮 3 个慢命令应并行，结果仍按调用顺序回填。
//
// 时序断言策略：先测**单次**命令的耗时作为基准，再断言 3 个并行的总耗时
// 显著小于 3 倍基准（而非硬编码 2.5s）——硬编码阈值在满载 CI 上会间歇性失败。
func TestToolBatchParallel(t *testing.T) {
	mutationQueues.reset()
	slow := "ping -n 2 127.0.0.1 >nul"
	if !isWindows() {
		slow = "sleep 1"
	}
	calls := make([]*ToolCall, 3)
	for i := 0; i < 3; i++ {
		calls[i] = &ToolCall{
			ID:        fmt.Sprintf("c%d", i),
			Name:      "bash",
			Arguments: map[string]any{"command": slow},
		}
	}

	var events []ToolEvent
	var mu sync.Mutex
	seq := 0
	start := time.Now()
	results, err := executeToolBatch(context.Background(), "", nil, nil, nil, nil, nil, nil, nil, nil, nil, calls,
		func(_ context.Context, _, _ string) bool { return true }, "",
		func(ev ToolEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}, &seq, nil, nil)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("executeToolBatch: %v", err)
	}

	// 顺序保证：结果按输入顺序
	for i, r := range results {
		if r.callID != fmt.Sprintf("c%d", i) {
			t.Fatalf("结果顺序错乱: idx=%d callID=%s", i, r.callID)
		}
	}
	// 并行保证：紧邻并行批次各测一次「串行执行 3 个相同命令」作为基准，取较小值。
	// 旧实现用**事后**单命令基准对比**事前**并行耗时，两次测量之间若机器负载突增
	//（其他编译任务、Windows 杀软扫描 cmd.exe）会让基准偏小而并行耗时被放大，产生
	// 10s+ 的假阳性失败（全量测试曾实测 11.07s vs 基准 1.07s，而单跑仅 2.16s）。
	// 成对测量把两者的时间窗口拉到相邻，取最小值进一步容忍单次调度抖动；
	// 真串行退化（3 个命令排队执行）时并行耗时 ≈ 串行基准，仍会被可靠捕获。
	serialBefore := timeSerialBatch(slow, 3, t)
	serialAfter := timeSerialBatch(slow, 3, t)
	serial := serialBefore
	if serialAfter > 0 && (serial == 0 || serialAfter < serial) {
		serial = serialAfter
	}
	if serial > 0 && elapsed*5 > serial*4 {
		t.Fatalf("同轮工具应并行执行：耗时 %v（串行 3 命令基准 %v）", elapsed, serial)
	}

	// 事件：3 个 start 先发（顺序稳定），3 个 end（乱序但齐全）
	mu.Lock()
	defer mu.Unlock()
	starts, ends := 0, 0
	for _, ev := range events {
		switch ev.Kind {
		case "start":
			starts++
		case "end":
			ends++
		}
	}
	if starts != 3 || ends != 3 {
		t.Fatalf("start/end 应各 3 次，实际 start=%d end=%d", starts, ends)
	}
	// start 的 seq 必须单调递增且等于 1..3
	expected := 1
	for _, ev := range events {
		if ev.Kind != "start" {
			continue
		}
		if ev.Seq != expected {
			t.Fatalf("start seq 应递增: 期望 %d 实际 %d", expected, ev.Seq)
		}
		expected++
	}
}

// timeSerialBatch 串行执行 n 次相同命令，测量真实串行基线（自校准时序断言用）。
// 失败或基线过慢（>15s，说明环境异常）时返回 0，调用方据此跳过时序断言、只保序性断言。
func timeSerialBatch(command string, n int, t *testing.T) time.Duration {
	t.Helper()
	start := time.Now()
	for i := 0; i < n; i++ {
		call := ToolCall{ID: fmt.Sprintf("bench%d", i), Name: "bash", Arguments: map[string]any{"command": command}}
		if _, err := execBash(call, alwaysConfirm, ""); err != nil {
			t.Logf("串行基准命令失败，跳过时序断言: %v", err)
			return 0
		}
	}
	d := time.Since(start)
	if d > 15*time.Second {
		return 0 // 环境过慢：时序断言不可靠
	}
	return d
}

// TestToolBatchSingleCallInline 单个调用走内联路径（不开 goroutine），行为不变。
func TestToolBatchSingleCallInline(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	path := filepath.Join(dir, "one.txt")
	calls := []*ToolCall{{
		ID: "only", Name: "write",
		Arguments: map[string]any{"path": path, "content": "hello"},
	}}
	seq := 0
	results, err := executeToolBatch(context.Background(), "", nil, nil, nil, nil, nil, nil, nil, nil, nil, calls,
		func(_ context.Context, _, _ string) bool { return true }, dir, func(ToolEvent) {}, &seq, nil, nil)
	if err != nil {
		t.Fatalf("executeToolBatch: %v", err)
	}
	if len(results) != 1 || results[0].callID != "only" {
		t.Fatalf("结果不符: %+v", results)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "hello" {
		t.Fatalf("文件内容不符: %q err=%v", data, err)
	}
}

// TestToolBatchRespectsContextCancel 批次启动前 ctx 已取消 → 不执行任何工具。
func TestToolBatchRespectsContextCancel(t *testing.T) {
	mutationQueues.reset()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	seq := 0
	results, err := executeToolBatch(ctx, "", nil, nil, nil, nil, nil, nil, nil, nil, nil, []*ToolCall{{ID: "c", Name: "bash", Arguments: map[string]any{"command": "echo hi"}}},
		func(_ context.Context, _, _ string) bool { return true }, "", func(ToolEvent) {}, &seq, nil, nil)
	if err == nil {
		t.Fatalf("已取消时应返回错误，实际 results=%+v", results)
	}
	if len(results) != 0 {
		t.Fatalf("取消后不应产生结果: %+v", results)
	}
}

// TestCanonicalQueueKeyCaseInsensitiveOnWindows Windows 大小写变体应共享队列。
func TestCanonicalQueueKeyCaseInsensitiveOnWindows(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	p := filepath.Join(dir, "Mixed.txt")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	k1 := canonicalQueueKey(p)
	k2 := canonicalQueueKey(strings.ToUpper(p))
	if isWindows() {
		if k1 != k2 {
			t.Fatalf("Windows 上大小写变体应共享队列键: %q vs %q", k1, k2)
		}
	} else if k1 == k2 {
		t.Fatalf("非 Windows 上大小写敏感，键不应相同: %q", k1)
	}
}
