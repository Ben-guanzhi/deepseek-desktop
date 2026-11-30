package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DSH 本地 OpenAI 网关（dsh-providers-hub 插件）接入。
// 插件在 DSH profile 中以本地网关形态暴露 OpenAI 兼容接口：
//
//	GET  http://127.0.0.1:8326/v1/models            模型目录
//	GET  http://127.0.0.1:8326/v1/reasoning-efforts  推理档位
//	POST http://127.0.0.1:8326/v1/chat/completions   流式对话
//
// 鉴权：Authorization: Bearer <key>，Key 取自 DSH_OPENAI_GATEWAY_API_KEY 环境变量，
// 未设置时读取 $DSH_HOME/openai-gateway/api-key（DSH_HOME 默认 ~/.dsh）。
// 默认仅绑定 127.0.0.1:8326；host/port 由 DSH_OPENAI_GATEWAY_HOST/_PORT 覆盖。
const (
	envHubGatewayHost = "DSH_OPENAI_GATEWAY_HOST"
	envHubGatewayPort = "DSH_OPENAI_GATEWAY_PORT"
	envHubGatewayKey  = "DSH_OPENAI_GATEWAY_API_KEY"
	envDSHHome        = "DSH_HOME"
	envDSHProfile     = "DSH_DESKTOP_PROFILE" // 测试覆盖：覆盖 DSH profile 目录

	defaultHubGatewayHost = "127.0.0.1"
	defaultHubGatewayPort = 8326

	hubProbeTimeout = 4 * time.Second
	hubCacheTTL     = 15 * time.Second
	hubMaxBodyBytes = 4 << 20
	hubAPISuffixV1  = "/v1"
)

// HubModel 网关模型目录项。
type HubModel struct {
	ID            string   `json:"id"`            // provider/model 路由 ID
	Name          string   `json:"name"`          // 展示名（如 DeepSeek-V4.1-Flash）
	OwnedBy       string   `json:"ownedBy"`       // provider key
	ContextWindow int64    `json:"contextWindow"` // 上下文窗口（token）
	Input         []string `json:"input"`         // 输入模态（text/image）
	HasReasoning  bool     `json:"hasReasoning"`  // 是否支持推理档位
}

// HubReasoningEffort 某模型的推理档位视图。
// OpenAIOfforts 是客户端可发送的规范值（由网关映射到模型私有档位）。
type HubReasoningEffort struct {
	ID            string   `json:"id"`
	Default       string   `json:"default"`
	OpenAIOfforts []string `json:"openaiEfforts"`
}

// HubGatewayStatus 网关探测结果。
type HubGatewayStatus struct {
	Available bool   `json:"available"`
	BaseURL   string `json:"baseURL"`
	Message   string `json:"message"`
}

// hubGateway 网关连接配置（含 API Key）。
type hubGateway struct {
	BaseURL string // e.g. http://127.0.0.1:8326/v1
	APIKey  string
}

// hubHome 返回 DSH 根目录（DSH_HOME 环境变量或 ~/.dsh）。
func hubHome() string {
	if h := os.Getenv(envDSHHome); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".dsh")
}

// hubKeyPath 返回网关 API Key 文件路径。
func hubKeyPath() string {
	return filepath.Join(hubHome(), "openai-gateway", "api-key")
}

// hubConfigFromEnv 解析网关 host/port/key（env → 文件），不探测。
func hubConfigFromEnv() hubGateway {
	host := os.Getenv(envHubGatewayHost)
	if host == "" {
		host = defaultHubGatewayHost
	}
	port := defaultHubGatewayPort
	if p := os.Getenv(envHubGatewayPort); p != "" {
		if n, err := strconv.Atoi(p); err == nil && n > 0 && n < 65536 {
			port = n
		}
	}
	key := os.Getenv(envHubGatewayKey)
	if key == "" {
		if data, err := os.ReadFile(hubKeyPath()); err == nil {
			key = strings.TrimSpace(string(data))
		}
	}
	return hubGateway{
		BaseURL: fmt.Sprintf("http://%s:%d%s", host, port, hubAPISuffixV1),
		APIKey:  key,
	}
}

// hubGet 对网关执行 GET，返回响应体与状态码。
func hubGet(gw hubGateway, path string) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), hubProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gw.BaseURL+path, nil)
	if err != nil {
		return nil, 0, err
	}
	if gw.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+gw.APIKey)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, hubMaxBodyBytes))
	return body, resp.StatusCode, nil
}

// DetectHubGateway 探测 DSH 本地网关是否可用。
//   - 200：可用（已认证）
//   - 401：网关在运行但 API Key 无效
//   - 连接失败/其它：不可用
func DetectHubGateway() HubGatewayStatus {
	gw := hubConfigFromEnv()
	_, code, err := hubGet(gw, "/models")
	if err != nil {
		return HubGatewayStatus{Available: false, BaseURL: gw.BaseURL,
			Message: "网关不可达: " + err.Error()}
	}
	switch code {
	case http.StatusOK:
		return HubGatewayStatus{Available: true, BaseURL: gw.BaseURL}
	case http.StatusUnauthorized:
		return HubGatewayStatus{Available: false, BaseURL: gw.BaseURL,
			Message: "网关已启动但 API Key 无效（请检查 " + hubKeyPath() + " 或设置 " + envHubGatewayKey + "）"}
	default:
		return HubGatewayStatus{Available: false, BaseURL: gw.BaseURL,
			Message: fmt.Sprintf("网关返回 HTTP %d", code)}
	}
}

// hubModelsResponse /v1/models 响应。
type hubModelsResponse struct {
	Object string `json:"object"`
	Data   []struct {
		ID            string           `json:"id"`
		Name          string           `json:"name"`
		OwnedBy       string           `json:"owned_by"`
		ContextWindow int64            `json:"context_window"`
		Input         []string         `json:"input"`
		Reasoning     *json.RawMessage `json:"reasoning"`
	} `json:"data"`
}

// ListHubModels 拉取网关模型目录。
func ListHubModels() ([]HubModel, error) {
	gw := hubConfigFromEnv()
	body, code, err := hubGet(gw, "/models")
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("网关返回 HTTP %d", code)
	}
	var resp hubModelsResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("解析模型目录失败: %w", err)
	}
	out := make([]HubModel, 0, len(resp.Data))
	for _, m := range resp.Data {
		out = append(out, HubModel{
			ID:            m.ID,
			Name:          m.Name,
			OwnedBy:       m.OwnedBy,
			ContextWindow: m.ContextWindow,
			Input:         m.Input,
			HasReasoning:  m.Reasoning != nil,
		})
	}
	return out, nil
}

// hubEffortsResponse /v1/reasoning-efforts 响应。
type hubEffortsResponse struct {
	Canonical []string `json:"canonical"`
	Data      []struct {
		ID            string   `json:"id"`
		Default       string   `json:"default"`
		OpenAIOfforts []string `json:"openai_efforts"`
	} `json:"data"`
}

// HubAccount DSH jet-hub 账号池中的单个账号（多 provider 凭证）。
// 只读视图：账号由 DSH 插件（dsh-providers-hub）管理登录/刷新，本应用仅展示。
type HubAccount struct {
	ID              string           `json:"id"`
	Provider        string           `json:"provider"`
	Nickname        string           `json:"nickname"`
	Enabled         bool             `json:"enabled"`
	Refreshable     bool             `json:"refreshable"`
	CreatedAt       int64            `json:"createdAt"`
	ExpiresAt       int64            `json:"expiresAt"`
	CredentialRef   string           `json:"credentialRef"`
	ModelRateLimits map[string]int64 `json:"modelRateLimits"` // 模型 → 额度重置时间戳
}

// ListHubAccounts 读取 DSH jet-hub 账号池（~/.dsh/jet-hub/state.json），
// 供前端展示多 provider 账号/额度状态。解析失败返回空列表（不阻断）。
func ListHubAccounts() ([]HubAccount, error) {
	data, err := os.ReadFile(filepath.Join(hubHome(), "jet-hub", "state.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var st struct {
		Accounts []HubAccount `json:"accounts"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		// 注释承诺「解析失败返回空列表（不阻断）」：此数据是只读展示，
		// 格式异常不应让设置页整体报错。
		return nil, nil
	}
	return st.Accounts, nil
}

// HubCheckinChannel 单个 provider 的签到状态（auto-checkin.json channels 项）。
type HubCheckinChannel struct {
	Provider string `json:"provider"`
	Text     string `json:"text"` // 如 "本轮已处理" / "无签到接口" / "需手动签到" / "1 个今天已领"
}

// HubCheckin DSH 签到/信用领取状态（auto-checkin.json，只读）。
// 信用领取由 DSH 插件（dsh-codearts-auth）自动执行，本应用仅展示状态。
type HubCheckin struct {
	Enabled    bool                `json:"enabled"`
	Times      []string            `json:"times"` // 每日签到时刻（如 ["09:00","21:00"]）
	LastDate   string              `json:"lastDate"`
	LastResult string              `json:"lastResult"`
	LastAt     int64               `json:"lastAt"`
	Channels   []HubCheckinChannel `json:"channels"`
}

// ListHubCheckin 读取 DSH 签到/信用领取状态（~/.dsh/jet-hub/auto-checkin.json）。
func ListHubCheckin() (*HubCheckin, error) {
	data, err := os.ReadFile(filepath.Join(hubHome(), "jet-hub", "auto-checkin.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var c HubCheckin
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, nil // 只读展示，解析失败不阻断
	}
	return &c, nil
}

// HubUsageModel 单模型单日用量（.codearts-usage.json models 项）。
type HubUsageModel struct {
	Name            string `json:"name"`
	Requests        int64  `json:"requests"`
	TotalTokens     int64  `json:"totalTokens"`
	CachedTokens    int64  `json:"cachedTokens"`
	ReasoningTokens int64  `json:"reasoningTokens"`
}

// HubUsageDay 单日用量汇总（按天聚合 .codearts-usage.json）。
type HubUsageDay struct {
	Date            string          `json:"date"`
	Requests        int64           `json:"requests"`
	TotalTokens     int64           `json:"totalTokens"`
	CachedTokens    int64           `json:"cachedTokens"`
	ReasoningTokens int64           `json:"reasoningTokens"`
	Models          []HubUsageModel `json:"models"` // 当日按模型明细（请求数降序）
}

// HubUsage DSH 用量统计（.codearts-usage.json，只读）。
// 返回最近 N 天（默认 7），按日期倒序。
type HubUsage struct {
	Days []HubUsageDay `json:"days"`
}

// ListHubUsage 读取 DSH 用量统计（~/.dsh/.codearts-usage.json）。
// 按天聚合 requests/tokens，并给出当日模型明细；解析失败返回空（不阻断）。
func ListHubUsage(limitDays int) (*HubUsage, error) {
	if limitDays <= 0 {
		limitDays = 7
	}
	data, err := os.ReadFile(filepath.Join(hubHome(), ".codearts-usage.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return &HubUsage{}, nil
		}
		return nil, err
	}
	var st struct {
		Days map[string]struct {
			Models map[string]struct {
				Requests         int64 `json:"requests"`
				PromptTokens     int64 `json:"promptTokens"`
				CompletionTokens int64 `json:"completionTokens"`
				TotalTokens      int64 `json:"totalTokens"`
				CachedTokens     int64 `json:"cachedTokens"`
				ReasoningTokens  int64 `json:"reasoningTokens"`
			} `json:"models"`
		} `json:"days"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return &HubUsage{}, nil // 只读展示，解析失败不阻断
	}
	// 排序日期（倒序）
	dates := make([]string, 0, len(st.Days))
	for d := range st.Days {
		dates = append(dates, d)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dates)))
	if len(dates) > limitDays {
		dates = dates[:limitDays]
	}
	usage := &HubUsage{Days: make([]HubUsageDay, 0, len(dates))}
	for _, d := range dates {
		day := st.Days[d]
		ud := HubUsageDay{Date: d}
		for name, m := range day.Models {
			ud.Requests += m.Requests
			ud.TotalTokens += m.TotalTokens
			ud.CachedTokens += m.CachedTokens
			ud.ReasoningTokens += m.ReasoningTokens
			ud.Models = append(ud.Models, HubUsageModel{
				Name: name, Requests: m.Requests, TotalTokens: m.TotalTokens,
				CachedTokens: m.CachedTokens, ReasoningTokens: m.ReasoningTokens,
			})
		}
		// 模型明细按请求数降序
		sort.Slice(ud.Models, func(i, j int) bool {
			if ud.Models[i].Requests != ud.Models[j].Requests {
				return ud.Models[i].Requests > ud.Models[j].Requests
			}
			return ud.Models[i].Name < ud.Models[j].Name
		})
		usage.Days = append(usage.Days, ud)
	}
	return usage, nil
}

// ListHubReasoningEfforts 拉取各模型推理档位视图。
func ListHubReasoningEfforts() ([]HubReasoningEffort, error) {
	gw := hubConfigFromEnv()
	body, code, err := hubGet(gw, "/reasoning-efforts")
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("网关返回 HTTP %d", code)
	}
	var resp hubEffortsResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("解析推理档位失败: %w", err)
	}
	out := make([]HubReasoningEffort, 0, len(resp.Data))
	for _, m := range resp.Data {
		out = append(out, HubReasoningEffort{
			ID:            m.ID,
			Default:       m.Default,
			OpenAIOfforts: m.OpenAIOfforts,
		})
	}
	return out, nil
}

// hubProbeCache 缓存最近一次网关探测结果，避免每条消息都探测。
var hubProbeCache struct {
	mu      sync.Mutex
	at      time.Time
	gw      hubGateway
	ok      bool
	probing bool // 是否有 goroutine 正在锁外探测
}

// cachedHubGateway 返回可用的网关配置（缓存 15s）。不可用返回 false。
// 关键：4s 超时的网络探测必须在锁外进行。旧实现持锁做 I/O，
// 并发聊天请求会全部串行阻塞在这把互斥锁上（见 ANALYSIS.md §2 E5）。
// 用「探测中」标志 + double-check 让并发请求复用同一次探测结果。
func cachedHubGateway() (hubGateway, bool) {
	hubProbeCache.mu.Lock()
	if time.Since(hubProbeCache.at) < hubCacheTTL {
		gw, ok := hubProbeCache.gw, hubProbeCache.ok
		hubProbeCache.mu.Unlock()
		return gw, ok
	}
	if hubProbeCache.probing {
		// 已有 goroutine 在探测：短暂等待其完成，再读缓存。
		hubProbeCache.mu.Unlock()
		for i := 0; i < 50; i++ {
			time.Sleep(20 * time.Millisecond)
			hubProbeCache.mu.Lock()
			done := !hubProbeCache.probing
			gw, ok := hubProbeCache.gw, hubProbeCache.ok
			hubProbeCache.mu.Unlock()
			if done {
				return gw, ok
			}
		}
		return hubConfigFromEnv(), false
	}
	hubProbeCache.probing = true
	hubProbeCache.mu.Unlock()

	// ── 锁外网络 I/O ──
	gw := hubConfigFromEnv()
	_, code, err := hubGet(gw, "/models")
	ok := err == nil && code == http.StatusOK

	hubProbeCache.mu.Lock()
	hubProbeCache.at = time.Now()
	hubProbeCache.gw = gw
	hubProbeCache.ok = ok
	hubProbeCache.probing = false
	hubProbeCache.mu.Unlock()
	return gw, ok
}
