package server

import (
	"context"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// Solver→solver delegation must be ALLOWED (it is how a solver splits off a
// sub-problem) but bounded. The first version rejected it outright, which removed
// the entire class: measured 43 solver delegations, zero solver→solver.
func TestSelfDelegationAllowedWithinLimits(t *testing.T) {
	s := newTreeServer(t)
	parent, err := s.m.pg.CreateConversation("solver", "parent", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.m.pg.Exec(`DELETE FROM conversations WHERE id=$1`, parent.ID) })

	run, early, err := s.prepareDelegation(context.Background(), parent, "solver", "split off the crypto blob")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	// This fixture has no LLM profile bound (the test DB is bare), so preparation
	// legitimately stops at "parent model unavailable" — that is the NEXT check
	// after the role/depth/fan-out gate. What matters here is that the refusal is
	// NOT the self-delegation one: solver→solver passed the gate.
	if early != nil {
		msg := early.Flatten()
		if strings.Contains(msg, "cannot delegate to the current agent") {
			t.Fatalf("solver→solver is still forbidden: %s", msg)
		}
		if !strings.Contains(msg, "model") {
			t.Fatalf("unexpected refusal at depth 0: %s", msg)
		}
		t.Logf("passed the self-delegation gate, stopped later at: %s", msg)
		return
	}
	if run == nil || run.child == nil {
		t.Fatal("expected a prepared child run")
	}
	t.Cleanup(func() { _, _ = s.m.pg.Exec(`DELETE FROM conversations WHERE id=$1`, run.child.ID) })
	if run.child.AgentKey != "solver" {
		t.Errorf("child role = %q, want solver", run.child.AgentKey)
	}
}

// Fan-out is capped: a solver may not spawn unlimited same-role children.
func TestSelfDelegationFanoutCapped(t *testing.T) {
	s := newTreeServer(t)
	parent, err := s.m.pg.CreateConversation("solver", "parent", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.m.pg.Exec(`DELETE FROM conversations WHERE id=$1`, parent.ID) })

	var made []int64
	for i := 0; i < maxSelfDelegationSiblings; i++ {
		child, err := s.m.pg.CreateConversation("solver", "child", nil)
		if err != nil {
			t.Fatal(err)
		}
		made = append(made, child.ID)
		if _, err := s.m.pg.Exec(`INSERT INTO conversation_delegations(parent_id,child_id,state) VALUES($1,$2,'running')`, parent.ID, child.ID); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, id := range made {
			_, _ = s.m.pg.Exec(`DELETE FROM conversations WHERE id=$1`, id)
		}
	})

	_, early, err := s.prepareDelegation(context.Background(), parent, "solver", "one more")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if early == nil {
		t.Fatal("exceeding the fan-out cap must be refused")
	}
	if got := early.Flatten(); !strings.Contains(got, "并发上限") {
		t.Errorf("refusal should name the limit: %s", got)
	}
}

// Depth is capped: a chain four levels deep cannot self-delegate further.
func TestSelfDelegationDepthCapped(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	var chain []int64
	prev := int64(0)
	for i := 0; i <= maxSelfDelegationDepth; i++ {
		c, err := pg.CreateConversation("solver", "d", nil)
		if err != nil {
			t.Fatal(err)
		}
		chain = append(chain, c.ID)
		if prev != 0 {
			if _, err := pg.Exec(`INSERT INTO conversation_delegations(parent_id,child_id,state) VALUES($1,$2,'completed')`, prev, c.ID); err != nil {
				t.Fatal(err)
			}
		}
		prev = c.ID
	}
	t.Cleanup(func() {
		for _, id := range chain {
			_, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, id)
		}
	})

	deep := chain[len(chain)-1]
	if got := s.delegationDepth(deep); got < maxSelfDelegationDepth {
		t.Fatalf("depth = %d, want >= %d for this fixture", got, maxSelfDelegationDepth)
	}
	parent, _ := pg.GetConversation(deep)
	_, early, err := s.prepareDelegation(context.Background(), parent, "solver", "deeper")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if early == nil {
		t.Fatal("exceeding the depth cap must be refused")
	}
	if got := early.Flatten(); !strings.Contains(got, "深度上限") {
		t.Errorf("refusal should name the limit: %s", got)
	}
}

// depth accounting must not hang on cyclic history.
func TestDelegationDepthCycleSafe(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	a, _ := pg.CreateConversation("solver", "a", nil)
	b, _ := pg.CreateConversation("solver", "b", nil)
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id IN ($1,$2)`, a.ID, b.ID) })
	// Force a cycle directly (the app cannot create one, but history can be edited).
	_, _ = pg.Exec(`INSERT INTO conversation_delegations(parent_id,child_id,state) VALUES($1,$2,'completed'),($2,$1,'completed')`, a.ID, b.ID)
	if d := s.delegationDepth(a.ID); d < 0 || d > 32 {
		t.Errorf("depth = %d, out of the guarded range", d)
	}
}

var _ = db.Conversation{}
