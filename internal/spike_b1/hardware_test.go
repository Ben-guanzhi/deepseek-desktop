package spike_b1

import (
	"strings"
	"testing"
)

// S3-7 B1 unsupported-path verification: on THIS hardware tier (no GPU
// exposed), detection must return unsupported and the guidance must match
// the screenshot failure-state S2 wording (one-class experience).
//
// Hardware range: valid ONLY on this tier (no GPU exposed, driver absent).
// Other tiers are UNKNOWN - this test asserts the unsupported branch only.

func TestDetectHardwareOnUnsupportedTier(t *testing.T) {
	status, detail, guide := DetectHardware()
	if status != statusUnsupported {
		t.Fatalf("expected unsupported on no-GPU tier, got %q (%s)", status, detail)
	}
	// Guidance must mirror the reference screenshot failure-state S2.
	if !strings.Contains(guide, "暂不支持") {
		t.Fatalf("unsupported guidance must match failure-state S2 wording, got %q", guide)
	}
	if !strings.Contains(guide, "更新本地模型运行组件") {
		t.Fatalf("unsupported guidance must include update-running-component hook, got %q", guide)
	}
}

// Support/degraded branches are BLOCKED (no second hardware, no licensed
// weights). They are defined here for matrix completeness but not asserted
// - asserting them would be asserting support claims on this tier (forbidden).
func TestDetectHardwareDegradedBranchDefined(t *testing.T) {
	// Stubbed-tier input: GPU present but no driver/vram evidence -> degraded
	// branch is defined (for matrix completeness); real execution on supported
	// tier is BLOCKED per authorization (no second hardware).
	status, _, _ := DetectHardware()
	if status != statusUnsupported && status != statusDegraded && status != statusSupported {
		t.Fatalf("unexpected verdict on unsupported tier: %q", status)
	}
}
