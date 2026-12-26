package main

// arch_studies_improvements_test.go — 外部架构研读五点落地的确定性验证。
// 测试原则：不用真实 sleep 等时序（虚拟时钟/预关闭 channel/超时上下驱动），
// 每条用例直接断言可观测的外部契约（错误类型、错误码、状态不变、事件序列）。

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ─────────────── 改进 1：安全闸门 fail-closed / 通知 fail-open / 计划硬闸门 ───────────────

func TestSecurityGateHookFailClosedVsFailOpen(t *testing.T) {
	r := NewHookRegistry()
	for _, name := range []HookName{HookToolCall, HookSessionStart} {
		r.Register(Hook{ID: "broken-" + string(name), Name: name, Handler: func(ctx context.Context, ev *HookEvent) (HookOutcome, error) {
			return HookOutcome{}, errors.New("gate crashed")
		}})
	}

	outTool, errsTool := r.Dispatch(context.Background(), HookToolCall, &HookEvent{ToolName: "bash"})
	if !outTool.Block || outTool.Err == nil || len(errsTool) != 1 {
		t.Fatalf("安全闸门 HookToolCall 出错必须 fail-closed 阻断并保留 Err，got out=%+v errs=%v", outTool, errsTool)
	}
	if outTool.BlockReason == "" {
		t.Fatal("fail-closed 阻断必须携带可读 BlockReason")
	}

	outSess, errsSess := r.Dispatch(context.Background(), HookSessionStart, &HookEvent{})
	if outSess.Block || outSess.Err != nil || len(errsSess) != 1 {
		t.Fatalf("非安全钩子 HookSessionStart 出错必须 fail-open 继续，got out=%+v errs=%v", outSess, errsSess)
	}
}

func TestExternalPluginDisabledSecurityGateBlocks(t *testing.T) {
	cfg := ExternalPluginConfig{Name: "sec-gate", Enabled: true, Events: []string{string(HookToolCall)}}
	reg := &externalPluginRegistry{
		plugins: map[string]*externalPlugin{
			"sec-gate": {cfg: cfg, disabled: true}, // 自动停用但未关闭
		},
	}
	out := reg.dispatch(context.Background(), HookToolCall, &HookEvent{ToolName: "edit"})
	if !out.Block || !out.Disabled || out.BlockReason == "" {
		t.Fatalf("已自动停用的安全插件在 tool_call 必须 fail-closed 阻断并标记 Disabled，got %+v", out)
	}
	// 非安全钩子下自动停用只跳过，不阻断
	reg.plugins["sec-gate"].cfg.Events = []string{string(HookSessionStart)}
	out2 := reg.dispatch(context.Background(), HookSessionStart, &HookEvent{})
	if out2.Block || out2.Disabled {
		t.Fatalf("非安全钩子下停用插件应 fail-open 跳过，got %+v", out2)
	}
}

func TestPlanModeHardGateBlocksWritesAllowsReads(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sid, err := store.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetPlanMode(sid, true); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	target := dir + `\a.txt`
	confirmTrue := func(ctx context.Context, tool, detail string) bool { return true }
	opt := withSessionStoreForTest(store, sid)

	// 写文件被硬闸门拦截，磁盘不得产生文件
	_, err = executeToolCtx(context.Background(), ToolCall{Name: "write", Arguments: map[string]any{
		"path": target, "content": "secret",
	}}, confirmTrue, dir, nil, opt)
	if err == nil || !strings.Contains(err.Error(), "计划模式") {
		t.Fatalf("计划模式下 write 必须被硬闸门拦截，err=%v", err)
	}

	// 非只读 shell / 重定向 / git checkout 均被拦截
	for _, cmd := range []string{
		"rm -rf /", "echo hi > out.txt", "git checkout -b evil", "git branch new-branch",
		"powershell -Command Set-Content x.txt 1",
	} {
		_, err := executeToolCtx(context.Background(), ToolCall{Name: "bash", Arguments: map[string]any{
			"command": cmd,
		}}, confirmTrue, dir, nil, opt)
		if err == nil || !strings.Contains(err.Error(), "计划模式") {
			t.Fatalf("计划模式下命令 %q 应被拦截，err=%v", cmd, err)
		}
	}

	// 只读 shell 放行（pwd 无外部依赖）
	out, err := executeToolCtx(context.Background(), ToolCall{Name: "bash", Arguments: map[string]any{
		"command": "echo plan-ok",
	}}, confirmTrue, dir, nil, opt)
	if err != nil || !strings.Contains(out, "plan-ok") {
		t.Fatalf("计划模式下只读 echo 应放行，out=%q err=%v", out, err)
	}

	// 退出计划模式后 write 恢复可写
	if err := store.SetPlanMode(sid, false); err != nil {
		t.Fatal(err)
	}
	if _, err := executeToolCtx(context.Background(), ToolCall{Name: "write", Arguments: map[string]any{
		"path": target, "content": "ok",
	}}, confirmTrue, dir, nil, opt); err != nil {
		t.Fatalf("退出计划模式后 write 应放行，err=%v", err)
	}
}

// withSessionStoreForTest 同时注入 store 与 sessionID 的 toolExecOpt。
func withSessionStoreForTest(st *SessionStore, sid string) toolExecOpt {
	return func(o *toolExecOpts) {
		o.store = st
		o.sessionID = sid
	}
}

// ─────────────── 改进 2：Codex 双向 RPC 审批桥 ───────────────

// rpcLinePipe 用 io.Pipe 连接真实 rpcServer（跑在 goroutine 中）与测试客户端，逐行收发 JSON。
type rpcLinePipe struct {
	srvInW io.WriteCloser
	outR   io.ReadCloser
	reader *bufio.Reader
}

func startTestRPCServer(t *testing.T, cs *ChatService, st *SessionStore, ctx *AppContext) (*rpcServer, *rpcLinePipe) {
	t.Helper()
	cliToSrvR, cliToSrvW := io.Pipe()
	srvToCliR, srvToCliW := io.Pipe()
	srv := newRPCServer(cliToSrvR, srvToCliW, cs, st, ctx)
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() {
		_ = cliToSrvW.Close()
		_ = srvToCliR.Close()
		_ = srvToCliW.Close()
	})
	return srv, &rpcLinePipe{srvInW: cliToSrvW, outR: srvToCliR, reader: bufio.NewReader(srvToCliR)}
}

func (p *rpcLinePipe) send(t *testing.T, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.srvInW.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
}

func (p *rpcLinePipe) recv(t *testing.T, timeout time.Duration) map[string]any {
	t.Helper()
	type res struct {
		line string
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		s, err := p.reader.ReadString('\n')
		ch <- res{s, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("读取 RPC 消息失败: %v", r.err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(r.line), &m); err != nil {
			t.Fatalf("解析 RPC 消息失败: %v line=%s", err, r.line)
		}
		return m
	case <-time.After(timeout):
		t.Fatalf("等待 RPC 消息超时 (%s)", timeout)
		return nil
	}
}

func TestBidirectionalRPCApprovalBridge(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := NewAppContext()
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)
	defer cs.shutdown()
	srv, pipe := startTestRPCServer(t, cs, store, ctx)

	// 1) initialize 握手协商双向审批能力
	pipe.send(t, map[string]any{
		"id": 1, "method": "initialize",
		"params": map[string]any{"protocol_version": 1, "capabilities": map[string]any{"approvals": true}},
	})
	initResp := pipe.recv(t, 3*time.Second)
	if initResp["ok"] != true {
		t.Fatalf("initialize 失败: %v", initResp)
	}
	resMap := initResp["result"].(map[string]any)
	capMap := resMap["capabilities"].(map[string]any)
	if capMap["approvals_enabled"] != true {
		t.Fatalf("握手后 approvals_enabled 应为 true，got %v", capMap["approvals_enabled"])
	}

	// 2) 在 goroutine 中发起审批（模拟工具 confirmFuncCtx 调用）
	type choiceRes struct{ s string }
	done := make(chan choiceRes, 1)
	go func() {
		// 直接调用 RPC 桥的 server_request 函数（真实链路经过管道与客户端响应）
		ch := "reject"
		s := srv.requestApproval(context.Background(), toolConfirmRequest{
			Tool: "bash", Detail: "Remove-Item x", Action: "shell", Resource: "Remove-Item x",
		})
		if s != "" {
			ch = s
		}
		done <- choiceRes{ch}
	}()
	reqMsg := pipe.recv(t, 3*time.Second)
	if reqMsg["method"] != "tool_approval" || reqMsg["id"] == nil {
		t.Fatalf("应收到 tool_approval 反向请求，got %v", reqMsg)
	}
	srvID := reqMsg["id"].(string)
	if !strings.HasPrefix(srvID, "srv-") {
		t.Fatalf("服务端反向请求 ID 应带 srv- 前缀避免与客户端冲突，got %s", srvID)
	}
	pipe.send(t, map[string]any{"id": srvID, "ok": true, "result": map[string]any{"choice": "always"}})
	select {
	case r := <-done:
		if r.s != "always" {
			t.Fatalf("客户端批准 always，服务端应收到 always，got %s", r.s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("审批响应未解除服务端等待")
	}

	// 3) 客户端拒绝 ok=false 必须 fail-closed 为 reject
	done2 := make(chan string, 1)
	go func() {
		done2 <- srv.requestApproval(context.Background(), toolConfirmRequest{Tool: "write", Detail: "x"})
	}()
	reqMsg2 := pipe.recv(t, 3*time.Second)
	pipe.send(t, map[string]any{"id": reqMsg2["id"], "ok": false, "error": "user cancelled"})
	select {
	case s := <-done2:
		if s != "reject" {
			t.Fatalf("客户端 error 应映射为 reject，got %s", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("拒绝响应超时")
	}
}

func TestBidirectionalRPCApprovalTimeoutAndCancelSendsRevokeNotice(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := NewAppContext()
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)
	defer cs.shutdown()
	srv, pipe := startTestRPCServer(t, cs, store, ctx)
	srv.approvalTimeout = 150 * time.Millisecond

	choiceCh := make(chan string, 1)
	go func() {
		choiceCh <- srv.requestApproval(context.Background(), toolConfirmRequest{Tool: "bash", Detail: "sleep"})
	}()
	// 客户端收到请求后不答复，等服务端超时并推送 server_request_cancel
	first := pipe.recv(t, 2*time.Second)
	if first["method"] != "tool_approval" {
		t.Fatalf("第一条应为 tool_approval，got %v", first)
	}
	cancelMsg := pipe.recv(t, 2*time.Second)
	if cancelMsg["type"] != "server_request_cancel" {
		t.Fatalf("审批超时后必须推送 server_request_cancel 撤销 UI 残留弹窗，got %v", cancelMsg)
	}
	if got := <-choiceCh; got != "reject" {
		t.Fatalf("超时必须 fail-closed 为 reject，got %s", got)
	}

	// ctx 取消同样立即 reject 并发送 cancel 通知
	ctxCancel, cancel := context.WithCancel(context.Background())
	cancel()
	choiceCh2 := make(chan string, 1)
	go func() { choiceCh2 <- srv.requestApproval(ctxCancel, toolConfirmRequest{Tool: "bash"}) }()
	_ = pipe.recv(t, 2*time.Second)
	if msg := pipe.recv(t, 2*time.Second); msg["type"] != "server_request_cancel" {
		t.Fatalf("取消时应发送 server_request_cancel，got %v", msg)
	}
	if got := <-choiceCh2; got != "reject" {
		t.Fatalf("ctx 取消必须 reject，got %s", got)
	}
}

func TestRPCApprovalOverrideRoutesThroughConfirmFunc(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := NewAppContext()
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)
	defer cs.shutdown()

	called := false
	cs.setApprovalOverride(func(c context.Context, sid, tool, detail, action, resource string) string {
		called = true
		return "once"
	})
	// 无权限规则时 confirmFuncCtx 会走 override（先添加一条 ask 规则或直接无规则）
	_ = cs.SetPermissionRules([]PermissionRule{{Action: "shell", Effect: EffectAsk}})
	ok := cs.confirmFuncCtx()(context.Background(), "bash", "echo hi")
	if !ok || !called {
		t.Fatalf("approvalOverride 应被 confirmFuncCtx 调用并批准，ok=%v called=%v", ok, called)
	}
}

// ─────────────── 改进 3：乐观并发 revision + nonce + 触发器 ───────────────

func TestSessionRevisionNonceAndCAS(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sid, err := store.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	m0, err := store.GetSessionRevision(sid)
	if err != nil {
		t.Fatal(err)
	}
	if m0.Revision < 1 || m0.Nonce == "" {
		t.Fatalf("初始 revision 应 >=1 且 nonce 非空，got %+v", m0)
	}

	// 消息插入触发器应递增 revision 并刷新 nonce（直接写 SQL 绕过应用层也生效）
	if _, err := store.db.Exec(`INSERT INTO messages (session_id, role, content, created_at) VALUES (?, 'user', 'hi', 1)`, sid); err != nil {
		t.Fatalf("直接插入消息失败: %v", err)
	}
	m1, _ := store.GetSessionRevision(sid)
	if m1.Revision <= m0.Revision || m1.Nonce == m0.Nonce {
		t.Fatalf("追加消息后 revision 必须递增且 nonce 刷新：m0=%+v m1=%+v", m0, m1)
	}

	// 携带过期 revision 重命名 → SessionConflictError，且标题未变
	err = store.RenameSessionIfRevision(sid, "stale-title", &m0.Revision, nil)
	var sc *SessionConflictError
	if !errors.As(err, &sc) {
		t.Fatalf("过期 revision 应返回 SessionConflictError，got %v", err)
	}
	if sc.CurrentRevision != m1.Revision || rpcCodeForError(err, "error") != "revision_conflict" {
		t.Fatalf("SessionConflictError 应带当前 revision 与 RPC code=revision_conflict，got %+v", sc)
	}
	sess, _ := store.GetSession(sid)
	if sess.Title == "stale-title" {
		t.Fatal("冲突写不应落库修改标题")
	}

	// 携带正确 revision 重命名成功；错误 nonce 冲突
	if err := store.RenameSessionIfRevision(sid, "fresh-title", &m1.Revision, &m1.Nonce); err != nil {
		t.Fatalf("正确基线写应成功: %v", err)
	}
	m2, _ := store.GetSessionRevision(sid)
	if m2.Revision <= m1.Revision || m2.Nonce == m1.Nonce {
		t.Fatalf("成功写后 revision/nonce 必须刷新：m1=%+v m2=%+v", m1, m2)
	}
	wrongNonce := "deadbeef"
	if err := store.RenameSessionIfRevision(sid, "bad-nonce", &m2.Revision, &wrongNonce); !errors.As(err, &sc) {
		t.Fatalf("nonce 不匹配同样应触发 CAS 冲突，got %v", err)
	}
	// nil expectedRevision 向后兼容不校验
	if err := store.RenameSessionIfRevision(sid, "compat-title", nil, nil); err != nil {
		t.Fatalf("未传 expected_revision 的旧客户端应保持兼容: %v", err)
	}
}

func TestSessionV16ToV17MigrationAddsColumnsAndTriggers(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sid, err := store.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	// 用 SQL 构造一个 v16 形态的备份文件（删除 v17 列与触发器、版本置 16），
	// 再经生产 RestoreFromBackup 走完整「关闭旧句柄 → 换库 → reopen 迁移 → 建触发器」链路。
	backupDir := filepath.Join(store.dir, "backups")
	_ = os.MkdirAll(backupDir, 0o700)
	backupPath := filepath.Join(backupDir, "v16-sim.db")
	_ = os.Remove(backupPath)
	bdb, err := sql.Open("sqlite", sqliteDSN(backupPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bdb.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO sessions (id, title, pinned, workspace_id, archived, created_at, updated_at) VALUES (?, 'old', 0, 'ws-default', 0, 1, 1)`,
		`DROP TRIGGER IF EXISTS trg_sessions_insert_nonce`,
		`DROP TRIGGER IF EXISTS trg_sessions_meta_revision`,
		`DROP TRIGGER IF EXISTS trg_messages_insert_session_revision`,
		`DROP TRIGGER IF EXISTS trg_messages_delete_session_revision`,
		`ALTER TABLE sessions DROP COLUMN revision`,
		`ALTER TABLE sessions DROP COLUMN nonce`,
		`INSERT INTO schema_version (version) SELECT 16 WHERE NOT EXISTS (SELECT 1 FROM schema_version)`,
		`UPDATE schema_version SET version=16`,
	} {
		if _, err := bdb.Exec(stmt, sid); err != nil {
			t.Skipf("构造 v16 备份失败: %v", err)
		}
	}
	bdb.Close()

	if err := store.RestoreFromBackup(backupPath); err != nil {
		t.Fatalf("RestoreFromBackup 迁移 v16->v17 失败: %v", err)
	}
	m, err := store.GetSessionRevision(sid)
	if err != nil || m.Nonce == "" || m.Revision < 1 {
		t.Fatalf("迁移后旧会话应有回填 revision/nonce：m=%+v err=%v", m, err)
	}
	if err := store.RenameSession(sid, "after-mig"); err != nil {
		t.Fatal(err)
	}
	m2, _ := store.GetSessionRevision(sid)
	if m2.Revision <= m.Revision {
		t.Fatalf("迁移后触发器必须生效（revision 递增），m=%+v m2=%+v", m, m2)
	}
}

// ─────────────── 改进 4：虚拟时钟 + 可注入随机源 ───────────────

func TestSimulatedClockDrivesRetryBackoffDeterministically(t *testing.T) {
	sc := NewSimulatedClock(time.Unix(1700000000, 0))
	tm := sc.Timer(5 * time.Second)
	tmC := tm.C()
	select {
	case <-tmC:
		t.Fatal("时间未推进时 timer 不应触发")
	default:
	}
	sc.Advance(4999 * time.Millisecond)
	select {
	case <-tmC:
		t.Fatal("未到 5s 时 timer 不应触发")
	default:
	}
	sc.Advance(1 * time.Millisecond)
	select {
	case <-tmC:
	default:
		t.Fatal("推进满 5s 后 timer 应立即触发")
	}

	// 重试退避：randFloat=0.5 时第 0 次退避恰好为 (base * 1)/2；且由 SimulatedClock 驱动唤醒
	sc2 := NewSimulatedClock(time.Unix(0, 0))
	settings := Settings{RetryEnabled: true, RetryMaxAttempts: 2, RetryBaseDelayMs: 1000}
	st := &retryState{}
	attempts := 0
	runDone := make(chan error, 1)
	go func() {
		runDone <- runTurnWithRetry(context.Background(), func() error {
			attempts++
			if attempts == 1 {
				return &APIError{Status: 429, Msg: "rate limited"}
			}
			return nil
		}, st, settings, nil, "", withRetryClock(sc2), withRetryRand(func() float64 { return 0.5 }))
	}()
	// 等待 runTurnWithRetry 进入 Timer 等待状态（通过轮询内部定时器或短自旋）
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sc2.mu.Lock()
		n := len(sc2.timers)
		sc2.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	sc2.Advance(499 * time.Millisecond)
	select {
	case err := <-runDone:
		t.Fatalf("退避未满 500ms 不应完成重试，err=%v", err)
	default:
	}
	sc2.Advance(1 * time.Millisecond)
	select {
	case err := <-runDone:
		if err != nil || attempts != 2 {
			t.Fatalf("重试应成功且共执行 2 次，err=%v attempts=%d", err, attempts)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("虚拟时钟推进后重试 goroutine 未恢复")
	}
}

func TestRetryDelayWithRandBounds(t *testing.T) {
	if d := retryDelayWithRand(0, 1000, func() float64 { return 0 }); d != 0 {
		t.Fatalf("rand=0 应退避 0，got %v", d)
	}
	dMax := retryDelayWithRand(2, 1000, func() float64 { return 0.999999 })
	if dMax < 3990*time.Millisecond || dMax > 4001*time.Millisecond {
		t.Fatalf("attempt=2 base=1s rand≈1 退避应接近 4s，got %v", dMax)
	}
}

// ─────────────── 改进 5：能力边界 ErrUnsupported 与单例收编 ───────────────

func TestUnsupportedErrorClassification(t *testing.T) {
	uerr := &UnsupportedError{Feature: "powershell", Reason: "仅 Windows 可用"}
	if !errors.Is(uerr, ErrUnsupported) {
		t.Fatal("UnsupportedError 必须支持 errors.Is(err, ErrUnsupported)")
	}
	if got := rpcCodeForError(uerr, "error"); got != "unsupported" {
		t.Fatalf("RPC 机器码应为 unsupported，got %s", got)
	}
	// 非 Git 工作区 worktree 返回 created=false + code=unsupported_environment 而非 error
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := NewAppContext()
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)
	defer cs.shutdown()
	res, err := cs.CreateWorktree("non-git-sid", t.TempDir())
	if err != nil {
		t.Fatalf("非 Git 目录创建 worktree 不应报错（降级），got %v", err)
	}
	if res.Created || res.Code == "" {
		t.Fatalf("降级路径必须 Created=false 且给出机器可读 Code，got %+v", res)
	}
}

func TestSubagentHostBoundPerInstanceTableNotGlobal(t *testing.T) {
	// 构造一个自带自定义 subagentRegistryTable 的 ChatService，不依赖全局 subagentHost
	tbl := &subagentRegistryTable{
		byID:  map[string]*subagentState{},
		teams: &teamRegistryTable{},
	}
	ctx := NewAppContext()
	ctx.Set("subagents", tbl)
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)
	defer cs.shutdown()

	if cs.subagents() != tbl {
		t.Fatal("ChatService 应复用上下文预置的 subagentRegistryTable 实例")
	}
	if tbl.getHost() != cs {
		t.Fatal("NewChatService 必须自动把本实例绑定为表的宿主（无需手工 RegisterSubagentHost）")
	}
	// 传入绑定到别的服务的表时，subagentHostFor 优先取表内宿主而非包级全局
	other := &ChatService{}
	customTbl := &subagentRegistryTable{host: other}
	if got := subagentHostFor(toolExecOpts{subagents: customTbl}); got != other {
		t.Fatalf("subagentHostFor 应优先返回表内 host，got %p want %p", got, other)
	}
	// 未注入表且无全局 host 时，spawn 返回 ErrUnsupported 而非普通参数错误
	prevHost := subagentHost
	subagentHost = nil
	defer func() { subagentHost = prevHost }()
	_, err = execSpawnAgent(context.Background(), ToolCall{Name: "spawn_agent", Arguments: map[string]any{"prompt": "hi"}}, toolExecOpts{})
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("宿主未注册应返回 ErrUnsupported，got %v", err)
	}
}
