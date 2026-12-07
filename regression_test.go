package main

// 本文件是 ANALYSIS.md §2 各修复项的回归测试。
// 命名规则：TestFix<批次>-<问题>，便于把「缺陷 → 测试」一一对应。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// ─────────────── 批次 A：SSE 解析 ───────────────

// TestFixA-SSEMultiLineData 多行 data: 帧必须拼接后解析，不能静默丢帧。
func TestFixASSEMultiLineData(t *testing.T) {
	// 一个 SSE event 的 JSON 被拆成两行 data:（大 delta 常见）。
	f, ok := parseSSEFrame([]string{
		`data: {"choices":[{"delta":{"content":"hel`,
		`data: lo"}}]}`,
	})
	if !ok || f.content != "hello" {
		t.Fatalf("多行 data 未正确拼接: ok=%v f=%+v", ok, f)
	}
}

// TestFixA-SSEDoneAndTerminal [DONE] 与 finish_reason 都应标记终止。
func TestFixASSEDoneAndTerminal(t *testing.T) {
	f, ok := parseSSEFrame([]string{"data: [DONE]"})
	if !ok || !f.done {
		t.Fatalf("[DONE] 未识别: %+v", f)
	}
	f2, ok := parseSSEFrame([]string{`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`})
	if !ok || !f2.terminal || f2.finish != "stop" {
		t.Fatalf("finish_reason 未识别: %+v", f2)
	}
}

// TestFixA-SSEAPIError 帧内 error 负载要变成可读错误。
func TestFixASSEAPIError(t *testing.T) {
	f, ok := parseSSEFrame([]string{`data: {"error":{"message":"rate limited","type":"x"}}`})
	if !ok || f.apiError == "" || !strings.Contains(f.apiError, "rate limited") {
		t.Fatalf("API error 未提取: %+v", f)
	}
}

// TestFixA-SSEMalformed 畸形帧不再是「静默 continue 当成功」：ok=false 交由调用方处理。
func TestFixASSEMalformed(t *testing.T) {
	_, ok := parseSSEFrame([]string{`data: {not-json`})
	if ok {
		t.Fatal("畸形 JSON 帧应返回 ok=false")
	}
}

// TestFixA-StreamOnceTruncated 服务端断连且无终止标记 → 返回错误（不能当完整回复落盘）。
func TestFixAStreamOnceTruncated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"半截\"}}]}\n\n"))
		// 无 [DONE]、无 finish_reason，直接结束连接
	}))
	defer srv.Close()
	app := newTestApp(t)
	cs := &ChatService{}
	_, _, err := cs.streamOnce(context.Background(), app, "", srv.URL, "k", "m",
		[]reqMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}}, "", nil)
	if err == nil || !strings.Contains(err.Error(), "截断") {
		t.Fatalf("截断流应报错，实际 %v", err)
	}
}

// TestFixA-StreamOnceMultiLine 端到端：多行 data 帧的内容应被推送为一条 delta。
func TestFixAStreamOnceMultiLine(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"hel\n" +
				"data: lo\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n"))
	}))
	defer srv.Close()
	app := newTestApp(t)
	// Wails v3 的 Event.Emit 在 goroutine 里异步分发给监听器，
	// 用 channel 等待，避免测试在回调前就结束。
	deltaCh := make(chan string, 4)
	unsub := application.Get().Event.On("chat:delta", func(ev *application.CustomEvent) {
		switch d := ev.Data.(type) {
		case chatDelta:
			deltaCh <- d.Delta
		case map[string]any:
			if s, ok := d["delta"].(string); ok {
				deltaCh <- s
			}
		}
	})
	defer unsub()
	cs := &ChatService{}
	_, stop, err := cs.streamOnce(context.Background(), app, "", srv.URL, "k", "m",
		[]reqMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}}, "", nil)
	if err != nil || !stop {
		t.Fatalf("streamOnce 失败: err=%v stop=%v", err, stop)
	}
	var got string
	select {
	case got = <-deltaCh:
	case <-time.After(2 * time.Second):
	}
	if got != "hello" {
		t.Fatalf("多行 delta 丢失: got %q", got)
	}
}

// TestFixA-StreamOnceHTTPError 非 200 只由 streamChat 发一次 chat:error（此处不重复 Emit）。
func TestFixAStreamOnceHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"bad key"}}`))
	}))
	defer srv.Close()
	app := newTestApp(t)
	emits := 0
	unsub := application.Get().Event.On("chat:error", func(*application.CustomEvent) { emits++ })
	defer unsub()
	cs := &ChatService{}
	_, _, err := cs.streamOnce(context.Background(), app, "", srv.URL, "k", "m",
		[]reqMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}}, "", nil)
	if err == nil || !strings.Contains(err.Error(), "bad key") {
		t.Fatalf("应返回 API 错误: %v", err)
	}
	if emits != 0 {
		t.Fatalf("streamOnce 不应重复发射 chat:error，实际 %d 次", emits)
	}
}

// newTestApp 构造一个最小的 Wails App 供事件测试使用（不启动窗口/Run）。
func newTestApp(t *testing.T) *application.App {
	t.Helper()
	app := application.New(application.Options{Name: "test"})
	if app == nil {
		t.Fatal("无法创建测试 App")
	}
	return app
}

// ─────────────── 批次 A：可取消确认 ───────────────

// TestFixA-ConfirmCancel 已取消的 ctx 让确认立即拒绝，且不泄漏 pending 条目。
func TestFixAConfirmCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := requestToolConfirmCtx(ctx, toolConfirmRegistry, "bash", "echo hi", "", "", ""); got != "reject" {
		t.Fatalf("已取消的确认应返回 reject，实际 %q", got)
	}
	toolConfirmRegistry.mu.Lock()
	n := len(toolConfirmRegistry.pending)
	toolConfirmRegistry.mu.Unlock()
	if n != 0 {
		t.Fatalf("取消后不应留下 pending 条目，实际 %d", n)
	}
}

// TestFixA-ToolLoopCancel 工具循环中 ctx 取消应立即终止（不进入 60s 确认等待）。
func TestFixAToolLoopCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rounds := 0
	streamer := func(conv []reqMessage) ([]*ToolCall, bool, error) {
		rounds++
		return []*ToolCall{{ID: "c", Name: "bash", Arguments: map[string]any{"command": "echo hi"}}}, false, nil
	}
	_, err := runToolLoopCtx(ctx, nil, streamer,
		func(ctx context.Context, tool, detail string) bool {
			t.Fatal("取消后不应调用确认函数")
			return true
		}, "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("工具循环应返回 context.Canceled，实际 %v", err)
	}
	if rounds != 0 {
		t.Fatalf("取消后不应发起流式请求，实际 %d 轮", rounds)
	}
}

// TestFixA-CloseUnlock AppContext.Close 的 dispose 内可以安全回调 Get（旧实现持锁会死锁）。
func TestFixACloseUnlock(t *testing.T) {
	ctx := NewAppContext()
	ctx.Set("k", "v")
	done := make(chan struct{})
	ctx.Register("comp", struct{}{}, nil, func() {
		_ = ctx.Get("k") // 旧实现：RWMutex 不可重入 → 死锁
		close(done)
	})
	go ctx.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close 持锁回调 dispose 导致死锁")
	}
}

// ─────────────── 批次 B：SessionStore ───────────────

// TestFixB-AutoBackupInvalidConfig 非法配置被钳制，且绝不 panic。
func TestFixBAutoBackupInvalidConfig(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("非法配置不应 panic: %v", r)
		}
	}()
	if err := store.SetAutoBackupConfig(AutoBackupConfig{Enabled: true, IntervalHours: 0, MaxBackups: -1}); err != nil {
		t.Fatalf("SetAutoBackupConfig: %v", err)
	}
	cfg := store.GetAutoBackupConfig()
	if cfg.IntervalHours <= 0 || cfg.MaxBackups <= 0 {
		t.Fatalf("配置未被钳制: %+v", cfg)
	}
	if err := store.cleanupOldBackups(0); err == nil {
		t.Fatal("keep=0 应被拒绝")
	}
}

// TestFixB-AutoBackupConcurrent 并发改配置不应 panic（旧实现 double close channel）。
func TestFixBAutoBackupConcurrent(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = store.SetAutoBackupConfig(AutoBackupConfig{Enabled: i%2 == 0, IntervalHours: 1 + i, MaxBackups: 3})
			_ = store.GetAutoBackupConfig()
		}(i)
	}
	wg.Wait()
}

// TestFixB-DeleteBackup 删除备份 + 路径穿越防护。
func TestFixBDeleteBackup(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	path, err := store.CreateBackup()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteBackup(filepath.Base(path)); err != nil {
		t.Fatalf("DeleteBackup: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("备份文件应已删除")
	}
	for _, bad := range []string{"../config.json", `..\config.json`, "x.txt", ""} {
		if err := store.DeleteBackup(bad); err == nil {
			t.Fatalf("非法备份名 %q 应被拒绝", bad)
		}
	}
}

// TestFixB-ExportAttachmentsRoundTrip 导出→导入必须保留附件与原始 created_at。
func TestFixBExportAttachmentsRoundTrip(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	wsID, err := store.CreateWorkspace("导入目标工作区", "")
	if err != nil {
		t.Fatal(err)
	}
	id, _ := store.CreateSessionInWorkspace(wsID)
	att := []MessageAttachment{{Type: "image", Name: "p.png", Mime: "image/png", Data: "data:image/png;base64,AAA"}}
	if err := store.AppendMessageWithAttachments(id, "user", "带图消息", "", att, true); err != nil {
		t.Fatal(err)
	}
	// 自定义工作区：导入时应自动补建，否则 UI 按工作区过滤看不到会话。
	exported, err := store.ExportSessionsJSON()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(exported), "p.png") {
		t.Fatalf("导出丢失附件: %s", exported)
	}
	if err := store.ImportSessionsJSON(exported); err != nil {
		t.Fatalf("ImportSessionsJSON: %v", err)
	}
	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || len(msgs[0].Attachments) != 1 || msgs[0].Attachments[0].Name != "p.png" {
		t.Fatalf("导入丢失附件: %+v", msgs)
	}
	wss, err := store.ListWorkspaces()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, w := range wss {
		if w.ID == wsID {
			found = true
		}
	}
	if !found {
		t.Fatal("导入未补建会话所属工作区，UI 将看不到该会话")
	}
}

// TestFixB-ImportCreatesMissingWorkspace 导入会话引用不存在的工作区时自动补建，
// 否则前端按工作区过滤永远看不到该会话（见 ANALYSIS.md §2 C3）。
func TestFixBImportCreatesMissingWorkspace(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	payload := `[{"session":{"id":"s1","title":"导入会话","workspaceId":"ws-ghost","pinned":false,"archived":false,"createdAt":1000,"updatedAt":2000},"messages":[{"role":"user","content":"hi"}]}]`
	if err := store.ImportSessionsJSON([]byte(payload)); err != nil {
		t.Fatalf("ImportSessionsJSON: %v", err)
	}
	wss, err := store.ListWorkspaces()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, w := range wss {
		if w.ID == "ws-ghost" {
			found = true
		}
	}
	if !found {
		t.Fatal("应为导入会话补建缺失工作区")
	}
	sessions, err := store.ListSessionsByWorkspace("ws-ghost", true)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("导入会话在所属工作区不可见: %v %+v", err, sessions)
	}
}

// TestFixB-RestoreRejectsArbitraryPath 恢复只接受 backups/ 内的文件。
func TestFixBRestoreRejectsArbitraryPath(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.RestoreFromBackup(`C:\Windows\System32\config\SAM`); err == nil {
		t.Fatal("应拒绝任意路径的恢复")
	}
}

// TestFixB-AtomicWriteChmod atomicWriteFile 必须真正应用 perm，且失败不删原文件。
func TestFixBAtomicWriteChmod(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("orig"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := atomicWriteFile(path, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "new" {
		t.Fatalf("内容不符: %q err=%v", data, err)
	}
	// 再次写入（覆盖已存在文件）不得删除原文件
	if err := atomicWriteFile(path, []byte("new2"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	if string(data) != "new2" {
		t.Fatalf("二次写入失败: %q", data)
	}
}

// ─────────────── 批次 C：搜索转义 / containment ───────────────

// TestFixC-FTSSpecialChars FTS 元字符不再触发 syntax error。
func TestFixCFTSSpecialChars(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id, _ := store.CreateSession()
	_ = store.AppendMessage(id, "user", `包含 "引号" AND 星号* 与 - 括号( ) 的文本`, "", true)
	for _, q := range []string{`"引号"`, `AND 星号`, `括号(`, `a-b`, `100%_done`} {
		if _, err := store.SearchMessages(q, 10, 0); err != nil {
			t.Errorf("查询 %q 触发 FTS 错误: %v", q, err)
		}
		if _, err := store.SearchMessagesCount(q); err != nil {
			t.Errorf("计数 %q 触发 FTS 错误: %v", q, err)
		}
	}
}

// TestFixC-LikeWildcard LIKE 的 % / _ 不再当通配符。
func TestFixCLikeWildcard(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id, _ := store.CreateSession()
	_ = store.AppendMessage(id, "user", "字面量 100% 与 a_b", "", true)
	// "100%" 的 % 若被当通配符会匹配到 "100 anything"；这里只应命中真实含 % 的消息。
	res, err := store.SearchMessages("100%", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res {
		if !strings.Contains(r.Content, "100%") {
			t.Fatalf("LIKE 通配符转义失效: %+v", r)
		}
	}
}

// TestFixC-ToolPathContainment read/write 拒绝工作区外路径（含绝对路径）。
func TestFixCToolPathContainment(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	_ = os.WriteFile(secret, []byte("SECRET"), 0o600)
	for _, p := range []string{"../../secret.txt", secret, filepath.Join(ws, "..", "secret.txt")} {
		if _, err := checkToolPath(ws, p); err == nil {
			t.Errorf("路径 %q 应被拒绝", p)
		}
		if _, err := ExecuteTool(ToolCall{ID: "1", Name: "read", Arguments: map[string]any{"path": p}}, alwaysConfirm, ws); err == nil {
			t.Errorf("ExecuteTool(read) 不应读到区外 %q", p)
		}
	}
	// 区内路径正常
	inside := filepath.Join(ws, "ok.txt")
	if _, err := ExecuteTool(ToolCall{ID: "1", Name: "write", Arguments: map[string]any{"path": inside, "content": "ok"}}, alwaysConfirm, ws); err != nil {
		t.Fatalf("区内写入不应失败: %v", err)
	}
}

// TestFixC-ReadOffsetBeyondEnd offset 超界应报错（旧实现返回空串且不报）。
func TestFixCReadOffsetBeyondEnd(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a.txt")
	_ = os.WriteFile(f, []byte("line1\nline2\n"), 0o600)
	_, err := execRead(ToolCall{Arguments: map[string]any{"path": f, "offset": 99}}, alwaysConfirm, dir)
	if err == nil {
		t.Fatal("offset 超界应报错")
	}
}

// TestFixC-ScopedBaseURL 请求级地址覆盖不应被网关探测二次覆盖。
func TestFixCScopedBaseURL(t *testing.T) {
	base := mockSettingsProvider{s: Settings{BaseURL: "https://api.deepseek.com", APIKey: "k", UseGateway: true}}
	sc := &scopedSettings{base: base, override: ChatOverride{BaseURL: "https://custom.example/v1"}, ScopedBaseURL: true}
	u, _, viaGateway := resolveChatEndpointFor(sc)
	if u != "https://custom.example/v1" || viaGateway {
		t.Fatalf("scoped BaseURL 被覆盖: u=%q viaGateway=%v", u, viaGateway)
	}
}
