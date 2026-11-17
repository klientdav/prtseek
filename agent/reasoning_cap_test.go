package agent

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Autumn-27/norma/llm"
)

func thinkingMsg(s string) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
		{Type: llm.BlockThinking, Thinking: s},
		llm.TextBlock("done"),
	}}
}

// A block longer than the cap keeps its head and its tail, and the result is
// bounded.
func TestCapThinkingTextKeepsHeadAndTail(t *testing.T) {
	head := strings.Repeat("HEAD", 500)
	tail := strings.Repeat("TAIL", 500)
	s := head + strings.Repeat("MID", 5000) + tail

	got := capThinkingText(s)
	if len(got) > reasoningCapChars {
		t.Fatalf("capped length %d exceeds cap %d", len(got), reasoningCapChars)
	}
	if !strings.HasPrefix(got, "HEAD") {
		t.Error("the opening of the block must survive")
	}
	if !strings.HasSuffix(got, "TAIL") {
		t.Error("the conclusion of the block must survive — it holds the decision")
	}
	if !strings.Contains(got, "…") {
		t.Error("expected an elision marker")
	}
}

// Determinism is the property the prefix cache depends on: the same stored text
// must always produce the same capped text.
func TestCapThinkingTextIsDeterministic(t *testing.T) {
	s := strings.Repeat("推理内容abc", 400)
	a := capThinkingText(s)
	b := capThinkingText(s)
	if a != b {
		t.Fatal("capping is not deterministic")
	}
}

// Re-capping an already-capped block must be a no-op, so applying the transform
// twice (or on a resume path) cannot drift the bytes.
func TestCapThinkingTextIsIdempotent(t *testing.T) {
	s := strings.Repeat("推理内容abc", 400)
	once := capThinkingText(s)
	twice := capThinkingText(once)
	if once != twice {
		t.Fatalf("capping is not idempotent\nonce:  %q\ntwice: %q", tail(once), tail(twice))
	}
}

// Short blocks are untouched — most turns are below the cap (P50 = 857 chars).
func TestTruncateLeavesShortBlocksAlone(t *testing.T) {
	short := strings.Repeat("短", 200) // 600 bytes, under the cap
	msgs := []llm.Message{thinkingMsg(short)}
	truncateReasoning(msgs)
	if got := msgs[0].Content[0].Thinking; got != short {
		t.Fatalf("short block was modified")
	}
}

// THE REGRESSION THAT MATTERS: appending a turn must leave every earlier byte
// identical. A sliding window ("keep the newest N intact") fails this — that is
// exactly why it was rejected in favour of uniform capping.
func TestTruncateKeepsPrefixStableAcrossTurns(t *testing.T) {
	long := strings.Repeat("这是一段很长的推理内容。", 400)
	var msgs []llm.Message
	msgs = append(msgs, llm.UserText("start"))

	var prev []byte
	for turn := 1; turn <= 8; turn++ {
		msgs = append(msgs, thinkingMsg(long))
		msgs = append(msgs, llm.UserText("next"))

		// prepare() works on a copy; replicate that here.
		snapshot := make([]llm.Message, len(msgs))
		copy(snapshot, msgs)
		for i := range snapshot {
			c := make([]llm.ContentBlock, len(snapshot[i].Content))
			copy(c, snapshot[i].Content)
			snapshot[i].Content = c
		}
		truncateReasoning(snapshot)

		cur, _ := json.Marshal(snapshot)
		if prev != nil {
			a := strings.TrimSuffix(strings.TrimPrefix(string(prev), "["), "]")
			b := strings.TrimSuffix(strings.TrimPrefix(string(cur), "["), "]")
			if !strings.HasPrefix(b, a) {
				t.Fatalf("turn %d: request is not a prefix-extension of turn %d", turn, turn-1)
			}
		}
		prev = cur
	}
}

// Every capped block must still be valid UTF-8 — the cut points are adjusted to
// rune boundaries.
func TestCapThinkingTextKeepsValidUTF8(t *testing.T) {
	s := strings.Repeat("中文字符测试", 900) // 3 bytes per char
	got := capThinkingText(s)
	if !utf8.ValidString(got) {
		t.Fatal("capping split a multi-byte rune")
	}
}

// A tool-call turn keeps its tool call when its reasoning is capped.
func TestTruncatePreservesToolCalls(t *testing.T) {
	call := llm.ContentBlock{Type: llm.BlockToolUse, ID: "t1", Name: "Bash", Input: []byte(`{"command":"ls"}`)}
	msgs := []llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
		{Type: llm.BlockThinking, Thinking: strings.Repeat("x", reasoningCapChars*3)},
		call,
	}}}
	truncateReasoning(msgs)
	uses := msgs[0].ToolUses()
	if len(uses) != 1 || uses[0].ID != "t1" {
		t.Fatalf("tool call lost: %+v", uses)
	}
}

func tail(s string) string {
	if len(s) <= 40 {
		return s
	}
	return s[len(s)-40:]
}
