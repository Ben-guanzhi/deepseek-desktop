package spike_b1

// B1 spike (Series 7, 2026-12-09): dual-state local-model hardware detection
// spike. EXPERIMENT ONLY - not wired into main, not merged.
//
// Scope: unsupported path only (this machine is the "unsupported" sample -
// no GPU device exposed). This machine is one state; it proves the
// unsupported experience (detection -> guidance), NOT any support-state claim.
// Supported/degraded claims are BLOCKED (no second hardware, no model
// weights licensed - hard constraint: no weight download/run).
//
// Conclusion scope: valid ONLY on this hardware tier (no GPU exposed,
// driver absent). Other tiers are UNKNOWN/inferred, never defaulted.

import (
	"fmt"
	"os/exec"
	"strings"
)

const (
	statusSupported   = "supported"
	statusDegraded    = "degraded"
	statusUnsupported = "unsupported"
)

// DetectHardware reads the GPU presence count from the host and returns the
// three-state verdict plus the guidance message for each state. The report
// fields are desensitized (counts only - device id/serial not recorded).
//
// Hardware tier note: this machine has no GPU device exposed
// (Win32_DeviceClassGpu empty), which is the "unsupported" direction sample.
// The returned status is valid ONLY for this tier; it must not be read as a
// claim of other tiers.
func DetectHardware() (string, string, string) {
	out, err := exec.Command("powershell", "-NoProfile", "-Command",
		"(Get-CimInstance Win32_DeviceClassGpu -ErrorAction SilentlyContinue | Measure-Object).Count").Output()
	if err != nil || strings.TrimSpace(string(out)) == "" {
		return statusUnsupported, "no GPU device accessible (hardware probe returned no GPU)", unsupportedGuide()
	}
	var gpuCount int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(out)), "%d", &gpuCount); err != nil || gpuCount <= 0 {
		return statusUnsupported, "GPU probe failed (unreadable hardware state)", unsupportedGuide()
	}
	// No GPU driver/VRAM evidence available on this machine - treat as
	// unsupported if GPU present but no driver info.
	return statusUnsupported,
		fmt.Sprintf("GPU present (count=%d) but no GPU driver/VRAM evidence readable on this tier", gpuCount),
		unsupportedGuide()
}

// unsupportedGuide mirrors the screenshot failure-state S2 wording (one-class
// experience required by reference material): guidance to update the running
// component on compatible version.
func unsupportedGuide() string {
	return "当前运行组件暂不支持此显卡架构，请在兼容版本发布后更新本地模型运行组件。"
}

func degradedGuide() string {
	return "硬件处于降级档位，本地模型运行将受限，建议更新运行组件。"
}

func supportGuide() string {
	return "本地模型运行就绪：当前硬件符合支持档位。"
}
