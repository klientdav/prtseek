package agent

// shell tool: the agent's command runner (架构层：让工具名和它实际执行的东西一致).
//
// THE BUG THIS REPLACES. norma's built-in `Bash` tool is named "Bash" and
// described as "executes a shell command", but on Windows `shellCmd()` returns
//
//	powershell -NoProfile -NonInteractive -Command <cmd>
//
// So the model reads "Bash", writes POSIX, and PowerShell parses it. Measured on
// this build's own activity log: 15 calls died with "Missing file specification
// after redirection operator" (heredoc), 15 with "The '<' operator is reserved
// for future use" (`<<`), plus array-index and quoting failures. Each one cost a
// model turn, and the model's recovery was to rewrite everything in PowerShell
// syntax — which then broke on the *next* call that used a pipe or `$(...)`.
// A benchmark run spent dozens of its 39 turns on this loop and never reached
// the challenge.
//
// THE FIX. Run POSIX commands through a real POSIX shell. Git for Windows ships
// one at <git>\bin\bash.exe and it is already installed on this machine, with
// sed/grep/awk/xxd/base64/file available. Fall back to PowerShell only when no
// bash exists at all, and say so in the error text instead of failing silently.
//
// PowerShell is still reachable — it is the right tool for WMI/CIM queries,
// registry, services and Windows process control — through an explicit `shell`
// argument. When the model omits it, a conservative detector routes obvious
// PowerShell cmdlets there instead of letting bash fail on them.
//
// Background execution keeps the SDK task manager (so TaskOutput/TaskStop and
// completion notifications keep working): on Windows the background command is
// wrapped as `& '<bash>' '<script>'`, which PowerShell -Command executes
// verbatim. The command is written to a script file so heredocs, quotes and
// multi-line bodies need no re-escaping.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	acperm "github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

const (
	defaultShellTimeout = 120 * time.Second
	maxShellTimeout     = 600 * time.Second
	// shellOutputCapBytes bounds what one command can put in memory before it is
	// spilled/truncated. Without it a stray `cat` on a heap dump OOMs the server,
	// not just the run.
	shellOutputCapBytes = 4 << 20
)

// Shell names accepted by the tool's `shell` argument.
const (
	shellKindAuto       = ""
	shellKindBash       = "bash"
	shellKindPowerShell = "powershell"
	shellKindCmd        = "cmd"
)

// bashCandidatePaths are checked in order when PRTSEEK_SHELL is unset. Git for
// Windows is the common case; the msys/cygwin spellings cover hand-installed
// copies.
var bashCandidatePaths = []string{
	`C:\Program Files\Git\bin\bash.exe`,
	`C:\Program Files\Git\usr\bin\bash.exe`,
	`C:\Program Files (x86)\Git\bin\bash.exe`,
	`C:\Program Files\Git\usr\bin\bash.exe`,
}

// shellPathOverride lets builds/tests pin the shell. Set PRTSEEK_SHELL to force
// one (a path, or "powershell"/"cmd"/"bash").
var shellPathOverride = strings.TrimSpace(os.Getenv("PRTSEEK_SHELL"))

// resolveBash returns a usable POSIX shell path, or "" when none exists.
func resolveBash() string {
	if p := shellPathOverride; p != "" && shellOverrideKind(p) == shellKindBash {
		if fileExists(p) {
			return p
		}
		if found, err := exec.LookPath(p); err == nil {
			return found
		}
		return ""
	}
	if runtime.GOOS != "windows" {
		for _, c := range []string{"/bin/bash", "/usr/bin/bash", "/bin/sh"} {
			if fileExists(c) {
				return c
			}
		}
		if p, err := exec.LookPath("bash"); err == nil {
			return p
		}
		return ""
	}
	for _, c := range bashCandidatePaths {
		if fileExists(c) {
			return c
		}
	}
	// PATH may contain Git even when it is installed elsewhere.
	if p, err := exec.LookPath("bash.exe"); err == nil {
		return p
	}
	if p, err := exec.LookPath("bash"); err == nil {
		return p
	}
	return ""
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// resolvePowerShell returns the Windows PowerShell host, or "" off Windows.
func resolvePowerShell() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	if p := shellPathOverride; p != "" && shellOverrideKind(p) == shellKindPowerShell {
		if fileExists(p) {
			return p
		}
		if found, err := exec.LookPath(p); err == nil {
			return found
		}
		return ""
	}
	for _, c := range []string{
		`C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`,
		`C:\Program Files\PowerShell\7\pwsh.exe`,
	} {
		if fileExists(c) {
			return c
		}
	}
	if p, err := exec.LookPath("powershell.exe"); err == nil {
		return p
	}
	return ""
}

// psSyntaxRe is a conservative PowerShell-cmdlet detector. It fires only on
// tokens that are unambiguous PowerShell: a mistyped bash command that happens to
// contain "Get-" is far rarer than the measured failure of running a cmdlet
// through bash.
var psSyntaxRe = regexp.MustCompile(`(?i)(^|[;|&(\s])(Get|Set|New|Remove|Start|Stop|Restart|Test|Join|Split|Resolve|Invoke|Measure|Select|Where|ForEach|Sort|Group|ConvertTo|ConvertFrom|Write|Out|Import|Export|Copy|Move|Rename|Clear)-[A-Za-z]`)

// nonPSMarkers are constructs that only make sense to a POSIX shell (or that
// PowerShell 5 cannot parse). Their presence outranks the cmdlet detector.
var nonPSMarkers = []string{"<<", "$(", "${", "| grep", "| head", "| tail", "| awk", "| sed", "| wc ", "2>&1", "2>/dev/null", "2> /dev/null"}

// looksPowerShell reports whether a command should be handed to PowerShell when
// the caller did not name a shell.
func looksPowerShell(cmd string) bool {
	for _, m := range nonPSMarkers {
		if strings.Contains(cmd, m) {
			return false
		}
	}
	if strings.Contains(cmd, "$env:") || strings.Contains(cmd, "$null") || strings.Contains(cmd, "-ErrorAction") {
		return true
	}
	return psSyntaxRe.MatchString(cmd)
}

// pickShell resolves the interpreter for one call. explicit wins; otherwise the
// command's own syntax decides. Returns "" only when nothing at all is available.
func shellOverrideKind(path string) string {
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(path), ".exe"))
	switch base {
	case "powershell", "pwsh", "ps":
		return shellKindPowerShell
	case "cmd":
		return shellKindCmd
	default:
		return shellKindBash
	}
}

func pickShell(explicit, cmd string) string {
	switch strings.ToLower(strings.TrimSpace(explicit)) {
	case shellKindPowerShell, "pwsh", "ps":
		return shellKindPowerShell
	case shellKindCmd:
		return shellKindCmd
	case shellKindBash, "sh":
		return shellKindBash
	case "":
		if shellPathOverride != "" {
			return shellOverrideKind(shellPathOverride)
		}
	default:
		return ""
	}
	if looksPowerShell(cmd) && resolvePowerShell() != "" {
		return shellKindPowerShell
	}
	if resolveBash() != "" {
		return shellKindBash
	}
	if resolvePowerShell() != "" {
		return shellKindPowerShell
	}
	return shellKindCmd
}

// shellEnv is the extra environment every child gets. The two Python variables
// matter as much as the shell choice: Windows Python defaults stdout to the
// console code page (GBK here), so any script printing a decoded UTF-8 byte
// raised `UnicodeEncodeError: 'gbk' codec can't encode character` — 43 times in
// this build's log, each one a wasted turn on a challenge that was working.
func shellEnv() []string {
	return []string{
		"PYTHONIOENCODING=utf-8",
		"PYTHONUTF8=1",
		"PYTHONLEGACYWINDOWSSTDIO=0",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
	}
}

// capBuffer keeps at most max bytes while still counting everything written.
type capBuffer struct {
	buf       bytes.Buffer
	max       int
	total     int
	truncated bool
}

func (c *capBuffer) Write(p []byte) (int, error) {
	c.total += len(p)
	if c.buf.Len() < c.max {
		room := c.max - c.buf.Len()
		if len(p) <= room {
			c.buf.Write(p)
		} else {
			c.buf.Write(p[:room])
			c.truncated = true
		}
	} else if len(p) > 0 {
		c.truncated = true
	}
	return len(p), nil
}

func (c *capBuffer) String() string {
	s := c.buf.String()
	if c.truncated {
		s += fmt.Sprintf("\n\n[输出过大：共 %d 字节，只保留前 %d 字节。需要完整内容请重定向到文件再分段读]", c.total, c.max)
	}
	return s
}

// shellTool is the host's replacement for actool.NewBash.
func shellTool() actool.CoreTool {
	props := map[string]any{
		"command":    map[string]any{"type": "string", "description": "要执行的命令。默认按 POSIX shell 语法解释（可写 heredoc、管道、$(命令替换)、&& 串联、多行脚本）。"},
		"timeout_ms": map[string]any{"type": "integer", "description": "超时毫秒数（默认 120000，最大 600000）。"},
		"shell":      map[string]any{"type": "string", "enum": []any{"bash", "powershell", "cmd"}, "description": "用哪个解释器。默认自动：普通命令走 bash；检测到 PowerShell cmdlet（Get-*/Select-Object/$env: 等）自动走 powershell。查注册表/服务/进程/WMI 时显式写 powershell。"},
	}
	desc := "执行 shell 命令并返回合并后的 stdout+stderr。Linux 语义的 POSIX shell（Windows 上为 Git Bash）：heredoc、管道、$(...)、通配都可用。"
	prompt := "命令在 POSIX shell 中执行，不受单条命令限制：用 && 或 ; 串联、用管道、用 heredoc 传多行脚本。" +
		"超出简单一行的逻辑（循环、解析、JSON、HTTP、计算）优先写成脚本（Python/Node/shell）再执行，不要硬塞进一行。" +
		"需要 Windows 专有能力（注册表、服务、WMI、进程）时把 shell 参数写成 powershell。避免需要交互输入的命令。"
	if !actool.BackgroundTasksDisabled() {
		props["run_in_background"] = map[string]any{
			"type":        "boolean",
			"description": "后台运行并立刻返回；之后用 TaskOutput 或 Read 取输出，完成时会收到通知。需要会话任务管理器；前台命令超时会终止进程树。",
		}
		desc += " 设 run_in_background=true 可立即返回，稍后读输出。"
	}
	return actool.Build(actool.Spec{
		Name:        "Bash",
		Description: desc,
		Prompt:      prompt,
		Schema: map[string]any{
			"type":       "object",
			"properties": props,
			"required":   []any{"command"},
		},
		Permissions: shellPermissions,
		Run:         runShell,
	})
}

// shellPermissions keeps the SDK's irreversibly-destructive floor. This is a
// safety net, not a sandbox: the DB intercept rules and the guard gates are the
// real policy layer.
var shellCatastrophic = []*regexp.Regexp{
	regexp.MustCompile(`\brm\s+(-[a-zA-Z]*\s+)*-[a-zA-Z]*[rf][a-zA-Z]*\s+(-[a-zA-Z]+\s+)*/(\s|$)`),
	regexp.MustCompile(`:\s*\(\s*\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;`),
	regexp.MustCompile(`\bmkfs\.\w+\s+/dev/`),
	regexp.MustCompile(`\bdd\b[^\n]*\bof=/dev/(sd|nvme|hd)`),
	regexp.MustCompile(`(?i)\bformat\s+[a-z]:`), // format C:
	regexp.MustCompile(`(?i)\bRemove-Item\b[^\n]*-Recurse[^\n]*-Force[^\n]*\b[A-Za-z]:\\?\s*$`),
}

func shellPermissions(_ context.Context, input json.RawMessage, _ acperm.Context) acperm.Decision {
	var in struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(input, &in)
	for _, re := range shellCatastrophic {
		if re.MatchString(in.Command) {
			return acperm.Denied("denied: command appears irreversibly destructive and is blocked by the safety floor")
		}
	}
	return acperm.AskUser("run shell command: " + in.Command)
}

func runShell(ctx context.Context, input json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	var in struct {
		Command         string `json:"command"`
		TimeoutMS       int    `json:"timeout_ms"`
		RunInBackground bool   `json:"run_in_background"`
		Shell           string `json:"shell"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return actool.Errorf("参数不是合法 JSON：" + err.Error()), nil
	}
	if strings.TrimSpace(in.Command) == "" {
		return actool.Errorf("command 不能为空"), nil
	}
	timeout := defaultShellTimeout
	if in.TimeoutMS > 0 {
		timeout = time.Duration(in.TimeoutMS) * time.Millisecond
		if timeout > maxShellTimeout {
			timeout = maxShellTimeout
		}
	}
	kind := pickShell(in.Shell, in.Command)
	if kind == "" {
		return actool.Errorf("不支持的 shell：" + in.Shell), nil
	}
	if shell, _ := shellArgv(kind, in.Command); shell == "" {
		return actool.Errorf("指定的 shell 不可用：" + shellLabel(kind) + "；请安装解释器或检查 PRTSEEK_SHELL"), nil
	}
	if in.RunInBackground {
		if actool.BackgroundTasksDisabled() || tc == nil || tc.Tasks == nil {
			return actool.Errorf("后台任务管理器不可用或后台任务已禁用；请移除 run_in_background 后以前台运行"), nil
		}
		return runShellBackground(tc, in.Command, kind, timeout)
	}
	return runShellSync(ctx, tc, in.Command, kind, timeout)
}

// shellArgv returns the process + args for one command.
func shellArgv(kind, command string) (string, []string) {
	switch kind {
	case shellKindPowerShell:
		ps := resolvePowerShell()
		return ps, []string{"-NoProfile", "-NonInteractive", "-Command", command}
	case shellKindCmd:
		if runtime.GOOS != "windows" {
			return "", nil
		}
		path := "cmd.exe"
		if shellPathOverride != "" && shellOverrideKind(shellPathOverride) == shellKindCmd {
			path = shellPathOverride
		}
		return path, []string{"/d", "/c", command}
	default:
		return resolveBash(), []string{"-c", command}
	}
}

func shellLabel(kind string) string {
	switch kind {
	case shellKindPowerShell:
		return "powershell"
	case shellKindCmd:
		return "cmd"
	default:
		return "bash"
	}
}

func runShellSync(ctx context.Context, tc *actool.ToolContext, command, kind string, timeout time.Duration) (actool.Result, error) {
	shell, args := shellArgv(kind, command)
	if shell == "" {
		return actool.Errorf("这台机器上没有可用的 shell（bash / powershell 都没找到）；请提示用户安装 Git for Windows 或在设置里指定 PRTSEEK_SHELL"), nil
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, shell, args...)
	setShellProcessGroup(cmd)
	cmd.Cancel = func() error { return killShellProcessTree(cmd.Process) }
	// Descendants must not keep inherited output pipes open indefinitely.
	cmd.WaitDelay = 2 * time.Second
	if tc != nil {
		cmd.Dir = tc.WorkingDir
		cmd.Env = append(os.Environ(), append(shellEnv(), tc.Env...)...)
	} else {
		cmd.Env = append(os.Environ(), shellEnv()...)
	}
	out := &capBuffer{max: shellOutputCapBytes}
	cmd.Stdout = out
	cmd.Stderr = out
	start := time.Now()
	err := cmd.Run()
	body := out.String()
	if tc != nil {
		body = actool.Capture(tc, body)
	}
	switch {
	case cctx.Err() == context.DeadlineExceeded:
		return actool.Errorf(body + fmt.Sprintf("\n\n[%s 命令超时（%s）：要么加大 timeout_ms（最大 600000），要么用 run_in_background=true 放到后台]", shellLabel(kind), timeout)), nil
	case cctx.Err() != nil:
		// The run itself was cancelled (user stop / budget). Surface it as the
		// engine's cancellation, not as a command failure.
		return actool.Errorf(body + "\n\n[运行已被取消]"), nil
	case err != nil:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if strings.TrimSpace(body) == "" {
				body = "(no output)"
			}
			return actool.Errorf(fmt.Sprintf("%s\n\n[exit code %d · %s · %s]", body, ee.ExitCode(), shellLabel(kind), roundDur(time.Since(start)))), nil
		}
		return actool.Errorf(body + "\n\n[failed to run: " + err.Error() + "]"), nil
	}
	if strings.TrimSpace(body) == "" {
		body = "(command produced no output)"
	}
	return actool.Text(body), nil
}

// runShellBackground hands the command to the SDK task manager so TaskOutput,
// TaskStop and completion notifications keep working. The command goes through a
// script file: the manager invokes the platform shell (PowerShell on Windows), so
// the only thing we need to survive that layer is a single path.
func runShellBackground(tc *actool.ToolContext, command, kind string, timeout time.Duration) (actool.Result, error) {
	scriptPath, cleanup, err := writeShellScript(command, kind, tc)
	if err != nil {
		return actool.Errorf("写临时脚本失败：" + err.Error()), nil
	}
	spawn := backgroundInvocation(scriptPath, kind)
	spec := actool.SpawnSpec{
		Command:     spawn,
		Kind:        actool.KindBash,
		WorkingDir:  tc.WorkingDir,
		Description: shortCommand(command),
		Env:         append(shellEnv(), tc.Env...),
	}
	t, spawnErr := tc.Tasks.Spawn(spec)
	if spawnErr != nil {
		cleanup()
		return actool.Errorf("后台启动失败：" + spawnErr.Error()), nil
	}
	// The script must outlive this call; remove it only when the task is gone.
	// Manager has no completion callback, so leave it in place next to the task
	// output and let the temp-dir GC handle it.
	tc.Tasks.Background(t.ID)
	return actool.Text(fmt.Sprintf(
		"已在后台运行（%s）作为 %s。输出文件：%s\n用 TaskOutput{task_id:%q} 或 Read 读输出；完成时会收到通知。\n脚本：%s",
		shellLabel(kind), t.ID, t.OutputPath, t.ID, scriptPath)), nil
}

// backgroundInvocation builds a command string for the platform shell that runs
// the script file with the right interpreter.
//
// On Windows the manager wraps this in `powershell -Command`, so the call is
// PowerShell's call operator with single-quoted paths (PowerShell does not expand
// $ or backticks inside single quotes, and our script path has no quotes).
// Elsewhere the manager wraps it in `bash -c`, where the same shape is valid.
func backgroundInvocation(scriptPath, kind string) string {
	if runtime.GOOS != "windows" {
		quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
		return quote(resolveBash()) + " " + quote(scriptPath)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	var invocation string
	switch kind {
	case shellKindPowerShell:
		invocation = "& " + quote(resolvePowerShell()) + " -NoProfile -NonInteractive -ExecutionPolicy Bypass -File " + quote(scriptPath)
	case shellKindCmd:
		path, _ := shellArgv(kind, "")
		invocation = "& " + quote(path) + " /d /c " + quote("\""+scriptPath+"\"")
	default:
		invocation = "& " + quote(resolveBash()) + " " + quote(scriptPath)
	}
	// PowerShell otherwise exits zero after a failed native command.
	return invocation + "; exit $LASTEXITCODE"
}

// writeShellScript persists the command so no escaping is needed anywhere in the
// spawn chain. Returns the path and a cleanup func.
func writeShellScript(command, kind string, tc *actool.ToolContext) (string, func(), error) {
	dir := ""
	if tc != nil && tc.OutputDir != "" {
		dir = tc.OutputDir
	}
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "prtseek-shell")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", func() {}, err
	}
	ext := ".sh"
	if kind == shellKindPowerShell {
		ext = ".ps1"
	} else if kind == shellKindCmd {
		ext = ".cmd"
	}
	name := "bg-" + strconv.FormatInt(time.Now().UnixNano(), 36) + ext
	path := filepath.Join(dir, name)
	body := command
	if ext == ".sh" {
		// `set -o pipefail` is not POSIX; keep the script plain so a failing pipe
		// still reports the last command's status like an interactive shell.
		body = "#!/usr/bin/env bash\n" + command + "\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		return "", func() {}, err
	}
	return path, func() { _ = os.Remove(path) }, nil
}

// shortCommand trims a command to a compact single-line label.
func shortCommand(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 60 {
		return s[:57] + "..."
	}
	return s
}

// HostDefaultTools is the host's default tool set: the SDK's built-ins with our
// shell tool in place of the one that silently ran PowerShell.
func HostDefaultTools() []actool.CoreTool {
	out := make([]actool.CoreTool, 0, 10)
	for _, t := range actool.DefaultTools() {
		if t.Name() == "Bash" {
			out = append(out, shellTool())
			continue
		}
		out = append(out, t)
	}
	return out
}
