package server

import (
	"context"
	"iter"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmpool"
	"github.com/Autumn-27/norma/llm"
)

// stubProvider is an llm.Provider that is only ever wrapped, never called — the
// policy under test is which chain a profile joins, not what the member answers.
type stubProvider struct{}

func (stubProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, nil
}

func (stubProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(func(llm.StreamEvent, error) bool) {}
}

// personalChatAgent builds the provider for every CTF conversation — resolveChatAgent
// sends both "personal" and any pinned conversation there, and delegation children
// always go through it. These tests pin the failover policy that path applies, since
// getting it wrong is invisible: the conversation either dies on a 503 while a healthy
// key sits unused, or silently answers from an account the user did not pick.
//
// The rule:
//   - profile inherited from the global active one → chain head, so it fails over;
//   - profile the conversation/agent explicitly chose → exclusive, so it fails hard
//     unless llm_pool_bind_fallback is on.
func TestPersonalPoolFailsOverOnlyWhenNotPinned(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("SQLite unavailable: %v", err)
	}
	defer m.Close()
	s := New(context.Background(), m, t.TempDir(), t.TempDir(), t.TempDir())

	resetProfiles(t, m)

	activeID, err := m.pg.SaveProfile(&db.LLMProfile{Name: "t-active", Format: "openai", Model: "deepseek-v4.1-flash", APIKey: "sk-active-1234"})
	if err != nil {
		t.Fatal(err)
	}
	backupID, err := m.pg.SaveProfile(&db.LLMProfile{Name: "t-backup", Format: "openai", Model: "gpt-6.1-terra", APIKey: "sk-backup-1234"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`UPDATE llm_profiles SET is_default=false WHERE id=$1`, activeID)
		_ = m.SetLLMPoolEnabled(false)
		_ = m.SetLLMPoolBindFallback(false)
		_ = m.pg.DeleteProfile(activeID)
		_ = m.pg.DeleteProfile(backupID)
	})
	if err := m.pg.SetActiveProfile(activeID); err != nil {
		t.Fatal(err)
	}
	// Two usable members are what make the chain non-trivial; with one, poolChain
	// returns nil and every branch below would look identical.
	if err := m.SetLLMPoolEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := m.SetLLMPoolBindFallback(false); err != nil {
		t.Fatal(err)
	}

	// isPool reports whether personalPool wrapped the profile in the failover chain.
	isPool := func(id int64) bool {
		cfg, ok := s.loadProfileConfig(id)
		if !ok {
			t.Fatalf("loadProfileConfig(%d) failed", id)
		}
		_, wrapped := s.personalPool(id, stubProvider{}, cfg).(*llmpool.Pool)
		return wrapped
	}

	if !isPool(activeID) {
		t.Errorf("active profile not wrapped: an inherited active profile must fail over")
	}
	if isPool(backupID) {
		t.Errorf("pinned profile wrapped: it must fail hard unless bind fallback is on")
	}

	if err := m.SetLLMPoolBindFallback(true); err != nil {
		t.Fatal(err)
	}
	if !isPool(backupID) {
		t.Errorf("pinned profile not wrapped with bind fallback on: want the chain")
	}

	if err := m.SetLLMPoolEnabled(false); err != nil {
		t.Fatal(err)
	}
	if isPool(activeID) {
		t.Errorf("active profile wrapped with failover off: want the bare provider")
	}
}

// resetProfiles empties llm_profiles so a test sees only the rows it creates.
// The active row cannot be deleted directly, so clear the flag first.
func resetProfiles(t *testing.T, m *Manager) {
	t.Helper()
	existing, _ := m.pg.ListProfiles()
	for _, p := range existing {
		if p.IsDefault {
			_, _ = m.pg.Exec(`UPDATE llm_profiles SET is_default=false WHERE id=$1`, p.ID)
		}
		_ = m.pg.DeleteProfile(p.ID)
	}
}
