package server

import (
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// Appending to the clue page must accumulate, never replace — the page is the
// run's record and a single confused turn must not be able to erase it.
func TestAppendClueMarkdownAccumulates(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	f, err := pg.CreateConvFolder("clue-append", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conv_folders WHERE id=$1`, f.ID) })

	if err := pg.AppendClueMarkdown(f.ID, "\n\n### 第一"+"\n\n魔数 4F5E12A0\n"); err != nil {
		t.Fatal(err)
	}
	if err := pg.AppendClueMarkdown(f.ID, "\n\n### 第二"+"\n\n命中 libUE4.so\n"); err != nil {
		t.Fatal(err)
	}
	got, err := pg.GetConvFolder(f.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.ClueMarkdown, "第一") || !strings.Contains(got.ClueMarkdown, "第二") {
		t.Fatalf("both entries must survive:\n%s", got.ClueMarkdown)
	}
	// Appending must not bump updated_at (the page is a document, not status).
	if got.UpdatedAt.After(f.UpdatedAt.Add(1e9)) {
		t.Error("appending a clue should not reorder the task list")
	}
}

// The verified flag a conversation recorded is readable by the host, so a parent
// can learn its child's answer without parsing prose.
func TestVerifiedFlagOf(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	c, err := pg.CreateConversation("solver", "flag conv", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, c.ID) })

	if got := s.verifiedFlagOf(c.ID); got != "" {
		t.Fatalf("no verify row yet, got %q", got)
	}
	detail := `{"verified":true,"flag":"CTF2{abc-123}","reason":"ok"}`
	if _, err := pg.AppendConvActivity(c.ID, db.Activity{
		Kind: "tool_result", Tool: "verify_flag", Detail: detail,
	}); err != nil {
		t.Fatal(err)
	}
	if got := s.verifiedFlagOf(c.ID); got != "CTF2{abc-123}" {
		t.Errorf("verifiedFlagOf = %q", got)
	}

	// An unverified result must not be reported as a verified flag.
	c2, _ := pg.CreateConversation("solver", "unverified", nil)
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, c2.ID) })
	_, _ = pg.AppendConvActivity(c2.ID, db.Activity{
		Kind: "tool_result", Tool: "verify_flag", Detail: `{"verified":false,"flag":"flag{x}"}`,
	})
	if got := s.verifiedFlagOf(c2.ID); got != "" {
		t.Errorf("unverified flag leaked as verified: %q", got)
	}
}

