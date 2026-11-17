package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/intercept"
)

// inspect_binary must answer a whole file-identification round trip in one call
// with a compact result — that is the entire reason it exists.
func TestInspectBinaryIdentifiesFormats(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"a.elf", []byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2, 0, 62, 0}, "ELF"},
		{"a.png", []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, "PNG"},
		{"a.zip", []byte{'P', 'K', 0x03, 0x04}, "ZIP"},
		{"a.pcap", []byte{0xd4, 0xc3, 0xb2, 0xa1}, "pcap"},
		{"a.exe", []byte{'M', 'Z'}, "PE"},
		{"a.gz", []byte{0x1f, 0x8b}, "gzip"},
	}
	for _, c := range cases {
		dir := t.TempDir()
		p := filepath.Join(dir, c.name)
		if err := os.WriteFile(p, c.data, 0o644); err != nil {
			t.Fatal(err)
		}
		in, _ := json.Marshal(map[string]any{"path": p})
		res, _ := tNewInspectBinary().Call(context.Background(), in, nil)
		if res.IsError {
			t.Errorf("%s: %s", c.name, res.Flatten())
			continue
		}
		if !strings.Contains(res.Flatten(), c.want) {
			t.Errorf("%s: magic missing %q in %s", c.name, c.want, res.Flatten())
		}
	}
}

// The report must stay small: the whole point is replacing four raw dumps.
func TestInspectBinaryOutputIsCompact(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "big.bin")
	data := make([]byte, 1<<20)
	for i := range data {
		data[i] = byte(i * 7)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	in, _ := json.Marshal(map[string]any{"path": p})
	res, _ := tNewInspectBinary().Call(context.Background(), in, nil)
	if n := len(res.Flatten()); n > 6000 {
		t.Errorf("report too large for a 1MB file: %d chars", n)
	}
}

// High entropy must be called out: it changes the next move (don't strings it).
func TestInspectBinaryFlagsHighEntropy(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "enc.bin")
	data := make([]byte, 8192)
	x := uint32(12345)
	for i := range data {
		x = x*1664525 + 1013904223
		data[i] = byte(x >> 24)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	in, _ := json.Marshal(map[string]any{"path": p})
	res, _ := tNewInspectBinary().Call(context.Background(), in, nil)
	if !strings.Contains(res.Flatten(), "加密") {
		t.Errorf("high entropy should be explained: %s", res.Flatten())
	}
}

func TestInspectBinaryRejectsDirectory(t *testing.T) {
	in, _ := json.Marshal(map[string]any{"path": t.TempDir()})
	res, _ := tNewInspectBinary().Call(context.Background(), in, nil)
	if !res.IsError {
		t.Error("a directory path must be rejected")
	}
}

// session_note round-trips and survives as a file on disk.
func TestSessionNoteRoundTrip(t *testing.T) {
	dir := t.TempDir()
	ctx := intercept.WithReviewWorkingDirectory(context.Background(), dir)

	call := func(action, content string) string {
		in, _ := json.Marshal(map[string]any{"action": action, "content": content})
		res, _ := tNewSessionNote().Call(ctx, in, nil)
		if res.IsError {
			t.Fatalf("%s: %s", action, res.Flatten())
		}
		return res.Flatten()
	}

	if out := call("read", ""); !strings.Contains(out, `"content":""`) {
		t.Errorf("empty note should read as empty: %s", out)
	}
	call("write", "key = XOR 4th byte of filename")
	out := call("read", "")
	if !strings.Contains(out, "XOR 4th byte") {
		t.Errorf("write then read lost content: %s", out)
	}
	call("append", "port 24347: 12-byte header")
	out = call("read", "")
	if !strings.Contains(out, "XOR 4th byte") || !strings.Contains(out, "24347") {
		t.Errorf("append should keep both: %s", out)
	}
	// The note must exist on disk so it survives a process restart.
	if _, err := os.Stat(sessionNotePath(dir)); err != nil {
		t.Errorf("note file missing: %v", err)
	}
}

// The cap must be enforced so the note never becomes a context sink.
func TestSessionNoteRejectsOversize(t *testing.T) {
	ctx := intercept.WithReviewWorkingDirectory(context.Background(), t.TempDir())
	in, _ := json.Marshal(map[string]any{"action": "write", "content": strings.Repeat("x", sessionNoteMaxChar+1)})
	res, _ := tNewSessionNote().Call(ctx, in, nil)
	if !res.IsError {
		t.Error("oversize note must be rejected")
	}
	if !strings.Contains(res.Flatten(), "write_clue") {
		t.Errorf("rejection should point at write_clue for long records: %s", res.Flatten())
	}
}

// Long-tail tools stay deferrable: adding one must not raise the per-request cost.
//
// analyze_media is the deliberate exception. It used to be in this list, and the
// cost was measured: the model reported it as "not in the direct tool list, must
// go through SearchExtraTools", reached for ls/strings/OCR instead, and used it
// 4 times in the entire history of this install. Modality is a decision point —
// the first action on any image or video — so it is eager now.
func TestNewToolsAreDeferrable(t *testing.T) {
	// write_clue is deliberately NOT in this list any more: it measured ZERO
	// calls across 391 conversations while it was deferrable, because nothing in
	// the prompt makes the model search for a tool it does not see. Every task's
	// clue page stayed empty. See eagerTools.
	for _, name := range []string{"inspect_binary", "session_note"} {
		if eagerTools[name] {
			t.Errorf("%s must not be eager — it would cost every request", name)
		}
		if _, dropped := droppedForCTF[name]; dropped {
			t.Errorf("%s must not be dropped — the agent needs to be able to reach it", name)
		}
	}
	// analyze_media is eager by design; assert that, so a future "optimisation"
	// cannot quietly hide the vision tool behind two round trips again.
	if !eagerTools["analyze_media"] {
		t.Error("analyze_media must be eager: deferring it is what made the vision model unused")
	}
	if _, dropped := droppedForCTF["analyze_media"]; dropped {
		t.Error("analyze_media must never be dropped")
	}
}
