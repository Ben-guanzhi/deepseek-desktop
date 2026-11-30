package main

// PDF 文本提取（GAP_PLAN A2）。
//
// 背景：附件此前只支持图片（base64）与文本文件（内联）。PDF 是办公/技术文档的
// 主要载体，OpenCode 的 read 支持 PDF ≤20MiB，本项目缺失。
//
// 设计取舍：
//   - **在「附加时」提取**而非「请求时」：提取是确定性的，附加后即为普通文本附件
//     （DB 小、模型 payload 小、逻辑与 .txt 完全一致）。若在请求时提取，每轮重复
//     解析 PDF 且 DB 要存原始字节。
//   - **纯 Go 实现**（github.com/ledongthuc/pdf，BSD-3）：不引 CGO，保持单 exe 可移植。
//   - **fail informative**：加密/损坏/无文本层（扫描件）都给明确说明，
//     让用户知道「这份 PDF 提取不到文字」而不是静默变成空附件。
//
// 三条硬边界：
//   1. ≤20MB（与 OpenCode 对齐；超出拒绝并说明）
//   2. 提取文本 ≤500KB（超出截断并附说明——避免撑爆上下文）
//   3. 加密 PDF 返回明确错误（库要求密码，本类场景不支持交互式输密码）

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/ledongthuc/pdf"
)

const (
	// pdfMaxBytes 单份 PDF 的解码后大小上限。
	pdfMaxBytes = 20 << 20
	// pdfMaxTextBytes 提取文本的长度上限（超出截断）。
	pdfMaxTextBytes = 500 << 10
)

// ExtractPdfText 从 base64 编码的 PDF 中提取纯文本（Wails 绑定）。
//
// 输入 base64Data 支持裸 base64 与 data URI（`data:application/pdf;base64,...`）
// 两种形态——前端读文件时两种都方便，不做无谓限制。
// 返回提取到的文本；加密/损坏/无文本层返回 error（degrade informative）。
func (c *ChatService) ExtractPdfText(base64Data, name string) (string, error) {
	raw, err := decodeBase64Arg(base64Data)
	if err != nil {
		return "", fmt.Errorf("PDF 数据解码失败：%w", err)
	}
	if len(raw) == 0 {
		return "", fmt.Errorf("PDF 内容为空")
	}
	if len(raw) > pdfMaxBytes {
		return "", fmt.Errorf("PDF 过大（%.1f MB > 20 MB）：%s", float64(len(raw))/(1<<20), name)
	}
	text, err := extractPdfPlainText(raw)
	if err != nil {
		return "", err
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", fmt.Errorf("未能从 %s 提取到文字（可能是扫描件/图片型 PDF，或已加密）", name)
	}
	if len(text) > pdfMaxTextBytes {
		text = text[:pdfMaxTextBytes] +
			fmt.Sprintf("\n\n[PDF 文本已截断：原文约 %d KB，仅保留前 %d KB]", len(text)/(1<<10), pdfMaxTextBytes/(1<<10))
	}
	return text, nil
}

// extractPdfPlainText 用纯 Go 解析器提取 PDF 全文。
func extractPdfPlainText(raw []byte) (string, error) {
	r, err := pdf.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return "", fmt.Errorf("PDF 解析失败（可能已损坏或加密）：%w", err)
	}
	var b strings.Builder
	for i := 1; i <= r.NumPage(); i++ {
		p := r.Page(i)
		if p.V.IsNull() {
			continue // 空白页/异常页跳过而非整体失败
		}
		// GetPlainText 自带 recover：单页损坏返回 error 而非 panic
		s, err := p.GetPlainText(nil)
		if err != nil || s == "" {
			continue // 单页失败不拖垮整份（扫描件常见）
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(s)
	}
	return b.String(), nil
}

// decodeBase64Arg 兼容裸 base64 与 data URI（有/无 padding 均可）。
func decodeBase64Arg(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, ","); strings.HasPrefix(strings.ToLower(s), "data:") && i >= 0 {
		s = s[i+1:]
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}
