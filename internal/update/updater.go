package update

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Errors（补充清单包之外的错误）。
var (
	// ErrHashMismatch 产物 SHA-256 与清单声明不符。
	ErrHashMismatch = errors.New("下载产物哈希与清单不符")
	// ErrSizeMismatch 产物大小与清单声明不符。
	ErrSizeMismatch = errors.New("下载产物大小与清单不符")
	// ErrNoUpdate 当前版本已是最新。
	ErrNoUpdate = errors.New("已是最新版本")
)

// Downloader 产物下载器（可注入，便于测试）。
//
// 返回值含 SHA-256：默认实现边写边算，避免二次读盘。
type Downloader interface {
	// Download 把 url 的内容写入 dst，返回写入字节数与内容 SHA-256。
	Download(ctx context.Context, url, dst string) (int64, string, error)
}

// HTTPDownloader 默认下载器：带超时与体积上限的 HTTP GET。
type HTTPDownloader struct {
	// Client HTTP 客户端（nil 时用带超时的默认客户端）。
	Client *http.Client
	// MaxBytes 单次下载上限（默认 512 MiB）。
	MaxBytes int64
	// UserAgent 请求 UA。
	UserAgent string
}

// DefaultMaxDownloadBytes 单次下载体积上限（防止恶意清单撑爆磁盘）。
const DefaultMaxDownloadBytes int64 = 512 << 20

// Download 实现 Downloader。
func (d *HTTPDownloader) Download(ctx context.Context, url, dst string) (int64, string, error) {
	client := d.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	max := d.MaxBytes
	if max <= 0 {
		max = DefaultMaxDownloadBytes
	}
	ua := d.UserAgent
	if ua == "" {
		ua = "deepseek-desktop-updater"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("User-Agent", ua)
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("下载失败: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > max {
		return 0, "", fmt.Errorf("下载体积超过上限: %d > %d", resp.ContentLength, max)
	}
	// 写到临时文件再改名：避免半截文件被当成完整产物。
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return 0, "", err
	}
	tmp := dst + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, "", err
	}
	// 边写边算哈希：不再二次读盘。
	h := sha256.New()
	// 多 1 字节用于探测超限。
	n, copyErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, max+1))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return 0, "", copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return 0, "", closeErr
	}
	if n > max {
		_ = os.Remove(tmp)
		return 0, "", fmt.Errorf("下载体积超过上限: > %d", max)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// FileSHA256 计算文件的 SHA-256（十六进制小写）。
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// FetchManifest 下载并验签更新清单。
//
// **安全顺序**：先取清单 → 验签名 → 再验结构。签名不过直接失败，
// 调用方不得据此下载产物。
func FetchManifest(ctx context.Context, url string, keys PublicKeySet, client *http.Client) (Manifest, error) {
	return FetchManifestWith(ctx, url, keys, client, Policy{})
}

// FetchManifestWith 按给定策略下载并验签更新清单。
func FetchManifestWith(ctx context.Context, url string, keys PublicKeySet, client *http.Client, policy Policy) (Manifest, error) {
	if len(keys) == 0 {
		return Manifest{}, ErrNoPublicKey
	}
	if strings.TrimSpace(url) == "" {
		return Manifest{}, fmt.Errorf("清单地址为空")
	}
	if err := policy.requireHTTPS(url); err != nil {
		return Manifest{}, err
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Manifest{}, err
	}
	req.Header.Set("User-Agent", "deepseek-desktop-updater")
	resp, err := client.Do(req)
	if err != nil {
		return Manifest{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Manifest{}, fmt.Errorf("获取清单失败: HTTP %d", resp.StatusCode)
	}
	// 清单不应太大：限制 1 MiB。
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, fmt.Errorf("清单不是合法 JSON: %w", err)
	}
	if err := m.ValidateWith(policy); err != nil {
		return Manifest{}, err
	}
	if err := keys.VerifyWithSet(m); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// CheckResult 检查结果。
type CheckResult struct {
	// CurrentVersion 当前版本。
	CurrentVersion string `json:"currentVersion"`
	// LatestVersion 清单中的最新版本。
	LatestVersion string `json:"latestVersion"`
	// Available 是否有可用更新。
	Available bool `json:"available"`
	// Manifest 清单（Available 为 true 时有效）。
	Manifest Manifest `json:"manifest"`
	// CheckedAtMs 检查时间。
	CheckedAtMs int64 `json:"checkedAtMs"`
}

// Check 检查是否有可用更新（只取清单，不下载产物）。
//
// currentVersion 高于或等于清单版本 → Available=false（**不降级**）。
func Check(ctx context.Context, url, currentVersion string, keys PublicKeySet, client *http.Client) (CheckResult, error) {
	return CheckWith(ctx, url, currentVersion, keys, client, Policy{})
}

// CheckWith 按给定策略检查是否有可用更新。
func CheckWith(ctx context.Context, url, currentVersion string, keys PublicKeySet, client *http.Client, policy Policy) (CheckResult, error) {
	m, err := FetchManifestWith(ctx, url, keys, client, policy)
	if err != nil {
		return CheckResult{}, err
	}
	res := CheckResult{
		CurrentVersion: currentVersion,
		LatestVersion:  m.Version,
		Manifest:       m,
		CheckedAtMs:    time.Now().UnixMilli(),
	}
	res.Available = IsNewer(m.Version, currentVersion)
	return res, nil
}

// DownloadResult 下载并校验产物的结果。
type DownloadResult struct {
	// Path 已下载产物的完整路径。
	Path string `json:"path"`
	// Bytes 下载字节数。
	Bytes int64 `json:"bytes"`
	// SHA256 实际哈希。
	SHA256 string `json:"sha256"`
}

// DownloadAndVerify 下载产物并校验 SHA-256 与体积。
//
// **两道校验**：清单签名（已由 FetchManifest 完成）+ 产物哈希。
// 哈希不符一律删除已下载文件并报错——不把「可能损坏」的产物留在磁盘上。
func DownloadAndVerify(ctx context.Context, m Manifest, dir string, dl Downloader) (DownloadResult, error) {
	return DownloadAndVerifyWith(ctx, m, dir, dl, Policy{})
}

// DownloadAndVerifyWith 按给定策略下载产物并校验。
func DownloadAndVerifyWith(ctx context.Context, m Manifest, dir string, dl Downloader, policy Policy) (DownloadResult, error) {
	if err := m.ValidateWith(policy); err != nil {
		return DownloadResult{}, err
	}
	if dl == nil {
		dl = &HTTPDownloader{}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return DownloadResult{}, err
	}
	// 文件名从 URL 取最后一段，固定 .exe 后缀；取不到就用版本号命名。
	name := filepath.Base(m.ExeURL)
	if name == "" || name == "." || name == "/" {
		name = "deepseek-desktop-" + m.Version + ".exe"
	}
	dst := filepath.Join(dir, name)
	n, sum, err := dl.Download(ctx, m.ExeURL, dst)
	if err != nil {
		return DownloadResult{}, err
	}
	want := strings.ToLower(strings.TrimSpace(m.ExeSHA256))
	if !strings.EqualFold(sum, want) {
		_ = os.Remove(dst)
		return DownloadResult{}, fmt.Errorf("%w: 期望 %s，实际 %s", ErrHashMismatch, want, sum)
	}
	if m.ExeSize > 0 && n != m.ExeSize {
		_ = os.Remove(dst)
		return DownloadResult{}, fmt.Errorf("%w: 期望 %d，实际 %d", ErrSizeMismatch, m.ExeSize, n)
	}
	return DownloadResult{Path: dst, Bytes: n, SHA256: sum}, nil
}

// PublicKeyFromHex 解析十六进制公钥。
func PublicKeyFromHex(s string) (ed25519.PublicKey, error) {
	raw, err := hex.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return nil, err
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("公钥长度应为 %d，实际 %d", ed25519.PublicKeySize, len(raw))
	}
	return ed25519.PublicKey(raw), nil
}

// ParseSize 解析 "26.3 MB" 之类的人写体积串为字节数（仅用于展示）。
func ParseSize(s string) int64 {
	s = strings.TrimSpace(strings.ToUpper(s))
	s = strings.ReplaceAll(s, " ", "")
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "KB"):
		mult, s = 1<<10, strings.TrimSuffix(s, "KB")
	case strings.HasSuffix(s, "MB"):
		mult, s = 1<<20, strings.TrimSuffix(s, "MB")
	case strings.HasSuffix(s, "GB"):
		mult, s = 1<<30, strings.TrimSuffix(s, "GB")
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return int64(f * float64(mult))
}
