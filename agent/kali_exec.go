package agent

// kali_exec: run Linux binaries and tools on the local Kali VM over SSH.
//
// Why it exists. This product runs on Windows; ELF challenges need a real Linux
// loader (page-aligned PT_LOAD, ifunc resolution, /proc/self), and every local
// route (WSL, docker, qemu) has been dead on this install. The host already has
// a key-auth Kali VM — the tool surfaces it as a first-class execution
// environment instead of leaving the model to rediscover it per session
// (conv-833 burned 50 minutes confirming the wall; conv-843 gave up in 18).
//
// Design: a thin SSH pass-through, not a feature surface. The model already
// knows how to drive a Linux shell; the tool only adds transport, a working
// directory that persists across calls, file upload, and the output cap that
// Bash already applies. authz note: this runs on the operator's own VM over
// their own key — same trust boundary as Bash, no new authority.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Autumn-27/artex/intercept"
	actool "github.com/Autumn-27/norma/tool"
)

const (
	kaliHost       = "192.168.88.132"
	kaliUser       = "root"
	kaliKeyDefault = "~/.ssh/id_ed25519"
	kaliTimeout    = 5 * time.Minute
	kaliMaxOut     = 12000
)

func expandHome(p string) string {
	if strings.HasPrefix(p, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			return home + p[1:]
		}
	}
	return p
}

func kaliKey() string {
	if k := os.Getenv("PRTSEEK_KALI_KEY"); k != "" {
		return expandHome(k)
	}
	return expandHome(kaliKeyDefault)
}

// kaliSSH runs one command on the VM and returns combined output.
func kaliSSH(ctx context.Context, command string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, kaliTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "ssh",
		"-i", kaliKey(),
		"-o", "ConnectTimeout=8",
		"-o", "StrictHostKeyChecking=accept-new",
		kaliUser+"@"+kaliHost,
		command)
	out, err := cmd.CombinedOutput()
	if runCtx.Err() != nil && err == nil {
		return string(out), fmt.Errorf("SSH 执行超时（%s）", kaliTimeout)
	}
	if err != nil && len(strings.TrimSpace(string(out))) == 0 {
		return "", fmt.Errorf("SSH 连接失败（检查 Kali VM 是否开机）: %w", err)
	}
	return string(out), nil
}

const kaliExecDesc = `在本地 Kali Linux 虚拟机(192.168.88.132)上执行 shell 命令——本机没有 Linux 执行环境（WSL/docker 不可用），所有 Linux ELF 运行、gdb/objdump/strace 动态分析、Linux-only 工具都在这台 VM 上做。

命令在 VM 的 /tmp/work 下执行（目录跨调用持久，相当于你的 Linux 工作目录）。
先用 upload=true 把 Windows 的文件传上去，再执行；文本结果直接看返回，产物用 download=true 拉回。

反调试提示：很多 CTF 二进制检测 ptrace，gdb 里跑会走反调试分支——先正常跑通，再调试。
命令超时 5 分钟；长任务加 nohup ... & 后用后续调用轮询。`

func kaliExec() actool.CoreTool {
	return writeTool("kali_exec", kaliExecDesc,
		obj(map[string]any{
			"command": str("要在 Kali VM 上执行的完整 shell 命令（VM 的 bash 里原样执行）"),
			"upload": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "可选：先把这批 Windows 绝对路径的文件 scp 到 VM 的 /tmp/work/，再执行 command",
			},
			"download": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "可选：执行后把这批 VM 上 /tmp/work/ 下的文件拉回 Windows 会话工作目录的 kali-out/ 下，返回里给出 Windows 路径",
			},
		}, "command"),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			var in struct {
				Command  string   `json:"command"`
				Upload   []string `json:"upload"`
				Download []string `json:"download"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return actool.Errorf("无效参数: " + err.Error()), nil
			}
			command := strings.TrimSpace(in.Command)
			if command == "" && len(in.Upload) == 0 && len(in.Download) == 0 {
				return actool.Errorf("command 必填（或至少给 upload/download）"), nil
			}

			var b strings.Builder
			key := kaliKey()

			// Upload: scp each Windows path into the VM work dir.
			for _, src := range in.Upload {
				src = strings.TrimSpace(src)
				if src == "" {
					continue
				}
				if _, err := os.Stat(src); err != nil {
					fmt.Fprintf(&b, "[upload 失败] %s: %v\n", src, err)
					continue
				}
				runCtx, cancel := context.WithTimeout(ctx, kaliTimeout)
				scp := exec.CommandContext(runCtx, "scp", "-i", key,
					"-o", "ConnectTimeout=8", "-o", "StrictHostKeyChecking=accept-new",
					src, kaliUser+"@"+kaliHost+":/tmp/work/")
				out, err := scp.CombinedOutput()
				cancel()
				if err != nil {
					// First call in a fresh VM: /tmp/work may not exist.
					_ = exec.Command("ssh", "-i", key, "-o", "ConnectTimeout=8",
						kaliUser+"@"+kaliHost, "mkdir -p /tmp/work").Run()
					runCtx2, cancel2 := context.WithTimeout(ctx, kaliTimeout)
					scp2 := exec.CommandContext(runCtx2, "scp", "-i", key,
						"-o", "ConnectTimeout=8", "-o", "StrictHostKeyChecking=accept-new",
						src, kaliUser+"@"+kaliHost+":/tmp/work/")
					out, err = scp2.CombinedOutput()
					cancel2()
				}
				if err != nil {
					fmt.Fprintf(&b, "[upload 失败] %s: %v %s\n", src, err, strings.TrimSpace(string(out)))
				} else {
					fmt.Fprintf(&b, "[upload] %s → /tmp/work/%s\n", src, baseNameRune(src))
				}
			}

			// Run the command: cd into the work dir, then the user command.
			if command != "" {
				out, err := kaliSSH(ctx, "mkdir -p /tmp/work && cd /tmp/work && "+command+" 2>&1")
				if err != nil && out == "" {
					return actool.Errorf(err.Error()), nil
				}
				fmt.Fprintf(&b, "\n%s\n", capOutRune(out, kaliMaxOut))
			}

			// Download: scp VM files back into the session work dir.
			if len(in.Download) > 0 {
				workDir := intercept.WorkingDirectoryFromContext(ctx)
				if workDir == "" {
					fmt.Fprintf(&b, "[download 跳过] 当前运行没有工作目录\n")
				} else {
					dest := workDir + string(os.PathSeparator) + "kali-out"
					_ = os.MkdirAll(dest, 0o755)
					for _, f := range in.Download {
						f = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(f), "/tmp/work/"))
						if f == "" {
							continue
						}
						runCtx, cancel := context.WithTimeout(ctx, kaliTimeout)
						scp := exec.CommandContext(runCtx, "scp", "-i", key,
							"-o", "ConnectTimeout=8", "-o", "StrictHostKeyChecking=accept-new",
							kaliUser+"@"+kaliHost+":/tmp/work/"+f, dest+string(os.PathSeparator))
						out, err := scp.CombinedOutput()
						cancel()
						if err != nil {
							fmt.Fprintf(&b, "[download 失败] %s: %v %s\n", f, err, strings.TrimSpace(string(out)))
						} else {
							fmt.Fprintf(&b, "[download] /tmp/work/%s → %s\n", f, dest+string(os.PathSeparator)+f)
						}
					}
				}
			}

			return actool.Text(strings.TrimSpace(b.String())), nil
		})
}

func baseNameRune(p string) string {
	i := strings.LastIndexAny(p, `/\`)
	if i >= 0 {
		return p[i+1:]
	}
	return p
}

func capOutRune(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit]) + "\n…（输出超限截断；写文件后分次读，或用 grep/tail 缩小范围）"
}

// tNewKaliExec is the chat-session wrapper; kali_exec has no per-task ToolSet
// method because it does not touch task stores — see run_python.go for the
// same pattern.
func tNewKaliExec() actool.CoreTool { return kaliExec() }
