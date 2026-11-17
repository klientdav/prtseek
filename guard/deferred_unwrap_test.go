package guard

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Autumn-27/norma/hook"
	"github.com/Autumn-27/norma/transcript"
)

// analyze_media reached through the deferred table arrives as ExecuteExtraTool.
// Without unwrapping, every name-keyed gate (vision, bulk shape) is blind to it.
func TestUnwrapDeferredTool(t *testing.T) {
	raw := json.RawMessage(`{"tool_name":"analyze_media","params":{"path":"/tmp/a.png","question":"what"}}`)
	name, params := unwrapDeferredTool("ExecuteExtraTool", raw)
	if name != "analyze_media" {
		t.Fatalf("name = %q", name)
	}
	var p struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.Path != "/tmp/a.png" {
		t.Fatalf("params = %s (%v)", params, err)
	}
	// Non-deferred calls pass through untouched.
	if n, in := unwrapDeferredTool("Bash", json.RawMessage(`{"command":"ls"}`)); n != "Bash" || string(in) != `{"command":"ls"}` {
		t.Errorf("pass-through broken: %s %s", n, in)
	}
	// Missing params becomes an empty object, not nil.
	if _, in := unwrapDeferredTool("ExecuteExtraTool", json.RawMessage(`{"tool_name":"x"}`)); string(in) != "{}" {
		t.Errorf("empty params = %q", in)
	}
}

// End to end through the guard: a deferred analyze_media with a provider failure
// unlocks OCR, where a mere validation error does not.
func TestVisionGateSeesDeferredAnalyzeMedia(t *testing.T) {
	g := New()
	g.SetVisionAvailable(func() bool { return true })
	ctx := transcript.WithSessionID(context.Background(), "conv-def")
	ocr, _ := json.Marshal(map[string]any{"command": "tesseract shot.png -"})

	// OCR first: blocked.
	if r := g.preToolUse(ctx, hookEvent("Bash", ocr)); r.Decision != "block" {
		t.Fatal("OCR before any vision attempt must be blocked")
	}
	// A deferred analyze_media that really tried the provider.
	call, _ := json.Marshal(map[string]any{
		"tool_name": "analyze_media",
		"params":    map[string]any{"path": "/tmp/shot.png", "question": "what"},
	})
	res, _ := json.Marshal(map[string]any{"vision_attempted": true, "error": "视觉模型调用失败: status 500"})
	g.postToolUse(ctx, hook.Event{ToolName: "ExecuteExtraTool", Input: call, Result: res, IsError: true})

	if r := g.preToolUse(ctx, hookEvent("Bash", ocr)); r.Decision == "block" {
		t.Fatal("a failed-but-attempted deferred analyze_media must unlock OCR")
	}
}

func hookEvent(tool string, in json.RawMessage) hook.Event {
	return hook.Event{ToolName: tool, Input: in}
}
