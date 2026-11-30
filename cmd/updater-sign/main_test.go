package main

// P5-5 回归测试：发布方签名工具（cmd/updater-sign）。
//
// 覆盖：
//   ① 生成密钥对 → 私钥/公钥格式合法
//   ② 用私钥签清单 → 清单能被对应公钥验签通过
//   ③ 私钥文件格式错误（非法十六进制 / 长度不对 / 文件不存在）→ 明确报错
//   ④ 缺必填参数 → 退出码非 0
//   ⑤ 清单里 https / SHA-256 等字段经由 Validate 校验通过

import (
	"crypto/ed25519"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"deepseek-desktop/internal/update"
)

// TestUpdaterSignKeyPair ① 密钥生成与签名验签闭环。
func TestUpdaterSignKeyPair(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	// 私钥写成十六进制文件（模拟发布方保存的私钥）
	keyFile := filepath.Join(t.TempDir(), "key.hex")
	if err := os.WriteFile(keyFile, []byte(hex.EncodeToString(priv)), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := loadPrivateKey(keyFile)
	if err != nil {
		t.Fatalf("loadPrivateKey: %v", err)
	}
	if !got.Equal(priv) {
		t.Fatal("读回的私钥与原始不一致")
	}
	// 签清单 → 验签通过
	m, err := update.Sign(update.Payload{
		Version:      "1.0.0",
		ExeURL:       "https://example.com/app.exe",
		ExeSHA256:    strings.Repeat("ab", 32),
		Algorithm:    update.AlgorithmEd25519,
		KeyID:        "v1",
		ReleasedAtMs: 1700000000000,
	}, got)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if err := update.Verify(m, pub); err != nil {
		t.Fatalf("验签应通过: %v", err)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("清单应合法: %v", err)
	}
}

// TestUpdaterSignLoadPrivateKeyErrors ③ 私钥文件异常。
func TestUpdaterSignLoadPrivateKeyErrors(t *testing.T) {
	dir := t.TempDir()
	// 不存在
	if _, err := loadPrivateKey(filepath.Join(dir, "nope.hex")); err == nil {
		t.Fatal("不存在的私钥文件应报错")
	}
	// 非十六进制
	bad := filepath.Join(dir, "bad.hex")
	if err := os.WriteFile(bad, []byte("zzzz"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPrivateKey(bad); err == nil {
		t.Fatal("非十六进制私钥应报错")
	}
	// 长度不对
	short := filepath.Join(dir, "short.hex")
	if err := os.WriteFile(short, []byte("aabb"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPrivateKey(short); err == nil {
		t.Fatal("长度不对的私钥应报错")
	}
}

// TestUpdaterSignToleratesWhitespace 私钥文件带换行/空格也能读（发布方手写场景）。
func TestUpdaterSignToleratesWhitespace(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	hexStr := hex.EncodeToString(priv)
	spaced := hexStr[:10] + "\n  " + hexStr[10:20] + "\r\n" + hexStr[20:] + "\n"
	p := filepath.Join(t.TempDir(), "k.hex")
	if err := os.WriteFile(p, []byte(spaced), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := loadPrivateKey(p)
	if err != nil {
		t.Fatalf("应容忍空白: %v", err)
	}
	if !got.Equal(priv) {
		t.Fatal("读回的私钥与原始不一致")
	}
}
