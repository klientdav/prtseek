package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// firstNonEmpty trims the result payload to the JSON body.
func firstNonEmpty(s string) string { return strings.TrimSpace(s) }

func TestExtractFlagFromText(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"flag是 flag{S3cr3t_0f_cM6}", "flag{S3cr3t_0f_cM6}"},
		{"DASCTF{hello_world}", "DASCTF{hello_world}"},
		{"格式：flag{...}", ""}, // placeholder skipped
		{"flag{xxxx}", ""},   // all-same-char ≤6 skipped
		{"flag{ ", ""},       // empty body
		{"no flag here", ""},
		{"qwb{c0rrect_4nswer}", "qwb{c0rrect_4nswer}"},
	}
	for _, c := range cases {
		got := extractFlagFromText(c.in)
		if got != c.want {
			t.Errorf("extractFlagFromText(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestIsFlagPlaceholder(t *testing.T) {
	yes := []string{"flag{...}", "flag{xxx}", "flag{}", "flag{   }", "flag{aaaaaa}", "flag{示例}", "nope"}
	no := []string{"flag{S3cr3t}", "qwb{a1b2c3d4e5f6}"}
	for _, f := range yes {
		if !isFlagPlaceholder(f) {
			t.Errorf("isFlagPlaceholder(%q) = false, want true", f)
		}
	}
	for _, f := range no {
		if isFlagPlaceholder(f) {
			t.Errorf("isFlagPlaceholder(%q) = true, want false", f)
		}
	}
}

func TestAllWordChars(t *testing.T) {
	if !allWordChars("DASCTF") || !allWordChars("qwb") || !allWordChars("flag_2") {
		t.Error("valid prefixes rejected")
	}
	if allWordChars("") || allWordChars("flag-x") || allWordChars("fl ag") {
		t.Error("invalid prefixes accepted")
	}
}

func TestFlagFormatShape(t *testing.T) {
	// mirror the formatOK logic from verifyFlag for a couple of boundary cases
	check := func(flag string) bool {
		open := strings.Index(flag, "{")
		return open > 0 && open < len(flag)-2 &&
			strings.HasSuffix(flag, "}") &&
			!strings.ContainsAny(flag, "\r\n") &&
			strings.Count(flag, "{") == 1 && strings.Count(flag, "}") == 1 &&
			allWordChars(flag[:open])
	}
	if !check("flag{a}") || !check("DASCTF{some_body}") {
		t.Error("valid flags rejected")
	}
	if check("{no_prefix}") || check("flag{}") || check("flag{a}{b}") || check("flag{a") {
		t.Error("invalid flags accepted")
	}
}

// A well-shaped string with no known flag to compare against is a CANDIDATE, not
// a verified answer.
//
// The failure this pins: verify_flag used to return verified=true for any
// `prefix{...}` shape when the task carried no known flag. The engine's
// solved-flag gate keys on that field, so the model stopped solving the moment it
// produced anything shape-correct — and in this build's own activity log the same
// guessed string was then submitted to three different challenges.
func TestVerifyFlagWithoutKnownFlagIsCandidateNotVerified(t *testing.T) {
	tool := tNewFlagVerifier()
	out, _ := tool.Call(context.Background(), json.RawMessage(`{"flag":"flag{guess_1234}","source":"test"}`), nil)
	var res struct {
		Verified bool   `json:"verified"`
		FormatOK bool   `json:"format_ok"`
		Status   string `json:"status"`
	}
	body := firstNonEmpty(out.Flatten())
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatalf("unmarshal %q: %v", body, err)
	}
	if !res.FormatOK {
		t.Error("format_ok should be true for a well-shaped flag")
	}
	if res.Verified {
		t.Error("a shape-correct guess with no known flag must NOT be verified=true")
	}
	if res.Status != "candidate" {
		t.Errorf("status = %q, want candidate", res.Status)
	}
}

// A malformed string is neither verified nor a candidate.
func TestVerifyFlagMalformedIsInvalid(t *testing.T) {
	tool := tNewFlagVerifier()
	out, _ := tool.Call(context.Background(), json.RawMessage(`{"flag":"not-a-flag"}`), nil)
	var res struct {
		Verified bool   `json:"verified"`
		Status   string `json:"status"`
	}
	if err := json.Unmarshal([]byte(firstNonEmpty(out.Flatten())), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if res.Verified || res.Status != "invalid" {
		t.Errorf("got verified=%v status=%q, want false/invalid", res.Verified, res.Status)
	}
}

func TestVerifyFlagMismatchDoesNotDiscloseExpectedAnswer(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "verify.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	id, err := d.CreateExploration("test", "verify an answer")
	if err != nil {
		t.Fatal(err)
	}
	ts := d.Exploration(id)
	const expected = "flag{fixture_expected_answer}"
	if _, err := ts.AddNode(db.KindGoal, map[string]any{"summary": expected}, 0, "open", "test", nil); err != nil {
		t.Fatal(err)
	}
	tool := (&ToolSet{ts: ts, worker: "test"}).verifyFlag()
	call := func(flag string) (string, bool, string) {
		t.Helper()
		in, err := json.Marshal(map[string]string{"flag": flag})
		if err != nil {
			t.Fatal(err)
		}
		out, err := tool.Call(t.Context(), in, nil)
		if err != nil {
			t.Fatal(err)
		}
		body := out.Flatten()
		var res struct {
			Verified bool   `json:"verified"`
			Status   string `json:"status"`
		}
		if err := json.Unmarshal([]byte(body), &res); err != nil {
			t.Fatal(err)
		}
		return body, res.Verified, res.Status
	}

	body, verified, status := call("flag{fixture_wrong_answer}")
	if verified || status != "candidate" {
		t.Fatalf("got verified=%t status=%q, want false/candidate", verified, status)
	}
	if strings.Contains(body, expected) {
		t.Error("mismatch response disclosed the expected answer")
	}
	facts, err := ts.ListByKind(db.KindFact, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 {
		t.Fatalf("got %d facts, want one verification record", len(facts))
	}
	if strings.Contains(string(facts[0].Payload), expected) {
		t.Error("persisted mismatch record disclosed the expected answer")
	}
	if _, verified, status := call(expected); !verified || status != "verified" {
		t.Errorf("exact match: got verified=%t status=%q, want true/verified", verified, status)
	}
}
