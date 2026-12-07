package main

// 项目级 config.jsonc（GAP_PLAN B3，对齐 OpenCode 四级配置的「项目级」一层）。
//
// ── 是什么 ─────────────────────────────────────────────────────────────
// <工作区>/.deepseek-desktop/config.jsonc 是 **Settings 的白名单子集**：
// 项目可以覆盖 instructionGlobs / toolOutput / retry / compaction / model 等
// 项目级表达；全局 config（应用数据目录/config.json）仍是用户级事实源。
//
// ── 合并顺序 ───────────────────────────────────────────────────────────
// 默认值 ← 全局 config.json ← 项目 config.jsonc ← 请求级 override（ChatOverride）。
// 浅合并：项目里出现的字段覆盖全局，未出现的字段沿用全局。
// （OpenCode 是 default → global → project → CLI flag；本项目对应
//   default → global → project → scoped override，语义一致。）
//
// ── 安全模型 ───────────────────────────────────────────────────────────
// **需项目信任才生效**（与 .deepseek-desktop/prompts、skills、permissions 一致）：
// config.jsonc 是工作区里**别人可以提交**的文件，未信任就应用它 =
// 任何 clone 仓库的人都能改你的模型端点/重试行为。未信任时：文件被忽略，
// streamChat 用全局设置，不报错（degrade-not-block）。
//
// 白名单是**硬边界**：apiKey / baseURL / useGateway / mcpServers /
// sandboxAclEnabled / persistentShellEnabled 等敏感或机器级字段**不可被项目覆盖**——
// 恶意仓库不能借 config.jsonc 把请求打到自己的服务器（数据外泄），
// 也不能静默关掉沙箱。
//
// ── 实现 ───────────────────────────────────────────────────────────────
// JSONC = 允许 // 与 /* */ 注释的 JSON。每轮 streamChat 重读一次
// （热重载不做——每轮重读已等价，P3-3 已验证该取舍）；解析失败降级为
// 「忽略项目配置 + SettingsLoadError 同路径的日志」，不阻断对话。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ProjectConfigFileName 项目配置文件名（相对工作区根）。
const ProjectConfigFileName = ".deepseek-desktop/config.jsonc"

// projectConfig 项目可覆盖的字段（白名单子集，全部 omitempty）。
//
// 刻意**不**复用 Settings：白名单必须在类型系统里可见，
// 「从 Settings 里挑字段」会让新增敏感字段时默认漏进项目配置。
type projectConfig struct {
	// 模型（只允许模型名；baseURL/apiKey 永远不可覆盖）
	Model string `json:"model,omitempty"`
	// instruction globs（A3）：追加还是替换？**替换**——项目最清楚自己的文档结构；
	// 想保留全局的就把它们抄进来。与 AGENTS.md 共用预算的逻辑不变。
	InstructionGlobs []string `json:"instructionGlobs,omitempty"`
	// 工具输出上限（P1-3）
	ToolOutputMaxLines *int `json:"toolOutputMaxLines,omitempty"`
	ToolOutputMaxBytes *int `json:"toolOutputMaxBytes,omitempty"`
	// 自动重试（P6）
	RetryEnabled     *bool `json:"retryEnabled,omitempty"`
	RetryMaxAttempts *int  `json:"retryMaxAttempts,omitempty"`
	RetryBaseDelayMs *int  `json:"retryBaseDelayMs,omitempty"`
	// 压缩（P0-2）
	CompactionEnabled          *bool `json:"compactionEnabled,omitempty"`
	CompactionReserveTokens    *int  `json:"compactionReserveTokens,omitempty"`
	CompactionKeepRecentTokens *int  `json:"compactionKeepRecentTokens,omitempty"`
	// 能力开关（与全局同级：项目明确声明「本项目需要」）
	SubagentEnabled *bool `json:"subagentEnabled,omitempty"`
	TeamEnabled     *bool `json:"teamEnabled,omitempty"`
	CodeModeEnabled *bool `json:"codeModeEnabled,omitempty"`
	// 计量提示：工具开关（useTools）不进白名单——它决定工具集是否存在，
	// 让仓库决定「用户有没有工具」越权了；用户自己的全局设置说了算。
}

// stripJSONCComments 剥掉 // 与 /* */ 注释（保留字符串字面量里的内容）。
//
// 手写状态机而不是正则：URL 里的 "//"、"http://" 出现在字符串里必须保留；
// 嵌套的 /* /* */ */ 不支持嵌套（与 JSON5/JSONC 主流实现一致）。
func stripJSONCComments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	inStr := false
	esc := false
	for i := 0; i < len(src); i++ {
		ch := src[i]
		if inStr {
			b.WriteByte(ch)
			if esc {
				esc = false
			} else if ch == '\\' {
				esc = true
			} else if ch == '"' {
				inStr = false
			}
			continue
		}
		switch {
		case ch == '"':
			inStr = true
			b.WriteByte(ch)
		case ch == '/' && i+1 < len(src) && src[i+1] == '/':
			// 行注释：吃到行尾
			for i < len(src) && src[i] != '\n' {
				i++
			}
			if i < len(src) {
				b.WriteByte('\n') // 保留换行，错误行号不漂移
			}
		case ch == '/' && i+1 < len(src) && src[i+1] == '*':
			// 块注释：吃到 */
			j := strings.Index(src[i+2:], "*/")
			if j < 0 {
				i = len(src) // 未闭合：吞掉剩余
			} else {
				// 保留注释里的换行，行号不漂移
				for _, c := range src[i : i+2+j+2] {
					if c == '\n' {
						b.WriteByte('\n')
					}
				}
				i = i + 2 + j + 2 - 1 // for 循环会再 +1
			}
		default:
			b.WriteByte(ch)
		}
	}
	return b.String()
}

// parseProjectConfig 解析 JSONC 文本（注释剥除 + JSON 解析 + 校验）。
// 返回 (config, err)；解析失败时返回零值 + 错误（调用方降级为忽略）。
func parseProjectConfig(data string) (*projectConfig, error) {
	stripped := stripJSONCComments(data)
	if strings.TrimSpace(stripped) == "" {
		return nil, fmt.Errorf("配置为空")
	}
	var cfg projectConfig
	if err := json.Unmarshal([]byte(stripped), &cfg); err != nil {
		return nil, err
	}
	// 数值字段做与全局 SaveSettings 相同的钳制（防 0/负数触发除零或「永不生效」）。
	if cfg.ToolOutputMaxLines != nil {
		*cfg.ToolOutputMaxLines = clampInt(*cfg.ToolOutputMaxLines, 50, 100000, defaultToolOutputMaxLines)
	}
	if cfg.ToolOutputMaxBytes != nil {
		*cfg.ToolOutputMaxBytes = clampInt(*cfg.ToolOutputMaxBytes, 1024, 4<<20, defaultToolOutputMaxBytes)
	}
	if cfg.RetryMaxAttempts != nil && *cfg.RetryMaxAttempts < 0 {
		*cfg.RetryMaxAttempts = 0
	}
	if cfg.RetryBaseDelayMs != nil && *cfg.RetryBaseDelayMs < 0 {
		*cfg.RetryBaseDelayMs = 0
	}
	if cfg.CompactionReserveTokens != nil {
		*cfg.CompactionReserveTokens = clampInt(*cfg.CompactionReserveTokens, 1024, 1<<20, defaultCompactionReserveTokens)
	}
	if cfg.CompactionKeepRecentTokens != nil && *cfg.CompactionKeepRecentTokens < 0 {
		*cfg.CompactionKeepRecentTokens = 0
	}
	// instructionGlobs：防逃逸与绝对路径（与 A3 同一规则）。
	// 注意 filepath.IsAbs 在 Windows 上对 "/abs" 返回 false（无盘符），
	// 所以显式检查分隔符开头。
	for _, g := range cfg.InstructionGlobs {
		if strings.Contains(g, "..") || filepath.IsAbs(g) ||
			strings.HasPrefix(g, "/") || strings.HasPrefix(g, "\\") {
			return nil, fmt.Errorf("instructionGlobs 含 .. 或绝对路径: %q", g)
		}
	}
	return &cfg, nil
}

// loadProjectConfig 读取工作区的 config.jsonc。
//
// 返回 (cfg, loadErr, found)：
//   - 文件不存在 → (nil, nil, false)：正常情况，静默
//   - 解析失败   → (nil, err, true)：调用方记录并降级
//   - 成功       → (cfg, nil, true)
//
// **不检查信任**：调用方（streamChat）先查信任再调这里——职责分离，
// 也便于测试在未信任路径上单独断言。
func loadProjectConfig(workDir string) (*projectConfig, error, bool) {
	if workDir == "" {
		return nil, nil, false
	}
	path := filepath.Join(workDir, ".deepseek-desktop", "config.jsonc")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, false
		}
		return nil, fmt.Errorf("读取 %s 失败: %w", ProjectConfigFileName, err), true
	}
	// 剥 UTF-8 BOM（审计 B4，2026-11-16）：与 settings/pricing/permissions 同一纪律
	//（settings.go:19-22 自述「所有用户可手改 JSON 文件剥 BOM」）——记事本保存的
	// config.jsonc 带 BOM 时会静默解析失败、项目配置被整个忽略。
	cfg, perr := parseProjectConfig(string(stripUTF8BOM(data)))
	if perr != nil {
		return nil, fmt.Errorf("%s 解析失败（已忽略）: %w", ProjectConfigFileName, perr), true
	}
	return cfg, nil, true
}

// applyProjectConfig 把项目配置浅合并到全局设置上（右偏：项目覆盖全局）。
//
// 只合并 projectConfig 白名单里**出现过的**字段（指针非 nil / 切片非 nil）。
// 返回新 Settings，不改入参（与 scopedSettings 同一无副作用约定）。
func applyProjectConfig(base Settings, cfg *projectConfig) Settings {
	if cfg == nil {
		return base
	}
	out := base
	if cfg.Model != "" {
		out.Model = cfg.Model
	}
	if cfg.InstructionGlobs != nil {
		out.InstructionGlobs = cfg.InstructionGlobs
	}
	if cfg.ToolOutputMaxLines != nil {
		out.ToolOutputMaxLines = *cfg.ToolOutputMaxLines
	}
	if cfg.ToolOutputMaxBytes != nil {
		out.ToolOutputMaxBytes = *cfg.ToolOutputMaxBytes
	}
	if cfg.RetryEnabled != nil {
		out.RetryEnabled = *cfg.RetryEnabled
	}
	if cfg.RetryMaxAttempts != nil {
		out.RetryMaxAttempts = *cfg.RetryMaxAttempts
	}
	if cfg.RetryBaseDelayMs != nil {
		out.RetryBaseDelayMs = *cfg.RetryBaseDelayMs
	}
	if cfg.CompactionEnabled != nil {
		out.CompactionEnabled = *cfg.CompactionEnabled
	}
	if cfg.CompactionReserveTokens != nil {
		out.CompactionReserveTokens = *cfg.CompactionReserveTokens
	}
	if cfg.CompactionKeepRecentTokens != nil {
		out.CompactionKeepRecentTokens = *cfg.CompactionKeepRecentTokens
	}
	if cfg.SubagentEnabled != nil {
		out.SubagentEnabled = *cfg.SubagentEnabled
	}
	if cfg.TeamEnabled != nil {
		out.TeamEnabled = *cfg.TeamEnabled
	}
	if cfg.CodeModeEnabled != nil {
		out.CodeModeEnabled = *cfg.CodeModeEnabled
	}
	return out
}

// resolveSettingsForWorkspace 每轮请求的设置解析：
//
//	全局 ← 项目 config.jsonc（已信任才生效）→ scopedSettings 再叠请求级 override。
//
// 顺序与 OpenCode 四级一致；project 层由本函数实现，override 层由
// StreamChatScoped 的拦截器实现（两者都只做右偏覆盖，互不知晓）。
func resolveSettingsForWorkspace(base settingsProvider, workDir string) (Settings, error) {
	st := base.GetSettings()
	cfg, loadErr, found := loadProjectConfig(workDir)
	if loadErr != nil {
		// 解析失败：记录并降级为纯全局设置（degrade-not-block）。
		return st, loadErr
	}
	if !found {
		return st, nil
	}
	// 信任门槛：未信任的工作区里，别人提交的 config 不生效。
	if !IsWorkspaceTrusted(workDir) {
		return st, fmt.Errorf("%s 存在但工作区未信任，已忽略（在弹窗中信任后生效）", ProjectConfigFileName)
	}
	return applyProjectConfig(st, cfg), nil
}

// projectSettingsProvider 在 base（全局设置）之上叠一层项目配置。
//
// 包装位置由 wrapProjectSettings 决定：scoped override 存在时项目层在其
// **base 之内**（scoped 覆盖项目），否则直接包在全局设置外面。
type projectSettingsProvider struct {
	base    settingsProvider
	workDir string
	// lastLoadErr 记录最近一次项目配置的加载结果（绑定给诊断，无热重载）。
	lastLoadErr error
}

// GetSettings 实现 settingsProvider：全局 ← 项目 ←（调用方继续叠加 override）。
func (p *projectSettingsProvider) GetSettings() Settings {
	st := p.base.GetSettings()
	cfg, loadErr, found := loadProjectConfig(p.workDir)
	p.lastLoadErr = loadErr
	if loadErr != nil || !found {
		// 不存在 / 损坏 / 读取失败：全部降级为 base 的结果。
		// 损坏时 loadErr 已带原因（调用方可记日志），不阻断对话。
		if loadErr != nil {
			logProjectConfigSkip(loadErr)
		}
		return st
	}
	// 信任门槛：未信任的工作区里，别人提交的 config 不生效。
	if !IsWorkspaceTrusted(p.workDir) {
		logProjectConfigSkip(fmt.Errorf("%s 存在但工作区未信任，已忽略（在弹窗中信任后生效）", ProjectConfigFileName))
		return st
	}
	return applyProjectConfig(st, cfg)
}

// isScopedBaseURL 透传 base 的标记：resolveChatEndpointFor 需要穿过项目层
// 看到「请求是否显式指定了 baseURL」，否则网关探测会覆盖用户的临时地址
// （P32 缺陷在包装层复发）。
func (p *projectSettingsProvider) isScopedBaseURL() bool {
	if m, ok := p.base.(scopedBaseURLMarker); ok {
		return m.isScopedBaseURL()
	}
	return false
}

// wrapProjectSettings 把项目配置层插到 settingsProvider 链里。
//
// **合并顺序（最右优先）**：default ← global ← project ← request-override。
// base 可能是 scopedSettings（请求级 override）：此时项目层必须插到
// scoped 的 **base 之下**（scoped 的 override 覆盖项目合并结果），
// 否则仓库里的配置文件会赢过用户在 UI 里临时切换的模型。
// 用 projectSettingsProvider 的 scoped 感知实现这一点；
// 普通情况（无 override）直接包一层。
func wrapProjectSettings(base settingsProvider, workDir string) settingsProvider {
	if sc, ok := base.(*scopedSettings); ok {
		inner := &projectSettingsProvider{base: sc.base, workDir: workDir}
		return &scopedSettings{base: inner, override: sc.override, ScopedBaseURL: sc.ScopedBaseURL}
	}
	return &projectSettingsProvider{base: base, workDir: workDir}
}

// logProjectConfigSkip 项目配置未生效时的轻量日志（每轮最多一条）。
// 用 stdout 而不是 Wails log：这个包不想依赖 app 单例，且测试里 app 可能为 nil。
func logProjectConfigSkip(err error) {
	fmt.Printf("[deepseek-desktop] 项目配置未生效: %v\n", err)
}
