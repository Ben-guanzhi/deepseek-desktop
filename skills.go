package main

// Skills（agentskills.io 规范，对齐 Pi 的 skills.md）。
//
// 约定：
//   - 一个 skill = 一个目录，目录内含 SKILL.md
//   - frontmatter：name(必需) / description(必需) / license / compatibility /
//     metadata / allowed-tools / disable-model-invocation
//   - 发现位置：全局 `<应用数据目录>/skills/` 与 项目 `<工作区>/.agents/skills/`
//   - **只把 name + description + path 放进 system prompt**（正文不注入）——
//     否则 N 个 skill 的完整正文会直接撑爆上下文。模型用 /skill:name 按需加载正文。
//   - 项目级 skill 需要**项目信任**（与 .agents/* 下其它内容一致）
//   - 畸形（缺 name 或 description）的 skill 跳过；同名保留先发现的（项目优先）并告警
//
// 这与 AGENTS.md 的分层注入是同一思路：**元数据常驻、正文按需**。

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ─────────────── 内置技能安装（A4）───────────────

//go:embed assets/skills/diagnose-windows-sandbox-acl/SKILL.md
var builtinAclDiagnoseSkill []byte

// installBuiltinSkills 把随程序发行的技能装到全局技能目录（幂等）。
//
// 只在**技能不存在**时写入——用户可能改名/删掉/改写自己的技能，
// 那种情况下不要覆盖（与 pricing.json 的「首次运行写出示例」同一条原则）。
//
// 为什么用「发行内置技能」而不是让用户手写：ACL 沙箱是个有诊断能力的
// 机制，模型需要知道「被拒时先诊断、别直接关沙箱」——这是产品责任，
// 不该依赖用户自己写 SKILL.md。
func installBuiltinSkills() {
	dir, err := appDir()
	if err != nil {
		return
	}
	target := filepath.Join(dir, skillsDirName, "diagnose-windows-sandbox-acl")
	if err := os.MkdirAll(target, 0o755); err != nil {
		return
	}
	file := filepath.Join(target, "SKILL.md")
	if _, err := os.Stat(file); err == nil {
		return // 已存在（含用户改过的版本）——不覆盖
	}
	_ = atomicWriteFile(file, builtinAclDiagnoseSkill, 0o600)
}

const (
	skillFileName    = "SKILL.md"
	skillsDirName    = "skills"
	projectSkillsRel = ".agents/skills"
)

// Skill 一个已发现的技能（正文按需读取，不随列表序列化给前端）。
type Skill struct {
	Name                   string   `json:"name"`
	Description            string   `json:"description"`
	Path                   string   `json:"path"`
	Source                 string   `json:"source"` // global | project
	AllowedTools           []string `json:"allowedTools,omitempty"`
	DisableModelInvocation bool     `json:"disableModelInvocation,omitempty"`
}

// skillFrontmatter SKILL.md 的 frontmatter 字段。
type skillFrontmatter struct {
	Name                   string
	Description            string
	License                string
	Compatibility          string
	AllowedTools           []string
	DisableModelInvocation bool
}

// stripBOMString 去掉字符串开头的 UTF-8 BOM（如果有）。
// 供文本解析器（SKILL.md / Prompt 模板的 frontmatter）复用。
func stripBOMString(s string) string {
	return strings.TrimPrefix(s, string(utf8BOM))
}

// parseSkillFrontmatter 解析 `---` 包裹的 YAML 子集。
//
// 只支持本项目用到的扁平键（字符串 / 布尔 / 逗号或空格分隔的列表）。
// 完整 YAML 解析会引入依赖，而 SKILL.md 的 frontmatter 实际就是这几个字段。
// 解析失败不致命：缺 name/description 的条目会在发现阶段被跳过。
func parseSkillFrontmatter(content string) (skillFrontmatter, string) {
	var fm skillFrontmatter
	body := content
	// 剥离 UTF-8 BOM：Windows 编辑器（含 PowerShell `Set-Content -Encoding UTF8`）
	// 常给文本文件加 BOM，而 strings.TrimSpace **不**把 U+FEFF 当空白——
	// 不剥就会让 `strings.HasPrefix(content,"---")` 失败、frontmatter 整个解析不出来，
	// 技能被静默跳过（实测踩到）。settings.go 早就有同样的教训。
	trimmed := strings.TrimSpace(stripBOMString(content))
	if !strings.HasPrefix(trimmed, "---") {
		return fm, content
	}
	rest := trimmed[3:]
	if i := strings.Index(rest, "\n"); i >= 0 {
		rest = rest[i+1:]
	} else {
		return fm, content
	}
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return fm, content
	}
	block := rest[:end]
	body = strings.TrimSpace(rest[end+4:])

	// 逐行解析键值；列表支持 `a, b` 与 `a b` 两种写法
	for _, raw := range strings.Split(block, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		val = strings.Trim(val, `"'`)
		switch key {
		case "name":
			fm.Name = val
		case "description":
			fm.Description = val
		case "license":
			fm.License = val
		case "compatibility":
			fm.Compatibility = val
		case "allowed-tools", "allowed_tools":
			fm.AllowedTools = splitSkillList(val)
		case "disable-model-invocation", "disable_model_invocation":
			fm.DisableModelInvocation = strings.EqualFold(val, "true") || val == "1"
		}
	}
	return fm, body
}

// splitSkillList 把 `read, write` / `read write` 拆成切片。
func splitSkillList(val string) []string {
	if val == "" {
		return nil
	}
	fields := strings.FieldsFunc(val, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == ';'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// readSkillDir 读一个 skill 目录；缺 SKILL.md 或字段不全返回 false。
func readSkillDir(dir string) (Skill, bool) {
	path := filepath.Join(dir, skillFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		return Skill{}, false
	}
	fm, _ := parseSkillFrontmatter(string(data))
	if strings.TrimSpace(fm.Name) == "" || strings.TrimSpace(fm.Description) == "" {
		// 规范要求两者齐备；缺任一即视为畸形，不加载（Pi 同款容错）
		return Skill{}, false
	}
	return Skill{
		Name:                   strings.TrimSpace(fm.Name),
		Description:            strings.TrimSpace(fm.Description),
		Path:                   path,
		AllowedTools:           fm.AllowedTools,
		DisableModelInvocation: fm.DisableModelInvocation,
	}, true
}

// discoverSkills 收集全局与项目 skill。项目优先（同名时先发现者胜出）。
//
// 项目级 skill 只在工作区**已信任**时加载——.agents/* 下的内容属于项目方，
// 与 Pi 的「项目 .pi/* 须信任」一致。
func discoverSkills(workDir string) []Skill {
	var dirs []struct {
		path   string
		source string
	}
	if workDir != "" && IsWorkspaceTrusted(workDir) {
		dirs = append(dirs, struct {
			path   string
			source string
		}{filepath.Join(workDir, projectSkillsRel), "project"})
	}
	if dir, err := appDir(); err == nil {
		dirs = append(dirs, struct {
			path   string
			source string
		}{filepath.Join(dir, skillsDirName), "global"})
	}

	seen := map[string]bool{}
	var out []Skill
	for _, d := range dirs {
		entries, err := os.ReadDir(d.path)
		if err != nil {
			continue
		}
		// 稳定顺序：按目录名排序，保证同名冲突时结果可预期
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.IsDir() {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			sk, ok := readSkillDir(filepath.Join(d.path, name))
			if !ok {
				continue
			}
			if seen[sk.Name] {
				// 同名保留先发现的（项目先于全局）
				continue
			}
			seen[sk.Name] = true
			sk.Source = d.source
			out = append(out, sk)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// skillsGuidance 把 skill 的**元数据**（不含正文）注入 system prompt。
//
// 格式对齐 Pi：模型知道有哪些技能、各自能做什么、在哪个路径，
// 需要时用 /skill:<name> 拉正文。
func skillsGuidance(skills []Skill) string {
	if len(skills) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("## 可用技能（Skills）\n\n")
	sb.WriteString("需要某个技能时，用 `/skill:<名称>` 拉取完整正文；下列已是全部技能的摘要。\n\n")
	for _, s := range skills {
		fmt.Fprintf(&sb, "- **%s** — %s（来源：%s，路径：%s）\n",
			s.Name, s.Description, s.Source, s.Path)
		if len(s.AllowedTools) > 0 {
			fmt.Fprintf(&sb, "  允许工具：%s\n", strings.Join(s.AllowedTools, ", "))
		}
		if s.DisableModelInvocation {
			sb.WriteString("  仅可通过 /skill 显式加载，模型不得自行调用。\n")
		}
	}
	return sb.String()
}

// LoadSkillBody 读取 skill 正文（去掉 frontmatter），供 /skill 展开。
func LoadSkillBody(s Skill) (string, error) {
	data, err := os.ReadFile(s.Path)
	if err != nil {
		return "", err
	}
	_, body := parseSkillFrontmatter(string(data))
	return strings.TrimSpace(body), nil
}

// FindSkill 按名称（大小写不敏感）查找技能。
func FindSkill(skills []Skill, name string) (Skill, bool) {
	for _, s := range skills {
		if strings.EqualFold(s.Name, name) {
			return s, true
		}
	}
	return Skill{}, false
}
