package agent

// run_python: write a script, run it, return its output — one call instead of
// three (Write → Bash → Read result).
//
// Why this is worth a dedicated tool in CTF: the majority of crypto/reverse/misc
// work is "compute something and look at the answer". Doing that through the
// generic file+shell tools costs three model turns and leaves the script source
// and the full command line in the context even though only the printed result
// matters. Here the script lives on disk (so it can be re-run and edited) and only
// stdout/stderr comes back.
//
// Safety posture: this runs arbitrary Python the model wrote. That is the same
// capability Bash already grants, so the tool adds no authority — but it does
// bound the damage surface: a dedicated working subdirectory, a wall-clock
// timeout, an output cap, and no shell interpolation of the code.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Autumn-27/artex/intercept"
	actool "github.com/Autumn-27/norma/tool"
)

const (
	runPythonTimeout  = 120 * time.Second
	runPythonMaxOut   = 12000 // chars of combined stdout+stderr returned
	pythonScriptsDir  = "scripts"
	runPythonMaxBytes = 512 << 10 // script size cap
)

const runPythonDesc = `写一个 Python 脚本并立刻执行，返回 stdout/stderr——省掉 Write + Bash + 看结果三次往返。

适用：Crypto 解方程、Reverse 还原算法、Misc 编码转换、爆破、模拟 VM 字节码。
不适用：需要交互式 stdin（改用 shell_open）、长时间训练（改用 run_in_background 的 Bash）。

脚本会保存到工作目录的 scripts/ 下，同名会覆盖（所以你可以改完再跑）。
返回内容限制在约 12000 字符；更大的输出请自己写文件再分段读。

注意：装了哪些库可以用 import 试；缺库时用 Bash pip install 装（走代理）。`

func runPython() actool.CoreTool {
	return writeTool("run_python", runPythonDesc,
		obj(map[string]any{
			"code": str("完整的 Python 源码（会原样写入 .py 文件执行）"),
			"name": str("脚本文件名（不含扩展名），默认 solve。再次运行时覆盖同名脚本。"),
			"args": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "传给脚本的命令行参数（sys.argv[1:]）",
			},
		}, "code"),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			var in struct {
				Code string   `json:"code"`
				Name string   `json:"name"`
				Args []string `json:"args"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return actool.Errorf("无效参数: " + err.Error()), nil
			}
			if strings.TrimSpace(in.Code) == "" {
				return actool.Errorf("code 不能为空"), nil
			}
			if len(in.Code) > runPythonMaxBytes {
				return actool.Errorf("脚本过长（上限 " + itoaRune(runPythonMaxBytes>>10) + " KB）"), nil
			}
			workDir := intercept.WorkingDirectoryFromContext(ctx)
			if workDir == "" {
				return actool.Errorf("当前运行没有工作目录，无法运行脚本"), nil
			}
			py, err := findPython()
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			dir := filepath.Join(workDir, pythonScriptsDir)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return actool.Errorf("建脚本目录失败: " + err.Error()), nil
			}
			script := filepath.Join(dir, scriptFileName(in.Name))
			if err := os.WriteFile(script, []byte(in.Code), 0o644); err != nil {
				return actool.Errorf("写脚本失败: " + err.Error()), nil
			}

			runCtx, cancel := context.WithTimeout(ctx, runPythonTimeout)
			defer cancel()
			cmdArgs := append([]string{script}, in.Args...)
			cmd := exec.CommandContext(runCtx, py, cmdArgs...)
			cmd.Dir = workDir // so the script sees the session's files with plain relative paths
			cmd.Env = append(os.Environ(), "PYTHONIOENCODING=utf-8", "PYTHONUTF8=1")

			var buf strings.Builder
			cmd.Stdout = &capWriter{buf: &buf, limit: runPythonMaxOut}
			cmd.Stderr = &capWriter{buf: &buf, limit: runPythonMaxOut}
			runErr := cmd.Run()

			timedOut := runCtx.Err() == context.DeadlineExceeded
			out := buf.String()
			truncated := len(out) >= runPythonMaxOut
			if truncated {
				out = out[:runPythonMaxOut]
			}

			res := map[string]any{
				"script":    script,
				"exit_code": exitCode(runErr),
				"output":    out,
			}
			switch {
			case timedOut:
				res["note"] = fmt.Sprintf("超时（%s）已终止。把计算量关小，或改成后台任务。", runPythonTimeout)
			case runErr != nil:
				res["note"] = "脚本以非零状态退出，看 output 里的 traceback。脚本已保存，改完再调一次即可。"
			}
			if truncated {
				res["truncated"] = true
				res["note"] = "输出被截断到 12000 字符。请让脚本只打印结论，或写入文件后分段读。"
			}
			return jsonResult(res)
		})
}

// scriptFileName sanitises the requested script name and forces a .py suffix.
func scriptFileName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "solve"
	}
	// Path traversal / odd characters: keep word chars and dashes only.
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	n := strings.Trim(b.String(), "_")
	if n == "" {
		n = "solve"
	}
	if r := []rune(n); len(r) > 60 {
		n = string(r[:60])
	}
	return n + ".py"
}

// findPython locates an interpreter. Order: an explicit override, then the
// platform's usual names.
func findPython() (string, error) {
	if p := strings.TrimSpace(os.Getenv("prtseek_PYTHON")); p != "" {
		return p, nil
	}
	names := []string{"python3", "python"}
	if runtime.GOOS == "windows" {
		names = []string{"python", "py", "python3"}
	}
	for _, n := range names {
		if p, err := exec.LookPath(n); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("找不到 Python 解释器：请安装 python3，或设置环境变量 prtseek_PYTHON 指向解释器路径")
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return -1
}

// capWriter collects output up to a limit and silently discards the rest, so a
// runaway print loop cannot exhaust memory before the timeout fires.
type capWriter struct {
	buf   *strings.Builder
	limit int
}

func (w *capWriter) Write(p []byte) (int, error) {
	if w.buf.Len() >= w.limit {
		return len(p), nil // pretend success so the child keeps running
	}
	room := w.limit - w.buf.Len()
	if len(p) > room {
		w.buf.Write(p[:room])
		return len(p), nil
	}
	w.buf.Write(p)
	return len(p), nil
}

func tNewRunPython() actool.CoreTool { return runPython() }
