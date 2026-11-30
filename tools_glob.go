package main

import (
	"path/filepath"
	"strings"
)

// truncateHead 保留前 maxLines 行 / maxBytes 字节（先到者为准），不返回半个行。
// 返回 (截断后的内容, 是否发生截断, 实际输出行数)。
func truncateHead(content string, maxLines, maxBytes int) (string, bool, int) {
	if content == "" {
		return "", false, 0
	}
	lines := strings.Split(content, "\n")
	var kept []string
	total := 0
	for _, line := range lines {
		add := len(line)
		if len(kept) > 0 {
			add++ // 换行符
		}
		if len(kept) >= maxLines || total+add > maxBytes {
			break
		}
		kept = append(kept, line)
		total += add
	}
	truncated := len(kept) < len(lines)
	return strings.Join(kept, "\n"), truncated, len(kept)
}

// matchFileGlob 判断 fullPath 是否匹配 pattern（相对 root 计算）。
//   - pattern 不含 "/"：匹配文件基名（任意层级）
//   - pattern 含 "/"：按相对路径匹配，支持 ** 跨目录
func matchFileGlob(pattern, fullPath, root string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return true
	}
	pat := filepath.ToSlash(pattern)
	base := filepath.Base(fullPath)
	if !strings.Contains(pat, "/") {
		ok, _ := filepath.Match(pat, base)
		return ok
	}
	return globMatch(pat, relPosix(fullPath, root))
}

// globMatch 匹配以 "/" 分段的 glob，支持 **（跨零或多段）。
func globMatch(pattern, name string) bool {
	return globMatchParts(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func globMatchParts(pat, parts []string) bool {
	if len(pat) == 0 {
		return len(parts) == 0
	}
	if pat[0] == "**" {
		for i := 0; i <= len(parts); i++ {
			if globMatchParts(pat[1:], parts[i:]) {
				return true
			}
		}
		return false
	}
	if len(parts) == 0 {
		return false
	}
	ok, err := filepath.Match(pat[0], parts[0])
	if err != nil || !ok {
		return false
	}
	return globMatchParts(pat[1:], parts[1:])
}

// relPosix 返回 fullPath 相对 root 的路径，统一用 "/" 分隔。
func relPosix(fullPath, root string) string {
	rel, err := filepath.Rel(root, fullPath)
	if err != nil {
		rel = fullPath
	}
	return filepath.ToSlash(rel)
}

// isIgnoredDir 判断搜索时应跳过的常见目录（类似 .gitignore 的粗粒度实现）。
func isIgnoredDir(name string) bool {
	switch name {
	case ".git", ".hg", ".svn", "node_modules", "dist", "build", ".next", ".nuxt",
		".cache", "vendor", "target", ".idea", ".vscode", "__pycache__", ".venv", "venv":
		return true
	}
	return false
}
