package guard

// advisorGate: the guard's side of the judgement-model consult (架构层).
//
// agent/advisor.go owns the consult itself (dossier, prompt, budget). This file
// only decides, from the guard's own mechanical evidence, that a run is stuck
// enough to be worth the call — and keeps the consult off the hot path so a slow
// advisor can never stall an otherwise healthy tool loop.
//
// Two things matter here:
//
//  1. FAIL OPEN, ALWAYS. If no advisor is configured, if the call errors, if it
//     times out — the gate returns "no advice" and the caller emits its original
//     redirect message. A consult is an optimisation; it must never be a reason a
//     tool call does not proceed.
//
//  2. SPEAK ONCE PER STALL. The stall gate blocks the same signature repeatedly.
//     Consulting on every block would spend the strong model's budget to answer
//     the same question with the same dossier, and the advice would already be in
//     the run's context. The consult fires at most once per signature per window.

import (
	"context"
	"strings"

	"github.com/Autumn-27/artex/advisor"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/transcript"
)

type advisorGate struct {
	// consultFn is swappable for tests; production uses the shared advisor budget.
	consultFn func(ctx context.Context, brief advisor.Brief) advisor.Advice
}

func newAdvisorGate() *advisorGate { return &advisorGate{} }

// consult shares the ledger/manual consult budget; no independent cooldown can
// suppress a retry after a provider failure.
func (g *advisorGate) consult(ctx context.Context, tool, stallMsg string) (string, bool) {
	if g == nil || !advisor.Available() {
		return "", false
	}
	sid := intercept.SessionKeyFromContext(ctx)
	if sid == "" {
		sid = transcript.SessionIDFrom(ctx)
	}
	if sid == "" {
		sid = "__default__"
	}
	brief := advisor.Brief{
		Role:      roleFromContext(ctx),
		Objective: objectiveFromContext(ctx),
		StuckOn:   tool + ": " + stallSignature(stallMsg),
	}
	var adv advisor.Advice
	if g.consultFn != nil {
		if !advisor.Allow(sid) {
			return "", false
		}
		adv = g.consultFn(ctx, brief)
		advisor.Record(sid, adv)
	} else {
		var ok bool
		adv, ok = advisor.ConsultSession(ctx, sid, brief)
		if !ok {
			return "", false
		}
	}
	if strings.TrimSpace(adv.Text) == "" || adv.Fallback {
		return "", false
	}
	return advisor.Note(adv, brief.StuckOn), true
}

// guard-side reads of the run brief, via the intercept package that defines it.
func roleFromContext(ctx context.Context) string      { return intercept.RoleFromContext(ctx) }
func objectiveFromContext(ctx context.Context) string { return intercept.ObjectiveFromContext(ctx) }

// stallSignature extracts the "signature" line from a stall block message so the
// advisor knows exactly which action is looping rather than a generic "stuck".
func stallSignature(msg string) string {
	for _, line := range strings.Split(msg, "\n") {
		if strings.Contains(line, "结果指纹重复") || strings.Contains(line, "已连续") {
			return strings.TrimSpace(line)
		}
	}
	if i := strings.Index(msg, "原因："); i >= 0 {
		rest := msg[i+len("原因："):]
		if j := strings.Index(rest, "\n"); j > 0 {
			rest = rest[:j]
		}
		return strings.TrimSpace(rest)
	}
	return "同一动作重复执行且无新增证据"
}
