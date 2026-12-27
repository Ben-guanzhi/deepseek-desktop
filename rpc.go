package main

// rpc.go — 传输适配器：RPC 模式（蓝图 §4.6，Phase 3 + 双向 RPC 扩展）。
//
// 对齐 Pi RPC Commands 的语义分类，DDS 特有能力（undo/worktree/permissions/
// schedule/spawn）作为扩展命令加入。协议为 stdio JSONL：每行一个 JSON 对象。
// 分帧用 bufio.Scanner 按 LF 切行；Go 的 encoding/json 默认把 U+2028/U+2029
// 转义为 \u2028/\u2029，因此 LF 分帧不会踩到 Pi 记录的 U+2028 陷阱。
//
// 双向 RPC（借鉴 Codex App Server 的 server_request / response 模型）：
//   - 客户端 → 服务端：{"id":1,"method":"...","params":{...}}；
//   - 服务端 → 客户端响应：{"id":1,"ok":true,"result":...,"error":"","code":""}；
//   - 服务端 → 客户端反向请求（审批）：{"id":"srv-1","method":"tool_approval","params":{...}}；
//   - 客户端 → 服务端审批答复：{"id":"srv-1","ok":true,"result":{"choice":"once"}}。
// 服务端反向请求 ID 使用带 "srv-" 前缀的字符串，绝不与客户端数值请求 ID 冲突。
// 审批超时/连接断开/输入关闭一律 fail-closed 为 reject，并推送 server_request_cancel
// 通知客户端撤销仍停留在 UI 上的过期审批框（对应 Codex 的 turn/interrupt 清理语义）。

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// rpcRequest 一条 RPC 请求（客户端 → 服务端）。
type rpcRequest struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// rpcResponse 一条 RPC 响应（服务端 → 客户端）。
type rpcResponse struct {
	ID       any                   `json:"id"`
	OK       bool                  `json:"ok"`
	Result   any                   `json:"result,omitempty"`
	Error    string                `json:"error,omitempty"`
	Code     string                `json:"code,omitempty"`
	Conflict *SessionConflictError `json:"conflict,omitempty"`
}

// rpcEvent 一条流式事件（服务端 → 客户端）。
type rpcEvent struct {
	Type    string `json:"type"`
	Event   string `json:"event,omitempty"`
	Payload any    `json:"payload,omitempty"`
}

// rpcServerRequest 服务端 → 客户端的反向请求（双向审批）。
type rpcServerRequest struct {
	ID     string `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params"`
}

// rpcClientResponse 客户端对反向请求的答复（或普通响应）。
type rpcClientResponse struct {
	ID     string
	OK     bool
	Result json.RawMessage
	Error  string
}

// rpcServer RPC 服务器：从 in 读请求，向 out 写响应/事件，经 cs/store/session 分派。
type rpcServer struct {
	in      io.Reader
	out     io.Writer
	mu      sync.Mutex
	wg      sync.WaitGroup
	cs      *ChatService
	store   *SessionStore
	session *AgentSession
	ctx     *AppContext

	// 双向 RPC 状态
	nextServerID  atomic.Int64
	pendingMu     sync.Mutex
	pendingServer map[string]chan rpcClientResponse

	// clientApprovals：initialize 握手声明支持反向审批（capabilities.approvals / tool_approval）。
	clientApprovals atomic.Bool
	// approvalTimeout 审批超时（默认 60s；测试可调短）。
	approvalTimeout time.Duration
	// approvalHandler 非 nil 时直接处理审批（测试/嵌入场景可注入进程内审批器）；
	// 否则经 JSONL 向客户端发送 tool_approval server_request。
	approvalHandler func(ctx context.Context, req toolConfirmRequest) string
}

// newRPCServer 构造 RPC 服务器并把核心 EventBus 替换为 RPC 适配器。
func newRPCServer(in io.Reader, out io.Writer, cs *ChatService, store *SessionStore, ctx *AppContext) *rpcServer {
	s := &rpcServer{
		in: in, out: out, cs: cs, store: store, ctx: ctx,
		pendingServer:   map[string]chan rpcClientResponse{},
		approvalTimeout: 60 * time.Second,
	}
	s.session = cs.newAgentSession()
	cs.core.Bus = rpcEventBus{s: s}
	return s
}

// writeJSON 以 JSONL 写一条消息（互斥，避免并发写交错）。
func (s *rpcServer) writeJSON(v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = json.NewEncoder(s.out).Encode(v)
}

// rpcEventBus EventBus 的 RPC 实现：把核心 Event 翻译为 JSONL 事件行。
type rpcEventBus struct{ s *rpcServer }

func (b rpcEventBus) Emit(ev Event) {
	b.s.writeJSON(rpcEvent{Type: "event", Event: ev.Type, Payload: ev.Payload})
}

// Serve 读取并分派请求，直到输入结束或出错。
// 输入关闭时取消所有挂起的反向请求（审批全部 fail-closed 为 reject）。
func (s *rpcServer) Serve() error {
	approvalBound := false
	if s.approvalHandler == nil {
		// 仅当握手声明支持审批时才通过反向请求通道桥接；Serve 结束时恢复默认 UI 审批。
		s.cs.setApprovalOverride(s.bridgeApprovalIfSupported)
		approvalBound = true
	}
	if approvalBound {
		defer s.cs.setApprovalOverride(nil)
	}
	defer s.failAllPending()

	scanner := bufio.NewScanner(s.in)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		s.dispatchLine([]byte(line))
	}
	s.wg.Wait()
	return scanner.Err()
}

// failAllPending 取消全部挂起的反向请求。
func (s *rpcServer) failAllPending() {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	for id, ch := range s.pendingServer {
		delete(s.pendingServer, id)
		select {
		case ch <- rpcClientResponse{ID: id, OK: false, Error: "rpc 连接已关闭"}:
		default:
		}
	}
}

// dispatchLine 解析一行 JSON：区分「客户端请求」「反向请求答复」「无 ID 通知」。
func (s *rpcServer) dispatchLine(line []byte) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(line, &raw); err != nil {
		s.writeJSON(rpcResponse{ID: nil, OK: false, Error: fmt.Sprintf("请求解析失败: %v", err), Code: "invalid_request"})
		return
	}
	_, hasMethod := raw["method"]
	_, hasID := raw["id"]
	if !hasMethod && hasID {
		// 对服务端反向请求的响应
		resp, ok := s.parseClientResponse(raw)
		if ok {
			s.pendingMu.Lock()
			ch := s.pendingServer[resp.ID]
			if ch != nil {
				delete(s.pendingServer, resp.ID)
			}
			s.pendingMu.Unlock()
			if ch != nil {
				select {
				case ch <- resp:
				default:
				}
			}
		}
		return
	}
	if hasMethod && !hasID {
		// 客户端通知（无 id 不回响应）：目前支持 initialize / cancel
		var req rpcRequest
		_ = json.Unmarshal(line, &req)
		if req.Method == "initialize" {
			s.handleInitialize(0, req.Params, true)
		}
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		s.writeJSON(rpcResponse{ID: nil, OK: false, Error: fmt.Sprintf("请求解析失败: %v", err), Code: "invalid_request"})
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.handle(req)
	}()
}

// parseClientResponse 解析对反向请求的响应（ID 可为字符串或数字）。
func (s *rpcServer) parseClientResponse(raw map[string]json.RawMessage) (rpcClientResponse, bool) {
	var idStr string
	if err := json.Unmarshal(raw["id"], &idStr); err != nil {
		var idNum int64
		if err2 := json.Unmarshal(raw["id"], &idNum); err2 != nil {
			return rpcClientResponse{}, false
		}
		idStr = fmt.Sprintf("%d", idNum)
	}
	resp := rpcClientResponse{ID: idStr, OK: true}
	if v, ok := raw["result"]; ok {
		resp.Result = v
	}
	if v, ok := raw["error"]; ok {
		_ = json.Unmarshal(v, &resp.Error)
	}
	if v, ok := raw["ok"]; ok {
		var b bool
		if err := json.Unmarshal(v, &b); err == nil {
			resp.OK = b
		}
	}
	return resp, true
}

// handle 分派单条请求并写出响应。prompt 等流式命令在核心内经 EventBus 边跑边发事件。
func (s *rpcServer) handle(req rpcRequest) {
	var result any
	var err error
	switch req.Method {
	case "initialize":
		s.handleInitialize(req.ID, req.Params, false)
		return

	case "prompt", "steer", "follow_up":
		var p struct {
			SessionID       string `json:"session_id"`
			Message         string `json:"message"`
			ReasoningEffort string `json:"reasoning_effort"`
			Workspace       string `json:"workspace"`
		}
		if e := json.Unmarshal(req.Params, &p); e != nil {
			err = e
		} else {
			msgs := []ChatMessage{{Role: "user", Content: p.Message}}
			err = s.session.Prompt(s.ctx, p.SessionID, msgs, p.ReasoningEffort, p.Workspace)
			if err == nil {
				result = map[string]any{"session_id": p.SessionID}
			}
		}

	case "abort":
		var p struct {
			SessionID string `json:"session_id"`
		}
		if e := json.Unmarshal(req.Params, &p); e != nil {
			err = e
		} else {
			s.cs.StopChat(p.SessionID)
		}

	case "clear_queue":
		// Pi 语义的排队清空：核心当前无独立队列，无操作即成功。
		result = map[string]any{"cleared": true}

	case "get_state":
		var p struct {
			SessionID string `json:"session_id"`
		}
		if e := json.Unmarshal(req.Params, &p); e != nil {
			err = e
		} else if p.SessionID == "" {
			err = errors.New("session_id 必填")
		} else {
			result, err = s.store.GetSession(p.SessionID)
		}

	case "get_messages":
		var p struct {
			SessionID string `json:"session_id"`
		}
		if e := json.Unmarshal(req.Params, &p); e != nil {
			err = e
		} else if p.SessionID == "" {
			err = errors.New("session_id 必填")
		} else {
			result, err = s.store.GetMessages(p.SessionID)
		}

	case "get_entries":
		var p struct {
			SessionID string `json:"session_id"`
		}
		if e := json.Unmarshal(req.Params, &p); e != nil {
			err = e
		} else if p.SessionID == "" {
			err = errors.New("session_id 必填")
		} else {
			result, err = s.store.GetMessagesRaw(p.SessionID)
		}

	case "get_tree":
		var p struct {
			SessionID string `json:"session_id"`
		}
		if e := json.Unmarshal(req.Params, &p); e != nil {
			err = e
		} else if p.SessionID == "" {
			err = errors.New("session_id 必填")
		} else {
			result, err = s.store.BranchTree(p.SessionID)
		}

	case "fork":
		var p struct {
			SessionID   string `json:"session_id"`
			LeafUID     string `json:"leaf_uid"`
			WorkspaceID string `json:"workspace_id"`
		}
		if e := json.Unmarshal(req.Params, &p); e != nil {
			err = e
		} else {
			result, err = s.store.ForkSession(p.SessionID, p.LeafUID, p.WorkspaceID)
		}

	case "clone":
		var p struct {
			SessionID   string `json:"session_id"`
			WorkspaceID string `json:"workspace_id"`
		}
		if e := json.Unmarshal(req.Params, &p); e != nil {
			err = e
		} else {
			result, err = s.store.CloneSession(p.SessionID, p.WorkspaceID)
		}

	case "compact":
		var p struct {
			SessionID string `json:"session_id"`
		}
		if e := json.Unmarshal(req.Params, &p); e != nil {
			err = e
		} else {
			err = s.cs.CompactSession(p.SessionID)
		}

	case "get_commands":
		result = rpcCommandList()

	case "create_session":
		result, err = s.store.CreateSession()

	case "list_sessions":
		result, err = s.store.ListSessions()

	case "rename_session":
		var p struct {
			SessionID        string  `json:"session_id"`
			Title            string  `json:"title"`
			ExpectedRevision *int64  `json:"expected_revision"`
			ExpectedNonce    *string `json:"expected_nonce"`
		}
		if e := json.Unmarshal(req.Params, &p); e != nil {
			err = e
		} else if p.SessionID == "" {
			err = errors.New("session_id 必填")
		} else if err = s.store.RenameSessionIfRevision(p.SessionID, p.Title, p.ExpectedRevision, p.ExpectedNonce); err == nil {
			result, err = s.store.GetSession(p.SessionID)
		}

	case "set_active_leaf":
		var p struct {
			SessionID        string  `json:"session_id"`
			UID              string  `json:"uid"`
			ExpectedRevision *int64  `json:"expected_revision"`
			ExpectedNonce    *string `json:"expected_nonce"`
		}
		if e := json.Unmarshal(req.Params, &p); e != nil {
			err = e
		} else if p.SessionID == "" {
			err = errors.New("session_id 必填")
		} else if err = s.store.SetActiveLeafIfRevision(p.SessionID, p.UID, p.ExpectedRevision, p.ExpectedNonce); err == nil {
			result, err = s.store.GetSession(p.SessionID)
		}

	case "undo_to":
		var p struct {
			SessionID        string  `json:"session_id"`
			Keep             int     `json:"keep"`
			ExpectedRevision *int64  `json:"expected_revision"`
			ExpectedNonce    *string `json:"expected_nonce"`
		}
		if e := json.Unmarshal(req.Params, &p); e != nil {
			err = e
		} else {
			// 向后兼容：0 或负数视为未指定基线（初始 revision 从 1 起）。
			expRev := p.ExpectedRevision
			if expRev != nil && *expRev <= 0 {
				expRev = nil
			}
			result, err = s.cs.UndoToIfRevision(p.SessionID, p.Keep, expRev, p.ExpectedNonce)
		}

	case "redo":
		var p struct {
			SessionID string `json:"session_id"`
		}
		if e := json.Unmarshal(req.Params, &p); e != nil {
			err = e
		} else {
			result, err = s.cs.RedoLastUndo(p.SessionID)
		}

	case "set_permission_rules":
		var rules []PermissionRule
		if e := json.Unmarshal(req.Params, &rules); e != nil {
			err = e
		} else {
			err = s.cs.SetPermissionRules(rules)
		}

	case "get_permission_rules":
		result = s.cs.GetPermissionRules()

	case "worktree_status":
		var p struct {
			WorkspacePath string `json:"workspace_path"`
		}
		if e := json.Unmarshal(req.Params, &p); e != nil {
			err = e
		} else {
			result = s.cs.WorktreeStatus(p.WorkspacePath)
		}

	case "schedule_list":
		result, err = s.cs.ListScheduledJobs()

	case "spawn_agent":
		var p struct {
			ParentSessionID string `json:"parent_session_id"`
			Prompt          string `json:"prompt"`
			Worktree        bool   `json:"worktree"`
		}
		if e := json.Unmarshal(req.Params, &p); e != nil {
			err = e
		} else {
			result, err = s.cs.SpawnSubagent(context.Background(), p.ParentSessionID, p.Prompt, p.Worktree)
		}

	default:
		err = fmt.Errorf("未知方法: %s", req.Method)
	}

	var conflict *SessionConflictError
	var code string
	if err != nil {
		code = rpcCodeForError(err, "error")
		_ = asSessionConflict(err, &conflict)
	}
	s.writeJSON(rpcResponse{
		ID: req.ID, OK: err == nil, Result: result, Error: errString(err),
		Code: code, Conflict: conflict,
	})
}

// asSessionConflict 用 errors.As 提取 *SessionConflictError。
func asSessionConflict(err error, target **SessionConflictError) bool {
	return errors.As(err, target)
}

// rpcProtocolVersion 当前 App Server 协议版本（initialize 握手协商）。
// 老客户端省略 protocol_version 时按 1 处理，保持向后兼容；
// 显式请求不支持的版本时回 unsupported_protocol_version 而非假装成功（Envoy §6.4）。
const rpcProtocolVersion = 1

// handleInitialize 处理 initialize 握手：协商版本、能力清单与反向审批支持。
func (s *rpcServer) handleInitialize(id int64, params json.RawMessage, isNotification bool) {
	var p struct {
		ProtocolVersion *int `json:"protocol_version"`
		ClientInfo      struct {
			Name string `json:"name"`
		} `json:"client_info"`
		Capabilities struct {
			Approvals    bool `json:"approvals"`
			ToolApproval bool `json:"tool_approval"`
		} `json:"capabilities"`
	}
	_ = json.Unmarshal(params, &p)
	version := rpcProtocolVersion
	if p.ProtocolVersion != nil {
		version = *p.ProtocolVersion
	}
	// 版本不支持时直接拒绝，且不改变已声明的能力状态（NACK 沿用旧状态）。
	if version != rpcProtocolVersion {
		if !isNotification {
			s.writeJSON(rpcResponse{
				ID: id, OK: false, Code: "unsupported_protocol_version",
				Error: fmt.Sprintf("不支持的 RPC 协议版本 %d（服务端支持 %d）", version, rpcProtocolVersion),
			})
		}
		return
	}
	approvals := p.Capabilities.Approvals || p.Capabilities.ToolApproval
	if approvals {
		s.clientApprovals.Store(true)
	}
	if isNotification {
		return
	}
	res := map[string]any{
		"protocol_version": rpcProtocolVersion,
		"server_info": map[string]any{
			"name":    "deepseek-desktop",
			"version": appVersion,
		},
		"capabilities": map[string]any{
			"commands": rpcCommandList(),
			"server_requests": []string{
				"tool_approval",
			},
			"approvals_enabled": s.clientApprovals.Load(),
			// 失败策略透明化：客户端可据此展示「安全门禁 fail-closed」状态。
			"hook_failure_policy": map[string]string{
				"tool_call": "fail-closed",
				"others":    "fail-open",
			},
		},
	}
	s.writeJSON(rpcResponse{ID: id, OK: true, Result: res})
}

// bridgeApprovalIfSupported 作为 ChatService 的 approvalOverride：
// 仅当客户端握手声明支持审批时走 server_request；否则返回空串让调用方回退默认 UI 弹窗？
// 注意 approvalOverride 返回值语义：非空即作为审批结论。因此在未握手 approvals 时
// 返回 "reject" 仅在显式启用 RPC 审批时合适——这里只对 clientApprovals 为真时接管：
func (s *rpcServer) bridgeApprovalIfSupported(ctx context.Context, sessionID, tool, detail, action, resource string) string {
	if !s.clientApprovals.Load() {
		// 客户端未声明支持反向审批：使用进程内默认审批（无 UI 环境 fail-closed 拒绝）。
		choice := requestToolConfirmCtx(ctx, s.cs.toolConfirms(), tool, detail, sessionID, action, resource)
		if choice == "" {
			return "reject"
		}
		return choice
	}
	return s.requestApproval(ctx, toolConfirmRequest{
		ID: "", Tool: tool, Detail: detail, SessionID: sessionID, Action: action, Resource: resource,
	})
}

// requestApproval 发起一次双向审批请求，等待客户端答复、超时、取消或连接断开。
// 超时/取消时向客户端发送 server_request_cancel，清理其 UI 上的残留审批弹窗。
func (s *rpcServer) requestApproval(ctx context.Context, req toolConfirmRequest) string {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.approvalHandler != nil {
		choice := s.approvalHandler(ctx, req)
		return normalizeApprovalChoice(choice)
	}
	timeout := s.approvalTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	id := fmt.Sprintf("srv-%d", s.nextServerID.Add(1))
	ch := make(chan rpcClientResponse, 1)
	s.pendingMu.Lock()
	s.pendingServer[id] = ch
	s.pendingMu.Unlock()
	defer func() {
		s.pendingMu.Lock()
		delete(s.pendingServer, id)
		s.pendingMu.Unlock()
	}()

	if req.ID == "" {
		req.ID = id
	}
	s.writeJSON(rpcServerRequest{ID: id, Method: "tool_approval", Params: req})

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case resp := <-ch:
		if !resp.OK || resp.Error != "" {
			return "reject"
		}
		return normalizeApprovalChoice(parseApprovalChoice(resp.Result))
	case <-timer.C:
		s.writeJSON(rpcEvent{Type: "server_request_cancel", Payload: map[string]any{
			"id": id, "reason": "approval_timeout", "tool": req.Tool,
		}})
		return "reject"
	case <-ctx.Done():
		s.writeJSON(rpcEvent{Type: "server_request_cancel", Payload: map[string]any{
			"id": id, "reason": "cancelled", "tool": req.Tool,
		}})
		return "reject"
	}
}

// parseApprovalChoice 宽容解析审批 result：字符串、{"choice":...} 或 {"approved":bool}。
func parseApprovalChoice(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "reject"
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		return str
	}
	var obj struct {
		Choice   string `json:"choice"`
		Decision string `json:"decision"`
		Approved *bool  `json:"approved"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		if obj.Choice != "" {
			return obj.Choice
		}
		if obj.Decision != "" {
			return obj.Decision
		}
		if obj.Approved != nil {
			if *obj.Approved {
				return "once"
			}
			return "reject"
		}
	}
	return "reject"
}

func normalizeApprovalChoice(choice string) string {
	switch strings.ToLower(strings.TrimSpace(choice)) {
	case "once", "allow", "approve", "approved":
		return "once"
	case "always":
		return "always"
	default:
		return "reject"
	}
}

// rpcCommandList 返回本 RPC 服务支持的命令清单（对齐 Pi 的 get_commands 发现面）。
func rpcCommandList() []string {
	return []string{
		"initialize",
		"prompt", "steer", "follow_up", "abort", "clear_queue",
		"get_state", "get_messages", "get_entries", "get_tree",
		"compact",
		"fork", "clone", "get_commands",
		"create_session", "list_sessions", "rename_session", "set_active_leaf",
		"undo_to", "redo", "set_permission_rules", "get_permission_rules",
		"worktree_status", "schedule_list", "spawn_agent",
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

var _ = log.Printf
