package main

// 项目信任 + AGENTS.md 分层指引 + Prompt 模板（ROADMAP P3-2 / P3-3）。
//
// P3-2 项目信任：此前只要把目录设为工作区，它就成了工具根。Pi 的模型更稳：
// 目录里的「可执行资源」需要用户明确批准（trust.json 按目录持久化决策，
// defaultProjectTrust 兜底）。本项目没有项目级扩展可加载，需要信任的是——
// 工作区本身作为**工具根**（读/写/执行都发生在里面）。
//
// P3-3 AGENTS.md：从工作区向上收集项目指引并注入 system prompt（Pi/OpenCode 同款）；
// 模板目录 .deepseek-desktop/prompts/*.md → /命令。

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ─────────────── 项目信任（P3-2）───────────────

// 信任决策取值。
const (
	TrustAsk    = "ask"
	TrustAlways = "always"
	TrustNever  = "never"
)

const trustFileName = "trust.json"

// trustEntry 一个目录的信任决策。
type trustEntry struct {
	Path      string `json:"path"`
	Trusted   bool   `json:"trusted"`
	UpdatedAt int64  `json:"updatedAt"`
}

// trustStore trust.json 的内存映像。
type trustStore struct {
	mu       sync.Mutex
	path     string
	default_ string // ask | always | never
	entries  map[string]bool
}

// TrustDefault 返回全局默认信任策略。
func TrustDefault() string { return TrustAsk }

// loadTrustStore 读取 trust.json（不存在/损坏 → 全部未决策 + 默认 ask）。
func loadTrustStore() *trustStore {
	t := &trustStore{default_: TrustAsk, entries: map[string]bool{}}
	dir, err := appDir()
	if err != nil {
		return t
	}
	t.path = filepath.Join(dir, trustFileName)
	data, err := os.ReadFile(t.path)
	if err != nil {
		return t
	}
	var entries []trustEntry
	if err := jsonUnmarshalStrict(data, &entries); err != nil {
		return t
	}
	for _, e := range entries {
		if e.Path == "" {
			continue
		}
		t.entries[canonicalTrustPath(e.Path)] = e.Trusted
	}
	return t
}

// canonicalTrustPath 规范化目录路径（Windows 大小写不敏感、统一分隔符）。
func canonicalTrustPath(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = filepath.Clean(dir)
	}
	abs = filepath.Clean(abs)
	if isWindows() {
		return strings.ToLower(abs)
	}
	return abs
}

// Decision 返回目录的信任决策：true=信任 / false=明确拒绝 / ok=false=未决策（走默认）。
func (t *trustStore) Decision(dir string) (trusted, ok bool) {
	if t == nil {
		return false, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	trusted, ok = t.entries[canonicalTrustPath(dir)]
	return trusted, ok
}

// Set 保存目录的信任决策并落盘。
func (t *trustStore) Set(dir string, trusted bool) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	t.entries[canonicalTrustPath(dir)] = trusted
	entries := make([]trustEntry, 0, len(t.entries))
	for p, v := range t.entries {
		entries = append(entries, trustEntry{Path: p, Trusted: v, UpdatedAt: time.Now().UnixMilli()})
	}
	path := t.path
	t.mu.Unlock()
	if path == "" {
		return nil
	}
	return atomicWriteFile(path, mustJSON(entries), 0o600)
}

// IsWorkspaceTrusted 判断工作区目录是否已被信任（供工具执行前检查）。
// 未决策时按 defaultProjectTrust 兜底（默认 ask → 未信任，由 UI 弹框）。
func IsWorkspaceTrusted(dir string) bool {
	if dir == "" {
		return true // 无工作区（无文件访问）不涉及信任
	}
	t := loadTrustStore()
	if trusted, ok := t.Decision(dir); ok {
		return trusted
	}
	// 默认策略：ask → 未批准前不信任。始终/从不场景由 UI 引导设置。
	return t.default_ == TrustAlways
}

// TrustWorkspace 保存「信任该工作区」（Wails 绑定经由 ChatService）。
func TrustWorkspace(dir string, trusted bool) error {
	return loadTrustStore().Set(dir, trusted)
}

// ─────────────── AGENTS.md 分层指引（P3-3）───────────────

const agentsFileName = "AGENTS.md"

// collectAgentsFiles 从工作区向上（到文件系统根前的工作区祖先）收集 AGENTS.md。
// 返回顺序：**越靠近工作区越靠前**（Pi 语义：nested files load nearest-first，
// 具体的指引先注入，通用的垫底）。
func collectAgentsFiles(workDir string, maxFiles int) []string {
	if workDir == "" || maxFiles <= 0 {
		return nil
	}
	var out []string
	cur := filepath.Clean(workDir)
	for i := 0; ; i++ {
		if i > 32 { // 防御性深度上限
			break
		}
		p := filepath.Join(cur, agentsFileName)
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Size() <= maxSnapshotBytes {
			out = append(out, p)
			if len(out) >= maxFiles {
				break
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return out
}

// collectInstructionFiles 按 glob 收集额外的项目指引文件（GAP_PLAN A3）。
//
// glob 相对工作区根（如 "docs/*.md"、"spec/**/*.md"），由 settings.instructionGlobs 配置。
// 与 AGENTS.md 分层发现的关系：**AGENTS.md 在前（更具体、更接近项目约定）**，
// glob 命中的文件在后追加，总文件数受 maxFiles 约束。
//
// 确定性：命中文件按路径排序后返回——同一份配置每次注入顺序一致，
// 避免模型看到「顺序随机」的指引（顺序本身就是一种隐含优先级）。
//
// 安全边界（与 AGENTS.md 一致）：
//   - 单文件 ≤ maxSnapshotBytes（2MiB）；
//   - glob 不跨出工作区（先清洗 pattern，再拒绝任何 `..` 段）；
//   - 目录/异常跳过，不让单个坏文件中断整份指引。
func collectInstructionFiles(workDir string, globs []string, maxFiles int) []string {
	if workDir == "" || maxFiles <= 0 || len(globs) == 0 {
		return nil
	}
	// 短 TTL 缓存（审计 B9）：键含 maxFiles（调用方的配额随 AGENTS.md 数量变化）
	key := fmt.Sprintf("%s\x00%v\x00%d", workDir, globs, maxFiles)
	instrCacheMu.Lock()
	if e, ok := instrCache[key]; ok && time.Now().Before(e.expires) {
		instrCacheMu.Unlock()
		return e.files
	}
	instrCacheMu.Unlock()

	out := collectInstructionFilesUncached(workDir, globs, maxFiles)

	instrCacheMu.Lock()
	if len(instrCache) > 64 {
		instrCache = map[string]instructionCacheEntry{}
	}
	instrCache[key] = instructionCacheEntry{files: out, expires: time.Now().Add(instrCacheTTL)}
	instrCacheMu.Unlock()
	return out
}

func collectInstructionFilesUncached(workDir string, globs []string, maxFiles int) []string {
	root := filepath.Clean(workDir)
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if len(out) >= maxFiles || seen[p] {
			return
		}
		info, err := os.Stat(p)
		if err != nil || info.IsDir() || info.Size() > maxSnapshotBytes {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, g := range globs {
		// 清洗：去掉前导 ./ 与任何 .. 段，防止 glob 逃出工作区
		g = strings.TrimSpace(g)
		g = strings.TrimPrefix(g, "./")
		if g == "" || strings.Contains(g, "..") {
			continue
		}
		matches := globFiles(root, g)
		// globFiles 内部已排序，保证确定性
		for _, m := range matches {
			add(m)
			if len(out) >= maxFiles {
				return out
			}
		}
	}
	return out
}

// globIgnoreDirs `**` 递归时跳过的重目录（审计 B9，2026-11-16）：
// `agentsGuidance` 在**每次模型请求**（含重试）执行，`spec/**/*.md` 一类的
// 配置会把 node_modules/.git 整棵走一遍——每请求 10 万+ 次 ReadDir 纯浪费。
// 只过滤 `**` 的隐式递归；显式段（pattern 里写明的目录名）不过滤，
// `build/**/*.md` 这类有意配置不受影响。
var globIgnoreDirs = map[string]bool{
	"node_modules":       true,
	".git":               true,
	".svn":               true,
	".hg":                true,
	".deepseek-desktop":  true,
}

// globFiles 支持 `**` 的递归 glob。
//
// 为什么不用 filepath.Glob：Go 的 filepath.Glob **不支持 `**` 递归**
// （`**` 被当作两个 `*`，只匹配单层）——而 `spec/**/*.md` 正是 OpenCode
// instructions 文档里的标准写法，不支持就等于没实现。
//
// 语义：`**` 匹配**零个或多个**目录段（与 bash/doublestar 一致），
// 故 `spec/**/*.md` 既匹配 `spec/a.md` 也匹配 `spec/x/y/b.md`。
// 其余段沿用 filepath.Match 的 `*`/`?`/`[...]` 语义。
func globFiles(root, pattern string) []string {
	if !strings.Contains(pattern, "**") {
		m, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			return nil
		}
		sort.Strings(m)
		return m
	}
	segs := strings.Split(filepath.ToSlash(pattern), "/")
	var out []string
	var walk func(dir string, idx int)
	walk = func(dir string, idx int) {
		if idx >= len(segs) {
			return
		}
		seg := segs[idx]
		if seg == "**" {
			if idx == len(segs)-1 {
				// `dir/**`：收集该目录下全部文件
				collectAllFiles(dir, &out)
				return
			}
			// 零段：剩余段在当前目录继续匹配
			walk(dir, idx+1)
			// 多段：逐个子目录递归（跳过 globIgnoreDirs）
			entries, err := os.ReadDir(dir)
			if err != nil {
				return
			}
			for _, e := range entries {
				if e.IsDir() && !globIgnoreDirs[strings.ToLower(e.Name())] {
					walk(filepath.Join(dir, e.Name()), idx)
				}
			}
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		if idx == len(segs)-1 {
			// 末段：匹配文件名
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				if ok, _ := filepath.Match(seg, e.Name()); ok {
					out = append(out, filepath.Join(dir, e.Name()))
				}
			}
			return
		}
		// 中间段：匹配目录名
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if ok, _ := filepath.Match(seg, e.Name()); ok {
				walk(filepath.Join(dir, e.Name()), idx+1)
			}
		}
	}
	walk(root, 0)
	sort.Strings(out)
	return out
}

// collectAllFiles 递归收集 dir 下的全部文件（不含目录；跳过 globIgnoreDirs）。
func collectAllFiles(dir string, out *[]string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if e.IsDir() {
			if globIgnoreDirs[strings.ToLower(e.Name())] {
				continue
			}
			collectAllFiles(p, out)
			continue
		}
		*out = append(*out, p)
	}
}

// instructionGlobCache 指引文件列表的短 TTL 缓存（审计 B9）：`**` 命中的
// 大仓库每请求全子树 ReadDir 是纯浪费，指引文件低频变更，5s TTL 的
// staleness 对提示词无实际影响。条目数有上限防膨胀（换工作区时整表重置）。
var (
	instrCacheMu  sync.Mutex
	instrCache    = map[string]instructionCacheEntry{}
	instrCacheTTL = 5 * time.Second
)

type instructionCacheEntry struct {
	files   []string
	expires time.Time
}

// agentsGuidance 把收集到的 AGENTS.md（+ glob 命中的指引文件）组装为一段 system 指引。
// 每个文件带来源路径，便于模型/用户知道规则出处；空内容跳过。
func agentsGuidance(workDir string, globs []string) string {
	files := collectAgentsFiles(workDir, 5)
	files = append(files, collectInstructionFiles(workDir, globs, 5-len(files))...)
	if len(files) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, p := range files {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		body := strings.TrimSpace(string(data))
		if body == "" {
			continue
		}
		if sb.Len() == 0 {
			sb.WriteString("## 项目指引（来自 AGENTS.md 与 instruction globs）\n\n")
		}
		sb.WriteString("### " + p + "\n\n")
		sb.WriteString(body)
		sb.WriteString("\n\n")
	}
	return sb.String()
}

// ─────────────── Prompt 模板（P3-3）───────────────

// promptTemplate 一个模板命令。
type promptTemplate struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Body        string `json:"body"`
}

// discoverPromptTemplates 扫描 <工作区>/.deepseek-desktop/prompts/*.md 与全局目录。
// 项目覆盖全局同名。body 为去掉 frontmatter 的正文。
func discoverPromptTemplates(workDir string) []promptTemplate {
	type src struct {
		dir      string
		override bool
	}
	var sources []src
	if workDir != "" {
		sources = append(sources, src{dir: filepath.Join(workDir, ".deepseek-desktop", "prompts"), override: true})
	}
	if dir, err := appDir(); err == nil {
		sources = append(sources, src{dir: filepath.Join(dir, "prompts"), override: false})
	}

	byName := map[string]promptTemplate{}
	var order []string
	for _, s := range sources {
		entries, err := os.ReadDir(s.dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".md") {
				continue
			}
			name := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
			data, err := os.ReadFile(filepath.Join(s.dir, e.Name()))
			if err != nil {
				continue
			}
			tpl := parsePromptTemplate(name, string(data))
			_, exists := byName[name]
			if exists && !s.override {
				continue // 项目优先：全局不覆盖已有
			}
			if !exists {
				order = append(order, name)
			}
			byName[name] = tpl
		}
	}
	out := make([]promptTemplate, 0, len(order))
	for _, name := range order {
		out = append(out, byName[name])
	}
	return out
}

// parsePromptTemplate 解析 frontmatter（description）+ 正文（模板）。
// 支持 Pi 语法：$1/$2、$@、$ARGUMENTS、${1:-default}、${@:N}。
// 这里只做**发现与存储**；参数展开在调用点执行。
func parsePromptTemplate(name, content string) promptTemplate {
	tpl := promptTemplate{Name: name, Body: content}
	// 剥离 UTF-8 BOM：Windows 编辑器常加 BOM，而 TrimSpace 不认 U+FEFF——
	// 不剥会让 frontmatter 整个解析不出来（与 SKILL.md 同一个坑）。
	if strings.HasPrefix(stripBOMString(content), "---") {
		if end := strings.Index(content[3:], "\n---"); end >= 0 {
			fm := content[3 : 3+end]
			tpl.Body = strings.TrimSpace(content[3+end+4:])
			for _, line := range strings.Split(fm, "\n") {
				line = strings.TrimSpace(line)
				if v, ok := strings.CutPrefix(line, "description:"); ok {
					tpl.Description = strings.TrimSpace(v)
				}
			}
		}
	}
	if tpl.Description == "" {
		// 取第一行非空正文作描述
		for _, line := range strings.Split(tpl.Body, "\n") {
			line = strings.TrimSpace(line)
			if line != "" {
				tpl.Description = line
				break
			}
		}
	}
	if len(tpl.Description) > 120 {
		tpl.Description = tpl.Description[:120] + "…"
	}
	return tpl
}

// expandPromptTemplate 按参数展开模板（Pi 语法子集）：
//   - $1..$9 位置参数；$@ / $ARGUMENTS 全部参数（空格连接）
//   - ${1:-default} / ${@:-default} 带默认值
//   - 引号分组（"a b" 一个参数）；未闭合引号保留为文本
func expandPromptTemplate(body string, args []string) string {
	all := strings.Join(args, " ")
	repl := func(key string) (string, bool) {
		switch {
		case key == "@" || key == "ARGUMENTS":
			return all, true
		case strings.HasPrefix(key, "@:-"):
			return strings.TrimPrefix(key, "@:-"), true
		}
		// ${N:-default}
		if strings.HasPrefix(key, "@:") {
			return "", false
		}
		if n, ok := parseIndex(key); ok {
			if n >= 1 && n <= len(args) {
				return args[n-1], true
			}
			return "", false
		}
		// ${N:-default} 形式
		if i := strings.Index(key, ":-"); i > 0 {
			if n, ok := parseIndex(key[:i]); ok {
				if n >= 1 && n <= len(args) {
					return args[n-1], true
				}
				return key[i+2:], true
			}
		}
		return "", false
	}
	var sb strings.Builder
	for i := 0; i < len(body); i++ {
		ch := body[i]
		if ch != '$' {
			sb.WriteByte(ch)
			continue
		}
		// ${...} 形式（支持默认值）
		if i+1 < len(body) && body[i+1] == '{' {
			if end := strings.IndexByte(body[i+2:], '}'); end >= 0 {
				key := body[i+2 : i+2+end]
				if v, ok := repl(key); ok {
					sb.WriteString(v)
					i += 2 + end
					continue
				}
				sb.WriteString(body[i : i+2+end+1])
				i += 2 + end
				continue
			}
		}
		// $@ / $ARGUMENTS / $N 裸形式
		if i+1 < len(body) {
			j := i + 1
			// $ARGUMENTS（长名优先，避免被 $A 误吞）
			if strings.HasPrefix(body[j:], "ARGUMENTS") {
				sb.WriteString(all)
				i = j + len("ARGUMENTS") - 1
				continue
			}
			if body[j] == '@' {
				sb.WriteString(all)
				i = j
				continue
			}
			if body[j] >= '0' && body[j] <= '9' {
				for j < len(body) && body[j] >= '0' && body[j] <= '9' {
					j++
				}
				if n, ok := parseIndex(body[i+1 : j]); ok && n >= 1 && n <= len(args) {
					sb.WriteString(args[n-1])
					i = j - 1
					continue
				}
			}
		}
		sb.WriteByte('$')
	}
	return sb.String()
}

// parseIndex 解析纯数字下标。
func parseIndex(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for _, ch := range s {
		if ch < '0' || ch > '9' {
			return 0, false
		}
		n = n*10 + int(ch-'0')
		if n > 1000 {
			return 0, false
		}
	}
	return n, true
}