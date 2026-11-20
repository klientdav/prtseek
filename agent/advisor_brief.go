package agent

// Advisor dossier assembly: turning a stuck run's own bookkeeping into the small
// curated brief the judgement model reads (see advisor.go).
//
// Everything here reads sources the run already maintains — the hypothesis
// ledger, the shared evidence board, the run info attached to the context. No new
// bookkeeping is introduced, so a missing source degrades the brief rather than
// breaking the consult.

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Autumn-27/artex/advisor"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
)

// briefObjective renders what the run is trying to do.
//
// Sources, in order: the pinned goal on the conversation (chat runs), then the
// worker intent / task goal (task runs). All are short by construction — the brief
// must not become a second copy of the context.
func briefObjective(ctx context.Context) string {
	if v := strings.TrimSpace(intercept.ObjectiveFromContext(ctx)); v != "" {
		return v
	}
	ri := RunInfoFrom(ctx)
	var parts []string
	if ri.TaskID > 0 {
		parts = append(parts, "task_id="+itoaStr(ri.TaskID))
	}
	if ri.IntentID > 0 {
		parts = append(parts, "intent_id="+itoaStr(ri.IntentID))
	}
	if v := strings.TrimSpace(ri.SessionID); v != "" {
		parts = append(parts, "session="+v)
	}
	if len(parts) == 0 {
		return "（本次运行没有显式目标文本；从下面的已确认事实和失败记录推断它在解什么）"
	}
	return "（本次运行没有显式目标文本，参考标识：" + strings.Join(parts, " ") + "）"
}

func itoaStr(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// recentAttempts renders the ledger tail as "what I did → what came of it".
// The outcome is what the advisor needs: an action with no result is a fact about
// the action, not about the target.
func recentAttempts(l *HypothesisLedger, n int) []string {
	if l == nil || len(l.Entries) == 0 {
		return nil
	}
	entries := l.Entries
	if len(entries) > n {
		entries = entries[len(entries)-n:]
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		line := e.Action
		if e.Path != "" {
			line = "[" + e.Path + "] " + line
		}
		if strings.TrimSpace(e.Actual) == "" {
			line += "  → 无新增证据"
		} else {
			line += "  → " + e.Actual
		}
		if e.Expected != "" {
			line += "（原本预期：" + e.Expected + "）"
		}
		out = append(out, line)
	}
	return out
}

// pathCount reports how many actions this run has spent on one named path.
func pathCount(l *HypothesisLedger, path string) int {
	if l == nil || path == "" {
		return 0
	}
	n := 0
	for _, e := range l.Entries {
		if e.Path == path {
			n++
		}
	}
	return n
}

// rootConversationIDBestEffort walks up the delegation chain to the tree root so
// every agent in one tree reads the same board. Falls back to the id itself.
func rootConversationIDBestEffort(pg *db.DB, id int64) int64 {
	root := id
	if err := pg.QueryRow(`WITH RECURSIVE lineage(id) AS (
	 SELECT $1 UNION ALL SELECT d.parent_id FROM conversation_delegations d JOIN lineage l ON d.child_id=l.id
	) SELECT id FROM lineage WHERE id NOT IN (SELECT child_id FROM conversation_delegations) LIMIT 1`, id).Scan(&root); err != nil {
		return id
	}
	return root
}

// boardObservations renders the tree's shared evidence for the brief.
//
// These are OBSERVATIONS by construction (share_evidence refuses verdict-shaped
// claims), which is exactly what an advisor needs: facts to reason from, not
// someone else's conclusion to argue with. Bounded to the newest handful.
func boardObservations(ctx context.Context) []string {
	store := EvidenceStore
	if store == nil {
		return nil
	}
	convID := conversationForWork(ctx)
	if convID <= 0 {
		return nil
	}
	pg := store()
	if pg == nil {
		return nil
	}
	root := rootConversationIDBestEffort(pg, convID)
	rows, err := pg.ListSharedEvidence(root, 200)
	if err != nil || len(rows) == 0 {
		return nil
	}
	if len(rows) > 10 {
		rows = rows[len(rows)-10:]
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Claim)
	}
	return out
}

func init() {
	advisor.EnrichBrief = enrichAdvisorBrief
}

func enrichAdvisorBrief(ctx context.Context, brief advisor.Brief) advisor.Brief {
	if strings.TrimSpace(brief.Role) == "" {
		brief.Role = intercept.RoleFromContext(ctx)
	}
	if strings.TrimSpace(brief.Objective) == "" {
		brief.Objective = briefObjective(ctx)
	}
	if len(brief.Evidence) == 0 {
		brief.Evidence = boardObservations(ctx)
	}
	if len(brief.Attempted) == 0 {
		if dir := intercept.WorkingDirectoryFromContext(ctx); dir != "" {
			if ledger, err := loadLedger(dir); err == nil {
				brief.Attempted = recentAttempts(ledger, 12)
			}
		}
	}
	return brief
}

// consultAdvisorForStall is the shared entry point for automatic and manual
// consults. The advisor package reserves an in-flight slot atomically before
// provider work, so concurrent triggers share one budget.
func consultAdvisorForStall(ctx context.Context, brief advisor.Brief) (advisor.Advice, bool) {
	sid := RunInfoFrom(ctx).SessionID
	if sid == "" {
		sid = intercept.SessionKeyFromContext(ctx)
	}
	if sid == "" {
		sid = transcript.SessionIDFrom(ctx)
	}
	if sid == "" {
		sid = "__default__"
	}
	return advisor.ConsultSession(ctx, sid, brief)
}

// NewConsultAdvisorTool lets a run explicitly request judgement without first
// generating a mechanical stall. It carries no tool-execution authority.
func NewConsultAdvisorTool() actool.CoreTool {
	return readTool("consult_advisor",
		"需要判断、存在冲突假设或下一步不明确时，向配置的判断模型咨询一次。只提供近期账本和共享证据摘要，不会发送完整对话；与自动停滞触发共享预算和冷却。",
		obj(map[string]any{
			"question": str("需要判断的具体问题，说明冲突假设或决策点"),
			"evidence": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "可选：与本次问题直接相关的客观证据（最多10条）"},
		}, "question"),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			var in struct { Question string `json:"question"`; Evidence []string `json:"evidence"` }
			if err := json.Unmarshal(raw, &in); err != nil {
				return actool.Errorf("无效参数"), nil
			}
			if strings.TrimSpace(in.Question) == "" || len([]rune(in.Question)) > 2000 || len(in.Evidence) > 10 {
				return actool.Errorf("question 必填且不超过2000字，evidence 最多10条"), nil
			}
			if !advisor.Available() {
				return actool.Errorf("未配置可用的判断模型"), nil
			}
			adv, ok := consultAdvisorForStall(ctx, advisor.Brief{StuckOn: in.Question, Evidence: in.Evidence})
			if !ok {
				return jsonResult(map[string]any{"consulted": false, "reason": "另一次判断调用正在进行，或同一问题刚刚问过；稍等重试或换个问题即可"})
			}
			return jsonResult(map[string]any{"consulted": !adv.Fallback, "fallback": adv.Fallback, "advice": adv.Text, "model": adv.Model})
		})
}
