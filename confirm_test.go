package main

// P15 回归测试：三态确认逻辑的 Go 侧行为
//
// 备注：P3-1 的 `always` 从 UI 到达的路径（先有 tool_call，再通过 ConfirmDialog
// 发送三态）无法在 CI 中通过无害的模型触发，因此单测只验证此 Go 侧的行为——
// 1. `rejectPendingFor` 闲置时不 panic
// 2. `AddAllow` 按规则表承诺生效，且后续 `Evaluate` 放行

import (
	"context"
	"testing"
)

func TestConfirmRejectPendingForIdle(t *testing.T) {
	cs := NewChatService(NewAppContext())
	// 没有独立的请求（同一轮没有三个工具并行调用时）：不应 panic
	cs.rejectPendingFor("")
}

func TestConfirmAlwaysRuleWritten(t *testing.T) {
	isolatedHome(t)
	cs := NewChatService(NewAppContext())
	if err := cs.perms.AddAllow(ActionShell, "echo *"); err != nil {
		t.Fatalf("AddAllow: %v", err)
	}
	rules := cs.perms.Rules()
	if len(rules) != 1 {
		t.Fatalf("AddAllow should create 1 rule, got %d", len(rules))
	}
	if rules[0].Effect != EffectAllow {
		t.Fatalf("effect should be allow, got %q", rules[0].Effect)
	}
	// 评估应放行
	if got := cs.perms.Evaluate(ActionShell, "echo hello"); got != EffectAllow {
		t.Fatalf("echo hello should be allowed, got %q", got)
	}
	// 确认函数应使用该规则
	_ = cs.confirmFuncCtx()
	got := cs.confirmFuncCtx()(context.Background(), "bash", "echo hello")
	if got != true {
		t.Fatalf("allow rule should make confirm return true, got %v", got)
	}
}

// TestConfirmAllowShortCircuitsWithoutUI 钉住「allow 规则短路、不弹框」这一语义，
// 并且把 ask 与 allow 的判别做成显式对照。
//
// 为什么这样写能证明短路：测试环境没有 Wails application（`application.Get() == nil`），
// 因此 `requestToolConfirmCtx` 必然走「无 UI → reject」分支返回 false。
// 于是：
//   - 无规则（ask）→ confirm 返回 false（等价于弹框后拒绝）；
//   - 有 allow 规则   → confirm 返回 true，且**不可能**来自弹框（弹框恒 false）。
//
// 也就是说 true 只可能来自规则短路——这正是「总是允许后不再打扰用户」的核心承诺。
func TestConfirmAllowShortCircuitsWithoutUI(t *testing.T) {
	isolatedHome(t)
	cs := NewChatService(NewAppContext())

	// 1) 无规则：默认 ask，无 UI 时等价于拒绝。
	if got := cs.confirmFuncCtx()(context.Background(), "bash", "echo hi"); got != false {
		t.Fatalf("无规则(ask)且无 UI 时应 fail-closed 返回 false，得到 %v", got)
	}

	// 2) 写入 allow 规则后应直接放行（不再走弹框）。
	if err := cs.perms.AddAllow(ActionShell, "echo hi"); err != nil {
		t.Fatalf("AddAllow: %v", err)
	}
	if got := cs.confirmFuncCtx()(context.Background(), "bash", "echo hi"); got != true {
		t.Fatalf("allow 规则应短路放行返回 true，得到 %v", got)
	}

	// 3) 规则是按资源精确匹配的：换个命令仍应 ask（→ 无 UI 时 false）。
	if got := cs.confirmFuncCtx()(context.Background(), "bash", "echo other"); got != false {
		t.Fatalf("未被 allow 覆盖的其他命令应仍需确认，得到 %v", got)
	}
}

// TestConfirmCompoundCommandNeedsAllSubcommandsAllowed 钉住 shell 复合命令的
// 「全部子命令都被 allow 才免弹框」语义（否则整条仍需确认）。
// 这条语义在 2026-11-10 实机验证中被真实触发过：模型发出
// `pwd && ls -la && git status`，即使 `git status` 已 allow，仍会弹框，
// 因为 `pwd` / `ls -la` 尚未授权——这是**正确**的失败方向（宁可多问）。
func TestConfirmCompoundCommandNeedsAllSubcommandsAllowed(t *testing.T) {
	isolatedHome(t)
	cs := NewChatService(NewAppContext())

	if err := cs.perms.AddAllow(ActionShell, "git status"); err != nil {
		t.Fatalf("AddAllow: %v", err)
	}
	// 只授权了 git status：复合命令里还有 pwd → 仍需确认（无 UI → false）。
	if got := cs.confirmFuncCtx()(context.Background(), "bash", "pwd && git status"); got != false {
		t.Fatalf("子命令未全部授权时应仍需确认，得到 %v", got)
	}
	// 补齐剩余子命令后，整条复合命令免弹框。
	if err := cs.perms.AddAllow(ActionShell, "pwd"); err != nil {
		t.Fatalf("AddAllow pwd: %v", err)
	}
	if got := cs.confirmFuncCtx()(context.Background(), "bash", "pwd && git status"); got != true {
		t.Fatalf("全部子命令授权后复合命令应放行，得到 %v", got)
	}
}
