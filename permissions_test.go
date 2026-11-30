package main

// P3-1 回归测试：权限规则引擎 + shell 扫描器。
//
// 验收对应 ROADMAP.md「阶段 P3 · P3-1」：
//   ① allow 规则 → 不发确认事件；② deny → 不执行且返回说明；
//   ③ 宽 allow 在前、窄 deny 在后 → 后者生效（最后一条匹配）；④ `git status *` 匹配
//      `git status --short` 与 `git status`；⑤ 显式 deny 不被 always 覆盖；
//   ⑥ 无规则文件时行为与旧版完全一致（默认 ask）；⑦ shell 扫描 fail closed。

import (
	"path/filepath"
	"strings"
	"testing"
)

// newPermTestSet 空规则集（不落盘）。
func newPermTestSet(rules ...PermissionRule) *PermissionSet {
	ps := NewPermissionSet("")
	ps.mu.Lock()
	ps.rules = rules
	ps.mu.Unlock()
	return ps
}

// TestPermEvaluateOrder ③ 最后一条匹配生效。
func TestPermEvaluateOrder(t *testing.T) {
	ps := newPermTestSet(
		PermissionRule{Action: ActionShell, Resource: "*", Effect: EffectAllow},
		PermissionRule{Action: ActionShell, Resource: "git push*", Effect: EffectDeny},
	)
	if got := ps.Evaluate(ActionShell, "git status"); got != EffectAllow {
		t.Fatalf("git status 应 allow，实际 %q", got)
	}
	if got := ps.Evaluate(ActionShell, "git push origin main"); got != EffectDeny {
		t.Fatalf("git push 应 deny（后条覆盖），实际 %q", got)
	}
	// 反向顺序 → 结果反转
	ps2 := newPermTestSet(
		PermissionRule{Action: ActionShell, Resource: "git push*", Effect: EffectDeny},
		PermissionRule{Action: ActionShell, Resource: "*", Effect: EffectAllow},
	)
	if got := ps2.Evaluate(ActionShell, "git push origin main"); got != EffectAllow {
		t.Fatalf("宽 allow 在后应覆盖窄 deny，实际 %q", got)
	}
}

// TestPermEvaluateDefaultAsk ⑥ 无匹配默认 ask。
func TestPermEvaluateDefaultAsk(t *testing.T) {
	ps := NewPermissionSet("") // 空
	if got := ps.Evaluate(ActionShell, "rm -rf /"); got != EffectAsk {
		t.Fatalf("无匹配应 ask，实际 %q", got)
	}
	if got := ps.Evaluate(ActionRead, "any.txt"); got != EffectAsk {
		t.Fatalf("空表应 ask，实际 %q", got)
	}
}

// TestPermWildcardSemantics ④ 通配符语义：`*` 跨段、`?` 单字符、尾 `*` 匹配裸命令。
func TestPermWildcardSemantics(t *testing.T) {
	cases := []struct {
		pattern, value string
		want           bool
	}{
		{"git status *", "git status --short", true},
		{"git status *", "git status", true}, // 尾 `*` 匹配裸命令
		{"git status *", "git statusx", false},
		{"*", "anything at all", true},
		{"*.env", "config.env", true},
		{"*.env", "config.env.bak", false},
		{"a?c", "abc", true},
		{"a?c", "ac", false},
		{"src/*.go", "src/main.go", true},
		{"src/*.go", "src/deep/main.go", true}, // `*` 跨分隔符（资源模式直觉）
		{"docs", "docs", true},
		{"docs", "docs2", false},
		// 审计 B8：空模式不匹配任何非空值（修复前与 `*` 同义 → 全放行/全拒）
		{"", "anything at all", false},
		// 审计 F6（2026-11-17）：shell allow 规则的实际语义边界——
		// ① 前缀模式匹配**任意后缀**（含换行/分隔符已被 A1 拆分拦截，
		//    此处钉住「拆分后的子命令」这条唯一通路）：
		{"git push *", "git push origin main --force", true},
		// ② 模式里的引号按字面匹配（无转义机制，规则与命令需逐字符一致）
		{`echo "a b"`, `echo "a b"`, true},
		{`echo "a b"`, `echo a b`, false},
		// ③ `?` 匹配任意单**字节**——多字节 UTF-8 字符需按字节数给 `?`（已知边界）
		{"cat ???.txt", "cat abc.txt", true},
	}
	for _, c := range cases {
		if got := globMatchPattern(c.pattern, c.value); got != c.want {
			t.Errorf("globMatchPattern(%q,%q)=%v，期望 %v", c.pattern, c.value, got, c.want)
		}
	}
}

// TestPermShellSubcommandPath（审计 F6 + A1 联合语义）：
// shell 规则求值的完整通路——复合命令先拆分、子命令逐条 Evaluate。
// 该不变量是「allow 规则只放行用户看到的子命令」的根据；A1 修复保证
// 换行/单 `&` 也走拆分，本测试钉住通路本身。
func TestPermShellSubcommandPath(t *testing.T) {
	ps := newPermTestSet(PermissionRule{Action: ActionShell, Resource: "git push *", Effect: EffectAllow})
	cmd := "git push origin main && rm -rf /"
	subs, err := scanShellCommand(cmd)
	if err != nil {
		t.Fatalf("scanShellCommand: %v", err)
	}
	if len(subs) != 2 {
		t.Fatalf("应拆出 2 条子命令，实际 %v", subs)
	}
	allowCount := 0
	for _, sub := range subs {
		if ps.Evaluate(ActionShell, sub) == EffectAllow {
			allowCount++
		}
	}
	if allowCount != 1 {
		t.Fatalf("只有 git push 子命令应命中 allow，实际 %d 条放行", allowCount)
	}
}

// TestPermActionNormalization 工具名 → 动作归一。
func TestPermActionNormalization(t *testing.T) {
	ps := newPermTestSet(PermissionRule{Action: ActionEdit, Resource: "*", Effect: EffectDeny})
	// write / edit / write_file 都映射到 edit
	for _, tool := range []string{"write", "edit", "write_file", "EDIT"} {
		if got := ps.Evaluate(tool, "x.txt"); got != EffectDeny {
			t.Fatalf("工具 %q 应命中 edit 规则，实际 %q", tool, got)
		}
	}
	ps2 := newPermTestSet(PermissionRule{Action: ActionShell, Resource: "*", Effect: EffectDeny})
	for _, tool := range []string{"bash", "run_command", "powershell", "pwsh"} {
		if got := ps2.Evaluate(tool, "anything"); got != EffectDeny {
			t.Fatalf("工具 %q 应命中 shell 规则，实际 %q", tool, got)
		}
	}
}

// TestPermWindowsPathNormalization Windows 路径归一（反斜杠 + 大小写）。
func TestPermWindowsPathNormalization(t *testing.T) {
	ps := newPermTestSet(PermissionRule{Action: ActionRead, Resource: "c:/users/me/secrets/*", Effect: EffectDeny})
	if !isWindows() {
		t.Skip("大小写不敏感语义仅 Windows")
	}
	if got := ps.Evaluate(ActionRead, `C:\Users\ME\Secrets\key.txt`); got != EffectDeny {
		t.Fatalf("Windows 路径应归一后命中 deny，实际 %q", got)
	}
}

// TestPermEmptyPatternRuleNotMatchAll（审计 B8，2026-11-16）：
// 手写规则 `{action, resource:"", effect}` 不得成为该动作的全匹配规则——
// 修复前空模式与 `*` 同义，allow = 全放行、deny = 全拒，且用户无从察觉。
func TestPermEmptyPatternRuleNotMatchAll(t *testing.T) {
	ps := newPermTestSet(PermissionRule{Action: ActionShell, Resource: "", Effect: EffectAllow})
	if got := ps.Evaluate(ActionShell, "rm -rf /"); got == EffectAllow {
		t.Fatalf("空 pattern 的 allow 规则不应放行任何命令，实际 %q", got)
	}
	psDeny := newPermTestSet(PermissionRule{Action: ActionRead, Resource: "", Effect: EffectDeny})
	if got := psDeny.Evaluate(ActionRead, "config.env"); got == EffectDeny {
		t.Fatalf("空 pattern 的 deny 规则不应拒绝读取，实际 %q", got)
	}
}

// TestPermSetRulesNormalizesFilePatterns（审计 B8）：
// SetRules 对文件类模式做与资源值同一套归一化——设置页手写
// `D:/Secrets/*`（大小写混合）必须能命中已归一化的资源值；
// 修复前只 TrimSpace，allow 规则静默失效。
func TestPermSetRulesNormalizesFilePatterns(t *testing.T) {
	if !isWindows() {
		t.Skip("大小写不敏感语义仅 Windows")
	}
	ps := NewPermissionSet(filepath.Join(t.TempDir(), "permissions.json"))
	if err := ps.SetRules([]PermissionRule{
		{Action: ActionEdit, Resource: `D:/Secrets/*`, Effect: EffectAllow},
	}); err != nil {
		t.Fatalf("SetRules: %v", err)
	}
	if got := ps.Evaluate(ActionEdit, `d:/secrets/token.env`); got != EffectAllow {
		t.Fatalf("归一化后的模式应命中，实际 %q", got)
	}
	// 规则表中的模式本身已被归一化保存
	normalized := false
	for _, r := range ps.Rules() {
		if r.Resource == "d:/secrets/*" {
			normalized = true
		}
	}
	if !normalized {
		t.Fatalf("规则应保存为归一化形式，实际 %+v", ps.Rules())
	}
}

// TestPermAddAllowNeverOverridesDeny ⑤ 显式 deny 不可被 allow 覆盖。
func TestPermAddAllowNeverOverridesDeny(t *testing.T) {
	ps := newPermTestSet(PermissionRule{Action: ActionShell, Resource: "git push*", Effect: EffectDeny})
	if err := ps.AddAllow(ActionShell, "git push *"); err != nil {
		t.Fatalf("AddAllow: %v", err)
	}
	// 规则表中不应出现该 allow
	found := false
	for _, r := range ps.Rules() {
		if r.Effect == EffectAllow && strings.HasPrefix(r.Resource, "git push") {
			found = true
		}
	}
	if found {
		t.Fatal("deny 存在时 AddAllow 应被忽略")
	}
	// 评估结果仍是 deny
	if got := ps.Evaluate(ActionShell, "git push origin"); got != EffectDeny {
		t.Fatalf("deny 应保持生效，实际 %q", got)
	}
}

// TestPermAddAllowIdempotent 重复 AddAllow 不产生重复规则。
func TestPermAddAllowIdempotent(t *testing.T) {
	ps := NewPermissionSet("")
	for i := 0; i < 3; i++ {
		if err := ps.AddAllow(ActionShell, "git status *"); err != nil {
			t.Fatalf("AddAllow #%d: %v", i, err)
		}
	}
	if n := len(ps.Rules()); n != 1 {
		t.Fatalf("幂等 AddAllow 应只留 1 条，实际 %d", n)
	}
}

// TestPermPersistRoundTrip 规则表落盘/加载保真（含非法规则被丢弃）。
func TestPermPersistRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "permissions.json")
	ps := NewPermissionSet(path)
	if err := ps.SetRules([]PermissionRule{
		{Action: "shell", Resource: "git status *", Effect: "allow"},
		{Action: "read", Resource: "*.env", Effect: "deny"},
		{Action: "bogus", Resource: "x", Effect: "maybe"}, // 非法：effect
		{Action: "", Resource: "y", Effect: "allow"},       // 非法：action
	}); err != nil {
		t.Fatalf("SetRules: %v", err)
	}
	if n := len(ps.Rules()); n != 2 {
		t.Fatalf("非法规则应被丢弃，实际 %d 条", n)
	}

	ps2 := NewPermissionSet(path)
	if got := ps2.Evaluate(ActionShell, "git status --short"); got != EffectAllow {
		t.Fatalf("重载后 allow 应生效，实际 %q", got)
	}
	if got := ps2.Evaluate(ActionRead, "api.env"); got != EffectDeny {
		t.Fatalf("重载后 deny 应生效，实际 %q", got)
	}
}

// TestPermCorruptFileFallsBackToAsk 规则文件损坏时回退为全 ask（不崩溃、不失效成 allow）。
func TestPermCorruptFileFallsBackToAsk(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "permissions.json")
	ps := NewPermissionSet(path)
	if err := ps.SetRules([]PermissionRule{{Action: "shell", Resource: "*", Effect: "allow"}}); err != nil {
		t.Fatal(err)
	}
	// 写入坏内容
	if err := atomicWriteFile(path, []byte("{{{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	ps2 := NewPermissionSet(path)
	if got := ps2.Evaluate(ActionShell, "anything"); got != EffectAsk {
		t.Fatalf("损坏文件应回退 ask，实际 %q", got)
	}
}

// ─────────────── shell 扫描器（fail closed） ───────────────

// TestShellScanSplitsAndDetects 复合命令拆分与危险构造检测。
func TestShellScanSplitsAndDetects(t *testing.T) {
	cases := []struct {
		name      string
		cmd       string
		wantSubs  int
		wantErr   bool
	}{
		{"简单命令", "git status", 1, false},
		{"&& 拆分", `git add . && git commit -m "x"`, 2, false},
		{"分号拆分", "echo a; echo b", 2, false},
		{"管道拆分", "cat f | grep x", 2, false},
		{"命令替换拒绝", "echo $(whoami)", 0, true},
		{"反引号拒绝", "echo `id`", 0, true},
		{"eval 拒绝", "eval ls", 0, true},
		{"未闭合引号拒绝", `echo "unclosed`, 0, true},
		{"空命令", "   ", 0, true},
	}
	for _, c := range cases {
		subs, err := scanShellCommand(c.cmd)
		if c.wantErr {
			if err == nil {
				t.Errorf("%s：应返回扫描错误，实际 subs=%v", c.name, subs)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s：不应报错，实际 %v", c.name, err)
			continue
		}
		if len(subs) != c.wantSubs {
			t.Errorf("%s：应拆出 %d 条，实际 %d（%v）", c.name, c.wantSubs, len(subs), subs)
		}
	}
}

// TestShellScanPowerShell PowerShell 的 `;` 拆分与动态构造检测。
func TestShellScanPowerShell(t *testing.T) {
	subs, err := scanShellCommand("Get-Process; Get-Date")
	if err != nil {
		t.Fatalf("分号拆分不应报错: %v", err)
	}
	if len(subs) != 2 {
		t.Fatalf("应拆出 2 条，实际 %v", subs)
	}
	if _, err := scanShellCommand("Invoke-Expression $cmd"); err == nil {
		t.Fatal("Invoke-Expression 应被拒绝")
	}
}

// TestShellScanFailClosed ⑦ 无法安全解析的命令必须报错（绝不放行）。
func TestShellScanFailClosed(t *testing.T) {
	for _, cmd := range []string{
		`for %i in (1,2) do @echo %i`,   // cmd for 循环（动态）
		`echo "mismatched 'quotes"`,     // 引号不闭合
		`start /b calc`,                 // start 启动后台进程
	} {
		if _, err := scanShellCommand(cmd); err == nil {
			t.Errorf("命令 %q 应 fail closed", cmd)
		}
	}
}

// TestShellScanNewlineAndAmpersand A1：换行与单个 `&` 必须当分隔符。
// 执行器是 `cmd /c <raw>` / `powershell -Command <raw>`，两者都把换行当命令分隔符、
// cmd 把单个 `&` 当无条件分隔符；扫描器不拆分时 `*` 会跨换行匹配，第二段免确认执行。
func TestShellScanNewlineAndAmpersand(t *testing.T) {
	cases := []struct {
		name     string
		cmd      string
		wantSubs []string
	}{
		{"换行拆分", "git status\nrm -rf x", []string{"git status", "rm -rf x"}},
		{"CRLF 拆分", "echo a\r\necho b", []string{"echo a", "echo b"}},
		{"单个 & 拆分", "git status & calc", []string{"git status", "calc"}},
		{"引号内换行不拆", "echo \"a\nb\"", []string{"echo \"a\nb\""}},
		{"空段跳过", "echo a\n\n\necho b", []string{"echo a", "echo b"}},
	}
	for _, c := range cases {
		subs, err := scanShellCommand(c.cmd)
		if err != nil {
			t.Errorf("%s：不应报错，实际 %v", c.name, err)
			continue
		}
		if len(subs) != len(c.wantSubs) {
			t.Errorf("%s：应拆出 %v，实际 %v", c.name, c.wantSubs, subs)
			continue
		}
		for i, want := range c.wantSubs {
			if subs[i] != want {
				t.Errorf("%s：子命令 %d 应为 %q，实际 %q", c.name, i, want, subs[i])
			}
		}
	}
}

// TestShellScanNewlineNotBypassingAllow A1 的安全不变量：
// allow 规则 `git status *` 存在时，`git status\nrm -rf x` 整体必须落到 ask
// （拆分后第二段 `rm -rf x` 不匹配规则），而不是靠 `*` 跨换行整体放行。
func TestShellScanNewlineNotBypassingAllow(t *testing.T) {
	ps := NewPermissionSet(filepath.Join(t.TempDir(), "permissions.json"))
	if err := ps.SetRules([]PermissionRule{
		{Action: ActionShell, Resource: "git status *", Effect: EffectAllow},
	}); err != nil {
		t.Fatalf("SetRules: %v", err)
	}
	// 与工具执行层同款的求值方式：扫描出子命令，逐条 Evaluate。
	subs, err := scanShellCommand("git status\nrm -rf x")
	if err != nil {
		t.Fatalf("扫描不应报错: %v", err)
	}
	for _, sub := range subs {
		if ps.Evaluate(ActionShell, sub) != EffectAllow {
			return // 任一子命令非 allow ⇒ 整条命令不会免确认放行
		}
	}
	t.Fatal("换行第二段被 allow 规则跨行放行（A1 回归）")
}