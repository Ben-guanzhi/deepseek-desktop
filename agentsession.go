package main

// agentsession.go — AgentSession 的 run 循环（蓝图 §4.1，Phase 2）。
//
// 本文件承载从 ChatService.streamChat 迁移而来的运行循环：核心只经 EventBus
// 发出类型化 Event，不再直接依赖 Wails application；assistant 消息落库职责移回
// 核心（修复 P47：子代理无前端时结果恒为空）。Runtime Services（runs/hooks/mcp/
// plugins/goal/worktree/确认门禁）经 svc 注入。

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
)

// emit 经核心 EventBus 发出一个会话域事件（Wails 适配器负责翻译，核心不知 Wails）。
func (s *AgentSession) emit(ev Event) {
	if s.core != nil && s.core.Bus != nil {
		s.core.Bus.Emit(ev)
	}
}

// Prompt 执行一轮会话运行（对应蓝图 AgentSession.Prompt 的核心职责）。
// ctx 为设置作用域上下文（可为隔离层），sessionID 为空表示无存储会话的临时运行。
func (s *AgentSession) Prompt(ctx *AppContext, sessionID string, messages []ChatMessage, reasoningEffort, workspacePath string) error {
	c := s.svc

	// goal 续跑（D1）：messages 为空 + 该会话有 active 且 armed 的目标 →
	// 合法的自动续跑请求——上下文照常从 store 构建，`<goal_round>` 提示由
	// buildConversation 注入。无目标时仍拒绝空消息（普通发送必须有内容）。
	goalFollowup := false
	if len(messages) == 0 && sessionID != "" {
		if g, err := c.mustSessionStore().GetGoal(sessionID); err == nil && g != nil &&
			g.Phase == GoalPhaseActive && c.isGoalArmed(sessionID) {
			goalFollowup = true
			messages = nil
		}
	}
	if len(messages) == 0 && !goalFollowup {
		return fmt.Errorf("消息列表为空")
	}

	// 每次生成使用可取消的上下文：StopChat（前端「停止」按钮）或应用关闭时可中断
	// 内置 HTTP 流式请求与 Pi 子进程，避免残留请求/孤儿进程。
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// P4：按会话登记运行。同一会话重复发起 → 明确错误；并发超限 → 排队（可取消）。
	if err := c.runs.Begin(runCtx, sessionID, cancel); err != nil {
		return err
	}
	defer c.runs.End(sessionID)

	// K2：运行态广播——后端发起的轮次（goal 自动续跑）不经前端 sendPayload，
	// 不广播会让 composer 显示"可输入"（发送被 RunRegistry 拒）、停止按钮消失。
	// source 区分触发方：goal 续跑 vs 用户发送。
	goalFollowupSource := "user"
	if goalFollowup {
		goalFollowupSource = "goal"
	}
	s.emit(Event{Type: "chat:running", Payload: RunningEvent{SessionID: sessionID, Running: true, Source: goalFollowupSource}})
	defer s.emit(Event{Type: "chat:running", Payload: RunningEvent{SessionID: sessionID, Running: false, Source: goalFollowupSource}})

	// P0-4：清掉上一轮残留 usage，保证 GetLastUsage 只反映本轮。
	c.clearLastUsage(sessionID)

	// P5-4：worktree 隔离。若该会话已分配 worktree，工具的工作根切换到
	// worktree 目录——其它会话的改动在同一仓库的不同工作区，互不覆盖。
	workRoot := c.resolveWorkRoot(sessionID, workspacePath)
	// D1/D5：注册本会话的工具生命周期回调（幂等覆盖；workRoot 供 worktree 创建）。
	c.registerGoalLifecycle(sessionID, workRoot)

	// assistant 落库累积器（核心职责，Phase 2 移回核心）。
	var assistantContent strings.Builder
	var assistantReasoning strings.Builder
	var assistantDiffs []ToolDiff
	var assistantUsage *usageInfo

	// agent:settled 是「不会再有自动工作」的权威信号（Pi 语义：agent_end 之后仍可能有
	// 重试/溢出恢复/压缩重试/排队）。用 defer 保证任何退出路径恰好发一次。
	// runStarted=false 时（如缺少 API Key 的早期校验失败）不发 settled——
	// 那时根本没开始一轮运行，前端也没进入「生成中」。
	runStarted := false
	settledAborted := false
	defer func() {
		if runStarted {
			// 核心落库（修复 P47）：assistant 消息由核心持久化，前端只做渲染缓存。
			s.persistAssistant(sessionID, assistantContent.String(), assistantReasoning.String(), assistantDiffs, assistantUsage, "")
			s.emit(Event{Type: "agent:settled", Payload: AgentSettledEvent{SessionID: sessionID, Aborted: settledAborted}})
			// D3：本轮结束清空重复调用窗口（新的一轮语境重置）
			c.repeatTracker().clear(sessionID)
			// 审计 C8：本轮结束，清空「超限跳过快照」的会话级记录——
			// 新一轮的快照集合重新开始，旧记录不再属于当前语境。
			if store, serr := c.sessionStore(); serr == nil {
				store.clearSkippedOverlimit(sessionID)
			}
			// D1：目标驱动——armed + active 时推进轮次并自动续跑
			//（blocked/上限耗尽 → 解除续跑并经 emit 通知前端）。
			c.driveGoalAfterSettled(sessionID, func(kind, msg string) {
				if kind == "goal" {
					s.emit(Event{Type: "chat:error", Payload: msg})
				}
			})
		}
	}()

	settingsSvc, err := c.settingsService(ctx)
	if err != nil {
		return err
	}
	// B3：项目级 config.jsonc 合并（详见 streamChat 原注释，行为不变）。
	settingsSvc = wrapProjectSettings(settingsSvc, workRoot)
	settings := settingsSvc.GetSettings()
	// C2：外部插件配置随每轮同步。
	if c.plugins != nil {
		c.plugins.SetConfigs(settings.ExternalPlugins)
	}

	// 可选的本机 Pi CLI 子进程模式：由 Pi 自带模型配置与工具执行，输出经事件回传。
	// 该模式不需要本应用的 API Key/网关，也不再走下面的内置工具循环。
	if settings.UsePiCLI {
		runStarted = true // 子进程即将启动 → 产生了一次真实运行
		err := s.svc.streamViaPi(runCtx, settings, messages, workRoot, func(delta, reasoning string) {
			if delta != "" {
				assistantContent.WriteString(delta)
				s.emit(Event{Type: "chat:delta", Payload: chatDelta{Delta: delta, SessionID: sessionID}})
			}
			if reasoning != "" {
				assistantReasoning.WriteString(reasoning)
				s.emit(Event{Type: "chat:reasoning", Payload: chatDelta{Delta: reasoning, SessionID: sessionID}})
			}
		})
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				settledAborted = true
				s.emit(Event{Type: "chat:done", Payload: ""})
				return nil
			}
			s.emit(Event{Type: "chat:error", Payload: err.Error()})
			return err
		}
		s.emit(Event{Type: "chat:done", Payload: ""})
		return nil
	}

	// 解析生效端点：网关可用时（UseGateway 且探测成功）走 DSH 本地 OpenAI 网关，
	// 否则回退直连 DeepSeek API（行为向后兼容）。
	baseURL, apiKey, viaGateway := resolveChatEndpointFor(settingsSvc)
	// 匿名网关（无 API Key）是合法部署：网关自身接受匿名请求。
	// 仅当回退到直连模式时才要求本地 API Key。
	if apiKey == "" && !viaGateway {
		return fmt.Errorf("尚未配置 API Key，请先在设置中填写")
	}

	// ── 上下文构建（P0-2）──
	// 优先从会话存储构建：它会应用 context_edit（P0-1）与 compaction（P0-2），
	// 使「发给模型的上下文」与「本地历史」解耦——长会话才能持续工作。
	contextSource := messages
	if sessionID != "" {
		if store, serr := c.sessionStore(); serr == nil {
			if view, verr := store.contextView(sessionID); verr == nil {
				if len(view.Entries) >= len(messages) {
					// ── A8：压缩的第 0 级——确定性修剪（不调 LLM）──
					prunedMsgs, _ := c.applyLevelZeroPruning(view.contextMessages(), settings)
					// 自动压缩：达到阈值则先摘要再发送；失败仅降级，不阻塞本轮。
					if settings.CompactionEnabled && needsLevelOneCompaction(prunedMsgs, settings) {
						if out, cerr := c.compactContext(sessionID, "threshold", baseURL, apiKey, settings.Model, settings, false); cerr != nil {
							logCompactionFailure("threshold", cerr)
						} else if out.Compacted {
							log.Printf("上下文压缩完成：%d → %d tokens，保留 %d 条消息",
								out.TokensBefore, out.TokensAfter, out.MessagesKept)
							if view2, verr2 := store.contextView(sessionID); verr2 == nil {
								view = view2
							}
						}
					}
					contextSource = prunedMsgs
				}
			}
		}
	}

	// 组装一次请求所需的 reqMessage（工具指引 + AGENTS.md 项目指引 + 上下文源）。
	buildConversation := func() ([]reqMessage, error) {
		// Phase 4：系统提示组装收敛到 ResourceLoader.SystemPrompt 唯一函数。
		// AGENTS/globs 与 skills 与 UseTools 无关（P29/P41 教训），由该函数固定顺序保证。
		var systemMsgs []ChatMessage
		if s.core != nil && s.core.Resources != nil {
			systemMsgs = s.core.Resources.SystemPrompt(SystemPromptRequest{
				WorkRoot:     workRoot,
				Globs:        settings.InstructionGlobs,
				UseTools:     settings.UseTools,
				PlanGuidance: c.sessionPlanGuidance(sessionID),
			})
		}
		msgs := append(systemMsgs, contextSource...)
		if gp := c.maybeAppendGoalPrompt(sessionID, ""); gp != "" {
			msgs = append(msgs, ChatMessage{Role: "system", Content: gp})
		}
		msgs = applyPromptHooks(runCtx, c.hookDispatcher(), sessionID, msgs)
		return buildReqMessages(msgs)
	}

	// 构建工具集（P5-2）：内置工具 + 已同步的 MCP 工具（`<server>_<tool>`）。
	isChildSession := false
	if store := c.mustSessionStore(); store != nil && sessionID != "" {
		if p, perr := store.ParentSessionID(sessionID); perr == nil && p != "" {
			isChildSession = true
		}
	}
	var tools []map[string]any
	if settings.UseTools {
		tools = ToolDefinition()
		if settings.CodeModeEnabled {
			tools = append(tools, toolFunction("codemode",
				"用 JavaScript 编写一段程序，在一次调用里完成多个工具操作。可用 tools.call(name, args) 调单个工具、tools.callAll 并行调多个、tools.list() 查可用工具；用 console.log 输出；最后 return 一个字符串作为结果。脚本在沙箱内运行：只有 tools 与 console，没有文件/网络访问——所有副作用仍走工具层（权限确认、快照、输出上限）。",
				map[string]any{"code": toolParam("string", "完整的 JS 脚本（可用 ```js 围栏包裹）")}, []string{"code"}))
		}
		if settings.SubagentEnabled && !isChildSession {
			tools = append(tools,
				toolFunction("spawn_agent", "【派生子代理】创建一个后台子代理会话去完成指定任务，立即返回子会话 ID（不阻塞）。子代理是完整会话，可用 worktree 隔离（默认开）。用 agent_status 查进度、agent_result 取结果。父会话可继续对话。",
					map[string]any{"prompt": toolParam("string", "子代理要完成的任务（具体、可验证）"), "worktree": toolParam("boolean", "是否启用 worktree 文件隔离（默认 true）")}, []string{"prompt"}),
				toolFunction("agent_status", "查询子代理状态（运行中/已完成/失败/已取消）。",
					map[string]any{"id": toolParam("string", "spawn_agent 返回的子会话 ID")}, []string{"id"}),
				toolFunction("agent_result", "取子代理的最终结果文本（未结束时返回当前状态，不阻塞）。",
					map[string]any{"id": toolParam("string", "子会话 ID")}, []string{"id"}),
			)
		}
		if settings.TeamEnabled && !isChildSession {
			tools = append(tools,
				toolFunction("team_create", "【创建 agent 团队】把多个独立任务交给一组并行子代理，它们共享同一个目标，各自独立工作。立即返回 team ID（不阻塞）；用 team_status 查进度、team_results 取汇总（按任务顺序）。",
					map[string]any{
						"goal": toolParam("string", "团队共享目标（所有成员都会看到）"),
						"tasks": map[string]any{
							"type": "array", "description": "成员任务列表，最多 8 个；按此顺序汇总",
							"items": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"label":  toolParam("string", "成员简称（如「前端」「后端」，留空自动编号）"),
									"prompt": toolParam("string", "该成员要完成的具体任务"),
								},
								"required": []string{"prompt"},
							},
						},
					}, []string{"goal", "tasks"}),
				toolFunction("team_status", "查团队进度：每个成员的状态与当前运行数。",
					map[string]any{"id": toolParam("string", "team_create 返回的 team ID")}, []string{"id"}),
				toolFunction("team_results", "取团队汇总：各成员的结果按任务顺序排列。未全部结束则返回当前状态（不阻塞）。",
					map[string]any{"id": toolParam("string", "team ID")}, []string{"id"}),
				toolFunction("team_cancel", "取消团队：停止仍在运行或等待中的成员，已完成成员的结果保留。",
					map[string]any{"id": toolParam("string", "team ID")}, []string{"id"}),
			)
		}
		if settings.JobEnabled {
			tools = append(tools,
				toolFunction("schedule_create", "【登记定时任务】到点后把任务内容作为一条消息发进当前会话并执行（结果留在会话历史里，用户回来直接看）。",
					map[string]any{
						"prompt":          toolParam("string", "到点要执行的任务内容（会作为消息发进当前会话）"),
						"kind":            toolParam("string", "触发类型：once / daily / interval。缺省 once"),
						"name":            toolParam("string", "任务简称（列表里显示用，可留空）"),
						"hour":            toolParam("integer", "daily 专用：小时 0-23"),
						"minute":          toolParam("integer", "daily 专用：分钟 0-59"),
						"intervalMinutes": toolParam("integer", "interval 专用：间隔分钟数 >=1"),
						"runAtMs":         toolParam("number", "once 专用：触发的 Unix 毫秒时间戳"),
						"delayMinutes":    toolParam("integer", "once 专用：N 分钟后触发"),
						"maxRuns":         toolParam("integer", "最多触发次数（达到后自动停用；不限就别传）"),
					}, []string{"prompt"}),
				toolFunction("schedule_list", "列出当前会话的全部定时任务（含下次触发时间）。", map[string]any{}, nil),
				toolFunction("schedule_cancel", "停用一个定时任务（记录保留，可恢复）。",
					map[string]any{"id": toolParam("string", "任务 ID（schedule_list 里取）")}, []string{"id"}),
				toolFunction("schedule_resume", "重新启用一个已停用的定时任务。",
					map[string]any{"id": toolParam("string", "任务 ID")}, []string{"id"}),
				toolFunction("schedule_delete", "彻底删除一个定时任务。",
					map[string]any{"id": toolParam("string", "任务 ID")}, []string{"id"}),
			)
		}
		if store := c.mustSessionStore(); store != nil && sessionID != "" {
			if on, gerr := planModeOf(store.db, sessionID); gerr == nil && on {
				tools = append(tools, toolFunction("exit_plan_mode",
					"【仅计划模式】提交完整计划供用户审阅。批准后退出计划模式并开始执行；用户可要求继续修改（反馈会回到本工具结果）。计划须为 markdown 且以 # 标题开头。",
					map[string]any{"plan": toolParam("string", "完整计划（markdown，以 # 标题开头）")}, []string{"plan"}))
			}
		}
		if c.mcp != nil {
			c.mcp.Sync(runCtx)
			tools = append(tools, c.mcp.ToolDefinitions(runCtx)...)
		}
	}
	conversation, err := buildConversation()
	if err != nil {
		return err
	}

	// 每轮流式请求：返回待执行的工具调用（若有）与是否终止。
	// 核心经 streamModel（dsh 宿主 pre-step + streamModelCore）调用，回调累积 assistant
	// 并经 EventBus 发出 delta/reasoning/usage。
	streamer := func(conv []reqMessage) ([]*ToolCall, bool, error) {
		return s.svc.streamModel(runCtx, sessionID, baseURL, apiKey, settings.Model, reasoningEffort, conv, tools,
			func(delta, reasoning string) {
				if delta != "" {
					assistantContent.WriteString(delta)
					s.emit(Event{Type: "chat:delta", Payload: chatDelta{Delta: delta, SessionID: sessionID}})
					// P3-1（DSH 插件宿主桥）：llm/stream 观察型转发（行为不变）。
					if exec, hErr := getDshPluginHost(runCtx); hErr == nil {
						exec.EmitAsync("llm/stream", map[string]any{
							"sessionID": sessionID, "delta": delta, "model": settings.Model,
						})
					}
				}
				if reasoning != "" {
					assistantReasoning.WriteString(reasoning)
					s.emit(Event{Type: "chat:reasoning", Payload: chatDelta{Delta: reasoning, SessionID: sessionID}})
				}
			},
			func(u *usageInfo) {
				assistantUsage = u
				if u != nil {
					s.emit(Event{Type: "chat:usage", Payload: ChatUsageEvent{SessionID: sessionID, Usage: *u}})
				}
			},
		)
	}

	// 工具生命周期观察者（P0-3）：把 start/update/diff/end 经 EventBus 发出；
	// 同时累积 diff（随 assistant 落库）并统计已执行工具数（重试安全闸门）。
	retrySt := &retryState{}
	observer := func(ev ToolEvent) {
		switch ev.Kind {
		case "start":
			retrySt.toolsRun++
			s.emit(Event{Type: "tool:start", Payload: ToolStartEvent{
				SessionID: sessionID, CallID: ev.Call.ID, Tool: ev.Call.Name, Detail: ev.Detail, Seq: ev.Seq,
			}})
		case "update":
			s.emit(Event{Type: "tool:update", Payload: ToolUpdateEvent{
				SessionID: sessionID, CallID: ev.Call.ID, Partial: ev.Partial, ElapsedMS: ev.Elapsed.Milliseconds(),
			}})
		case "diff":
			if ev.Diff != nil {
				assistantDiffs = append(assistantDiffs, *ev.Diff)
				s.emit(Event{Type: "tool:diff", Payload: ToolDiffEvent{SessionID: sessionID, CallID: ev.Call.ID, Diff: *ev.Diff}})
			}
		case "end":
			s.emit(Event{Type: "tool:end", Payload: ToolEndEvent{
				SessionID: sessionID, CallID: ev.Call.ID, Tool: ev.Call.Name,
				IsError: ev.Err != nil, Rejected: ev.Rejected,
				DurationMS: ev.Elapsed.Milliseconds(), Bytes: len(ev.Result),
			}})
		}
	}

	// P2-2：为本轮创建快照记录器（turn = 已有 assistant 消息数）。
	var snapSinks []SnapshotSink
	if sessionID != "" {
		if store, serr := c.sessionStore(); serr == nil {
			turn := 0
			if view, verr := store.contextView(sessionID); verr == nil {
				for _, e := range view.Entries {
					if e.Role == "assistant" {
						turn++
					}
				}
			}
			rec := NewSnapshotRecorder(store, sessionID, workRoot, turn)
			snapSinks = []SnapshotSink{func(path string, existed bool, content []byte, mode os.FileMode) {
				_ = rec.Capture(path, existed, content, mode)
			}}
		}
	}

	// 预检已通过，即将发起第一次模型请求 → 从此算「一轮真实运行」。
	runStarted = true

	// P5-1：session_start 钩子。
	c.dispatchHook(runCtx, HookSessionStart, &HookEvent{SessionID: sessionID})

	// 重试退避走本服务的 Clock（SimulatedClock 注入时可确定性推进）与关联随机源。
	retryOpts := []retryOpt{withRetryClock(c.clock())}
	if sc, ok := c.clock().(*SimulatedClock); ok {
		retryOpts = append(retryOpts, withRetryRand(sc.RandFloat64))
	}

	// 首轮：对可安全重试的 provider 错误做指数退避重试；工具一旦执行过就绝不重跑。
	loopErr := runTurnWithRetry(runCtx, func() error {
		_, err := runToolLoopObserved(runCtx, sessionID, c.mustSessionStore(), c.mcpSource(), c.mutationQueues(), c.goalLifecycles(), c.repeatTracker(), c.planReviews(), c.questions(), c.scheduler(), c.subagents(), conversation, streamer, c.confirmFuncCtx(), workRoot, observer, c.hookDispatcher(), snapSinks...)
		return err
	}, retrySt, settings, s.core.Bus, sessionID, retryOpts...)

	// 溢出恢复：provider 报「超上下文」时压缩一次并重试（Pi 的 compact-and-retry 一次）。
	if loopErr != nil && sessionID != "" && settings.CompactionEnabled && isContextOverflow(loopErr.Error()) {
		if out, cerr := c.compactContext(sessionID, "overflow", baseURL, apiKey, settings.Model, settings, true); cerr != nil {
			logCompactionFailure("overflow", cerr)
		} else if out.Compacted {
			log.Printf("上下文溢出恢复：压缩 %d → %d tokens 后重试一次", out.TokensBefore, out.TokensAfter)
			if store, serr := c.sessionStore(); serr == nil {
				if view, verr := store.contextView(sessionID); verr == nil {
					contextSource = view.contextMessages()
					if conv2, berr := buildConversation(); berr == nil {
						loopErr = runTurnWithRetry(runCtx, func() error {
							_, err := runToolLoopObserved(runCtx, sessionID, c.mustSessionStore(), c.mcpSource(), c.mutationQueues(), c.goalLifecycles(), c.repeatTracker(), c.planReviews(), c.questions(), c.scheduler(), c.subagents(), conv2, streamer, c.confirmFuncCtx(), workRoot, observer, c.hookDispatcher(), snapSinks...)
							return err
						}, retrySt, settings, s.core.Bus, sessionID, retryOpts...)
					}
				}
			}
		}
	}

	// P5-1：turn_end 钩子。
	c.dispatchHook(runCtx, HookTurnEnd, &HookEvent{SessionID: sessionID})

	if loopErr != nil {
		if errors.Is(loopErr, context.Canceled) || errors.Is(loopErr, context.DeadlineExceeded) {
			// 用户主动停止：按正常结束处理，保留已生成的部分内容（核心已落库）。
			settledAborted = true
			s.emit(Event{Type: "chat:done", Payload: ""})
			return nil
		}
		s.emit(Event{Type: "chat:error", Payload: loopErr.Error()})
		return loopErr
	}
	s.emit(Event{Type: "chat:done", Payload: ""})
	return nil
}

// persistAssistant 把本轮累积的 assistant 内容/推理/diff/usage 落库（核心职责）。
// model 用于 usage 金额估算；无内容时不落库。
func (s *AgentSession) persistAssistant(sessionID, content, reasoning string, diffs []ToolDiff, usage *usageInfo, model string) {
	if sessionID == "" || (content == "" && reasoning == "") {
		return
	}
	if s.core == nil || s.core.Store == nil {
		return
	}
	if usage != nil {
		annotateUsageCost(model, usage)
		s.svc.recordUsage(sessionID, usage)
	}
	store := s.core.Store
	if err := store.AppendMessageFull(sessionID, "assistant", content, reasoning, nil, diffs, usage, false); err != nil {
		log.Printf("assistant 落库失败: %v", err)
	}
}
