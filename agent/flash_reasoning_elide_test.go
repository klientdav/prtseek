package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

func thinkMsg(text string) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockThinking, Thinking: text}}}
}

func thinkAndText(th, txt string) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
		{Type: llm.BlockThinking, Thinking: th}, llm.TextBlock(txt),
	}}
}

func userMsg(s string) llm.Message { return llm.UserText(s) }

// The reasoning-elide path must be INERT: it may not rewrite history between
// turns.
//
// This is a regression test with a measured reason. The elide used to keep the
// newest 3 reasoning turns, which is a sliding window: every turn it dropped one
// more turn's reasoning, so the message at that index changed and the cached
// prefix broke there. Measured on a synthetic 12-turn run, the request shared
// only 8-59% of its prefix with the previous one from turn 4 onward. On real
// traffic the main sessions (which never grew long enough to engage it) sat at
// 92-98% cache hits while solver sub-sessions sat at 14-26% and burned 2-3M
// input tokens per run.
//
// If someone re-tunes keepRecentReasoning to a small number, this test fails —
// which is the point: the trade must be made consciously, not by editing a
// constant.
func TestElideLeavesHistoryUntouched(t *testing.T) {
	msgs := []llm.Message{
		userMsg("start"),
		thinkMsg("OLD-1"),
		userMsg("a"),
		thinkMsg("OLD-2"),
		userMsg("b"),
		thinkAndText("OLD-3", "visible text"),
		userMsg("c"),
		thinkMsg("OLD-4"),
		userMsg("d"),
		thinkMsg("NEWEST"),
	}
	before, _ := json.Marshal(msgs)
	elideOldReasoning(msgs)
	after, _ := json.Marshal(msgs)
	if string(before) != string(after) {
		t.Fatalf("history was rewritten; prefix caching breaks on every turn that does this\nbefore=%s\nafter=%s",
			before, after)
	}
}

// And the wire request actually keeps its prefix across turns: appending one
// assistant + tool_result pair must leave everything before it byte-identical.
//
// This is the property the cache depends on, asserted directly rather than
// inferred from a hit-rate number after the fact.
func TestPrepareKeepsPrefixAcrossTurns(t *testing.T) {
	p := newFlashProvider(nil, Config{Model: "deepseek-v4.1-flash"})
	build := func(turns int) llm.CompletionRequest {
		var msgs []llm.Message
		msgs = append(msgs, llm.UserText("solve this"))
		for i := 0; i < turns; i++ {
			reasoning := "REASONING-" + strings.Repeat("x", 4000)
			call := llm.ContentBlock{
				Type: llm.BlockToolUse, ID: "t" + string(rune('a'+i)), Name: "Bash",
				Input: json.RawMessage(`{"command":"ls"}`),
			}
			msgs = append(msgs, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
				{Type: llm.BlockThinking, Thinking: reasoning}, call,
			}})
			msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
				{Type: llm.BlockToolResult, ToolUseID: "t" + string(rune('a'+i)),
					Content: []llm.ContentBlock{llm.TextBlock("ok")}},
			}})
		}
		return llm.CompletionRequest{Messages: msgs}
	}
	for turns := 2; turns <= 8; turns++ {
		prev, err := p.prepare(nil, build(turns-1))
		if err != nil {
			t.Fatalf("prepare(%d): %v", turns-1, err)
		}
		cur, err := p.prepare(nil, build(turns))
		if err != nil {
			t.Fatalf("prepare(%d): %v", turns, err)
		}
		a, _ := json.Marshal(prev.Messages)
		b, _ := json.Marshal(cur.Messages)
		// Strip the enclosing brackets: A's body is a prefix of B's body, but the
		// raw arrays differ at the final "]" versus ",{...}]".
		ab := strings.TrimSuffix(strings.TrimPrefix(string(a), "["), "]")
		bb := strings.TrimSuffix(strings.TrimPrefix(string(b), "["), "]")
		if !strings.HasPrefix(bb, ab) {
			t.Fatalf("turn %d: request is not a prefix-extension of turn %d — cache would miss entirely",
				turns, turns-1)
		}
	}
}

func hasThinking(m llm.Message) bool {
	for _, b := range m.Content {
		if b.Type == llm.BlockThinking && b.Thinking != "" {
			return true
		}
	}
	return false
}
