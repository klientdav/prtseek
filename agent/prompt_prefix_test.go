package agent

import (
	"strings"
	"testing"
)

// TestCrossRoleCommonPrefix pins the property the prompt ordering exists for:
// triage, command, solver and writeup must share a long byte prefix, because
// prefix caching stops at the first differing byte. Switching roles is routine
// (every challenge goes triage → command → solver), so a short common prefix
// throws away the whole system prompt on each switch.
//
// The floor is deliberately well below the current shared block: this asserts
// that the shared section is still hoisted, not that its wording never changes.
func TestCrossRoleCommonPrefix(t *testing.T) {
	roles := []string{"triage", "command", "solver", "writeup"}
	texts := make([]string, len(roles))
	for i, role := range roles {
		texts[i] = chatSystem(role, "/data", "/data/sessions/conv-1")
	}

	common := texts[0]
	for _, other := range texts[1:] {
		n := 0
		for n < len(common) && n < len(other) && common[n] == other[n] {
			n++
		}
		common = common[:n]
	}

	// The shared evidence block and CTFEvidencePriority are ~2k characters of
	// shared text; anything under this means they were moved back behind the
	// role-specific body.
	const minCommon = 1500
	if len(common) < minCommon {
		t.Fatalf("cross-role common prefix is %d bytes, want >= %d.\nShared text ends at: %q",
			len(common), minCommon, common[max(0, len(common)-60):])
	}
	if !strings.HasPrefix(common, "CTF 注意力优先级") {
		t.Fatalf("shared prefix does not start with the common block: %q", common[:40])
	}
}

// A custom agent (personal, auto, …) has no role method, so it must not receive
// the CTF blocks at all.
func TestNonCTFRoleHasNoEvidenceBlocks(t *testing.T) {
	got := chatSystem("personal", "/data", "/data/sessions/conv-1")
	if strings.Contains(got, "CTF 注意力优先级") || strings.Contains(got, "共享信息板") {
		t.Fatal("non-CTF role received CTF prompt blocks")
	}
}
