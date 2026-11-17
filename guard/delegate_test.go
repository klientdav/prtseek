package guard

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/transcript"
)

func ctxFor(sid string) context.Context {
	return transcript.WithSessionID(context.Background(), sid)
}

// Before any delegation the gate is inert: a parent solving alone must never be
// interrupted by it.
func TestDelegateGateInertBeforeDelegation(t *testing.T) {
	d := newDelegateGate()
	for i := 0; i < 30; i++ {
		if block, _ := d.preCheck("s1", "Bash"); block {
			t.Fatal("must not gate a session that never delegated")
		}
	}
}

// A parent gets a burst of exploration after delegating (verify, read one file,
// write the next brief) before the gate asks anything.
func TestDelegateGateAllowsBurst(t *testing.T) {
	d := newDelegateGate()
	d.recordDelegation("s2")
	for i := 0; i < delegateBurstAllowance; i++ {
		if block, _ := d.preCheck("s2", "Bash"); block {
			t.Fatalf("call %d inside the allowance must pass", i+1)
		}
	}
	block, msg := d.preCheck("s2", "Grep")
	if !block {
		t.Fatal("past the allowance the gate should ask")
	}
	if !strings.Contains(msg, "重复劳动") || !strings.Contains(msg, "重发同样的调用") {
		t.Errorf("message must explain the check and the way through:\n%s", msg)
	}
}

// Only one nudge per quiet window, so a parent that is legitimately verifying
// results is not stopped repeatedly.
func TestDelegateGateRateLimits(t *testing.T) {
	d := newDelegateGate()
	d.recordDelegation("s3")
	for i := 0; i < delegateBurstAllowance; i++ {
		d.preCheck("s3", "Bash")
	}
	if block, _ := d.preCheck("s3", "Bash"); !block {
		t.Fatal("first nudge expected")
	}
	for i := 0; i < 5; i++ {
		if block, _ := d.preCheck("s3", "Bash"); block {
			t.Fatal("further calls inside the quiet window must pass")
		}
	}
}

// Reporting/control tools are never gated.
func TestDelegateGateIgnoresReportingTools(t *testing.T) {
	d := newDelegateGate()
	d.recordDelegation("s4")
	for i := 0; i < delegateBurstAllowance+3; i++ {
		d.preCheck("s4", "Bash")
	}
	for _, tool := range []string{"verify_flag", "share_evidence", "delegate_agent", "write_clue", "hypothesis_ledger"} {
		if block, _ := d.preCheck("s4", tool); block {
			t.Errorf("%s must never be gated", tool)
		}
	}
}

func TestDelegateGateSessionsIsolated(t *testing.T) {
	d := newDelegateGate()
	d.recordDelegation("A")
	for i := 0; i < delegateBurstAllowance+2; i++ {
		d.preCheck("A", "Bash")
	}
	if block, _ := d.preCheck("B", "Bash"); block {
		t.Fatal("session B must not inherit A's delegation pressure")
	}
}

// The message names the children when the host provides them.
func TestDelegateGateNamesChildren(t *testing.T) {
	d := newDelegateGate()
	d.childrenOf = func(string) []string { return []string{"solver · #47 · 进行中 · 分析 p.bin"} }
	d.recordDelegation("s5")
	for i := 0; i < delegateBurstAllowance; i++ {
		d.preCheck("s5", "Bash")
	}
	_, msg := d.preCheck("s5", "Bash")
	if !strings.Contains(msg, "#47") {
		t.Errorf("message should list the children:\n%s", msg)
	}
}

// A parent that delegated and then worked for a long time without ever looking
// at its children must be nudged. That is the measured shape of the benchmark
// failure: 20 minutes on the same wrong hypothesis as the child.
func TestChildrenWatchFiresAfterInterval(t *testing.T) {
	d := newDelegateGate()
	d.childrenOf = func(string) []string { return []string{"solver#7 · 正在解 bctf2026-02"} }
	d.recordDelegation("s1")

	// Immediately after delegating: no nudge.
	if block, _ := d.watchDue("s1", "Bash"); block {
		t.Fatal("must not nudge right after delegating")
	}
	// Pretend the delegation happened long ago.
	d.mu.Lock()
	d.sessions["s1"].lastDelegatedAt = time.Now().Add(-2 * childrenWatchInterval)
	d.mu.Unlock()

	block, msg := d.watchDue("s1", "Bash")
	if !block {
		t.Fatal("long silence about children must trigger the nudge")
	}
	for _, want := range []string{"check_children", "solver#7"} {
		if !strings.Contains(msg, want) {
			t.Errorf("nudge missing %q:\n%s", want, msg)
		}
	}
	// It must not fire again immediately.
	if block, _ := d.watchDue("s1", "Bash"); block {
		t.Error("nudge must rate-limit itself")
	}
	// Reporting a check resets the clock.
	d.recordCheck("s1")
	d.mu.Lock()
	d.sessions["s1"].lastCheckedAt = time.Now()
	d.mu.Unlock()
	if block, _ := d.watchDue("s1", "Bash"); block {
		t.Error("a fresh check_children must clear the nudge")
	}
}

// Non-exploration tools are never interrupted by the children watch.
func TestChildrenWatchOnlyInterruptsExploration(t *testing.T) {
	d := newDelegateGate()
	d.recordDelegation("s2")
	d.mu.Lock()
	d.sessions["s2"].lastDelegatedAt = time.Now().Add(-2 * childrenWatchInterval)
	d.mu.Unlock()
	if block, _ := d.watchDue("s2", "share_evidence"); block {
		t.Error("reporting tools must not be interrupted")
	}
}

// No delegation → no children to watch → never fires.
func TestChildrenWatchRequiresDelegation(t *testing.T) {
	d := newDelegateGate()
	if block, _ := d.watchDue("s3", "Bash"); block {
		t.Error("must not nag a session that never delegated")
	}
}

// The prompt must tell the parent it can ACT, not just look. A live run called
// check_children, saw a stuck child, searched for a way to stop it, found none,
// and replied "我这边已按要求停止" while the child kept spending budget.
func TestChildrenWatchMentionsStopChild(t *testing.T) {
	msg := childrenWatchMessage(2, []string{"solver#9"}, 1)
	for _, want := range []string{"check_children", "结束"} {
		if !strings.Contains(msg, want) {
			t.Errorf("nudge should mention %q:\n%s", want, msg)
		}
	}
}

// The nudge message tells the model "resend the same call and it will pass".
// That promise has to be true: a gate whose stated exit condition does not work
// teaches the model to distrust every other redirect it sees.
//
// Measured failure: the parent resent the exact call and was blocked a second
// time (twice in the log — once Bash, once Read).
func TestDelegateGateHonoursResendPromise(t *testing.T) {
	d := newDelegateGate()
	d.recordDelegation("s1")
	// Burn the burst allowance so the gate starts engaging.
	for i := 0; i < delegateBurstAllowance; i++ {
		if block, _ := d.preCheck("s1", "Bash"); block {
			t.Fatalf("call %d should be within the burst allowance", i+1)
		}
	}
	block, msg := d.preCheck("s1", "Bash")
	if !block {
		t.Fatal("past the allowance the gate should redirect once")
	}
	if !strings.Contains(msg, "重发同样的调用即可通过") {
		t.Fatalf("message should state the exit condition:\n%s", msg)
	}
	// The resend the message promised must now pass.
	if block, _ := d.preCheck("s1", "Bash"); block {
		t.Fatal("the promised resend must pass — the gate must not block it twice")
	}
	// ...but only once: a third call is subject to the normal allowance again.
	if block, _ := d.preCheck("s1", "Bash"); block {
		t.Fatal("after the one-shot pass the allowance should still cover this call")
	}
}

// Looking at the children (check_children) resets the anti-duplication counter,
// because the model did the thing the nudge asked for.
func TestDelegateGateCheckResetsExplored(t *testing.T) {
	d := newDelegateGate()
	d.recordDelegation("s2")
	for i := 0; i < delegateBurstAllowance; i++ {
		d.preCheck("s2", "Read")
	}
	d.recordCheck("s2")
	d.mu.Lock()
	explored := d.sessions["s2"].explored
	d.mu.Unlock()
	if explored != 0 {
		t.Errorf("checking children must reset the exploration count, got %d", explored)
	}
}
