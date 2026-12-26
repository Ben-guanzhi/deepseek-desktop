package main

// create_worktree 工具（D5 / DSH_ALIGNMENT_RC3，对齐 DSH `experimental-tool-worktree`）：
// 模型可为一个会话创建 Git worktree 并把后续工具的工作根切换过去。
//
// 与 DSH 的对齐与差异（如实）：
//   - DSH 的 create_worktree 从「本地 commit/branch/tag」创建并**改变会话工作目录**；
//     本项目的 worktree 绑定在会话上（resolveWorkRoot 已是唯一工作根切换点），
//     创建后同一会话的所有文件工具自动落在 worktree 内——语义等价，
//     「切换」由既有设施完成，无需第二个概念。
//   - 归属记录：WorktreeRegistry 持久化映射 + created_at（C4 的删除回收据其工作）。
//
// 降级（degrade-not-block，对齐 P5-4）：非 git 仓库 / 无 git / 空仓库 →
// Created=false + 中文原因，模型可继续在工作区原路径工作。

import (
	"context"
	"fmt"
)

// execCreateWorktree create_worktree 工具执行体。
// 参数：无必需（默认当前 HEAD）；base 可选（本地 branch/tag/commit 起点，不 fetch）。
func execCreateWorktree(ctx context.Context, call ToolCall, o toolExecOpts, workDir string) (string, error) {
	if o.sessionID == "" {
		return "", fmt.Errorf("create_worktree 需要会话标识")
	}
	base := argString(call.Arguments, "base")
	// ChatService.CreateWorktree 走 registry 全流程（幂等/降级/持久化）。
	// base 参数通过 registry 的 CreateWorktree 暂不支持自定义起点——
	// 本项目 CreateWorktree 以「当前分支为基线」创建（P5-4 语义）。
	// base 非默认时如实告知（不静默忽略）。
	if base != "" && base != "HEAD" {
		return "说明：本实现从会话工作区的当前分支创建 worktree（不支持指定 base，code=unsupported_base）。" +
			"如需从特定提交开始，请先用 bash 执行 git checkout/switch 到目标基线再重试。", nil
	}
	// 回调经 goalLifecycleRegistry 注入（与 goal lifecycle 同一模式）。
	if o.createWorktree == nil {
		return "", fmt.Errorf("create_worktree 未接入（非会话执行环境）")
	}
	res, err := o.createWorktree()
	if err != nil {
		return "错误：" + err.Error(), nil
	}
	if !res.Created {
		// 幂等分支（已存在复用）与降级分支（非 git/空仓库）都走这里——
		// 如实区分两种形态。
		if res.Info.Path != "" {
			return fmt.Sprintf(
				"worktree 已存在，直接复用（code=already_exists）。\n路径：%s\n分支：%s（基线 %s）\n\n本会话后续的文件工具都将以该目录为工作根。",
				res.Info.Path, res.Info.Branch, res.Info.BaseBranch), nil
		}
		code := res.Code
		if code == "" {
			code = "unsupported_environment"
		}
		return fmt.Sprintf("未创建 worktree（code=%s）：%s。已继续使用工作区原路径。", code, res.Reason), nil
	}
	info := res.Info
	return fmt.Sprintf(
		"worktree 已就绪。\n路径：%s\n分支：%s（基线 %s）\n\n"+
			"本会话后续的文件工具（read/write/edit/bash）都将以该目录为工作根；"+
			"改动与主工作区互相隔离。可用 bash 在此目录内 git commit，之后经工作树面板合并。",
		info.Path, info.Branch, info.BaseBranch), nil
}
