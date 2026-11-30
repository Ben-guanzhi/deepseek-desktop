package update

// P5-5 回归测试：更新清单的签名、验签与版本比较。
//
// 验收对应 ROADMAP.md「阶段 P5 · P5-5 自动更新 + 签名」：
//   ① 签名 → 验签通过；篡改任一字段 → 验签失败
//   ② 清单结构校验（version / https URL / SHA-256 格式 / 体积非负）
//   ③ 公钥表解析与挑选（多密钥轮换、未知 keyId、缺公钥）
//   ④ 版本比较（semver 子集；预发布版低于正式版；不降级）
//   ⑤ 公钥表为空 → 自动更新关闭（ErrNoPublicKey）

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
)

// testKeyPair 生成测试用密钥对。
func testKeyPair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	return pub, priv
}

// testPayload 构造一份合法清单。
func testPayload() Payload {
	return Payload{
		Version:      "0.2.0",
		ReleasedAtMs: 1700000000000,
		Notes:        "修复若干问题\n新增 worktree 隔离",
		ExeURL:       "https://example.com/deepseek-desktop-0.2.0.exe",
		ExeSHA256:    strings.Repeat("ab", 32),
		ExeSize:      26339840,
		Algorithm:    AlgorithmEd25519,
		KeyID:        "v1",
	}
}

// TestManifestSignVerify ① 签名 → 验签通过。
func TestManifestSignVerify(t *testing.T) {
	pub, priv := testKeyPair(t)
	m, err := Sign(testPayload(), priv)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if m.Signature == "" {
		t.Fatal("签名不应为空")
	}
	if err := Verify(m, pub); err != nil {
		t.Fatalf("验签应通过: %v", err)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("清单应合法: %v", err)
	}
}

// TestManifestTamperFails ① 篡改任一字段 → 验签失败。
func TestManifestTamperFails(t *testing.T) {
	pub, priv := testKeyPair(t)
	base, err := Sign(testPayload(), priv)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	mutations := []struct {
		name string
		fn   func(*Manifest)
	}{
		{"版本号", func(m *Manifest) { m.Version = "9.9.9" }},
		{"下载地址", func(m *Manifest) { m.ExeURL = "https://evil.example.com/x.exe" }},
		{"哈希", func(m *Manifest) { m.ExeSHA256 = strings.Repeat("cd", 32) }},
		{"体积", func(m *Manifest) { m.ExeSize = 1 }},
		{"说明", func(m *Manifest) { m.Notes = "恶意说明" }},
		{"签名本身", func(m *Manifest) { m.Signature = "AAAA" }},
	}
	for _, tc := range mutations {
		m := base
		tc.fn(&m)
		err := Verify(m, pub)
		if err == nil {
			t.Fatalf("篡改 %s 后验签应失败", tc.name)
		}
		if !errors.Is(err, ErrSignatureInvalid) {
			t.Fatalf("篡改 %s 应返回 ErrSignatureInvalid，实际 %v", tc.name, err)
		}
	}
}

// TestManifestWrongKey 换一把公钥 → 验签失败。
func TestManifestWrongKey(t *testing.T) {
	_, priv := testKeyPair(t)
	otherPub, _ := testKeyPair(t)
	m, err := Sign(testPayload(), priv)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if err := Verify(m, otherPub); !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("应验签失败，实际 %v", err)
	}
}

// TestManifestValidate ② 结构校验。
func TestManifestValidate(t *testing.T) {
	cases := []struct {
		name string
		fn   func(*Payload)
		ok   bool
	}{
		{"缺版本", func(p *Payload) { p.Version = "" }, false},
		{"版本格式错", func(p *Payload) { p.Version = "1.2" }, false},
		{"缺地址", func(p *Payload) { p.ExeURL = "" }, false},
		{"非 https", func(p *Payload) { p.ExeURL = "http://example.com/x.exe" }, false},
		{"哈希长度错", func(p *Payload) { p.ExeSHA256 = "abc" }, false},
		{"哈希非十六进制", func(p *Payload) { p.ExeSHA256 = strings.Repeat("zz", 32) }, false},
		{"体积为负", func(p *Payload) { p.ExeSize = -1 }, false},
		{"合法", func(p *Payload) {}, true},
	}
	for _, tc := range cases {
		p := testPayload()
		tc.fn(&p)
		m := Manifest{Payload: p, Signature: "x"}
		err := m.Validate()
		if tc.ok && err != nil {
			t.Fatalf("%s 应通过校验: %v", tc.name, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("%s 应校验失败", tc.name)
		}
	}
}

// TestPublicKeySet ③ 公钥表解析与挑选。
func TestPublicKeySet(t *testing.T) {
	pub1, _ := testKeyPair(t)
	pub2, _ := testKeyPair(t)
	raw := "v1=" + hexOf(pub1) + ",v2=" + hexOf(pub2)
	set, err := ParsePublicKeySet(raw)
	if err != nil {
		t.Fatalf("ParsePublicKeySet: %v", err)
	}
	if len(set) != 2 {
		t.Fatalf("应有 2 把公钥，实际 %d", len(set))
	}
	// 按 keyId 精确挑选
	got, err := set.Select("v2")
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if hexOf(got) != hexOf(pub2) {
		t.Fatal("挑选的公钥不对")
	}
	// 未知 keyId → 明确错误
	if _, err := set.Select("v9"); err == nil {
		t.Fatal("未知 keyId 应报错")
	}
	// 空 keyId + 多公钥 → 明确错误（不能瞎猜）
	if _, err := set.Select(""); err == nil {
		t.Fatal("多公钥且未指定 keyId 应报错")
	}
	// 空集合 → ErrNoPublicKey
	empty, err := ParsePublicKeySet("")
	if err != nil {
		t.Fatalf("ParsePublicKeySet(\"\"): %v", err)
	}
	if _, err := empty.Select("v1"); !errors.Is(err, ErrNoPublicKey) {
		t.Fatalf("空公钥表应返回 ErrNoPublicKey，实际 %v", err)
	}
	// 单公钥 + 空 keyId → 选中那唯一一把
	single, err := ParsePublicKeySet("only=" + hexOf(pub1))
	if err != nil {
		t.Fatalf("ParsePublicKeySet: %v", err)
	}
	if _, err := single.Select(""); err != nil {
		t.Fatalf("单公钥应可直接选中: %v", err)
	}
	// 格式错误
	for _, bad := range []string{"nokeyid", "v1=zz", "v1=ab", "=abcd"} {
		if _, err := ParsePublicKeySet(bad); err == nil {
			t.Fatalf("非法公钥表 %q 应报错", bad)
		}
	}
}

// TestPublicKeySetVerifyWithSet 用公钥集合验签。
func TestPublicKeySetVerifyWithSet(t *testing.T) {
	pub, priv := testKeyPair(t)
	set, err := ParsePublicKeySet("v1=" + hexOf(pub))
	if err != nil {
		t.Fatalf("ParsePublicKeySet: %v", err)
	}
	m, err := Sign(testPayload(), priv)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if err := set.VerifyWithSet(m); err != nil {
		t.Fatalf("集合验签应通过: %v", err)
	}
}

// TestVersionCompare ④ 版本比较。
func TestVersionCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"1.0.1", "1.0.0", 1},
		{"1.0.0", "1.0.1", -1},
		{"1.1.0", "1.0.9", 1},
		{"2.0.0", "1.9.9", 1},
		{"v1.2.3", "1.2.3", 0},
		{"1.2.3-rc.1", "1.2.3", -1}, // 预发布 < 正式
		{"1.2.3", "1.2.3-rc.1", 1},
		{"1.2.3-rc.2", "1.2.3-rc.1", 1},
		{"1.2.3-rc.1", "1.2.3-rc.1", 0},
	}
	for _, tc := range cases {
		got := CompareVersionStrings(tc.a, tc.b)
		if got != tc.want {
			t.Fatalf("Compare(%s,%s)=%d，应为 %d", tc.a, tc.b, got, tc.want)
		}
	}
}

// TestIsNewer 不降级：旧版本不该被判为「有更新」。
func TestIsNewer(t *testing.T) {
	if !IsNewer("0.2.0", "0.1.0") {
		t.Fatal("0.2.0 应比 0.1.0 新")
	}
	if IsNewer("0.1.0", "0.2.0") {
		t.Fatal("不应降级")
	}
	if IsNewer("0.2.0", "0.2.0") {
		t.Fatal("同版本不应算更新")
	}
}

// TestParseVersionErrors 版本解析失败。
func TestParseVersionErrors(t *testing.T) {
	for _, bad := range []string{"", "1", "1.2", "1.2.3.4", "a.b.c", "1.-2.3", "-1.0.0"} {
		if _, err := ParseVersion(bad); err == nil {
			t.Fatalf("非法版本 %q 应报错", bad)
		}
	}
}

// TestParseSize 体积展示解析。
func TestParseSize(t *testing.T) {
	// "26.3 MB" = 26.3 * 1MiB = 27577548.8 → 截断为整数。
	if got := ParseSize("26.3 MB"); got != 27577548 {
		t.Fatalf("ParseSize 错误: %d", got)
	}
	if got := ParseSize("512 KB"); got != 512*1024 {
		t.Fatalf("ParseSize 错误: %d", got)
	}
	if got := ParseSize("1024"); got != 1024 {
		t.Fatalf("无单位应按字节: %d", got)
	}
	if got := ParseSize("乱写"); got != 0 {
		t.Fatalf("非法输入应为 0，实际 %d", got)
	}
}

// hexOf 返回公钥的十六进制。
func hexOf(pub ed25519.PublicKey) string {
	const hextable = "0123456789abcdef"
	b := make([]byte, 0, len(pub)*2)
	for _, c := range pub {
		b = append(b, hextable[c>>4], hextable[c&0x0f])
	}
	return string(b)
}
