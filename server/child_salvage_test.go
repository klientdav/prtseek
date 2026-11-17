package server

import (
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/harness"
)

// seedSalvageChild 创建 parent→child 委派对，注册清理，返回 server、pg、child id。
func seedSalvageChild(t *testing.T) (*Server, *db.DB, int64) {
	t.Helper()
	s := newTreeServer(t)
	pg := s.m.pg
	parent, _ := pg.CreateConversation("command", "salvage parent", nil)
	child, _ := pg.CreateConversation("solver", "salvage child", nil)
	if _, err := pg.Exec(`INSERT INTO conversation_delegations(parent_id,child_id) VALUES($1,$2)`, parent.ID, child.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM shared_evidence WHERE root_id=$1`, parent.ID)
		_, _ = pg.Exec(`DELETE FROM conversation_activities WHERE conversation_id IN ($1,$2)`, parent.ID, child.ID)
		_, _ = pg.Exec(`DELETE FROM conversation_delegations WHERE parent_id=$1`, parent.ID)
		_, _ = pg.Exec(`DELETE FROM conversations WHERE id IN ($1,$2)`, parent.ID, child.ID)
	})
	return s, pg, child.ID
}

func salvagedBoardRows(t *testing.T, pg *db.DB, root int64) []db.SharedEvidence {
	t.Helper()
	rows, err := pg.ListSharedEvidence(root, 0)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func salvageChildNoteCount(t *testing.T, pg *db.DB, childID int64) int {
	t.Helper()
	var n int
	if err := pg.QueryRow(`SELECT COUNT(*) FROM conversation_activities
	 WHERE conversation_id=$1 AND kind='text' AND summary LIKE '%抢救%'`, childID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func seedToolResult(pg *db.DB, childID int64, useID, tool, detail string, isErr bool) {
	_, _ = pg.AppendConvActivity(childID, db.Activity{Kind: "tool_use", Tool: tool, ToolUseID: useID,
		Summary: tool, Detail: `{"command":"` + tool + ` run"}`})
	_, _ = pg.AppendConvActivity(childID, db.Activity{Kind: "tool_result", Tool: tool, ToolUseID: useID,
		IsError: isErr, Summary: detail, Detail: detail})
}

func TestSalvageChildEvidenceFiltersAndWrites(t *testing.T) {
	s, pg, child := seedSalvageChild(t)
	root := pg.ConversationRoot(child)
	seedToolResult(pg, child, "u1", "Bash", "GET /api/ver returned 200 with build=1.7.2, path /opt/app/config.json", false)
	seedToolResult(pg, child, "u2", "Bash", "分析完成，这个文件看起来是混淆过的程序", false)
	seedToolResult(pg, child, "u3", "Bash", "found flag{d3adbeef-c0de} inside strings dump", false)
	seedToolResult(pg, child, "u4", "Bash", "connection refused to 10.0.160.240:5000, errno=111", true)

	s.salvageChildEvidence(child)

	rows := salvagedBoardRows(t, pg, root)
	if len(rows) != 2 {
		t.Fatalf("board has %d rows, want 2 (prose and flag rows must be filtered)", len(rows))
	}
	for _, r := range rows {
		if r.AuthorID != child || r.AuthorKey != "solver" || r.Kind != "salvaged" {
			t.Errorf("bad row author/kind: %+v", r)
		}
		if !strings.Contains(r.Refs, "Bash") || !strings.Contains(r.Refs, "tool_result") {
			t.Errorf("refs should name tool and row: %q", r.Refs)
		}
	}
	if n := salvageChildNoteCount(t, pg, child); n != 1 {
		t.Errorf("child note rows = %d, want 1", n)
	}
}

func TestSalvageChildEvidenceDedupesOnRerun(t *testing.T) {
	s, pg, child := seedSalvageChild(t)
	root := pg.ConversationRoot(child)
	seedToolResult(pg, child, "u1", "Bash", "banner shows version 2.3.1 at /usr/bin/target", false)

	s.salvageChildEvidence(child)
	s.salvageChildEvidence(child)

	rows := salvagedBoardRows(t, pg, root)
	if len(rows) != 1 {
		t.Fatalf("rerun duplicated the row: %d rows", len(rows))
	}
}

func TestSalvageNeededPredicate(t *testing.T) {
	cases := []struct {
		reason harness.TerminalReason
		err    error
		want   bool
	}{
		{harness.ReasonCompleted, nil, false},
		{"", nil, true}, // ctx cancelled before any terminal event
		{harness.ReasonMaxTurns, nil, true},
		{harness.ReasonTimeout, nil, true},
		{harness.ReasonAbortedTools, contextCancelled(), true},
		{"model_error", errDummySalvage(), true},
	}
	for i, c := range cases {
		if got := salvageNeeded(c.reason, c.err); got != c.want {
			t.Errorf("case %d (%q): got %v, want %v", i, c.reason, got, c.want)
		}
	}
}

func TestSalvageChildEvidenceCapsRows(t *testing.T) {
	s, pg, child := seedSalvageChild(t)
	root := pg.ConversationRoot(child)
	for i := 0; i < 10; i++ {
		seedToolResult(pg, child, useIDFor(i), "Bash", "output chunk with offset 0x1000 size "+string(rune('0'+i))+" bytes", false)
	}
	s.salvageChildEvidence(child)
	rows := salvagedBoardRows(t, pg, root)
	if len(rows) > salvageMaxRows {
		t.Fatalf("board has %d rows, cap is %d", len(rows), salvageMaxRows)
	}
}

func TestSalvageRefFallbackWithoutToolUsePair(t *testing.T) {
	s, pg, child := seedSalvageChild(t)
	root := pg.ConversationRoot(child)
	_, _ = pg.AppendConvActivity(child, db.Activity{Kind: "tool_result", Tool: "Read",
		ToolUseID: "orphan-id", Summary: "file bytes 4F 5E 12 A0", Detail: "file bytes 4F 5E 12 A0"})

	s.salvageChildEvidence(child)
	rows := salvagedBoardRows(t, pg, root)
	if len(rows) != 1 {
		t.Fatalf("board has %d rows, want 1", len(rows))
	}
	// 无配对 tool_use 行时退回「<工具> — 子会话#<id> tool_result #<行>」形态；
	// 连工具名都没有才会落到「（工具输出）」尾巴。
	if !strings.Contains(rows[0].Refs, "Read") || !strings.Contains(rows[0].Refs, "tool_result") {
		t.Errorf("fallback refs missing tool/row pointer: %q", rows[0].Refs)
	}
}

func TestSalvageSkipsFlagLiteralDeepInDetail(t *testing.T) {
	s, pg, child := seedSalvageChild(t)
	root := pg.ConversationRoot(child)
	_, _ = pg.AppendConvActivity(child, db.Activity{Kind: "tool_result", Tool: "Bash",
		Summary: "scan complete", Detail: "scan complete\noffsets 0x100 0x200 0x300\nflag{sneaky-hidden}"})

	s.salvageChildEvidence(child)
	if rows := salvagedBoardRows(t, pg, root); len(rows) != 0 {
		t.Fatalf("flag literal deeper in the detail must be blocked, got %d rows", len(rows))
	}
}

func TestSalvageNilPGNoop(t *testing.T) {
	s := &Server{m: &Manager{}}
	s.salvageChildEvidence(1) // must not panic
}

func TestSalvageChildWithNoToolResults(t *testing.T) {
	s, pg, child := seedSalvageChild(t)
	root := pg.ConversationRoot(child)
	_, _ = pg.AppendConvActivity(child, db.Activity{Kind: "text", Summary: "正在读取题目"})

	s.salvageChildEvidence(child)
	if rows := salvagedBoardRows(t, pg, root); len(rows) != 0 {
		t.Fatalf("no tool results means no rows, got %d", len(rows))
	}
	if n := salvageChildNoteCount(t, pg, child); n != 0 {
		t.Errorf("no salvage means no note, got %d", n)
	}
}

func useIDFor(i int) string { return time.Now().Format("150405") + "-" + string(rune('a'+i)) }

func contextCancelled() error { return errCancelledSalvage{} }

type errCancelledSalvage struct{}

func (errCancelledSalvage) Error() string { return "context canceled" }

func errDummySalvage() error { return errDummySalvageType{} }

type errDummySalvageType struct{}

func (errDummySalvageType) Error() string { return "model error" }
