package main

// 超大工具输出落盘（ROADMAP P1-3 的「完整输出落盘到托管文件」）。
//
// 动机：truncateOutput 只保留头部，超限部分**直接丢弃**——用户与模型都拿不到
// 完整输出，而长日志 / 大 JSON / 测试报告这类场景恰恰需要完整内容。
//
// 行为：输出超过 truncateLimit 时，把**完整内容**写进应用数据目录下的
// `tool-output/`，工具结果里保留「头部 + 一行指向完整文件的路径」。模型可以
// 用 read 工具按需取用（对齐 Pi / Claude Code 的 spill 行为），用户也能直接
// 打开该路径查看或检索。
//
// 为什么路径写进结果文本、而不是新增结构化字段：工具结果最终就是发给模型的
// 一段文本，UI 展示的也是这段文本；把路径写在文本里，模型与用户看到的信息
// 完全一致，且不需要动前端渲染与消息 schema。

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// toolOutputDirName 落盘目录名（位于应用数据目录下）。
	toolOutputDirName = "tool-output"
	// spillKeepFiles 落盘文件数量上限：超出按文件名（= 时间序）淘汰最旧的。
	spillKeepFiles = 100
	// spillMaxBytes 单个落盘文件的大小上限。超过这个量级仍只截断——
	// 再大的输出既不可读，也会让落盘目录失控。
	spillMaxBytes = 4 << 20
	// spillMaxTotalBytes 落盘目录总容量预算：超出时从最旧的文件开始删。
	spillMaxTotalBytes = 64 << 20
)

// spillDir 返回落盘目录（应用数据目录/tool-output），并确保存在。
func spillDir() (string, error) {
	dir, err := appDir()
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, toolOutputDirName)
	if err := os.MkdirAll(p, 0o700); err != nil {
		return "", err
	}
	return p, nil
}

// spillToolOutput 在输出超限且**值得落盘**时，把完整内容写入托管文件，
// 返回「头部 + 落盘指引」；否则退化为 truncateOutput 的纯截断。
//
// 以下情况不落盘（直接截断，避免无意义的磁盘开销）：
//   - 输出未超限；
//   - 输出超过 spillMaxBytes（落盘也失去可读性）；
//   - 目录不可用或写盘失败（工具本身不该因为「附带功能」失败）。
func spillToolOutput(s string) string {
	limit := truncateLimit()
	if len(s) <= limit {
		return s
	}
	head := s[:limit]
	if len(s) > spillMaxBytes {
		return head + "\n…[输出截断]"
	}
	path, err := writeSpillFile(s)
	if err != nil {
		// 落盘失败降级为纯截断——不因此让工具调用失败。
		return head + "\n…[输出截断]"
	}
	return head + fmt.Sprintf("\n…[输出截断，完整内容已存至 %s]", path)
}

// writeSpillFile 把完整内容写入一个新的落盘文件，返回其绝对路径。
// 文件名带 UTC 时间戳，保证按名称排序即按时间排序，便于淘汰与排查。
func writeSpillFile(content string) (string, error) {
	dir, err := spillDir()
	if err != nil {
		return "", err
	}
	name := time.Now().UTC().Format("2006-01-02T15-04-05.000Z") + "-" + shortRandHex() + ".txt"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return "", err
	}
	// 每次写入后顺手清理，避免长期运行下目录无界增长。
	_ = pruneSpillFiles(dir)
	return path, nil
}

// pruneSpillFiles 控制落盘目录的规模：先按数量删掉最旧的，再按总容量删到预算内。
// 文件名是 UTC 时间戳前缀，字典序即时间序。
func pruneSpillFiles(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".txt") {
			continue
		}
		names = append(names, e.Name())
	}
	if len(names) == 0 {
		return nil
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	// 1) 数量上限
	for len(names) > spillKeepFiles {
		_ = os.Remove(filepath.Join(dir, names[len(names)-1]))
		names = names[:len(names)-1]
	}
	// 2) 总容量预算：从最旧的开始删
	var total int64
	sizes := make([]int64, len(names))
	for i, n := range names {
		fi, err := os.Stat(filepath.Join(dir, n))
		if err != nil {
			sizes[i] = 0
			continue
		}
		sizes[i] = fi.Size()
		total += fi.Size()
	}
	for i := len(names) - 1; i >= 0 && total > spillMaxTotalBytes; i-- {
		if sizes[i] == 0 {
			continue
		}
		if err := os.Remove(filepath.Join(dir, names[i])); err == nil {
			total -= sizes[i]
		}
	}
	return nil
}

// shortRandHex 返回一个短随机十六进制串，用于避免同一毫秒内的文件名冲突。
// 用 crypto/rand 会引入一个只为「文件名唯一」服务的依赖，且本场景的冲突
// 只会导致覆盖一个临时文件，因此这里用时间戳低比特 + 进程内计数即可。
func shortRandHex() string {
	return fmt.Sprintf("%04x", time.Now().UnixNano()&0xffff)
}
