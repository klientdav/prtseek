package server

// check_children: the parent's window into its running children (架构层).
//
// THE FAILURE. Delegation is synchronous by default, so a parent literally cannot
// look in on a child while it works. What it can do is what happened in the
// measured benchmark run: fire off five `delegate_agents` in parallel, then keep
// exploring on its own and never once look at what the children are doing. When a
// child spent 20 minutes on a wrong hypothesis, the parent found out only after it
// returned, having spent the same 20 minutes on the same hypothesis.
//
// THE SECOND FAILURE, which this file now exists to prevent: the watcher itself
// became a context bomb. A first cut returned, per child, six recent actions, the
// last assistant text, the terminal result, the shared-evidence claims, AND every
// artifact file the child had written. Measured against this build's own session
// directories:
//
//	per child, worst case        27,428 chars  (~6.9k tokens)
//	x8 children (default limit) 219,424 chars  (~55k tokens)
//	x20 children (max limit)    548,560 chars  (~137k tokens — more than a 128k window)
//
// So a parent that did the right thing and watched its children would blow up its
// own context in two calls, then spend the rest of the run compacting instead of
// solving. A monitoring tool that costs more than the thing it monitors is worse
// than no monitoring tool.
//
// THE DESIGN NOW. Three hard rules:
//
//  1. SIZE IS BOUNDED BY A CONSTANT, not by the number of children or files.
//     The whole payload is capped at checkChildrenMaxChars (6k chars ≈ 1.5k
//     tokens) and every field inside has its own cap. Exceeding a cap produces a
//     pointer, never silence.
//
//  2. DEFAULT IS A DIGEST. The default call answers "is anything wrong, and
//     where?" — id, state, elapsed, steps, a few actions, a stall verdict, a
//     flag. That is ~200 chars per child. Detail is opt-in.
//
//  3. DETAIL IS FETCHED, NOT ACCUMULATED. `conversation_id` returns one child's
//     full picture; `artifacts` returns the file list. Both are deliberate
//     follow-ups the parent makes when the digest says something is wrong, so the
//     cost lands on the run that needs it and a healthy check stays nearly free.
//
// The artifact list is the biggest win: it used to be inlined for every child
// (24.8k chars for the 415-file workspace alone). It is now a COUNT in the digest
// plus a capped list on request.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// Budgets. Every constant here is a context cost the parent pays on each call,
// so they are sized together: a full 8-child digest must fit in one screen, and
// the detailed view of one child must fit in one tool result without hitting the
// output cap.
// envelopeReserve is headroom for JSON structure the per-child estimator cannot
// see (envelope keys, the note paragraph, key repetition).
const envelopeReserve = 1200

const (
	// checkChildrenDefaultLimit is how many children a digest covers.
	checkChildrenDefaultLimit = 8
	// checkChildrenMaxLimit bounds an explicit limit.
	checkChildrenMaxLimit = 20
	// checkChildrenMaxChars is the hard ceiling on the whole payload.
	checkChildrenMaxChars = 6000

	// Per-field caps.
	childTitleChars      = 60
	childActionChars     = 70
	childActionResultDo  = 6 // how many recent actions the detail view shows
	childDigestActions   = 3 // the digest only needs enough to recognise a loop
	childDetailTextChars = 700
	childDetailResultChr = 1200
	childArtifactChars   = 2000 // cap for the LISTED artifact names
	childArtifactMax     = 40   // how many names an artifacts call lists
)

// childSnapshot is one child's observable state. Fields are filled according to
// the requested depth: digest fills the cheap ones, detail fills everything.
type childSnapshot struct {
	ID       int64  `json:"conversation_id"`
	AgentKey string `json:"agent_key"`
	State    string `json:"state"`
	Running  bool   `json:"running"`
	Title    string `json:"title,omitempty"`

	// ElapsedMinutes is wall-clock since the child's first activity record.
	ElapsedMinutes float64 `json:"elapsed_minutes"`
	Steps          int     `json:"steps"`
	ToolCalls      int     `json:"tool_calls"`

	// LastActions are compact "tool: first line of input" strings, oldest first.
	LastActions []string `json:"last_actions,omitempty"`
	// Stall is a mechanical verdict, not a model judgement. It is the single most
	// useful digest field: it answers "is this child going in circles".
	Stall *stallVerdict `json:"stall,omitempty"`

	// Flag is set when the child verified one. Promoted to the digest because a
	// solved child changes what the parent should do next.
	Flag string `json:"flag,omitempty"`

	// --- detail-only fields ---
	LastText    string   `json:"last_text,omitempty"`
	LastResult  string   `json:"last_result,omitempty"`
	Evidence    []string `json:"shared_observations,omitempty"`
	ArtifactCnt int      `json:"artifact_count,omitempty"`
	// Notes carries the truncations/pointers this snapshot applied, so the model
	// knows what it is NOT seeing instead of assuming the digest is complete.
	Notes []string `json:"notes,omitempty"`
}

// stallVerdict reports whether the child's recent tool use looks repetitive.
type stallVerdict struct {
	Repeated    bool   `json:"repeated"`
	Signature   string `json:"signature,omitempty"`
	Count       int    `json:"count,omitempty"`
	Explanation string `json:"explanation"`
}

func (s *Server) checkChildrenTool(parent *db.Conversation) actool.CoreTool {
	schema := objSchema(map[string]any{
		"conversation_id": map[string]any{"type": "integer", "description": "指定则只看这一个子会话，并返回详细版（最近文字、最终结果、共享观察、产物数量）。省略则返回全部子会话的紧凑摘要。"},
		"artifacts":       map[string]any{"type": "boolean", "description": "true = 配合 conversation_id，只列这个子会话工作目录里真实存在的文件（最多 40 个）。要读产物时用它，不要猜路径。"},
		"limit":           map[string]any{"type": "integer", "description": "摘要模式下最多返回几条，默认 8，上限 20。"},
	})
	return wrTool("check_children",
		"查看本会话派出去的子 agent **此刻**在做什么。**默认返回紧凑摘要**（每个子会话一行：状态、时长、步数、最近动作、是否在原地打转），整次调用有硬性大小上限，正常巡查几乎不占上下文。"+
			"发现某个子会话有问题时，再用 conversation_id 取它的详细版；要读它产出的文件时加 artifacts=true 拿到真实文件名。"+
			"派完任务后每隔几分钟调一次摘要即可。只读，不会影响子会话。",
		schema,
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			var req struct {
				ConversationID int64 `json:"conversation_id"`
				Artifacts      bool  `json:"artifacts"`
				Limit          int   `json:"limit"`
			}
			_ = json.Unmarshal(raw, &req)
			switch {
			case req.ConversationID > 0 && req.Artifacts:
				return s.childArtifactsResult(parent, req.ConversationID)
			case req.ConversationID > 0:
				return s.snapshotChildren(parent, req.ConversationID, 1, depthDetail)
			default:
				limit := req.Limit
				if limit <= 0 || limit > checkChildrenMaxLimit {
					limit = checkChildrenDefaultLimit
				}
				return s.snapshotChildren(parent, 0, limit, depthDigest)
			}
		})
}

// depth selects how much of each child is rendered.
type depth int

const (
	depthDigest depth = iota // one line per child; the default
	depthDetail              // one child, full picture
)

// stopChildTool ends a running child and marks it for redirection.
//
// check_children without this is a diagnosis with no treatment: the parent can
// see that a child has been repeating the same signature for twelve minutes and
// still has no way to do anything about it. A live run made exactly that attempt
// — it searched for a "stop agent" tool, found none, and answered "我这边已按
// 要求停止" while the child kept burning budget.
func (s *Server) stopChildTool(parent *db.Conversation) actool.CoreTool {
	return wrTool("stop_child",
		"结束本会话派出的某个仍在运行的子会话。用于 check_children 显示该子会话在原地打转、或它的方向已经被证伪时。结束后它的状态记为 cancelled，已产生的事实、产物和共享观察全部保留；你可以立刻用 delegate_agent 换一个方向重派。",
		objSchema(map[string]any{
			"conversation_id": map[string]any{"type": "integer", "description": "要结束的子会话 id（check_children 返回的那个）"},
			"reason":          strParam("为什么要结束它（会记进子会话的执行记录，便于之后复盘）"),
		}, "conversation_id"),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			var req struct {
				ConversationID int64  `json:"conversation_id"`
				Reason         string `json:"reason"`
			}
			if err := json.Unmarshal(raw, &req); err != nil || req.ConversationID <= 0 {
				return actool.Errorf("需要 conversation_id"), nil
			}
			return s.stopChild(parent, req.ConversationID, req.Reason)
		})
}

// stopChild verifies the child really belongs to this parent, then cancels it.
//
// Before cancelling, the child's recent activity is checked for fresh evidence
// (架构层): a parent's stall verdict is often minutes old, and children running a
// long tool — or one that just broke through — have their new observations land in
// conversation_activities continuously. The notice is advisory, not a veto: the
// parent decides, but it decides on current facts rather than a stale digest.
func (s *Server) stopChild(parent *db.Conversation, childID int64, reason string) (actool.Result, error) {
	// Ownership check (架构层): a parent may only stop its own descendants — the
	// child id arrives from model output, so it is untrusted.
	var owns int
	if err := s.m.pg.QueryRow(`WITH RECURSIVE tree(id) AS (
		SELECT $1 UNION SELECT d.child_id FROM conversation_delegations d JOIN tree t ON d.parent_id=t.id
	) SELECT COUNT(*) FROM tree WHERE id=$2 AND id<>$1`, parent.ID, childID).Scan(&owns); err != nil {
		return actool.Errorf("查询失败: " + err.Error()), nil
	}
	if owns == 0 {
		return actool.Errorf(fmt.Sprintf("会话 #%d 不在本会话的委派树下，不能结束它", childID)), nil
	}
	busyKey := s.convBusyKey(childID)
	s.chatMu.Lock()
	cancel := s.chatCancel[busyKey]
	s.chatMu.Unlock()
	if reason == "" {
		reason = "上游认为这条路已经走不通"
	}
	_, _ = s.m.pg.AppendConvActivity(childID, db.Activity{
		Worker:  "上游",
		Kind:    "text",
		Summary: "被上游结束：" + oneLine(reason, 200),
		Detail:  "上游 agent 通过 stop_child 结束了本次子会话。原因：" + reason + "\n已产生的事实、产物与共享观察全部保留。",
	})
	// Advisory freshness notice. Anything the child recorded in the last few
	// minutes is shown so the parent knows what it is acting on — recent
	// tool_result rows are new observations, and the parent's stall verdict may
	// predate them. Computed before the running/finished branch so a parent that
	// stops an already-finished child still sees what that child just found.
	recent, recentN := s.recentChildEvidence(childID, 5*time.Minute, 3)

	if cancel == nil {
		// Finished already, or never started. Report the truth rather than
		// pretending to have killed something.
		res := map[string]any{
			"conversation_id": childID,
			"stopped":         false,
			"note":            "该子会话当前没有在运行，无需结束。用 check_children 看它的最终结果。",
		}
		if recentN > 0 {
			res["recent_evidence"] = recent
		}
		return jsonResult(res)
	}
	cancel(agent.AbortStoppedByParent)
	note := "已发出结束信号。用 check_children 确认它变成 cancelled；已产出的事实和产物保留，可以直接换方向重派。"
	res := map[string]any{
		"conversation_id": childID,
		"stopped":         true,
		"note":            note,
	}
	if recentN > 0 {
		res["recent_evidence"] = recent
		res["note"] = note + fmt.Sprintf("结束前 5 分钟内它有 %d 条新记录（见 recent_evidence，事后可查）。", recentN)
	}
	return jsonResult(res)
}

// recentChildEvidence returns up to max one-line summaries of the child's most
// recent tool_result/text activities within the window, newest first.
func (s *Server) recentChildEvidence(childID int64, window time.Duration, max int) ([]string, int) {
	rows, err := s.m.pg.Query(`SELECT kind, COALESCE(summary,''), COALESCE(detail,''), created_at
	 FROM conversation_activities
	 WHERE conversation_id=$1 AND kind IN ('tool_result','text') AND worker IS DISTINCT FROM '上游'
	 ORDER BY id DESC LIMIT 40`, childID)
	if err != nil {
		return nil, 0
	}
	defer rows.Close()
	cutoff := time.Now().Add(-window)
	var out []string
	for rows.Next() && len(out) < max {
		var kind, summary, detail, created string
		if rows.Scan(&kind, &summary, &detail, &created) != nil {
			continue
		}
		if t, err := parseSQLiteTime(created); err != nil || t.Before(cutoff) {
			continue
		}
		body := summary
		if strings.TrimSpace(body) == "" {
			body = detail
		}
		if strings.TrimSpace(body) == "" {
			continue
		}
		out = append(out, kind+": "+oneLine(body, 160))
	}
	return out, len(out)
}

func (s *Server) snapshotChildren(parent *db.Conversation, only int64, limit int, d depth) (actool.Result, error) {
	pg := s.m.pg
	if pg == nil {
		return actool.Errorf("数据库不可用"), nil
	}
	q := `SELECT c.id, c.agent_key, COALESCE(c.title,''), COALESCE(d.state,''), d.parent_id
	      FROM conversation_delegations d JOIN conversations c ON c.id=d.child_id
	      WHERE d.parent_id=$1`
	args := []any{parent.ID}
	if only > 0 {
		q += ` AND c.id=$2`
		args = append(args, only)
	}
	q += ` ORDER BY c.id DESC`
	rows, err := pg.Query(q, args...)
	if err != nil {
		return actool.Errorf(err.Error()), nil
	}
	defer rows.Close()
	type row struct {
		id                int64
		key, title, state string
		parentID          int64
	}
	var found []row
	for rows.Next() {
		var r row
		if rows.Scan(&r.id, &r.key, &r.title, &r.state, &r.parentID) != nil {
			continue
		}
		found = append(found, r)
	}
	if len(found) == 0 {
		if only > 0 {
			return actool.Errorf(fmt.Sprintf("会话 #%d 不在本会话的委派树下", only)), nil
		}
		return jsonResult(map[string]any{
			"children": []any{},
			"note":     "本会话目前没有任何子会话。要并行推进就先用 delegate_agents 派任务。",
		})
	}
	total := len(found)
	if len(found) > limit {
		found = found[:limit]
	}
	s.chatMu.Lock()
	busy := map[string]bool{}
	for k, v := range s.chatBusy {
		busy[k] = v
	}
	s.chatMu.Unlock()

	// Enforce the ceiling on the actual JSON bytes, not a hand-maintained size
	// estimate. snapshotCost previously undercounted keys/escaping/floats and the
	// supposedly hard 6k limit was only a ~6.8k limit. Marshal the candidate payload
	// before committing each row; the digest rows are small, so the bounded repeated
	// marshal is negligible (at most 20 × 6k).
	out := make([]childSnapshot, 0, len(found))
	elided := 0
	note := childrenNote(d)
	for i, r := range found {
		snap := childSnapshot{ID: r.id, AgentKey: r.key, State: r.state, Running: busy[s.convBusyKey(r.id)]}
		if snap.Running {
			snap.State = "running"
		}
		snap.Title = oneLine(r.title, childTitleChars)
		s.fillChildActivity(&snap, d)
		if flag := s.verifiedFlagOf(r.id); flag != "" {
			snap.Flag = flag
		}
		candidate := append(out, snap)
		blob, _ := json.Marshal(map[string]any{"children": candidate, "child_count": total, "note": note})
		if len(blob) > checkChildrenMaxChars {
			elided = total - i
			break
		}
		out = candidate
	}
	if elided > 0 || total > len(found) {
		missing := elided
		if missing == 0 {
			missing = total - len(found)
		}
		note += fmt.Sprintf("（共 %d 个子会话，本次只展开 %d 个，其余 %d 个已省略——用 conversation_id 单独查看。）",
			total, len(out), missing)
	}
	payload := map[string]any{"children": out, "child_count": total, "note": note}
	blob, _ := json.Marshal(payload)
	if len(blob) > checkChildrenMaxChars {
		// The first row itself was unusually large (normally impossible after field
		// caps). Replace it by a pointer rather than violating the promised ceiling.
		minimal := map[string]any{
			"children":    []map[string]any{{"conversation_id": only, "note": "该子会话详情超过摘要预算；用 conversation_id 单独查询"}},
			"child_count": total,
			"note":        "本次结果已压缩到硬性大小上限内。",
		}
		return jsonResult(minimal)
	}
	return jsonResult(payload)
}

// childrenNote is the one-paragraph instruction that rides with every payload.
// Kept short: it is paid on every call.
func childrenNote(d depth) string {
	if d == depthDetail {
		return "detail 模式：含该子会话最近文字、最终结果、共享观察与产物数量。要列产物文件名用 artifacts=true，不要猜路径。" +
			"state=running 表示仍在推进；stall.repeated=true 表示它在原地打转，考虑 stop_child 结束它换方向。"
	}
	return "摘要模式（默认）：每行一个子会话，只回答「有没有问题」。stall.repeated=true 表示它在原地打转 → 用 stop_child 结束它换方向；" +
		"要细节用 conversation_id，要读产物用 conversation_id + artifacts=true。"
}

// snapshotCost estimates the rendered JSON size of one snapshot. Cheap and
// slightly conservative; it only needs to be good enough to enforce a ceiling.
func snapshotCost(c childSnapshot) int {
	n := 140 + len(c.Title) + len(c.LastText) + len(c.LastResult)
	for _, e := range c.Evidence {
		n += len(e)
	}
	for _, a := range c.LastActions {
		n += len(a) + 3
	}
	if c.Stall != nil {
		n += len(c.Stall.Explanation) + 40
	}
	return n
}

// fillChildActivity reads the child's recent activity and derives the mechanical
// stall verdict plus the wall-clock/step counters. Depth decides how much text.
func (s *Server) fillChildActivity(snap *childSnapshot, d depth) {
	pg := s.m.pg
	// Counters over the whole conversation, not just the tail.
	var first, last *string
	_ = pg.QueryRow(`SELECT MIN(created_at), MAX(created_at) FROM conversation_activities WHERE conversation_id=$1`, snap.ID).Scan(&first, &last)
	if first != nil && last != nil {
		if t0, err := parseSQLiteTime(*first); err == nil {
			t1 := time.Now()
			if t, e := parseSQLiteTime(*last); e == nil {
				t1 = t
			}
			snap.ElapsedMinutes = float64(t1.Sub(t0).Minutes())
		}
	}
	_ = pg.QueryRow(`SELECT COUNT(*) FROM conversation_activities WHERE conversation_id=$1`, snap.ID).Scan(&snap.Steps)
	_ = pg.QueryRow(`SELECT COUNT(*) FROM conversation_activities WHERE conversation_id=$1 AND kind='tool_use'`, snap.ID).Scan(&snap.ToolCalls)

	// Tail: enough for the last few actions plus the last assistant text.
	rows, err := pg.Query(`SELECT kind, COALESCE(tool,''), COALESCE(detail, summary, '')
	 FROM conversation_activities WHERE conversation_id=$1
	 ORDER BY id DESC LIMIT 24`, snap.ID)
	if err != nil {
		return
	}
	defer rows.Close()
	var reverse []struct{ kind, tool, body string }
	var sigs []string
	for rows.Next() {
		var kind, tool, body string
		if rows.Scan(&kind, &tool, &body) != nil {
			continue
		}
		reverse = append(reverse, struct{ kind, tool, body string }{kind, tool, body})
		if kind == "tool_use" {
			sigs = append(sigs, toolSignature(tool, body))
		}
	}
	// Oldest→newest for display.
	for i := len(reverse) - 1; i >= 0; i-- {
		r := reverse[i]
		switch r.kind {
		case "tool_use":
			snap.LastActions = append(snap.LastActions, r.tool+": "+oneLine(r.body, childActionChars))
		case "text":
			if d == depthDetail {
				snap.LastText = oneLine(r.body, childDetailTextChars)
			}
		case "result":
			if d == depthDetail {
				snap.LastResult = oneLine(r.body, childDetailResultChr)
			}
		}
	}
	keep := childActionResultDo
	if d == depthDigest {
		keep = childDigestActions
	}
	if len(snap.LastActions) > keep {
		snap.LastActions = snap.LastActions[len(snap.LastActions)-keep:]
	}
	snap.Stall = deriveStall(sigs)
	if d == depthDetail {
		snap.ArtifactCnt = len(childArtifacts(s, snap.ID))
		if obs, err := pg.ListSharedEvidence(rootConversationID(pg, snap.ID), 200); err == nil {
			var mine []string
			for _, o := range obs {
				if o.AuthorID != snap.ID {
					continue
				}
				mine = append(mine, oneLine(o.Claim, 160))
				if len(mine) >= 3 {
					break
				}
			}
			snap.Evidence = mine
		}
	}
}

// childArtifactsResult lists one child's real files, capped and pointing at the
// directory for the rest. This is the field that used to be inlined for every
// child; scoping it to an explicit call is what keeps the digest cheap.
func (s *Server) childArtifactsResult(parent *db.Conversation, childID int64) (actool.Result, error) {
	var owns int
	if err := s.m.pg.QueryRow(`WITH RECURSIVE tree(id) AS (
		SELECT $1 UNION SELECT d.child_id FROM conversation_delegations d JOIN tree t ON d.parent_id=t.id
	) SELECT COUNT(*) FROM tree WHERE id=$2 AND id<>$1`, parent.ID, childID).Scan(&owns); err != nil {
		return actool.Errorf("查询失败: " + err.Error()), nil
	}
	if owns == 0 {
		return actool.Errorf(fmt.Sprintf("会话 #%d 不在本会话的委派树下", childID)), nil
	}
	all := childArtifacts(s, childID)
	dir := filepath.Join(s.m.dir, "sessions", s.convBusyKey(childID))
	listed := all
	if len(listed) > childArtifactMax {
		listed = listed[:childArtifactMax]
	}
	var used int
	trimmed := make([]string, 0, len(listed))
	for _, a := range listed {
		if used+len(a) > childArtifactChars {
			break
		}
		used += len(a) + 3
		trimmed = append(trimmed, a)
	}
	var notes []string
	if len(trimmed) < len(all) {
		notes = append(notes, fmt.Sprintf("共 %d 个文件，只列出 %d 个；其余用 Bash 的 ls/find 在该目录下查", len(all), len(trimmed)))
	}
	out := map[string]any{
		"conversation_id": childID,
		"directory":       dir,
		"artifact_count":  len(all),
		"artifacts":       trimmed,
	}
	if len(notes) > 0 {
		out["notes"] = notes
	}
	return jsonResult(out)
}

// childArtifacts lists files the child wrote into its own workspace.
//
// Scoped deliberately: only the child's session dir, and NOT the machinery dirs
// (cmd-output spill files, .research state, the script cache), which are tool
// chatter rather than deliverables. Sorted for a stable digest.
func childArtifacts(s *Server, childID int64) []string {
	root := filepath.Join(s.m.dir, "sessions", s.convBusyKey(childID))
	var out []string
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable subtree: skip, do not fail the snapshot
		}
		if d.IsDir() {
			name := d.Name()
			if name == "cmd-output" || name == ".research" || name == "scripts" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return nil
		}
		out = append(out, filepath.ToSlash(rel))
		if len(out) >= 2000 {
			return filepath.SkipAll
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// toolSignature normalizes a tool call to the coarse shape used for repetition
// detection: the tool plus its first meaningful argument, with volatile parts
// (timeouts, background flags, ids) removed.
func toolSignature(tool, body string) string {
	var m map[string]any
	if json.Unmarshal([]byte(body), &m) != nil {
		return tool + "|" + oneLine(body, 60)
	}
	delete(m, "timeout_ms")
	delete(m, "run_in_background")
	pick := func(k string) string {
		if v, ok := m[k].(string); ok {
			return v
		}
		return ""
	}
	head := pick("command")
	if head == "" {
		head = pick("path")
	}
	if head == "" {
		head = pick("file_path")
	}
	if head == "" {
		head = pick("pattern")
	}
	if head == "" {
		head = pick("agent_key")
	}
	// First two whitespace-delimited words of a command is the discriminator that
	// separates "python solve.py" from "python scan.py" without exploding on args.
	words := strings.Fields(head)
	if len(words) > 2 {
		words = words[:2]
	}
	return tool + "|" + strings.Join(words, " ")
}

// deriveStall flags repetition without any model judgement: the same signature
// appearing 3+ times in the last 24 records is the pattern that preceded every
// measured dead-end in this build's activity log.
func deriveStall(sigs []string) *stallVerdict {
	if len(sigs) < 3 {
		return &stallVerdict{Explanation: "动作太少，还看不出方向"}
	}
	counts := map[string]int{}
	for _, s := range sigs {
		counts[s]++
	}
	type kv struct {
		sig string
		n   int
	}
	var list []kv
	for k, v := range counts {
		list = append(list, kv{k, v})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].n != list[j].n {
			return list[i].n > list[j].n
		}
		return list[i].sig < list[j].sig
	})
	top := list[0]
	// Ratio matters as much as count: 3 of 5 is a loop, 3 of 20 is normal work.
	share := float64(top.n) / float64(len(sigs))
	if top.n >= 3 && share >= 0.4 {
		return &stallVerdict{
			Repeated:  true,
			Signature: top.sig,
			Count:     top.n,
			Explanation: fmt.Sprintf("最近 %d 个工具调用里有 %d 次是同一动作（%s），很可能在原地打转",
				len(sigs), top.n, top.sig),
		}
	}
	return &stallVerdict{
		Count:       top.n,
		Signature:   top.sig,
		Explanation: "最近的动作有变化，看起来在推进",
	}
}

// rootConversationID walks up the delegation chain to the tree root.
func rootConversationID(pg *db.DB, id int64) int64 {
	root := id
	_ = pg.QueryRow(`WITH RECURSIVE lineage(id) AS (
	 SELECT $1 UNION ALL SELECT d.parent_id FROM conversation_delegations d JOIN lineage l ON d.child_id=l.id
	) SELECT id FROM lineage WHERE id NOT IN (SELECT child_id FROM conversation_delegations) LIMIT 1`, id).Scan(&root)
	return root
}

// parseSQLiteTime accepts the several timestamp shapes SQLite emits here.
func parseSQLiteTime(v string) (time.Time, error) {
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		time.RFC3339Nano,
	} {
		if t, err := time.ParseInLocation(layout, strings.TrimSpace(v), time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized timestamp %q", v)
}

func oneLine(s string, n int) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " ")
	s = strings.TrimSpace(s)
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
