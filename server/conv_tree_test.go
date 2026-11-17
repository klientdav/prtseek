package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// newTreeServer builds a minimal Server backed by the test SQLite DB, with the
// delegation + shared-evidence tables present.
func newTreeServer(t *testing.T) *Server {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("test SQLite not configured")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &Server{ctx: ctx, m: &Manager{pg: pg, dir: t.TempDir(), tasks: map[string]*Task{}},
		chatBusy: map[string]bool{}, chatCancel: map[string]context.CancelCauseFunc{}}
	if err := s.initAgentWorkflows(); err != nil {
		t.Fatal(err)
	}
	wireEvidence(pg)
	return s
}

// The sidebar tree needs parent_id on the conversation list, and a folder count
// on the parent row. Children must not also appear as top-level threads.
func TestConversationListExposesDelegationTree(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	parent, err := pg.CreateConversation("command", "tree parent", nil)
	if err != nil {
		t.Fatal(err)
	}
	child, err := pg.CreateConversation("solver", "tree child", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`INSERT INTO conversation_delegations(parent_id,child_id) VALUES($1,$2)`, parent.ID, child.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM conversations WHERE id IN ($1,$2)`, parent.ID, child.ID)
	})

	w := retestRequest(s.pgListConversations, http.MethodGet, 0, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body)
	}
	var body struct {
		Conversations []conversationListItem `json:"conversations"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var gotParent, gotChild *conversationListItem
	for i := range body.Conversations {
		switch body.Conversations[i].ID {
		case parent.ID:
			gotParent = &body.Conversations[i]
		case child.ID:
			gotChild = &body.Conversations[i]
		}
	}
	if gotParent == nil || gotChild == nil {
		t.Fatalf("parent/child missing from list")
	}
	if gotParent.ChildCount != 1 {
		t.Errorf("parent child_count = %d, want 1", gotParent.ChildCount)
	}
	if gotChild.ParentID == nil || *gotChild.ParentID != parent.ID {
		t.Errorf("child parent_id = %v, want %d", gotChild.ParentID, parent.ID)
	}
	if gotParent.ParentID != nil {
		t.Errorf("root must have no parent_id, got %d", *gotParent.ParentID)
	}
}

// A pinned child stays top-level: the operator pinned it deliberately.
func TestPinnedChildStaysTopLevel(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	parent, _ := pg.CreateConversation("command", "pin parent", nil)
	child, _ := pg.CreateConversation("solver", "pin child", nil)
	if _, err := pg.Exec(`INSERT INTO conversation_delegations(parent_id,child_id) VALUES($1,$2)`, parent.ID, child.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.UpdateConversation(child.ID, db.ConversationPatch{Pinned: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM conversations WHERE id IN ($1,$2)`, parent.ID, child.ID)
	})
	w := retestRequest(s.pgListConversations, http.MethodGet, 0, "")
	var body struct {
		Conversations []conversationListItem `json:"conversations"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, item := range body.Conversations {
		if item.ID == child.ID && item.ParentID != nil {
			t.Error("a pinned child must not be folded under its parent")
		}
	}
}

func boolPtr(b bool) *bool { return &b }

// The delegation tree endpoint must include the root itself (parent 0) so the
// panel can render the whole forest from any node.
func TestDelegationTreeIncludesRoot(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	root, _ := pg.CreateConversation("triage", "tree root", nil)
	mid, _ := pg.CreateConversation("command", "tree mid", nil)
	leaf, _ := pg.CreateConversation("solver", "tree leaf", nil)
	for _, edge := range [][2]int64{{root.ID, mid.ID}, {mid.ID, leaf.ID}} {
		if _, err := pg.Exec(`INSERT INTO conversation_delegations(parent_id,child_id) VALUES($1,$2)`, edge[0], edge[1]); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM conversations WHERE id IN ($1,$2,$3)`, root.ID, mid.ID, leaf.ID)
	})
	// Ask from the middle node: the tree must still be rooted at the top.
	w := retestRequest(s.conversationDelegationTree, http.MethodGet, mid.ID, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body)
	}
	var body struct {
		RootID int64 `json:"root_id"`
		Items  []struct {
			ID       int64 `json:"id"`
			ParentID int64 `json:"parent_id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.RootID != root.ID {
		t.Errorf("root_id = %d, want %d", body.RootID, root.ID)
	}
	if len(body.Items) != 3 {
		t.Fatalf("tree has %d nodes, want 3", len(body.Items))
	}
	byID := map[int64]int64{}
	for _, item := range body.Items {
		byID[item.ID] = item.ParentID
	}
	if byID[root.ID] != 0 || byID[mid.ID] != root.ID || byID[leaf.ID] != mid.ID {
		t.Errorf("unexpected edges: %v", byID)
	}
}

// Shared evidence is scoped to a tree and deduplicated on identical claims.
func TestSharedEvidenceScopedAndDeduped(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	a, _ := pg.CreateConversation("solver", "ev A", nil)
	b, _ := pg.CreateConversation("solver", "ev B", nil)
	if _, err := pg.Exec(`INSERT INTO conversation_delegations(parent_id,child_id) VALUES($1,$2)`, a.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM shared_evidence WHERE root_id=$1`, a.ID)
		_, _ = pg.Exec(`DELETE FROM conversations WHERE id IN ($1,$2)`, a.ID, b.ID)
	})
	if root := pg.ConversationRoot(b.ID); root != a.ID {
		t.Fatalf("ConversationRoot(child) = %d, want %d", root, a.ID)
	}
	row, created, err := pg.AppendSharedEvidence(db.SharedEvidence{
		RootID: pg.ConversationRoot(b.ID), AuthorID: b.ID, AuthorKey: "solver",
		Kind: "bytes", Claim: "p.bin starts with 4F 5E 12 A0, size 1048576", Refs: "/work/p.bin + xxd | head",
	})
	if err != nil || !created {
		t.Fatalf("first insert: created=%v err=%v", created, err)
	}
	// A sibling observing the same fact is confirmation, not a second entry.
	if _, created2, err := pg.AppendSharedEvidence(db.SharedEvidence{
		RootID: a.ID, AuthorID: a.ID, AuthorKey: "command",
		Kind: "bytes", Claim: "p.bin starts with 4F 5E 12 A0, size 1048576", Refs: "/work/p.bin",
	}); err != nil || created2 {
		t.Fatalf("duplicate claim should not create a row: created=%v err=%v", created2, err)
	}
	rows, err := pg.ListSharedEvidence(a.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != row.ID {
		t.Fatalf("board has %d rows, want 1 (id %d)", len(rows), row.ID)
	}
	// A different tree must not see it.
	other, _ := pg.CreateConversation("solver", "ev other", nil)
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, other.ID) })
	if rows, _ := pg.ListSharedEvidence(pg.ConversationRoot(other.ID), 0); len(rows) != 0 {
		t.Errorf("an unrelated tree saw %d rows", len(rows))
	}
}

// The injected block must present entries as observations and must not smuggle
// them in as conclusions.
func TestSharedEvidenceBlockWording(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	root, _ := pg.CreateConversation("command", "block root", nil)
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM shared_evidence WHERE root_id=$1`, root.ID)
		_, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, root.ID)
	})
	if _, _, err := pg.AppendSharedEvidence(db.SharedEvidence{
		RootID: root.ID, AuthorID: root.ID, AuthorKey: "command",
		Kind: "file", Claim: "fw_a is ELF64, 28416 bytes, entry 0x401050", Refs: "/work/fw_a, readelf -h",
	}); err != nil {
		t.Fatal(err)
	}
	block := s.sharedEvidenceBlock(root.ID, root.ID)
	for _, want := range []string{"客观观察", "不是结论", "结论要你自己下", "fw_a is ELF64"} {
		if !strings.Contains(block, want) {
			t.Errorf("block missing %q:\n%s", want, block)
		}
	}
}
