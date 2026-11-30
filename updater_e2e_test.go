package main

// P5-5 端到端验证：清单文件的完整往返。
//
// 链路：构造 Payload → 签名（与 cmd/updater-sign 同一份 update.Sign）→
//       序列化成 JSON 落盘 → 客户端按「读文件 → 解析 → 验签」路径校验。
//
// 用**固定种子**派生密钥对，保证签名可复现（不依赖随机数），
// 因此测试是确定性的。

import (
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"deepseek-desktop/internal/update"
)

// fixedSeed 固定的 Ed25519 种子（仅测试用，**不是**发布密钥）。
var fixedSeed = []byte("deepseek-desktop-updater-test-seed!")[:32]

// TestManifestFileRoundTrip 清单文件往返：签 → 落盘 → 读回 → 验签。
func TestManifestFileRoundTrip(t *testing.T) {
	priv := ed25519.NewKeyFromSeed(fixedSeed)
	pub := priv.Public().(ed25519.PublicKey)

	payload := update.Payload{
		Version:      "0.2.0",
		ReleasedAtMs: 1700000000000,
		Notes:        "端到端往返验证",
		ExeURL:       "https://example.com/app-0.2.0.exe",
		ExeSHA256:    "277272fdc5b9615e78e530bd9c113f64be58a87820ff5ebf2de2e08fd5220a77",
		ExeSize:      25,
		Algorithm:    update.AlgorithmEd25519,
		KeyID:        "v1",
	}
	m, err := update.Sign(payload, priv)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("清单应合法: %v", err)
	}

	// 落盘 → 读回
	path := filepath.Join(t.TempDir(), "manifest.json")
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseManifestJSON(raw)
	if err != nil {
		t.Fatalf("解析清单: %v", err)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("读回的清单应合法: %v", err)
	}

	// 客户端验签路径
	set := update.PublicKeySet{"v1": pub}
	if err := set.VerifyWithSet(got); err != nil {
		t.Fatalf("验签应通过: %v", err)
	}

	// 版本比较
	if !update.IsNewer(got.Version, "0.1.0") {
		t.Fatal("0.2.0 应比 0.1.0 新")
	}
	if update.IsNewer(got.Version, "0.3.0") {
		t.Fatal("0.2.0 不应比 0.3.0 新")
	}
}

// TestManifestFileRoundTripTampered 落盘后被篡改 → 验签失败。
func TestManifestFileRoundTripTampered(t *testing.T) {
	priv := ed25519.NewKeyFromSeed(fixedSeed)
	pub := priv.Public().(ed25519.PublicKey)

	m, err := update.Sign(update.Payload{
		Version:      "0.2.0",
		ReleasedAtMs: 1700000000000,
		Notes:        "原始说明",
		ExeURL:       "https://example.com/app-0.2.0.exe",
		ExeSHA256:    "277272fdc5b9615e78e530bd9c113f64be58a87820ff5ebf2de2e08fd5220a77",
		ExeSize:      25,
		Algorithm:    update.AlgorithmEd25519,
		KeyID:        "v1",
	}, priv)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	// 模拟 CDN 被攻破：把下载地址换成攻击者的（并保持签名不变）。
	m.ExeURL = "https://evil.example.com/malware.exe"

	path := filepath.Join(t.TempDir(), "manifest.json")
	data, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	got, err := parseManifestJSON(raw)
	if err != nil {
		t.Fatalf("解析清单: %v", err)
	}
	set := update.PublicKeySet{"v1": pub}
	if err := set.VerifyWithSet(got); err == nil {
		t.Fatal("篡改下载地址后验签必须失败（这是整个更新机制的安全支点）")
	}
}
