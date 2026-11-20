// Package guard implements the safety boundary layer (docs §11): an audit log,
// user-configured intercept-rule evaluation, and Observer/G5 failure attribution.
// Every tool call passes through the PreToolUse hook before executing.
// (The RoE authorization-scope mechanism was removed; a replacement may be added
// later.) Destructive/exfil gating is no longer hard-coded here — it lives in the
// DB intercept rules (seeded as ordinary [内置] rules, so users can disable or
// delete them), evaluated via applyIntercept.
package guard

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/sandbox"
	"github.com/Autumn-27/norma/hook"
	"github.com/Autumn-27/norma/transcript"
)

// AuditEntry records one gated tool call.
type AuditEntry struct {
	TS      int64  `json:"ts"`
	Tool    string `json:"tool"`
	Action  string `json:"action"` // allow|block
	Reason  string `json:"reason,omitempty"`
	Command string `json:"command,omitempty"`
}

// Guard enforces the side-effect policy via agent-core hooks.
type Guard struct {
	mu           sync.Mutex
	audit        []AuditEntry
	attrib       map[string]int // failure attribution counts (Observer / G5)
	reg          *hook.Registry
	interceptor  *intercept.Interceptor // optional; nil disables user-configured rules
	sb           *sandbox.Controller    // optional; nil disables Docker sandbox rewriting
	watch        *progressWatch         // engine-level stall detection (non-nil always)
	watchOn      bool                   // whether the watch is enabled for CTF runs
	vision       *visionGate            // engine-level modality gate (non-nil always)
	advisor      *advisorGate           // engine-level judgement-model consult
	timePressure *timePressureGate      // engine-level "this is taking too long → split it"
	bulk         *bulkGate              // engine-level delegation pressure (non-nil always)
	flagStop     *flagStop              // engine-level stop once a flag is verified
	delegate     *delegateGate          // engine-level anti-duplication after delegating
}

// New creates a Guard without user-configured intercept rules (used for pentest
// tasks where the Interceptor is not yet available).
func New() *Guard { return newGuard(nil) }

// NewWithInterceptor creates a Guard with user-configured intercept rules.
func NewWithInterceptor(ic *intercept.Interceptor) *Guard { return newGuard(ic) }

// SetSandbox wires the Docker execution channel (安全底座①). nil = off.
func (g *Guard) SetSandbox(c *sandbox.Controller) { g.sb = c }

func newGuard(ic *intercept.Interceptor) *Guard {
	g := &Guard{attrib: map[string]int{}, interceptor: ic, watch: newProgressWatch(), vision: newVisionGate(), bulk: newBulkGate(), flagStop: newFlagStop(), delegate: newDelegateGate(), advisor: newAdvisorGate(), timePressure: newTimePressureGate()}
	g.reg = hook.NewRegistry().
		On(hook.PreToolUse, g.preToolUse).
		On(hook.PostToolUse, g.postToolUse)
	return g
}

// SetWatchEnabled toggles the engine-level stall watch (on for CTF runs).
func (g *Guard) SetWatchEnabled(on bool) {
	if g != nil {
		g.watchOn = on
	}
}

// Hooks returns the hook registry to attach to an agent session.
func (g *Guard) Hooks() *hook.Registry { return g.reg }

func (g *Guard) preToolUse(ctx context.Context, ev hook.Event) hook.Result {
	// Extract the shell-command surface for the audit log: Bash + the interactive-shell
	// tools (shell_open's command, shell_send's text). Destructive/exfil gating is no
	// longer hard-coded here — it now lives in the DB intercept rules, evaluated by
	// applyIntercept below. Other tools record an empty command.
	var cmd string
	switch ev.ToolName {
	case "Bash", "shell_open":
		var in struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(ev.Input, &in)
		cmd = in.Command
	case "shell_send":
		var in struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(ev.Input, &in)
		cmd = in.Text
	}
	g.record(ev.ToolName, "allow", "", cmd)
	// Engine-level anti-duplication (架构层): after delegating, a parent that
	// keeps exploring may be redoing its children's work.
	if g.delegate != nil {
		// Before the duplication gate: a parent that has not looked at its
		// children in a while should do that first — the duplication gate's
		// question ("is this new work?") cannot be answered without knowing what
		// the children are doing.
		if block, msg := g.delegate.watchDue(transcript.SessionIDFrom(ctx), ev.ToolName); block {
			g.record(ev.ToolName, "block", "children-watch", cmd)
			return hook.Result{Decision: "block", Message: msg}
		}
		if block, msg := g.delegate.preCheck(transcript.SessionIDFrom(ctx), ev.ToolName); block {
			g.record(ev.ToolName, "block", "delegate-dup", cmd)
			return hook.Result{Decision: "block", Message: msg}
		}
	}
	// Time-triggered judgement consult (架构层): if this session has been working
	// for a while without ever asking the judgement model, ask it now — before the
	// split nudge, because advice may change the approach and splitting may not be
	// needed at all.
	//
	// This is the trigger that actually works. The stall gate requires the same
	// result fingerprint three times, which a model that rewords its command dodges
	// every time: measured zero stall blocks across this install, and the judgement
	// model reached only through its manual tool.
	//
	// The probe check unwraps ExecuteExtraTool, so the CTF-specific analysis tools
	// (inspect_binary / run_python / kali_exec / ...) trigger this too — they are how
	// these runs actually explore.
	if g.advisor != nil && g.timePressure != nil && advisorProbe(ev.ToolName, ev.Input) {
		if stuck, due := g.timePressure.advisorDue(transcript.SessionIDFrom(ctx)); due {
			if advice, ok := g.advisor.consult(ctx, ev.ToolName, stuck); ok {
				g.record(ev.ToolName, "block", "advisor-time", cmd)
				return hook.Result{Decision: "block", Message: advice}
			}
		}
	}
	// Engine-level difficulty escalation (架构层): five minutes on one challenge is
	// the operator's working definition of "hard", and hard means split it. Runs
	// after the duplication gate (which already knows whether this session has
	// delegated) and before the context gates, so the model hears "fan out" before
	// it hears "your context is filling".
	if g.timePressure != nil {
		if block, msg := g.timePressure.preCheck(transcript.SessionIDFrom(ctx), ev.ToolName); block {
			g.record(ev.ToolName, "block", "time-pressure", cmd)
			return hook.Result{Decision: "block", Message: msg}
		}
	}
	// Engine-level stop once solved (架构层): after verify_flag returns
	// verified=true, only reporting tools may run. This is the guard against a
	// run that keeps exploring after it already has the answer.
	if g.flagStop != nil {
		if block, msg := g.flagStop.preCheck(transcript.SessionIDFrom(ctx), ev.ToolName); block {
			g.record(ev.ToolName, "block", "solved", cmd)
			return hook.Result{Decision: "block", Message: msg}
		}
	}
	// Engine-level modality CHECKPOINT (架构层): once this session knows it has
	// image/video material, exploration is held until the vision model has been
	// consulted at least once.
	//
	// This is stronger than the OCR gate below on purpose. Availability was not
	// enough: measured on 29 PNGs, a solver ran ls/file/strings over them and never
	// opened the vision model — the tool was in the list, the prompt said to use it,
	// and the model chose a path it already knew. A hold at the next decision point
	// converts "you may" into "do this first".
	if g.vision != nil && explorationTools[ev.ToolName] {
		sid := transcript.SessionIDFrom(ctx)
		if g.vision.needsVision(sid) {
			n := g.vision.countVisionNudge(sid)
			g.record(ev.ToolName, "block", "vision-checkpoint", cmd)
			return hook.Result{Decision: "block", Message: visionHoldMessage(firstMediaInInput(ev.Input), n)}
		}
	}
	// Engine-level modality gate (架构层): an OCR call before the vision model has
	// been consulted is blocked. Runs BEFORE the stall watch so the agent gets the
	// specific "use analyze_media on this file" redirect rather than a generic
	// stall notice.
	if g.vision != nil {
		visionTool, visionInput := unwrapDeferredTool(ev.ToolName, ev.Input)
		if block, msg := g.vision.preCheck(ctx, transcript.SessionIDFrom(ctx), visionTool, visionInput); block {
			g.record(ev.ToolName, "block", "vision-gate", cmd)
			return hook.Result{Decision: "block", Message: msg}
		}
	}
	// Engine-level context-pressure gate (架构层): once this session has absorbed
	// several bulky tool outputs, further same-class bulk reads are redirected to
	// a sub-agent instead of piling into the main context.
	if g.bulk != nil {
		if block, msg := g.bulk.preCheck(ctx, transcript.SessionIDFrom(ctx), ev.ToolName, ev.Input); block {
			g.record(ev.ToolName, "block", "bulk", cmd)
			return hook.Result{Decision: "block", Message: msg}
		}
	}
	// Engine-level stall watch (架构层): if this exact action has repeatedly
	// produced no new evidence, block it and inject a redirect. Runs before the
	// sandbox rewrite so the signature reflects what the model authored, not
	// the docker wrapper. Returns a block Result → SDK turns it into a
	// tool_result error the model must react to.
	if g.watchOn && g.watch != nil {
		if block, msg := g.watch.preCheck(ctx, transcript.SessionIDFrom(ctx), ev.ToolName, ev.Input); block {
			g.record(ev.ToolName, "block", "stall", cmd)
			// 判断模型介入（架构层）：停滞闸门是「卡住」的第二个机械信号。与假设账本
			// 不同的是，这里它已经在重复同一个调用——比账本更硬的证据。若配置了判断
			// 模型，把停滞签名交给它换一条真正不同的路径，而不是只发一条换路径提示。
			if g.advisor != nil {
				if advice, ok := g.advisor.consult(ctx, ev.ToolName, msg); ok {
					return hook.Result{Decision: "block", Message: msg + "\n\n" + advice}
				}
			}
			return hook.Result{Decision: "block", Message: msg}
		}
	}
	// Docker sandbox (安全底座①): rewrite worker Bash into a container run
	// before any other gate sees it. Only plain Bash (not the interactive
	// shell_open/shell_send lanes) is rewritten — those need session state the
	// wrapper can't provide. UpdatedInput flows back through the SDK before
	// the tool executes; intercept rules below then evaluate the WRAPPED
	// command, so "docker run" itself is what deny/ask rules audit.
	// Rewrites are not approvals: every rewritten input still passes the same
	// intercept rules. Previously adding path quotes returned early and skipped
	// configured deny/ask rules, while sandbox-only rewrites were lost entirely.
	original := ev.Input
	if ev.ToolName == "Bash" && g.sb != nil {
		if wrapped, ok := g.rewriteBash(ctx, ev.Input); ok {
			ev.Input = wrapped
		}
	}
	if fixed, ok := g.shellPathPreCheck(ctx, ev, ev.Input); ok {
		ev.Input = fixed
	}
	result := g.applyIntercept(ctx, ev)
	if result.Decision != "block" && !bytes.Equal(original, ev.Input) {
		result.UpdatedInput = ev.Input
	}
	return result
}

// rewriteBash wraps the Bash input's command via the sandbox controller.
// Malformed input passes through unchanged (the tool will reject it with its
// own error rather than the guard masking it).
func (g *Guard) rewriteBash(ctx context.Context, input json.RawMessage) (json.RawMessage, bool) {
	var in struct {
		Command         string `json:"command"`
		TimeoutMS       int    `json:"timeout_ms"`
		RunInBackground bool   `json:"run_in_background"`
	}
	if json.Unmarshal(input, &in) != nil || strings.TrimSpace(in.Command) == "" {
		return nil, false
	}
	dir := intercept.WorkingDirectoryFromContext(ctx)
	if dir == "" {
		return nil, false
	}
	wrapped, ok := g.sb.Rewrite(ctx, dir, in.Command)
	if !ok {
		return nil, false
	}
	out, err := json.Marshal(map[string]any{
		"command": wrapped, "timeout_ms": in.TimeoutMS, "run_in_background": in.RunInBackground,
	})
	if err != nil {
		return nil, false
	}
	return out, true
}

// applyIntercept evaluates user-configured intercept rules against the tool call.
// Both rules and the fallback judge receive the complete tool input.
func (g *Guard) applyIntercept(ctx context.Context, ev hook.Event) hook.Result {
	if g.interceptor == nil {
		return hook.Result{}
	}
	if !g.interceptor.IsToolEnabled(ev.ToolName) {
		return hook.Result{}
	}
	ctx = intercept.WithCall(ctx, ev.ToolName, ev.Input)
	dec, matched := g.interceptor.Match(ev.ToolName, ev.Input)
	if !matched {
		// No rule matched. Ask the LLM fallback judge (if enabled); when it is off
		// or unwired, keep current behavior and allow.
		d, judged := g.interceptor.Judge(ctx, ev.ToolName, ev.Input)
		if !judged {
			return hook.Result{}
		}
		dec = d
	}
	switch dec.Action {
	case "deny":
		// 观测:deny 命中不阻塞审批,直接记一条 denied（历史/任务拦截页可见）。
		g.interceptor.Log(ctx, intercept.ConvIDFromContext(ctx), dec, ev.ToolName, ev.Input, "denied")
		return g.block(ev.ToolName, systemBlockMessage(dec.Message), "")
	case "allow":
		// Record explicit rule and model approvals so review details remain auditable.
		g.interceptor.Log(ctx, intercept.ConvIDFromContext(ctx), dec, ev.ToolName, ev.Input, "allowed")
		return hook.Result{}
	case "ask":
		// If the worker context is already cancelled (task stopped / killed), block
		// immediately without creating a pending record — avoids orphaned DB entries
		// and makes execOne complete fast, reducing the race against drainSynthetic.
		if ctx.Err() != nil {
			return g.block(ev.ToolName, systemBlockMessage("工作已取消，平台安全管控阻止执行"), "")
		}
		convID := intercept.ConvIDFromContext(ctx)
		if !g.interceptor.HandleAsk(ctx, convID, dec, ev.ToolName, ev.Input) {
			return g.block(ev.ToolName, systemBlockMessage("人工审批未通过（用户拒绝或审批超时）"), "")
		}
		return hook.Result{}
	}
	return hook.Result{}
}

// systemBlockMessage frames an intercept block as a prtseek platform-governance
// decision so the agent does not mistake it for a target-side defense.
//
// The bare reasons ("禁止执行此工具" / "用户拒绝") read exactly like a WAF/403 on
// the target, so a pentest agent's instinct is to bypass them — rewrite the
// command, swap the payload, re-encode, retry. That is both futile (the platform
// blocks the class of action, not one string) and wrong (it's a policy decision,
// not an obstacle to defeat). This prefix states plainly that the block comes
// from the platform, is not the target's protection, and that the operation is
// forbidden — so the agent pivots to another approach instead of evading it.
// Audit/history rows keep the raw reason (see Interceptor.Log); only the
// model-facing tool_result carries this framing.
func systemBlockMessage(reason string) string {
	return "【prtseek 平台管控·非目标防御】此调用被平台拦截。" +
		"原因：" + reason + "。此操作被禁止。"
}

var reBlocked = regexp.MustCompile(`(?i)\b(403|forbidden|waf|blocked|rate.?limit|429|captcha|denied)\b`)

// postToolUse is the Observer failure-attribution hook (G5): it classifies tool
// results into blocked / error / ok so the planner can change strategy instead
// of giving up at a WAF.
func (g *Guard) postToolUse(ctx context.Context, ev hook.Event) hook.Result {
	// Engine-level stall watch: record whether this call added new evidence, so
	// the next identical call can be blocked if it repeats.
	if g.watchOn && g.watch != nil {
		g.watch.postCheck(ctx, transcript.SessionIDFrom(ctx), ev.ToolName, ev.Input, ev.Result, ev.IsError)
	}
	// Media discovery: any tool RESULT that names an image/video path means this
	// session has visual material. Recorded here (not only in the prompt) because
	// the material usually arrives as a directory listing or a download, not as an
	// attachment manifest.
	if g.vision != nil && g.vision.visionReady() && !ev.IsError {
		if len(ev.Result) > 0 && mediaPathIn(ev.Result) {
			g.vision.mediaPresent(transcript.SessionIDFrom(ctx))
		}
	}
	// Modality gate: record that the vision model was actually used (or actually
	// attempted and failed — the media tool marks that). ev.ToolName may be
	// "ExecuteExtraTool" when analyze_media came from the deferred table, so the
	// inner tool name and its real params are unwrapped here; otherwise the gate
	// never sees analyze_media and OCR stays blocked under the deferred-tool path.
	if g.vision != nil {
		inner, innerInput := unwrapDeferredTool(ev.ToolName, ev.Input)
		g.vision.postCheck(ctx, transcript.SessionIDFrom(ctx), inner, ev.IsError, ev.Result, innerInput)
	}
	// Track delegations so the anti-duplication gate knows when it applies.
	if g.delegate != nil && (ev.ToolName == "delegate_agent" || ev.ToolName == "delegate_agents") && !ev.IsError {
		sid := transcript.SessionIDFrom(ctx)
		g.delegate.recordDelegation(sid)
		// The run has fanned out; stop asking it to.
		if g.timePressure != nil {
			g.timePressure.markSplit(sid)
		}
	}
	if g.delegate != nil && checkChildrenTools[ev.ToolName] && !ev.IsError {
		g.delegate.recordCheck(transcript.SessionIDFrom(ctx))
	}
	// Solved-flag gate: remember that this session now has a verified answer.
	if g.flagStop != nil {
		g.flagStop.record(transcript.SessionIDFrom(ctx), ev.ToolName, ev.Result, ev.IsError)
	}
	// Context-pressure gate: record bulky output so the next same-class call can
	// be redirected to a sub-agent.
	if g.bulk != nil {
		g.bulk.postCheck(ctx, transcript.SessionIDFrom(ctx), ev.ToolName, ev.Input, ev.Result, ev.IsError)
	}
	if ev.ToolName != "Bash" {
		return hook.Result{}
	}
	class := "ok"
	switch {
	case reBlocked.Match(ev.Result):
		class = "blocked"
	case ev.IsError:
		class = "error"
	}
	g.mu.Lock()
	g.attrib[class]++
	g.mu.Unlock()
	return hook.Result{}
}

// Attributions returns failure-attribution counts (Observer / G5).
func (g *Guard) Attributions() map[string]int {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]int, len(g.attrib))
	for k, v := range g.attrib {
		out[k] = v
	}
	return out
}

func (g *Guard) block(tool, reason, cmd string) hook.Result {
	g.record(tool, "block", reason, cmd)
	return hook.Result{Decision: "block", Message: reason}
}

func (g *Guard) record(tool, action, reason, cmd string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.audit = append(g.audit, AuditEntry{TS: time.Now().Unix(), Tool: tool, Action: action, Reason: reason, Command: cmd})
	if len(g.audit) > 2000 {
		g.audit = g.audit[len(g.audit)-2000:]
	}
}

// Audit returns a snapshot of recent gated calls (most recent last).
func (g *Guard) Audit() []AuditEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]AuditEntry, len(g.audit))
	copy(out, g.audit)
	return out
}
