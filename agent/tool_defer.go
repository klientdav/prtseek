package agent

// Tool deferral for CTF roles (架构层：把工具数量与上下文成本解耦).
//
// The problem: every tool's full JSON schema ships on EVERY request. Measured on
// this build, the 14 tools a solver carries cost ~3.2k tokens — and that is before
// any MCP server or skill adds more. The cost is paid on every single model call,
// for tools the agent may never touch in a given run (a Web challenge never
// needs `analyze_media`).
//
// norma already has the mechanism: a tool named in `Options.DeferredTools` keeps
// its handler but withholds its schema, and is reachable through two always-loaded
// access tools. prtseek previously used it only for MCP tools.
//
// Design choice for CTF: rather than listing deferred names one-per-line in the
// system prompt (which still costs tokens and, worse, forces a two-round-trip
// discover→invoke dance per call), this build withholds the schema AND keeps the
// name visible through the `Skill`-style toolbox listing the roles already have.
// A short catalogue line costs ~10 tokens against a schema's 100–600.
//
// What stays eager is deliberate: the tools an agent uses on almost every turn
// (Bash, Read, Write, Edit, Grep, Glob, LS) and the control tools whose whole
// point is to be called at a decision moment (verify_flag, hypothesis_ledger,
// share_evidence, delegate_agent). Deferring those would trade a few hundred
// tokens for an extra model round trip on every single step, which is a bad deal.

import (
	"sort"
	"strings"

	actool "github.com/Autumn-27/norma/tool"
)

// eagerTools are never deferred: they are used nearly every turn, or their value
// depends on being one call away at a decision point.
//
// Sized by measured use, not intuition. Bash subsumes LS/Glob/Grep for the tasks
// these roles run (an agent that can run `rg`/`ls` does not also need three
// wrapper tools on every request), and each wrapper's schema is expensive: Grep
// alone is 614 tokens — 19% of the whole tool budget, for a tool that duplicates
// `rg`. Edit/MultiEdit are dropped for CTF: Write covers creating a solve script
// and a multi-edit of an unknown source tree is not a CTF-shaped operation.
var eagerTools = map[string]bool{
	// the two workhorses — nearly every turn touches one of them
	"Bash": true, "Read": true, "Write": true,
	// decision/control — must be one call away
	"verify_flag": true, "hypothesis_ledger": true,
	"share_evidence": true, "read_shared_evidence": true,
	"delegate_agent": true, "delegate_agents": true,
	// analyze_media is the FIRST action on any image/video material — the prompt
	// says so, and the modality gate blocks OCR until it has run. Deferring it puts
	// a SearchExtraTools → ExecuteExtraTool hop in front of the one call the material
	// demands, and the measured result is that it was used 4 times ever: the model
	// reported it as "not in the direct tool list", found OCR/ls/strings first, and
	// never went back for it. Modality is a decision point, not a long tail.
	"analyze_media": true,
	// challenge_fingerprint is the direction decision that follows material
	// identification. Same argument as analyze_media: it is called once, early,
	// and its whole value is preventing a wrong first path — a tool the model has
	// to search for before the first move will be skipped in favour of Bash.
	"challenge_fingerprint": true,
	// kali_exec opens the only Linux execution environment this install has. The
	// two elfstudy failures happened because the model never believed Linux was
	// reachable; a deferred tool reads as "probably not for me". It stays eager
	// and its schema stays in every CTF request.
	"kali_exec": true,
	// check_children is called at the exact moment the parent is deciding
	// whether to keep waiting on a child. Deferring it would cost a
	// SearchExtraTools round trip precisely when the decision is due, and the
	// engine nudges the parent to call it on a timer.
	// write_clue is the ONLY tool that writes the human-facing clue page. It was
	// deferrable, and the measured result across this entire install is ZERO
	// calls in 391 conversations while share_evidence (eager, for agents) ran
	// 942 times: the model simply never thinks to search for a tool whose
	// existence it is not reminded of, and the operator's clue pages are all
	// empty. Same failure mode as analyze_media. Writing the clue log is part of
	// doing the work, not a long-tail utility.
	"write_clue": true,
	"check_children": true,
	// consult_advisor is used at a decision point; a SearchExtraTools round trip
	// in front of it would usually mean the moment passes.
	"consult_advisor": true,
	// stop_child is the action half of check_children: a parent that can SEE a
	// child is stuck but must spend a SearchExtraTools round trip to find the way
	// to act on it will usually just keep waiting instead. Observed in a live run.
	"stop_child": true,
	"TodoWrite":  true,
	// access tools themselves
	"SearchExtraTools": true, "ExecuteExtraTool": true,
}

// droppedForCTF are tools that stay OUT of a CTF role's toolset entirely.
//
// Distinct from "deferred": a deferred tool is still callable (via the access
// tool) and still listed by name. A dropped tool is not offered at all, because
// it duplicates another one these roles already have and its schema is not free.
// The mapping states the substitute so the choice is auditable.
var droppedForCTF = map[string]string{
	"LS":        "用 Bash 的 ls",
	"Glob":      "用 Bash 的 ls / find",
	"Grep":      "用 Bash 的 rg / grep",
	"MultiEdit": "用 Write 重写整个文件",
}

// dropCtfTools removes the tools in droppedForCTF from a CTF role's toolset and
// reports what was removed, so the system prompt can name the substitute.
//
// Removing a tool is a stronger statement than deferring it: this says "you will
// never need this here". It is only safe for tools whose function is fully covered
// by another tool the agent already has, which is why the map pairs each with its
// replacement.
func dropCtfTools(tools []actool.CoreTool) (kept []actool.CoreTool, removed map[string]string) {
	if len(droppedForCTF) == 0 {
		return tools, nil
	}
	removed = map[string]string{}
	out := make([]actool.CoreTool, 0, len(tools))
	for _, t := range tools {
		if sub, ok := droppedForCTF[t.Name()]; ok {
			removed[t.Name()] = sub
			continue
		}
		out = append(out, t)
	}
	return out, removed
}

// droppedToolsNote renders the "these tools are gone, use X instead" paragraph for
// a CTF system prompt. Without it the model will occasionally try to call a tool
// it remembers from another context and waste a turn on the error.
func droppedToolsNote(removed map[string]string) string {
	if len(removed) == 0 {
		return ""
	}
	names := make([]string, 0, len(removed))
	for n := range removed {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("\n\n**本角色不提供的工具**（用已有工具替代，不要调用它们）：")
	for _, n := range names {
		b.WriteString(" " + n + " → " + removed[n] + "；")
	}
	return strings.TrimSuffix(b.String(), "；")
}

// deferrableToolsFor reports which of the GIVEN tools may have their schema
// withheld: anything not marked eager and not already dropped.
//
// It takes the tool list rather than deriving it from the role, because the
// authoritative set is whatever the run actually assembled (skills and MCP add
// tools; wiring gates some away). Deriving separately is how a tool ends up
// listed as deferrable but absent, or vice versa.
func deferrableToolsFor(tools []actool.CoreTool) map[string]bool {
	out := map[string]bool{}
	for _, t := range tools {
		name := t.Name()
		if eagerTools[name] {
			continue
		}
		if _, dropped := droppedForCTF[name]; dropped {
			continue
		}
		out[name] = true
	}
	return out
}

// ctfDeferredNames decides which of an agent's tools to withhold, given a token
// budget for the eager set.
//
// budget is a target, not a hard cap: it defers costliest-first until the eager
// set fits, but never defers an eagerTools member. 0 disables deferral entirely,
// which is the behaviour before this file existed and stays reachable for
// debugging.
func ctfDeferredNames(agentKey string, tools []actool.CoreTool, budget int) []string {
	if budget <= 0 {
		return nil
	}
	candidates := deferrableToolsFor(tools)
	if len(candidates) == 0 {
		return nil
	}
	// Cost of everything if nothing were deferred.
	// Then defer costliest-first until we are under budget.
	type cand struct {
		name string
		cost int
	}
	var list []cand
	for _, c := range TopToolSchemas(tools, 0) {
		if candidates[c.Name] {
			list = append(list, cand{c.Name, c.Tokens})
		}
	}
	total := EstimateToolSchemaTokens(tools)
	if total <= budget {
		return nil
	}
	var deferred []string
	for _, c := range list {
		if total <= budget {
			break
		}
		deferred = append(deferred, c.name)
		total -= c.cost
	}
	return deferred
}
