//go:build windows

package main

// Windows ACL 沙箱（GAP_PLAN A4，对齐 DSH `dsh-sandbox-windows-acl`）。
//
// ── 为什么需要它 ─────────────────────────────────────────────────────────
// 本项目的路径 containment（checkToolPath）只覆盖 read/write/edit/ls/grep/find；
// **bash/powershell 完全没有文件系统约束**——模型可以 `Remove-Item -Recurse C:\`。
// 虽然每条 shell 命令都要用户确认，但确认框只显示命令文本，用户未必意识到
// 它会写到工作区之外（例如 `npm install -g`、`git clean -fdx` 在错误目录）。
//
// ── 机制（与 DSH 同构）──────────────────────────────────────────────────
// 1. 造一个**能力 SID**（S-1-4-<hash>，NonUnique 授权机构）——它不对应任何真实
//    账户，除我们显式授予的 ACE 之外哪儿都没有权限。
// 2. 在工作区（与私有临时目录）的 DACL 上**显式允许**该 SID：
//    读/写/执行/删除 + 继承到子目录与文件。
// 3. 用 CreateRestrictedToken 造一个**受限令牌**，其 RestrictedSids =
//    {Everyone, 登录 SID, 能力 SID}。Windows 的访问检查要求**所有**受限 SID
//    都被授予，于是：
//       · 读：Everyone 到处可读 → 放行（shell 仍能用 go/node/系统文件）
//       · 写：只有能力 SID 被授予的工作区/临时目录 → **其余全部拒绝**
// 4. 用该令牌启动子进程（exec.Cmd + SysProcAttr.Token）。
//
// ── 失败契约 ─────────────────────────────────────────────────────────────
// **绝不无约束地启动**：令牌创建/授权失败时直接返回错误，不 fallback 到普通 exec。
// 与 DSH 的 "The child is NEVER spawned unrestricted" 一致。
//
// ── 已知边界（如实记录）─────────────────────────────────────────────────
//   · 只约束**新创建**的子进程；由它再派生的进程同样受令牌约束（令牌是继承的）。
//   · 不影响已经跑起来的进程，也不约束非文件系统操作（网络、注册表）。
//   · 工作区的 ACE 会**留存**（作为复用缓存，DSH 同款）——它只授予一个
//     无人具备的 SID，本身不扩大任何真实账户的权限。
//   · 需要管理员权限的场景（写 Program Files 等）在沙箱内会失败——这是预期。

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// CreateRestrictedToken / SetEntriesInAclW / GetExplicitEntriesFromAclW
// 均不在 x/sys/windows 的导出面里，手动声明。
var (
	advapi32                       = windows.NewLazySystemDLL("advapi32.dll")
	procCreateRestrictedToken      = advapi32.NewProc("CreateRestrictedToken")
	procSetEntriesInAclW           = advapi32.NewProc("SetEntriesInAclW")
	procGetExplicitEntriesFromAclW = advapi32.NewProc("GetExplicitEntriesFromAclW")
)

// setEntriesInAcl 封装 SetEntriesInAclW（x/sys 只有未导出版本）。
//
// 返回值是 Win32 错误码：0 = ERROR_SUCCESS。
func setEntriesInAcl(count uint32, entries *windows.EXPLICIT_ACCESS, oldAcl *windows.ACL, newACL **windows.ACL) error {
	var p *windows.EXPLICIT_ACCESS
	if count > 0 {
		p = entries
	}
	ret, _, _ := procSetEntriesInAclW.Call(
		uintptr(count),
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(oldAcl)),
		uintptr(unsafe.Pointer(newACL)),
	)
	if ret != 0 {
		return fmt.Errorf("SetEntriesInAcl 失败 (0x%X)", ret)
	}
	return nil
}

// trusteeValueUnion 镜像 TRUSTEE.TrusteeValue 的联合体布局。
//
// 为什么需要它：TrusteeValue 是 uintptr，而 TRUSTEE_IS_SID 形态下它存的是
// *SID。直接 `unsafe.Pointer(uintptr)` 会被 go vet 判定为「可能的误用」
// （uintptr 不保证在 GC 后仍指向对象）——而通过「取结构体字段地址再按指针
// 类型重解释」是 vet 认可的安全模式。
type trusteeValueUnion struct {
	Sid *windows.SID
}

// trusteeSid 取出 TRUSTEE 中 SID 形态的 SID（非 SID 形态返回 nil）。
func trusteeSid(t windows.TRUSTEE) *windows.SID {
	if t.TrusteeForm != windows.TRUSTEE_IS_SID {
		return nil
	}
	u := (*trusteeValueUnion)(unsafe.Pointer(&t.TrusteeValue))
	return u.Sid
}

// getExplicitEntriesFromAcl 枚举 ACL 的显式 ACE。
//
// 返回的数组与其指向的 SID 都由**同一块**系统内存承载，
// 调用方负责 LocalFree(handle)；handle 为 0 表示无条目。
func getExplicitEntriesFromAcl(acl *windows.ACL) (entries []*windows.EXPLICIT_ACCESS, mem windows.Handle, err error) {
	if acl == nil {
		return nil, 0, nil
	}
	var count uint32
	var list *windows.EXPLICIT_ACCESS
	ret, _, _ := procGetExplicitEntriesFromAclW.Call(
		uintptr(unsafe.Pointer(acl)),
		uintptr(unsafe.Pointer(&count)),
		uintptr(unsafe.Pointer(&list)),
	)
	if ret != 0 {
		return nil, 0, fmt.Errorf("GetExplicitEntriesFromAcl 失败 (0x%X)", ret)
	}
	if list == nil || count == 0 {
		return nil, 0, nil
	}
	// 注意：返回的是指针切片，元素指向同一块待 LocalFree 的内存
	out := make([]*windows.EXPLICIT_ACCESS, int(count))
	raw := unsafe.Slice(list, int(count))
	for i := range raw {
		out[i] = &raw[i]
	}
	return out, windows.Handle(unsafe.Pointer(list)), nil
}

// SECURITY_NON_UNIQUE_SID_AUTHORITY = S-1-4-*（DSH 使用的授权机构）。
// 选它而非 LOCAL(2)：NonUnique 本就是给「不保证跨机唯一」的本地 SID 用的，
// 正合「能力 SID」的语义；且不会与任何系统账户的 SID 冲突。
var sidNonUniqueAuthority = windows.SidIdentifierAuthority{Value: [6]byte{0, 0, 0, 0, 0, 4}}

// createRestrictedTokenFlags = DISABLE_MAX_PRIVILEGE(0x1) | WRITE_RESTRICTED(0x8)。
//
// **WRITE_RESTRICTED 是这套机制的开关**：它让受限 SID 列表**只作用于写检查**——
// 读访问仍走令牌自身的 SID，因此 shell 能正常读系统文件、加载 DLL。
// 若漏掉它（Flags=0），受限列表会作用于**所有**访问检查，于是连 System32
// 都读不了（实测：cmd 能启动但 whoami/dir 全部失败）。
// DISABLE_MAX_PRIVILEGE 则去掉 SeLockMemory 等无关特权。
//
// 与 DSH 的 `createRestrictedToken(api, currentToken, logonSid, writeSids, known, mode)`
// 使用的 9 完全一致——这是读其实现后对齐的结果。
const createRestrictedTokenFlags = 0x1 | 0x8

// 能力 SID 的子授权值由工作区路径决定——**同一工作区永远得到同一个 SID**，
// 这样 ACE 可以跨进程/跨重启复用，不会每次运行都往 DACL 里堆新 ACE。
func capabilitySIDFor(workspace string) (*windows.SID, string, error) {
	h := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(workspace))))
	sub := binary.BigEndian.Uint32(h[:4])
	if sub == 0 {
		sub = 1 // S-1-4-0 理论上合法但易混淆，避开
	}
	var sid *windows.SID
	err := windows.AllocateAndInitializeSid(&sidNonUniqueAuthority, 1,
		sub, 0, 0, 0, 0, 0, 0, 0, &sid)
	if err != nil {
		return nil, "", fmt.Errorf("创建能力 SID 失败: %w", err)
	}
	return sid, sid.String(), nil
}

// aclGrantMask 授予能力 SID 的权限集合。
//
// 为什么包含读/执行：受限令牌的访问检查是**交集**——若能力 SID 没有读权限，
// shell 连系统 DLL 都读不了，直接什么都跑不起来（DSH 因此把 Everyone 放进
// 受限列表来保住「到处可读」）。这里再显式给能力 SID 读权限，
// 使工作区本身的访问不依赖 Everyone 的授予。
const aclGrantMask = windows.FILE_GENERIC_READ | windows.FILE_GENERIC_WRITE |
	windows.FILE_GENERIC_EXECUTE | windows.DELETE | windows.READ_CONTROL |
	windows.SYNCHRONIZE

// grantAclSid 在 path 的 DACL 上添加一条「允许 sid 访问」的 ACE（含继承）。
//
// 用 SetEntriesInAcl 而非手工拼 ACL：它会正确合并既有 ACE、处理顺序与
// 规范化，避免手搓 DACL 时常见的「ACE 顺序错误导致 deny 优先生效」这类问题。
func grantAclSid(path string, sid *windows.SID) error {
	ea := &windows.EXPLICIT_ACCESS{
		AccessPermissions: aclGrantMask,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
		Trustee: windows.TRUSTEE{
			TrusteeForm: windows.TRUSTEE_IS_SID,
			TrusteeType: windows.TRUSTEE_IS_UNKNOWN,
			TrusteeValue: windows.TrusteeValue(unsafe.Pointer(sid)),
		},
	}
	var newDacl *windows.ACL
	if err := setEntriesInAcl(1, ea, nil, &newDacl); err != nil {
		return err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(newDacl)))
	if err := windows.SetNamedSecurityInfo(
		path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION,
		nil, nil, newDacl, nil,
	); err != nil {
		return fmt.Errorf("写入 %s 的 ACL 失败: %w", path, err)
	}
	return nil
}

// revokeAclSid 移除 DACL 中授予 sid 的 ACE（诊断/修复用）。
//
// 实现思路：读出既有 DACL，逐条重建（跳过指向该 SID 的允许 ACE），
// 再整体写回。比「先移除再授予」安全——只在显式调用时执行。
func revokeAclSid(path string, sid *windows.SID) (removed bool, err error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, fmt.Errorf("读取 %s 的安全描述符失败: %w", path, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return false, nil // 无 DACL = 完全开放，没有可移除的 ACE
	}
	entries, mem, err := getExplicitEntriesFromAcl(dacl)
	if err != nil {
		return false, err
	}
	if mem != 0 {
		defer windows.LocalFree(mem)
	}
	var keep []*windows.EXPLICIT_ACCESS
	for _, e := range entries {
		if trusteeSid(e.Trustee) != nil && sid.Equals(trusteeSid(e.Trustee)) {
			removed = true
			continue
		}
		keep = append(keep, e)
	}
	if !removed {
		return false, nil
	}
	var newDacl *windows.ACL
	if len(keep) == 0 {
		// 全部移除 → 写回空 DACL（仍有访问控制，只是不再有显式授予）
		if err := setEntriesInAcl(0, nil, nil, &newDacl); err != nil {
			return false, err
		}
	} else {
		if err := setEntriesInAcl(uint32(len(keep)), keep[0], nil, &newDacl); err != nil {
			return false, err
		}
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(newDacl)))
	if err := windows.SetNamedSecurityInfo(
		path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION,
		nil, nil, newDacl, nil,
	); err != nil {
		return false, fmt.Errorf("写回 ACL 失败: %w", err)
	}
	return true, nil
}

// hasAclSid 判断 path 的 DACL 是否已授予 sid（诊断用）。
func hasAclSid(path string, sid *windows.SID) (bool, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return false, nil
	}
	entries, mem, err := getExplicitEntriesFromAcl(dacl)
	if err != nil {
		return false, err
	}
	if mem != 0 {
		defer windows.LocalFree(mem)
	}
	for _, e := range entries {
		if trusteeSid(e.Trustee) != nil && sid.Equals(trusteeSid(e.Trustee)) {
			return true, nil
		}
	}
	return false, nil
}

// aclSandbox 一个工作区的 ACL 沙箱上下文。
type aclSandbox struct {
	workspace  string
	capSID     *windows.SID
	capSIDStr  string
	tempDir    string
}

// newAclSandbox 为工作区准备 ACL 沙箱：造能力 SID 并授予工作区访问权。
//
// 失败即返回错误（不 fallback）——调用方必须把失败如实报给用户，
// 绝不能静默地以无约束方式跑。
func newAclSandbox(workspace string) (*aclSandbox, error) {
	workspace = filepath.Clean(workspace)
	if workspace == "" {
		return nil, fmt.Errorf("ACL 沙箱需要非空的工作区路径")
	}
	if info, err := os.Stat(workspace); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("工作区不存在或不是目录: %s", workspace)
	}
	sid, sidStr, err := capabilitySIDFor(workspace)
	if err != nil {
		return nil, err
	}
	// 私有临时目录：独立于系统 temp（不污染、不共享），用后删除。
	tmp, err := os.MkdirTemp("", "deepseek-acl-")
	if err != nil {
		windows.FreeSid(sid)
		return nil, fmt.Errorf("创建私有临时目录失败: %w", err)
	}
	for _, dir := range []string{workspace, tmp} {
		if err := grantAclSid(dir, sid); err != nil {
			windows.FreeSid(sid)
			os.RemoveAll(tmp)
			return nil, err
		}
	}
	return &aclSandbox{workspace: workspace, capSID: sid, capSIDStr: sidStr, tempDir: tmp}, nil
}

// Close 释放资源（SID + 私有临时目录）。工作区 ACE 刻意保留（复用缓存）。
func (s *aclSandbox) Close() {
	if s == nil {
		return
	}
	if s.tempDir != "" {
		os.RemoveAll(s.tempDir)
	}
	if s.capSID != nil {
		windows.FreeSid(s.capSID)
	}
}

// envWithSandboxTemp 把 TMP/TEMP 指向私有临时目录（工具写临时文件落到受控目录）。
func (s *aclSandbox) envWithSandboxTemp(env []string) []string {
	out := make([]string, 0, len(env)+2)
	for _, e := range env {
		if strings.HasPrefix(strings.ToUpper(e), "TMP=") || strings.HasPrefix(strings.ToUpper(e), "TEMP=") {
			continue
		}
		out = append(out, e)
	}
	out = append(out, "TMP="+s.tempDir, "TEMP="+s.tempDir)
	return out
}

// createRestrictedToken 造受限令牌：RestrictedSids = {Everyone, 登录 SID, 能力 SID}。
//
// 失败即返回错误——调用方**不得**退回无约束执行。
func (s *aclSandbox) createRestrictedToken() (windows.Token, error) {
	// 当前进程令牌
	var cur windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY, &cur); err != nil {
		return 0, fmt.Errorf("打开当前进程令牌失败: %w", err)
	}
	defer windows.CloseHandle(windows.Handle(cur))

	// Everyone（S-1-1-0）
	everyone, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		return 0, fmt.Errorf("创建 Everyone SID 失败: %w", err)
	}

	// 登录 SID：从令牌组里挑出带 SE_GROUP_LOGON_ID 的那一条。
	// 它的作用是让「同一登录会话」的身份仍然可辨（DSH 的 keep-alive group）。
	logonSID, err := logonSidFromToken(cur)
	if err != nil {
		return 0, fmt.Errorf("提取登录 SID 失败: %w", err)
	}

	restrict := []windows.SIDAndAttributes{
		{Sid: everyone, Attributes: 0},
		{Sid: logonSID, Attributes: 0},
		{Sid: s.capSID, Attributes: 0},
	}
	var restricted windows.Token
	ret, _, callErr := procCreateRestrictedToken.Call(
		uintptr(cur),
		uintptr(createRestrictedTokenFlags),
		uintptr(0), // DisableSidCount
		uintptr(0), // SidsToDisable
		uintptr(0), // DeletePrivilegeCount
		uintptr(0), // PrivilegesToDelete
		uintptr(len(restrict)),
		uintptr(unsafe.Pointer(&restrict[0])),
		uintptr(unsafe.Pointer(&restricted)),
	)
	if ret == 0 {
		return 0, fmt.Errorf("CreateRestrictedToken 失败: %w", callErr)
	}
	// CreateProcessAsUser 要求令牌句柄带 TOKEN_ASSIGN_PRIMARY 等权限，
	// 而 CreateRestrictedToken 返回的句柄权限不足（实测报 ERROR_ACCESS_DENIED）。
	// 用 DuplicateTokenEx 复制出 TOKEN_ALL_ACCESS 的主令牌——限制列表随复制保留。
	var final windows.Token
	if err := windows.DuplicateTokenEx(restricted, windows.TOKEN_ALL_ACCESS, nil,
		windows.SecurityImpersonation, windows.TokenPrimary, &final); err != nil {
		windows.CloseHandle(windows.Handle(restricted))
		return 0, fmt.Errorf("复制受限令牌失败: %w", err)
	}
	windows.CloseHandle(windows.Handle(restricted))
	return final, nil
}

// logonSidFromToken 从令牌中取出登录 SID（TokenGroups 里带 SE_GROUP_LOGON_ID 的组）。
func logonSidFromToken(tok windows.Token) (*windows.SID, error) {
	// 第一次调用只取所需长度
	var need uint32
	if err := windows.GetTokenInformation(tok, windows.TokenGroups, nil, 0, &need); err != nil &&
		err != windows.ERROR_INSUFFICIENT_BUFFER {
		return nil, err
	}
	if need == 0 {
		return nil, fmt.Errorf("令牌没有组信息")
	}
	buf := make([]byte, need)
	if err := windows.GetTokenInformation(tok, windows.TokenGroups, &buf[0], uint32(len(buf)), &need); err != nil {
		return nil, err
	}
	groups := (*windows.Tokengroups)(unsafe.Pointer(&buf[0]))
	for _, g := range groups.AllGroups() {
		if g.Attributes&windows.SE_GROUP_LOGON_ID != 0 {
			// 必须复制：buf 出了作用域就失效
			return g.Sid.Copy()
		}
	}
	return nil, fmt.Errorf("令牌中没有登录 SID")
}

// applyToCmd 把受限令牌与私有临时目录应用到一个 exec.Cmd。
func (s *aclSandbox) applyToCmd(cmd *exec.Cmd) error {
	tok, err := s.createRestrictedToken()
	if err != nil {
		return err
	}
	// 令牌所有权移交给 SysProcAttr：os/exec 会在 Start 后关闭它
	cmd.SysProcAttr = &syscall.SysProcAttr{Token: syscall.Token(tok)}
	if cmd.Env == nil {
		cmd.Env = s.envWithSandboxTemp(os.Environ())
	} else {
		cmd.Env = s.envWithSandboxTemp(cmd.Env)
	}
	return nil
}

// ── 全局开关（进程级配置，与 toolOutputLimits 同构）────────────────────────
// 之所以用全局而不是逐层传参：这是**进程级配置**（不是会话级状态），
// 与 SetToolOutputLimits 同一性质、同一处理方式——避免给
// runToolLoopObserved/executeToolBatch/runSingleTool 链上再加一个只为此服务的参数。
var aclSandboxEnabled = struct {
	mu sync.RWMutex
	on bool
}{}

// SetAclSandboxEnabled 更新 ACL 沙箱开关（设置加载/保存时调用）。
func SetAclSandboxEnabled(on bool) {
	aclSandboxEnabled.mu.Lock()
	aclSandboxEnabled.on = on
	aclSandboxEnabled.mu.Unlock()
}

// AclSandboxEnabled 返回当前开关状态。
func AclSandboxEnabled() bool {
	aclSandboxEnabled.mu.RLock()
	defer aclSandboxEnabled.mu.RUnlock()
	return aclSandboxEnabled.on
}

// applyAclSandboxToCmd 把 ACL 沙箱应用到 cmd（跨平台统一入口）。
//
// 返回一个清理函数（关闭令牌、删除私有临时目录），调用方须 defer。
// **失败即返回错误**——调用方不得退回无约束执行（degrade-not-block 的例外：
// 安全特性必须 fail closed，否则沙箱成了摆设）。
func applyAclSandboxToCmd(cmd *exec.Cmd, workDir string) (func(), error) {
	sb, err := newAclSandbox(workDir)
	if err != nil {
		return nil, err
	}
	if err := sb.applyToCmd(cmd); err != nil {
		sb.Close()
		return nil, err
	}
	return sb.Close, nil
}

// diagnoseAclSandboxReport 返回工作区 ACL 沙箱状态的**人读**报告（绑定给前端/技能）。
func diagnoseAclSandboxReport(workDir string) (string, error) {
	ok, sid, err := diagnoseAclSandbox(workDir)
	if err != nil {
		return "", err
	}
	if workDir == "" {
		return "工作区路径为空，无法诊断。", nil
	}
	if ok {
		return fmt.Sprintf("工作区 %s 的 ACL 沙箱授权正常（能力 SID %s）。", workDir, sid), nil
	}
	return fmt.Sprintf("工作区 %s 缺少能力 SID %s 的写授权——沙箱内将无法写入该目录。\n可执行修复：repairAclSandbox。", workDir, sid), nil
}

// repairAclSandboxReport 补齐授权并返回人读报告。
func repairAclSandboxReport(workDir string) (string, error) {
	fixed, sid, err := repairAclSandbox(workDir)
	if err != nil {
		return "", err
	}
	if !fixed {
		return fmt.Sprintf("工作区 %s 无需修复。", workDir), nil
	}
	return fmt.Sprintf("已为工作区 %s 补上能力 SID %s 的写授权。", workDir, sid), nil
}

// ─────────────── 绑定面（前端 / 诊断技能用）───────────────

// DiagnoseAclSandbox 报告工作区 ACL 沙箱状态（A4 绑定）。
func (c *ChatService) DiagnoseAclSandbox(workspacePath string) (string, error) {
	return diagnoseAclSandboxReport(workspacePath)
}

// RepairAclSandbox 补齐工作区的能力 SID 写授权（A4 绑定）。
func (c *ChatService) RepairAclSandbox(workspacePath string) (string, error) {
	return repairAclSandboxReport(workspacePath)
}

// diagnoseAclSandbox 报告工作区的 ACL 沙箱状态（绑定给前端/诊断技能用）。
func diagnoseAclSandbox(workspace string) (granted bool, sid string, err error) {
	workspace = filepath.Clean(workspace)
	if workspace == "" {
		return false, "", fmt.Errorf("工作区路径为空")
	}
	s, sidStr, err := capabilitySIDFor(workspace)
	if err != nil {
		return false, "", err
	}
	defer windows.FreeSid(s)
	ok, err := hasAclSid(workspace, s)
	if err != nil {
		return false, sidStr, err
	}
	return ok, sidStr, nil
}

// repairAclSandbox 补齐工作区的能力 SID 授权（诊断技能用）。
func repairAclSandbox(workspace string) (granted bool, sid string, err error) {
	workspace = filepath.Clean(workspace)
	if workspace == "" {
		return false, "", fmt.Errorf("工作区路径为空")
	}
	s, sidStr, err := capabilitySIDFor(workspace)
	if err != nil {
		return false, "", err
	}
	defer windows.FreeSid(s)
	if err := grantAclSid(workspace, s); err != nil {
		return false, sidStr, err
	}
	return true, sidStr, nil
}
