package guard

import (
	"context"
	"encoding/json"

	"github.com/Autumn-27/norma/hook"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/transcript"
)

func withSession(ctx context.Context, sid string) context.Context {
	return transcript.WithSessionID(ctx, sid)
}

func NewVisionGateForTest(enabled bool) *visionGate {
	g := newVisionGate()
	g.enabled = func() bool { return enabled }
	return g
}

func TestVisionGateBlocksOCRBeforeVision(t *testing.T) {
	v := NewVisionGateForTest(true)
	ctx := withSession(context.Background(), "s1")
	in := mustJSON(map[string]any{"command": "tesseract shot.png - --psm 6"})
	block, msg := v.preCheck(ctx, "s1", "Bash", in)
	if !block {
		t.Fatal("OCR before analyze_media must be blocked")
	}
	if !strings.Contains(msg, "analyze_media") || !strings.Contains(msg, "shot.png") {
		t.Errorf("block message must name analyze_media and the file: %s", msg)
	}
}

func TestVisionGateAllowsOCRAfterVision(t *testing.T) {
	v := NewVisionGateForTest(true)
	ctx := withSession(context.Background(), "s2")
	// vision model was used successfully
	v.postCheck(ctx, "s2", "analyze_media", false)
	in := mustJSON(map[string]any{"command": "python -c \"import pytesseract; print(pytesseract.image_to_string('crop.png'))\""})
	if block, _ := v.preCheck(ctx, "s2", "Bash", in); block {
		t.Fatal("OCR after a successful analyze_media must be allowed as a second read")
	}
}

// An ATTEMPTED vision call unlocks OCR, even when it failed.
//
// The old rule (failure earns no credit) was the measured bug: the configured
// vision profile returned "No available channel for model gpt-6-luna" on every
// call, so `used` never became true, so OCR stayed blocked for the whole run. The
// agent then had no way to look at the image at all — the gate refused OCR and the
// vision model refused to answer.
//
// The gate's purpose is "don't START with OCR". Once the agent has started at the
// vision model and it is unreachable, OCR is the correct fallback.
func TestVisionGateFailedVisionStillUnlocksOCR(t *testing.T) {
	v := NewVisionGateForTest(true)
	ctx := withSession(context.Background(), "s3")
	// The media tool marks real provider failures with vision_attempted; the gate
	// keys on that marker, not on isErr alone, so a local validation error cannot
	// unlock OCR-first behaviour.
	result := json.RawMessage(`{"vision_attempted":true,"error":"视觉模型调用失败: status 500"}`)
	v.postCheck(ctx, "s3", "analyze_media", true, result)
	in := mustJSON(map[string]any{"command": "easyocr -l ch_sim crop.png"})
	if block, _ := v.preCheck(ctx, "s3", "Bash", in); block {
		t.Fatal("a failed analyze_media must still unlock OCR: otherwise the image is unreadable by any path")
	}
}

// A validation failure (nothing sent to the provider) must NOT unlock OCR.
func TestVisionGateValidationErrorDoesNotUnlock(t *testing.T) {
	v := NewVisionGateForTest(true)
	ctx := withSession(context.Background(), "s3c")
	v.postCheck(ctx, "s3c", "analyze_media", true, json.RawMessage(`{"error":"path 不能为空"}`))
	in := mustJSON(map[string]any{"command": "easyocr -l ch_sim crop.png"})
	if block, _ := v.preCheck(ctx, "s3c", "Bash", in); !block {
		t.Fatal("a validation error sent nothing to the model and must not unlock OCR")
	}
}

// But an OCR-first call is still blocked while no vision attempt has happened.
func TestVisionGateBlocksOCRBeforeAnyAttempt(t *testing.T) {
	v := NewVisionGateForTest(true)
	ctx := withSession(context.Background(), "s3b")
	in := mustJSON(map[string]any{"command": "easyocr -l ch_sim crop.png"})
	if block, _ := v.preCheck(ctx, "s3b", "Bash", in); !block {
		t.Fatal("OCR before any vision attempt must be blocked")
	}
}

func TestVisionGateInertWithoutVisionModel(t *testing.T) {
	v := NewVisionGateForTest(false)
	ctx := withSession(context.Background(), "s4")
	in := mustJSON(map[string]any{"command": "tesseract shot.png -"})
	if block, _ := v.preCheck(ctx, "s4", "Bash", in); block {
		t.Fatal("with no vision model configured the gate must stay inert")
	}
}

func TestVisionGateIgnoresPipInstall(t *testing.T) {
	v := NewVisionGateForTest(true)
	ctx := withSession(context.Background(), "s5")
	in := mustJSON(map[string]any{"command": "pip install pytesseract"})
	if block, _ := v.preCheck(ctx, "s5", "Bash", in); block {
		t.Fatal("installing an OCR engine is not using one")
	}
}

func TestVisionGateIgnoresUnrelatedCommands(t *testing.T) {
	v := NewVisionGateForTest(true)
	ctx := withSession(context.Background(), "s6")
	for _, cmd := range []string{"grep -r flag .", "python solve.py", "strings p.bin | head", "go test ./..."} {
		in := mustJSON(map[string]any{"command": cmd})
		if block, _ := v.preCheck(ctx, "s6", "Bash", in); block {
			t.Errorf("command %q must not be treated as OCR", cmd)
		}
	}
}

func TestVisionGateSessionsIsolated(t *testing.T) {
	v := NewVisionGateForTest(true)
	ctxA := withSession(context.Background(), "A")
	v.postCheck(ctxA, "A", "analyze_media", false)
	ctxB := withSession(context.Background(), "B")
	in := mustJSON(map[string]any{"command": "tesseract shot.png -"})
	if block, _ := v.preCheck(ctxB, "B", "Bash", in); !block {
		t.Fatal("session B must not inherit session A's vision credit")
	}
}

func TestFirstMediaPath(t *testing.T) {
	cases := map[string]string{
		"tesseract ./assets/shot.png out.txt": "./assets/shot.png",
		`python o.py "C:\ch\frame_003.jpg"`:   `C:\ch\frame_003.jpg`,
		"easyocr --input clip.mp4":            "clip.mp4",
		"echo hello":                          "",
	}
	for cmd, want := range cases {
		if got := firstMediaPath(cmd); got != want {
			t.Errorf("firstMediaPath(%q) = %q, want %q", cmd, got, want)
		}
	}
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// AVAILABILITY IS NOT USE. Measured: a solver handed 29 PNGs ran ls/file/strings
// over them and never opened the vision model, even though analyze_media was in
// its tool list and the prompt told it to. This checkpoint holds the next
// exploration call until the vision model has actually been consulted.
func TestVisionCheckpointHoldsUntilUsed(t *testing.T) {
	g := New()
	g.SetVisionAvailable(func() bool { return true })
	ctx := withSession(context.Background(), "cp")

	// A tool result decodes image material — content, not just a filename.
	// A bare directory listing is deliberately NOT enough any more: see
	// TestVisionCheckpointIgnoresFilenameListing.
	res, _ := json.Marshal(map[string]any{"stdout": "1.png PNG 320x200 8-bit sRGB, 1234 bytes"})
	g.postToolUse(ctx, hook.Event{ToolName: "Bash", Input: mustJSON(map[string]any{"command": "ls"}), Result: res})

	// The next exploration call is held.
	r := g.preToolUse(ctx, hook.Event{ToolName: "Bash", Input: mustJSON(map[string]any{"command": "file 1.png"})})
	if r.Decision != "block" {
		t.Fatal("exploration after discovering media must be held until vision is used")
	}
	if !strings.Contains(r.Message, "analyze_media") {
		t.Errorf("hold must name the tool: %s", r.Message)
	}

	// After a real vision attempt the hold lifts.
	okRes, _ := json.Marshal(map[string]any{"vision_attempted": true, "text": "a screenshot"})
	g.postToolUse(ctx, hook.Event{ToolName: "analyze_media", Input: json.RawMessage(`{}`), Result: okRes})
	if r := g.preToolUse(ctx, hook.Event{ToolName: "Bash", Input: mustJSON(map[string]any{"command": "file 1.png"})}); r.Decision == "block" {
		t.Fatal("after the vision model was consulted, exploration must proceed")
	}
}

// The checkpoint is bounded: a session told twice is not held a third time.
func TestVisionCheckpointIsBounded(t *testing.T) {
	g := New()
	g.SetVisionAvailable(func() bool { return true })
	ctx := withSession(context.Background(), "cp2")
	res, _ := json.Marshal(map[string]any{"stdout": "a.png PNG 64x64 image data"})
	g.postToolUse(ctx, hook.Event{ToolName: "Bash", Input: mustJSON(map[string]any{"command": "identify a.png"}), Result: res})

	held := 0
	for i := 0; i < 10; i++ {
		r := g.preToolUse(ctx, hook.Event{ToolName: "Bash", Input: mustJSON(map[string]any{"command": "file a.png"})})
		if r.Decision == "block" {
			held++
		}
	}
	if held != maxVisionNudges {
		t.Errorf("held %d times, want %d", held, maxVisionNudges)
	}
}

// Listing media FILENAMES must not arm the checkpoint.
//
// Measured on a live benchmark run: the coordinator ran
// `find . -iname "*.png"` as part of a filename search, the result named a pile
// of .png paths, the checkpoint armed, and the next three exploration calls were
// held — while the actual work (grepping child artifacts for submission results)
// had nothing to do with images. The checkpoint exists to stop "OCR instead of
// looking", not to stop "mentioning an image".
func TestVisionCheckpointIgnoresFilenameListing(t *testing.T) {
	g := New()
	g.SetVisionAvailable(func() bool { return true })
	ctx := withSession(context.Background(), "cp4")

	listing := []string{
		"./res/mipmap-hdpi-v4/ic_launcher.png",
		"./res/drawable/splash.jpg",
		"work/screenshot.webp",
	}
	res, _ := json.Marshal(map[string]any{"stdout": strings.Join(listing, " ")})
	g.postToolUse(ctx, hook.Event{ToolName: "Bash", Input: mustJSON(map[string]any{"command": `find . -iname "*.png"`}), Result: res})

	if r := g.preToolUse(ctx, hook.Event{ToolName: "Bash", Input: mustJSON(map[string]any{"command": "grep -r correct ./conv-415"})}); r.Decision == "block" {
		t.Fatalf("a filename listing must not hold unrelated exploration: %s", r.Message)
	}
}

// No media in the session → no hold, ever.
func TestVisionCheckpointInertWithoutMedia(t *testing.T) {
	g := New()
	g.SetVisionAvailable(func() bool { return true })
	ctx := withSession(context.Background(), "cp3")
	res, _ := json.Marshal(map[string]any{"stdout": "notes.md  solve.py"})
	g.postToolUse(ctx, hook.Event{ToolName: "Bash", Input: mustJSON(map[string]any{"command": "ls"}), Result: res})
	if r := g.preToolUse(ctx, hook.Event{ToolName: "Bash", Input: mustJSON(map[string]any{"command": "cat notes.md"})}); r.Decision == "block" {
		t.Fatal("a session with no media must never be held")
	}
}
