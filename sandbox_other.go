//go:build !windows

package main

// 非 Windows 平台的 ACL 沙箱占位（A4）。
//
// ACL 沙箱是 Windows 专属能力（依赖 CreateRestrictedToken / DACL ACE）。
// 其它平台保留**同名同义**的 API 面，行为统一为「不可用」——
// 调用方（execShellCommon）在启用时收到明确错误，绝不静默降级成无约束执行。

import "os/exec"

// aclSandboxPlaceholder 占位类型：保证跨平台代码可编译。
type aclSandboxPlaceholder struct{}

// SetAclSandboxEnabled 非 Windows 上也保留同名 API（恒为不可用）。
func SetAclSandboxEnabled(bool) {}

// AclSandboxEnabled 非 Windows 恒为 false。
func AclSandboxEnabled() bool { return false }

// applyAclSandboxToCmd 在非 Windows 上始终报错（fail closed，不无约束执行）。
func applyAclSandboxToCmd(cmd *exec.Cmd, workDir string) (func(), error) {
	return nil, &UnsupportedError{Feature: "acl_sandbox", Reason: "ACL 沙箱仅 Windows 可用（当前平台不支持）"}
}

// diagnoseAclSandboxReport 非 Windows 返回不可用。
func diagnoseAclSandboxReport(workDir string) (string, error) {
	return "", &UnsupportedError{Feature: "acl_sandbox", Reason: "ACL 沙箱仅 Windows 可用（当前平台不支持）"}
}

// repairAclSandboxReport 非 Windows 返回不可用。
func repairAclSandboxReport(workDir string) (string, error) {
	return "", &UnsupportedError{Feature: "acl_sandbox", Reason: "ACL 沙箱仅 Windows 可用（当前平台不支持）"}
}
