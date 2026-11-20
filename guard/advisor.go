package guard

// advisorGate: the guard's side of the judgement-model consult (架构层).
//
// agent/advisor.go owns the consult itself (dossier, prompt, admission). This
// file only decides, from the guard's own mechanical evidence, that a run is stuck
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
//  2. NO COUNT LIMIT. Only duplicate suppression remains: the same stuck action is
//     not re-asked within the dedupe window, because that advice is already in the
//     run's context. Every new question is admitted.

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Autumn-27/artex/advisor"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/transcript"
)

type advisorGate struct {
	// consultFn is swappable for tests; production uses the shared advisor admission.
	consultFn func(ctx context.Context, brief advisor.Brief) advisor.Advice
}

func newAdvisorGate() *advisorGate { return &advisorGate{} }

// advisorProbeTools are the calls that mean "this run is still working the
// problem with its own hands". The time-triggered consult fires in front of one
// of them — that is the moment the model is about to commit to a plan, so advice
// can still change it.
//
// This is deliberately NOT the shared explorationTools map. That map also drives
// the delegation-duplication and children-watch gates, so widening it would change
// those gates' behaviour too. Here the only question is "is the run actively
// probing?", and CTF runs answer it mostly with the dedicated tools below rather
// than with Bash.
var advisorProbeTools = map[string]bool{
	// generic
	"Bash": true, "shell_open": true, "shell_send": true,
	"Read": true, "Grep": true, "Glob": true, "LS": true,
	"WebFetch": true, "WebSearch": true,
	// CTF-specific analysis tools (see agent/chat.go CTFSessionTools)
	"inspect_binary": true, "run_python": true, "kali_exec": true,
	"decode_layers": true, "extract_archive": true, "http_probe": true,
	"analyze_media": true,
}

// advisorProbe reports whether this event is an active probe worth interrupting.
//
// Deferred calls arrive as ExecuteExtraTool with the real tool name inside, so
// the inner name is what decides — otherwise every CTF-specific tool, which is
// exactly what these runs use, would be invisible to the trigger. Reporting,
// control and delegation tools are absent from the map on purpose.
func advisorProbe(tool string, input json.RawMessage) bool {
	inner, _ := unwrapDeferredTool(tool, input)
	return advisorProbeTools[inner]
}

// consult shares the session's admission rules (one in flight, same question
// not re-asked immediately). There is no count limit: a run that needs
// judgement gets it.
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
		if !advisor.AllowQuestion(sid, brief.StuckOn) {
			return "", false
		}
		adv = g.consultFn(ctx, brief)
		advisor.RecordQuestion(sid, brief.StuckOn, adv)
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
