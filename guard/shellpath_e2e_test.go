package guard

import (
	"context"
	"encoding/json"
	"testing"
)

// End-to-end through the registry: the command must come back rewritten before
// the tool runs. This is the exact path production takes.
func TestPreToolUseRewritesUnsafePath(t *testing.T) {
	g := New()
	input, _ := json.Marshal(map[string]any{
		"command": `file J:\ai\work\uploads\logd_315a (1).zip`,
	})
	blocked, msg, updated := g.Hooks().PreToolUse(context.Background(), "Bash", input)
	if blocked {
		t.Fatalf("must not block: %s", msg)
	}
	if len(updated) == 0 {
		t.Fatal("expected an UpdatedInput carrying the quoted path")
	}
	var got struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(updated, &got); err != nil {
		t.Fatal(err)
	}
	if got.Command != `file "J:\ai\work\uploads\logd_315a (1).zip"` {
		t.Errorf("command = %q", got.Command)
	}
}

// A safe command must pass through with NO rewrite, so the audit log and the
// model's own text stay identical.
func TestPreToolUseLeavesSafeCommandUntouched(t *testing.T) {
	g := New()
	input, _ := json.Marshal(map[string]any{"command": `strings ./p.bin | head -50`})
	blocked, _, updated := g.Hooks().PreToolUse(context.Background(), "Bash", input)
	if blocked {
		t.Fatal("safe command must not be blocked")
	}
	if len(updated) != 0 {
		t.Errorf("safe command was rewritten: %s", updated)
	}
}

// The rewrite must not disturb a block decision made by the same pass: if the
// stall watch or intercept rules block, that wins.
func TestPreToolUseBlockWinsOverRewrite(t *testing.T) {
	g := New()
	g.SetWatchEnabled(true)
	input, _ := json.Marshal(map[string]any{"command": `cat /tmp/a b.txt`})
	ctx := context.Background()
	for i := 0; i < 6; i++ {
		g.Hooks().PreToolUse(ctx, "Bash", input)
		res, _ := json.Marshal(map[string]any{"stdout": "same"})
		g.Hooks().PostToolUse(ctx, "Bash", input, res, false)
	}
	blocked, _, _ := g.Hooks().PreToolUse(ctx, "Bash", input)
	if !blocked {
		t.Error("the stall watch must still be able to block a rewritten command")
	}
}
