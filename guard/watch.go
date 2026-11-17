package guard

// progressWatch: engine-level stall detection (架构层，非提示词层).
//
// The failure it addresses: an agent runs a series of low-yield actions (OCR the
// same screenshot 15 times, retry an exhausted path) because nothing in the
// system observes "we have made no progress" and forces a change. Prompt
// wording ("if no progress, switch") does not bind a model that believes it is
// about to succeed; a hook that BLOCKS the next call does.
//
// How it works, entirely outside the model's discretion:
//   - PreToolUse sees every call. Actions are bucketed by a "signature"
//     (tool name + a normalized argument digest), so repeating the same probe
//     with cosmetic changes counts as repetition.
//   - The result text is fingerprinted in PostToolUse. A call whose result
//     fingerprint was already seen for this signature produced no new evidence
//     → it counts as a no-increment repetition.
//   - When repetitions of the same signature reach limit, the next call to that
//     signature is BLOCKED with an injected message that names the stall and
//     enumerates escape routes. Blocking injects a tool_result error into the
//     conversation, which the model must react to.
//   - A signature that produced new evidence resets its repetition count, so
//     legitimate iterative work (a loop that refines each round) is not blocked.
//
// Scope: per session id (from ctx). Only args-heavy tools are tracked; pure UI/
// control tools (todo, ledger, verify_flag) are exempt.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// progressWatch configurable knobs.
type progressWatch struct {
	mu          sync.Mutex
	limit       int           // repeats of one signature before blocking
	window      time.Duration // forget state older than this
	sessions    map[string]*sessionWatch
	blockedHook func(ctx context.Context, name, reason string) // optional observer
}

// sessionWatch is the per-session state.
type sessionWatch struct {
	sigs     map[string]*sigState // signature → state
	lastSeen time.Time
	// blocked counts how many calls this session has had blocked, for logging.
	blocked int
}

type sigState struct {
	// pending is the signature of the in-flight call (set in PreToolUse, consumed
	// in PostToolUse). Empty when no call is in flight.
	pending string
	// seenResult maps a result fingerprint → true, to tell "new evidence" from
	// "identical output again".
	seenResult map[string]bool
	// repeats counts consecutive calls of this signature that produced no new
	// evidence (identical fingerprint already seen, or error).
	repeats int
	// attempts counts total calls to this signature (for diagnostics).
	attempts  int
	lastSeen  time.Time
	meta      sigMeta
}

// sigMeta is the human-readable identity of a signature for the block message.
type sigMeta struct {
	Tool string
	// Bucket is a short human label (e.g. "Bash: curl ...", "analyze_media:<file>").
	Bucket string
}

// exemptTools never trip the watch: they are control/decision tools whose
// repetition is either intentional or already handled elsewhere.
var exemptTools = map[string]bool{
	"TodoWrite": true, "todo": true, "sleep": true, "Sleep": true,
	"hypothesis_ledger": true, "verify_flag": true, "Skill": true,
	"delegate_agent": true, "delegate_agents": true,
}

// newProgressWatch builds the watch with defaults.
func newProgressWatch() *progressWatch {
	return &progressWatch{
		limit:    3,
		window:   45 * time.Minute,
		sessions: map[string]*sessionWatch{},
	}
}

// SetProgressWatchLimit tunes the repeat limit (default 3).
func (g *Guard) SetProgressWatchLimit(n int) {
	if g.watch != nil && n > 0 {
		g.watch.limit = n
	}
}

// progressSession returns (creating) the per-session state.
func (w *progressWatch) progressSession(sid string) *sessionWatch {
	if sid == "" {
		sid = "__default__"
	}
	s := w.sessions[sid]
	if s == nil {
		s = &sessionWatch{sigs: map[string]*sigState{}}
		w.sessions[sid] = s
	}
	s.lastSeen = time.Now()
	return s
}

// prune drops sessions idle beyond window.
func (w *progressWatch) prune() {
	cut := time.Now().Add(-w.window)
	for sid, s := range w.sessions {
		if s.lastSeen.Before(cut) {
			delete(w.sessions, sid)
		}
	}
}

// signatureOf builds a stable signature from tool name + normalized args.
// Normalization strips volatile bits (timeouts, ids) so cosmetic retries collide.
func signatureOf(tool string, input json.RawMessage) (sig string, meta sigMeta) {
	var m map[string]any
	if err := json.Unmarshal(input, &m); err != nil {
		return tool + "|raw", sigMeta{Tool: tool, Bucket: tool}
	}
	delete(m, "timeout_ms")
	delete(m, "run_in_background")
	delete(m, "todo")
	// A stable JSON dump with sorted keys.
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteString("=")
		v := m[k]
		if s, ok := v.(string); ok {
			// truncate long strings so the digest is stable and cheap
			if len(s) > 400 {
				s = s[:400]
			}
			b.WriteString(s)
		} else {
			raw, _ := json.Marshal(v)
			b.WriteString(string(raw))
		}
		b.WriteString(";")
	}
	h := sha256.Sum256([]byte(tool + "|" + b.String()))
	return hex.EncodeToString(h[:12]), sigMeta{Tool: tool, Bucket: bucketLabel(tool, m)}
}

// bucketLabel renders a short human-readable label for the block message.
func bucketLabel(tool string, m map[string]any) string {
	pick := func(k string) string {
		if v, ok := m[k].(string); ok {
			return v
		}
		return ""
	}
	switch tool {
	case "Bash", "shell_open", "shell_send":
		cmd := pick("command")
		if cmd == "" {
			cmd = pick("text")
		}
		return tool + ": " + clip(cmd, 90)
	case "analyze_media":
		return "analyze_media: " + clip(pick("path"), 70)
	case "Read", "read_file":
		return "read: " + clip(pick("file_path"), 70)
	case "Grep", "Glob":
		return tool + ": " + clip(pick("pattern"), 60)
	default:
		return tool
	}
}

func clip(s string, n int) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\r", "")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// fingerprintResult hashes an outcome. Errors are always "no new evidence"
// (fingerprint "ERR"), so a loop of failing calls against the same signature
// also trips the watch.
func fingerprintResult(isErr bool, result json.RawMessage) string {
	if isErr {
		return "ERR"
	}
	// Strip volatile substrings so a timestamp/counter that changes every run
	// does not make identical failures look like progress.
	s := string(result)
	if len(s) > 3000 {
		s = s[:3000]
	}
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:12])
}

// preCheck decides whether to block this call as a stall repetition.
// Returns block message when it should be blocked.
func (w *progressWatch) preCheck(ctx context.Context, sid, tool string, input json.RawMessage) (bool, string) {
	if w == nil || exemptTools[tool] {
		return false, ""
	}
	sig, meta := signatureOf(tool, input)
	if sig == "" || sig == tool+"|raw" {
		return false, ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.prune()
	s := w.progressSession(sid)
	st := s.sigs[sig]
	if st == nil {
		st = &sigState{seenResult: map[string]bool{}, meta: meta}
		s.sigs[sig] = st
	}
	st.pending = sig
	st.attempts++
	st.lastSeen = time.Now()

	// Block only when this signature has already produced `limit` consecutive
	// no-increment calls. We block the (limit+1)-th call.
	if st.repeats >= w.limit {
		s.blocked++
		return true, stallMessage(tool, st.meta.Bucket, st.repeats, st.attempts)
	}
	return false, ""
}

// postCheck records the outcome, updating repetition counters.
func (w *progressWatch) postCheck(ctx context.Context, sid, tool string, input, result json.RawMessage, isErr bool) {
	if w == nil || exemptTools[tool] {
		return
	}
	sig, _ := signatureOf(tool, input)
	if sig == "" || sig == tool+"|raw" {
		return
	}
	fp := fingerprintResult(isErr, result)
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.progressSession(sid)
	st := s.sigs[sig]
	if st == nil {
		st = &sigState{seenResult: map[string]bool{}}
		s.sigs[sig] = st
	}
	st.pending = ""
	if st.seenResult[fp] {
		// Same output as before → no new evidence.
		st.repeats++
	} else {
		st.seenResult[fp] = true
		st.repeats = 0 // new evidence resets the streak
	}
}

// stallMessage is the injected tool_result the model must react to.
func stallMessage(tool, bucket string, repeats, attempts int) string {
	return fmt.Sprintf(
		"【prtseek 引擎·停滞检测（架构级强制，非目标防御）】\n"+
			"本次调用已被拦截。原因：`%s` 这个动作（%q）已连续 %d 次没有产生任何新证据（同一签名共调用 %d 次，结果指纹重复）。\n\n"+
			"继续重复不会改变结论。你现在必须换一条路（任选其一，并在下一次有效调用中体现）：\n"+
			"1. **换模态**：材料是图片/视频时，用 analyze_media 让视觉模型整体看一次；或直接请用户描述画面内容。\n"+
			"2. **查参考资料**：官方格式/协议规范、工具文档、公开标识数据库（游戏物品库、地标索引、字体目录、编号体系）。\n"+
			"   **不要**去搜本题的题解/WP——那会让你变成给别人结论背书，而且违反本会话规则。\n"+
			"3. **换假设**：重新判定题型是否错了（尤其 Misc 图/影像题可能是『标识型』——问这是什么/哪里/编号，应该走识别+查库而非像素分析）。\n"+
			"4. **换输入源**：如果卡在材料本身（这个文件没有你要的东西），去找题面之外的材料——同目录的其他附件、父会话目录里的原始包、或者是这道题本来配套的远程服务地址。只有确认手上确实什么都没有时，才问用户。\n\n"+
			"判定标准：只有当工具输出里出现**此前未见过的新信息**，才算有进展。换个命令外壳、换个参数写法再跑一次同样的查询，不算。",
		tool, bucket, repeats, attempts)
}
