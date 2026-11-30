package main

// present 交付物声明工具（D7 / DSH_ALIGNMENT_RC3，对齐 DSH `dsh-tool-present`）。
//
// 模型用它**显式声明**本轮的最终交付文件（记录路径 + 可选描述，不复制内容）；
// 前端把交付物渲染为可点击卡片（默认应用打开）。声明随 assistant 消息持久化
// （diffs 同款通道），重启后仍可查看。
//
// 与 DSH 的对齐（README 原文语义）：
//   - "records paths and optional descriptions without copying file contents"——只记录不复制；
//   - 路径经 containment 校验（会话工作区内）——DSH 校验 Session cwd，本项目校验
//     workDir（worktree 感知，等价）；
//   - 文件必须已存在（present 是「交付」不是「许诺」）。
//
// 存储：随 assistant 消息的 deliverables_json 字段（schema v17）。
// 通道与 diffs_json 一致（AppendMessageFull 已有先例）。

import (
	"fmt"
	"os"
	"strings"
)

// Deliverable 一条交付声明。
type Deliverable struct {
	Path        string `json:"path"`
	Description string `json:"description,omitempty"`
}

// execPresent present 工具执行体。
// 参数：files = [{path, description?}, ...]。
// 校验：containment（workDir 内）+ 存在性。全部通过 → 返回确认文本；
// 路径与 diff 走同一 deliverables 通道持久化（经 onDeliverable 回调）。
func execPresent(call ToolCall, o toolExecOpts, workDir string) (string, error) {
	if o.onDeliverables == nil {
		return "", fmt.Errorf("present 未接入（非会话执行环境）")
	}
	raw, ok := call.Arguments["files"]
	if !ok {
		return "", fmt.Errorf("present 缺少 files 参数")
	}
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		return "", fmt.Errorf("present 的 files 必须是非空数组")
	}
	var out []Deliverable
	var lines []string
	for i, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			return "", fmt.Errorf("present 的 files[%d] 不是对象", i)
		}
		p := argString(m, "path")
		desc := argString(m, "description")
		if p == "" {
			return "", fmt.Errorf("present 的 files[%d].path 为空", i)
		}
		resolved := resolveToolPath(workDir, p)
		if resolved == "" {
			return fmt.Sprintf("错误（路径越界）：files[%d] 只能声明工作区内的文件（收到 %q）。", i, p), nil
		}
		if info, serr := os.Stat(resolved); serr != nil || info.IsDir() {
			return fmt.Sprintf("错误：files[%d] 的 %s 不存在或是目录——present 只声明已存在的文件。", i, resolved), nil
		}
		out = append(out, Deliverable{Path: resolved, Description: desc})
		lines = append(lines, "  "+resolved+descSuffix(desc))
	}
	o.onDeliverables(out)
	return fmt.Sprintf("已声明 %d 个交付文件（随回复持久化，用户可从卡片打开）：\n%s",
		len(out), strings.Join(lines, "\n")), nil
}

// descSuffix 描述后缀（列表展示用）。
func descSuffix(desc string) string {
	if desc == "" {
		return ""
	}
	return " — " + desc
}
