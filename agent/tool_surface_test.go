package agent

import (
	"context"
	"testing"

	"github.com/Autumn-27/artex/advisor"
)

// Solver must be able to reach the vision model, the judgement model, and its
// own children. "It never calls them" has two possible causes: the model chooses
// not to, or the tools are not in the list at all. This separates them.
func TestSolverToolSurface(t *testing.T) {
	t.Logf("visionEnabled=%v advisorEnabled=%v", visionEnabled(), advisor.Enabled())

	base := defaultToolsExcept("Sleep")
	tools, _, cleanup := AugmentTools(context.Background(), "solver", base)
	defer cleanup()
	for _, tl := range CTFSessionTools("solver") {
		tools = append(tools, tl)
	}
	tools, _ = dropCtfTools(tools)

	names := map[string]bool{}
	for _, tl := range tools {
		names[tl.Name()] = true
	}
	for _, want := range []string{"analyze_media", "consult_advisor", "delegate_agent", "check_children", "verify_flag"} {
		t.Logf("  %-18s present=%v", want, names[want])
	}
	// These two are CONDITIONALLY registered (vision/advisor configured), and the
	// test binary does not wire the resolvers, so absence here proves nothing about
	// production. What must hold unconditionally: neither is dropped or deferred —
	// that is what made them unreachable in real runs.
	for _, name := range []string{"analyze_media", "consult_advisor"} {
		if _, dropped := droppedForCTF[name]; dropped {
			t.Errorf("%s must never be dropped", name)
		}
		if !eagerTools[name] {
			t.Errorf("%s must be eager when present", name)
		}
	}
}
