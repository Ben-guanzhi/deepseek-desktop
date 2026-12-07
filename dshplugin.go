package main

// dshplugin.go — DSH 插件宿主桥（P1 / PLUGIN_HOSTING_EVAL.md 路径 B'）。
//
// Go 侧职责：管理 plugin-host.js（Node 子进程）的生命周期，
// 经 stdin/stdout JSONL 协议对话：
//   hello（加载插件目录）→ ready（插件清单）→ waterfall（桥接事件）→ waterfall-result
//
// 与 externalplugin.go 的关系：同一行协议风格（每行一个 JSON），但语义是
// Cordis 瀑布（多 listener 链式改写）而非单插件 Block/Rewrite。
// 宿主进程长期驻留（一次加载全部插件），不是每调用一次进程。

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// dshPluginConfig 用户在 Settings 里配置的 DSH 插件宿主（M1 编辑器同款面）。
type dshPluginConfig struct {
	Enabled    bool   `json:"enabled"`
	PluginsDir string `json:"pluginsDir"`
	NodePath   string `json:"nodePath,omitempty"` // 空 = PATH 上的 node
}

// dshPluginHost 长驻宿主进程。
type dshPluginHost struct {
	mu          sync.Mutex
	cmd         *exec.Cmd
	stdin       interface{ Write([]byte) (int, error) }
	closed      bool
	pending     map[string]chan dshWaterfallResult
	nextID      int
	plugins     []dshPluginInfo
	failed      []dshPluginInfo
	configs     map[string]any // P2-2：插件 Config schema（schemastery → 简化描述）
	emitBacklog int            // P3-1：观察型事件在途计数（积压保护）
	emitDropped int            // P3-1：累计丢弃数
	startedAt   time.Time
}

// dshPluginInfo ready 消息里的插件条目。
type dshPluginInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Reason  string `json:"reason,omitempty"`
}

// dshHostSnapshot 前端展示快照（Wails 绑定）。
type dshHostSnapshot struct {
	Enabled bool            `json:"enabled"`
	Running bool            `json:"running"`
	Dir     string          `json:"dir"`
	Plugins []dshPluginInfo `json:"plugins"`
	Failed  []dshPluginInfo `json:"failed"`
	Configs map[string]any  `json:"configs,omitempty"`
}

// dshWaterfallResult 瀑布回传。
type dshWaterfallResult struct {
	Payload  map[string]any `json:"payload"`
	Modified bool           `json:"modified"`
	Error    string         `json:"error,omitempty"`
}

// dshHostSettings 进程级配置（settings.go 注入）。
var (
	dshHostMu       sync.Mutex
	dshHostEnabled  = false
	dshHostDir      = ""
	dshHostNodePath = ""
)

// SetDshPluginHostEnabled 配置开关（保存设置时立即生效）。
func SetDshPluginHostEnabled(enabled bool, dir, nodePath string) {
	dshHostMu.Lock()
	dshHostEnabled, dshHostDir, dshHostNodePath = enabled, strings.TrimSpace(dir), strings.TrimSpace(nodePath)
	dshHostMu.Unlock()
	// 关闭时终止长驻进程（下次调用按需重启）
	if !enabled {
		if h := dshHostSingleton(); h != nil {
			h.shutdown()
		}
	}
}

// dshHostEnabledNow 当前开关状态快照。
func dshHostEnabledNow() (bool, string, string) {
	dshHostMu.Lock()
	defer dshHostMu.Unlock()
	return dshHostEnabled, dshHostDir, dshHostNodePath
}

// 单例
var (
	dshHostInstance *dshPluginHost
	dshHostInstMu   sync.Mutex
)

func dshHostSingleton() *dshPluginHost {
	dshHostInstMu.Lock()
	defer dshHostInstMu.Unlock()
	return dshHostInstance
}

// nodeCandidate 候选 node 路径（显式配置优先，其次 PATH，再常见安装位置）。
func nodeCandidate(configured string) (string, error) {
	if configured != "" {
		if !fileExists(configured) {
			return "", fmt.Errorf("配置的 node 不存在: %s", configured)
		}
		return configured, nil
	}
	if p, err := exec.LookPath("node"); err == nil {
		return p, nil
	}
	// P3-2 兜底：常见安装位置（Windows）
	for _, p := range []string{
		`C:\Program Files\nodejs\node.exe`,
		`C:\Program Files (x86)\nodejs\node.exe`,
		os.ExpandEnv(`${LOCALAPPDATA}\Programs\nodejs\node.exe`),
		os.ExpandEnv(`${LOCALAPPDATA}\Volta\bin\node.exe`),
		os.ExpandEnv(`${APPDATA}\nvm\node.exe`),
	} {
		if p != "" && fileExists(p) {
			return p, nil
		}
	}
	return "", fmt.Errorf("未找到 Node.js（需要 ≥ 20）——请安装 Node.js 或在设置里指定 node 路径（dshPluginHostNode）")
}

// getDshPluginHost 取（或启动）长驻宿主进程。
func getDshPluginHost(ctx context.Context) (*dshPluginHost, error) {
	enabled, dir, nodePath := dshHostEnabledNow()
	if !enabled {
		return nil, fmt.Errorf("DSH 插件宿主未启用（设置 → 插件 → DSH 插件宿主）")
	}
	if dir == "" {
		return nil, fmt.Errorf("插件目录未配置")
	}
	dshHostInstMu.Lock()
	defer dshHostInstMu.Unlock()
	if dshHostInstance != nil && dshHostInstance.isAlive() {
		return dshHostInstance, nil
	}
	// 重启
	if dshHostInstance != nil {
		dshHostInstance.shutdown()
	}
	nodeExe, err := nodeCandidate(nodePath)
	if err != nil {
		return nil, err
	}
	hostJS := dshHostScriptPath()
	cmd := exec.Command(nodeExe, hostJS)
	// P2 审计修复：Node 22 的 require(esm) 会重建内部解析器，运行时注入的
	// Module._resolveFilename 回退被绕过——改用 NODE_PATH 遗留解析链把
	// cordis-runtime/node_modules 交给 Node 原生解析（实测有效且最稳）。
	cmd.Env = append(os.Environ(), "NODE_PATH="+filepath.Join(filepath.Dir(hostJS), "node_modules"))
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = nil // stderr 由宿主转为 log 消息，Go 侧不直接读
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动插件宿主失败（需要 Node.js ≥ 20）: %w", err)
	}
	h := &dshPluginHost{
		cmd:     cmd,
		stdin:   stdinPipe,
		pending: map[string]chan dshWaterfallResult{},
	}
	dshHostInstance = h

	// 读循环：分发 waterfall-result / 收集 ready 与日志
	readyCh := make(chan struct{}, 1)
	go func() {
		sc := bufio.NewScanner(stdoutPipe)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := sc.Text()
			var msg struct {
				Op       string          `json:"op"`
				ID       string          `json:"id"`
				Payload  map[string]any  `json:"payload"`
				Modified bool            `json:"modified"`
				Error    string          `json:"error"`
				Text     string          `json:"text"`
				Level    string          `json:"level"`
				Plugins  []dshPluginInfo `json:"plugins"`
				Failed   []dshPluginInfo `json:"failed"`
				Configs  map[string]any  `json:"configs"`
			}
			if json.Unmarshal([]byte(line), &msg) != nil {
				continue
			}
			switch msg.Op {
			case "ready":
				h.mu.Lock()
				h.plugins, h.failed, h.configs = msg.Plugins, msg.Failed, msg.Configs
				h.mu.Unlock()
				select {
				case readyCh <- struct{}{}:
				default:
				}
			case "waterfall-result":
				h.mu.Lock()
				ch := h.pending[msg.ID]
				delete(h.pending, msg.ID)
				h.mu.Unlock()
				if ch != nil {
					ch <- dshWaterfallResult{Payload: msg.Payload, Modified: msg.Modified, Error: msg.Error}
				}
			case "log":
				logPluginHostLine(msg.Level, msg.Text)
			case "error":
				logPluginHostLine("error", msg.Text)
			}
		}
		// stdout EOF = 宿主退出：唤醒所有等待者（防挂死）
		h.mu.Lock()
		for id, ch := range h.pending {
			ch <- dshWaterfallResult{Payload: map[string]any{}, Modified: false, Error: "宿主进程已退出"}
			delete(h.pending, id)
		}
		h.mu.Unlock()
	}()

	// 握手：hello → 等 ready（10s 超时）
	hello := map[string]any{"op": "hello", "pluginsDir": dir}
	if err := h.sendJSON(hello); err != nil {
		h.shutdown()
		return nil, err
	}
	select {
	case <-readyCh:
	case <-time.After(10 * time.Second):
		h.shutdown()
		return nil, fmt.Errorf("插件宿主握手超时（10s）——检查插件目录与 Node 版本")
	case <-ctx.Done():
		h.shutdown()
		return nil, ctx.Err()
	}
	return h, nil
}

// dshHostScriptPath 宿主脚本绝对路径（third_party/cordis-runtime/plugin-host.js，随项目分发）。
// 相对可执行文件工作目录不可靠（测试/服务模式下 cwd 不同）——定位锚：本 Go 源文件编译进
// 二进制，运行目录即项目根（Wails 桌面应用以项目根启动；开发期 go test 以包目录=项目根运行）。
func dshHostScriptPath() string {
	return filepath.Join(mustProjectRoot(), "third_party", "cordis-runtime", "plugin-host.js")
}

// mustProjectRoot 项目根定位（探测锚：third_party/cordis-runtime/plugin-host.js 存在）。
// 从 cwd 向上找至多 4 层；找不到回退 cwd（保持旧行为）。
func mustProjectRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return "."
	}
	for i := 0; i < 4; i++ {
		if fileExists(filepath.Join(dir, "third_party", "cordis-runtime", "plugin-host.js")) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "."
}

// sendJSON 写一行 JSON 到宿主 stdin。
func (h *dshPluginHost) sendJSON(v any) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return fmt.Errorf("宿主已关闭")
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = h.stdin.Write(append(data, '\n'))
	return err
}

// EmitAsync 观察型事件异步转发（P3-1 llm/stream）：
// 独立 goroutine 写 stdin；宿主忙/慢时**丢弃积压**（带计数日志）——
// 流式循环零阻塞，观察型语义下丢帧无害。宿主未运行时静默跳过。
func (h *dshPluginHost) EmitAsync(event string, payload map[string]any) {
	if h == nil || !h.isAlive() {
		return
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	// 积压保护：>64 条未写完的异步事件 → 丢弃本条（计数）
	if h.emitBacklog >= 64 {
		h.emitDropped++
		h.mu.Unlock()
		return
	}
	h.emitBacklog++
	h.mu.Unlock()
	go func() {
		err := h.sendJSON(map[string]any{"op": "emit", "event": event, "payload": payload})
		h.mu.Lock()
		h.emitBacklog--
		if err != nil {
			h.emitDropped++
		}
		dropped := h.emitDropped
		h.mu.Unlock()
		// 每丢 256 条记一次日志（防刷屏）
		if dropped > 0 && dropped%256 == 0 {
			log.Printf("[dsh-plugin-host:warn] llm/stream 观察事件积压丢弃累计 %d 条（宿主消费慢）", dropped)
		}
	}()
}

// RunWaterfall 把 Go 侧事件交给插件瀑布（阻塞等结果；ctx 可取消）。
// modified=false 且 error 空 → 无插件参与或未改写，调用方按原 payload 继续。
func (h *dshPluginHost) RunWaterfall(ctx context.Context, event string, payload map[string]any) (dshWaterfallResult, error) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return dshWaterfallResult{}, fmt.Errorf("宿主已关闭")
	}
	h.nextID++
	id := fmt.Sprintf("w%d", h.nextID)
	ch := make(chan dshWaterfallResult, 1)
	h.pending[id] = ch
	h.mu.Unlock()

	if err := h.sendJSON(map[string]any{"op": "waterfall", "event": event, "id": id, "payload": payload}); err != nil {
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
		return dshWaterfallResult{}, err
	}
	select {
	case res := <-ch:
		return res, nil
	case <-ctx.Done():
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
		return dshWaterfallResult{}, ctx.Err()
	case <-time.After(10 * time.Second):
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
		return dshWaterfallResult{Payload: payload, Modified: false}, fmt.Errorf("插件瀑布超时（10s）——按原载荷继续")
	}
}

// ListPlugins 当前加载的插件清单（前端展示用）。
func (h *dshPluginHost) ListPlugins() ([]dshPluginInfo, []dshPluginInfo) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.plugins, h.failed
}

func (h *dshPluginHost) isAlive() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.closed && h.cmd != nil && h.cmd.Process != nil
}

// shutdown 终止宿主进程（幂等）。
func (h *dshPluginHost) shutdown() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	cmd := h.cmd
	// 唤醒全部等待者
	for id, ch := range h.pending {
		ch <- dshWaterfallResult{Payload: map[string]any{}, Modified: false, Error: "宿主已关闭"}
		delete(h.pending, id)
	}
	h.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		killWholeTree(cmd)
		go func() { _ = cmd.Wait() }()
	}
}

// logPluginHostLine 宿主日志 → 应用日志（log 标准库；前缀可检索）。
func logPluginHostLine(level, text string) {
	level = strings.TrimSpace(level)
	if level == "" {
		level = "info"
	}
	log.Printf("[dsh-plugin-host:%s] %s", level, sanitizeLogText(text))
}

// ── Wails 绑定（P2-3 前端管理面）─────────────────────────────────

// DshPluginHostSnapshot 拉取宿主状态快照（未启用/未运行返回 enabled/running=false）。
// 端到端代价：未运行时不会自动启动（快照是被动查询）——启动由设置保存或首次瀑布触发。
func (c *ChatService) DshPluginHostSnapshot() dshHostSnapshot {
	enabled, dir, _ := dshHostEnabledNow()
	snap := dshHostSnapshot{Enabled: enabled, Dir: dir}
	if h := dshHostSingleton(); h != nil && h.isAlive() {
		snap.Running = true
		snap.Plugins, snap.Failed = h.ListPlugins()
		snap.Configs = h.configs
	}
	return snap
}

// DshPluginHostReload 显式（重）启动宿主并加载插件目录（前端「刷新」按钮）。
func (c *ChatService) DshPluginHostReload() (dshHostSnapshot, error) {
	enabled, dir, _ := dshHostEnabledNow()
	if !enabled {
		return dshHostSnapshot{Enabled: false}, fmt.Errorf("DSH 插件宿主未启用")
	}
	if h := dshHostSingleton(); h != nil {
		h.shutdown()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	h, err := getDshPluginHost(ctx)
	if err != nil {
		return dshHostSnapshot{Enabled: true, Dir: dir}, err
	}
	plugins, failed := h.ListPlugins()
	return dshHostSnapshot{Enabled: true, Running: true, Dir: dir, Plugins: plugins, Failed: failed, Configs: h.configs}, nil
}

// sanitizeLogText 去控制字符（日志单行约束）。
func sanitizeLogText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, s)
}
