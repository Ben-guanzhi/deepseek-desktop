package main

// 工具改动 Diff（ROADMAP P1-4）。
//
// 动机：coding agent 的交付物是「对代码库的实际改动」，用户必须能**看到改了什么**。
// 此前 write/edit 只返回一行 "Successfully wrote to ..."，改动完全不可评审。
//
// 对齐 OpenCode desktop 的 diff review：逐处红/绿行 + 行号。
// 与 OpenCode 的差异：OpenCode 用 @pierre/diffs 做富交互（可逐行评论）；
// 本项目先用自实现的行级 LCS + 可折叠渲染，够用于评审，且不引入前端 diff 依赖。
//
// 算法：先裁掉公共前缀/后缀（典型编辑只差几行，裁剪后 DP 规模极小），
// 再对中间段做 LCS。中间段过大时退化为「仅统计」，避免大文件把内存/CPU 打爆。

import (
	"fmt"
	"sort"
	"strings"
)

const (
	// maxDiffBytes 超过此大小的改动不生成逐行 diff（只给统计）。
	maxDiffBytes = 200 * 1024
	// maxDiffLines 中间段的行数上限。
	maxDiffLines = 4000
	// maxDiffCells LCS DP 的单元格上限（行数乘积）。超出则退化。
	maxDiffCells = 4_000_000
	// diffContextLines hunk 上下文的默认行数。
	diffContextLines = 3
)

// DiffLine 一行 diff。
type DiffLine struct {
	Kind  string `json:"kind"` // "ctx" | "add" | "del"
	Text  string `json:"text"`
	OldNo int    `json:"oldNo,omitempty"` // del/ctx 的原始行号（1-based）
	NewNo int    `json:"newNo,omitempty"` // add/ctx 的新行号（1-based）
}

// DiffHunk 一段连续改动（含上下文）。
type DiffHunk struct {
	OldStart int        `json:"oldStart"`
	OldLines int        `json:"oldLines"`
	NewStart int        `json:"newStart"`
	NewLines int        `json:"newLines"`
	Lines    []DiffLine `json:"lines"`
}

// ToolDiff 一次工具调用造成的文件改动（作为 tool:diff 事件负载与被持久化的评审数据）。
type ToolDiff struct {
	Path      string     `json:"path"`      // 工作区相对/绝对路径（与工具入参一致）
	Change    string     `json:"change"`    // "add" | "modify" | "delete"
	Added     int        `json:"added"`     // 新增行数
	Removed   int        `json:"removed"`   // 删除行数
	Binary    bool       `json:"binary"`    // 二进制文件：不生成逐行 diff
	TooLarge  bool       `json:"tooLarge"`  // 超出大小/行数上限：只给统计
	Truncated bool       `json:"truncated"` // 未变化（仅格式/换行差异被归一）时也可能为空
	Hunks     []DiffHunk `json:"hunks,omitempty"`

	// 以下字段由工具循环注入（exec* 不知道会话/调用上下文）。
	SessionID string `json:"sessionID,omitempty"`
	CallID    string `json:"callID,omitempty"`
}

// looksBinary 判断文本是否像二进制（含 NUL 字节）。
func looksBinary(s string) bool {
	return strings.IndexByte(s, 0) >= 0
}

// splitDiffLines 按行切分，且**不产生尾部空行**（"a\n" 只有 1 行）。
// 保留每行原始内容（不含换行符），CRLF 在调用前已归一。
func splitDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	return lines
}

// computeDiff 计算 old→new 的行级 diff。
// 返回 hunk 列表、新增/删除行数、是否需要收敛为「仅统计」。
func computeDiff(oldText, newText string) (hunks []DiffHunk, added, removed int, tooLarge, binary bool) {
	if oldText == newText {
		return nil, 0, 0, false, false
	}
	if looksBinary(oldText) || looksBinary(newText) {
		return nil, 0, 0, false, true
	}
	if len(oldText) > maxDiffBytes || len(newText) > maxDiffBytes {
		// added = 新文件行数，removed = 旧文件行数（顺序不能反）
		return nil, countLines(newText), countLines(oldText), true, false
	}

	// 归一 CRLF（否则整文件都会显示为改动）
	oldNorm := strings.ReplaceAll(oldText, "\r\n", "\n")
	newNorm := strings.ReplaceAll(newText, "\r\n", "\n")
	a := splitDiffLines(oldNorm)
	b := splitDiffLines(newNorm)

	// 裁掉公共前缀
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	// 裁掉公共后缀（注意不与前缀重叠）
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix &&
		a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}
	midA := a[prefix : len(a)-suffix]
	midB := b[prefix : len(b)-suffix]

	if len(midA) > maxDiffLines || len(midB) > maxDiffLines ||
		len(midA)*len(midB) > maxDiffCells {
		// added = 新文件行数，removed = 旧文件行数（顺序不能反）
		return nil, countLines(newText), countLines(oldText), true, false
	}

	// LCS DP（只对中间段）。注意：lcsOps 返回的下标是**中间段相对下标**，
	// 必须加上 prefix 偏移才能索引到完整的 a/b（否则 diff 文本会错位到文件开头）。
	ops := lcsOps(midA, midB)
	for i := range ops {
		if ops[i].oldIdx >= 0 {
			ops[i].oldIdx += prefix
		}
		if ops[i].newIdx >= 0 {
			ops[i].newIdx += prefix
		}
	}
	for _, op := range ops {
		switch op.kind {
		case opAdd:
			added++
		case opDel:
			removed++
		}
	}

	// 组装带上下文的完整变更序列（前缀/后缀作为 ctx）
	var all []diffOp
	// 前缀：保留末尾 context 行
	ctxStart := prefix - diffContextLines
	if ctxStart < 0 {
		ctxStart = 0
	}
	for i := ctxStart; i < prefix; i++ {
		all = append(all, diffOp{kind: opCtx, oldIdx: i, newIdx: i})
	}
	all = append(all, ops...)
	// 后缀：保留开头 context 行
	sufEnd := suffix
	if sufEnd > diffContextLines {
		sufEnd = diffContextLines
	}
	for i := 0; i < sufEnd; i++ {
		all = append(all, diffOp{
			kind:   opCtx,
			oldIdx: len(a) - suffix + i,
			newIdx: len(b) - suffix + i,
		})
	}

	// 分组为 hunk：只要 hunk 内含 add/del 才输出；ctx 最多 diffContextLines 行隔断
	hunks = groupHunks(all, a, b)
	return hunks, added, removed, false, false
}

// 行操作类型。
const (
	opCtx = 0
	opDel = 1
	opAdd = 2
)

type diffOp struct {
	kind   int
	oldIdx int // 0-based，-1 表示无
	newIdx int // 0-based，-1 表示无
}

// lcsOps 对两个行切片求 LCS 并回溯为操作序列。
func lcsOps(a, b []string) []diffOp {
	n, m := len(a), len(b)
	if n == 0 && m == 0 {
		return nil
	}
	if n == 0 {
		ops := make([]diffOp, 0, m)
		for j := 0; j < m; j++ {
			ops = append(ops, diffOp{kind: opAdd, oldIdx: -1, newIdx: j})
		}
		return ops
	}
	if m == 0 {
		ops := make([]diffOp, 0, n)
		for i := 0; i < n; i++ {
			ops = append(ops, diffOp{kind: opDel, oldIdx: i, newIdx: -1})
		}
		return ops
	}
	// dp[i][j] = a[i:] 与 b[j:] 的 LCS 长度（用 int32 省内存）
	dp := make([]int32, (n+1)*(m+1))
	at := func(i, j int) int32 { return dp[i*(m+1)+j] }
	set := func(i, j int, v int32) { dp[i*(m+1)+j] = v }
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				set(i, j, at(i+1, j+1)+1)
			} else if at(i+1, j) >= at(i, j+1) {
				set(i, j, at(i+1, j))
			} else {
				set(i, j, at(i, j+1))
			}
		}
	}
	ops := make([]diffOp, 0, n+m)
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, diffOp{kind: opCtx, oldIdx: i, newIdx: j})
			i++
			j++
		case at(i+1, j) >= at(i, j+1):
			ops = append(ops, diffOp{kind: opDel, oldIdx: i, newIdx: -1})
			i++
		default:
			ops = append(ops, diffOp{kind: opAdd, oldIdx: -1, newIdx: j})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, diffOp{kind: opDel, oldIdx: i, newIdx: -1})
	}
	for ; j < m; j++ {
		ops = append(ops, diffOp{kind: opAdd, oldIdx: -1, newIdx: j})
	}
	return ops
}

// groupHunks 把操作序列分组为带上下文的 hunk。
func groupHunks(ops []diffOp, a, b []string) []DiffHunk {
	// 先定位所有改动位置
	var changed []int
	for i, op := range ops {
		if op.kind != opCtx {
			changed = append(changed, i)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	// 按「改动间 ctx 间隔 <= 2*contextLines 就合并」分组
	var groups [][2]int // [startIdx, endIdx]（含 context）
	groupStart := maxInt(0, changed[0]-diffContextLines)
	groupEnd := minInt(len(ops)-1, changed[0]+diffContextLines)
	for _, idx := range changed[1:] {
		if idx-diffContextLines <= groupEnd+1 {
			groupEnd = minInt(len(ops)-1, idx+diffContextLines)
			continue
		}
		groups = append(groups, [2]int{groupStart, groupEnd})
		groupStart = maxInt(0, idx-diffContextLines)
		groupEnd = minInt(len(ops)-1, idx+diffContextLines)
	}
	groups = append(groups, [2]int{groupStart, groupEnd})

	hunks := make([]DiffHunk, 0, len(groups))
	for _, g := range groups {
		seg := ops[g[0] : g[1]+1]
		h := DiffHunk{}
		firstOld, firstNew := -1, -1
		oldLines, newLines := 0, 0
		for _, op := range seg {
			switch op.kind {
			case opCtx:
				if firstOld < 0 {
					firstOld = op.oldIdx
				}
				if firstNew < 0 {
					firstNew = op.newIdx
				}
				h.Lines = append(h.Lines, DiffLine{
					Kind: "ctx", Text: a[op.oldIdx],
					OldNo: op.oldIdx + 1, NewNo: op.newIdx + 1,
				})
				oldLines++
				newLines++
			case opDel:
				if firstOld < 0 {
					firstOld = op.oldIdx
				}
				h.Lines = append(h.Lines, DiffLine{Kind: "del", Text: a[op.oldIdx], OldNo: op.oldIdx + 1})
				oldLines++
			case opAdd:
				if firstNew < 0 {
					firstNew = op.newIdx
				}
				h.Lines = append(h.Lines, DiffLine{Kind: "add", Text: b[op.newIdx], NewNo: op.newIdx + 1})
				newLines++
			}
		}
		if firstOld < 0 {
			firstOld = 0
		}
		if firstNew < 0 {
			firstNew = 0
		}
		h.OldStart = firstOld + 1
		h.NewStart = firstNew + 1
		h.OldLines = oldLines
		h.NewLines = newLines
		hunks = append(hunks, h)
	}
	return hunks
}

// countLines 统计行数（与 splitDiffLines 一致，不计尾部空行）。
func countLines(s string) int {
	return len(splitDiffLines(strings.ReplaceAll(s, "\r\n", "\n")))
}

// maxInt / minInt 小工具。
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// makeToolDiff 依据改动前后的内容构造 ToolDiff（含二进制/过大/无改动判定）。
// 无实际改动时返回 nil（调用方据此不发事件）。
func makeToolDiff(path, oldText, newText string) *ToolDiff {
	if oldText == newText {
		return nil
	}
	hunks, added, removed, tooLarge, binary := computeDiff(oldText, newText)
	change := "modify"
	if oldText == "" {
		change = "add"
	} else if newText == "" {
		change = "delete"
	}
	d := &ToolDiff{
		Path:     path,
		Change:   change,
		Added:    added,
		Removed:  removed,
		Binary:   binary,
		TooLarge: tooLarge,
		Hunks:    hunks,
	}
	// 二进制或过大时没有逐行内容，但仍要给用户一个可读摘要。
	if binary && d.Added == 0 && d.Removed == 0 {
		d.Added = countLines(newText)
		d.Removed = countLines(oldText)
	}
	return d
}

// diffSummary 生成一行摘要（供工具结果文本与日志）。
func diffSummary(d *ToolDiff) string {
	if d == nil {
		return ""
	}
	switch {
	case d.Binary:
		return fmt.Sprintf("（二进制文件，%d → %d 字节）", 0, 0)
	case d.TooLarge:
		return fmt.Sprintf("（改动过大，仅统计：+%d/-%d 行）", d.Added, d.Removed)
	default:
		return fmt.Sprintf("+%d/-%d 行", d.Added, d.Removed)
	}
}

// sortedDiffPaths 返回按路径排序的 diff 列表（用于稳定输出与测试）。
func sortedDiffPaths(diffs []ToolDiff) []string {
	out := make([]string, 0, len(diffs))
	for _, d := range diffs {
		out = append(out, d.Path)
	}
	sort.Strings(out)
	return out
}
