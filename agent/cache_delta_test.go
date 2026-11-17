package agent

import (
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// The [cache] log must report the CALL's own hit rate, not the session average.
//
// norma's KindUsage carries l.usage, which is accumulated across turns
// (harness/query.go: l.usage.Add(...)). Logging cache/input straight off it
// prints a running average whose denominator only ever grows — a session whose
// recent calls are all at 98% still reads as a catastrophic 20%. That misreading
// cost a whole investigation, so the delta is pinned here.
func TestCacheCallDelta(t *testing.T) {
	// Three calls in one session: 8k cold, then two warm ones.
	snapshots := []llm.Usage{
		{InputTokens: 8000, CacheReadTokens: 2000},
		{InputTokens: 17000, CacheReadTokens: 9000},  // this call: in 9000, cached 7000
		{InputTokens: 26000, CacheReadTokens: 18000}, // this call: in 9000, cached 9000
	}
	var prev llm.Usage
	var gotIn, gotCached []int
	for _, cur := range snapshots {
		in, cached, ok := cacheCallDelta(prev, cur)
		if ok {
			gotIn = append(gotIn, in)
			gotCached = append(gotCached, cached)
		}
		prev = cur
	}
	wantIn := []int{8000, 9000, 9000}
	wantCached := []int{2000, 7000, 9000}
	for i := range wantIn {
		if gotIn[i] != wantIn[i] || gotCached[i] != wantCached[i] {
			t.Errorf("call %d: got in=%d cached=%d, want in=%d cached=%d",
				i, gotIn[i], gotCached[i], wantIn[i], wantCached[i])
		}
	}

	// The last two calls are 77.8% and 100% — NOT the 18,000/26,000 = 69% a naive
	// cumulative read would print.
	if r := float64(gotCached[1]) / float64(gotIn[1]); r < 0.77 {
		t.Errorf("second call hit rate %0.1f%%, want ~77.8%%", r*100)
	}
	if r := float64(gotCached[2]) / float64(gotIn[2]); r != 1 {
		t.Errorf("third call hit rate %0.1f%%, want 100%%", r*100)
	}
}

// A snapshot that did not advance yields no log line.
func TestCacheCallDeltaIgnoresStalls(t *testing.T) {
	prev := llm.Usage{InputTokens: 5000, CacheReadTokens: 4000}
	if _, _, ok := cacheCallDelta(prev, prev); ok {
		t.Error("an unchanged snapshot must not report a delta")
	}
	// A shrinking snapshot (gateway reset / compaction replay) also reports nothing.
	smaller := llm.Usage{InputTokens: 1000, CacheReadTokens: 500}
	if _, _, ok := cacheCallDelta(prev, smaller); ok {
		t.Error("a shrinking snapshot must not report a delta")
	}
}

// A gateway that reports a cached count ABOVE the input it belongs to must clamp
// to the input, so the log never prints a hit rate over 100%.
func TestCacheCallDeltaClampsOverReport(t *testing.T) {
	prev := llm.Usage{InputTokens: 1000, CacheReadTokens: 500}
	cur := llm.Usage{InputTokens: 2000, CacheReadTokens: 9000} // cached grew more than input
	in, cached, ok := cacheCallDelta(prev, cur)
	if !ok {
		t.Fatal("input advanced, so a delta should be reported")
	}
	if cached != in {
		t.Errorf("cached clamped to %d, want %d (== in)", cached, in)
	}
	if r := float64(cached) / float64(in); r > 1 {
		t.Errorf("hit rate %.2f exceeds 100%%", r)
	}
}

// A gateway that reports a cached count BELOW the previous snapshot must clamp to
// zero rather than emit a negative hit rate.
func TestCacheCallDeltaClampsNegative(t *testing.T) {
	prev := llm.Usage{InputTokens: 5000, CacheReadTokens: 4000}
	cur := llm.Usage{InputTokens: 6000, CacheReadTokens: 100} // cached went backwards
	in, cached, ok := cacheCallDelta(prev, cur)
	if !ok {
		t.Fatal("input advanced, so a delta should be reported")
	}
	if cached != 0 {
		t.Errorf("cached clamped to %d, want 0", cached)
	}
	if in != 1000 {
		t.Errorf("in = %d, want 1000", in)
	}
}
