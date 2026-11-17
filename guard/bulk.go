package guard

// repetitiveWorkGate: engine-level pressure to delegate repetitive, context-heavy
// work to a sub-agent instead of doing it inline (架构层).
//
// The failure it addresses: the solver reads a 30k-character decompiler dump, a
// directory listing of 400 files, or greps 2000 protocol fields — and all of it
// lands in the MAIN conversation's context, where it stays for the rest of the
// run. A handful of these and the main thread is full, even though none of the
// bulk was ever needed for reasoning: the agent only needed the two lines it
// concluded from.
//
// THE VERSION THIS REPLACES was a hard bug, not a tuning issue. It counted bulky
// results per TOOL and then blocked every later call to any tool that had ever
// produced one:
//
//	if st.byTool[tool] == 0 { return false, "" }  // only "never bulky" tools pass
//	return true, bulkGateMessage(...)             // everything else is blocked
//
// So after two large Bash outputs, `echo hi` was blocked. Measured in this
// build's own activity log: 46 of 104 tool errors in one benchmark session were
// this gate, including a bare `echo hi`, four `check_children` calls (a control
// tool whose output is a few KB) and twelve `ExecuteExtraTool` calls — the entry
// point for exactly the deferred tools (run_python, inspect_binary) that exist to
// KEEP output small. The gate was blocking the tools built to solve the problem
// it was complaining about.
//
// What it does now:
//
//  1. Control/decision tools never trip it (see exemptBulkTools).
//  2. A concrete call is judged on THAT call: a Read whose target is a small
//     file, or a Bash command that already narrows its own output (`| head`,
//     `| grep`, `> file`), is never blocked however bulky the session has been.
//  3. Only a call that is both (a) plausibly large and (b) the same target class
//     that already produced bulk is redirected.
//
// The intent is unchanged — keep raw slabs out of the main context — but it is
// now a statement about the next call, not about the tool's history.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// bulkyResultChars is the output size above which a call is considered
// "context-heavy" (roughly 5k tokens). Tool output is capped at 10k chars for
// CTF roles, so anything near the cap is a full-slab read.
const bulkyResultChars = 8000

// bulkyCallsPerSession is how many bulky calls one session may make before the
// gate starts pushing delegation. Set at 2: the first establishes that the work
// is productive here, the second already says "this class belongs in a sub-agent".
const bulkyCallsPerSession = 2

// bulkBlocksBeforeEscalation is how many redirects a session gets before the
// message stops offering "narrow the read" as an option.
//
// Two redirects is the evidence threshold: the first is a fair warning, the second
// confirms the model kept going the same way. By the third, "try a smaller read"
// has failed twice in this session, so continuing to offer it just funds the next
// twenty turns of the same thing.
const bulkBlocksBeforeEscalation = 3

// bulkGate tracks bulky tool output per session.
type bulkGate struct {
	mu       sync.Mutex
	sessions map[string]*bulkState
	window   time.Duration
	// delegateTool names the tool to redirect to, and empty disables the gate.
	delegateTool string
}

type bulkState struct {
	calls  int
	chars  int
	byTool map[string]int
	// byClass counts bulky results per target class (tool + normalized target),
	// which is what a block is actually about: "this same slab again".
	byClass map[string]int
	// blocks counts how many calls this gate has redirected in this session. It
	// drives the message escalation (see preCheck).
	blocks   int
	lastSeen time.Time
}

func newBulkGate() *bulkGate {
	return &bulkGate{sessions: map[string]*bulkState{}, window: 4 * time.Hour}
}

// SetDelegationHint configures the tool name the gate redirects to.
func (g *Guard) SetDelegationHint(tool string) {
	if g != nil && g.bulk != nil {
		g.bulk.delegateTool = tool
	}
}

func (b *bulkGate) enabled() bool { return b != nil && b.delegateTool != "" }

func (b *bulkGate) state(sid string) *bulkState {
	if sid == "" {
		sid = "__default__"
	}
	s := b.sessions[sid]
	if s == nil {
		s = &bulkState{byTool: map[string]int{}, byClass: map[string]int{}}
		b.sessions[sid] = s
	}
	s.lastSeen = time.Now()
	return s
}

func (b *bulkGate) prune() {
	cut := time.Now().Add(-b.window)
	for sid, s := range b.sessions {
		if s.lastSeen.Before(cut) {
			delete(b.sessions, sid)
		}
	}
}

// preCheck blocks only a call that would plausibly add another large slab of the
// same class this session has already paid for.
func (b *bulkGate) preCheck(ctx context.Context, sid, tool string, input json.RawMessage) (bool, string) {
	if !b.enabled() || exemptBulkTools[tool] {
		return false, ""
	}
	// Judge THIS call first. A small call is never worth interrupting, no matter
	// how much bulk the session has already absorbed.
	if !plausiblyBulky(tool, input) {
		return false, ""
	}
	class := bulkyClass(tool, input)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.prune()
	st := b.state(sid)
	if st.calls < bulkyCallsPerSession {
		return false, ""
	}
	// Only the same class is redirected. A different heavy target gets its own
	// chance: blocking it would be prejudice, not evidence.
	if st.byClass[class] == 0 {
		return false, ""
	}
	// Count how many times this session has been redirected. The message hardens
	// with repetition: the first block offers two routes (delegate, or narrow the
	// read), and the model reliably picks "narrow" — measured: a single-challenge
	// run re-tried the same curl with new flags for 75 turns after being blocked,
	// and never delegated once. By the third block in one session, narrowing has
	// demonstrably failed, so the message stops offering it.
	st.blocks++
	escalate := st.blocks >= bulkBlocksBeforeEscalation
	return true, bulkGateMessage(b.delegateTool, tool, st.calls, st.chars, st.byClass[class], st.blocks, escalate)
}

// postCheck records bulky output so a later same-class call can be redirected.
func (b *bulkGate) postCheck(ctx context.Context, sid, tool string, input, result json.RawMessage, isErr bool) {
	if !b.enabled() || isErr || exemptBulkTools[tool] {
		return
	}
	n := len(result)
	if n < bulkyResultChars {
		return
	}
	class := bulkyClass(tool, input)
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.state(sid)
	st.calls++
	st.chars += n
	st.byTool[tool]++
	st.byClass[class]++
}

// exemptBulkTools never trip the gate. Two groups:
//
//   - control/decision tools, whose output is small by design;
//   - the deferred-tool entry points. ExecuteExtraTool/SearchExtraTools are how
//     the agent reaches run_python and inspect_binary — tools that exist
//     specifically to keep raw output out of the context. Blocking the door to
//     them is the opposite of the gate's purpose. Measured: 12 such blocks.
var exemptBulkTools = map[string]bool{
	"TodoWrite": true, "todo": true, "Sleep": true, "sleep": true,
	"hypothesis_ledger": true, "verify_flag": true, "Skill": true,
	"share_evidence": true, "read_shared_evidence": true,
	"delegate_agent": true, "delegate_agents": true,
	"check_children": true, "stop_child": true,
	"SearchExtraTools": true, "ExecuteExtraTool": true,
	// File-writing tools produce a short confirmation; their INPUT may be large
	// but the result is not, and blocking a write loses work.
	"Write": true, "Edit": true, "MultiEdit": true,
}

// narrowOutputMarkers are shell constructs that already bound a command's output.
// Their presence means the model has done what the gate asks for, so the call is
// not a "raw slab" even when it reads a huge file.
var narrowOutputMarkers = []string{
	"| head", "|head", "| tail", "|tail", "| wc", "|wc", "| grep", "|grep",
	"| sort", "|sort", "| uniq", "|uniq", "| cut", "|cut", "| sed", "|sed",
	"| awk", "|awk", "| tr", "|tr", "head -n", "head -", "tail -n", "tail -",
	"grep -c", "grep -m", " -c ", "> /dev/null", ">/dev/null", " 2>&1 |",
	"wc -l", "sort -u",
}

// broadDumpCommands are commands whose default output is the whole file/content.
// Only these (without a narrowing pipe) are considered plausibly bulky.
//
// Deliberately a whitelist of shapes, not a blacklist: a command nobody listed
// here is assumed small, because a wrong block costs a model turn while a missed
// redirect costs one bulky result — and the session-level counter still accrues.
var broadDumpCommands = []string{
	"strings ", "xxd ", "hexdump ", "od -", "base64 ", "cat ",
	"python -m json.tool", "python3 -m json.tool", "jq ", "jhat ",
	"jadx ", "unzip -p", "tar -xO", "busybox ",
}

// plausiblyBulky reports whether THIS call is likely to return a large result.
func plausiblyBulky(tool string, input json.RawMessage) bool {
	var in map[string]any
	if json.Unmarshal(input, &in) != nil {
		return false
	}
	str := func(k string) string {
		v, _ := in[k].(string)
		return v
	}
	switch tool {
	case "Read", "read_file":
		p := str("file_path")
		if p == "" {
			p = str("path")
		}
		// The file's real size is the only honest signal: a 400-byte source file
		// is not bulk no matter how many dumps this session has read.
		if st, err := os.Stat(p); err == nil {
			return st.Size() > bulkyResultChars
		}
		// Unknown size (missing file / relative path) → do not block; the read
		// will fail on its own and the error is the useful feedback.
		return false
	case "Bash", "shell_open", "shell_send":
		cmd := str("command")
		if cmd == "" {
			cmd = str("text")
		}
		return commandLooksBulky(cmd)
	case "WebFetch":
		// WebFetch already caps its own body; the gate has nothing to add.
		return false
	}
	return false
}

// commandLooksBulky is a conservative shape test on the command string.
func commandLooksBulky(cmd string) bool {
	low := strings.ToLower(cmd)
	if strings.TrimSpace(low) == "" {
		return false
	}
	// Already narrowed → the model is doing the right thing.
	for _, m := range narrowOutputMarkers {
		if strings.Contains(low, m) {
			return false
		}
	}
	// Redirecting stdout to a file keeps the slab out of the context entirely.
	if strings.Contains(low, " > ") || strings.Contains(low, ">>") {
		return false
	}
	for _, d := range broadDumpCommands {
		if strings.Contains(low, d) {
			return true
		}
	}
	return false
}

// bulkyClass is the identity of the slab: the tool plus its target, so
// "Read heapdump.hprof" and "Read notes.md" are different classes, while
// re-reading the same hprof is the same one.
func bulkyClass(tool string, input json.RawMessage) string {
	var in map[string]any
	if json.Unmarshal(input, &in) != nil {
		return tool
	}
	pick := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := in[k].(string); ok && v != "" {
				return v
			}
		}
		return ""
	}
	switch tool {
	case "Read", "read_file":
		if p := pick("file_path", "path"); p != "" {
			return tool + "|" + filepath.Base(p)
		}
	case "Bash", "shell_open", "shell_send":
		cmd := strings.TrimSpace(pick("command", "text"))
		// First two words + any file extension mentioned: stable across
		// cosmetic flag changes.
		fields := strings.Fields(cmd)
		if len(fields) > 2 {
			fields = fields[:2]
		}
		return tool + "|" + strings.Join(fields, " ")
	}
	return tool
}

func bulkGateMessage(delegateTool, tool string, calls, chars, sameClass, blocks int, escalate bool) string {
	head := fmt.Sprintf(
		"【prtseek 引擎·上下文压力（架构级，非目标防御）】\n"+
			"本次调用已被拦截。原因：本会话已经吃进 **%d 次大体量工具输出**（约 %d 字符 ≈ %dk token），"+
			"而这一条又要读同一类大数据。这些内容会一直留在主上下文里，直到压缩把它们连同你的推理一起压掉。\n\n",
		calls, chars, chars/4000)

	taskTemplate := "  " + delegateTool + "(agent_key=\"solver\", task=\"<要查什么 + 材料绝对路径 + 你要的回传格式>\")\n" +
		"派任务书时明确要求它**只回传结论和关键证据**（命中的那几条、偏移、路径），不要回传整份 dump。\n"

	if escalate {
		// Narrowing has already failed `blocks-1` times in this session. Offering it
		// again is what produced the measured 75-turn loop: the model reads "narrow
		// the query" as permission to retry the same probe with different flags.
		return head +
			fmt.Sprintf("这是本会话第 **%d 次**被这条闸门拦下。前几次你都选择了「换个更小的写法再读一遍」——"+
				"那条路已经证明走不通，不要再试。\n\n"+
				"**现在必须派子 agent**，把这块工作交出去：\n", blocks) +
			taskTemplate +
			"\n如果你的判断是「这块不能拆」：那就在下一条消息里**写出为什么**（这个产物只有你能用、拆出去拿不到上下文、或者它本身就是答案），" +
			"然后用 `| head -n 40` 这类硬上限的方式只取最必要的一小段——**一次**。再被拦就说明你也拆不动，那就把当前已知结论写成笔记，交给子 agent 继续。\n\n" +
			"不要再用「换个 curl 写法 / 换个路径拼接 / 加个 -o 重定向」这类换皮重试，那不算缩小范围。"
	}

	return head +
		"**这类重复性、大产出、你最终只会从中取两三行的工作，应该交给子 agent 做**，不要把原始输出灌进主线程。现在这么做：\n" +
		taskTemplate +
		"\n如果确实必须在本线程读这份数据（例如它就是 flag 所在）：把范围缩到最小——用 `| head -n 40`、`| grep -m 5`、`-c`、`sed -n '1,40p'` 取那一段，" +
		"或者先重定向到文件再分段读，而不是整份读进来。\n\n" +
		"注意：**其它类型的小命令不会被拦**（这条闸门只看同一类大输出是否重复）。`echo`、`ls`、`cat 小文件`、" +
		"`| grep`、`| head` 都正常放行，不要因为被拦一次就停止使用 " + tool + "。"
}
