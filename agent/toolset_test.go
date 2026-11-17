package agent

import (
	"strings"
	"testing"
)

// Regression test for the bug that made the vision model unreachable: the CTF
// tools must be appended AFTER AugmentTools' DB filter, so they survive even
// though their tools-table rows are bound to "worker" only.
func TestCTFSessionToolsPresentForEverySolverRole(t *testing.T) {
	for _, key := range []string{"triage", "command", "solver", "writeup"} {
		names := map[string]bool{}
		for _, tool := range CTFSessionTools(key) {
			names[tool.Name()] = true
		}
		// analyze_media requires a wired vision model; when wired it must appear.
		if visionEnabled() && !names["analyze_media"] {
			t.Errorf("%s: analyze_media missing from session tools", key)
		}
		for _, want := range []string{"hypothesis_ledger"} {
			if !names[want] {
				t.Errorf("%s: %s missing from session tools", key, want)
			}
		}
		if key != "triage" && !names["verify_flag"] {
			t.Errorf("%s: verify_flag missing (only triage is exempt)", key)
		}
		if key == "triage" && names["verify_flag"] {
			t.Errorf("triage should not carry verify_flag")
		}
	}
}

// Every CTF role must be able to see the shared board in both directions.
func TestCTFSessionToolsHaveSharedBoard(t *testing.T) {
	for _, key := range []string{"triage", "command", "solver", "writeup"} {
		names := map[string]bool{}
		for _, tool := range CTFSessionTools(key) {
			names[tool.Name()] = true
		}
		for _, want := range []string{"share_evidence", "read_shared_evidence"} {
			if !names[want] {
				t.Errorf("%s: %s missing", key, want)
			}
		}
	}
}

// Non-CTF roles get an empty list: the board and the flag verifier are
// CTF-specific and must not leak into the generic assistant.
func TestCTFSessionToolsEmptyForNonCTFRole(t *testing.T) {
	if got := CTFSessionTools("personal"); len(got) != 0 {
		t.Errorf("non-CTF role got %d session tools", len(got))
	}
}

// The prompt must not send the agent hunting for public writeups, and must
// carry the observe-not-conclude rule.
func TestCTFPromptsForbidWriteupHunting(t *testing.T) {
	for _, text := range []string{CTFTriagePrompt, CTFWorkerPrompt, CTFEvidencePriority} {
		if !strings.Contains(text, "题解") {
			t.Error("a CTF prompt is missing the no-public-writeup rule")
		}
	}
	if !strings.Contains(CTFPlannerPrompt, "观察") || !strings.Contains(CTFPlannerPrompt, "结论") {
		t.Error("command prompt must state the observe-not-conclude dispatch rule")
	}
}
