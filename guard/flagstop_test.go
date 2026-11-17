package guard

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/transcript"
)

func verifiedOut(flag string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"verified": true, "flag": flag})
	return b
}

func TestFlagStopBlocksAfterVerified(t *testing.T) {
	f := newFlagStop()
	ctx := transcript.WithSessionID(context.Background(), "s1")
	f.record(transcript.SessionIDFrom(ctx), "verify_flag", verifiedOut("CTF2{abc}"), false)

	block, msg := f.preCheck("s1", "Bash")
	if !block {
		t.Fatal("any exploration tool must be blocked once solved")
	}
	if !strings.Contains(msg, "CTF2{abc}") || !strings.Contains(msg, "最终答复") {
		t.Errorf("message must state the flag and the way out:\n%s", msg)
	}
}

func TestFlagStopAllowsReportingTools(t *testing.T) {
	f := newFlagStop()
	ctx := transcript.WithSessionID(context.Background(), "s2")
	f.record(transcript.SessionIDFrom(ctx), "verify_flag", verifiedOut("flag{x}"), false)
	for _, tool := range []string{"verify_flag", "Write", "share_evidence", "delegate_agent"} {
		if block, _ := f.preCheck("s2", tool); block {
			t.Errorf("%s must remain allowed after solving", tool)
		}
	}
}

// A child's verified flag handed back through delegate_agent must stop the parent.
// This is the exact failure: the child solved it and the parent kept working.
func TestFlagStopLearnsFromDelegation(t *testing.T) {
	f := newFlagStop()
	ctx := transcript.WithSessionID(context.Background(), "parent")
	payload, _ := json.Marshal(map[string]any{
		"conversation_id": 47, "state": "completed",
		"flag": "CTF2{child}", "flag_verified": true,
	})
	f.record(transcript.SessionIDFrom(ctx), "delegate_agent", payload, false)
	block, msg := f.preCheck("parent", "Bash")
	if !block {
		t.Fatal("parent must stop after a child returns a verified flag")
	}
	if !strings.Contains(msg, "CTF2{child}") {
		t.Errorf("message must carry the child's flag:\n%s", msg)
	}
}

// Same for the parallel variant, whose flags are nested one level deeper.
func TestFlagStopLearnsFromParallelDelegation(t *testing.T) {
	f := newFlagStop()
	payload, _ := json.Marshal(map[string]any{
		"results": []any{
			map[string]any{"agent_key": "solver", "result": map[string]any{"state": "failed"}},
			map[string]any{"agent_key": "solver", "result": map[string]any{"flag": "flag{p}", "flag_verified": true}},
		},
	})
	f.record("par", "delegate_agents", payload, false)
	if block, _ := f.preCheck("par", "Bash"); !block {
		t.Fatal("parallel delegation with a verified flag must stop the parent")
	}
}

// An UNVERIFIED flag coming back must not stop the parent — it still has to check.
func TestFlagStopIgnoresUnverifiedDelegationFlag(t *testing.T) {
	f := newFlagStop()
	payload, _ := json.Marshal(map[string]any{"flag": "flag{maybe}", "flag_verified": false})
	f.record("p2", "delegate_agent", payload, false)
	if block, _ := f.preCheck("p2", "Bash"); block {
		t.Fatal("an unverified candidate must not stop the parent")
	}
}

func TestFlagStopIgnoresFailedVerify(t *testing.T) {
	f := newFlagStop()
	bad, _ := json.Marshal(map[string]any{"verified": false, "flag": "flag{nope}"})
	f.record("s3", "verify_flag", bad, false)
	if block, _ := f.preCheck("s3", "Bash"); block {
		t.Fatal("a failed verification must not stop the session")
	}
}

func TestFlagStopSessionsIsolated(t *testing.T) {
	f := newFlagStop()
	f.record("A", "verify_flag", verifiedOut("flag{a}"), false)
	if block, _ := f.preCheck("B", "Bash"); block {
		t.Fatal("session B must not inherit session A's solved state")
	}
}

// End-to-end through the guard: verify_flag then a Bash call is blocked.
func TestGuardBlocksAfterVerifiedFlag(t *testing.T) {
	g := New()
	ctx := transcript.WithSessionID(context.Background(), "e2e")
	in, _ := json.Marshal(map[string]any{"command": "ls"})
	blocked, _, _ := g.Hooks().PreToolUse(ctx, "verify_flag", in)
	if blocked {
		t.Fatal("verify_flag itself must not be blocked")
	}
	g.Hooks().PostToolUse(ctx, "verify_flag", in, verifiedOut("flag{e2e}"), false)
	blocked, msg, _ := g.Hooks().PreToolUse(ctx, "Bash", in)
	if !blocked {
		t.Fatal("Bash must be blocked after a verified flag")
	}
	if !strings.Contains(msg, "flag{e2e}") {
		t.Errorf("block message must carry the flag: %s", msg)
	}
}
