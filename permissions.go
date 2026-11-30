package main

// 声明式权限规则（ROADMAP P3-1，对齐 OpenCode permissions）。
//
// 动机：此前的安全模型是「每次执行都弹 window.confirm」——安全但高摩擦：
// 无法表达「允许 git status、拒绝 git push、读取 *.env 要询问」这类策略。
// 本文件提供**有序规则表**：每条 {action, resource, effect}，最后一条匹配生效。
//
// 对齐 OpenCode 的语义（docs/permissions）：
//   - effect: allow（直接放行）/ ask（走确认门禁）/ deny（直接拒绝，不执行）
//   - 无匹配规则时默认 ask（保守，与现状一致——规则文件缺失时行为零变化）
//   - resource 用整值通配符：`*` 零或多字符、`?` 恰一字符；shell 以 `*` 结尾
//     的模式同时匹配不带参数的命令（`git status *` 匹配 `git status`）
//   - Windows 路径归一化：`\`→`/`、大小写不敏感
//
// 与 OpenCode 的差异：不做 agent 级权限叠加、不做 policies 硬拒层（P3-1 最小子集）；
// 「once/always/reject」的持久审批在确认弹窗层实现（tools.go），写入本表的 allow 规则。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// jsonUnmarshalStrict 是 json.Unmarshal 的别名（集中在权限层，便于将来收紧）。
// 先剥 BOM：rules.json 允许手改，记事本/PS 5.1 会写 UTF-8 BOM 导致解析失败。
func jsonUnmarshalStrict(data []byte, v any) error {
	return json.Unmarshal(stripUTF8BOM(data), v)
}

// mustJSON 序列化（失败返回空数组字面量，避免写出 null）。
func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("[]")
	}
	return b
}

// 权限效果。
const (
	EffectAllow = "allow"
	EffectAsk   = "ask"
	EffectDeny  = "deny"
)

// 权限动作（对齐 OpenCode 的 action 目录，映射本项目的工具）。
const (
	ActionRead               = "read"
	ActionEdit               = "edit" // 覆盖 write/edit/write_file
	ActionShell              = "shell"
	ActionGlob               = "glob" // ls/find
	ActionGrep               = "grep"
	ActionSkill              = "skill"
	ActionExternalDirectory  = "external_directory"
	ActionMCP                = "mcp" // P5-2：MCP 工具（`<server>_<tool>` 限定名作为 resource）
)

// PermissionRule 一条有序规则。
type PermissionRule struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

// PermissionSet 有序规则集 + 持久化。
type PermissionSet struct {
	mu    sync.RWMutex
	rules []PermissionRule
	path  string // 为空表示不持久化（测试）
}

// NewPermissionSet 创建规则集；path 非空时自动加载。
func NewPermissionSet(path string) *PermissionSet {
	ps := &PermissionSet{path: path}
	if path != "" {
		_ = ps.Load()
	}
	return ps
}

// Load 从磁盘加载（文件不存在时保持空表 → 默认 ask，与现状一致）。
func (p *PermissionSet) Load() error {
	if p == nil || p.path == "" {
		return nil
	}
	data, err := os.ReadFile(p.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var rules []PermissionRule
	if err := jsonUnmarshalStrict(data, &rules); err != nil {
		// 规则文件损坏不应让应用崩溃：回退为空表（全部 ask）并保留文件让用户修
		return nil
	}
	// 逐条校验，非法规则丢弃（不因一条坏规则而全盘失效）
	valid := make([]PermissionRule, 0, len(rules))
	for _, r := range rules {
		if normalizeEffect(r.Effect) == "" || strings.TrimSpace(r.Action) == "" {
			continue
		}
		r.Action = normalizeAction(r.Action)
		r.Effect = normalizeEffect(r.Effect)
		r.Resource = normalizeResource(r.Action, strings.TrimSpace(r.Resource))
		valid = append(valid, r)
	}
	p.mu.Lock()
	p.rules = valid
	p.mu.Unlock()
	return nil
}

// Save 持久化规则表。
func (p *PermissionSet) Save() error {
	if p == nil || p.path == "" {
		return nil
	}
	p.mu.RLock()
	rules := append([]PermissionRule(nil), p.rules...)
	p.mu.RUnlock()
	if err := os.MkdirAll(filepath.Dir(p.path), 0o700); err != nil {
		return err
	}
	return atomicWriteFile(p.path, mustJSON(rules), 0o600)
}

// Rules 返回规则副本（供设置页展示/编辑）。
func (p *PermissionSet) Rules() []PermissionRule {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]PermissionRule(nil), p.rules...)
}

// SetRules 替换规则表并持久化（供设置页编辑后保存）。
func (p *PermissionSet) SetRules(rules []PermissionRule) error {
	if p == nil {
		return nil
	}
	valid := make([]PermissionRule, 0, len(rules))
	for _, r := range rules {
		if normalizeEffect(r.Effect) == "" || strings.TrimSpace(r.Action) == "" {
			continue
		}
		r.Action = normalizeAction(r.Action)
		r.Effect = normalizeEffect(r.Effect)
		// 模式与值走同一套归一化（审计 B8）：设置页手写的文件模式
		// （如 `D:\Secrets\*`）若不做 `\`→`/` + 小写归一，将永远匹配不到
		// 已归一化的资源值——allow 规则静默失效。
		r.Resource = normalizeResource(r.Action, strings.TrimSpace(r.Resource))
		valid = append(valid, r)
	}
	p.mu.Lock()
	p.rules = valid
	p.mu.Unlock()
	return p.Save()
}

// AddAllow 追加一条 allow 规则（「总是允许」按钮的持久化目标）。
// **永不覆盖显式 deny**：若任何 deny 规则已能匹配该资源（或该资源能匹配某 deny），
// 忽略本次请求——语义检查用 Evaluate 的同一套匹配，而非字符串相等。
func (p *PermissionSet) AddAllow(action, resource string) error {
	if p == nil {
		return nil
	}
	action = normalizeAction(action)
	resource = normalizeResource(action, resource)
	if resource == "" {
		return nil
	}
		p.mu.Lock()
	// 语义 deny 检查：若任何 deny 规则已能匹配该资源（或该资源能匹配某 deny 模式），
	// 忽略本次请求——语义检查用 Evaluate 的同一套匹配，而非字符串相等。
	denyMatches := false
	for _, r := range p.rules {
		if r.Effect != EffectDeny {
			continue
		}
		if r.Action == action || r.Action == "*" {
			if globMatchPattern(r.Resource, resource) {
				denyMatches = true
				break
			}
			// 反向：资源是模式、规则是具体值的情况（罕见，但保持对称）
			if globMatchPattern(resource, r.Resource) {
				denyMatches = true
				break
			}
		}
	}
	if denyMatches {
		p.mu.Unlock()
		return nil // deny 优先，不可被 allow 覆盖
	}
	// 已有完全相同的 allow → 幂等
	for _, r := range p.rules {
		if r.Action == action && r.Resource == resource && r.Effect == EffectAllow {
			p.mu.Unlock()
			return nil
		}
	}
	p.rules = append(p.rules, PermissionRule{Action: action, Resource: resource, Effect: EffectAllow})
	p.mu.Unlock()
	return p.Save()
}

// Evaluate 按序求值，返回**最后一条匹配**的效果；无匹配返回 ask。
func (p *PermissionSet) Evaluate(action, resource string) string {
	if p == nil {
		return EffectAsk
	}
	action = normalizeAction(action)
	res := normalizeResource(action, resource)
	p.mu.RLock()
	defer p.mu.RUnlock()
	effect := EffectAsk
	for _, r := range p.rules {
		if r.Action != action && r.Action != "*" {
			continue
		}
		if !globMatchPattern(r.Resource, res) {
			continue
		}
		effect = r.Effect // 最后一条匹配生效
	}
	return effect
}

// ─────────────── 匹配与归一化 ───────────────

// normalizeAction 归一化动作名（工具名 → action 目录）。
func normalizeAction(a string) string {
	a = strings.ToLower(strings.TrimSpace(a))
	switch a {
	case "write", "edit", "write_file":
		return ActionEdit
	case "bash", "run_command", "powershell", "pwsh", "shell":
		return ActionShell
	case "ls", "list_dir", "find", "glob":
		return ActionGlob
	case "read", "read_file":
		return ActionRead
	case "grep":
		return ActionGrep
	case "skill":
		return ActionSkill
	default:
		return a
	}
}

// normalizeEffect 校验效果值；非法返回空串。
func normalizeEffect(e string) string {
	switch strings.ToLower(strings.TrimSpace(e)) {
	case EffectAllow:
		return EffectAllow
	case EffectAsk:
		return EffectAsk
	case EffectDeny:
		return EffectDeny
	default:
		return ""
	}
}

// normalizeResource 按动作归一化资源：
//   - shell：整条命令保留（通配匹配在 globMatchPattern 里做）
//   - 文件类动作：绝对路径 → `\`→`/`，Windows 小写（大小写不敏感）
//   - 其它：原样（skill 名、pattern 等）
func normalizeResource(action, resource string) string {
	resource = strings.TrimSpace(resource)
	switch action {
	case ActionRead, ActionEdit, ActionGlob, ActionGrep, ActionExternalDirectory:
		if filepath.IsAbs(resource) || strings.Contains(resource, "/") || strings.Contains(resource, "\\") {
			p := filepath.ToSlash(filepath.Clean(resource))
			if isWindows() {
				p = strings.ToLower(p)
			}
			return p
		}
	}
	return resource
}

// globMatchPattern OpenCode 风格的整值通配：`*` 零或多字符、`?` 恰一字符。
// 与 filepath.Match 的差异：`*` **跨目录分隔符**（简化且更符合「资源模式」直觉）；
// 模式以 `*` 结尾时同时匹配「去掉尾部 ` *` 后的前缀本身」（`git status *` 匹配 `git status`）。
//
// **空模式不匹配任何值**（2026-11-16 审计 B8）：修复前 `pattern == ""` 与 `*` 同义
// ——手写规则 `{action:"shell", resource:"", effect:"allow"}` 会静默放行该动作的
// 一切命令（deny 则全拒），与「空资源 = 没写规则」的直觉相反。AddAllow 在写入侧
// 已拒绝空资源；此处是读取侧的兜底（用户手改 permissions.json 的防线）。
func globMatchPattern(pattern, value string) bool {
	if pattern == "*" {
		return true
	}
	// `prefix *` 同时匹配 prefix 本身（OpenCode：shell pattern ending in *）
	if strings.HasSuffix(pattern, " *") {
		prefix := strings.TrimSuffix(pattern, " *")
		if value == prefix {
			return true
		}
	}
	return globMatchSimple(pattern, value)
}

// globMatchSimple 逐字符匹配：`*` 通配任意序列、`?` 通配单字符，其余字面比较。
// 经典双指针回溯实现，O(n*m) 最坏，规则资源都很短。
func globMatchSimple(pattern, value string) bool {
	pi, vi := 0, 0
	starIdx, starVi := -1, -1
	for vi < len(value) {
		switch {
		case pi < len(pattern) && (pattern[pi] == '?' || pattern[pi] == value[vi]):
			pi++
			vi++
		case pi < len(pattern) && pattern[pi] == '*':
			starIdx = pi
			starVi = vi
			pi++
		case starIdx >= 0:
			pi = starIdx + 1
			starVi++
			vi = starVi
		default:
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

// permissionsPath 返回权限规则文件路径（应用数据目录/permissions.json）。
func permissionsPath() (string, error) {
	dir, err := appDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "permissions.json"), nil
}