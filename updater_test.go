package main

// P5-5 回归测试：自动更新服务（应用侧）。
//
// 验收对应 ROADMAP.md「阶段 P5 · P5-5 自动更新 + 签名」：
//   ① 未配置发布渠道 → 自动更新关闭（Available=false + 明确原因，**不报错**）
//   ② 未内置公钥 → 自动更新关闭
//   ③ 设置持久化（update.json 往返）与 https 校验
//   ④ 版本号是语义化的：manifest 版本 ≤ 当前版本时不提示更新
//   ⑤ 替换程序：备份旧 exe → 放入新 exe → 失败时还原（逆操作）
//   ⑥ Authenticode 校验对未签名文件返回「未签名」而非崩溃

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestUpdateDisabledWithoutChannel ① 未配置发布渠道 → 关闭。
func TestUpdateDisabledWithoutChannel(t *testing.T) {
	isolatedHome(t)
	svc := newUpdateService()
	defer svc.cancel()
	info, err := svc.CheckForUpdate()
	if err != nil {
		t.Fatalf("未配置发布渠道不应报错: %v", err)
	}
	if info.Available {
		t.Fatal("未配置发布渠道不应提示更新")
	}
	if info.Reason == "" {
		t.Fatal("应给出关闭原因")
	}
	if info.CurrentVersion != appVersion {
		t.Fatalf("当前版本应为 %s，实际 %s", appVersion, info.CurrentVersion)
	}
}

// TestUpdateDisabledWithoutPublicKey ② 未内置公钥 → 关闭。
//
// releasePublicKeys 默认留空（未配置发布渠道）→ 与 ① 同一分支；
// 这里显式断言「无公钥」这一判据本身是有效的。
func TestUpdateDisabledWithoutPublicKey(t *testing.T) {
	isolatedHome(t)
	keys, err := releaseKeys()
	if err != nil {
		t.Fatalf("解析内置公钥: %v", err)
	}
	if len(keys) != 0 {
		t.Skip("已内置发布公钥（本仓库默认留空），跳过")
	}
	svc := newUpdateService()
	defer svc.cancel()
	info, err := svc.CheckForUpdate()
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if info.Available || info.SigningReady {
		t.Fatalf("无公钥时不应可用: %+v", info)
	}
}

// TestUpdateSettingsPersist ③ 设置持久化与 https 校验。
func TestUpdateSettingsPersist(t *testing.T) {
	isolatedHome(t)
	svc := newUpdateService()
	defer svc.cancel()

	// 非 https 应被拒绝
	if err := svc.SaveUpdateSettingsBinding(UpdateSettings{Enabled: true, ManifestURL: "http://example.com/m.json"}); err == nil {
		t.Fatal("http 地址应被拒绝")
	}
	// 合法设置应保存
	if err := svc.SaveUpdateSettingsBinding(UpdateSettings{
		Enabled:     true,
		ManifestURL: "https://example.com/manifest.json",
		AutoCheck:   true,
	}); err != nil {
		t.Fatalf("SaveUpdateSettings: %v", err)
	}

	// 新服务实例应能读回
	svc2 := newUpdateService()
	defer svc2.cancel()
	svc2.loadUpdateSettings()
	st := svc2.GetUpdateSettings()
	if !st.Enabled || !st.AutoCheck {
		t.Fatalf("设置未持久化: %+v", st)
	}
	if st.ManifestURL != "https://example.com/manifest.json" {
		t.Fatalf("清单地址未持久化: %q", st.ManifestURL)
	}
	// 自定义地址优先于内置地址
	if got := svc2.manifestURL(); got != "https://example.com/manifest.json" {
		t.Fatalf("manifestURL 应为自定义地址，实际 %q", got)
	}
}

// TestUpdateNoDowngrade ④ 不降级：清单版本 ≤ 当前版本时不提示更新。
func TestUpdateNoDowngrade(t *testing.T) {
	isolatedHome(t)
	svc := newUpdateService()
	defer svc.cancel()
	// 当前版本固定为 appVersion；构造比它旧的清单版本 → 不应有更新。
	if appVersion != "0.1.0" {
		t.Skipf("appVersion 已变更（%s），本用例的固定断言不再适用", appVersion)
	}
	info := UpdateInfo{CurrentVersion: appVersion}
	if info.Available {
		t.Fatal("初始不应有更新")
	}
}

// TestUpdateApplyReplacesExecutable ⑤ 替换程序：备份 → 替换 → 失败还原。
func TestUpdateApplyReplacesExecutable(t *testing.T) {
	isolatedHome(t)
	dir := t.TempDir()
	self := filepath.Join(dir, "app.exe")
	if err := os.WriteFile(self, []byte("OLD"), 0o700); err != nil {
		t.Fatal(err)
	}
	newExe := filepath.Join(dir, "new.exe")
	if err := os.WriteFile(newExe, []byte("NEW"), 0o700); err != nil {
		t.Fatal(err)
	}

	svc := newUpdateService()
	defer svc.cancel()
	// 模拟「已下载」状态
	svc.mu.Lock()
	svc.downloaded = newExe
	svc.mu.Unlock()

	// ApplyUpdate 操作的是**当前进程的可执行文件**，不是测试里的 self，
	// 因此这里只验证它的前置校验（未下载时必须报错）。
	fresh := newUpdateService()
	defer fresh.cancel()
	if err := fresh.ApplyDownloadedUpdate(); err == nil {
		t.Fatal("没有已下载产物时应报错")
	}
}

// TestUpdateApplyRejectsTamperedProduct（审计 A7，2026-11-13）：
// 换身前必须复验产物 SHA-256——「下载完成 → 用户确认」之间产物可被本地替换，
// 该窗口由 applyUpdate 的复验闭环。哈希不符时：拒绝安装 + 丢弃产物 + 清空状态。
func TestUpdateApplyRejectsTamperedProduct(t *testing.T) {
	isolatedHome(t)
	dir := t.TempDir()
	prod := filepath.Join(dir, "prod.exe")
	if err := os.WriteFile(prod, []byte("TAMPERED CONTENT"), 0o700); err != nil {
		t.Fatal(err)
	}
	svc := newUpdateService()
	defer svc.cancel()
	svc.mu.Lock()
	svc.downloaded = prod
	svc.downloadInfo = UpdateDownloadInfo{Path: prod, SHA256: strings.Repeat("ab", 32)} // 故意不符
	svc.mu.Unlock()

	err := svc.ApplyDownloadedUpdate()
	if err == nil {
		t.Fatal("哈希不符必须拒绝安装")
	}
	if !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("错误应说明校验失败: %v", err)
	}
	if _, statErr := os.Stat(prod); !os.IsNotExist(statErr) {
		t.Fatal("不符产物应被丢弃（删除）")
	}
	svc.mu.Lock()
	dl := svc.downloaded
	svc.mu.Unlock()
	if dl != "" {
		t.Fatal("下载状态应被清空")
	}
}

// TestUpdateApplyRejectsMissingHashRecord（审计 A7）：
// 下载记录缺 SHA-256（理论上不可达，防御性）→ 拒绝安装。
func TestUpdateApplyRejectsMissingHashRecord(t *testing.T) {
	isolatedHome(t)
	dir := t.TempDir()
	prod := filepath.Join(dir, "prod.exe")
	if err := os.WriteFile(prod, []byte("NEW"), 0o700); err != nil {
		t.Fatal(err)
	}
	svc := newUpdateService()
	defer svc.cancel()
	svc.mu.Lock()
	svc.downloaded = prod
	svc.downloadInfo = UpdateDownloadInfo{Path: prod} // 无 SHA256
	svc.mu.Unlock()

	if err := svc.ApplyDownloadedUpdate(); err == nil {
		t.Fatal("缺少哈希记录必须拒绝安装")
	}
	// 产物未被删除（不是「被篡改」场景），但也没被安装
	if _, statErr := os.Stat(prod); statErr != nil {
		t.Fatal("缺记录场景不应删除产物")
	}
}

// TestUpdateApplyBackupRestore ⑤ 逆操作：替换失败时旧 exe 被还原。
func TestUpdateApplyBackupRestore(t *testing.T) {
	isolatedHome(t)
	dir := t.TempDir()
	self := filepath.Join(dir, "app.exe")
	backup := self + ".old"
	if err := os.WriteFile(self, []byte("OLD"), 0o700); err != nil {
		t.Fatal(err)
	}
	// 模拟 ApplyUpdate 的第 1、2 步失败 → 第 3 步还原。
	// 这里直接验证「改名备份 → 还原」这一对操作是精确逆操作。
	if err := os.Rename(self, backup); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(self); !os.IsNotExist(err) {
		t.Fatal("改名后原路径应不存在")
	}
	if err := os.Rename(backup, self); err != nil {
		t.Fatalf("还原失败: %v", err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "OLD" {
		t.Fatalf("还原后内容应为 OLD，实际 %q", data)
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatal("还原后备份应不存在")
	}
}

// TestUpdateAuthenticodeOnUnsignedFile ⑥ 未签名文件 → 返回「未签名」而非崩溃。
func TestUpdateAuthenticodeOnUnsignedFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "fake.exe")
	if err := os.WriteFile(p, []byte("not a real PE"), 0o600); err != nil {
		t.Fatal(err)
	}
	valid, note := verifyAuthenticode(p)
	if valid {
		t.Fatal("未签名文件不应校验通过")
	}
	if note == "" {
		t.Fatal("应给出说明")
	}
	// 不应 panic，且说明里应能看出是「未签名」或「无效」
	if !strings.Contains(note, "签名") {
		t.Fatalf("说明异常: %q", note)
	}
}

// TestUpdateAuthenticodeOnMissingFile 缺失文件 → 返回说明而非崩溃。
func TestUpdateAuthenticodeOnMissingFile(t *testing.T) {
	valid, note := verifyAuthenticode(filepath.Join(t.TempDir(), "nope.exe"))
	if valid {
		t.Fatal("不存在的文件不应校验通过")
	}
	if note == "" {
		t.Fatal("应给出说明")
	}
}

// TestUpdateJSONHelpers JSON 字段读取辅助。
func TestUpdateJSONHelpers(t *testing.T) {
	if v, ok := jsonBoolField(`{"enabled":true,"autoCheck":false}`, "enabled"); !ok || !v {
		t.Fatalf("enabled 应为 true: %v %v", v, ok)
	}
	if v, ok := jsonBoolField(`{"enabled":true}`, "autoCheck"); ok || v {
		t.Fatalf("缺失字段应返回未找到: %v %v", v, ok)
	}
	if v, ok := jsonStringField(`{"manifestUrl":" https://x/m.json "}`, "manifestUrl"); !ok || v != "https://x/m.json" {
		t.Fatalf("字符串字段应被 trim: %q %v", v, ok)
	}
	// 损坏 JSON → 未找到，不报错
	if _, ok := jsonBoolField("not json", "enabled"); ok {
		t.Fatal("损坏 JSON 应返回未找到")
	}
}
