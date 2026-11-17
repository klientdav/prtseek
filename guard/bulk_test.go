package guard

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/transcript"
)

func bulkInput(cmd string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"command": cmd})
	return b
}

func readInput(path string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"file_path": path})
	return b
}

func bigResult(times int) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"stdout": strings.Repeat("x", 9000*times)})
	return b
}

func withSID(ctx context.Context, sid string) context.Context {
	return transcript.WithSessionID(ctx, sid)
}

// warmBulk puts the session past the pressure threshold with real bulky output.
func warmBulk(b *bulkGate, ctx context.Context, sid, cmd string) {
	in := bulkInput(cmd)
	for i := 0; i < bulkyCallsPerSession; i++ {
		b.preCheck(ctx, sid, "Bash", in)
		b.postCheck(ctx, sid, "Bash", in, bigResult(1), false)
	}
}

// THE REGRESSION. After bulky output, a trivially small command must still run.
//
// Measured failure: after a 37MB heapdump download and a `strings` dump, the gate
// blocked `echo hi`. The model's own reasoning in that run: "The hook blocks all
// Bash now until large outputs are compressed… Write works. Bash blocked."
func TestBulkGateNeverBlocksSmallCommands(t *testing.T) {
	b := newBulkGate()
	b.delegateTool = "delegate_agent"
	ctx := withSID(context.Background(), "s1")
	warmBulk(b, ctx, "s1", "strings -a heapdump.hprof")

	for _, cmd := range []string{
		"echo hi",
		"ls -la",
		"pwd",
		"curl -sS http://10.0.0.1/actuator/env",
		"python solve.py",
		"cat notes.md",
	} {
		if block, msg := b.preCheck(ctx, "s1", "Bash", bulkInput(cmd)); block {
			t.Errorf("small command %q must not be blocked after bulk:\n%s", cmd, msg)
		}
	}
}

// A bulky command the model has already narrowed is the behaviour the gate wants,
// so it must pass even when the same class produced bulk before.
func TestBulkGateAllowsNarrowedCommands(t *testing.T) {
	b := newBulkGate()
	b.delegateTool = "delegate_agent"
	ctx := withSID(context.Background(), "s2")
	warmBulk(b, ctx, "s2", "strings -a heapdump.hprof")

	for _, cmd := range []string{
		"strings -a heapdump.hprof | grep -i flag",
		"strings -a heapdump.hprof | head -100",
		"strings -a heapdump.hprof > out.txt",
		"cat heapdump.hprof | wc -l",
	} {
		if block, msg := b.preCheck(ctx, "s2", "Bash", bulkInput(cmd)); block {
			t.Errorf("narrowed command %q must pass:\n%s", cmd, msg)
		}
	}
}

// The same broad dump again IS redirected — that is the gate's actual job.
func TestBulkGateBlocksRepeatedBroadDump(t *testing.T) {
	b := newBulkGate()
	b.delegateTool = "delegate_agent"
	ctx := withSID(context.Background(), "s3")
	warmBulk(b, ctx, "s3", "strings -a heapdump.hprof")

	block, msg := b.preCheck(ctx, "s3", "Bash", bulkInput("strings -a heapdump.hprof"))
	if !block {
		t.Fatal("repeating the same broad dump should be redirected")
	}
	for _, want := range []string{"delegate_agent", "子 agent", "| head", "不会被拦"} {
		if !strings.Contains(msg, want) {
			t.Errorf("redirect missing %q:\n%s", want, msg)
		}
	}
}

// Read is judged by the target file's real size, not by the tool's history.
func TestBulkGateReadJudgedByFileSize(t *testing.T) {
	b := newBulkGate()
	b.delegateTool = "delegate_agent"
	ctx := withSID(context.Background(), "s4")
	dir := t.TempDir()
	big := filepath.Join(dir, "heapdump.hprof")
	small := filepath.Join(dir, "notes.md")
	if err := os.WriteFile(big, make([]byte, 20000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(small, []byte("just a note"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Warm with the same class: reading the big file.
	for i := 0; i < bulkyCallsPerSession; i++ {
		b.preCheck(ctx, "s4", "Read", readInput(big))
		b.postCheck(ctx, "s4", "Read", readInput(big), bigResult(1), false)
	}
	if block, msg := b.preCheck(ctx, "s4", "Read", readInput(small)); block {
		t.Errorf("a small file must be readable after bulk:\n%s", msg)
	}
	if block, _ := b.preCheck(ctx, "s4", "Read", readInput(big)); !block {
		t.Error("re-reading the same bulk file should be redirected")
	}
	// A missing file is not blocked: the read's own error is the useful feedback.
	if block, _ := b.preCheck(ctx, "s4", "Read", readInput(filepath.Join(dir, "nope.bin"))); block {
		t.Error("unknown-size path must not be pre-blocked")
	}
}

// The deferred-tool entry points must never be blocked: they are how the agent
// reaches exactly the tools that keep output small. Measured: 12 blocks.
func TestBulkGateExemptsDeferredToolEntryPoints(t *testing.T) {
	b := newBulkGate()
	b.delegateTool = "delegate_agent"
	ctx := withSID(context.Background(), "s5")
	warmBulk(b, ctx, "s5", "strings -a heapdump.hprof")

	for _, tool := range []string{"ExecuteExtraTool", "SearchExtraTools", "check_children", "stop_child", "Write", "Edit"} {
		for i := 0; i < 3; i++ {
			if block, msg := b.preCheck(ctx, "s5", tool, bulkInput("strings -a x")); block {
				t.Errorf("%s must never be gated:\n%s", tool, msg)
			}
		}
	}
}

// Control tools are never gated.
func TestBulkGateExemptsControlTools(t *testing.T) {
	b := newBulkGate()
	b.delegateTool = "delegate_agent"
	ctx := withSID(context.Background(), "s6")
	warmBulk(b, ctx, "s6", "strings -a heapdump.hprof")
	for i := 0; i < 5; i++ {
		if block, _ := b.preCheck(ctx, "s6", "hypothesis_ledger", bulkInput("x")); block {
			t.Fatal("control tools must never be gated")
		}
	}
}

// Small outputs never accumulate enough pressure to block anything.
func TestBulkGateIgnoresSmallOutput(t *testing.T) {
	b := newBulkGate()
	b.delegateTool = "delegate_agent"
	ctx := withSID(context.Background(), "s7")
	small, _ := json.Marshal(map[string]any{"stdout": strings.Repeat("x", 500)})
	in := bulkInput("cat dump.txt")
	for i := 0; i < 20; i++ {
		if block, _ := b.preCheck(ctx, "s7", "Bash", in); block {
			t.Fatal("small outputs must never trip the gate")
		}
		b.postCheck(ctx, "s7", "Bash", in, small, false)
	}
}

// Sessions are isolated: one session's bulk does not constrain another.
func TestBulkGateSessionsIsolated(t *testing.T) {
	b := newBulkGate()
	b.delegateTool = "delegate_agent"
	a := withSID(context.Background(), "A")
	warmBulk(b, a, "A", "strings -a heapdump.hprof")
	if block, _ := b.preCheck(withSID(context.Background(), "B"), "B", "Bash", bulkInput("strings -a x.hprof")); block {
		t.Fatal("session B must not inherit session A's bulk pressure")
	}
}

// Disabled when no delegation target is configured.
func TestBulkGateInertWithoutDelegateTool(t *testing.T) {
	b := newBulkGate() // no delegateTool
	ctx := withSID(context.Background(), "s8")
	in := bulkInput("cat big")
	for i := 0; i < 10; i++ {
		if block, _ := b.preCheck(ctx, "s8", "Bash", in); block {
			t.Fatal("an unconfigured gate must never block")
		}
		b.postCheck(ctx, "s8", "Bash", in, bigResult(1), false)
	}
}

// The message must HARDEN with repetition.
//
// Measured: a single-challenge solver was blocked, then spent 75 turns re-trying
// the same probe with different curl flags — it treated "narrow the read" as
// permission to retry, and never delegated once. The third block therefore stops
// offering that route at all.
func TestBulkGateMessageEscalates(t *testing.T) {
	b := newBulkGate()
	b.delegateTool = "delegate_agent"
	ctx := withSID(context.Background(), "esc")
	warmBulk(b, ctx, "esc", "strings -a heapdump.hprof")

	var seen []string
	for i := 0; i < bulkBlocksBeforeEscalation; i++ {
		block, msg := b.preCheck(ctx, "esc", "Bash", bulkInput("strings -a heapdump.hprof"))
		if !block {
			t.Fatalf("block %d expected", i+1)
		}
		seen = append(seen, msg)
	}

	// Early messages offer both routes; the last one withdraws "narrow it".
	first := seen[0]
	if !strings.Contains(first, "如果确实必须在本线程读这份数据") {
		t.Error("first block should still offer the narrowing route")
	}
	last := seen[len(seen)-1]
	if strings.Contains(last, "如果确实必须在本线程读这份数据") {
		t.Error("escalated block must not offer narrowing again")
	}
	for _, want := range []string{"必须派子 agent", "换皮重试", "写出为什么"} {
		if !strings.Contains(last, want) {
			t.Errorf("escalated message missing %q:\n%s", want, last)
		}
	}
}

// Escalation is per session: a fresh session starts at the gentle wording.
func TestBulkGateEscalationPerSession(t *testing.T) {
	b := newBulkGate()
	b.delegateTool = "delegate_agent"
	a := withSID(context.Background(), "A")
	warmBulk(b, a, "A", "strings -a x.hprof")
	for i := 0; i < bulkBlocksBeforeEscalation; i++ {
		b.preCheck(a, "A", "Bash", bulkInput("strings -a x.hprof"))
	}
	other := withSID(context.Background(), "B")
	warmBulk(b, other, "B", "strings -a y.hprof")
	block, msg := b.preCheck(other, "B", "Bash", bulkInput("strings -a y.hprof"))
	if !block {
		t.Fatal("session B should block on its own bulk")
	}
	if !strings.Contains(msg, "如果确实必须在本线程读这份数据") {
		t.Error("session B must start at the gentle wording, not A's escalation")
	}
}
