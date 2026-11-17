package agent

import "github.com/Autumn-27/norma/llm"

// Capping the reasoning_content that gets replayed to the model.
//
// WHY. Every request re-sends the whole history, and on this workload the
// assistant turns' reasoning_content is about half of it — 50% on average across
// recorded requests, 60-66% for solver sessions. Measured over 16,934 stored
// thinking blocks: P50 = 857 chars, P60 = 1,311, P90 = 5,556, P99 = 17,161, and
// a single outlier of 116,465. Those long tails are what turn a 20k-token prompt
// into a 60k one.
//
// WHAT IT DOES NOT DO. It does not raise the cache hit RATE — that is governed by
// the gateway's cache pool state, not by prompt size (measured: within a single
// session, minutes with <8k prefixes hit 93.4% and minutes with >64k hit 91.5%).
// It lowers the COST of every miss: at an 18% hit rate the bill is essentially
// (input × miss rate), so halving the prompt halves it.
//
// WHY UNIFORM TRUNCATION AND NOT A SLIDING WINDOW. The cache matches a byte
// prefix. "Keep the newest N turns intact" moves the boundary one step every turn,
// so the message at that boundary changes each time and everything after it is
// re-processed. Truncation has no such problem: a block's capped form is a pure
// function of its stored text, which never changes, so the request stays a strict
// prefix-extension of the previous one.
//
// This also means the cap must never be tuned per-session or per-turn. Changing
// the constant invalidates every live session's prefix exactly once; that is the
// acceptable cost, and it is why the value is a compile-time constant rather than
// a setting.

// reasoningCapChars is the maximum reasoning text replayed per assistant turn.
//
// Chosen just above P60 of the measured distribution (1,311 chars), the point the
// analysis recommended: it removes the long tail (which is most of the volume)
// while leaving the typical thinking block untouched, so a model that reasons
// briefly is unaffected.
const reasoningCapChars = 1500

// reasoningHeadShare splits the cap between the opening and the conclusion of a
// truncated block. The head establishes what the turn was about; the tail usually
// holds the decision that produced the tool call — which is the part the next turn
// actually continues from. Keeping only the head would drop that decision.
const reasoningHeadShare = 6 // out of 10

// truncateReasoning caps every thinking block in place. Mutates msgs (already a
// copy owned by prepare).
func truncateReasoning(msgs []llm.Message) {
	if reasoningCapChars <= 0 {
		return
	}
	for i := range msgs {
		for j := range msgs[i].Content {
			b := &msgs[i].Content[j]
			if b.Type != llm.BlockThinking || len(b.Thinking) <= reasoningCapChars {
				continue
			}
			b.Thinking = capThinkingText(b.Thinking)
		}
	}
}

// capThinkingText keeps the head and the tail of a long block, with an elision
// marker between them. Deterministic: the same input always yields the same
// output, which is the property the prefix cache depends on.
func capThinkingText(s string) string {
	if len(s) <= reasoningCapChars {
		return s // idempotent: an already-capped block is left alone
	}
	const marker = "\n…\n"
	budget := reasoningCapChars - len(marker)
	if budget <= 0 {
		return s[:safeCut(s, reasoningCapChars)]
	}
	headLen := budget * reasoningHeadShare / 10
	tailLen := budget - headLen
	head := s[:safeCut(s, headLen)]
	tail := s[len(s)-safeCutBack(s, tailLen):]
	return head + marker + tail
}

// safeCut returns n, or the largest value <= n that does not split a UTF-8 rune.
func safeCut(s string, n int) int {
	if n >= len(s) {
		return len(s)
	}
	for n > 0 && !utf8RuneStart(s[n]) {
		n--
	}
	return n
}

// safeCutBack returns the number of bytes at the END of s to keep, adjusted to a
// rune boundary.
func safeCutBack(s string, n int) int {
	if n >= len(s) {
		return len(s)
	}
	start := len(s) - n
	for start < len(s) && !utf8RuneStart(s[start]) {
		start++
	}
	return len(s) - start
}

// utf8RuneStart reports whether b begins a UTF-8 sequence (i.e. is not a
// continuation byte 0b10xxxxxx).
func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }
