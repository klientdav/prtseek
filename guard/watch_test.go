package guard

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func bashInput(cmd string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"command": cmd})
	return b
}

func TestWatchBlocksStalledRepeats(t *testing.T) {
	w := newProgressWatch()
	ctx := context.Background()
	in := bashInput("tesseract shot.png -")
	res := json.RawMessage(`{"stdout":"Made in China\nCopyright 2024"}`)

	// First call records the fingerprint (counts as the baseline). limit=3 means
	// calls 2..4 are the no-increment repeats; the 5th is blocked.
	if block, _ := w.preCheck(ctx, "s1", "Bash", in); block {
		t.Fatal("baseline call must not be blocked")
	}
	w.postCheck(ctx, "s1", "Bash", in, res, false)
	for i := 0; i < 3; i++ {
		w.preCheck(ctx, "s1", "Bash", in)
		w.postCheck(ctx, "s1", "Bash", in, res, false)
	}
	block, msg := w.preCheck(ctx, "s1", "Bash", in)
	if !block {
		t.Fatal("call after 3 no-increment repeats should be blocked")
	}
	if !strings.Contains(msg, "停滞检测") || !strings.Contains(msg, "analyze_media") {
		t.Errorf("block message missing redirect guidance: %s", msg)
	}
	// The redirect must not send the agent hunting for someone else's writeup.
	if strings.Contains(msg, "web_search") {
		t.Error("stall redirect must not suggest a web_search for the challenge itself")
	}
}

func TestWatchResetsOnNewEvidence(t *testing.T) {
	w := newProgressWatch()
	ctx := context.Background()
	in := bashInput("python3 solve.py")

	// two identical (no-increment) then a NEW result resets the streak
	w.preCheck(ctx, "s2", "Bash", in)
	w.postCheck(ctx, "s2", "Bash", in, json.RawMessage(`{"o":"same"}`), false)
	w.preCheck(ctx, "s2", "Bash", in)
	w.postCheck(ctx, "s2", "Bash", in, json.RawMessage(`{"o":"same"}`), false)
	w.preCheck(ctx, "s2", "Bash", in)
	w.postCheck(ctx, "s2", "Bash", in, json.RawMessage(`{"o":"NEW partial answer"}`), false)

	// streak reset → next call allowed
	if block, _ := w.preCheck(ctx, "s2", "Bash", in); block {
		t.Fatal("a call that produced new evidence must reset the stall streak")
	}
}

func TestWatchExemptTools(t *testing.T) {
	w := newProgressWatch()
	ctx := context.Background()
	in := json.RawMessage(`{"path":"x"}`)
	for i := 0; i < 10; i++ {
		if block, _ := w.preCheck(ctx, "s3", "hypothesis_ledger", in); block {
			t.Fatal("control tools must never be blocked by the stall watch")
		}
	}
}

func TestWatchErrorCountsAsNoProgress(t *testing.T) {
	w := newProgressWatch()
	ctx := context.Background()
	in := bashInput("curl http://dead")
	// baseline call (first) then 3 failing repeats
	w.preCheck(ctx, "s4", "Bash", in)
	w.postCheck(ctx, "s4", "Bash", in, json.RawMessage(`err`), true)
	for i := 0; i < 3; i++ {
		w.preCheck(ctx, "s4", "Bash", in)
		w.postCheck(ctx, "s4", "Bash", in, json.RawMessage(`err`), true)
	}
	if block, _ := w.preCheck(ctx, "s4", "Bash", in); !block {
		t.Fatal("repeated failing calls must be blocked")
	}
}

func TestWatchCosmeticArgsCollide(t *testing.T) {
	a, _ := json.Marshal(map[string]any{"command": "tesseract a.png -", "timeout_ms": 120000})
	b, _ := json.Marshal(map[string]any{"command": "tesseract a.png -", "timeout_ms": 300000})
	sa, _ := signatureOf("Bash", a)
	sb, _ := signatureOf("Bash", b)
	if sa != sb {
		t.Error("timeout_ms must not change the signature")
	}
}

func TestWatchSessionsIsolated(t *testing.T) {
	w := newProgressWatch()
	ctx := context.Background()
	in := bashInput("same")
	for i := 0; i < 3; i++ {
		w.preCheck(ctx, "A", "Bash", in)
		w.postCheck(ctx, "A", "Bash", in, json.RawMessage(`{"x":1}`), false)
	}
	if block, _ := w.preCheck(ctx, "B", "Bash", in); block {
		t.Fatal("a different session must not inherit another session's stall")
	}
}
