// Command updater-sign 为发布方离线签发更新清单。
//
// 用法：
//
//	updater-sign -key <私钥文件> -keyid v1 -version 0.2.0 \
//	    -url https://example.com/deepseek-desktop-0.2.0.exe \
//	    -sha256 <产物哈希> -size <字节数> -out manifest.json
//
// 私钥格式：64 字节 Ed25519 私钥的十六进制（可用 -genkey 生成）。
// **私钥永不进入应用二进制**——只有公钥会（见 version.go 的 releasePublicKeys）。
//
// 该命令是**发布方工具**，不随应用分发；放在 cmd/ 下只是为了让它与主模块
// 共用 internal/update 的清单格式定义。
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"deepseek-desktop/internal/update"
)

func main() {
	var (
		genKey  = flag.Bool("genkey", false, "生成新的 Ed25519 密钥对并打印（私钥请离线保存）")
		keyPath = flag.String("key", "", "Ed25519 私钥文件（64 字节十六进制）")
		keyID   = flag.String("keyid", "v1", "公钥标识（对应客户端内置公钥表的 keyId）")
		version = flag.String("version", "", "目标版本（major.minor.patch）")
		exeURL  = flag.String("url", "", "产物下载地址（必须 https）")
		sha     = flag.String("sha256", "", "产物 SHA-256（64 位十六进制）")
		size    = flag.Int64("size", 0, "产物字节数（0 = 不声明）")
		notes   = flag.String("notes", "", "更新说明")
		out     = flag.String("out", "", "清单输出路径（stdout = 默认）")
	)
	flag.Parse()

	if *genKey {
		if err := generateKey(); err != nil {
			fmt.Fprintln(os.Stderr, "生成密钥失败:", err)
			os.Exit(1)
		}
		return
	}

	if *version == "" || *exeURL == "" || *sha == "" {
		fmt.Fprintln(os.Stderr, "必须提供 -version / -url / -sha256")
		flag.Usage()
		os.Exit(2)
	}
	if *keyPath == "" {
		fmt.Fprintln(os.Stderr, "必须提供 -key（私钥文件）")
		os.Exit(2)
	}
	priv, err := loadPrivateKey(*keyPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取私钥失败:", err)
		os.Exit(1)
	}

	payload := update.Payload{
		Version:      *version,
		ReleasedAtMs: time.Now().UnixMilli(),
		Notes:        *notes,
		ExeURL:       *exeURL,
		ExeSHA256:    *sha,
		ExeSize:      *size,
		Algorithm:    update.AlgorithmEd25519,
		KeyID:        *keyID,
	}
	m, err := update.Sign(payload, priv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "签名失败:", err)
		os.Exit(1)
	}
	if err := m.Validate(); err != nil {
		fmt.Fprintln(os.Stderr, "清单校验失败:", err)
		os.Exit(1)
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "序列化失败:", err)
		os.Exit(1)
	}
	if *out == "" {
		fmt.Println(string(data))
		return
	}
	if err := os.WriteFile(*out, data, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "写清单失败:", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "已写出清单 %s（版本 %s，公钥标识 %s）\n", *out, m.Version, m.KeyID)
	fmt.Fprintf(os.Stderr, "客户端内置公钥：%s=%s\n", *keyID, hex.EncodeToString(priv.Public().(ed25519.PublicKey)))
}

// generateKey 生成密钥对并打印。
func generateKey() error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	fmt.Println("# Ed25519 私钥（离线保存，勿提交到版本库）：")
	fmt.Println(hex.EncodeToString(priv))
	fmt.Println("# 对应公钥（放进应用的 releasePublicKeys）：")
	fmt.Println(hex.EncodeToString(pub))
	return nil
}

// loadPrivateKey 读取十六进制私钥文件。
func loadPrivateKey(path string) (ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// 容忍文件里的换行/空白。
	clean := make([]byte, 0, len(raw))
	for _, b := range raw {
		if b == '\n' || b == '\r' || b == ' ' || b == '\t' {
			continue
		}
		clean = append(clean, b)
	}
	dec, err := hex.DecodeString(string(clean))
	if err != nil {
		return nil, fmt.Errorf("私钥不是合法十六进制: %w", err)
	}
	if len(dec) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("私钥长度应为 %d，实际 %d", ed25519.PrivateKeySize, len(dec))
	}
	return ed25519.PrivateKey(dec), nil
}
