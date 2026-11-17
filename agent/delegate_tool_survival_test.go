package agent

import (
	"context"
	"encoding/json"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

// The measured failure: a triage run made 15 Bash calls and never delegated.
// delegate_agent is appended AFTER AugmentTools and then goes through
// dropCtfTools + ctfDeferredNames — if either removes it the model cannot delegate
// at all, and the only symptom is "it never calls sub-agents".
func TestDelegateAgentSurvivesFiltering(t *testing.T) {
	for _, key := range []string{"triage", "command", "solver", "writeup"} {
		base := defaultToolsExcept("Sleep")
		tools, def, cleanup := AugmentTools(context.Background(), key, base)
		defer cleanup()
		tools = append(tools, NewWebFetchTool())
		for _, tl := range CTFSessionTools(key) {
			tools = append(tools, GuardTool(tl))
		}
		tools = append(tools, delegationStub(), parallelDelegationStub())
		tools, dropped := dropCtfTools(tools)
		deferred := ctfDeferredNames(key, tools, 1800)
		def.Deferred = append(def.Deferred, deferred...)

		present := map[string]bool{}
		for _, tl := range tools {
			present[tl.Name()] = true
		}
		if _, gone := dropped["delegate_agent"]; gone {
			t.Errorf("%s: delegate_agent was DROPPED", key)
		}
		for _, d := range deferred {
			if d == "delegate_agent" || d == "delegate_agents" {
				t.Errorf("%s: %s was DEFERRED (schema withheld at a decision point)", key, d)
			}
		}
		if !present["delegate_agent"] {
			t.Errorf("%s: delegate_agent missing from the tool list", key)
		}
	}
}

func delegationStub() actool.CoreTool {
	return actool.Build(actool.Spec{
		Name:        "delegate_agent",
		Description: "delegate",
		Schema:      map[string]any{"type": "object", "properties": map[string]any{}},
		Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
			return actool.Text("ok"), nil
		},
	})
}

func parallelDelegationStub() actool.CoreTool {
	return actool.Build(actool.Spec{
		Name:        "delegate_agents",
		Description: "delegate parallel",
		Schema:      map[string]any{"type": "object", "properties": map[string]any{}},
		Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
			return actool.Text("ok"), nil
		},
	})
}
