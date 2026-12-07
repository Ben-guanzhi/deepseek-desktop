package main

// rpc.go — 传输适配器：RPC 模式（蓝图 §4.6，Phase 3）。
//
// 对齐 Pi RPC Commands 的语义分类，DDS 特有能力（undo/worktree/permissions/
// schedule/spawn）作为扩展命令加入。协议为 stdio JSONL：每行一个 JSON 对象。
// 分帧用 bufio.Scanner 按 LF 切行；Go 的 encoding/json 默认把 U+2028/U+2029
// 转义为 \u2028/\u2029，因此 LF 分帧不会踩到 Pi 记录的 U+2028 陷阱。
//
// 事件经 EventBus 的 RPC 适配器（rpcEventBus）翻译为 JSONL 事件行；核心
// AgentSession 不知道 RPC 存在，Wails 与 RPC 只是两个 EventBus 实现。

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// rpcRequest 一条 RPC 请求（客户端 → 服务端）。
type rpcRequest struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// rpcResponse 一条 RPC 响应（服务端 → 客户端）。
type rpcResponse struct {
	ID     int64  `json:"id"`
	OK     bool   `json:"ok"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

// rpcEvent 一条流式事件（服务端 → 客户端）。
type rpcEvent struct {
	Type    string `json:"type"`
	Event   string `json:"event"`
	Payload any    `json:"payload,omitempty"`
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
}

// newRPCServer 构造 RPC 服务器并把核心 EventBus 替换为 RPC 适配器。
func newRPCServer(in io.Reader, out io.Writer, cs *ChatService, store *SessionStore, ctx *AppContext) *rpcServer {
	s := &rpcServer{in: in, out: out, cs: cs, store: store, ctx: ctx}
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
func (s *rpcServer) Serve() error {
	scanner := bufio.NewScanner(s.in)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			s.writeJSON(rpcResponse{Error: fmt.Sprintf("请求解析失败: %v", err)})
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handle(req)
		}()
	}
	s.wg.Wait()
	return scanner.Err()
}

// handle 分派单条请求并写出响应。prompt 等流式命令在核心内经 EventBus 边跑边发事件。
func (s *rpcServer) handle(req rpcRequest) {
	var result any
	var err error
	switch req.Method {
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

	case "undo_to":
		var p struct {
			SessionID string `json:"session_id"`
			Keep      int    `json:"keep"`
		}
		if e := json.Unmarshal(req.Params, &p); e != nil {
			err = e
		} else {
			result, err = s.cs.UndoTo(p.SessionID, p.Keep)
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

	s.writeJSON(rpcResponse{ID: req.ID, OK: err == nil, Result: result, Error: errString(err)})
}

// rpcCommandList 返回本 RPC 服务支持的命令清单（对齐 Pi 的 get_commands 发现面）。
func rpcCommandList() []string {
	return []string{
		"prompt", "steer", "follow_up", "abort", "clear_queue",
		"get_state", "get_messages", "get_entries", "get_tree",
		"set_model", "set_thinking_level", "compact",
		"fork", "clone", "get_commands",
		"create_session", "list_sessions",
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
