package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/compaction"
	"github.com/Autumn-27/norma/llm"
)

// The context panel shows CompactTriggerTokens(window) as the line the run will
// be summarized at. It must be the EARLIEST trigger the SDK actually fires on —
// norma compacts at `auto` OR predictively, and the predictive one comes first
// at every realistic window. This test pins our number to observed behaviour.
func TestCompactTriggerMatchesSDK(t *testing.T) {
	for _, window := range []int{32000, 64000, 128000, 200000, 500000, 1000000} {
		got := CompactTriggerTokens(window)
		sdk := sdkTriggersAt(t, window)
		if got != sdk {
			t.Errorf("window %d: CompactTriggerTokens=%d, SDK compacts at %d", window, got, sdk)
		}
	}
}

// sdkTriggersAt binary-searches the prompt size at which the SDK's Compactor.Pre
// actually summarizes, using a summarizer that records whether it ran.
func sdkTriggersAt(t *testing.T, window int) int {
	t.Helper()
	summarized := false
	c := compaction.New(compaction.Config{ContextWindow: window}, func(ctx context.Context, msgs []llm.Message) (string, error) {
		summarized = true
		return "summary", nil
	})
	// Build a history long enough that autoCompact has something to summarize,
	// then measure via lastInputTokens (the accurate path the SDK prefers).
	msgs := make([]llm.Message, 0, 20)
	for i := 0; i < 20; i++ {
		msgs = append(msgs, llm.UserText("filler "+strings.Repeat("x", 200)))
		msgs = append(msgs, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("ack " + strings.Repeat("y", 200))}})
	}
	triggers := func(tokens int) bool {
		summarized = false
		c.Pre(context.Background(), msgs, tokens)
		return summarized
	}
	lo, hi := 0, window
	if !triggers(hi) {
		t.Fatalf("window %d: SDK never compacted even at full window", window)
	}
	for lo < hi {
		mid := (lo + hi) / 2
		if triggers(mid) {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}
