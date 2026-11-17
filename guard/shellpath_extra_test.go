package guard

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Autumn-27/norma/hook"
)

// An explicit PowerShell/cmd call must never be rewritten with POSIX quoting.
func TestShellPathSkipsNonPOSHShell(t *testing.T) {
	for _, shell := range []string{"powershell", "cmd"} {
		in, _ := json.Marshal(map[string]any{
			"command": `Get-ChildItem C:\Program Files\a b\`,
			"shell":   shell,
		})
		if _, ok := g0().shellPathPreCheck(context.Background(), hook.Event{ToolName: "Bash"}, in); ok {
			t.Errorf("shell=%s must not be rewritten as POSIX", shell)
		}
	}
}

// The rewrite must preserve every other field of the original input.
func TestShellPathPreservesFields(t *testing.T) {
	in, _ := json.Marshal(map[string]any{
		"command":           `file /tmp/a b.zip`,
		"shell":             "bash",
		"timeout_ms":        45000,
		"run_in_background": true,
	})
	out, ok := g0().shellPathPreCheck(context.Background(), hook.Event{ToolName: "Bash"}, in)
	if !ok {
		t.Fatal("expected rewrite")
	}
	var parsed struct {
		Command         string `json:"command"`
		Shell           string `json:"shell"`
		TimeoutMS       int    `json:"timeout_ms"`
		RunInBackground bool   `json:"run_in_background"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Command != `file "/tmp/a b.zip"` || parsed.Shell != "bash" || parsed.TimeoutMS != 45000 || !parsed.RunInBackground {
		t.Fatalf("fields lost: %+v", parsed)
	}
}

func g0() *Guard { return New() }
