package server

import (
	"net/http"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func appendUsage(t *testing.T, pg *db.DB, convID int64, in, out, cr int) {
	t.Helper()
	i, o, c := in, out, cr
	if _, err := pg.AppendConvActivity(convID, db.Activity{
		Kind: "usage", InputTokens: &i, OutputTokens: &o, CacheReadTokens: &c,
	}); err != nil {
		t.Fatal(err)
	}
}

// KindUsage rows carry CUMULATIVE session usage, so occupancy is the delta
// between consecutive rows — not the row value. Reporting the raw value turned a
// 128k window into a 2.8M "occupancy" in production, which is what this pins.
func TestConvContextOccupancyIsDelta(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	c, err := pg.CreateConversation("solver", "ctx delta", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, c.ID) })

	empty, err := s.convContextStats(c)
	if err != nil {
		t.Fatal(err)
	}
	if empty.PromptTokens != 0 || empty.Source != "none" {
		t.Errorf("empty: prompt=%d source=%q, want 0/none", empty.PromptTokens, empty.Source)
	}
	if empty.CompactAtTokens <= 0 || empty.CompactAtTokens >= empty.WindowTokens {
		t.Errorf("trigger %d must sit inside window %d", empty.CompactAtTokens, empty.WindowTokens)
	}

	// First model call: 20k in + 3k cache read.
	appendUsage(t, pg, c.ID, 20000, 400, 3000)
	first, _ := s.convContextStats(c)
	if first.Source != "live" {
		t.Errorf("source=%q, want live", first.Source)
	}
	if first.PromptTokens != 23000 {
		t.Errorf("single row occupancy = %d, want 23000 (cumulative == this call)", first.PromptTokens)
	}

	// Second call: cumulative 34k in + 7k cache read → this call's prompt = 14k in
	// + 4k cache = 18k, NOT 41k.
	appendUsage(t, pg, c.ID, 34000, 900, 7000)
	second, _ := s.convContextStats(c)
	if second.PromptTokens != 18000 {
		t.Errorf("occupancy = %d, want 18000 (the delta, not the cumulative 41000)", second.PromptTokens)
	}
	if second.PromptTokens >= second.WindowTokens {
		t.Errorf("occupancy %d must be well inside the %d window", second.PromptTokens, second.WindowTokens)
	}
	// Spend is the cumulative figure.
	if second.SpentInputTokens != 34000 {
		t.Errorf("spend = %d, want 34000 (cumulative, not summed)", second.SpentInputTokens)
	}
	if second.Steps != 2 {
		t.Errorf("steps = %d, want 2", second.Steps)
	}
}

// A completed turn stores cumulative usage in its result row; with no live row
// it serves as occupancy on the same terms.
func TestConvContextFallsBackToResult(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	c, err := pg.CreateConversation("solver", "ctx result", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, c.ID) })
	in, out, cr := 40000, 500, 10000
	if _, err := pg.AppendConvActivity(c.ID, db.Activity{
		Kind: "result", InputTokens: &in, OutputTokens: &out, CacheReadTokens: &cr,
	}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.convContextStats(c)
	if got.Source != "result" {
		t.Errorf("source = %q, want result", got.Source)
	}
	if got.PromptTokens != in+cr {
		t.Errorf("prompt = %d, want %d", got.PromptTokens, in+cr)
	}
	if got.SpentInputTokens != in || got.SpentOutputTokens != out {
		t.Errorf("spend = %d/%d, want %d/%d", got.SpentInputTokens, got.SpentOutputTokens, in, out)
	}
}

func TestConversationContextHandler(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	c, err := pg.CreateConversation("solver", "ctx handler", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, c.ID) })
	w := retestRequest(s.conversationContext, http.MethodGet, c.ID, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body)
	}
}
