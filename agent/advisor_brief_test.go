package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/advisor"
	"github.com/Autumn-27/artex/intercept"
)

// The brief must come from the run's own bookkeeping, not from invented text.
func TestBriefObjectiveFromRunBrief(t *testing.T) {
	ctx := intercept.WithRunBrief(context.Background(), "解出 bctf2026-02 并提交 flag", "solver", "conv-9")
	if got := briefObjective(ctx); !strings.Contains(got, "bctf2026-02") {
		t.Errorf("objective = %q", got)
	}
}

// A run with no stated objective must still produce a usable line, not empty.
func TestBriefObjectiveFallback(t *testing.T) {
	if got := briefObjective(context.Background()); strings.TrimSpace(got) == "" {
		t.Error("objective must never be empty")
	}
}

// recentAttempts must pair each action with its outcome — an action with no
// result is a fact about the action, not about the target.
func TestRecentAttemptsPairsOutcome(t *testing.T) {
	l := &HypothesisLedger{Entries: []HypothesisEntry{
		{N: 1, Action: "strings heap.bin", Expected: "flag 字面量", Actual: "", Path: "strings 穷举"},
		{N: 2, Action: "jhat 导出", Actual: "导出 4200 个 String 对象", Path: "heap 解析"},
	}}
	out := recentAttempts(l, 10)
	if len(out) != 2 {
		t.Fatalf("got %d lines", len(out))
	}
	if !strings.Contains(out[0], "无新增证据") {
		t.Errorf("empty outcome must be stated explicitly: %q", out[0])
	}
	if !strings.Contains(out[1], "4200") {
		t.Errorf("outcome must be carried: %q", out[1])
	}
	if !strings.Contains(out[1], "heap 解析") {
		t.Errorf("path must be carried: %q", out[1])
	}
}

// pathCount tells the advisor how much of the budget went into one route.
func TestPathCount(t *testing.T) {
	l := &HypothesisLedger{Entries: []HypothesisEntry{
		{Path: "a"}, {Path: "a"}, {Path: "b"},
	}}
	if got := pathCount(l, "a"); got != 2 {
		t.Errorf("pathCount(a) = %d, want 2", got)
	}
	if got := pathCount(l, "zzz"); got != 0 {
		t.Errorf("unknown path = %d, want 0", got)
	}
}

// The consult entry point must be a no-op when nothing is wired, so every
// trigger site can call it unconditionally.
func TestConsultAdvisorForStallInertWhenUnwired(t *testing.T) {
	old := advisor.Resolver
	advisor.Resolver = nil
	t.Cleanup(func() { advisor.Resolver = old })
	if _, ok := consultAdvisorForStall(context.Background(), advisor.Brief{Role: "solver"}); ok {
		t.Error("no advisor configured → no advice")
	}
}
