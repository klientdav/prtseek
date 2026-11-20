package guard

// timePressureGate: a run that has spent long enough on one challenge is treated
// as hard, and gets pushed to split the work (架构层).
//
// WHY WALL CLOCK. Difficulty is not readable from the prompt. A challenge labelled
// "easy" can be a two-hour rabbit hole, and a "hard" label on a tiny reverse task
// says nothing about how long THIS agent will take. The operator's rule, and the
// one this gate implements, is empirical: five minutes of work on a single
// challenge is the evidence that it is hard enough to parallelise.
//
// This is deliberately separate from the stall watch and the bulk gate, which fire
// on REPETITION. A run can be making real progress on three fronts and still be
// five minutes in — that is exactly the moment to fan out, and neither of those
// gates would say anything.
//
// WHAT IT DOES. Once a session has been running past the threshold, the next
// exploration call is redirected: split the remaining work into independent pieces
// and hand them out. It fires a bounded number of times (see maxTimeNudges),
// because a solver that genuinely cannot split must still be allowed to finish.

import (
	"sync"
	"time"
)

const (
	// hardChallengeAfter is the operator's rule: five minutes on one challenge
	// means it is hard, regardless of its label.
	hardChallengeAfter = 5 * time.Minute
	// timeNudgeCooldown keeps the nudge from firing on every single call once the
	// threshold is crossed.
	timeNudgeCooldown = 4 * time.Minute
	// maxTimeNudges bounds the interruptions. Three is enough to redirect a run
	// that can split; beyond that the run has heard it and is choosing otherwise.
	maxTimeNudges = 3
	// advisorClock is when the judgement model is consulted on elapsed time alone.
	// It is deliberately earlier than the split nudge: advice first (it costs one
	// call and may change the approach), splitting second.
	advisorClock = 5 * time.Minute
	// advisorReclock keeps a session from re-consulting on every call afterwards.
	advisorReclock = 5 * time.Minute
)

// timePressureState is per session.
type timePressureState struct {
	startedAt time.Time
	lastNudge time.Time
	nudges    int
	// split is set when the session has already delegated at least once after
	// starting — a run that has already fanned out does not need the nudge again.
	split bool
	// lastAdvisor records the last time the judgement model was consulted for this
	// session. There is no attempt cap: a long run may consult as often as the
	// re-clock interval allows.
	lastAdvisor time.Time
	seen        time.Time
}

type timePressureGate struct {
	mu       sync.Mutex
	sessions map[string]*timePressureState
	window   time.Duration
	// delegateTool is the tool to name in the nudge; empty disables the gate.
	delegateTool string
	// nowFn is swappable for tests.
	nowFn func() time.Time
}

func newTimePressureGate() *timePressureGate {
	return &timePressureGate{sessions: map[string]*timePressureState{}, window: 6 * time.Hour, nowFn: time.Now}
}

// SetDelegationHint reuses the guard's delegation-tool name.
func (g *Guard) SetTimePressureDelegationHint(tool string) {
	if g != nil && g.timePressure != nil {
		g.timePressure.delegateTool = tool
	}
}

func (t *timePressureGate) enabled() bool { return t != nil && t.delegateTool != "" }

func (t *timePressureGate) now() time.Time {
	if t == nil || t.nowFn == nil {
		return time.Now()
	}
	return t.nowFn()
}

// state returns (creating) the per-session state. startedAt is stamped ONCE, on
// first sight; every later visit only refreshes seen.
func (t *timePressureGate) state(sid string) *timePressureState {
	if sid == "" {
		sid = "__default__"
	}
	s := t.sessions[sid]
	if s == nil {
		s = &timePressureState{startedAt: t.now()}
		t.sessions[sid] = s
	}
	s.seen = t.now()
	return s
}

// startSession pins the clock for a session before its first tool call.
//
// It must set seen as well: prune() deletes sessions whose seen is ancient, and a
// pinned-but-never-seen session would be reaped on the very next call — after
// which state() rebuilds it with startedAt = now, silently resetting the clock and
// pushing the five-minute threshold out forever.
func (t *timePressureGate) startSession(sid string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if sid == "" {
		sid = "__default__"
	}
	now := t.now()
	if _, ok := t.sessions[sid]; !ok {
		t.sessions[sid] = &timePressureState{startedAt: now, seen: now}
	}
}

// StartSession is the guard-level entry: pin the clock when a run begins so the
// threshold measures the challenge, not the first time the gate noticed it.
func (g *Guard) StartSession(sid string) {
	if g == nil || g.timePressure == nil {
		return
	}
	g.timePressure.startSession(sid)
}

func (t *timePressureGate) prune() {
	cut := t.now().Add(-t.window)
	for sid, s := range t.sessions {
		if s.seen.Before(cut) {
			delete(t.sessions, sid)
		}
	}
}

// markSplit records that this session has delegated (so the nudge stops).
func (t *timePressureGate) markSplit(sid string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.state(sid).split = true
}

// advisorDue reports whether the judgement model should be consulted now, purely
// on elapsed time. Returns the stuck description when it should fire.
//
// Why time and not repetition: the stall watch needs three identical result
// fingerprints, and a blocked model changes its command immediately — so across
// this entire install the stall gate fired zero times and the judgement model was
// reached only through the manual tool (4 calls). Elapsed time without advice is a
// signal the model cannot dodge by rewording.
//
// The clock is stamped only when the consult is actually attempted (the caller
// then reports whether it succeeded), so a provider failure cannot silently
// consume the run's chances: at worst it delays the next attempt by the re-clock
// interval.
func (t *timePressureGate) advisorDue(sid string) (string, bool) {
	if !t.enabled() {
		return "", false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.prune()
	st := t.state(sid)
	elapsed := t.now().Sub(st.startedAt)
	if elapsed < advisorClock {
		return "", false
	}
	if !st.lastAdvisor.IsZero() && t.now().Sub(st.lastAdvisor) < advisorReclock {
		return "", false
	}
	st.lastAdvisor = t.now()
	return "本题已持续 " + durText(elapsed) + "，期间没有向判断模型咨询过。", true
}

// preCheck nudges an exploration call once the session is past the threshold.
func (t *timePressureGate) preCheck(sid, tool string) (bool, string) {
	if !t.enabled() {
		return false, ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.prune()
	// Touch the state for EVERY tool, not just exploration ones: the clock has to
	// start at the session's first call of any kind. Starting it at the first
	// EXPLORATION call would silently delay the threshold by however long the run
	// spent reading before its first command — a run whose first Bash came at
	// minute 4 would be nudged at minute 9 instead of minute 5.
	st := t.state(sid)
	if !explorationTools[tool] {
		return false, ""
	}
	if st.split || st.nudges >= maxTimeNudges {
		return false, ""
	}
	elapsed := t.now().Sub(st.startedAt)
	if elapsed < hardChallengeAfter {
		return false, ""
	}
	if !st.lastNudge.IsZero() && t.now().Sub(st.lastNudge) < timeNudgeCooldown {
		return false, ""
	}
	st.lastNudge = t.now()
	st.nudges++
	return true, timePressureMessage(t.delegateTool, elapsed, st.nudges)
}

// timePressureMessage hands the model the same conclusion the operator reached:
// five minutes means this is hard, and hard means split it.
func timePressureMessage(delegateTool string, elapsed time.Duration, nudges int) string {
	var b []byte
	add := func(s string) { b = append(b, s...) }
	add("【prtseek 引擎·难题拆分（架构级，非目标防御）】\n")
	add("本次调用已被拦截。原因：本题你已经做了 **")
	add(durText(elapsed))
	add("**。\n\n")
	add("**超过 5 分钟的题按难题处理**——这不是评价你的进度，而是一条经验规则：")
	add("能在 5 分钟内做完的题现在已经做完了。剩下的部分大概率有多个可以并行推进的分支，")
	add("一个人按顺序做完会吃掉整个时间窗。\n\n")
	add("现在做这件事：**把剩下的工作拆成 2-4 个独立片段并行派出去**。\n")
	add("每个片段写清：材料绝对路径 + 已确认的客观事实 + 这一块的验收标准 + 「只回传结论和关键证据，不要整份 dump」。\n")
	add("  " + delegateTool + "(agent_key=\"solver\", background=true, task=\"...\")\n\n")
	add("拆的时候按「能不能独立验收」切，而不是按「文件在哪个目录」切：\n")
	add("  · 能独立得出结论、拿到东西就算完成的 → 一个片段\n")
	add("  · 必须先等另一块的结果 → 那是接力，不是并行，按顺序排\n")
	add("  · 你自己继续做最核心的那条主线，其余派出去\n\n")
	if nudges > 1 {
		add("（这是第 ")
		add(itoa(nudges))
		add(" 次提醒。如果这道题确实无法拆分——比如它就是一个单点操作——")
		add("在你的回复里明确写一句「本题不可拆，理由是 …」，之后这条提醒不会再打断你。）")
	} else {
		add("如果确实无法拆（单点操作、或所有分支都依赖同一个前置结果），直接说明理由，本会话不会再重复提醒。")
	}
	return string(b)
}

// durText renders a duration the way an operator would say it.
func durText(d time.Duration) string {
	if d < time.Minute {
		return itoa(int(d.Seconds())) + " 秒"
	}
	m := int(d.Minutes())
	s := int(d.Seconds()) % 60
	if s == 0 {
		return itoa(m) + " 分钟"
	}
	return itoa(m) + " 分 " + itoa(s) + " 秒"
}
