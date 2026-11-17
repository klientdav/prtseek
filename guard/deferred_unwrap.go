package guard

import "encoding/json"

// unwrapDeferredTool maps the always-loaded ExecuteExtraTool call back to the
// real tool it invoked (and that tool's params).
//
// The deferred-tool mechanism withholds schemas, not behaviour: when the agent
// calls analyze_media through ExecuteExtraTool, the engine sees only
// "ExecuteExtraTool". Every gate that keys on the tool NAME would then be blind
// to exactly the calls it cares about — measured: the modality gate never saw a
// single analyze_media call under the deferred path.
func unwrapDeferredTool(tool string, input json.RawMessage) (string, json.RawMessage) {
	if tool != "ExecuteExtraTool" || len(input) == 0 {
		return tool, input
	}
	var args struct {
		ToolName string          `json:"tool_name"`
		Params   json.RawMessage `json:"params"`
	}
	if json.Unmarshal(input, &args) != nil || args.ToolName == "" {
		return tool, input
	}
	if len(args.Params) == 0 {
		args.Params = json.RawMessage("{}")
	}
	return args.ToolName, args.Params
}
