package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/intercept"
)

// recordOutputSize turns output-size history into a visible line. A size
// outlier across similar probes is the clue (measured: a 387-byte mode output
// among 1435/2320/3516-byte siblings went unnoticed for an entire run).
func TestRecordOutputSizeFlagsOutlier(t *testing.T) {
	ctx := intercept.WithConvID(context.Background(), 990001)
	// Isolated session id, and clear any state left by a previous run.
	kaliSizes.mu.Lock()
	delete(kaliSizes.sizes, 990001)
	delete(kaliSizes.labels, 990001)
	kaliSizes.mu.Unlock()

	if line := recordOutputSize(ctx, "probe one", 1435); line != "" {
		t.Errorf("first observation must stay silent, got %q", line)
	}
	if line := recordOutputSize(ctx, "probe two", 2320); line == "" {
		t.Error("second observation must start rendering history")
	}
	line := recordOutputSize(ctx, "probe small", 387)
	if line == "" {
		t.Fatal("third observation must render history")
	}
	if !strings.Contains(line, "最小，值得追问") {
		t.Errorf("the 387B outlier among 1435/2320 must be flagged: %s", line)
	}
	// The current call is the outlier here, so it carries both tags.
	if !strings.Contains(line, "本次") {
		t.Errorf("the current call must be tagged: %s", line)
	}
}

// The ledger is keyed by conversation id, so two sessions must not see each
// other's probes; and a session with no conv id in its context shares key 0,
// which must still work (never panic, still records).
func TestRecordOutputSizeIsolatedPerConversation(t *testing.T) {
	cA := intercept.WithConvID(context.Background(), 990002)
	cB := intercept.WithConvID(context.Background(), 990003)
	cNone := context.Background()

	kaliSizes.mu.Lock()
	delete(kaliSizes.sizes, 990002)
	delete(kaliSizes.sizes, 990003)
	delete(kaliSizes.labels, 990002)
	delete(kaliSizes.labels, 990003)
	kaliSizes.mu.Unlock()

	recordOutputSize(cA, "A1", 1000)
	recordOutputSize(cB, "B1", 5000)
	line := recordOutputSize(cA, "A2", 2000)
	if !strings.Contains(line, "A1") || !strings.Contains(line, "A2") {
		t.Errorf("session A's history must only contain its own probes: %s", line)
	}
	if strings.Contains(line, "B1") {
		t.Errorf("session B's probe leaked into A's history: %s", line)
	}
	recordOutputSize(cNone, "none", 700)
	recordOutputSize(cNone, "none", 700)
	if rec := recordOutputSize(cNone, "none", 700); rec == "" {
		t.Error("zero conv id (no context) must still record, not panic")
	}
}

// Only the most recent 10 entries are kept, so the flag always compares against
// a bounded window.
func TestRecordOutputSizeKeepsLast10(t *testing.T) {
	ctx := intercept.WithConvID(context.Background(), 990004)
	kaliSizes.mu.Lock()
	delete(kaliSizes.sizes, 990004)
	delete(kaliSizes.labels, 990004)
	kaliSizes.mu.Unlock()

	for i := 0; i < 15; i++ {
		recordOutputSize(ctx, "p", 1000+i*100)
	}
	kaliSizes.mu.Lock()
	n := len(kaliSizes.sizes[990004])
	kaliSizes.mu.Unlock()
	if n != 10 {
		t.Errorf("ledger must hold at most 10 entries, has %d", n)
	}
}
