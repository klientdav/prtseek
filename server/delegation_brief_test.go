package server

import (
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// The briefing must tell a child what the parent already established, what its
// siblings are doing, and which routes already failed — the three things whose
// absence made delegation duplicate work instead of partitioning it.
func TestDelegationBriefingContent(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	parent, _ := pg.CreateConversation("command", "coordinator", nil)
	sib, _ := pg.CreateConversation("solver", "分析 p.bin 的 pak 结构", nil)
	dead, _ := pg.CreateConversation("solver", "尝试解 rc4 失败", nil)
	for _, e := range [][2]int64{{parent.ID, sib.ID}, {parent.ID, dead.ID}} {
		if _, err := pg.Exec(`INSERT INTO conversation_delegations(parent_id,child_id) VALUES($1,$2)`, e[0], e[1]); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM conversations WHERE id IN ($1,$2,$3)`, parent.ID, sib.ID, dead.ID)
	})
	if _, err := pg.Exec(`UPDATE conversation_delegations SET state='failed' WHERE child_id=$1`, dead.ID); err != nil {
		t.Fatal(err)
	}
	// parent's own conclusions
	for _, line := range []string{
		"确认 p.bin 是 UE pak，魔数 4F5E12A0",
		"接口 /api/ver 返回 build 1.7.2",
	} {
		if _, err := pg.AppendConvActivity(parent.ID, db.Activity{Kind: "text", Summary: line, Detail: line}); err != nil {
			t.Fatal(err)
		}
	}

	brief := s.delegationBriefing(parent, parent.ID)
	for _, want := range []string{"父会话已得出", "4F5E12A0", "同批并行", "pak 结构"} {
		if !strings.Contains(brief, want) {
			t.Errorf("briefing missing %q:\n%s", want, brief)
		}
	}
	dead2 := s.deadEndsBlock(parent.ID)
	if !strings.Contains(dead2, "不要重试") || !strings.Contains(dead2, "rc4") {
		t.Errorf("dead-end block missing:\n%s", dead2)
	}
}

// A verified flag in the parent must be stated up front so the child does not
// re-solve the challenge.
func TestDelegationBriefingLeadsWithVerifiedFlag(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	parent, _ := pg.CreateConversation("command", "has flag", nil)
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, parent.ID) })
	_, _ = pg.AppendConvActivity(parent.ID, db.Activity{
		Kind: "tool_result", Tool: "verify_flag",
		Detail: `{"verified":true,"flag":"CTF2{parent}"}`,
	})
	brief := s.delegationBriefing(parent, parent.ID)
	if !strings.Contains(brief, "CTF2{parent}") || !strings.Contains(brief, "上游已确认") {
		t.Errorf("briefing must lead with the verified flag:\n%s", brief)
	}
}

// Bounds: a long-running tree must not turn the briefing into a second context
// problem.
func TestDelegationBriefingBounded(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	parent, _ := pg.CreateConversation("command", "long tree", nil)
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, parent.ID) })
	for i := 0; i < 40; i++ {
		if _, err := pg.AppendConvActivity(parent.ID, db.Activity{
			Kind: "text", Summary: strings.Repeat("x", 400), Detail: strings.Repeat("x", 400),
		}); err != nil {
			t.Fatal(err)
		}
	}
	brief := s.delegationBriefing(parent, parent.ID)
	// 6 conclusions × ~240 chars plus headers.
	if len(brief) > 4000 {
		t.Errorf("briefing too large: %d chars", len(brief))
	}
	if strings.Count(brief, "- ") > 8 {
		t.Errorf("too many conclusion lines: %d", strings.Count(brief, "- "))
	}
}
