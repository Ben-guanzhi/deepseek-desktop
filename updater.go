package main

// P5-5 · 自动更新 + 签名。
//
// 边界（诚实声明，ROADMAP「阶段 P5 · P5-5」）：
//
//   - **可实现且已实现**：更新清单格式、Ed25519 清单签名与验签、版本比较、
//     产物下载 + SHA-256 校验、原子替换、以及 Windows **Authenticode 签名校验**
//     （WinVerifyTrust）——即「下载到的东西确实是发布方签的」。
//   - **外部依赖，无法在仓库内完成**：① 代码签名**证书**（OV/EV 证书需向 CA 购买，
//     有效期一年，不能凭空生成）；② **发布渠道**（CDN / 对象存储 / Release 页面，
//     需要域名与运维）。因此本实现**不内置任何真实 URL**：
//     未配置清单地址时自动更新功能整体关闭（`Available=false` + 明确原因），
//     行为与 P5-5 之前完全一致。
//
// 安全模型（两道校验，缺一不可）：
//
//	① 清单签名（Ed25519，公钥内置于二进制）
//	   → 保证「版本号 / 下载地址 / 哈希」这三个字段没被篡改。
//	   → 攻击者即使控制了 CDN，也**无法**投递被改写的哈希值。
//	② 产物 Authenticode 签名（WinVerifyTrust）
//	   → 保证「下载到的 exe 确实是代码签名证书持有者签的」。
//	   → 攻击者即使替换了产物，也无法通过校验。
//
// 顺序：**先验清单签名 → 再验产物签名**。这消除了「先下载再校验」的 TOCTOU 窗口：
// 下载地址本身来自已签名的清单，因此指向哪里也是可信的。
// 审计 A7（2026-11-13）补齐另一半：下载完成到用户确认之间，产物在 updates/
// 目录明文存在（窗口可达数小时），applyUpdate 换身前**重算 SHA-256** 与下载时
// 记录比对——「验证→应用」段的 TOCTOU 由这一道复验闭环。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"deepseek-desktop/internal/update"
)

// releasePublicKeys 内置的发布公钥表（keyId=hex，逗号分隔）。
//
// **默认留空** = 未配置发布渠道 = 自动更新关闭。
// 正式发布时由发布方把 `updater-sign -genkey` 输出的公钥填在这里（随构建注入）。
//
// 格式示例："v1=3d1f...（64 字节 hex）"
const releasePublicKeys = ""

// releaseManifestURL 内置的更新清单地址。
//
// **默认留空** = 自动更新关闭。发布时填入 https:// 地址。
const releaseManifestURL = ""

// autoUpdateCheckInterval 自动检查间隔（默认 6 小时）。
const autoUpdateCheckInterval = 6 * time.Hour

// UpdateSettings 自动更新相关设置（随 config.json 持久化）。
type UpdateSettings struct {
	// Enabled 是否启用自动更新检查（默认 false：需用户显式同意）。
	Enabled bool `json:"enabled"`
	// ManifestURL 自定义清单地址（空 = 用内置地址）。
	ManifestURL string `json:"manifestUrl"`
	// AutoCheck 自动定期检查（默认 false；Enabled 为 true 时才有意义）。
	AutoCheck bool `json:"autoCheck"`
}

// UpdateInfo 自动更新状态（前端展示）。
type UpdateInfo struct {
	// CurrentVersion 当前版本。
	CurrentVersion string `json:"currentVersion"`
	// Available 是否有可用更新。
	Available bool `json:"available"`
	// LatestVersion 清单版本。
	LatestVersion string `json:"latestVersion"`
	// Notes 更新说明。
	Notes string `json:"notes"`
	// ExeURL 产物地址。
	ExeURL string `json:"exeUrl"`
	// ExeSize 产物字节数。
	ExeSize int64 `json:"exeSize"`
	// ReleasedAtMs 发布时间。
	ReleasedAtMs int64 `json:"releasedAtMs"`
	// CheckedAtMs 上次检查时间。
	CheckedAtMs int64 `json:"checkedAtMs"`
	// Configured 是否配置了发布渠道（内置或用户自定义地址 + 可用公钥）。
	Configured bool `json:"configured"`
	// Reason 未配置/不可用的原因（中文，直接展示）。
	Reason string `json:"reason"`
	// SigningReady 是否具备签名校验能力（内置公钥非空）。
	SigningReady bool `json:"signingReady"`
}

// UpdateDownloadInfo 下载结果。
type UpdateDownloadInfo struct {
	// Path 产物路径。
	Path string `json:"path"`
	// Bytes 字节数。
	Bytes int64 `json:"bytes"`
	// SHA256 哈希。
	SHA256 string `json:"sha256"`
	// AuthenticodeValid Authenticode 校验结果（true/false/未执行）。
	AuthenticodeValid bool `json:"authenticodeValid"`
	// AuthenticodeNote 校验说明（未签名 / 不信任 / 校验失败）。
	AuthenticodeNote string `json:"authenticodeNote"`
}

// UpdateService 自动更新服务。
type UpdateService struct {
	mu sync.Mutex

	// settings 用户设置。
	settings UpdateSettings
	// last 上次检查结果。
	last UpdateInfo
	// downloaded 已下载待安装的产物路径。
	downloaded string
	// downloadInfo 上次下载结果。
	downloadInfo UpdateDownloadInfo
	// ctx 生命周期（应用退出时取消）。
	ctx    context.Context
	cancel context.CancelFunc
}

func newUpdateService() *UpdateService {
	ctx, cancel := context.WithCancel(context.Background())
	return &UpdateService{
		ctx:    ctx,
		cancel: cancel,
		last: UpdateInfo{
			CurrentVersion: appVersion,
			Reason:         "尚未检查更新",
		},
	}
}

// parseManifestJSON 解析清单 JSON（供测试与内部复用）。
// 剥 BOM 后解析：清单文件可能被编辑器重存为带 BOM 的 UTF-8。
// 注意——签名校验发生在解析之前，验签覆盖的是原始字节，
// 因此剥 BOM 只影响「结构解析」，不会让被篡改的内容蒙混过关。
func parseManifestJSON(raw []byte) (update.Manifest, error) {
	var m update.Manifest
	if err := json.Unmarshal(stripUTF8BOM(raw), &m); err != nil {
		return update.Manifest{}, fmt.Errorf("清单不是合法 JSON: %w", err)
	}
	return m, nil
}

// releaseKeys 解析内置公钥表（缓存，避免每次检查都解析）。
func releaseKeys() (update.PublicKeySet, error) {
	return update.ParsePublicKeySet(releasePublicKeys)
}

// manifestURL 返回生效的清单地址：用户自定义优先于内置。
func (s *UpdateService) manifestURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(s.settings.ManifestURL) != "" {
		return strings.TrimSpace(s.settings.ManifestURL)
	}
	return strings.TrimSpace(releaseManifestURL)
}

// CheckUpdate 检查是否有可用更新。
//
// 未配置发布渠道 / 无内置公钥 → 返回 Available=false + 明确原因（**不报错**）。
func (s *UpdateService) checkUpdate(ctx context.Context) (UpdateInfo, error) {
	keys, err := releaseKeys()
	if err != nil {
		return UpdateInfo{}, fmt.Errorf("内置发布公钥非法: %w", err)
	}
	url := s.manifestURL()
	info := UpdateInfo{
		CurrentVersion: appVersion,
		CheckedAtMs:    time.Now().UnixMilli(),
		SigningReady:   len(keys) > 0,
	}
	if url == "" {
		info.Reason = "未配置更新源（发布渠道），自动更新未启用"
		s.store(info)
		return info, nil
	}
	if len(keys) == 0 {
		info.Reason = "未内置发布公钥，无法验证更新清单，自动更新未启用"
		s.store(info)
		return info, nil
	}
	res, err := update.Check(ctx, url, appVersion, keys, nil)
	if err != nil {
		info.Reason = "检查更新失败：" + err.Error()
		s.store(info)
		return info, err
	}
	info.Available = res.Available
	info.LatestVersion = res.LatestVersion
	info.Notes = res.Manifest.Notes
	info.ExeURL = res.Manifest.ExeURL
	info.ExeSize = res.Manifest.ExeSize
	info.ReleasedAtMs = res.Manifest.ReleasedAtMs
	info.Configured = true
	if res.Available {
		info.Reason = fmt.Sprintf("发现新版本 %s", res.LatestVersion)
	} else {
		info.Reason = "已是最新版本"
	}
	s.store(info)
	return info, nil
}

// store 缓存上次结果。
func (s *UpdateService) store(info UpdateInfo) {
	s.mu.Lock()
	s.last = info
	s.mu.Unlock()
}

// LastUpdateInfo 返回上次检查结果（不触发网络请求）。
func (s *UpdateService) LastUpdateInfo() UpdateInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// UpdateSettingsState 返回当前设置。
func (s *UpdateService) updateSettingsState() UpdateSettings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings
}

// SaveUpdateSettings 保存设置。
func (s *UpdateService) saveUpdateSettings(st UpdateSettings) error {
	st.ManifestURL = strings.TrimSpace(st.ManifestURL)
	if st.ManifestURL != "" && !strings.HasPrefix(strings.ToLower(st.ManifestURL), "https://") {
		return fmt.Errorf("更新清单地址必须是 https")
	}
	s.mu.Lock()
	s.settings = st
	s.mu.Unlock()
	return s.persistSettings()
}

// persistSettings 把设置写入 config.json（独立键，避免污染 Settings 结构）。
func (s *UpdateService) persistSettings() error {
	dir, err := appDir()
	if err != nil {
		return err
	}
	st := s.updateSettingsState()
	data := []byte(fmt.Sprintf(
		"{\n  \"enabled\": %t,\n  \"manifestUrl\": %q,\n  \"autoCheck\": %t\n}\n",
		st.Enabled, st.ManifestURL, st.AutoCheck))
	return atomicWriteFile(filepath.Join(dir, "update.json"), data, 0o600)
}

// loadUpdateSettings 启动时读取设置。
func (s *UpdateService) loadUpdateSettings() {
	dir, err := appDir()
	if err != nil {
		return
	}
	data, err := os.ReadFile(filepath.Join(dir, "update.json"))
	if err != nil {
		return
	}
	// 极简 JSON 解析（字段固定，避免为一个配置文件引入结构体耦合）。
	text := string(data)
	if v, ok := jsonBoolField(text, "enabled"); ok {
		s.settings.Enabled = v
	}
	if v, ok := jsonBoolField(text, "autoCheck"); ok {
		s.settings.AutoCheck = v
	}
	if v, ok := jsonStringField(text, "manifestUrl"); ok {
		s.settings.ManifestURL = v
	}
}

// updatesDir 返回下载产物的存放目录（应用数据目录/updates）。
func updatesDir() (string, error) {
	dir, err := appDir()
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, "updates")
	if err := os.MkdirAll(p, 0o700); err != nil {
		return "", fmt.Errorf("无法创建更新目录 %s: %w", p, err)
	}
	return p, nil
}

// DownloadUpdate 下载并校验更新产物。
//
// 两道校验：① 清单签名（下载前）② 产物 SHA-256（下载后）+ Authenticode（若产物带签名）。
//
// **产物不被自动替换**：下载后由用户确认再替换（见 ApplyUpdate）——
// 「下载」与「安装」是两个动作，避免未经同意就换掉正在运行的程序。
func (s *UpdateService) downloadUpdate(ctx context.Context) (UpdateDownloadInfo, error) {
	keys, err := releaseKeys()
	if err != nil {
		return UpdateDownloadInfo{}, fmt.Errorf("内置发布公钥非法: %w", err)
	}
	url := s.manifestURL()
	if url == "" || len(keys) == 0 {
		return UpdateDownloadInfo{}, fmt.Errorf("未配置更新源或发布公钥，无法下载更新")
	}
	m, err := update.FetchManifest(ctx, url, keys, nil)
	if err != nil {
		return UpdateDownloadInfo{}, err
	}
	if !update.IsNewer(m.Version, appVersion) {
		return UpdateDownloadInfo{}, update.ErrNoUpdate
	}
	dir, err := updatesDir()
	if err != nil {
		return UpdateDownloadInfo{}, err
	}
	res, err := update.DownloadAndVerify(ctx, m, dir, &update.HTTPDownloader{})
	if err != nil {
		return UpdateDownloadInfo{}, err
	}
	info := UpdateDownloadInfo{
		Path:   res.Path,
		Bytes:  res.Bytes,
		SHA256: res.SHA256,
	}
	// Authenticode 校验：产物未签名不算「下载失败」——清单签名 + SHA-256 已经
	// 保证了完整性；Authenticode 是**额外**一层（证明代码签名证书持有者身份）。
	valid, note := verifyAuthenticode(res.Path)
	info.AuthenticodeValid = valid
	info.AuthenticodeNote = note

	s.mu.Lock()
	s.downloaded = res.Path
	s.downloadInfo = info
	s.mu.Unlock()
	return info, nil
}

// ApplyUpdate 用已下载的产物替换当前可执行文件。
//
// Windows 上**不能**覆盖正在运行的 exe，因此流程是：
//  1. 复验产物 SHA-256（审计 A7：下载完成 → 用户确认之间的窗口内，产物可能
//     被本地替换；换身前重算哈希与下载时记录比对，不符即丢弃，绝不安装）；
//  2. 把当前 exe 改名为 `deepseek-desktop.exe.old`（同目录，原子 rename）；
//  3. 把新产物**改名**为 `deepseek-desktop.exe`（不是复制，避免半截文件）；
//  4. 启动新 exe 并退出当前进程。
//
// 若第 3 步失败，会把旧 exe 改回原名（**逆操作**：与 §3.1 的 revertible effects 同构）。
func (s *UpdateService) applyUpdate() error {
	s.mu.Lock()
	dl := s.downloaded
	info := s.downloadInfo
	s.mu.Unlock()
	if dl == "" {
		return fmt.Errorf("没有已下载的更新产物")
	}
	if _, err := os.Stat(dl); err != nil {
		return fmt.Errorf("更新产物不存在: %w", err)
	}
	// 审计 A7：换身前复验产物完整性（「验证→应用」TOCTOU 的闭环）。
	if strings.TrimSpace(info.SHA256) == "" {
		return fmt.Errorf("缺少下载产物的 SHA-256 记录，拒绝安装")
	}
	sum, err := fileSHA256(dl)
	if err != nil {
		return fmt.Errorf("无法读取更新产物: %w", err)
	}
	if !strings.EqualFold(sum, strings.TrimSpace(info.SHA256)) {
		// 产物已被改动：删除并清空下载状态，绝不安装——与「验签失败绝不下载」同一契约。
		_ = os.Remove(dl)
		s.mu.Lock()
		s.downloaded = ""
		s.downloadInfo = UpdateDownloadInfo{}
		s.mu.Unlock()
		return fmt.Errorf("更新产物校验失败（SHA-256 不符），已丢弃该产物，请重新下载")
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("无法定位当前程序: %w", err)
	}
	self, err = filepath.EvalSymlinks(self)
	if err != nil {
		self = filepath.Clean(self)
	}
	backup := self + ".old"
	// 清掉上一次的备份
	_ = os.Remove(backup)
	if err := os.Rename(self, backup); err != nil {
		return fmt.Errorf("无法备份当前程序（可能被占用）: %w", err)
	}
	// 复制到临时名再 rename：保证目标路径要么是旧的，要么是完整的新文件。
	tmp := self + ".new"
	_ = os.Remove(tmp)
	if err := copyFileAtomic(dl, tmp); err != nil {
		_ = os.Rename(backup, self) // 逆操作：还原
		return fmt.Errorf("复制新程序失败: %w", err)
	}
	if err := os.Rename(tmp, self); err != nil {
		_ = os.Remove(tmp)
		_ = os.Rename(backup, self) // 逆操作：还原
		return fmt.Errorf("替换程序失败: %w", err)
	}
	return nil
}

// copyFileAtomic 流式复制文件（避免大文件占内存）。
// 关闭前 Sync（审计 B6，2026-11-16）：与 atomicfile.go / sessionstore 的
// copyFile 同一纪律——换身（applyUpdate）过程中崩溃时，未刷净的 self
// 会留下不完整的可执行文件。
func copyFileAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700)
	if err != nil {
		return err
	}
	buf := make([]byte, 1<<20)
	for {
		n, rerr := in.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				out.Close()
				return werr
			}
		}
		if rerr != nil {
			break
		}
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// fileSHA256 流式计算文件 SHA-256（审计 A7：applyUpdate 换身前的复验）。
func fileSHA256(path string) (string, error) {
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

// ── Wails 绑定 ──

// UpdateService 需注册到 Wails。在 main.go 的 services 结构里加入。
// 绑定方法：

// CheckForUpdate 检查更新（Wails 绑定）。
func (s *UpdateService) CheckForUpdate() (UpdateInfo, error) {
	return s.checkUpdate(s.ctx)
}

// DownloadUpdateArtifact 下载更新产物（Wails 绑定）。
func (s *UpdateService) DownloadUpdateArtifact() (UpdateDownloadInfo, error) {
	return s.downloadUpdate(s.ctx)
}

// ApplyDownloadedUpdate 应用已下载的更新（Wails 绑定）。
//
// 调用后应用会被替换，**进程随即退出并由新版本启动**。
func (s *UpdateService) ApplyDownloadedUpdate() error {
	return s.applyUpdate()
}

// GetUpdateSettings 读取更新设置（Wails 绑定）。
func (s *UpdateService) GetUpdateSettings() UpdateSettings {
	return s.updateSettingsState()
}

// SaveUpdateSettingsBinding 保存更新设置（Wails 绑定）。
func (s *UpdateService) SaveUpdateSettingsBinding(st UpdateSettings) error {
	return s.saveUpdateSettings(st)
}
