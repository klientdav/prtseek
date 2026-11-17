package guard

// delegateGate: engine-level pressure against a parent duplicating its children's
// work (架构层).
//
// The measured failure: on three real trees the parent ran 217, 157 and 525
// activity steps while its children ran 96–194 each. Delegation was not
// partitioning work — it was running the same challenge several times in
// parallel, spending the parent's context on probes a child had already done.
//
// Prompt text ("don't redo delegated work") does not bind, because the parent
// genuinely believes its own next probe is complementary. The engine can see the
// shape: after delegating, a parent that goes back to shell/file exploration of
// the same subject is very likely redoing it.
//
// The gate is deliberately gentle and time-bounded:
//   - it only engages AFTER the parent has delegated at least once;
//   - it allows a burst of exploration (the parent legitimately verifies results,
//     reads a file a child pointed at, and composes the next task brief);
//   - past that burst it redirects ONE call per window, naming the children and
//     asking whether the work is genuinely new.

import (
	"strings"
	"sync"
	"time"
)

const (
	// Exploration calls a parent may make after delegating before the gate starts
	// asking questions. Sized for "verify, read one artefact, write the next brief".
	delegateBurstAllowance = 6
	// After a redirect, how long until the next one. Long enough that the parent
	// gets several useful calls through; short enough that a parent quietly
	// re-solving the challenge keeps getting nudged.
	delegateQuiet = 8 * time.Minute
	// advisorAfterStuck is how long a session may keep exploring without the
	// judgement model being consulted once. Measured: the stall watch fired ZERO
	// times across this install because it needs three repeats of the SAME result
	// fingerprint, and a model that is blocked immediately changes its command —
	// which changes the fingerprint. Repetition is the wrong trigger for "this run
	// is going in circles"; elapsed time without advice is the right one.
	advisorAfterStuck = 12 * time.Minute
	// childrenWatchInterval is how long a parent may work with children running
	// without ever looking at them. The measured failure: 20 minutes on the same
	// wrong hypothesis the child was on, because the parent never checked.
	childrenWatchInterval = 5 * time.Minute
)

// explorationTools are the calls that represent "solving it myself". They are
// also the calls the children-watch nudge is willing to interrupt: a reporting
// or control tool is not the moment to ask someone to go look at a dashboard.
var explorationTools = map[string]bool{
	"Bash": true, "shell_open": true, "shell_send": true,
	"Read": true, "Grep": true, "Glob": true, "LS": true,
	"WebFetch": true, "WebSearch": true,
}

// checkChildrenTools reset the "have you looked at your children" clock.
var checkChildrenTools = map[string]bool{"check_children": true}

type delegateState struct {
	delegated int       // children spawned by this session
	explored  int       // exploration calls since the first delegation
	lastNudge time.Time // when we last redirected
	nudges    int
	lastSeen  time.Time
	// lastDelegatedAt / lastCheckedAt drive the "look at your children" nudge.
	// A parent that has been working for minutes with children in flight and has
	// never called check_children is the shape that lost the benchmark run.
	lastDelegatedAt time.Time
	lastCheckedAt   time.Time
	watchNudges     int
	// passNext, when set, lets exactly ONE call through on the next preCheck.
	//
	// The nudge message tells the model "if this is genuinely new work, just
	// resend the same call and it will pass". Without this flag that sentence was
	// false: preCheck counted the resend as another exploration and blocked it
	// again — measured twice in this build's log, once on Bash and once on Read.
	// A gate that lies about its own exit condition trains the model to stop
	// trusting every other redirect it sees.
	passNext bool
}

type delegateGate struct {
	mu       sync.Mutex
	sessions map[string]*delegateState
	window   time.Duration
	// childrenOf renders the session's delegation targets for the message.
	childrenOf func(sessionID string) []string
}

func newDelegateGate() *delegateGate {
	return &delegateGate{sessions: map[string]*delegateState{}, window: 6 * time.Hour}
}

// SetChildrenResolver wires the host so the nudge can name the children.
func (g *Guard) SetChildrenResolver(fn func(sessionID string) []string) {
	if g != nil && g.delegate != nil {
		g.delegate.childrenOf = fn
	}
}

func (d *delegateGate) state(sid string) *delegateState {
	if sid == "" {
		sid = "__default__"
	}
	s := d.sessions[sid]
	if s == nil {
		s = &delegateState{}
		d.sessions[sid] = s
	}
	s.lastSeen = time.Now()
	return s
}

func (d *delegateGate) prune() {
	cut := time.Now().Add(-d.window)
	for sid, s := range d.sessions {
		if s.lastSeen.Before(cut) {
			delete(d.sessions, sid)
		}
	}
}

// recordDelegation notes that this session spawned a child.
func (d *delegateGate) recordDelegation(sid string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.prune()
	st := d.state(sid)
	st.delegated++
	st.lastDelegatedAt = time.Now()
}

// recordCheck notes that the parent looked in on its children, resetting the
// "you have not looked for a while" clock.
func (d *delegateGate) recordCheck(sid string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.state(sid)
	st.lastCheckedAt = time.Now()
	st.explored = 0 // looking at the children resets the "you're re-solving it" count
}

// watchDue reports whether a parent that delegated has gone too long without
// looking at its children. Called from PreToolUse: when it fires, the current
// exploration call is blocked and the nudge becomes the tool_result, which is the
// only channel norma's PostToolUse hooks have into the model's context.
func (d *delegateGate) watchDue(sid, tool string) (bool, string) {
	if d == nil || !explorationTools[tool] {
		return false, ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.state(sid)
	if st.delegated == 0 || st.lastDelegatedAt.IsZero() {
		return false, ""
	}
	since := st.lastDelegatedAt
	if st.lastCheckedAt.After(since) {
		since = st.lastCheckedAt
	}
	if time.Since(since) < childrenWatchInterval {
		return false, ""
	}
	// Reset the clock even if the nudge is ignored, so this does not fire on
	// every single call afterwards.
	st.lastCheckedAt = time.Now()
	st.watchNudges++
	// Looking at the children IS the action the nudge asked for; the work after
	// it must not be re-interrupted for the same reason.
	st.passNext = true
	var kids []string
	if d.childrenOf != nil {
		kids = d.childrenOf(sid)
	}
	return true, childrenWatchMessage(st.delegated, kids, st.watchNudges)
}

// childrenWatchMessage asks the parent to look before it decides anything else.
func childrenWatchMessage(delegated int, children []string, nudges int) string {
	var b strings.Builder
	b.WriteString("【prtseek 引擎·巡看子 agent（架构级，非目标防御）】\n")
	b.WriteString("你已经把 " + itoa(delegated) + " 个子任务派出去了，已经有一段时间没有看过它们的进展。\n\n")
	if len(children) > 0 {
		b.WriteString("当前子会话：\n")
		for _, c := range children {
			b.WriteString("  · " + c + "\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("**下一步之前先调 check_children**。它默认返回紧凑摘要（每个子会话一行，有硬性大小上限，几乎不占上下文）：状态、已跑时长、最近动作，以及一个机械判定的「是否在原地打转」。要细节再加 conversation_id。\n")
	b.WriteString("看完再决定：\n")
	b.WriteString("1. 它在推进 → 继续你自己的事，或等它的结论；\n")
	b.WriteString("2. 它卡住了（stall.repeated=true，或最近动作与你的判断不一致）→ 用 stop_child 结束它，再换方向重派，不要让它在错路上烧完整个时间窗；\n")
	b.WriteString("3. 它的方向已经比你手上这条更好 → 你接手它的方向，或者自己停止重复探索，把预算让给它。\n\n")
	b.WriteString("只做一次 check_children 调用，不需要额外解释；看完按你的判断继续。")
	if nudges > 1 {
		b.WriteString("\n（这是第 " + itoa(nudges) + " 次提醒，每 " + itoa(int(childrenWatchInterval.Minutes())) + " 分钟最多一次。）")
	}
	return b.String()
}

// preCheck may redirect an exploration call by a parent that already delegated.
func (d *delegateGate) preCheck(sid, tool string) (bool, string) {
	if d == nil || !explorationTools[tool] {
		return false, ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.prune()
	st := d.state(sid)
	if st.delegated == 0 {
		return false, ""
	}
	// The previous call was blocked with "resend it if this is genuinely new
	// work" — let the resend through, exactly once.
	if st.passNext {
		st.passNext = false
		st.explored = 0
		st.lastNudge = time.Now()
		return false, ""
	}
	st.explored++
	if st.explored <= delegateBurstAllowance {
		return false, ""
	}
	if time.Since(st.lastNudge) < delegateQuiet {
		return false, ""
	}
	st.lastNudge = time.Now()
	st.nudges++
	// Honour the message's own promise: a resend of this same call must pass.
	st.passNext = true
	var kids []string
	if d.childrenOf != nil {
		kids = d.childrenOf(sid)
	}
	return true, delegateGateMessage(tool, st.delegated, kids, st.nudges)
}

func delegateGateMessage(tool string, delegated int, children []string, nudges int) string {
	var b strings.Builder
	b.WriteString("【prtseek 引擎·委派后自查（架构级，非目标防御）】\n")
	b.WriteString("本次 `" + tool + "` 已被拦下让你确认一件事：本会话已经把工作派给了 ")
	b.WriteString(itoa(delegated) + " 个子 agent，而你又在继续自己探索。\n\n")
	if len(children) > 0 {
		b.WriteString("正在跑的/已派出的子任务：\n")
		for _, c := range children {
			b.WriteString("  · " + c + "\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("**先判断这次探索是不是重复劳动**：\n")
	b.WriteString("1. 如果这是**核实子 agent 回传的结论**（读它给的那个文件、复现它说的那一步）→ 继续，直接重发同样的调用即可通过。\n")
	b.WriteString("2. 如果这是**它已经在做的同一件事** → 别做，改用 delegate_agent 把新角度追加给它，或等它的结果。\n")
	b.WriteString("3. 如果这是**全新的角度**（子任务都没覆盖）→ 继续，或者把它也派出去。\n\n")
	b.WriteString("判定标准：你现在的这一步，产出的东西子 agent 会不会也有？会 → 就别自己再做。")
	if nudges > 1 {
		b.WriteString("\n\n（这是第 " + itoa(nudges) + " 次提醒；每 " + itoa(int(delegateQuiet.Minutes())) + " 分钟最多提醒一次。）")
	}
	return b.String()
}

// itoa is a tiny int formatter so this file does not pull in strconv for two uses.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
