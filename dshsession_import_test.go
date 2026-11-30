package main

// S 组 DSH 会话导入测试：
//  1. 合成 v4 zstd 会话（全部事件类型）→ 解析/导入/时间保真
//  2. 真实样本（本机 ~/.dsh/sessions 存在时）→ 解析烟测
//  3. 空会话/坏行容错

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// writeSyntheticDshSession 生成一个合成 v4 会话（多帧 zstd，覆盖核心事件类型）。
func writeSyntheticDshSession(t *testing.T, dir, sessionID string) string {
	t.Helper()
	sessDir := filepath.Join(dir, "workspace-slug", "session-"+sessionID)
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	line := func(v any) {
		b, _ := json.Marshal(v)
		buf.Write(b)
		buf.WriteByte('\n')
	}
	line(map[string]any{"type": "session", "version": 4, "id": "session-" + sessionID, "createdAt": int64(1700000000000), "cwd": "C:/tmp", "agentPreset": "standard"})
	line(map[string]any{"type": "model/selection", "seq": 1, "time": int64(1700000000001), "data": map[string]any{"model": "test-model"}})
	line(map[string]any{"type": "system/message", "seq": 2, "time": int64(1700000000002), "data": map[string]any{"message": map[string]any{"role": "system", "content": []any{map[string]any{"type": "text", "text": "DSH system prompt"}}}}})
	line(map[string]any{"type": "user/message", "seq": 3, "time": int64(1700000000003), "data": map[string]any{
		"content": []any{map[string]any{"type": "text", "text": "帮我分析这个项目"}},
	}})
	line(map[string]any{"type": "assistant/message", "seq": 4, "time": int64(1700000000004), "data": map[string]any{
		"turn": 1, "step": 1,
		"message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "reasoning", "text": "思考过程"},
			map[string]any{"type": "text", "text": "好的，我先读一下文件"},
			map[string]any{"type": "tool-call", "id": "c1", "name": "read", "arguments": `{"path":"a.txt"}`},
		}},
	}})
	line(map[string]any{"type": "tool/call", "seq": 5, "time": int64(1700000000005), "data": map[string]any{
		"callId": "c1", "name": "read", "arguments": `{"path":"a.txt"}`,
	}})
	line(map[string]any{"type": "tool/result", "seq": 6, "time": int64(1700000000006), "data": map[string]any{
		"message": map[string]any{"role": "tool", "toolCallId": "c1", "content": []any{
			map[string]any{"type": "text", "text": "文件内容..."},
		}},
	}})
	line(map[string]any{"type": "assistant/message", "seq": 7, "time": int64(1700000000007), "data": map[string]any{
		"turn": 1, "step": 2,
		"message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": "分析完成"},
		}},
	}})
	line(map[string]any{"type": "developer/message", "seq": 8, "time": int64(1700000000008), "data": map[string]any{
		"message": map[string]any{"role": "developer", "content": []any{map[string]any{"type": "tool-addition", "toolName": "x"}}},
	}})
	line(map[string]any{"type": "session/title", "seq": 9, "time": int64(1700000000009), "data": map[string]any{"title": "合成会话标题", "messageSeqs": []any{3}}})

	// 多帧 zstd：按行分 3 帧压缩（真实样本是每批一帧）
	zenc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer zenc.Close()
	lines := bytes.Split(buf.Bytes(), []byte("\n"))
	out := new(bytes.Buffer)
	chunk := new(bytes.Buffer)
	for i, l := range lines {
		chunk.Write(l)
		chunk.WriteByte('\n')
		if (i+1)%4 == 0 || i == len(lines)-1 {
			out.Write(zenc.EncodeAll(chunk.Bytes(), nil))
			chunk.Reset()
		}
	}
	target := filepath.Join(sessDir, "session.v4.jsonl.zstd")
	if err := os.WriteFile(target, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return target
}

func TestDshImportSynthetic(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	scanRoot := t.TempDir()
	// discoverDshSessions 的扫描锚是 <root>/sessions——测试构造同款布局
	scanHome := filepath.Join(scanRoot, "home")
	target := writeSyntheticDshSession(t, filepath.Join(scanHome, "sessions"), "11111111-2222-3333-4444-555555555555")

	// 扫描
	cands, err := discoverDshSessions(scanHome)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(cands) != 1 {
		t.Fatalf("应发现 1 个会话，实际 %d", len(cands))
	}

	// 预览
	preview := previewDshSession(cands[0])
	if preview.Error != "" {
		t.Fatalf("预览不应报错: %s", preview.Error)
	}
	if preview.Title != "合成会话标题" {
		t.Fatalf("标题应取 session/title，实际 %q", preview.Title)
	}
	if preview.Model != "test-model" {
		t.Fatalf("模型应记录: %q", preview.Model)
	}
	// 消息序列：user + assistant(分析) + assistant(工具调用摘要) + user(工具结果) + assistant(完成)
	if preview.MessageCount != 5 {
		t.Fatalf("应有 5 条消息（工具调用对折叠），实际 %d", preview.MessageCount)
	}

	// 导入
	newID, err := importDshSession(store, cands[0])
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	msgs, _ := store.GetMessages(newID)
	if len(msgs) != 5 {
		t.Fatalf("导入后应有 5 条消息，实际 %d", len(msgs))
	}
	if msgs[0].Role != "user" || msgs[0].Content != "帮我分析这个项目" {
		t.Fatalf("首条 user 消息不符: %+v", msgs[0])
	}
	if msgs[1].Role != "assistant" || msgs[1].Reasoning != "思考过程" {
		t.Fatalf("assistant reasoning 应保留: %+v", msgs[1])
	}
	if !strings.Contains(msgs[2].Content, "[工具调用] read(path=a.txt)") {
		t.Fatalf("工具调用摘要形态不符: %q", msgs[2].Content)
	}
	if !strings.HasPrefix(msgs[3].Content, "[工具结果] 文件内容") {
		t.Fatalf("工具结果形态不符: %q", msgs[3].Content)
	}

	// 时间保真
	ses, _ := store.GetSession(newID)
	if ses == nil || ses.CreatedAt != int64(1700000000000) {
		t.Fatalf("会话 createdAt 应保真: %+v", ses)
	}

	// 绑定层：Discover + Execute（Discover 传显式 home——isolatedHome 已重置 ~/.dsh）
	previews, err := store.DshImportDiscover(scanHome)
	if err != nil || len(previews) != 1 {
		t.Fatalf("DshImportDiscover: %v len=%d", err, len(previews))
	}
	res := store.DshImportExecute([]string{target})
	if res.Imported != 1 {
		t.Fatalf("DshImportExecute 应导入 1: %+v", res)
	}
}

func TestDshImportEmptyAndBadLines(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 空会话（只有头）
	scanHome2 := filepath.Join(t.TempDir(), "home")
	emptyDir := filepath.Join(scanHome2, "sessions", "ws", "session-aaaa")
	_ = os.MkdirAll(emptyDir, 0o755)
	var zbuf bytes.Buffer
	zenc, _ := zstd.NewWriter(nil)
	defer zenc.Close()
	hdr, _ := json.Marshal(map[string]any{"type": "session", "version": 4, "id": "session-aaaa", "createdAt": 1})
	zbuf.Write(zenc.EncodeAll(hdr, nil))
	_ = os.WriteFile(filepath.Join(emptyDir, "session.v4.jsonl.zstd"), zbuf.Bytes(), 0o644)

	cands, _ := discoverDshSessions(scanHome2)
	if len(cands) != 1 {
		t.Fatalf("应发现 1 个空会话: %d", len(cands))
	}
	preview := previewDshSession(cands[0])
	if preview.Error == "" || !strings.Contains(preview.Error, "空会话") {
		t.Fatalf("空会话应报空错误: %+v", preview)
	}
	// Execute 跳过
	res := store.DshImportExecute([]string{cands[0].Path})
	if res.Skipped != 1 || res.Imported != 0 {
		t.Fatalf("空会话应被跳过: %+v", res)
	}

	// 坏行容错（会话内混入非 JSON 行）
	badDir := filepath.Join(t.TempDir(), "ws", "session-bbbb")
	_ = os.MkdirAll(badDir, 0o755)
	var b2 bytes.Buffer
	zenc2, _ := zstd.NewWriter(nil)
	defer zenc2.Close()
	b2.Write(zenc2.EncodeAll([]byte("{\"type\":\"session\",\"version\":4,\"id\":\"session-bbbb\",\"createdAt\":1700000000000}\n这行不是JSON\n{\"broken\n"), nil))
	um, _ := json.Marshal(map[string]any{"type": "user/message", "seq": 1, "time": int64(1700000000001), "data": map[string]any{"content": []any{map[string]any{"type": "text", "text": "正文"}}}})
	b2.Write(zenc2.EncodeAll(um, nil))
	_ = os.WriteFile(filepath.Join(badDir, "session.v4.jsonl.zstd"), b2.Bytes(), 0o644)

	p, err := parseDshSessionFile(filepath.Join(badDir, "session.v4.jsonl.zstd"))
	if err != nil {
		t.Fatalf("坏行不应致命: %v", err)
	}
	if len(p.Messages) != 1 {
		t.Fatalf("坏行后应解析出 1 条消息: %d", len(p.Messages))
	}
}

func TestDshImportRealSample(t *testing.T) {
	// 真实样本烟测（本机有 ~/.dsh/sessions 时；无则跳过）
	realHome := dshHomeDir()
	if !fileExists(filepath.Join(realHome, "sessions")) {
		t.Skip("本机无 ~/.dsh/sessions")
	}
	cands, err := discoverDshSessions(realHome)
	if err != nil || len(cands) == 0 {
		t.Skip("无真实会话可测")
	}
	// 最大会话解析烟测（限 60s——43MB 样本全解压耗时）
	p, err := parseDshSessionFile(cands[0].Path)
	if err != nil {
		t.Fatalf("真实样本解析失败: %v", err)
	}
	t.Logf("真实样本: title=%q messages=%d events=%d", p.Title, len(p.Messages), p.TotalEvents)
	if len(p.Messages) == 0 {
		t.Fatal("真实样本应解析出消息")
	}
}
