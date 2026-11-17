package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLedgerIncrementJudgement(t *testing.T) {
	for _, s := range []string{"", "  ", "无", "没有", "none", "N/A", "-", "—", "0", "nothing"} {
		if !isNoIncrement(s) {
			t.Errorf("isNoIncrement(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"拿到 admin 口令", "确认端口 8080 开放"} {
		if isNoIncrement(s) {
			t.Errorf("isNoIncrement(%q) = true, want false", s)
		}
	}
}

// A run that writes "I don't know the result yet" has declared no new evidence.
// The old exact-match list scored this as INCREMENT — measured in conv-797, where
// a 26-minute solver recorded "尚未知（…本次修正求和方向后重测）" and was told it
// had made progress. Only the opener is matched, so what follows is ignored.
func TestLedgerPendingResultIsNoIncrement(t *testing.T) {
	for _, s := range []string{
		"尚未知（上一次错误折叠得到 9.3 残差；本次修正求和方向后重测）",
		"未知，脚本还没跑完",
		"待确认",
		"还没结果",
		"暂无新证据",
		"TBD",
		"Unknown until rerun",
		"Not yet — waiting on the install",
	} {
		if !isNoIncrement(s) {
			t.Errorf("isNoIncrement(%.30q) = false, want true", s)
		}
	}
	// Evidence that merely CONTAINS such a word later must still count.
	for _, s := range []string{
		"确认未知端口 8080 开放",
		"读取到 pending_jobs.json，共 3 条任务",
	} {
		if isNoIncrement(s) {
			t.Errorf("isNoIncrement(%q) = true, want false", s)
		}
	}
}

// The coercion must be reported back to the model. Silently blanking the field
// left the run believing it had recorded progress.
func TestLedgerCoercionIsReported(t *testing.T) {
	note := noIncrementNote("尚未知")
	if note == "" {
		t.Fatal("expected a note")
	}
	if !strings.Contains(note, "零增量") {
		t.Errorf("note must say the entry counted as zero-increment: %q", note)
	}
	// Long inputs are truncated so the note stays a fixed, small addition to the
	// tool result (this text lands in the growing message tail every call).
	long := strings.Repeat("尚", 200)
	if got := noIncrementNote(long); len([]rune(got)) > 120 {
		t.Errorf("note too long (%d runes); it is repeated in the message tail", len([]rune(got)))
	}
}

func TestLedgerStaleRunAndSave(t *testing.T) {
	dir := t.TempDir()
	l, err := loadLedger(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Entries) != 0 {
		t.Fatal("fresh ledger should be empty")
	}
	// one increment, then two zero-increment actions
	l.Entries = append(l.Entries,
		HypothesisEntry{N: 1, Action: "a", Actual: "拿到了版本号", Increment: true},
		HypothesisEntry{N: 2, Action: "b", Increment: false},
		HypothesisEntry{N: 3, Action: "c", Increment: false},
	)
	if got := l.staleRun(); got != 2 {
		t.Errorf("staleRun = %d, want 2", got)
	}
	if err := l.save(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ledgerFile)); err != nil {
		t.Fatalf("ledger file not written: %v", err)
	}
	again, err := loadLedger(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Entries) != 3 || again.staleRun() != 2 {
		t.Errorf("roundtrip mismatch: %d entries, stale=%d", len(again.Entries), again.staleRun())
	}
}

func TestLedgerTrimsTail(t *testing.T) {
	l := &HypothesisLedger{}
	for i := 0; i < ledgerKeepTail+20; i++ {
		l.Entries = append(l.Entries, HypothesisEntry{N: i + 1, Increment: true})
	}
	dir := t.TempDir()
	if err := l.save(dir); err != nil {
		t.Fatal(err)
	}
	got, err := loadLedger(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != ledgerKeepTail {
		t.Errorf("entries = %d, want trimmed to %d", len(got.Entries), ledgerKeepTail)
	}
}

func TestLedgerStatusShape(t *testing.T) {
	l := &HypothesisLedger{
		Entries: []HypothesisEntry{
			{N: 1, Path: "OCR", Increment: true},
			{N: 2, Path: "OCR", Increment: false},
		},
	}
	st := ledgerStatus(l)
	if st["total_actions"] != 2 {
		t.Errorf("total_actions = %v", st["total_actions"])
	}
	if st["switch_due"] != false {
		t.Error("switch_due should be false with stale 1")
	}
	if st["stale_limit"] != ledgerMaxStale {
		t.Errorf("stale_limit = %v", st["stale_limit"])
	}
}
