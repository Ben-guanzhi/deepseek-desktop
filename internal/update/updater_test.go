package update

// P5-5 回归测试：清单获取、产物下载与哈希校验（httptest 真实 HTTP 往返）。
//
// 覆盖：
//   ① 正常流程：取清单（验签通过）→ 下载产物 → 哈希一致
//   ② 清单签名不合法 → FetchManifest 失败（**不下载**）
//   ③ 产物哈希不符 → 报错并删除已下载文件
//   ④ 产物体积不符 → 报错并删除已下载文件
//   ⑤ 清单地址非 https → 拒绝
//   ⑥ 无内置公钥 → ErrNoPublicKey
//   ⑦ Check：版本比较（无更新 / 有更新 / 不降级）

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testPolicy 测试专用策略：允许 httptest 的明文 http。
// 生产路径一律用零值 Policy（只接受 https），测试不会放宽该规则。
var testPolicy = Policy{AllowInsecureURL: true}

// 测试产物内容。
const testExeContent = "MZ fake pe payload for updater test"

// setupSignedManifest 生成密钥对并构造一份已签名清单，产物哈希取自实际内容。
func setupSignedManifest(t *testing.T, version string) (ed25519.PublicKey, ed25519.PrivateKey, Manifest, []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	body := []byte(testExeContent)
	sum := sha256.Sum256(body)
	p := Payload{
		Version:      version,
		ReleasedAtMs: 1700000000000,
		Notes:        "测试更新",
		ExeURL:       "https://example.com/app.exe",
		ExeSHA256:    hex.EncodeToString(sum[:]),
		ExeSize:      int64(len(body)),
		Algorithm:    AlgorithmEd25519,
		KeyID:        "v1",
	}
	m, err := Sign(p, priv)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	return pub, priv, m, body
}

// keySetOf 构造单公钥集合。
func keySetOf(pub ed25519.PublicKey) PublicKeySet {
	return PublicKeySet{"v1": pub}
}

// mustJSON 把清单序列化成 JSON 字符串。
func mustJSON(t *testing.T, m Manifest) string {
	t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(data)
}

// TestFetchManifestAndDownload ① 正常流程。
func TestFetchManifestAndDownload(t *testing.T) {
	pub, priv, m, body := setupSignedManifest(t, "0.2.0")
	keys := keySetOf(pub)

	var served string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			w.Write([]byte(served))
		case "/app.exe":
			w.Write(body)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 清单里的下载地址改成测试服务器。
	m.ExeURL = srv.URL + "/app.exe"
	// 改了地址 → 必须重新签名，否则验签必失败（这正是我们要的安全属性）。
	reSigned, err := Sign(m.Payload, priv)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	served = mustJSON(t, reSigned)

	got, err := FetchManifestWith(context.Background(), srv.URL+"/manifest.json", keys, srv.Client(), testPolicy)
	if err != nil {
		t.Fatalf("FetchManifest: %v", err)
	}
	if got.Version != "0.2.0" {
		t.Fatalf("版本不符: %q", got.Version)
	}

	dir := t.TempDir()
	res, err := DownloadAndVerifyWith(context.Background(), got, dir, &HTTPDownloader{Client: srv.Client()}, testPolicy)
	if err != nil {
		t.Fatalf("DownloadAndVerify: %v", err)
	}
	if res.Bytes != int64(len(body)) {
		t.Fatalf("字节数不符: %d", res.Bytes)
	}
	data, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != testExeContent {
		t.Fatalf("内容不符: %q", data)
	}
}

// TestFetchManifestRejectsBadSignature ② 签名不合法 → 失败。
func TestFetchManifestRejectsBadSignature(t *testing.T) {
	pub, _, m, _ := setupSignedManifest(t, "0.2.0")
	// 篡改版本号但不重新签名。
	m.Version = "9.9.9"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(mustJSON(t, m)))
	}))
	defer srv.Close()

	_, err := FetchManifestWith(context.Background(), srv.URL+"/manifest.json", keySetOf(pub), srv.Client(), testPolicy)
	if err == nil {
		t.Fatal("签名不合法应失败")
	}
	if !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("应返回 ErrSignatureInvalid，实际 %v", err)
	}
}

// TestDownloadRejectsHashMismatch ③ 哈希不符 → 报错并删除文件。
func TestDownloadRejectsHashMismatch(t *testing.T) {
	_, _, m, _ := setupSignedManifest(t, "0.2.0")
	m.ExeSHA256 = strings.Repeat("00", 32) // 与实际内容不符
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(testExeContent))
	}))
	defer srv.Close()
	m.ExeURL = srv.URL + "/app.exe"

	dir := t.TempDir()
	_, err := DownloadAndVerifyWith(context.Background(), m, dir, &HTTPDownloader{Client: srv.Client()}, testPolicy)
	if err == nil {
		t.Fatal("哈希不符应失败")
	}
	if !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("应返回 ErrHashMismatch，实际 %v", err)
	}
	// 文件不应残留在磁盘上
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("哈希不符的文件应被删除，目录仍有 %d 项", len(entries))
	}
}

// TestDownloadRejectsSizeMismatch ④ 体积不符 → 报错并删除文件。
func TestDownloadRejectsSizeMismatch(t *testing.T) {
	_, _, m, _ := setupSignedManifest(t, "0.2.0")
	m.ExeSize = 999999
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(testExeContent))
	}))
	defer srv.Close()
	m.ExeURL = srv.URL + "/app.exe"

	dir := t.TempDir()
	_, err := DownloadAndVerifyWith(context.Background(), m, dir, &HTTPDownloader{Client: srv.Client()}, testPolicy)
	if !errors.Is(err, ErrSizeMismatch) {
		t.Fatalf("应返回 ErrSizeMismatch，实际 %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("体积不符的文件应被删除，目录仍有 %d 项", len(entries))
	}
}

// TestFetchManifestRejectsHTTP ⑤ 非 https 地址拒绝。
func TestFetchManifestRejectsHTTP(t *testing.T) {
	pub, _, _, _ := setupSignedManifest(t, "0.2.0")
	_, err := FetchManifest(context.Background(), "http://example.com/m.json", keySetOf(pub), nil)
	if err == nil {
		t.Fatal("http 地址应被拒绝")
	}
}

// TestFetchManifestNoPublicKey ⑥ 无公钥 → ErrNoPublicKey。
func TestFetchManifestNoPublicKey(t *testing.T) {
	_, err := FetchManifest(context.Background(), "https://example.com/m.json", PublicKeySet{}, nil)
	if !errors.Is(err, ErrNoPublicKey) {
		t.Fatalf("应返回 ErrNoPublicKey，实际 %v", err)
	}
}

// TestCheckVersionLogic ⑦ Check 的版本判断。
func TestCheckVersionLogic(t *testing.T) {
	pub, _, m, body := setupSignedManifest(t, "0.5.0")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/app.exe" {
			w.Write(body)
			return
		}
		w.Write([]byte(mustJSON(t, m)))
	}))
	defer srv.Close()

	keys := keySetOf(pub)
	// 当前版本更旧 → 有更新
	res, err := CheckWith(context.Background(), srv.URL+"/manifest.json", "0.4.0", keys, srv.Client(), testPolicy)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !res.Available {
		t.Fatal("0.4.0 → 0.5.0 应有更新")
	}
	// 当前版本更新 → 不降级
	res2, err := CheckWith(context.Background(), srv.URL+"/manifest.json", "0.6.0", keys, srv.Client(), testPolicy)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if res2.Available {
		t.Fatal("0.6.0 → 0.5.0 不应算更新（不降级）")
	}
	// 同版本 → 无更新
	res3, err := CheckWith(context.Background(), srv.URL+"/manifest.json", "0.5.0", keys, srv.Client(), testPolicy)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if res3.Available {
		t.Fatal("同版本不应算更新")
	}
}

// TestDownloaderWritesToDisk 下载器把内容写到目标路径。
func TestDownloaderWritesToDisk(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("hello"))
	}))
	defer srv.Close()
	dir := t.TempDir()
	dst := filepath.Join(dir, "a.bin")
	n, sum, err := (&HTTPDownloader{Client: srv.Client()}).Download(context.Background(), srv.URL+"/x", dst)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if n != 5 {
		t.Fatalf("字节数应为 5，实际 %d", n)
	}
	if sum != "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" {
		t.Fatalf("哈希不符: %s", sum)
	}
	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello" {
		t.Fatalf("内容不符: %q", data)
	}
}

// TestFileSHA256 文件哈希。
func TestFileSHA256(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f.bin")
	if err := os.WriteFile(p, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum, err := FileSHA256(p)
	if err != nil {
		t.Fatalf("FileSHA256: %v", err)
	}
	if sum != "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" {
		t.Fatalf("哈希不符: %s", sum)
	}
}
