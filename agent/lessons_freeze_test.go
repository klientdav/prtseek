package agent

import "testing"

// The lessons block must be frozen for the life of a CONVERSATION.
//
// Two things this file is careful about, both of which an earlier version got
// wrong:
//
//  1. A ChatAgent is not per-conversation. server.chatAgent is built once at
//     startup and serves every conversation, and each turn runs on a fresh
//     WithExtraTools copy. So the test must exercise COPIES, not one instance —
//     a test that calls the same receiver repeatedly passes even when production
//     re-queries every turn.
//
//  2. The freeze must not outlive the conversation. Keying on the instance would
//     freeze at process start, so a lesson could never be seen without a restart.
func TestLessonsFrozenAcrossTurnsOfOneConversation(t *testing.T) {
	queries := 0
	base := &ChatAgent{
		lessonsFn: func(string) string {
			queries++
			return "LESSON-V" + string(rune('0'+queries))
		},
		lessons: &lessonFreezer{},
	}

	// Turn 1 runs on a copy, exactly like server/conversations.go.
	turn1 := base.WithExtraTools(nil)
	first := turn1.lessonsBlock("conv-A", "solver")
	if first == "" {
		t.Fatal("expected a block")
	}

	// Turns 2..5: new copies, same conversation.
	for i := 0; i < 4; i++ {
		next := base.WithExtraTools(nil)
		if got := next.lessonsBlock("conv-A", "solver"); got != first {
			t.Fatalf("turn %d: block changed within one conversation\nfirst: %q\nnow:   %q", i+2, first, got)
		}
	}
	if queries != 1 {
		t.Fatalf("rendered %d times for one conversation, want 1", queries)
	}
}

// A NEW conversation must see lessons saved since the previous one.
func TestLessonsRefreshForNewConversation(t *testing.T) {
	queries := 0
	base := &ChatAgent{
		lessonsFn: func(string) string {
			queries++
			return "LESSON-V" + string(rune('0'+queries))
		},
		lessons: &lessonFreezer{},
	}
	a := base.WithExtraTools(nil).lessonsBlock("conv-A", "solver")
	b := base.WithExtraTools(nil).lessonsBlock("conv-B", "solver")
	if a == b {
		t.Fatalf("a new conversation reused the old snapshot: both were %q", a)
	}
	if queries != 2 {
		t.Fatalf("rendered %d times for two conversations, want 2", queries)
	}
	// ...and conv-A is still pinned to its own snapshot.
	if got := base.WithExtraTools(nil).lessonsBlock("conv-A", "solver"); got != a {
		t.Fatalf("conv-A snapshot drifted: was %q, now %q", a, got)
	}
}

// An empty block is memoized too. Otherwise the first lesson ever saved would
// shift the prompt mid-conversation — the same cache breakage.
func TestLessonsMemoizesEmpty(t *testing.T) {
	queries := 0
	base := &ChatAgent{
		lessonsFn: func(string) string {
			queries++
			if queries == 1 {
				return ""
			}
			return "NEWLY SAVED"
		},
		lessons: &lessonFreezer{},
	}
	if got := base.WithExtraTools(nil).lessonsBlock("conv-C", "triage"); got != "" {
		t.Fatalf("expected empty, got %q", got)
	}
	if got := base.WithExtraTools(nil).lessonsBlock("conv-C", "triage"); got != "" {
		t.Fatalf("a lesson saved mid-conversation must not appear, got %q", got)
	}
	if queries != 1 {
		t.Fatalf("rendered %d times, want 1", queries)
	}
}

// Roles outside the CTF trio never get a block and never query.
func TestLessonsRoleGate(t *testing.T) {
	queries := 0
	base := &ChatAgent{
		lessonsFn: func(string) string { queries++; return "X" },
		lessons:   &lessonFreezer{},
	}
	for _, key := range []string{"mainagent", "planner", "worker", "reporter", "auto"} {
		if got := base.WithExtraTools(nil).lessonsBlock("conv-D", key); got != "" {
			t.Errorf("%s must not receive lessons, got %q", key, got)
		}
	}
	if queries != 0 {
		t.Fatalf("queried %d times for non-CTF roles, want 0", queries)
	}
	for _, key := range []string{"triage", "command", "solver"} {
		if got := base.WithExtraTools(nil).lessonsBlock("conv-D", key); got != "X" {
			t.Errorf("%s must receive lessons, got %q", key, got)
		}
	}
}

// A nil lessonsFn renders nothing and does not panic.
func TestLessonsNilFn(t *testing.T) {
	base := &ChatAgent{lessons: &lessonFreezer{}}
	if got := base.WithExtraTools(nil).lessonsBlock("conv-E", "solver"); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}

// A nil freezer must still work (renders fresh), so a ChatAgent built without
// NewChatAgent cannot panic on the lessons path.
func TestLessonsNilFreezerStillRenders(t *testing.T) {
	c := &ChatAgent{lessonsFn: func(string) string { return "FRESH" }}
	if got := c.lessonsBlock("conv-F", "solver"); got != "FRESH" {
		t.Fatalf("got %q", got)
	}
}

// A nil freezer on the original degrades to "re-query each turn" rather than
// panicking. Production always installs one via NewChatAgent, so this documents
// the defensive branch rather than a live path.
func TestWithExtraToolsNilFreezerDoesNotPanic(t *testing.T) {
	c := &ChatAgent{lessonsFn: func(string) string { return "X" }}
	if got := c.WithExtraTools(nil).lessonsBlock("conv-G", "solver"); got != "X" {
		t.Fatalf("got %q, want X", got)
	}
}

// The memo must be bounded: entries are never deleted per-conversation, so a
// long-lived process would otherwise keep one block per (conversation, role).
func TestLessonFreezerIsBounded(t *testing.T) {
	f := &lessonFreezer{}
	renders := 0
	render := func() string { renders++; return "B" }

	for i := 0; i < lessonFreezerMaxEntries*2; i++ {
		f.block("conv-"+string(rune('A'+i%26))+string(rune('a'+(i/26)%26)), "solver", render)
	}
	f.mu.Lock()
	size := len(f.memo)
	f.mu.Unlock()
	if size > lessonFreezerMaxEntries {
		t.Fatalf("memo grew to %d entries, cap is %d", size, lessonFreezerMaxEntries)
	}

	// After eviction the freezer still works and is still a cache (a repeat lookup
	// of the same key does not re-render).
	f.block("hot", "solver", render)
	before := renders
	f.block("hot", "solver", render)
	if renders != before {
		t.Error("lookup after eviction should hit the freshly stored entry")
	}
}

// The freezer is safe to copy: ChatAgent.WithExtraTools does `copy := *c`, which
// `go vet`'s copylocks check rejects if ChatAgent ever holds a lock directly.
// This test documents the requirement; the real check is `go vet ./agent/`.
func TestChatAgentIsCopyable(t *testing.T) {
	c := &ChatAgent{lessons: &lessonFreezer{}}
	_ = *c // must compile without copylocks complaints
}
