//go:build windows

package main

// Authenticode 签名校验（Windows）。
//
// 用 WinVerifyTrustEx（wintrust.dll）校验 PE 文件的 Authenticode 签名：
//   - 签名有效 → (true, "Authenticode 签名有效")
//   - 未签名   → (false, "产物未做 Authenticode 签名")
//   - 签名无效 → (false, "Authenticode 签名无效：<原因>")
//
// 语义边界：**未签名不算「下载失败」**——清单签名 + SHA-256 已经保证了完整性，
// Authenticode 是额外一层（证明「代码签名证书持有者」的身份）。
// 因此本函数返回 (valid, note) 而非 error，由调用方决定如何呈现。
//
// 关键细节：
//   - `UIChoice = WTD_UI_NONE`：绝不能弹窗——后台校验弹窗会挂起等待用户点击；
//   - `RevocationChecks = WTD_REVOKE_NONE`：离线环境不做证书吊销网络回查；
//   - 校验完必须 `StateAction = WTD_STATEACTION_CLOSE` 释放 wintrust 内部资源
//     （否则句柄泄漏）。

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// verifyAuthenticode 校验 PE 文件的 Authenticode 签名。
func verifyAuthenticode(path string) (bool, string) {
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, fmt.Sprintf("路径非法: %v", err)
	}
	trustFile := windows.WinTrustFileInfo{
		Size:     uint32(unsafe.Sizeof(windows.WinTrustFileInfo{})),
		FilePath: pathPtr,
	}
	data := windows.WinTrustData{
		Size:                            uint32(unsafe.Sizeof(windows.WinTrustData{})),
		UIChoice:                        windows.WTD_UI_NONE,
		RevocationChecks:                windows.WTD_REVOKE_NONE,
		UnionChoice:                     windows.WTD_CHOICE_FILE,
		FileOrCatalogOrBlobOrSgnrOrCert: unsafe.Pointer(&trustFile),
		StateAction:                     windows.WTD_STATEACTION_VERIFY,
	}
	verifyErr := windows.WinVerifyTrustEx(windows.InvalidHWND, &windows.WINTRUST_ACTION_GENERIC_VERIFY_V2, &data)
	// 无论成功与否都要 CLOSE，释放 wintrust 的内部资源。
	data.StateAction = windows.WTD_STATEACTION_CLOSE
	_ = windows.WinVerifyTrustEx(windows.InvalidHWND, &windows.WINTRUST_ACTION_GENERIC_VERIFY_V2, &data)

	if verifyErr == nil {
		return true, "Authenticode 签名有效"
	}
	// TRUST_E_NOSIGNATURE (0x800B0100)：文件没有签名。
	// TRUST_E_SUBJECT_FORM_UNKNOWN (0x800B0003)：签名格式无法识别（含未签名）。
	if code, ok := verifyErr.(windows.Errno); ok {
		switch uint32(code) {
		case 0x800B0100:
			return false, "产物未做 Authenticode 签名"
		case 0x800B0003:
			return false, "产物未做 Authenticode 签名"
		}
	}
	return false, fmt.Sprintf("Authenticode 签名无效: %v", verifyErr)
}
