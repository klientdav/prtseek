package guard

import (
	"strings"
	"testing"
	"time"
)

// clampNow drives the gate's clock deterministically.
func clampNow(t *time.Time) func() time.Time { return func() time.Time { return *t } }

// Five minutes on one challenge is the operator's definition of "hard". Past it,
// an exploration call is redirected toward splitting the work.
func TestTimePressureFiresAfterFiveMinutes(t *testing.T) {
	now := time.Date(2026, 11, 14, 10, 0, 0, 0, time.Local)
	g := newTimePressureGate()
	g.delegateTool = "delegate_agent"
	g.nowFn = clampNow(&now)

	g.startSession("s1")
	// Just under the threshold: silent.
	now = now.Add(4*time.Minute + 50*time.Second)
	if block, _ := g.preCheck("s1", "Bash"); block {
		t.Fatal("must stay silent before five minutes")
	}
	// Past it: redirect, and the message states the rule.
	now = now.Add(20 * time.Second)
	block, msg := g.preCheck("s1", "Bash")
	if !block {
		t.Fatal("past five minutes the gate should redirect")
	}
	for _, want := range []string{"难题", "5 分钟", "delegate_agent", "独立验收", "background=true"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message missing %q:\n%s", want, msg)
		}
	}
}

// Non-exploration tools are never interrupted: reporting and control calls are
// not where a run decides its plan.
func TestTimePressureOnlyInterruptsExploration(t *testing.T) {
	now := time.Date(2026, 11, 14, 10, 0, 0, 0, time.Local)
	g := newTimePressureGate()
	g.delegateTool = "delegate_agent"
	g.nowFn = clampNow(&now)
	now = now.Add(10 * time.Minute)
	g.startSession("s2")
	now = now.Add(10 * time.Minute)

	for _, tool := range []string{"share_evidence", "check_children", "hypothesis_ledger", "verify_flag"} {
		if block, _ := g.preCheck("s2", tool); block {
			t.Errorf("%s must never be interrupted by the time gate", tool)
		}
	}
	if block, _ := g.preCheck("s2", "Bash"); !block {
		t.Error("Bash after ten minutes should be redirected")
	}
}

// A run that has already delegated is not nudged again: it took the advice.
func TestTimePressureStopsAfterSplit(t *testing.T) {
	now := time.Date(2026, 11, 14, 10, 0, 0, 0, time.Local)
	g := newTimePressureGate()
	g.delegateTool = "delegate_agent"
	g.nowFn = clampNow(&now)
	g.startSession("s3")
	now = now.Add(10 * time.Minute)

	g.markSplit("s3")
	if block, _ := g.preCheck("s3", "Bash"); block {
		t.Fatal("a session that already delegated must not be nudged")
	}
}

// The nudge is bounded: a solver that genuinely cannot split must be left alone.
func TestTimePressureIsBounded(t *testing.T) {
	now := time.Date(2026, 11, 14, 10, 0, 0, 0, time.Local)
	g := newTimePressureGate()
	g.delegateTool = "delegate_agent"
	g.nowFn = clampNow(&now)
	g.startSession("s4")
	now = now.Add(6 * time.Minute)

	hits := 0
	for i := 0; i < 20; i++ {
		now = now.Add(timeNudgeCooldown + time.Second)
		if block, _ := g.preCheck("s4", "Bash"); block {
			hits++
		}
	}
	if hits != maxTimeNudges {
		t.Errorf("nudges = %d, want %d", hits, maxTimeNudges)
	}
}

// Cooldown prevents the nudge on back-to-back calls.
func TestTimePressureCooldown(t *testing.T) {
	now := time.Date(2026, 11, 14, 10, 0, 0, 0, time.Local)
	g := newTimePressureGate()
	g.delegateTool = "delegate_agent"
	g.nowFn = clampNow(&now)
	g.startSession("s5")
	now = now.Add(6 * time.Minute)

	if block, _ := g.preCheck("s5", "Bash"); !block {
		t.Fatal("first nudge expected")
	}
	now = now.Add(10 * time.Second)
	if block, _ := g.preCheck("s5", "Bash"); block {
		t.Fatal("second call within the cooldown must pass")
	}
}

// Disabled when no delegation tool is configured (non-CTF guards).
func TestTimePressureInertWithoutDelegateTool(t *testing.T) {
	now := time.Date(2026, 11, 14, 10, 0, 0, 0, time.Local)
	g := newTimePressureGate() // no delegateTool
	g.nowFn = clampNow(&now)
	g.startSession("s6")
	now = now.Add(time.Hour)
	if block, _ := g.preCheck("s6", "Bash"); block {
		t.Fatal("an unconfigured gate must never block")
	}
}

// Each session has its own clock.
func TestTimePressurePerSession(t *testing.T) {
	now := time.Date(2026, 11, 14, 10, 0, 0, 0, time.Local)
	g := newTimePressureGate()
	g.delegateTool = "delegate_agent"
	g.nowFn = clampNow(&now)
	g.preCheck("early", "Bash") // starts the clock for "early"
	now = now.Add(10 * time.Minute)
	if block, _ := g.preCheck("late", "Bash"); block {
		t.Fatal("a session that just started must not inherit another's elapsed time")
	}
}

// The judgement model is consulted on ELAPSED TIME, not on repetition.
//
// Measured: the stall gate (which needs three identical result fingerprints) fired
// zero times across this install, because a blocked model immediately rewords its
// command and the fingerprint changes. The judgement model was therefore reached
// only through its manual tool — 4 calls ever.
func TestAdvisorFiresOnElapsedTime(t *testing.T) {
	now := time.Date(2026, 11, 14, 10, 0, 0, 0, time.Local)
	g := newTimePressureGate()
	g.delegateTool = "delegate_agent"
	g.nowFn = clampNow(&now)
	g.startSession("adv")

	// Before the clock: no consult.
	now = now.Add(advisorClock - time.Minute)
	if _, due := g.advisorDue("adv"); due {
		t.Fatal("must not consult before the clock")
	}
	// Past it: consult, with a stuck description the advisor can use.
	now = now.Add(2 * time.Minute)
	stuck, due := g.advisorDue("adv")
	if !due {
		t.Fatal("elapsed time alone must trigger a consult")
	}
	if !strings.Contains(stuck, "判断模型") {
		t.Errorf("stuck description should say what is missing: %q", stuck)
	}
	// Re-asking is suppressed for a while.
	if _, due := g.advisorDue("adv"); due {
		t.Fatal("must not re-consult immediately")
	}
	now = now.Add(advisorReclock + time.Second)
	if _, due := g.advisorDue("adv"); !due {
		t.Fatal("should re-consult after the re-clock interval")
	}
}

// Time-triggered consults have NO count cap: a long run may be advised as often
// as the re-clock interval allows. The operator asked for the judgement model to
// be consulted whenever it is needed, not a fixed ration.
func TestAdvisorTimeTriggerHasNoCountCap(t *testing.T) {
	now := time.Date(2026, 11, 14, 10, 0, 0, 0, time.Local)
	g := newTimePressureGate()
	g.delegateTool = "delegate_agent"
	g.nowFn = clampNow(&now)
	g.startSession("adv2")
	now = now.Add(advisorClock)

	hits := 0
	for i := 0; i < 20; i++ {
		if _, due := g.advisorDue("adv2"); due {
			hits++
		}
		now = now.Add(advisorReclock + time.Second)
	}
	if hits != 20 {
		t.Errorf("consults = %d, want 20 (no cap)", hits)
	}
}

// The first consult happens at the hard-challenge threshold, not later: advice
// earns its call before the split nudge does.
func TestAdvisorFiresNoLaterThanFiveMinutes(t *testing.T) {
	now := time.Date(2026, 11, 14, 10, 0, 0, 0, time.Local)
	g := newTimePressureGate()
	g.delegateTool = "delegate_agent"
	g.nowFn = clampNow(&now)
	g.startSession("adv3")

	now = now.Add(4*time.Minute + 59*time.Second)
	if _, due := g.advisorDue("adv3"); due {
		t.Fatal("must not consult before five minutes")
	}
	now = now.Add(time.Second)
	if _, due := g.advisorDue("adv3"); !due {
		t.Fatal("must consult at five minutes")
	}
}
