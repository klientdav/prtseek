package agent

import (
	"context"
	"encoding/json"
	"runtime"
	"strings"
	"testing"

	acperm "github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// The shell resolver must recognise PowerShell-shaped commands without
// misrouting ordinary POSIX pipelines there. Getting this wrong is how a run
// spends dozens of turns rewriting every command into the other syntax.
func TestLooksPowerShell(t *testing.T) {
	ps := []string{
		"Get-Process python",
		"Get-CimInstance Win32_Process | Where-Object { $_.Name -eq 'x' }",
		"Stop-Process -Id 123 -Force",
		"$env:PATH",
		"Get-ChildItem -Recurse -ErrorAction SilentlyContinue",
	}
	for _, c := range ps {
		if !looksPowerShell(c) {
			t.Errorf("%q should route to PowerShell", c)
		}
	}
	posix := []string{
		"cat a | grep b",
		"python - <<'PY'\nprint(1)\nPY",
		"for f in *.txt; do wc -l $f; done",
		"curl -s http://x 2>/dev/null | head",
		"echo $(date)",
	}
	for _, c := range posix {
		if looksPowerShell(c) {
			t.Errorf("%q must stay on POSIX", c)
		}
	}
}

// A real POSIX shell must be resolvable on this machine, and the tool must carry
// it rather than the SDK's PowerShell-backed Bash.
func TestShellPermissionsPreserveApproval(t *testing.T) {
	input := json.RawMessage(`{"command":"echo hello"}`)
	got := shellPermissions(context.Background(), input, acperm.Context{})
	if got.Behavior != acperm.Ask {
		t.Fatalf("ordinary shell command behavior = %q, want ask", got.Behavior)
	}
	got = shellPermissions(context.Background(), json.RawMessage(`{"command":"rm -rf /"}`), acperm.Context{})
	if got.Behavior != acperm.Deny {
		t.Fatalf("catastrophic command behavior = %q, want deny", got.Behavior)
	}
}

func TestRunShellBackgroundRequiresTaskManager(t *testing.T) {
	tool := shellTool()
	in, _ := json.Marshal(map[string]any{"command": "echo should-not-run", "run_in_background": true})
	res, err := tool.Call(context.Background(), in, &actool.ToolContext{WorkingDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(strings.ToLower(res.Flatten()), "任务管理器") {
		t.Fatalf("background without manager must fail clearly: %#v", res)
	}
}

func TestShellArgvExplicitUnavailableShell(t *testing.T) {
	if runtime.GOOS != "windows" {
		if shell, _ := shellArgv(shellKindCmd, "echo hi"); shell != "" {
			t.Fatalf("cmd on non-Windows resolved to %q", shell)
		}
	}
}

func TestHostDefaultToolsReplaceBash(t *testing.T) {
	tools := HostDefaultTools()
	var found bool
	for _, tl := range tools {
		if tl.Name() != "Bash" {
			continue
		}
		found = true
		var props = tl.InputSchema()["properties"].(map[string]any)
		if _, ok := props["shell"]; !ok {
			t.Error("Bash must expose the `shell` selector")
		}
	}
	if !found {
		t.Fatal("HostDefaultTools must still provide a Bash tool")
	}
	if resolveBash() == "" {
		t.Skip("no POSIX shell installed here; pickShell falls back to PowerShell")
	}
	if got := pickShell("", "echo hi"); got != shellKindBash {
		t.Errorf("plain command routed to %q, want bash", got)
	}
	if resolvePowerShell() != "" {
		if got := pickShell("", "Get-Process python"); got != shellKindPowerShell {
			t.Errorf("cmdlet routed to %q, want powershell", got)
		}
	}
	if got := pickShell("bash", "Get-Process python"); got != shellKindBash {
		t.Errorf("explicit shell must win, got %q", got)
	}
}
