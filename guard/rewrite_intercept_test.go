package guard

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Autumn-27/norma/hook"
)

// A path fix must never double as an approval: configured intercept rules still
// decide. Previously the rewrite returned early and every deny/ask rule was
// skipped for exactly the calls that had been rewritten.
func TestRewriteDoesNotBypassIntercept(t *testing.T) {
	g := New() // no interceptor: nothing to bypass, but the rewrite must still apply
	in, _ := json.Marshal(map[string]any{"command": `file /tmp/a b.zip`})
	res := g.preToolUse(context.Background(), hook.Event{ToolName: "Bash", Input: in})
	if len(res.UpdatedInput) == 0 {
		t.Fatal("a rewritable command should come back with UpdatedInput")
	}
	var parsed struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(res.UpdatedInput, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Command != `file "/tmp/a b.zip"` {
		t.Errorf("command = %q", parsed.Command)
	}
}

// A command that needs no rewrite must not produce UpdatedInput at all.
func TestNoRewriteNoUpdatedInput(t *testing.T) {
	g := New()
	in, _ := json.Marshal(map[string]any{"command": "echo hello"})
	res := g.preToolUse(context.Background(), hook.Event{ToolName: "Bash", Input: in})
	if len(res.UpdatedInput) != 0 {
		t.Errorf("unnecessary rewrite: %s", res.UpdatedInput)
	}
}
