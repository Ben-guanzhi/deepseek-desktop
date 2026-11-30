package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// startFakeHubGateway 启动假 DSH 网关，返回 host/port（用于覆盖 DSH_OPENAI_GATEWAY_*）。
// /v1/models 与 /v1/reasoning-efforts 返回固定目录；Bearer 须为 test-key，否则 401。
func startFakeHubGateway(t *testing.T) (host string, port int) {
	t.Helper()
	mux := http.NewServeMux()
	models := map[string]any{
		"object": "list",
		"data": []map[string]any{
			{"id": "deepseek-account/deepseek-flash", "object": "model", "owned_by": "deepseek-account", "name": "DeepSeek-V4.1-Flash", "context_window": 1048576, "input": []string{"text"}, "reasoning": map[string]any{"default": "high", "openai_efforts": []string{"none", "low", "high", "max"}}},
			{"id": "radeon/GLM-5.3-Flash", "object": "model", "owned_by": "radeon", "name": "GLM-5.3-Flash", "context_window": 262144, "input": []string{"text"}},
		},
	}
	efforts := map[string]any{
		"object":    "list",
		"canonical": []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"},
		"data": []map[string]any{
			{"id": "deepseek-account/deepseek-flash", "default": "high", "openai_efforts": []string{"none", "low", "high", "max"}},
		},
	}
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(models)
	})
	mux.HandleFunc("/v1/reasoning-efforts", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(efforts)
	})
	srv := httptest.NewServer(mux)
	u, _ := url.Parse(srv.URL)
	port, _ = strconv.Atoi(u.Port())
	t.Cleanup(srv.Close)
	return u.Hostname(), port
}

// setGatewayEnv 将网关 env 指向假网关并重置探测缓存。
func setGatewayEnv(t *testing.T, host string, port int) {
	t.Helper()
	t.Setenv(envHubGatewayHost, host)
	t.Setenv(envHubGatewayPort, strconv.Itoa(port))
	t.Setenv(envHubGatewayKey, "test-key")
	resetHubProbeCache()
}

// resetHubProbeCache 清空全局网关探测缓存（测试隔离）。
func resetHubProbeCache() {
	hubProbeCache.mu.Lock()
	defer hubProbeCache.mu.Unlock()
	hubProbeCache.at = time.Time{}
}

func TestDetectHubGatewayAvailable(t *testing.T) {
	host, port := startFakeHubGateway(t)
	setGatewayEnv(t, host, port)
	st := DetectHubGateway()
	if !st.Available {
		t.Fatalf("期望网关可用，实际 %+v", st)
	}
	if !strings.Contains(st.BaseURL, "/v1") {
		t.Fatalf("BaseURL 应含 /v1: %s", st.BaseURL)
	}
}

func TestDetectHubGatewayUnauthorized(t *testing.T) {
	host, port := startFakeHubGateway(t)
	t.Setenv(envHubGatewayHost, host)
	t.Setenv(envHubGatewayPort, strconv.Itoa(port))
	t.Setenv(envHubGatewayKey, "wrong-key")
	resetHubProbeCache()
	st := DetectHubGateway()
	if st.Available {
		t.Fatalf("错误 Key 时不应可用，实际 %+v", st)
	}
	if !strings.Contains(st.Message, "API Key") {
		t.Fatalf("应提示 API Key 无效: %s", st.Message)
	}
}

func TestDetectHubGatewayUnreachable(t *testing.T) {
	t.Setenv(envHubGatewayHost, "127.0.0.1")
	t.Setenv(envHubGatewayPort, "1") // 几乎必然无监听
	t.Setenv(envHubGatewayKey, "x")
	resetHubProbeCache()
	st := DetectHubGateway()
	if st.Available {
		t.Fatalf("不可达网关不应可用，实际 %+v", st)
	}
}

func TestListHubModels(t *testing.T) {
	host, port := startFakeHubGateway(t)
	setGatewayEnv(t, host, port)
	models, err := ListHubModels()
	if err != nil {
		t.Fatalf("ListHubModels: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("期望 2 个模型，实际 %d", len(models))
	}
	if models[0].ID != "deepseek-account/deepseek-flash" {
		t.Fatalf("首个模型 ID 不符: %s", models[0].ID)
	}
	if models[0].ContextWindow != 1048576 {
		t.Fatalf("ContextWindow 不符: %d", models[0].ContextWindow)
	}
	if !models[0].HasReasoning {
		t.Fatalf("deepseek-flash 应有推理档位")
	}
	if models[1].HasReasoning {
		t.Fatalf("GLM-5.3-Flash 不应有推理档位")
	}
}

func TestListHubReasoningEfforts(t *testing.T) {
	host, port := startFakeHubGateway(t)
	setGatewayEnv(t, host, port)
	efforts, err := ListHubReasoningEfforts()
	if err != nil {
		t.Fatalf("ListHubReasoningEfforts: %v", err)
	}
	if len(efforts) != 1 {
		t.Fatalf("期望 1 条档位，实际 %d", len(efforts))
	}
	if efforts[0].ID != "deepseek-account/deepseek-flash" || efforts[0].Default != "high" {
		t.Fatalf("档位不符: %+v", efforts[0])
	}
	if len(efforts[0].OpenAIOfforts) != 4 {
		t.Fatalf("openai_efforts 应为 4 项: %v", efforts[0].OpenAIOfforts)
	}
}

// TestResolveChatEndpointGateway 验证网关可用时路由经网关（model 不变，baseURL/key 换为网关）。
func TestResolveChatEndpointGateway(t *testing.T) {
	host, port := startFakeHubGateway(t)
	setGatewayEnv(t, host, port)
	settings := Settings{APIKey: "direct-key", Model: "deepseek-account/deepseek-flash",
		BaseURL: "https://api.deepseek.com", UseGateway: true}
	baseURL, apiKey := resolveChatEndpoint(settings)
	if !strings.Contains(baseURL, "/v1") {
		t.Fatalf("网关模式 baseURL 应含 /v1: %s", baseURL)
	}
	if apiKey != "test-key" {
		t.Fatalf("网关模式应使用网关 Key，实际 %q", apiKey)
	}
}

// TestResolveChatEndpointFallback 验证网关不可达时回退直连。
func TestResolveChatEndpointFallback(t *testing.T) {
	t.Setenv(envHubGatewayHost, "127.0.0.1")
	t.Setenv(envHubGatewayPort, "1")
	t.Setenv(envHubGatewayKey, "x")
	resetHubProbeCache()
	settings := Settings{APIKey: "direct-key", Model: "deepseek-chat",
		BaseURL: "https://api.deepseek.com", UseGateway: true}
	baseURL, apiKey := resolveChatEndpoint(settings)
	if baseURL != "https://api.deepseek.com" {
		t.Fatalf("回退 baseURL 应为直连地址，实际 %s", baseURL)
	}
	if apiKey != "direct-key" {
		t.Fatalf("回退应使用直连 Key，实际 %q", apiKey)
	}
}

// TestResolveChatEndpointDisabled 验证 UseGateway=false 时始终直连（即使网关可用）。
func TestResolveChatEndpointDisabled(t *testing.T) {
	host, port := startFakeHubGateway(t)
	setGatewayEnv(t, host, port)
	settings := Settings{APIKey: "direct-key", Model: "deepseek-chat",
		BaseURL: "https://api.deepseek.com", UseGateway: false}
	baseURL, apiKey := resolveChatEndpoint(settings)
	if baseURL != "https://api.deepseek.com" || apiKey != "direct-key" {
		t.Fatalf("禁用网关时应直连，实际 %s/%s", baseURL, apiKey)
	}
}

// TestNewChatRequestGatewayAuth 回归：网关模式下 Authorization 头必须携带网关 Key，
// 而非空的 settings.APIKey（否则网关返回 "Missing or invalid API key"）。
func TestNewChatRequestGatewayAuth(t *testing.T) {
	host, port := startFakeHubGateway(t)
	setGatewayEnv(t, host, port)

	// 网关模式：settings.APIKey 为空（由网关管理），模型为网关目录 ID
	settings := Settings{APIKey: "", Model: "jet-hub-auto/auto",
		BaseURL: "https://api.deepseek.com", UseGateway: true}
	baseURL, apiKey := resolveChatEndpoint(settings)
	if !strings.Contains(baseURL, "/v1") {
		t.Fatalf("网关模式应路由经网关，实际 baseURL %q", baseURL)
	}
	if apiKey != "test-key" {
		t.Fatalf("解析出的 key 应为网关 Key test-key，实际 %q", apiKey)
	}

	req, err := newChatRequest(context.Background(), baseURL, apiKey, settings.Model,
		[]ChatMessage{{Role: "user", Content: "hi"}}, "high")
	if err != nil {
		t.Fatalf("newChatRequest: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer test-key" {
		t.Fatalf("Authorization 头应为 Bearer test-key，实际 %q", got)
	}
	if got := req.URL.String(); got != baseURL+"/chat/completions" {
		t.Fatalf("URL 应为 %s/chat/completions，实际 %s", baseURL, got)
	}
	// 请求体应含模型与 reasoning_effort
	body, _ := io.ReadAll(req.Body)
	var sr streamRequest
	if err := json.Unmarshal(body, &sr); err != nil {
		t.Fatalf("解析请求体: %v", err)
	}
	if sr.Model != "jet-hub-auto/auto" {
		t.Fatalf("请求体模型应为 jet-hub-auto/auto，实际 %q", sr.Model)
	}
	if sr.ReasoningEffort != "high" {
		t.Fatalf("请求体 reasoning_effort 应为 high，实际 %q", sr.ReasoningEffort)
	}
	if !sr.Stream {
		t.Fatal("请求体 stream 应为 true")
	}
}

// TestNewChatRequestDirectAuth 直连模式：Authorization 使用 settings.APIKey。
func TestNewChatRequestDirectAuth(t *testing.T) {
	req, err := newChatRequest(context.Background(), "https://api.deepseek.com/v1", "sk-direct",
		"deepseek-chat", []ChatMessage{{Role: "user", Content: "hi"}}, "")
	if err != nil {
		t.Fatalf("newChatRequest: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer sk-direct" {
		t.Fatalf("直连 Authorization 应为 Bearer sk-direct，实际 %q", got)
	}
}

// TestListHubAccounts 验证从 DSH jet-hub 读取多 provider 账号池。
func TestListHubAccounts(t *testing.T) {
	home := t.TempDir()
	t.Setenv(envDSHHome, home)
	jetDir := filepath.Join(home, "jet-hub")
	if err := os.MkdirAll(jetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	state := `{"accounts":[
		{"id":"trae-1","provider":"trae","nickname":"192******76","enabled":true,"refreshable":true,"credentialRef":"TRAE_ACCOUNT_1","expiresAt":1795189352687},
		{"id":"minimax-1","provider":"minimax","nickname":"MiniMax","enabled":true,"refreshable":true,"credentialRef":"MM_1","modelRateLimits":{"MiniMax-M3.1-Flash":1792928745172}}
	]}`
	if err := os.WriteFile(filepath.Join(jetDir, "state.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	accounts, err := ListHubAccounts()
	if err != nil {
		t.Fatalf("ListHubAccounts: %v", err)
	}
	if len(accounts) != 2 {
		t.Fatalf("期望 2 个账号，实际 %d", len(accounts))
	}
	if accounts[0].Provider != "trae" || accounts[0].Nickname != "192******76" || !accounts[0].Refreshable {
		t.Fatalf("trae 账号不符: %+v", accounts[0])
	}
	if len(accounts[1].ModelRateLimits) != 1 || accounts[1].ModelRateLimits["MiniMax-M3.1-Flash"] != 1792928745172 {
		t.Fatalf("minimax 额度不符: %+v", accounts[1].ModelRateLimits)
	}
	// 文件不存在应返回空而非错误
	t.Setenv(envDSHHome, t.TempDir())
	empty, err := ListHubAccounts()
	if err != nil || len(empty) != 0 {
		t.Fatalf("无账号文件应返回空: %v %d", err, len(empty))
	}
}

// TestListHubCheckin 读取 DSH 签到/信用领取状态。
func TestListHubCheckin(t *testing.T) {
	home := t.TempDir()
	t.Setenv(envDSHHome, home)
	jetDir := filepath.Join(home, "jet-hub")
	if err := os.MkdirAll(jetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	state := `{"schema":"dsh-codearts-auth/auto-checkin/v1","enabled":true,"times":["09:00","21:00"],"lastDate":"2026-11-08","lastResult":"1 个渠道：1 个今天已领","lastAt":1794107068004,"channels":[{"provider":"trae","text":"本轮已处理"},{"provider":"qoder","text":"1 个今天已领"}]}`
	if err := os.WriteFile(filepath.Join(jetDir, "auto-checkin.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := ListHubCheckin()
	if err != nil {
		t.Fatalf("ListHubCheckin: %v", err)
	}
	if c == nil || !c.Enabled || len(c.Times) != 2 || c.LastResult == "" {
		t.Fatalf("checkin 不符: %+v", c)
	}
	if len(c.Channels) != 2 || c.Channels[1].Provider != "qoder" || !strContains(c.Channels[1].Text, "已领") {
		t.Fatalf("channels 不符: %+v", c.Channels)
	}
	// 文件不存在返回 nil 而非错误
	t.Setenv(envDSHHome, t.TempDir())
	none, err := ListHubCheckin()
	if err != nil || none != nil {
		t.Fatalf("无 checkin 文件应返回 nil: %v %v", err, none)
	}
}

// TestListHubUsage 读取用量统计并按天聚合 + 模型明细排序。
func TestListHubUsage(t *testing.T) {
	home := t.TempDir()
	t.Setenv(envDSHHome, home)
	state := `{"version":1,"days":{
		"2026-11-06":{"models":{
			"deepseek-v4.1-flash-1017":{"requests":1,"promptTokens":11434,"completionTokens":215,"totalTokens":11649,"cachedTokens":1024,"reasoningTokens":133},
			"glm-5.3-flash":{"requests":8,"promptTokens":142987,"completionTokens":2571,"totalTokens":145558,"cachedTokens":96704,"reasoningTokens":1797}
		}},
		"2026-11-05":{"models":{"glm-5.3-flash":{"requests":3,"promptTokens":100,"completionTokens":20,"totalTokens":120,"cachedTokens":0,"reasoningTokens":0}}}
	}}`
	if err := os.WriteFile(filepath.Join(home, ".codearts-usage.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	u, err := ListHubUsage(7)
	if err != nil {
		t.Fatalf("ListHubUsage: %v", err)
	}
	if len(u.Days) != 2 {
		t.Fatalf("期望 2 天，实际 %d", len(u.Days))
	}
	// 日期倒序：11-06 在前
	if u.Days[0].Date != "2026-11-06" || u.Days[1].Date != "2026-11-05" {
		t.Fatalf("日期排序不符: %s, %s", u.Days[0].Date, u.Days[1].Date)
	}
	// 11-06 汇总：9 请求，157207 tokens
	if u.Days[0].Requests != 9 || u.Days[0].TotalTokens != 157207 {
		t.Fatalf("11-06 汇总不符: %+v", u.Days[0])
	}
	// 模型明细按请求数降序：glm(8) 在前
	if len(u.Days[0].Models) != 2 || u.Days[0].Models[0].Name != "glm-5.3-flash" {
		t.Fatalf("模型明细排序不符: %+v", u.Days[0].Models)
	}
	// limitDays 限制
	u2, _ := ListHubUsage(1)
	if len(u2.Days) != 1 || u2.Days[0].Date != "2026-11-06" {
		t.Fatalf("limitDays 不符: %d", len(u2.Days))
	}
	// 文件不存在返回空
	t.Setenv(envDSHHome, t.TempDir())
	none, err := ListHubUsage(7)
	if err != nil || len(none.Days) != 0 {
		t.Fatalf("无 usage 文件应返回空: %v %d", err, len(none.Days))
	}
}
