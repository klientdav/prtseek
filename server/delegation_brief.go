package server

// Delegation briefing (架构层): what a child needs to know so it does not redo
// work someone else in the tree already did, and so the tree does not fork into
// five agents solving the same challenge in parallel.
//
// The observed failure, measured on real runs: the parent ran 217/157/525
// activity steps while its children ran 96–194 each. Delegation was not
// partitioning the work at all — it was duplicating it. Three concrete causes,
// each with its own section here:
//
//  1. The child received the task text plus a list of atomic observations, but
//     nothing about what the PARENT had already tried and ruled out. It repeated
//     the same probes.
//  2. Nothing told a child what its SIBLINGS were doing right now, so parallel
//     solvers converged on the same first idea.
//  3. Nothing told a child what the parent had already found, so a solver would
//     re-derive facts the coordinator established three turns earlier.
//
// The briefing is prose assembled from the DB (never model-authored), so it
// cannot drift from the actual record.

import (
	"fmt"
	"strings"

	"github.com/Autumn-27/artex/db"
)

const (
	// Briefing bounds. A child's opening message must stay small enough that it
	// does not itself become the context problem this file exists to prevent.
	briefingMaxSiblings  = 6
	briefingMaxDeadEnds  = 10
	briefingMaxFindings  = 20
	briefingMaxCharsEach = 240
)

// delegationBriefing renders the "what's already been done here" block injected
// into a child's task.
func (s *Server) delegationBriefing(parent *db.Conversation, rootID int64) string {
	var b strings.Builder

	// 1) What the parent already established: its verified flag (if any) and its
	//    most recent conclusions. These are facts, not instructions — the child
	//    may still disagree, but it starts from the same baseline.
	if flag := s.verifiedFlagOf(parent.ID); flag != "" {
		b.WriteString("【上游已确认】父会话已经通过 verify_flag 校验了 flag：\n    " + flag + "\n")
		b.WriteString("除非你有证据表明它是错的，否则不要重复求解——把你的工作放在验证它或补完复现路径上。\n\n")
	}
	if summary := s.recentConclusions(parent.ID, 6); summary != "" {
		b.WriteString("【父会话已得出的阶段性结论（可能不完全，供你跳过重推）】\n")
		b.WriteString(summary)
		b.WriteString("\n")
	}

	// 2) What the siblings are doing RIGHT NOW. Without this, parallel solvers
	//    all start with the same obvious idea and duplicate each other.
	if sibs := s.siblingBriefing(parent.ID); sibs != "" {
		b.WriteString("【同批并行的其他子 agent 正在做什么（别做重复的）】\n")
		b.WriteString(sibs)
		b.WriteString("\n")
	}

	return strings.TrimSpace(b.String())
}

// recentConclusions summarises the tail of a conversation's own reasoning, from
// its recorded text steps. Bounded hard: this is orientation, not a transcript.
func (s *Server) recentConclusions(convID int64, limit int) string {
	if s.m.pg == nil {
		return ""
	}
	rows, err := s.m.pg.Query(`SELECT COALESCE(summary,'')
	 FROM conversation_activities
	 WHERE conversation_id=$1 AND kind='text' AND is_error=false AND length(COALESCE(summary,''))>20
	 ORDER BY id DESC LIMIT $2`, convID, limit)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		if rows.Scan(&line) != nil {
			continue
		}
		line = clipEvidence(line, briefingMaxCharsEach)
		if strings.TrimSpace(line) != "" {
			lines = append(lines, "- "+line)
		}
	}
	// Oldest first reads better as a progression.
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return strings.Join(lines, "\n")
}

// siblingBriefing lists the other children of the same parent and the first line
// of each one's assignment, so a new child can carve out a distinct angle.
//
// It lists children of EVERY role, including same-role siblings: parallel solvers
// are exactly the case where convergence matters most (four solvers all starting
// with the same obvious idea). The new child is not yet in the table, so nothing
// needs excluding — an earlier filter on agent_key wrongly hid the whole batch.
func (s *Server) siblingBriefing(parentID int64) string {
	if s.m.pg == nil {
		return ""
	}
	rows, err := s.m.pg.Query(`SELECT c.id, c.agent_key, COALESCE(c.title,''), COALESCE(d.state,'')
	 FROM conversation_delegations d JOIN conversations c ON c.id=d.child_id
	 WHERE d.parent_id=$1
	 ORDER BY c.id DESC LIMIT $2`, parentID, briefingMaxSiblings)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id int64
		var key, title, state string
		if rows.Scan(&id, &key, &title, &state) != nil {
			continue
		}
		stateLabel := map[string]string{
			"running": "进行中", "completed": "已完成", "failed": "失败",
			"cancelled": "已取消", "interrupted": "已中断",
		}[state]
		if stateLabel == "" {
			stateLabel = state
		}
		lines = append(lines, fmt.Sprintf("- [%s · #%d · %s] %s", key, id, stateLabel, clipEvidence(title, briefingMaxCharsEach)))
	}
	return strings.Join(lines, "\n")
}

// deadEndsBlock reports routes that already failed in this tree, so a child does
// not retry them. Read from the shared evidence board's failure-shaped entries and
// from cancelled children's assignments.
func (s *Server) deadEndsBlock(parentID int64) string {
	if s.m.pg == nil {
		return ""
	}
	rows, err := s.m.pg.Query(`SELECT c.agent_key, COALESCE(c.title,'')
	 FROM conversation_delegations d JOIN conversations c ON c.id=d.child_id
	 WHERE d.parent_id=$1 AND d.state IN ('failed','cancelled')
	 ORDER BY c.id DESC LIMIT $2`, parentID, briefingMaxDeadEnds)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var key, title string
		if rows.Scan(&key, &title) != nil {
			continue
		}
		lines = append(lines, "- ["+key+"] 这条路线已经失败/取消："+clipEvidence(title, briefingMaxCharsEach))
	}
	if len(lines) == 0 {
		return ""
	}
	return "【已失败、不要重试的路线】\n" + strings.Join(lines, "\n") + "\n" +
		"（除非你有新证据说明失败原因是环境问题而不是思路错误。）"
}
