package agent

import (
	"strings"
	"testing"
	"time"
)

func TestRenderClueEntry(t *testing.T) {
	at := time.Date(2026, 11, 12, 20, 30, 0, 0, time.UTC)
	got := renderClueEntry("p.bin 是 UE pak", "魔数 4F5E12A0，strings 命中 libUE4.so", "solver", at)
	for _, want := range []string{"### p.bin 是 UE pak", "solver", "11-12 20:30", "libUE4.so"} {
		if !strings.Contains(got, want) {
			t.Errorf("entry missing %q:\n%s", want, got)
		}
	}
	// Must start with a blank line so appending never glues onto the last line.
	if !strings.HasPrefix(got, "\n\n") {
		t.Error("entry must start with a blank line")
	}
}

func TestRenderClueEntryDefaultsTitle(t *testing.T) {
	got := renderClueEntry("   ", "body", "triage", time.Now())
	if !strings.Contains(got, "### 线索") {
		t.Errorf("blank title should default:\n%s", got)
	}
}
