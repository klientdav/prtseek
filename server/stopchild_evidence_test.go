package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// When a parent stops a child, the result must show what the child observed in
// the minutes before the stop. The stall verdict that motivated the stop is
// often minutes old; a child running a long tool can have fresh findings land
// between "the parent decided" and "the cancel fires". Advisory, not a veto —
// the stop still happens.
func TestStopChildSurfacesRecentEvidence(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	parent, err := pg.CreateConversation("solver", "evidence parent", nil)
	if err != nil {
		t.Fatal(err)
	}
	child, err := pg.CreateConversation("solver", "evidence child", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id IN ($1,$2)`, parent.ID, child.ID) })
	_, _ = pg.Exec(`INSERT INTO conversation_delegations(parent_id, child_id, state) VALUES ($1,$2,'running')`, parent.ID, child.ID)
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversation_delegations WHERE child_id=$1`, child.ID) })

	// A fresh tool_result and a fresh text note — both must surface.
	_, _ = pg.AppendConvActivity(child.ID, db.Activity{Kind: "tool_result", Tool: "kali_exec", Summary: "decode 输出 387 字节，头部 magic=XZ"})
	_, _ = pg.AppendConvActivity(child.ID, db.Activity{Kind: "text", Summary: "发现解压后第二段有第二个 flag 检查分支"})
	// An old row outside the window must NOT surface.
	_, _ = pg.Exec(`UPDATE conversation_activities SET created_at=$2 WHERE conversation_id=$1 AND kind='tool_result'`, child.ID,
		time.Now().Add(-30*time.Minute).Format("2006-01-02 15:04:05.999999999"))

	tool := s.stopChildTool(parent)
	in, _ := json.Marshal(map[string]any{"conversation_id": child.ID, "reason": "test evidence"})
	res, err := tool.Call(context.Background(), in, nil)
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	body := res.Flatten()
	if !strings.Contains(body, "recent_evidence") {
		t.Fatalf("fresh evidence must surface in the stop result: %s", body)
	}
	if !strings.Contains(body, "387") {
		t.Errorf("the kali_exec observation must be in recent_evidence: %s", body)
	}
	if !strings.Contains(body, "flag 检查") {
		t.Errorf("the text observation must be in recent_evidence: %s", body)
	}
	// The 30-minute-old row must NOT surface — the window is 5 minutes.
	if strings.Contains(body, "第二条") {
		t.Errorf("an out-of-window row must not surface: %s", body)
	}
}
