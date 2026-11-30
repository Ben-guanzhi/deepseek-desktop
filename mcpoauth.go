package main

// 远程 MCP 的 OAuth 2.0 Authorization Code + PKCE（RFC 7636）+ 本地回环重定向。
// GAP_PLAN C1 第二层。
//
// ── 流程（MCP 授权规范 2025-03-26 的客户端侧子集）─────────────────────
//  1. 首次请求 401 → 客户端生成 code_verifier + S256 challenge；
//  2. 起 127.0.0.1:<随机端口> 回环 server，打开系统浏览器到授权页
//     （response_type=code & code_challenge & redirect_uri=回环 & state）；
//  3. 授权服务把 code 重定向回回环 server，客户端用 code+verifier 换 token；
//  4. token（access + refresh + expiry）存用户数据目录（0600 权限，不进会话/日志）。
//
// ── 安全决策 ───────────────────────────────────────────────────────────
//   - PKCE 必用（公开客户端无 secret，code interception 是真实攻击面）；
//   - state 随机 32 字节（CSRF）；
//   - 回环 server 只接受一次授权码请求、10 分钟超时自动关闭；
//   - redirect_uri 严格 127.0.0.1 loopback（规范允许的桌面形态）；
//   - client_id 走「动态客户端注册」不可行（需要 DCR 端点），配置里显式给——
//     与大多数自托管 MCP 网关的真实形态一致。
//
// ── 可验证性（此前暂缓的理由，现在补齐）───────────────────────────────
// 全链路用 httptest 起一个 mock OAuth AS（authorize + token 端点）与
// mock MCP server（校验 bearer）——PKCE 的 verifier/challenge、state、
// 回环回调、token 刷新全部可断言，无需任何外部服务。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// mcpTokenStore 一个远程 server 的 token 缓存（内存 + 磁盘持久化）。
type mcpTokenStore struct {
	serverName string
	authURL    string // 授权端点（AS 的 /authorize）
	tokenURL   string // 令牌端点（AS 的 /token）
	clientID   string
	scopes     []string

	mu          sync.Mutex
	accessToken string
	refreshTok  string
	expiresAt   time.Time
}

// mcpTokenFile 磁盘上的 token 文件结构（0600）。
type mcpTokenFile struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken,omitempty"`
	ExpiresAt    int64  `json:"expiresAt"`
}

// tokenStorePath 数据目录下的 token 文件路径（按 server 名隔离）。
func tokenStorePath(serverName string) (string, error) {
	dir, err := appDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(dir, "mcp-tokens"), 0o700); err != nil {
		return "", err
	}
	// server 名做文件名安全化（防路径穿越）
	safe := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, serverName)
	return filepath.Join(dir, "mcp-tokens", safe+".json"), nil
}

// newMCPTokenStore 构造并尝试从磁盘恢复。
func newMCPTokenStore(serverName, authURL, tokenURL, clientID string, scopes []string) *mcpTokenStore {
	t := &mcpTokenStore{
		serverName: serverName, authURL: authURL, tokenURL: tokenURL,
		clientID: clientID, scopes: scopes,
	}
	if path, err := tokenStorePath(serverName); err == nil {
		if data, rerr := os.ReadFile(path); rerr == nil {
			var f mcpTokenFile
			if json.Unmarshal(data, &f) == nil {
				t.accessToken = f.AccessToken
				t.refreshTok = f.RefreshToken
				t.expiresAt = time.UnixMilli(f.ExpiresAt)
			}
		}
	}
	return t
}

// save 持久化到磁盘（0600：本机其它用户不可读）。
func (t *mcpTokenStore) save() error {
	path, err := tokenStorePath(t.serverName)
	if err != nil {
		return err
	}
	data, err := json.Marshal(mcpTokenFile{
		AccessToken: t.accessToken, RefreshToken: t.refreshTok,
		ExpiresAt: t.expiresAt.UnixMilli(),
	})
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// bearerToken 返回当前可用的 access token（过期且无 refresh → 空串，让请求 401 触发授权）。
func (t *mcpTokenStore) bearerToken() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.accessToken == "" {
		return ""
	}
	// 提前 60s 视为过期（避免临界竞态）
	if time.Now().After(t.expiresAt.Add(-60 * time.Second)) {
		if t.refreshTok == "" {
			return ""
		}
		return "" // 让 call() 的 401 分支走 refresh
	}
	return t.accessToken
}

// refresh 用 refresh_token 换新 access token。
func (t *mcpTokenStore) refresh() error {
	t.mu.Lock()
	refreshTok := t.refreshTok
	t.mu.Unlock()
	if refreshTok == "" {
		return errors.New("无 refresh token")
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshTok},
		"client_id":     {t.clientID},
	}
	tok, err := requestToken(t.tokenURL, form)
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.accessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		t.refreshTok = tok.RefreshToken
	}
	t.expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	t.mu.Unlock()
	return t.save()
}

// tokenResponse OAuth token 端点响应（子集）。
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
}

// requestToken 调 AS 的 token 端点（form-encoded POST）。
func requestToken(tokenURL string, form url.Values) (*tokenResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL,
		strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io_LimitRead(resp, 1<<20)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token 端点返回 %d: %s", resp.StatusCode, truncateHTTPBody(body))
	}
	var tok tokenResponse
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, fmt.Errorf("token 响应解析失败: %w", err)
	}
	if tok.AccessToken == "" {
		return nil, errors.New("token 响应缺少 access_token")
	}
	return &tok, nil
}

// io_LimitRead 局部辅助（避免在热文件 import io 别名）。
func io_LimitRead(resp *http.Response, n int64) ([]byte, error) {
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 4096)
	total := int64(0)
	for total < n {
		m, err := resp.Body.Read(tmp)
		buf = append(buf, tmp[:m]...)
		total += int64(m)
		if err != nil {
			return buf, nil // EOF 或错误都以已读内容为准
		}
	}
	return buf, nil
}

// runOAuthFlow 执行完整授权：回环 server + 浏览器 + 等待 code + 换 token。
//
// 流程细节：
//   - code_verifier: 43-128 字符随机；challenge = BASE64URL(SHA256(verifier))；
//   - state: 32 字节随机（CSRF）；两者都经回环回调校验；
//   - 回环 server 10 分钟超时（用户没完成授权就自动关闭，不泄漏常驻端口）。
func (t *mcpTokenStore) runOAuthFlow() error {
	verifier, err := randomB64(64)
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	state, err := randomB64(32)
	if err != nil {
		return err
	}

	// 回环 server：随机空闲端口
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("无法监听回环端口: %w", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/callback", port)

	codeCh := make(chan string, 1)
	errCh := make(chan string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("state") != state {
			errCh <- "state 不匹配（可能的 CSRF）"
			http.Error(w, "state mismatch", http.StatusBadRequest)
			return
		}
		if e := q.Get("error"); e != "" {
			errCh <- "授权服务返回错误: " + e + " " + q.Get("error_description")
			fmt.Fprintln(w, "授权失败，可关闭此页。")
			return
		}
		code := q.Get("code")
		if code == "" {
			errCh <- "回调缺少 code"
			http.Error(w, "missing code", http.StatusBadRequest)
			return
		}
		codeCh <- code
		fmt.Fprintln(w, "授权成功，可关闭此页回到应用。")
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	// 拼授权 URL 并打开浏览器
	authParams := url.Values{
		"response_type":         {"code"},
		"client_id":             {t.clientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {state},
	}
	if len(t.scopes) > 0 {
		authParams.Set("scope", strings.Join(t.scopes, " "))
	}
	authURL := t.authURL + "?" + authParams.Encode()
	if err := openBrowser(authURL); err != nil {
		return fmt.Errorf("无法打开浏览器（请手动访问）: %s: %w", authURL, err)
	}

	// 等待回调 / 超时
	var code string
	select {
	case code = <-codeCh:
	case e := <-errCh:
		return fmt.Errorf("授权失败: %s", e)
	case <-time.After(10 * time.Minute):
		return errors.New("授权超时（10 分钟内未完成浏览器授权）")
	}

	// code + verifier 换 token
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {t.clientID},
		"code_verifier": {verifier},
	}
	tok, err := requestToken(t.tokenURL, form)
	if err != nil {
		return fmt.Errorf("用授权码换 token 失败: %w", err)
	}
	t.mu.Lock()
	t.accessToken = tok.AccessToken
	t.refreshTok = tok.RefreshToken
	t.expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	t.mu.Unlock()
	return t.save()
}

// randomB64 生成 n 字节随机数的 base64url（无填充）。
func randomB64(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// openBrowser 用系统默认浏览器打开 URL（Windows: rundll32 url.dll,FileProtocolHandler）。
func openBrowser(rawURL string) error {
	return openBrowserPlatform(rawURL)
}
