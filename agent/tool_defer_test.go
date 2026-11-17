package agent

import (
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

// ctfTools builds the CTF toolset deterministically. It does NOT use
// CTFSessionTools: that list is gated on process-wide wiring (vision/lessons), so
// in a test binary it can be empty and the assertions below would be vacuous.
func ctfTools(_ string) []actool.CoreTool {
	tools := actool.DefaultTools()
	tools = append(tools,
		NewWebFetchTool(),
		tNewHypothesisLedger(),
		tNewFlagVerifier(),
		tNewShareEvidence(),
		tNewReadSharedEvidence(),
		tNewAnalyzeMedia(),
		tNewWriteClue(),
		tNewSessionNote(),
		tNewInspectBinary(),
	)
	return tools
}

// Budget 0 disables deferral entirely — the pre-existing behaviour stays reachable.
func TestDeferDisabledAtZeroBudget(t *testing.T) {
	if names := ctfDeferredNames("solver", ctfTools("solver"), 0); len(names) != 0 {
		t.Errorf("budget 0 must defer nothing, got %v", names)
	}
}

// A tight budget must defer enough to get under it WHEN that is possible.
//
// The eager floor (Bash/Read/Write plus the decision tools) is ~2k tokens and is
// not negotiable, so a budget below that cannot be met by deferral alone. The
// contract is therefore: defer every deferrable candidate, then the remainder is
// whatever it is. Over-deferring past that point would break the run.
func TestDeferMeetsBudget(t *testing.T) {
	// Mirror the real run: drop first, then defer. Without the drop step the
	// arithmetic starts from a toolset the agent never sees.
	tools, _ := dropCtfTools(ctfTools("solver"))
	before := EstimateToolSchemaTokens(tools)
	// A budget above the eager floor (1741) but below the full set (3842).
	// Budget just under the eager floor + deferrable sum, so deferral must act.
	target := EstimateToolSchemaTokens(tools) - 200
	names := ctfDeferredNames("solver", tools, target)
	if len(names) == 0 {
		t.Fatal("a tight budget should defer something")
	}
	deferredCost := 0
	for _, c := range TopToolSchemas(tools, 0) {
		for _, n := range names {
			if c.Name == n {
				deferredCost += c.Tokens
			}
		}
	}
	after := before - deferredCost
	if after > target {
		t.Errorf("eager set still %d tokens after deferring %v (budget target)", after, names)
	}
}

// Below the eager floor, deferral must stop rather than keep going: every
// deferrable tool is withheld and the eager set is left intact.
func TestDeferStopsAtEagerFloor(t *testing.T) {
	tools := ctfTools("solver")
	names := ctfDeferredNames("solver", tools, 1) // impossible budget
	candidates := deferrableToolsFor(tools)
	if len(names) != len(candidates) {
		t.Errorf("expected all %d candidates deferred, got %d", len(candidates), len(names))
	}
	for _, n := range names {
		if eagerTools[n] {
			t.Errorf("eager tool %s was deferred", n)
		}
	}
}

// Eager tools must never be deferred, whatever the budget.
func TestDeferNeverDropsEagerTools(t *testing.T) {
	tools := ctfTools("solver")
	names := ctfDeferredNames("solver", tools, 1) // absurdly tight
	for _, n := range names {
		if eagerTools[n] {
			t.Errorf("%s is eager and must never be deferred", n)
		}
	}
	// The core decisions must survive even at budget 1.
	for _, must := range []string{"verify_flag", "hypothesis_ledger", "delegate_agent"} {
		for _, n := range names {
			if n == must {
				t.Errorf("%s must stay eager", must)
			}
		}
	}
}

// A generous budget defers nothing.
func TestDeferNoopWithinBudget(t *testing.T) {
	tools := ctfTools("solver")
	if names := ctfDeferredNames("solver", tools, 999999); len(names) != 0 {
		t.Errorf("nothing should be deferred under a huge budget, got %v", names)
	}
}

// Deferral targets the costliest candidates first, so a small deferral buys the
// most tokens.
func TestDeferPrefersCostliest(t *testing.T) {
	tools := ctfTools("solver")
	names := ctfDeferredNames("solver", tools, 2800)
	if len(names) == 0 {
		t.Skip("budget already met")
	}
	costs := map[string]int{}
	for _, c := range TopToolSchemas(tools, 0) {
		costs[c.Name] = c.Tokens
	}
	// Every deferred tool should be at least as costly as the cheapest candidate
	// left eager among deferrable ones.
	minDeferred := 1 << 30
	for _, n := range names {
		if costs[n] < minDeferred {
			minDeferred = costs[n]
		}
	}
	candidates := deferrableToolsFor(tools)
	for _, c := range TopToolSchemas(tools, 0) {
		if !candidates[c.Name] {
			continue
		}
		eager := true
		for _, n := range names {
			if n == c.Name {
				eager = false
			}
		}
		if eager && c.Tokens > minDeferred {
			t.Errorf("%s (%d tokens) left eager while a cheaper tool was deferred", c.Name, c.Tokens)
		}
	}
}

// The catalogue must name what was withheld, so the model knows it exists.
func TestDeferredBlockNamesTools(t *testing.T) {
	block := actool.RenderDeferredToolsBlock([]string{"analyze_media", "write_clue"})
	for _, want := range []string{"analyze_media", "write_clue", actool.SearchExtraToolsName, actool.ExecuteExtraToolName} {
		if !strings.Contains(block, want) {
			t.Errorf("deferred block missing %q:\n%s", want, block)
		}
	}
}
