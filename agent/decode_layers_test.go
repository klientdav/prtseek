package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func dlRun(t *testing.T, input string) (map[string]any, []map[string]any) {
	t.Helper()
	in, _ := json.Marshal(map[string]any{"input": input})
	res, err := tNewDecodeLayers().Call(context.Background(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("tool error: %s", res.Flatten())
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil {
		t.Fatal(err)
	}
	var cands []map[string]any
	if raw, ok := out["candidates"].([]any); ok {
		for _, c := range raw {
			cands = append(cands, c.(map[string]any))
		}
	}
	return out, cands
}

func findMethod(cands []map[string]any, method string) map[string]any {
	for _, c := range cands {
		if c["method"] == method {
			return c
		}
	}
	return nil
}

// The common encodings a Misc challenge uses, each decoded in one call.
func TestDecodeLayersCommonEncodings(t *testing.T) {
	cases := []struct {
		in     string
		method string
		want   string
	}{
		{"ZmxhZ3toM2xsb30=", "base64", "flag{h3llo}"},
		{"666c61677b6865787d", "hex", "flag{hex}"},
		{"flag%7Burl%7D", "url", "flag{url}"},
		{"synt{ebg}", "rot13", "flag{rot}"},
		{"01100110011011000110000101100111", "binary", "flag"},
		{"102 108 97 103", "decimal-bytes", "flag"},
		{"... --- ...", "morse", "SOS"},
	}
	for _, c := range cases {
		_, cands := dlRun(t, c.in)
		m := findMethod(cands, c.method)
		if m == nil {
			t.Errorf("%q: %s not among candidates", c.in, c.method)
			continue
		}
		if !strings.Contains(m["result"].(string), c.want) {
			t.Errorf("%q: %s gave %q, want %q", c.in, c.method, m["result"], c.want)
		}
	}
}

// A decode that yields a flag must be marked likely so the agent looks there first.
func TestDecodeLayersMarksLikely(t *testing.T) {
	_, cands := dlRun(t, "ZmxhZ3toM2xsb30=")
	m := findMethod(cands, "base64")
	if m == nil || m["likely"] != true {
		t.Errorf("base64 of a flag must be likely: %v", m)
	}
}

// A reversed list of numbers must not be presented as a decoded payload — that is
// the kind of false positive that sends an agent down a dead end.
func TestDecodeLayersRejectsNumericFalsePositive(t *testing.T) {
	_, cands := dlRun(t, "102 108 97 103")
	if m := findMethod(cands, "reverse"); m != nil && m["likely"] == true {
		t.Errorf("reversed digits must not be likely: %v", m)
	}
	// ...while the decimal-bytes reading IS present with the right answer.
	m := findMethod(cands, "decimal-bytes")
	if m == nil || m["result"] != "flag" {
		t.Errorf("decimal-bytes should decode to 'flag': %v", m)
	}
}

func TestDecodeLayersEmptyInput(t *testing.T) {
	in, _ := json.Marshal(map[string]any{})
	res, _ := tNewDecodeLayers().Call(context.Background(), in, nil)
	if !res.IsError {
		t.Error("empty input must be rejected")
	}
}

// Plain prose must not produce a pile of bogus candidates.
func TestDecodeLayersPlainText(t *testing.T) {
	_, cands := dlRun(t, "the quick brown fox jumps over the lazy dog")
	for _, c := range cands {
		if c["likely"] == true {
			t.Errorf("plain prose produced a likely candidate: %v", c)
		}
	}
}
