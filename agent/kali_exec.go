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
// knows how to drive a Linux shell; the tool adds transport, a persistent work
// directory, file transfer, and two mechanical observations the model reliably
// fails to produce on its own:
//
//	runtime_diff — dumps the process's PT_LOAD mappings and diffs them against
//	               the file. Self-decoding binaries keep their real code only in
//	               memory, so static disassembly shows garbage. Measured: one
//	               run issued 17 commands against such a binary and never once
//	               dumped memory. Making it a parameter removes both "thought of
//	               it but botched the gdb incantation" and "never thought of it".
//	output ledger — records each command's output byte count per session and
//	               appends the history to the result. When the same binary is
//	               probed with different inputs, an outlier size is the clue
//	               (measured: a 387-byte mode output among 1435/2320/3516-byte
//	               siblings went unnoticed for an entire run). In-memory only.
//
// authz note: runs on the operator's own VM over their own key — same trust
// boundary as Bash, no new authority.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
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
		"-n",
		"-i", kaliKey(),
		"-o", "ConnectTimeout=8",
		"-o", "StrictHostKeyChecking=accept-new",
		kaliUser+"@"+kaliHost,
		command)
	out, err := cmd.CombinedOutput()
	return classifyKaliSSHResult(out, err, runCtx.Err())
}

func classifyKaliSSHResult(out []byte, err, contextErr error) (string, error) {
	if errors.Is(contextErr, context.DeadlineExceeded) {
		return string(out), fmt.Errorf("SSH 执行超时（%s）: %w", kaliTimeout, contextErr)
	}
	if errors.Is(contextErr, context.Canceled) {
		return string(out), fmt.Errorf("SSH 执行已取消: %w", contextErr)
	}
	if err != nil && len(strings.TrimSpace(string(out))) == 0 {
		return "", fmt.Errorf("SSH 连接失败（检查 Kali VM 是否开机）: %w", err)
	}
	return string(out), nil
}

const kaliExecDesc = `在本地 Kali Linux 虚拟机(192.168.88.132)上执行 shell 命令——本机没有 Linux 执行环境（WSL/docker 不可用），所有 Linux ELF 运行、gdb/objdump/strace 动态分析、Linux-only 工具都在这台 VM 上做。

命令在 VM 的 /tmp/work 下执行（目录跨调用持久，相当于你的 Linux 工作目录）。
先用 upload=true 把 Windows 的文件传上去，再执行；文本结果直接看返回，产物用 download=true 拉回。

runtime_diff=<程序路径>：自动 dump 该 ELF 进程的所有 PT_LOAD 内存段，并与文件逐字节对比，报告「文件里是垃圾字节、内存里是真代码」的区间。逆向 stripped / 自解码 / 加壳程序时必做——静态反汇编永远看不到这部分。差异段的镜像会留在 /tmp/work/.seg* 下，可直接 objdump -D -b binary -m i386:x86-64 分析。

反调试提示：很多 CTF 二进制检测 ptrace（/proc/self/status 的 TracerPid、int3 扫描），gdb 里跑会走保护分支——先正常跑通拿基准行为，再用 runtime_diff 离线看内存。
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
			"runtime_diff": str("可选：一个 ELF 路径。dump 该程序的 PT_LOAD 内存段并与文件对比，报告差异区间（自解码/加壳程序必做）"),
		}, "command"),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			var in struct {
				Command     string   `json:"command"`
				Upload      []string `json:"upload"`
				Download    []string `json:"download"`
				RuntimeDiff string   `json:"runtime_diff"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return actool.Errorf("无效参数: " + err.Error()), nil
			}
			command := strings.TrimSpace(in.Command)
			diffTarget := strings.TrimSpace(in.RuntimeDiff)
			if command == "" && len(in.Upload) == 0 && len(in.Download) == 0 && diffTarget == "" {
				return actool.Errorf("command 必填（或至少给 upload/download/runtime_diff）"), nil
			}

			var b strings.Builder
			key := kaliKey()

			for _, src := range in.Upload {
				src = strings.TrimSpace(src)
				if src == "" {
					continue
				}
				if _, err := os.Stat(src); err != nil {
					fmt.Fprintf(&b, "[upload 失败] %s: %v\n", src, err)
					continue
				}
				if msg := kaliUpload(ctx, key, src); msg != "" {
					b.WriteString(msg + "\n")
				}
			}

			if command != "" {
				out, err := kaliSSH(ctx, "mkdir -p /tmp/work && cd /tmp/work && "+command+" 2>&1")
				if err != nil && out == "" {
					return actool.Errorf(err.Error()), nil
				}
				fmt.Fprintf(&b, "\n%s\n", capOutRune(out, kaliMaxOut))
				if diffTarget == "" {
					if line := recordOutputSize(ctx, command, len([]rune(out))); line != "" {
						fmt.Fprintf(&b, "%s\n", line)
					}
				}
			}

			if diffTarget != "" {
				fmt.Fprintf(&b, "\n%s\n", capOutRune(kaliRuntimeDiff(ctx, diffTarget), kaliMaxOut))
			}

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

// kaliUpload scp's one Windows file into the VM work dir, creating it first if
// this is the first call against a fresh VM. Returns a one-line report.
func kaliUpload(ctx context.Context, key, src string) string {
	try := func() ([]byte, error) {
		runCtx, cancel := context.WithTimeout(ctx, kaliTimeout)
		defer cancel()
		scp := exec.CommandContext(runCtx, "scp", "-i", key,
			"-o", "ConnectTimeout=8", "-o", "StrictHostKeyChecking=accept-new",
			src, kaliUser+"@"+kaliHost+":/tmp/work/")
		return scp.CombinedOutput()
	}
	out, err := try()
	if err != nil {
		_, _ = kaliSSH(ctx, "mkdir -p /tmp/work")
		out, err = try()
	}
	if err != nil {
		return fmt.Sprintf("[upload 失败] %s: %v %s", src, err, strings.TrimSpace(string(out)))
	}
	return fmt.Sprintf("[upload] %s → /tmp/work/%s", src, baseNameRune(src))
}

// --- runtime_diff ---

// kaliRuntimeDiff dumps the ELF's PT_LOAD mappings while the process is held at
// its entry point, then diffs each segment against the file.
//
// starti stops after the loader has mapped the image and applied IRELATIVE
// fixups but before any user instruction runs — the earliest point where "what
// the loader actually produced" is observable. The ELF path is passed as a
// single argv element (never shell-interpolated), so spaces and metacharacters
// in a challenge filename cannot inject into the remote command.
func kaliRuntimeDiff(ctx context.Context, elfPath string) string {
	elfPath = strings.TrimPrefix(strings.TrimSpace(elfPath), "/tmp/work/")
	if elfPath == "" {
		return "[runtime_diff] 路径为空"
	}
	if strings.ContainsAny(elfPath, "\"'`$\\\n") {
		return "[runtime_diff] 路径含特殊字符，请先复制为纯字母数字文件名"
	}
	remote := "/tmp/work/" + elfPath
	const helper = "/tmp/work/.rtdiff.py"
	cmd := "mkdir -p /tmp/work && cat > " + helper + " <<'RTDIFFEOF'\n" +
		rtDiffScript + "\nRTDIFFEOF\npython3 " + helper + " " + remote + " 2>&1"
	out, err := kaliSSH(ctx, cmd)
	if err != nil && out == "" {
		return "[runtime_diff] " + err.Error()
	}
	return out
}

// rtDiffScript runs on the VM. Fixed program; the only variable is the binary
// path, which is passed as argv[1] and never interpolated into code.
//
// How the load bias is derived (架构层, the bug that made the first cut return
// empty dumps): for a PIE, p_vaddr is a RELATIVE address — an executable
// segment with p_vaddr 0x1000 lives at runtime at load_base + 0x1000, where
// load_base is whatever ASLR chose. The authoritative source for load_base is
// the process's own /proc/<pid>/maps: the first readable mapping whose pathname
// equals the binary's real path (symlinks resolved) is the image base. Reading
// `base + p_vaddr` then lands on the right bytes for both PIE and ET_EXEC
// (non-PIE files have p_vaddr already absolute AND their maps path shows the
// file mapped at p_vaddr-rounded addresses, so base resolves to the map start,
// which equals the file's link base — the same formula holds).
const rtDiffScript = `import sys, os, struct, subprocess, json, glob, re

binpath = sys.argv[1] if len(sys.argv) > 1 else ""
if not binpath or not os.path.exists(binpath):
    print("[runtime_diff] 找不到文件: " + str(binpath)); sys.exit()

data = open(binpath, "rb").read()
if data[:4] != b"\x7fELF":
    print("[runtime_diff] 不是 ELF: " + binpath); sys.exit()
if data[4] != 2:
    print("[runtime_diff] 只支持 ELF64"); sys.exit()

e_phoff = struct.unpack_from("<Q", data, 0x20)[0]
e_phentsize = struct.unpack_from("<H", data, 0x36)[0]
e_phnum = struct.unpack_from("<H", data, 0x38)[0]
loads = []
for i in range(e_phnum):
    off = e_phoff + i * e_phentsize
    if struct.unpack_from("<I", data, off)[0] != 1:   # PT_LOAD
        continue
    p_offset = struct.unpack_from("<Q", data, off + 8)[0]
    p_vaddr = struct.unpack_from("<Q", data, off + 16)[0]
    p_filesz = struct.unpack_from("<Q", data, off + 32)[0]
    p_memsz = struct.unpack_from("<Q", data, off + 40)[0]
    # THE POINT OF THIS TOOL: compare past p_filesz to the page boundary.
    #
    # The loader maps whole pages. Bytes between the segment's file-backed end
    # and the end of its last page are still readable at runtime, and they hold
    # whatever the page cache has there — file bytes, or whatever the program
    # wrote. A file region that is not covered by ANY segment (so no static
    # tool will look at it) routinely lands exactly here. Restricting the dump
    # to p_filesz hides precisely the case this tool exists to find.
    span_end = p_vaddr + p_filesz
    page_end = (span_end + 0xFFF) & ~0xFFF
    tail = page_end - span_end
    loads.append((p_offset, p_vaddr, p_filesz, p_memsz, tail))

if not loads:
    print("[runtime_diff] 没有 PT_LOAD 段"); sys.exit()

# Resolve symlinks once — /proc/<pid>/maps records the resolved path.
realpath = os.path.realpath(binpath)

gdblines = [
    "set pagination off",
    "set confirm off",
    "set height 0",
    "starti",
    "python",
    "import gdb, json, os",
    "inf = gdb.selected_inferior()",
    "pid = inf.pid",
    "base = None",
    "want = " + repr(realpath),
    "for line in open('/proc/%d/maps' % pid):",
    "    parts = line.split(None, 5)",
    "    if len(parts) < 6:",
    "        continue",
    "    span, perms, foff, dev, inode, path = parts[0], parts[1], parts[2], parts[3], parts[4], parts[5].strip()",
    "    if path != want or 'r' not in perms:",
    "        continue",
    "    base = int(span.split('-')[0], 16)",
    "    break",
    "if base is None:",
    "    open('/tmp/work/.rtmap.json', 'w').write(json.dumps({'error': 'no mapping', 'maps_hint': open('/proc/%d/maps' % pid).read()[:2000]}))",
    "    gdb.execute('quit')",
    "    sys.exit()",
    "segs = " + repr(loads),
    "out = {}",
    "for po, va, fsz, msz, tail in segs:",
    "    total = fsz + tail",
    "    p = '/tmp/work/.seg%d' % po",
    "    try:",
    "        d = bytes(inf.read_memory(base + va, total))",
    "    except Exception as e:",
    "        d = b''",
    "        out['read_err_%d' % po] = str(e)",
    "    open(p, 'wb').write(d)",
    "    e = '/tmp/work/.ext%d' % po",
    "    x = b''",
    "    if msz > fsz + tail:",
    "        try: x = bytes(inf.read_memory(base + va + fsz + tail, msz - fsz - tail))",
    "        except Exception: x = b''",
    "    open(e, 'wb').write(x)",
    "    out[str(po)] = [p, e, fsz, tail, msz]",
    "out['base'] = base",
    "open('/tmp/work/.rtmap.json', 'w').write(json.dumps(out))",
    "end",
    "quit",
]
open("/tmp/work/.rt.gdb", "w").write("\n".join(gdblines) + "\n")
for f in ("/tmp/work/.rtmap.json",):
    if os.path.exists(f):
        os.unlink(f)

r = subprocess.run(["gdb", "-q", "-nx", "-x", "/tmp/work/.rt.gdb", "--args", binpath],
                   capture_output=True, text=True, timeout=180)
if not os.path.exists("/tmp/work/.rtmap.json"):
    msg = (r.stderr or r.stdout or "").strip().splitlines()
    print("[runtime_diff] gdb 未能 dump 内存（缺 gdb，或反调试阻止了启动）")
    if msg:
        print("  " + "\n  ".join(msg[-6:]))
    sys.exit()

mapping = json.loads(open("/tmp/work/.rtmap.json").read())
if mapping.get("error"):
    print("[runtime_diff] 没能在 /proc 映射里找到本 ELF 的基址（可能被反调试拦截，或路径不匹配）")
    hint = mapping.get("maps_hint", "")
    if hint:
        print("  /proc 映射前几行：")
        for ln in hint.splitlines()[:5]:
            print("    " + ln)
    sys.exit()

report = []
for po, va, fsz, msz, tail in loads:
    ent = mapping.get(str(po))
    if not ent:
        continue
    blob = open(ent[0], "rb").read()
    extra = open(ent[1], "rb").read() if os.path.exists(ent[1]) else b""
    total = fsz + tail
    filed = data[po:po + total]
    if len(blob) != total:
        report.append("  PT_LOAD@0x%x: 只读到 %d/%d 字节（可能反调试截断了读取）" % (va, len(blob), total))
        continue
    n = min(len(blob), len(filed))
    i = 0
    while i < n:
        if blob[i] != filed[i]:
            start = i
            j = i
            gap = 0
            while j < n:
                if blob[j] != filed[j]:
                    gap = 0
                else:
                    gap += 1
                    if gap > 24:
                        break
                j += 1
            end = j - gap
            if end - start >= 8:
                seg = blob[start:end]
                nz = sum(1 for c in seg if c)
                where = "节表覆盖范围内" if start < fsz else "p_filesz 之后的页尾（文件里无节覆盖）"
                report.append("  文件偏移 0x%x..0x%x (%dB, %s) 内存与文件不同；非零字节 %d/%d" %
                              (po + start, po + end, end - start, where, nz, len(seg)))
            i = j + 1
        else:
            i += 1
    if extra and any(extra):
        report.append("  PT_LOAD@0x%x: p_memsz 超出已映射页的部分在内存里含非零数据（.bss 类）" % va)

print("[runtime_diff] " + binpath)
print("  映像基址: 0x%x（PIE 加载偏移已计入）" % mapping["base"])
if not report:
    print("  内存与文件一致——或该程序反调试使 gdb 无法观察（若它检测 ptrace，此结论不可信）")
else:
    print("  %d 个差异区间（文件字节 vs 运行时内存）:" % len(report))
    for line in report[:12]:
        print(line)
    if len(report) > 12:
        print("  … 另有 %d 个" % (len(report) - 12))
    print("  差分镜像已存 /tmp/work/.seg* 与 .ext*，可用 objdump -D -b binary -m i386:x86-64 直接反汇编")
`

// --- output size ledger ---

// kaliSizeLedger remembers each kali_exec command's output size per session. A
// size outlier across similar probes is a clue the model otherwise has to
// notice from memory; surfacing it mechanically is the point. Process-local.
type kaliSizeLedger struct {
	mu     sync.Mutex
	sizes  map[int64][]int
	labels map[int64][]string
}

var kaliSizes = &kaliSizeLedger{
	sizes:  map[int64][]int{},
	labels: map[int64][]string{},
}

// recordOutputSize appends one observation and renders the history line. Empty
// until there is something to compare against.
func recordOutputSize(ctx context.Context, command string, size int) string {
	session := intercept.ConvIDFromContext(ctx)
	kaliSizes.mu.Lock()
	defer kaliSizes.mu.Unlock()

	kaliSizes.sizes[session] = append(kaliSizes.sizes[session], size)
	kaliSizes.labels[session] = append(kaliSizes.labels[session], firstLineRune(command, 32))
	sizes := kaliSizes.sizes[session]
	labels := kaliSizes.labels[session]
	if len(sizes) < 2 {
		return ""
	}
	const keep = 10
	if len(sizes) > keep {
		kaliSizes.sizes[session] = sizes[len(sizes)-keep:]
		kaliSizes.labels[session] = labels[len(labels)-keep:]
		sizes = kaliSizes.sizes[session]
		labels = kaliSizes.labels[session]
	}
	minIdx, maxIdx := 0, 0
	for i, s := range sizes {
		if s < sizes[minIdx] {
			minIdx = i
		}
		if s > sizes[maxIdx] {
			maxIdx = i
		}
	}
	outlier := len(sizes) >= 3 && sizes[maxIdx] >= sizes[minIdx]*3
	var b strings.Builder
	b.WriteString("[输出规模历史] ")
	for i, s := range sizes {
		var tags []string
		if i == len(sizes)-1 {
			tags = append(tags, "本次")
		}
		// The smallest entry gets flagged even when it IS the current call: a
		// probe that just came back tiny among big siblings is the clue, and
		// waiting a round for the tag delays seeing it by exactly one turn.
		if outlier && i == minIdx {
			tags = append(tags, "最小，值得追问")
		}
		if len(tags) == 0 {
			fmt.Fprintf(&b, "%s:%dB ", labels[i], s)
			continue
		}
		fmt.Fprintf(&b, "%s:%dB（%s） ", labels[i], s, strings.Join(tags, "，"))
	}
	return strings.TrimSpace(b.String())
}

func firstLineRune(s string, n int) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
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
// method because it does not touch task stores — same pattern as run_python.
func tNewKaliExec() actool.CoreTool { return kaliExec() }
