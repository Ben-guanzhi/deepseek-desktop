// Package update 定义自动更新的清单格式、规范化签名与版本比较。
//
// 设计要点（对应 ROADMAP「阶段 P5 · P5-5 自动更新 + 签名」）：
//
//   - **清单（Manifest）** 声明「有什么版本、在哪下、SHA-256 是多少、发布时间」；
//   - 清单本身用 **Ed25519** 签名，签名**公钥内置在应用二进制里**；
//     客户端只信任「签名验证通过」的清单——即使下载源（CDN / 镜像）被攻破，
//     也无法投递被篡改的安装包。这切断了「先下载再校验」带来的 TOCTOU 窗口：
//     **先验清单签名，再验文件哈希**，两者缺一不可。
//   - **私钥绝不入库**：由发布方用 `cmd/updater-sign` 离线持有，签名后只公开清单与产物。
//   - 版本比较用语义化版本（semver）子集：`major.minor.patch[-prerelease]`，
//     前导 `v` 可省略；预发布版本视为**低于**同号正式版。
//
// 这个包只做纯逻辑（不碰网络、不碰文件系统），便于单测覆盖与跨平台复用。
package update

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// AlgorithmEd25519 清单签名算法标识。
const AlgorithmEd25519 = "ed25519"

// Errors 包级错误（调用方据此区分「格式错」与「签名不合法」）。
var (
	// ErrUnsupportedAlgorithm 清单声明了不支持的签名算法。
	ErrUnsupportedAlgorithm = errors.New("不支持的签名算法")
	// ErrSignatureInvalid 签名验证失败（清单被篡改或密钥不匹配）。
	ErrSignatureInvalid = errors.New("清单签名验证失败")
	// ErrManifestInvalid 清单结构不合法（缺字段 / 格式错）。
	ErrManifestInvalid = errors.New("更新清单不合法")
	// ErrNoPublicKey 未配置可用的发布公钥。
	ErrNoPublicKey = errors.New("未内置发布公钥，自动更新不可用")
)

// Payload 参与签名的清单内容。
//
// **Signature 不在此结构内**——签名覆盖的是 Payload 的规范 JSON 序列化。
// 字段顺序由结构体声明顺序决定（Go 的 json.Marshal 对结构体按声明序输出），
// 因此签名方与验证方只要用同一份 Payload 结构就一定得到相同字节。
type Payload struct {
	// Version 目标版本（semver 子集，如 "0.2.0"）。
	Version string `json:"version"`
	// ReleasedAtMs 发布时间（Unix 毫秒）。
	ReleasedAtMs int64 `json:"releasedAtMs"`
	// Notes 更新说明（纯文本，可含换行）。
	Notes string `json:"notes"`
	// ExeURL 产物下载地址（https 优先）。
	ExeURL string `json:"exeUrl"`
	// ExeSHA256 产物 SHA-256（小写十六进制，64 字符）。
	ExeSHA256 string `json:"exeSha256"`
	// ExeSize 产物字节数（0 = 未声明）。
	ExeSize int64 `json:"exeSize"`
	// Algorithm 签名算法（"ed25519"）。
	Algorithm string `json:"algorithm"`
	// KeyID 公钥标识——支持多密钥轮换（客户端按此挑选内置公钥）。
	KeyID string `json:"keyId"`
}

// Manifest 更新清单 = Payload + 签名。
type Manifest struct {
	Payload
	// Signature 清单签名（base64 的 Ed25519 签名，覆盖 Payload 的规范字节）。
	Signature string `json:"signature"`
}

// CanonicalBytes 返回参与签名的规范字节。
//
// 只对 Payload 序列化（不含 Signature），用 json.Marshal（结构体字段按声明序输出，
// 无 map 排序问题），因此同一 Payload 永远得到同一字节序列。
func (p Payload) CanonicalBytes() ([]byte, error) {
	return json.Marshal(p)
}

// Sign 用 Ed25519 私钥对清单签名，返回带签名的 Manifest。
//
// 私钥来自 cmd/updater-sign（发布方离线持有），**永不进入应用二进制**。
func Sign(p Payload, priv ed25519.PrivateKey) (Manifest, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return Manifest{}, fmt.Errorf("私钥长度非法: %d", len(priv))
	}
	if p.Algorithm == "" {
		p.Algorithm = AlgorithmEd25519
	}
	if p.Algorithm != AlgorithmEd25519 {
		return Manifest{}, ErrUnsupportedAlgorithm
	}
	canonical, err := p.CanonicalBytes()
	if err != nil {
		return Manifest{}, err
	}
	return Manifest{
		Payload:   p,
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, canonical)),
	}, nil
}

// Verify 用 Ed25519 公钥验证清单签名。
//
// 公钥来自内置密钥表（按 KeyID 挑选）；签名不匹配一律返回 ErrSignatureInvalid，
// 调用方**必须**拒绝该清单（不得下载产物）。
func Verify(m Manifest, pub ed25519.PublicKey) error {
	if m.Algorithm != AlgorithmEd25519 {
		return ErrUnsupportedAlgorithm
	}
	sig, err := base64.StdEncoding.DecodeString(m.Signature)
	if err != nil {
		return fmt.Errorf("%w: 签名不是合法 base64: %v", ErrSignatureInvalid, err)
	}
	if len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("%w: 公钥长度非法: %d", ErrSignatureInvalid, len(pub))
	}
	canonical, err := m.Payload.CanonicalBytes()
	if err != nil {
		return err
	}
	if !ed25519.Verify(pub, canonical, sig) {
		return ErrSignatureInvalid
	}
	return nil
}

// Policy 校验策略。
//
// 默认（零值）是**最严**的：只接受 https、生产环境不接受不安全 URL。
// 测试用 httptest 起的是 http://127.0.0.1，因此需要一个显式开关——
// 它必须由调用方**主动传入**，不能靠全局变量（避免测试与生产互相影响）。
type Policy struct {
	// AllowInsecureURL 允许 http:// 地址。
	//
	// **仅供测试**（httptest 服务器是明文 http）。生产路径永远用零值 Policy，
	// 因此「只接受 https」这条规则不会被测试意外放宽。
	AllowInsecureURL bool
}

// requireHTTPS 校验地址协议。
func (p Policy) requireHTTPS(rawURL string) error {
	lower := strings.ToLower(strings.TrimSpace(rawURL))
	if strings.HasPrefix(lower, "https://") {
		return nil
	}
	if p.AllowInsecureURL && strings.HasPrefix(lower, "http://") {
		return nil
	}
	return fmt.Errorf("地址必须是 https: %q", rawURL)
}

// Validate 检查清单结构（不涉及签名）。
func (m Manifest) Validate() error {
	return m.ValidateWith(Policy{})
}

// ValidateWith 按给定策略检查清单结构（不涉及签名）。
func (m Manifest) ValidateWith(p Policy) error {
	if strings.TrimSpace(m.Version) == "" {
		return fmt.Errorf("%w: 缺少 version", ErrManifestInvalid)
	}
	if _, err := ParseVersion(m.Version); err != nil {
		return fmt.Errorf("%w: version 非法: %v", ErrManifestInvalid, err)
	}
	if strings.TrimSpace(m.ExeURL) == "" {
		return fmt.Errorf("%w: 缺少 exeUrl", ErrManifestInvalid)
	}
	if err := p.requireHTTPS(m.ExeURL); err != nil {
		return fmt.Errorf("%w: %v", ErrManifestInvalid, err)
	}
	sum := strings.ToLower(strings.TrimSpace(m.ExeSHA256))
	if len(sum) != 64 {
		return fmt.Errorf("%w: exeSha256 必须是 64 位十六进制", ErrManifestInvalid)
	}
	if _, err := hex.DecodeString(sum); err != nil {
		return fmt.Errorf("%w: exeSha256 不是合法十六进制", ErrManifestInvalid)
	}
	if m.ExeSize < 0 {
		return fmt.Errorf("%w: exeSize 不能为负", ErrManifestInvalid)
	}
	return nil
}

// PublicKeySet 内置公钥集合（keyId → 公钥），支持密钥轮换。
type PublicKeySet map[string]ed25519.PublicKey

// ParsePublicKeySet 解析 "keyId=hex,key2=hex2" 形式的内置公钥表。
//
// 形如 "v1=ab12...,v2=cd34..."；空串 → 空集合（表示未配置）。
func ParsePublicKeySet(s string) (PublicKeySet, error) {
	out := PublicKeySet{}
	s = strings.TrimSpace(s)
	if s == "" {
		return out, nil
	}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		keyID, hexKey, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("公钥表项格式应为 keyId=hex，实际 %q", part)
		}
		keyID = strings.TrimSpace(keyID)
		if keyID == "" {
			return nil, fmt.Errorf("公钥表项缺少 keyId: %q", part)
		}
		raw, err := hex.DecodeString(strings.TrimSpace(hexKey))
		if err != nil {
			return nil, fmt.Errorf("公钥 %q 不是合法十六进制: %w", keyID, err)
		}
		if len(raw) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("公钥 %q 长度应为 %d，实际 %d", keyID, ed25519.PublicKeySize, len(raw))
		}
		out[keyID] = ed25519.PublicKey(raw)
	}
	return out, nil
}

// Select 按 KeyID 挑选公钥。
//
// KeyID 为空时返回集合中**唯一**的那把公钥（单密钥部署的常见情形）；
// 集合为空返回 ErrNoPublicKey；KeyID 找不到返回明确错误。
func (s PublicKeySet) Select(keyID string) (ed25519.PublicKey, error) {
	if len(s) == 0 {
		return nil, ErrNoPublicKey
	}
	if keyID != "" {
		pub, ok := s[keyID]
		if !ok {
			return nil, fmt.Errorf("未知的发布公钥标识 %q", keyID)
		}
		return pub, nil
	}
	if len(s) == 1 {
		for _, pub := range s {
			return pub, nil
		}
	}
	return nil, fmt.Errorf("清单未指定 keyId，且内置了 %d 把公钥，无法确定用哪一把", len(s))
}

// VerifyWithSet 用公钥集合验证清单（先按 KeyID 选公钥，再验签）。
func (s PublicKeySet) VerifyWithSet(m Manifest) error {
	pub, err := s.Select(m.KeyID)
	if err != nil {
		return err
	}
	return Verify(m, pub)
}

// Version 语义化版本（子集）。
type Version struct {
	Major int
	Minor int
	Patch int
	// Pre 预发布标识（无则为空串）。
	Pre string
}

// String 还原为版本字符串。
func (v Version) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if v.Pre != "" {
		s += "-" + v.Pre
	}
	return s
}

// ParseVersion 解析 "v1.2.3" / "1.2.3" / "1.2.3-rc.1"。
func ParseVersion(s string) (Version, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")
	if s == "" {
		return Version{}, errors.New("版本串为空")
	}
	pre := ""
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		pre = s[i+1:]
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return Version{}, fmt.Errorf("版本格式应为 major.minor.patch，实际 %q", s)
	}
	nums := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return Version{}, fmt.Errorf("版本号 %q 不是整数", p)
		}
		if n < 0 {
			return Version{}, fmt.Errorf("版本号不能为负: %q", p)
		}
		nums[i] = n
	}
	return Version{Major: nums[0], Minor: nums[1], Patch: nums[2], Pre: pre}, nil
}

// Compare 比较两个版本：a<b 返回 -1，a==b 返回 0，a>b 返回 1。
//
// 预发布版本**低于**同号正式版（semver 惯例）；两个预发布版本按标识符字典序比较。
func Compare(a, b Version) int {
	if c := cmpInt(a.Major, b.Major); c != 0 {
		return c
	}
	if c := cmpInt(a.Minor, b.Minor); c != 0 {
		return c
	}
	if c := cmpInt(a.Patch, b.Patch); c != 0 {
		return c
	}
	switch {
	case a.Pre == b.Pre:
		return 0
	case a.Pre == "":
		return 1 // 正式版 > 预发布版
	case b.Pre == "":
		return -1
	default:
		return strings.Compare(a.Pre, b.Pre)
	}
}

// CompareVersionStrings 比较两个版本串（解析失败时按字符串比较的降级处理）。
func CompareVersionStrings(a, b string) int {
	va, errA := ParseVersion(a)
	vb, errB := ParseVersion(b)
	if errA != nil || errB != nil {
		return strings.Compare(a, b)
	}
	return Compare(va, vb)
}

// IsNewer 判断 candidate 是否比 current 新。
func IsNewer(candidate, current string) bool {
	return CompareVersionStrings(candidate, current) > 0
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}
