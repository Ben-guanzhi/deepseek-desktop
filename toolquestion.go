package main

// question 工具（A1，对齐 DSH `dsh-tool-ask-user` / OpenCode `question`）：
// 让模型**主动向用户提问**并把答案作为工具结果继续本轮——
// 此前模型只能「在回复文本里问」，用户答完要手动开新一轮。
//
// 复用三态确认的**同一通道**（request ID → channel 注册表 + tool:confirm 事件 +
// FIFO 队列串行），但语义完全不同：
//   - confirm：模型请求**许可**，答案 ∈ {once, always, reject}，走权限规则表；
//   - question：模型请求**信息**，答案是任意字符串（通常是选项编号或文本），
//     **不走权限规则表**（问用户不是危险操作），但也**计入确认队列串行**
//     （一次只问一个，不与 confirm 交错弹框）。
//
// 超时语义（吸收 DSH ask_user 的 timed wait）：timeout 参数为正整数秒；
// 超时/取消/无 UI 时返回明确的降级说明给模型（fail informative 而非 fail closed——
// 模型应知道「用户没回答」从而自行决策，而不是把「拒绝」误读为否定答案）。
//
// degrade-not-block：无 UI（测试/无窗口）时立即返回降级说明，不阻塞轮次。

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// questionTable 待回答的提问（请求 ID → 答案 channel）。
// Phase 6 收编单例：可注册进 AppContext，经工具链透传，取代全局旁路。
// 与 toolConfirmTable 结构相同但独立——两者的回填 API 不同
// （choice 串 vs 自由文本），共用会让回填语义纠缠。
type questionTable struct {
	mu      sync.Mutex
	pending map[string]chan string
}

// questionRegistry 全局默认实例（作为 AppContext 注册的默认值；测试用）。
var questionRegistry = &questionTable{}

// register 登记一个待回答提问。
func (t *questionTable) register(id string, ch chan string) {
	t.mu.Lock()
	if t.pending == nil {
		t.pending = map[string]chan string{}
	}
	t.pending[id] = ch
	t.mu.Unlock()
}

// delete 撤销一个待回答提问。
func (t *questionTable) delete(id string) {
	t.mu.Lock()
	delete(t.pending, id)
	t.mu.Unlock()
}

// respond 回填用户回答（无对应提问时忽略）。
func (t *questionTable) respond(id, answer string) {
	t.mu.Lock()
	ch := t.pending[id]
	if ch != nil {
		delete(t.pending, id)
	}
	t.mu.Unlock()
	if ch != nil {
		select {
		case ch <- answer:
		default:
		}
	}
}

// questionRequest 提问负载（question:ask 事件）。
type questionRequest struct {
	ID        string   `json:"id"`
	SessionID string   `json:"sessionID,omitempty"`
	Question  string   `json:"question"`
	Choices   []string `json:"choices,omitempty"` // 非空时前端渲染为按钮组
	Timeout   int      `json:"timeout"`           // 秒；前端可显示倒计时
}

// questionAnswer 用户回答负载（question:answer 事件回填）。
type questionAnswer struct {
	ID     string `json:"id"`
	Answer string `json:"answer"`
}

// askQuestionCtx 发起提问并等待用户回答。
// 返回：用户的回答文本；超时/取消/无 UI 返回降级说明（含原因），绝不返回空串。
func askQuestionCtx(ctx context.Context, questions *questionTable, sessionID, question string, choices []string, timeoutSec int) string {
	if questions == nil {
		questions = questionRegistry
	}
	if strings.TrimSpace(question) == "" {
		return "错误：问题内容为空，无法向用户提问。"
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "用户没有回答（会话已取消）。请基于已有信息继续，或稍后再次询问。"
	}
	// timeout 兜底：-1 = 不限（仍受 ctx 生命周期约束）；<=0 或超上限回退默认 120s
	if timeoutSec == 0 || timeoutSec < -1 || timeoutSec > 2147483 {
		timeoutSec = 120
	}
	id, err := genID()
	if err != nil {
		return "错误：无法生成提问标识。"
	}
	ch := make(chan string, 1)
	questions.register(id, ch)
	defer questions.delete(id)

	app := application.Get()
	if app == nil {
		return "用户没有回答（当前无交互界面）。请基于已有信息继续。"
	}
	app.Event.Emit("question:ask", questionRequest{
		ID: id, SessionID: sessionID, Question: question, Choices: choices, Timeout: timeoutSec,
	})

	// timeoutSec == -1 表示不限时（仍受 ctx 约束）；否则定时降级
	var timerC <-chan time.Time
	if timeoutSec > 0 {
		timer := time.NewTimer(time.Duration(timeoutSec) * time.Second)
		defer timer.Stop()
		timerC = timer.C
	}
	select {
	case ans := <-ch:
		ans = strings.TrimSpace(ans)
		if ans == "" {
			return "用户没有给出有效回答。请基于已有信息继续，或换一种问法。"
		}
		return "用户回答：" + ans
	case <-timerC:
		return fmt.Sprintf("用户在 %d 秒内未回答。请基于已有信息继续，或稍后再次询问。", timeoutSec)
	case <-ctx.Done():
		return "用户没有回答（会话已取消）。请基于已有信息继续。"
	}
}

// RespondQuestionAnswer 前端回填用户回答（Wails 绑定）。
func (c *ChatService) RespondQuestionAnswer(id, answer string) {
	c.questions().respond(id, answer)
}

// execQuestion question 工具的执行体。
// 参数：question（必需）、choices（可选，选择题）、timeout（可选，秒；-1 = 不限）。
// workDir 参数未用：question 不触文件系统——签名与其它 exec* 对齐以复用分派。
func execQuestion(ctx context.Context, call ToolCall, sessionID string, questions *questionTable) (string, error) {
	question := argString(call.Arguments, "question")
	// choices 支持 ["A", "B"] 与 "A | B"（模型偶尔给字符串）
	var choices []string
	if raw, ok := call.Arguments["choices"]; ok {
		if arr, ok := raw.([]any); ok {
			for _, v := range arr {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					choices = append(choices, strings.TrimSpace(s))
				}
			}
		} else if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
			choices = splitSkillList(s)
		}
	}
	timeout := int(argInt(call.Arguments, "timeout"))
	answer := askQuestionCtx(ctx, questions, sessionID, question, choices, timeout)
	// 结果带前缀标记，便于模型区分「用户的选择」与「系统降级说明」
	if strings.HasPrefix(answer, "用户回答：") {
		if len(choices) > 0 {
			return answer + "\n\n（用户从选项中作了选择；请按所选方向继续。）", nil
		}
		return answer, nil
	}
	return answer, nil
}
