package agent

import (
	"strings"
	"testing"
)

func TestCTFRoleMethodsStayDistinct(t *testing.T) {
	for _, tc := range []struct{ key, marker string }{
		{"triage", "材料清点"},
		{"command", "停止条件"},
		{"solver", "Crypto"},
		{"writeup", "EXP"},
	} {
		prompt := chatSystem(tc.key, t.TempDir(), t.TempDir())
		if !strings.Contains(prompt, CTFEvidencePriority) || !strings.Contains(prompt, tc.marker) {
			t.Errorf("%s missing CTF method", tc.key)
		}
	}
	prompt := chatSystem("solver", t.TempDir(), t.TempDir())
	if !strings.Contains(prompt, "关键线索的跨层换向规则") || !strings.Contains(prompt, "改变观察层或证据类型") {
		t.Fatal("solver method missing the general cross-layer pivot rule")
	}
	if ctfRoleMethod("ctf_verifier") != "" {
		t.Fatal("retired verifier regained a method card")
	}
}
