package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// utf8BOM 是 UTF-8 字节序标记。Windows 记事本/PowerShell 5.1 的
// `Set-Content -Encoding UTF8` 默认会写入它，而 `encoding/json` 不接受 BOM
// （RFC 8259 不允许），解析会直接失败。
var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// stripUTF8BOM 去掉开头的 UTF-8 BOM，供所有「读用户可手改的 JSON 文件」调用。
// 背景（2026-11-10 实机暴露）：手写的 config.json 带 BOM 时 Unmarshal 失败，
// 而调用处用 `_ =` 吞掉了错误，表现为「用户配置被静默忽略、界面回到默认值」，
// 且没有任何提示——这是很难自查的故障。因此统一剥 BOM，并让失败可见。
func stripUTF8BOM(data []byte) []byte {
	return bytes.TrimPrefix(data, utf8BOM)
}

// Settings 应用设置。API Key 保存在用户本地配置目录，不随应用分发。
type Settings struct {
	// APIKey 用户的 DeepSeek API Key（sk- 开头）
	APIKey string `json:"apiKey"`
	// Model 模型名称：deepseek-chat 或 deepseek-reasoner（直连）；网关模式下为 provider/model 路由 ID
	Model string `json:"model"`
	// BaseURL API 地址，默认官方地址，便于以后接入兼容网关
	BaseURL string `json:"baseURL"`
	// UseGateway 使用 DSH 本地 OpenAI 网关（dsh-providers-hub）。为 true 且网关可达时
	// 自动路由经网关（模型/API Key 由网关处理）；网关不可达时回退直连。默认 true。
	UseGateway bool `json:"useGateway"`
	// UseTools 启用内置工具调用（read/write/edit/bash/ls/grep/find，逐次确认）。
	// 默认 true：模型可经工具直接访问工作区文件系统；安全由逐次确认门禁兜底
	// （bash/write/edit 高风险，每次执行需用户批准，超时 60s 默认拒绝）。
	UseTools bool `json:"useTools"`
	// UsePiCLI 将对话委托给本机安装的 Pi CLI（earendil-works/pi）。
	// 启用后不再使用内置 Go 工具循环，而由 Pi 在 --mode json 下自主执行其工具，
	// 输出经 chat:delta / chat:reasoning 事件流式回传。需要本机已安装 pi 并配置模型凭据。
	// 默认 false，保持内置实现可用；Pi 的工具执行不经过本应用的逐次确认门禁。
	UsePiCLI bool `json:"usePiCLI"`
	// PiBinary Pi 可执行文件路径。默认 "pi"（从 PATH 查找）；GUI 启动时 PATH 可能不含
	// npm 全局 bin，可填写绝对路径（如 C:\Users\me\AppData\Roaming\npm\pi.cmd）。
	PiBinary string `json:"piBinary"`

	// ── 上下文压缩（ROADMAP P0-2）──
	// CompactionEnabled 启用自动压缩：会话接近模型窗口时把早期历史摘要化。
	// 默认 true；关闭后行为与压缩功能引入前完全一致（无摘要请求、无 compaction 条目）。
	CompactionEnabled bool `json:"compactionEnabled"`
	// CompactionReserveTokens 窗口内预留的 token 数（默认 16384）：上下文超过
	// contextWindow - reserve 即触发压缩。
	CompactionReserveTokens int `json:"compactionReserveTokens"`
	// CompactionKeepRecentTokens 压缩后原样保留的最近 token 数（默认 20000）。
	CompactionKeepRecentTokens int `json:"compactionKeepRecentTokens"`
	// CompactionContextWindow 手动指定上下文窗口（0 = 自动按模型推断）。
	CompactionContextWindow int `json:"compactionContextWindow"`
	// CompactionModelOverrides 按模型覆盖上下文窗口（provider/model 或模型名 → 窗口）。
	CompactionModelOverrides map[string]int `json:"compactionModelOverrides,omitempty"`

	// ── 工具输出上限（ROADMAP P1-3，对齐 Pi/OpenCode 的 tool_output）──
	// ToolOutputMaxLines 单次工具输出的行数上限（默认 2000）。
	ToolOutputMaxLines int `json:"toolOutputMaxLines"`
	// ── 自动重试（对齐 Pi 的 retry.*，2026-11-11）──
	// 只覆盖「尚未向用户流式输出任何内容」的可重试错误（HTTP 429/5xx、建连失败）；
	// 工具执行过、流式中段失败一律不重试（见 chat.go isRetryableError 的说明）。
	RetryEnabled     bool `json:"retryEnabled"`
	RetryMaxAttempts int  `json:"retryMaxAttempts"`
	RetryBaseDelayMs int  `json:"retryBaseDelayMs"`
	// ToolOutputMaxBytes 单次工具输出的字节上限（默认 51200）。
	ToolOutputMaxBytes int `json:"toolOutputMaxBytes"`

	// Theme 界面主题（P5-6）："dark" | "light" | "system"。
	// 历史版本只有深色，故缺失时按 system 处理。
	Theme string `json:"theme"`

	// ── subagent（GAP_PLAN B2a）──
	// SubagentEnabled 允许模型派生后台子代理（spawn_agent / agent_status / agent_result）。
	// 默认 false：子代理会占用 RunRegistry 配额并消耗 API 额度，由用户显式开启。
	SubagentEnabled bool `json:"subagentEnabled"`
	// ── agent teams（GAP_PLAN B2b）──
	// TeamEnabled 允许模型创建多子代理共享目标的团队。默认 false：
	// 一个团队最多 8 个成员、会占用 RunRegistry 配额并消耗 API 额度。
	TeamEnabled bool `json:"teamEnabled"`
	// ── 定时任务（GAP_PLAN B4）──
	// JobEnabled 允许模型登记定时任务（schedule_create 等）。默认 false：
	// 任务会在用户不在场时自动发起会话轮次（消耗 API 额度），由用户显式开启。
	JobEnabled bool `json:"jobEnabled"`
	// ── 外部插件（GAP_PLAN C2）──
	// ExternalPlugins 把内部钩子的六类事件经 stdio 暴露给用户显式配置的
	// 本机可执行文件。**项目级不可配置**（config.jsonc 白名单里没有它）——
	// 否则 clone 仓库 = 执行任意代码。与 MCP 同级信任。
	ExternalPlugins []ExternalPluginConfig `json:"externalPlugins,omitempty"`

	// ── Code Mode（GAP_PLAN B1）──
	// CodeModeEnabled 让模型写一段 JS 在一次调用里完成多个工具操作
	// （tools.call / tools.callAll）。默认 false：它是「更强大的能力」，
	// 由用户显式开启；脚本仍走既有权限门禁、快照与输出上限。
	CodeModeEnabled bool `json:"codeModeEnabled"`

	// ── 持久 shell（GAP_PLAN A7）──
	// PersistentShellEnabled 让 bash/powershell 跨调用保持 cwd 与环境变量
	// （观察式：每条命令后探针 dump 一次，下次应用回去）。默认 false。
	PersistentShellEnabled bool `json:"persistentShellEnabled"`

	// ── DSH 插件宿主（P1 / PLUGIN_HOSTING_EVAL.md 路径 B'）──
	// DshPluginHostEnabled：启用 Node sidecar 宿主加载 DSH Cordis 插件
	//（无 DSH 依赖——宿主自带 cordis 运行时）。DshPluginHostDir 指向插件包目录
	//（每子目录一个插件包，package.json + main 入口）。
	DshPluginHostEnabled bool   `json:"dshPluginHostEnabled,omitempty"`
	DshPluginHostDir     string `json:"dshPluginHostDir,omitempty"`
	DshPluginHostNode    string `json:"dshPluginHostNode,omitempty"`

	// ── read-before-edit 守卫（D2 / DSH_ALIGNMENT_RC3）──
	// ObservationGuardEnabled 要求 write/edit 前先读过目标文件（版本守卫），
	// 防「模型盲写覆盖」。默认 true（对齐 DSH 的保守取向）；关闭恢复旧行为。
	ObservationGuardEnabled *bool `json:"observationGuardEnabled,omitempty"`

	// ── ACL 沙箱（GAP_PLAN A4，Windows 专属）──
	// SandboxAclEnabled 用 Windows 受限令牌把 bash/powershell 的**写**限制在
	// 工作区与私有临时目录内（读不受限，shell 仍能正常使用系统工具）。
	// 默认 false：它会挡住「往工作区外写」的合法命令（如 npm i -g），
	// 由用户显式开启。**开启后若令牌创建失败，命令不会被执行**（fail closed）。
	SandboxAclEnabled bool `json:"sandboxAclEnabled"`

	// ── 项目指引 glob（GAP_PLAN A3）──
	// InstructionGlobs 额外的项目指引文件 glob（相对工作区根），
	// 在 AGENTS.md 分层发现之后追加注入。用于把 docs/、spec/ 等目录下的
	// 项目约定纳入上下文（OpenCode 的 instructions glob 同款能力）。
	// 空切片 = 未配置，行为与 A3 引入前完全一致（仅 AGENTS.md）。
	// 例：["docs/*.md", "spec/**/*.md", ".deepseek-desktop/rules/*.md"]
	InstructionGlobs []string `json:"instructionGlobs,omitempty"`

	// ── MCP local 子集（ROADMAP P5-2）──
	// MCPServers 已配置的 stdio MCP 服务器（声明式，随 config.json 持久化）。
	// 仅支持 stdio 传输与 tools/list / tools/call；工具以 `<server>_<tool>` 暴露，
	// 调用走 P3 权限门禁（action = "mcp"）。空切片 = 未配置，行为与 MCP 引入前完全一致。
	MCPServers []MCPServerConfig `json:"mcpServers,omitempty"`
}

// 主题取值。
const (
	themeDark   = "dark"
	themeLight  = "light"
	themeSystem = "system"
)

const defaultModel = "deepseek-chat"
const defaultBaseURL = "https://api.deepseek.com"
const defaultPiBinary = "pi"

// SettingsService 读写本地设置。
type SettingsService struct {
	mu       sync.Mutex
	settings Settings

	// OnSave 在设置成功落盘后回调（P5-2）：用于把 MCP 配置变更实时推给
	// ChatService 的注册表（无需重启窗口）。调用在锁外、落盘之后；
	// 回调内不应再调用 SaveSettings（避免递归）。
	OnSave func(Settings)

	// loadErr 记录启动时 config.json 的解析错误（若发生）。为空表示加载正常或文件不存在。
	// 由 SettingsLoadError() 暴露给前端，避免「配置坏了但界面安静地用默认值」。
	loadErr string
}

// SettingsLoadError 返回启动时配置文件解析失败的说明（无错误时为空串）。
func (s *SettingsService) SettingsLoadError() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadErr
}

// configPath 返回配置文件路径：应用数据目录/config.json
func (s *SettingsService) configPath() (string, error) {
	dir, err := appDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

func (s *SettingsService) load() {
	s.settings = Settings{
		Model: defaultModel, BaseURL: defaultBaseURL, UseGateway: true, UseTools: true,
		PiBinary:                   defaultPiBinary,
		CompactionEnabled:          true,
		CompactionReserveTokens:    defaultCompactionReserveTokens,
		CompactionKeepRecentTokens: defaultCompactionKeepRecentTokens,
		// 注意：这些默认值必须在「读文件之前」就位——配置文件不存在时函数会提前 return，
		// 放在后半段会导致全新安装拿到零值（主题为 ""、输出上限为 0）。
		ToolOutputMaxLines: defaultToolOutputMaxLines,
		ToolOutputMaxBytes: defaultToolOutputMaxBytes,
		Theme:              themeSystem,
		// 自动重试（P6）：默认开启，最多 3 次、1s 起指数退退避。
		RetryEnabled:     true,
		RetryMaxAttempts: defaultRetryMaxAttempts,
		RetryBaseDelayMs: defaultRetryBaseDelayMs,
		// ACL 沙箱（A4）：默认关闭——它会挡住「往工作区外写」的合法命令，
		// 由用户显式开启（与 SandboxAclEnabled 的注释一致）。
		SandboxAclEnabled:      false,
		PersistentShellEnabled: false,
		CodeModeEnabled:        false,
		SubagentEnabled:        false,
		TeamEnabled:            false,
		JobEnabled:             false,
	}
	// 让工具层立即拿到默认上限（同样不能等到读文件之后）。
	SetToolOutputLimits(s.settings.ToolOutputMaxLines, s.settings.ToolOutputMaxBytes)
	SetAclSandboxEnabled(s.settings.SandboxAclEnabled)
	// A7：持久 shell 开关同步到工具层（审计 A3：与 ACL 沙箱同一模式）。
	SetPersistentShellEnabled(s.settings.PersistentShellEnabled)
	// D2：read-before-edit 守卫开关（指针为 nil → 默认开启）。
	if s.settings.ObservationGuardEnabled != nil {
		SetObservationGuardEnabled(*s.settings.ObservationGuardEnabled)
	}
	// 清理历史超大输出落盘（P1-3）：控制 tool-output/ 目录规模，
	// 否则长期运行会无界增长。失败不阻塞启动（目录可能还不存在）。
	if dir, err := spillDir(); err == nil {
		_ = pruneSpillFiles(dir)
	}
	path, err := s.configPath()
	if err != nil {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	// 容忍 BOM（记事本/PowerShell 5.1 常见），否则用户的配置会被静默忽略。
	if err := json.Unmarshal(stripUTF8BOM(data), &s.settings); err != nil {
		// 不覆盖默认值，但把原因记下来：静默吞掉会让「配置不生效」无从排查。
		s.loadErr = fmt.Sprintf("config.json 解析失败（已使用默认值）: %v", err)
	}
	if s.settings.Model == "" {
		s.settings.Model = defaultModel
	}
	if s.settings.BaseURL == "" {
		s.settings.BaseURL = defaultBaseURL
	}
	if s.settings.PiBinary == "" {
		s.settings.PiBinary = defaultPiBinary
	}
	// 压缩：旧配置文件没有这些字段 → 采用默认值（enabled=true）。
	// 注意 CompactionEnabled 的 JSON 零值是 false，无法区分「未配置」与「显式关闭」，
	// 因此用 CompactionReserveTokens<=0 作为「该配置块从未写过」的判据。
	if s.settings.CompactionReserveTokens <= 0 {
		s.settings.CompactionEnabled = true
		s.settings.CompactionReserveTokens = defaultCompactionReserveTokens
	}
	if s.settings.CompactionKeepRecentTokens <= 0 {
		s.settings.CompactionKeepRecentTokens = defaultCompactionKeepRecentTokens
	}
	// 工具输出上限（P1-3）：同样用「<=0 表示未配置」判据。
	if s.settings.ToolOutputMaxLines <= 0 {
		s.settings.ToolOutputMaxLines = defaultToolOutputMaxLines
	}
	if s.settings.ToolOutputMaxBytes <= 0 {
		s.settings.ToolOutputMaxBytes = defaultToolOutputMaxBytes
	}
	// 主题（P5-6）：未配置时跟随系统。
	if s.settings.Theme == "" {
		s.settings.Theme = themeSystem
	}
	// MCP（P5-2）：规范化并过滤非法条目（空名/空命令/重名）。
	s.settings.MCPServers = sanitizeMCPServers(s.settings.MCPServers)
	// 生效：把上限推给工具层（进程级配置快照）。
	SetToolOutputLimits(s.settings.ToolOutputMaxLines, s.settings.ToolOutputMaxBytes)
}

// NewSettingsService 创建服务并加载已保存的设置。
func NewSettingsService() *SettingsService {
	s := &SettingsService{}
	s.load()
	return s
}

// GetSettings 返回当前设置（含 API Key 明文，仅供本机 UI 回显）。
func (s *SettingsService) GetSettings() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings
}

// SaveSettings 校验并保存设置到本地配置文件。
// 串行化整个「落盘 → 替换内存 → 应用进程级开关 → OnSave」提交序列：
// 否则并发保存可能出现「A 落盘先于 B、但 A 应用开关晚于 B」的磁盘与运行态错配。
func (s *SettingsService) SaveSettings(settings Settings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked(settings)
}

func (s *SettingsService) saveLocked(settings Settings) error {
	// 网关模式（UseGateway）下 API Key 由 DSH 网关管理（读取 ~/.dsh/openai-gateway/api-key），
	// 无需在设置中填写；仅在直连模式（或网关回退）时需要。
	if !settings.UseGateway && settings.APIKey == "" {
		return errors.New("API Key 不能为空")
	}
	if settings.Model == "" {
		settings.Model = defaultModel
	}
	if settings.BaseURL == "" {
		settings.BaseURL = defaultBaseURL
	}
	if settings.PiBinary == "" {
		settings.PiBinary = defaultPiBinary
	}
	// 压缩配置归一化：非法值钳制为安全默认，避免 0/负数导致「永不压缩」或除零。
	settings.CompactionReserveTokens = clampInt(settings.CompactionReserveTokens, 1024, 1<<20, defaultCompactionReserveTokens)
	settings.CompactionKeepRecentTokens = clampInt(settings.CompactionKeepRecentTokens, 0, 1<<20, defaultCompactionKeepRecentTokens)
	if settings.CompactionContextWindow < 0 {
		settings.CompactionContextWindow = 0
	}
	// 工具输出上限（P1-3）：钳制到安全区间。
	settings.ToolOutputMaxLines = clampInt(settings.ToolOutputMaxLines, 50, 100000, defaultToolOutputMaxLines)
	settings.ToolOutputMaxBytes = clampInt(settings.ToolOutputMaxBytes, 1024, 4<<20, defaultToolOutputMaxBytes)
	// 自动重试（P6）：钳制到安全区间。RetryEnabled 是 bool，
	// 配置文件缺失时保持默认 true（零值 false 会让「没写过配置」变成「关掉重试」，
	// 因此用一次显式的缺省判定，而不是依赖零值）。
	settings.RetryMaxAttempts = clampInt(settings.RetryMaxAttempts, 0, 10, defaultRetryMaxAttempts)
	settings.RetryBaseDelayMs = clampInt(settings.RetryBaseDelayMs, 100, 60000, defaultRetryBaseDelayMs)
	// 主题（P5-6）：非法值回退跟随系统。
	if settings.Theme != themeDark && settings.Theme != themeLight {
		settings.Theme = themeSystem
	}
	// MCP（P5-2）：规范化并过滤非法条目（空名/空命令/重名）。
	settings.MCPServers = sanitizeMCPServers(settings.MCPServers)
	// M1：外部插件配置清洗（对齐 sanitizeMCPServers）——UI 编辑器让普通用户
	// 也能配置这个面，空名/空命令/重复名必须在保存时兜底，否则运行期
	// enabledFor/start 会遇到不可预期状态。
	settings.ExternalPlugins = sanitizeExternalPlugins(settings.ExternalPlugins)
	// 项目指引 glob（A3）：规范化（trim/去空/去重/限长）。
	settings.InstructionGlobs = sanitizeInstructionGlobs(settings.InstructionGlobs)
	// Envoy NACK 原则（architecture-studies §6.4）：配置更新被拒时沿用最后有效配置。
	// 先完成序列化与原子落盘，全部成功后才替换内存并应用进程级副作用；
	// 否则磁盘是旧配置、内存与全局开关已切新值的「半接受」状态会撕裂配置。
	path, err := s.configPath()
	if err != nil {
		return fmt.Errorf("获取配置目录失败: %w", err)
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicWriteFile(path, data, 0o600); err != nil {
		return err
	}
	s.settings = settings
	// 立即生效（无需重启）：更新工具层上限。
	SetToolOutputLimits(settings.ToolOutputMaxLines, settings.ToolOutputMaxBytes)
	// A4：ACL 沙箱开关立即生效（进程级配置，与输出上限同构）。
	SetAclSandboxEnabled(settings.SandboxAclEnabled)
	// A7：持久 shell 开关立即生效（审计 A3：与 ACL 沙箱同一模式）。
	SetPersistentShellEnabled(settings.PersistentShellEnabled)
	// D2：read-before-edit 守卫开关立即生效（nil = 保持现状）。
	if settings.ObservationGuardEnabled != nil {
		SetObservationGuardEnabled(*settings.ObservationGuardEnabled)
	}
	// P1：DSH 插件宿主开关立即生效（关闭时终止长驻进程；开启按需启动）。
	SetDshPluginHostEnabled(settings.DshPluginHostEnabled, settings.DshPluginHostDir, settings.DshPluginHostNode)
	// 落盘后再回调（契约：回调内不得再调用 SaveSettings），使 MCP 注册表即时生效（P5-2）。
	if s.OnSave != nil {
		s.OnSave(settings)
	}
	return nil
}

// maxInstructionGlobs 项目指引 glob 的数量上限（防止配置写错导致扫描爆炸）。
const maxInstructionGlobs = 16

// maxInstructionGlobLen 单个 glob 的长度上限（正常 glob 不会超过几十字符）。
const maxInstructionGlobLen = 256

// sanitizeInstructionGlobs 规范化项目指引 glob：trim、去空、限长、去重、限量。
// 非法条目直接丢弃（不报错）——glob 是可选增强，写错了不该让整个设置保存失败。
func sanitizeInstructionGlobs(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, g := range in {
		g = strings.TrimSpace(g)
		if g == "" || len(g) > maxInstructionGlobLen {
			continue
		}
		if seen[g] {
			continue
		}
		seen[g] = true
		out = append(out, g)
		if len(out) >= maxInstructionGlobs {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
