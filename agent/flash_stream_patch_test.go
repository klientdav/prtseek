package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

// patchFlashReasoning must rewrite reasoning_content WITHOUT touching anything
// else in the request body.
//
// The regression this guards: the previous implementation unmarshalled the whole
// body into a map and marshalled it back. Go marshals maps in key-sorted order,
// while norma builds the body from a struct in declaration order, so a single
// field edit reordered every key and changed the bytes from position 0. Prompt
// caches are prefix-based, so that turned a 98% hit rate into a flat +2176 per
// call (system prompt only) while the input grew 10-60k per turn.
func TestPatchFlashReasoningPreservesByteOrder(t *testing.T) {
	// Same field order norma's oaReq struct produces.
	body := `{"model":"m","messages":[` +
		`{"role":"system","content":"sys"},` +
		`{"role":"assistant","reasoning_content":"(reasoning elided by context compaction)","content":"","tool_calls":[{"id":"a","type":"function","function":{"name":"Bash","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"a","content":"ok"}` +
		`],"tools":[{"type":"function","function":{"name":"Bash","description":"d","parameters":{}}}],"max_tokens":16,"stream":true,"stream_options":{"include_usage":true}}`

	patched := patchFlashReasoning([]byte(body))

	var before, after map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(patched, &after); err != nil {
		t.Fatalf("patched body is not valid JSON: %v\n%s", err, patched)
	}

	// 1. The reasoning field is the only thing that changed.
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(after["messages"], &msgs); err != nil {
		t.Fatal(err)
	}
	var rc string
	_ = json.Unmarshal(msgs[1]["reasoning_content"], &rc)
	if rc != "" {
		t.Errorf("placeholder should have been cleared, got %q", rc)
	}

	// 2. Every other byte is identical except that one value.
	restBefore := strings.Replace(body, `"(reasoning elided by context compaction)"`, `""`, 1)
	if string(patched) != restBefore {
		t.Fatalf("patch changed more than the reasoning value\nwant: %s\ngot:  %s", restBefore, patched)
	}

	// 3. Key ORDER is untouched — the property the cache depends on.
	if !strings.HasPrefix(string(patched), `{"model":"m","messages":[`) {
		t.Errorf("top-level key order changed: %s", patched[:80])
	}
	if !strings.Contains(string(patched), `],"tools":[{"type":"function"`) {
		t.Errorf("tools position changed: %s", patched)
	}
}

// A tool-call turn with no reasoning_content at all gets the field injected,
// again without disturbing the surrounding bytes.
func TestPatchFlashReasoningInjectsMissingField(t *testing.T) {
	body := `{"model":"m","messages":[` +
		`{"role":"assistant","content":"","tool_calls":[{"id":"a","type":"function","function":{"name":"Bash","arguments":"{}"}}]}` +
		`],"max_tokens":16,"stream":true}`

	patched := string(patchFlashReasoning([]byte(body)))
	want := `{"role":"assistant","reasoning_content":"","content":""`
	if !strings.Contains(patched, want) {
		t.Fatalf("expected the field injected right after role:\nwant substring: %s\ngot: %s", want, patched)
	}
	if !strings.HasPrefix(patched, `{"model":"m","messages":[`) {
		t.Errorf("top-level key order changed: %s", patched)
	}
	var check map[string]any
	if err := json.Unmarshal([]byte(patched), &check); err != nil {
		t.Fatalf("patched body is not valid JSON: %v", err)
	}
}

// Nothing to do → the input comes back byte-identical (not merely equivalent).
func TestPatchFlashReasoningNoopKeepsBytes(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"assistant","reasoning_content":"real thinking","content":"","tool_calls":[{"id":"a","type":"function","function":{"name":"Bash","arguments":"{}"}}]}],"max_tokens":16,"stream":true}`
	if got := string(patchFlashReasoning([]byte(body))); got != body {
		t.Fatalf("body was modified when nothing needed patching\nwant: %s\ngot:  %s", body, got)
	}
}

// User and system turns are never touched.
func TestPatchFlashReasoningLeavesNonToolTurns(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"}],"max_tokens":16,"stream":true}`
	if got := string(patchFlashReasoning([]byte(body))); got != body {
		t.Fatalf("non-tool turns must be left alone\nwant: %s\ngot:  %s", body, got)
	}
}
