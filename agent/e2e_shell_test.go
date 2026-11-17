package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	actool "github.com/Autumn-27/norma/tool"
)

// End-to-end: the tool the model actually calls must run POSIX syntax on this
// machine — heredoc, pipes, UTF-8 output — not PowerShell.
func TestShellToolRunsPosix(t *testing.T) {
	if resolveBash() == "" {
		t.Skip("no POSIX shell installed")
	}
	dir := t.TempDir()
	tc := &actool.ToolContext{WorkingDir: dir, MaxOutputChars: 4000}
	tool := shellTool()

	// A python script printing CJK — the exact shape that used to die with
	// "UnicodeEncodeError: 'gbk' codec can't encode character".
	script := "print('中文输出 OK')\n"
	if err := os.WriteFile(filepath.Join(dir, "s.py"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, cmd string
		want      string
	}{
		{"heredoc", "python - <<'PY'\nprint('heredoc works')\nPY", "heredoc works"},
		{"pipe", "cat s.py | head -1", "中文输出 OK"},
		{"run-script", "python s.py", "中文输出 OK"},
		{"chained", "echo a && echo b", "b"},
	}
	for _, c := range cases {
		in, _ := json.Marshal(map[string]any{"command": c.cmd})
		res, err := tool.Call(context.Background(), in, tc)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if res.IsError {
			t.Errorf("%s failed: %s", c.name, res.Flatten())
			continue
		}
		if !strings.Contains(res.Flatten(), c.want) {
			t.Errorf("%s output %q missing %q", c.name, res.Flatten(), c.want)
		}
	}
}

func TestShellToolBackgroundManager(t *testing.T) {
	if resolveBash() == "" {
		t.Skip("no POSIX shell installed")
	}
	t.Setenv("AGENT_CORE_DISABLE_BACKGROUND_TASKS", "")
	manager, err := actool.NewManager("prtseek-shell-test-" + filepath.Base(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Cleanup()
	root := t.TempDir()
	dir := filepath.Join(root, "space's 测试")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tc := &actool.ToolContext{WorkingDir: dir, OutputDir: dir, Tasks: manager, Env: []string{"PRTSEEK_SHELL_TEST=env-ok"}}
	for _, tt := range []struct {
		kind string
		cmd  string
	}{
		{shellKindBash, "printf '中文:%s\\n' \"$PRTSEEK_SHELL_TEST\"; exit 7"},
		{shellKindPowerShell, "Write-Output ('中文:' + $env:PRTSEEK_SHELL_TEST); exit 7"},
		{shellKindCmd, "@echo %PRTSEEK_SHELL_TEST%\r\n@exit /b 7"},
	} {
		if runtime.GOOS != "windows" && tt.kind != shellKindBash {
			continue
		}
		in, _ := json.Marshal(map[string]any{"command": tt.cmd, "shell": tt.kind, "run_in_background": true})
		res, err := shellTool().Call(context.Background(), in, tc)
		if err != nil || res.IsError {
			t.Fatalf("%s launch: %v %s", tt.kind, err, res.Flatten())
		}
		all := manager.List()
		info, ok := manager.Wait(context.Background(), all[len(all)-1].ID, 10*time.Second)
		if !ok {
			t.Fatalf("%s did not finish", tt.kind)
		}
		out, _ := manager.Output(info.ID, 0)
		if info.ExitCode != 7 || info.Status != actool.TaskFailed || !strings.Contains(out, "env-ok") || (tt.kind != shellKindCmd && !strings.Contains(out, "中文")) {
			t.Fatalf("%s status=%s exit=%d output=%q", tt.kind, info.Status, info.ExitCode, out)
		}
	}
}

func TestShellToolTimeoutKillsDescendant(t *testing.T) {
	if resolveBash() == "" {
		t.Skip("no POSIX shell installed")
	}
	dir := t.TempDir()
	in, _ := json.Marshal(map[string]any{
		"command": "python -c \"import time,pathlib; time.sleep(2); pathlib.Path('leaked').write_text('bad')\" & wait",
		"shell":   "bash", "timeout_ms": 500,
	})
	start := time.Now()
	res, err := shellTool().Call(context.Background(), in, &actool.ToolContext{WorkingDir: dir})
	if err != nil || !res.IsError || !strings.Contains(res.Flatten(), "超时") {
		t.Fatalf("expected timeout, got %v %s", err, res.Flatten())
	}
	if time.Since(start) > 4*time.Second {
		t.Fatal("timeout did not return promptly")
	}
	time.Sleep(2500 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "leaked")); !os.IsNotExist(err) {
		t.Fatalf("descendant survived timeout: %v", err)
	}
}

// A PowerShell cmdlet must be routed automatically, not handed to bash.
func TestShellToolAutoRoutesPowerShell(t *testing.T) {
	if resolvePowerShell() == "" {
		t.Skip("no powershell here")
	}
	tool := shellTool()
	in, _ := json.Marshal(map[string]any{"command": "Get-CimInstance Win32_OperatingSystem | Select-Object -ExpandProperty Caption"})
	res, err := tool.Call(context.Background(), in, &actool.ToolContext{WorkingDir: t.TempDir(), MaxOutputChars: 4000})
	if err != nil || res.IsError {
		t.Fatalf("err=%v body=%s", err, res.Flatten())
	}
	if !strings.Contains(strings.ToLower(res.Flatten()), "windows") {
		t.Errorf("unexpected output: %q", res.Flatten())
	}
}
