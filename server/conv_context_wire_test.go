package server

import (
	"testing"

	"github.com/Autumn-27/artex/db"
)

// Regression test for a bug that made the context panel show double the truth:
// on OpenAI-format endpoints input_tokens ALREADY contains cached_tokens, so
// summing input+cache_read counted the same tokens twice. A 110k prompt showed
// as 199k / 99% and looked like the run was about to be compacted when it was
// nowhere near the trigger.
func TestConvContextNoDoubleCountOnOpenAIWire(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	c, profileID := conversationWithProfile(t, pg, "solver", "ctx double count")
	// Two cumulative rows: the delta is 100000 in / 90000 cached. On the OpenAI
	// wire that means a prompt of 100000 — NOT 190000.
	appendOpenAIUsage(t, pg, c.ID, 1_000_000, 89_000, 900_000)
	appendOpenAIUsage(t, pg, c.ID, 1_100_000, 99_000, 990_000)

	stats, err := s.convContextStats(c)
	if err != nil {
		t.Fatal(err)
	}
	if !stats.OpenAIWire {
		t.Fatalf("profile %d should be classified as OpenAI wire", profileID)
	}
	if stats.InputTokens != 100000 {
		t.Errorf("input delta = %d, want 100000", stats.InputTokens)
	}
	if stats.CacheReadTokens != 90000 {
		t.Errorf("cache-read delta = %d, want 90000", stats.CacheReadTokens)
	}
	// The whole point: prompt size is the input delta, cached tokens are a subset.
	if stats.PromptTokens != 100000 {
		t.Errorf("prompt tokens = %d, want 100000 (not input+cache = 190000)", stats.PromptTokens)
	}
	// Categories must sum to the same figure, or the breakdown contradicts the gauge.
	cats := stats.Categories
	if got := cats.Total; got != stats.PromptTokens {
		t.Errorf("breakdown total = %d, must equal prompt tokens %d", got, stats.PromptTokens)
	}
}

// conversationWithProfile creates a conversation bound to a fresh OpenAI-format
// profile, so the wire-format branch is exercised deterministically.
func conversationWithProfile(t *testing.T, pg *db.DB, agentKey, title string) (*db.Conversation, int64) {
	t.Helper()
	var id int64
	if err := pg.QueryRow(`INSERT INTO llm_profiles(name,format,model,base_url,api_key)
	 VALUES($1,'openai','gpt-test','http://127.0.0.1:1','sk-test') RETURNING id`, "wire-test-"+title).Scan(&id); err != nil {
		t.Fatalf("cannot create test profile: %v", err)
	}
	c, err := pg.CreateConversation(agentKey, title, &id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, c.ID)
		_, _ = pg.Exec(`DELETE FROM llm_profiles WHERE id=$1`, id)
	})
	return c, id
}

// appendOpenAIUsage writes a cumulative usage row in the OpenAI accounting
// convention: input already contains the cached portion.
func appendOpenAIUsage(t *testing.T, pg *db.DB, convID int64, in, out, cr int) {
	t.Helper()
	i, o, c := in, out, cr
	if _, err := pg.AppendConvActivity(convID, db.Activity{
		Kind: "usage", InputTokens: &i, OutputTokens: &o, CacheReadTokens: &c,
	}); err != nil {
		t.Fatal(err)
	}
}
