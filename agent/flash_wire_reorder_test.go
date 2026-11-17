package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

// The reorder must produce a body that parses to exactly the same object, and
// must put `tools` strictly before `messages`.
func TestReorderToolsBeforeMessages(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],` +
		`"tools":[{"type":"function","function":{"name":"Bash","description":"d","parameters":{}}}],` +
		`"max_tokens":16,"stream":true}`

	got := string(reorderToolsBeforeMessages([]byte(body)))

	mti := strings.Index(got, `"tools":`)
	msi := strings.Index(got, `"messages":`)
	if mti < 0 || msi < 0 {
		t.Fatalf("members lost: %s", got)
	}
	if mti > msi {
		t.Fatalf("tools still after messages: %s", got)
	}
	if !strings.HasPrefix(got, `{"model":"m","tools":`) {
		t.Errorf("unexpected prefix: %s", got[:60])
	}

	// Semantics unchanged: the parsed object must equal the original's.
	var before, after map[string]any
	if err := json.Unmarshal([]byte(body), &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(got), &after); err != nil {
		t.Fatalf("reordered body is not valid JSON: %v\n%s", err, got)
	}
	bj, _ := json.Marshal(before)
	aj, _ := json.Marshal(after)
	if string(bj) != string(aj) {
		t.Fatalf("semantics changed\nbefore: %s\nafter:  %s", bj, aj)
	}
}

// The properties that make the cache work: the prefix up to and including the
// tools block must be identical between two requests whose messages differ in
// length. That is the whole point of the reorder.
func TestReorderGivesStablePrefixAcrossTurns(t *testing.T) {
	build := func(msgs string) string {
		return `{"model":"m","messages":[` + msgs + `],` +
			`"tools":[{"type":"function","function":{"name":"Bash","description":"` +
			strings.Repeat("x", 2000) + `","parameters":{}}}],` +
			`"max_tokens":16,"stream":true}`
	}
	one := reorderToolsBeforeMessages([]byte(build(`{"role":"user","content":"a"}`)))
	two := reorderToolsBeforeMessages([]byte(build(`{"role":"user","content":"a"},{"role":"assistant","content":"b"}`)))

	// Find where the tools block ends in the shorter request; everything up to
	// there must be a byte-identical prefix of the longer one.
	end := strings.Index(string(one), `],"messages":`)
	if end < 0 {
		t.Fatalf("could not locate the tools/messages boundary: %s", one)
	}
	if !strings.HasPrefix(string(two), string(one)[:end]) {
		t.Fatalf("prefix before messages is not stable across turns\none: %s\ntwo: %s", one, two)
	}
}

// Already-ordered bodies are returned byte-identical.
func TestReorderNoopWhenAlreadyOrdered(t *testing.T) {
	body := `{"model":"m","tools":[],"messages":[{"role":"user","content":"a"}],"stream":true}`
	if got := string(reorderToolsBeforeMessages([]byte(body))); got != body {
		t.Fatalf("expected no change\nwant: %s\ngot:  %s", body, got)
	}
}

// Missing members, or a non-object, must be left alone.
func TestReorderHandlesMissingMembers(t *testing.T) {
	cases := []string{
		`{"model":"m","messages":[{"role":"user","content":"a"}],"stream":true}`,
		`{"model":"m","tools":[],"stream":true}`,
		`not json at all`,
		``,
	}
	for _, c := range cases {
		if got := string(reorderToolsBeforeMessages([]byte(c))); got != c {
			t.Errorf("input %q should be untouched, got %q", c, got)
		}
	}
}

// A "messages" that appears inside a string (or a nested object) must not be
// mistaken for the top-level member.
func TestReorderIgnoresNestedMentions(t *testing.T) {
	body := `{"model":"m","meta":{"note":"contains \"messages\": and \"tools\":"},` +
		`"messages":[{"role":"user","content":"hi"}],` +
		`"tools":[{"type":"function","function":{"name":"Bash","description":"d","parameters":{}}}],` +
		`"stream":true}`
	got := string(reorderToolsBeforeMessages([]byte(body)))
	if strings.Index(got, `"tools":`) > strings.Index(got, `],"messages":[`) {
		t.Fatalf("top-level members not reordered correctly: %s", got)
	}
	var check map[string]any
	if err := json.Unmarshal([]byte(got), &check); err != nil {
		t.Fatalf("invalid JSON after reorder: %v", err)
	}
}
