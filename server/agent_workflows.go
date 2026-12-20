package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	actool "github.com/Autumn-27/norma/tool"
)

var defaultCTFAgents = map[string]bool{
	"triage":  true,
	"command": true,
	"solver":  true,
	"writeup": true,
}

func isDefaultCTFAgent(key string) bool { return defaultCTFAgents[key] }

func (s *Server) initAgentWorkflows() error {
	pg := s.m.pg
	if pg == nil {
		return nil
	}
	if err := pg.EnsureAgentArchives(); err != nil {
		return err
	}
	if _, err := pg.Exec(`CREATE TABLE IF NOT EXISTS conversation_delegations (
	 parent_id BIGINT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
	 child_id BIGINT PRIMARY KEY REFERENCES conversations(id) ON DELETE CASCADE,
	 state TEXT NOT NULL DEFAULT 'running', created_at DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f','now')))`); err != nil {
		return err
	}
	// Interrupted children remain visible after restart; they are never silently replayed.
	_, _ = pg.Exec(`UPDATE conversation_delegations SET state='interrupted' WHERE state='running'`)
	// Retire the short-lived prefixed workflow without deleting its historical
	// conversations. Fresh operational roles use concise, user-editable keys.
	for _, legacy := range []string{"ctf_triage", "ctf_planner", "ctf_worker", "ctf_verifier", "ctf_writeup"} {
		if a, _ := pg.GetAgentByKey(legacy); a != nil && !pg.AgentArchived(legacy) {
			_ = pg.ArchiveAgent(legacy)
		}
	}
	for _, def := range []struct{ key, name, description, prompt string }{
		{"triage", "CTF Triage", "CTF 入口与材料盘点：识别题型、附件、授权范围和 flag 线索。", agent.CTFTriagePrompt},
		{"command", "CTF Command", "CTF 编排与任务分解：建立目标、并行派发 Solver 并收敛证据。", agent.CTFPlannerPrompt},
		{"solver", "CTF Solver", "CTF 解题执行：分析分派材料、验证链路并回传可复现证据。", agent.CTFWorkerPrompt},
		{"writeup", "CTF WriteUP", "CTF 交付归档：基于真实证据整理 WRITEUP、EXP 与复现步骤。", agent.CTFWriteupPrompt},
	} {
		a, err := pg.GetAgentByKey(def.key)
		if err != nil {
			return err
		}
		if a == nil {
			a, err = pg.CreateAgent(def.key, def.name, def.description)
			if err != nil {
				return err
			}
		} else if a.Description == "" || a.Description == "CTF 模式专用角色，可编辑提示词与模型配置" || a.Description == "默认 CTF 编组角色；可配置提示词、模型与可见资源。" {
			if err = pg.UpdateAgentMeta(a.Key, a.Name, def.description); err != nil {
				return err
			}
		}
		if err = pg.SeedPromptIfEmpty(a.ID, def.prompt); err != nil {
			return err
		}
		// Upgrade code-managed CTF prompts while preserving prompts edited in the UI.
		var current, updatedBy string
		if err = pg.QueryRow(`SELECT p.template_text,COALESCE(p.updated_by,'') FROM agents a JOIN agent_prompts p ON p.id=a.current_prompt_id WHERE a.id=$1`, a.ID).Scan(&current, &updatedBy); err != nil {
			return err
		}
		if current != def.prompt && updatedBy == "system" {
			// v11: check_children/stop_child 巡看并处置子 agent；verify_flag 的 candidate/verified 区分；
			//      默认 POSIX shell（不再整体改写成 PowerShell）。
			// v10: 开局工具速用（inspect_binary/extract_archive/decode_layers/http_probe/run_python）。
			// v9: 未知附件先用 inspect_binary + session_note 便签。
			// v8: 委派纪律（派出去的不自己重做）+ 拿到 flag 立刻停 + 线索区。
			// v7: 拿到 flag 立刻停（引擎强制）+ 线索区 write_clue。
			// v6: 入口改为「有就用、没有就推」（缺题面/flag 格式不再停工），
			// 仍禁止找公开题解；派发观察不派发结论；模态优先。
			if _, err = pg.SavePrompt(a.ID, def.prompt, "CTF workflow v11", "system"); err != nil {
				return err
			}
		}
	}
	return nil
}

// workflowMode keeps the conversation surface CTF-only without imposing one
// rigid agent graph: the operator can choose any enabled CTF-role/custom agent.
func workflowMode(_ string) string { return "ctf" }

func workflowEntry(_, key string) (string, error) {
	if strings.TrimSpace(key) == "" {
		return "triage", nil
	}
	key = strings.TrimSpace(key)
	if !isDefaultCTFAgent(key) {
		return "", fmt.Errorf("仅支持默认 CTF Agent")
	}
	return key, nil
}

func (s *Server) conversationTools(parent *db.Conversation) func(context.Context, string) []actool.CoreTool {
	return func(ctx context.Context, key string) []actool.CoreTool {
		if !isDefaultCTFAgent(key) {
			return nil
		}
		tools := []actool.CoreTool{wrTool("delegate_agent", "将一个有明确目标、材料、边界与验收标准的 CTF 子任务交给默认角色之一（triage、command、solver、writeup），等待并返回真实结果。不要虚构分派。",
			objSchema(map[string]any{
				"agent_key":  strParam("目标 Agent key"),
				"task":       strParam("子任务与验收标准，包含输入材料绝对路径"),
				"background": map[string]any{"type": "boolean", "description": "true = 立刻返回、子会话在后台跑。要并行推进或想边跑边用 check_children 巡看时用；默认 false（阻塞等待结果）。"},
			}, "agent_key", "task"),
			func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
				var req struct {
					AgentKey   string `json:"agent_key"`
					Task       string `json:"task"`
					Background bool   `json:"background"`
				}
				if err := json.Unmarshal(raw, &req); err != nil {
					return actool.Errorf("invalid delegation"), nil
				}
				if req.Background {
					return s.delegateConversationBackground(ctx, parent, req.AgentKey, req.Task)
				}
				return s.delegateConversation(ctx, parent, req.AgentKey, req.Task)
			})}
		if key == "command" {
			tools = append(tools, s.parallelCTFDelegationTool(parent))
		}
		// Every delegating role can look in on its children while they work.
		//
		// Without this the parent's only way to learn a child is stuck is to wait
		// for it to finish — and in the measured benchmark run that meant the
		// parent burned its own budget on the same wrong hypothesis for the same
		// 20 minutes. check_children makes "keep waiting / kill and redirect /
		// take over" a single read instead of a guess.
		tools = append(tools, s.checkChildrenTool(parent), s.stopChildTool(parent))
		return tools
	}
}

func (s *Server) parallelCTFDelegationTool(parent *db.Conversation) actool.CoreTool {
	taskSchema := objSchema(map[string]any{
		"agent_key": strParam("目标 Agent key；默认并行分析角色为 solver"),
		"task":      strParam("不同角度的子任务、goal、材料路径与验收标准"),
	}, "agent_key", "task")
	return wrTool("delegate_agents", "并行执行 2 至 6 个相互独立的 CTF 子任务。默认阻塞到全部结束并按输入顺序返回真实结果；background=true 时立刻返回，之后用 check_children 巡看进度、用 stop_child 结束走不通的那条。",
		objSchema(map[string]any{
			"tasks":      map[string]any{"type": "array", "minItems": 2, "maxItems": 6, "items": taskSchema},
			"background": map[string]any{"type": "boolean", "description": "true = 立刻返回、子会话在后台并行跑，之后用 check_children 巡看。长任务（尤其一小时级评测）建议用，否则一个子会话卡住会拖死整批。"},
		}, "tasks"),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			var req struct {
				Tasks []struct {
					AgentKey string `json:"agent_key"`
					Task     string `json:"task"`
				} `json:"tasks"`
				Background bool `json:"background"`
			}
			if json.Unmarshal(raw, &req) != nil || len(req.Tasks) < 2 || len(req.Tasks) > 6 {
				return actool.Errorf("tasks must contain 2 to 6 items"), nil
			}
			// Validate the entire batch before starting any child.
			seen := map[string]bool{}
			for _, task := range req.Tasks {
				text := strings.TrimSpace(task.Task)
				if task.AgentKey != "solver" || text == "" || len(task.Task) > 64000 || seen[text] {
					return actool.Errorf("each task must target solver with a distinct, nonempty task of at most 64000 bytes"), nil
				}
				seen[text] = true
			}
			if req.Background {
				return s.startParallelBackground(ctx, parent, req.Tasks)
			}
			type item struct {
				AgentKey string `json:"agent_key"`
				Result   any    `json:"result"`
				IsError  bool   `json:"is_error"`
			}
			// WAVES, NOT ONE BIG BURST.
			//
			// This used to `go` every task at once. Each task is a full child run
			// advancing its own prompt prefix, so a 6-wide batch kept 6 prefixes
			// live for the whole batch — plus the parent's own. Measured: 79 live
			// conversations in one two-minute window corresponded to a 17% cache
			// hit rate, against 91% at low concurrency with identical request
			// bytes. Waves trade wall-clock for prefix locality; total work is
			// unchanged, and later waves start with earlier results already
			// available.
			results := make([]item, len(req.Tasks))
			for start := 0; start < len(req.Tasks); start += delegationWaveWidth {
				end := start + delegationWaveWidth
				if end > len(req.Tasks) {
					end = len(req.Tasks)
				}
				var wg sync.WaitGroup
				for i := start; i < end; i++ {
					i := i
					wg.Add(1)
					go func() {
						defer wg.Done()
						res, err := s.delegateConversation(ctx, parent, req.Tasks[i].AgentKey, req.Tasks[i].Task)
						results[i].AgentKey = req.Tasks[i].AgentKey
						if err != nil {
							results[i].Result, results[i].IsError = err.Error(), true
							return
						}
						results[i].IsError = res.IsError
						var payload map[string]any
						if !res.IsError && json.Unmarshal([]byte(res.Flatten()), &payload) == nil {
							results[i].Result = payload
						} else {
							results[i].Result = res.Flatten()
						}
					}()
				}
				wg.Wait()
				if ctx.Err() != nil {
					break // cancelled: do not start further waves
				}
			}
			// Summary layer (架构层): the parent must be able to act on the batch
			// without re-reading every child's full prose. A solver's `result` is
			// often several thousand characters; five of them is a large fraction
			// of the parent's remaining context, spent on text it will summarise
			// anyway. So each item keeps its full text (the parent may still want
			// it) but the payload also carries a one-line-per-child digest and a
			// single "any flag?" answer.
			var digest []string
			verifiedFlags := []string{}
			failed := 0
			for _, r := range results {
				if r.IsError {
					failed++
				}
				m, _ := r.Result.(map[string]any)
				key := r.AgentKey
				if m != nil {
					if k, ok := m["agent_key"].(string); ok && k != "" {
						key = k
					}
					if f, ok := m["flag"].(string); ok && f != "" {
						if v, _ := m["flag_verified"].(bool); v {
							verifiedFlags = append(verifiedFlags, f)
						}
						digest = append(digest, fmt.Sprintf("- [%s] 已得到 flag：%s", key, f))
						continue
					}
					if res, ok := m["result"].(string); ok && strings.TrimSpace(res) != "" {
						digest = append(digest, fmt.Sprintf("- [%s] %s", key, clipEvidence(firstLine(res, 200), 200)))
						continue
					}
				}
				digest = append(digest, fmt.Sprintf("- [%s] %s", key, clipEvidence(fmt.Sprint(r.Result), 200)))
			}
			out := map[string]any{
				"results": results,
				"summary": strings.Join(digest, "\n"),
				"failed":  failed,
			}
			if len(verifiedFlags) > 0 {
				// Promote the flag to the top level so the solved-flag gate stops the
				// parent without it having to read into the array.
				out["flag"] = verifiedFlags[0]
				out["flag_verified"] = true
				out["note"] = "至少一个子会话已通过 verify_flag 校验 flag。直接采信并收尾，不要重复求解。"
			}
			return jsonResult(out)
		})
}

// startParallelBackground prepares and launches the whole batch, then returns at
// once.
//
// This is the branch the benchmark needed. With blocking parallel delegation the
// parent hands over five tasks and then has no turn of its own until all five
// come back — so `check_children` could never be useful during a batch, and one
// child stuck on a dead end held the entire parent hostage for its full budget.
//
// Children are prepared (validated, created, briefed) synchronously so a bad
// request fails before anything starts, then each runs in its own goroutine.
func (s *Server) startParallelBackground(ctx context.Context, parent *db.Conversation, tasks []struct {
	AgentKey string `json:"agent_key"`
	Task     string `json:"task"`
}) (actool.Result, error) {
	type started struct {
		ID       int64  `json:"conversation_id"`
		AgentKey string `json:"agent_key"`
	}
	var runs []*delegationRun
	var out []started
	for _, t := range tasks {
		run, early, err := s.prepareDelegation(ctx, parent, t.AgentKey, t.Task)
		if err != nil || early != nil {
			// A batch that cannot be fully prepared must not leave half of it
			// running: the parent received an error and has no ids to poll or stop.
			reason := "delegation batch preparation failed"
			if err != nil {
				reason += ": " + err.Error()
			} else {
				reason += ": " + early.Flatten()
			}
			for _, prepared := range runs {
				_, _ = s.m.pg.Exec(`UPDATE conversation_delegations SET state='failed' WHERE child_id=$1`, prepared.child.ID)
				_, _ = s.m.pg.AppendConvActivity(prepared.child.ID, db.Activity{
					Worker: "上游", Kind: "text", IsError: true,
					Summary: "批量派发未能完成：" + oneLine(reason, 200), Detail: reason,
				})
			}
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return *early, nil
		}
		runs = append(runs, run)
		out = append(out, started{ID: run.child.ID, AgentKey: t.AgentKey})
	}
	// WAVES here too. This is the BACKGROUND path, and the CTF prompt tells agents
	// to prefer it ("长任务一律用后台模式派"), so it is the one that actually carries
	// production fan-out. Launching all of them at once is exactly the shape that
	// collapses cache hit rate: every child advances its own prompt prefix, and a
	// prefix only hits while it is resident on the upstream that serves it.
	// Measured 2026-11-15: 79 concurrently-live conversations → 17% hit rate,
	// against 97.5% for the same bytes sent serially.
	//
	// Background means "the parent does not block", NOT "everything starts now".
	// Waves still return immediately; each wave's children are simply launched a
	// little later than the previous one.
	go func() {
		for start := 0; start < len(runs); start += delegationWaveWidth {
			end := start + delegationWaveWidth
			if end > len(runs) {
				end = len(runs)
			}
			var wg sync.WaitGroup
			for _, run := range runs[start:end] {
				run := run
				wg.Add(1)
				go func() { defer wg.Done(); s.executeChild(run) }()
			}
			wg.Wait()
		}
	}()
	ids := make([]string, 0, len(out))
	for _, c := range out {
		ids = append(ids, fmt.Sprintf("#%d(%s)", c.ID, c.AgentKey))
	}
	return jsonResult(map[string]any{
		"children":   out,
		"background": true,
		"note": fmt.Sprintf("已在后台并行启动 %d 个子会话：%s。**不要靠等**：隔几分钟调 check_children 看进度与 stall 判定，卡住的用 stop_child 结束并换方向重派；它们的最终结果同样在 check_children 里读。",
			len(out), strings.Join(ids, "、")),
	})
}

func (s *Server) delegateConversation(ctx context.Context, parent *db.Conversation, key, task string) (actool.Result, error) {
	run, early, err := s.prepareDelegation(ctx, parent, key, task)
	if err != nil || early != nil {
		if err != nil {
			return actool.Errorf(err.Error()), nil
		}
		return *early, nil
	}
	return s.executeChild(run), nil
}

// delegateConversationBackground starts a child and returns immediately.
//
// This is what makes check_children useful. Delegation used to be blocking only:
// the parent's tool call did not return until the child finished, so a parent
// literally could not look in on a child while it worked — it had no turn in
// which to do so. In the measured benchmark run the parent therefore spent its
// whole budget on the same wrong hypothesis the child was on, and learned about
// the child's state only at the end.
//
// With background=true the parent gets a turn while the child runs, and the
// engine's children-watch nudge has a moment to fire.
func (s *Server) delegateConversationBackground(ctx context.Context, parent *db.Conversation, key, task string) (actool.Result, error) {
	run, early, err := s.prepareDelegation(ctx, parent, key, task)
	if err != nil || early != nil {
		if err != nil {
			return actool.Errorf(err.Error()), nil
		}
		return *early, nil
	}
	go s.executeChild(run)
	return jsonResult(map[string]any{
		"conversation_id": run.child.ID,
		"agent_key":       key,
		"state":           "started",
		"background":      true,
		"note":            fmt.Sprintf("子会话 #%d 已在后台开始。**不要假设它会自己跑完**：隔几分钟调一次 check_children 看它的进展和 stall 判定，卡住就结束它换方向。最终结果同样在 check_children 里读。", run.child.ID),
	})
}

// delegationRun is one prepared child, ready to execute.
type delegationRun struct {
	parent *db.Conversation
	child  *db.Conversation
	key    string
	prompt string
	agent  *db.Agent
	base   context.Context
}

// prepareDelegation validates the request and creates the child conversation. It
// returns either a run to execute, or an early result (validation failure).
func (s *Server) prepareDelegation(ctx context.Context, parent *db.Conversation, key, task string) (*delegationRun, *actool.Result, error) {
	if strings.TrimSpace(task) == "" || len(task) > 64000 {
		r := actool.Errorf("task is empty or too long")
		return nil, &r, nil
	}
	// Self-delegation is allowed but BOUNDED, not forbidden.
	//
	// The first version rejected `key == parent.AgentKey` outright. That reads as
	// "don't let an agent clone itself forever", but it also forbids the most
	// natural split in the whole workflow: a solver that finds a sub-problem it
	// cannot do alone (a crypto blob inside a web challenge, a second binary in a
	// RE task) handing THAT PIECE to another solver. Measured: solvers issued 43
	// delegations and not one was solver→solver; the whole class was unreachable.
	//
	// What actually prevents runaway recursion is depth and fan-out, both checked
	// below: a self-delegation is only permitted while the tree is shallow and the
	// parent has not already spawned its quota.
	if key == parent.AgentKey {
		depth := s.delegationDepth(parent.ID)
		if depth >= maxSelfDelegationDepth {
			r := actool.Errorf(fmt.Sprintf("同角色委派已达深度上限（%d 层）。不要再往下拆，自己完成这个子问题，或改用其他角色。", maxSelfDelegationDepth))
			return nil, &r, nil
		}
		if n := s.activeChildCount(parent.ID); n >= maxSelfDelegationSiblings {
			r := actool.Errorf(fmt.Sprintf("本会话已有 %d 个同角色子会话在跑，达到并发上限。等它们返回或先用 stop_child 结束，而不是继续拆。", n))
			return nil, &r, nil
		}
	}
	if !isDefaultCTFAgent(parent.AgentKey) || !isDefaultCTFAgent(key) {
		r := actool.Errorf("only default CTF agents are available")
		return nil, &r, nil
	}
	a, err := s.m.pg.GetAgentByKey(key)
	if err != nil || a == nil || !a.Enabled || s.m.pg.AgentArchived(key) {
		r := actool.Errorf("target agent unavailable")
		return nil, &r, nil
	}
	if err := ctx.Err(); err != nil {
		r := actool.Errorf("delegation cancelled")
		return nil, &r, nil
	}
	settings := s.personalConversationSettings(parent.ID)
	// Match the parent's effective model, not a mutable global default.
	_, profile, ok := s.personalProfileConfig(parent)
	if !ok {
		r := actool.Errorf("parent model unavailable")
		return nil, &r, nil
	}
	var pin *int64
	if profile > 0 {
		pin = &profile
	}
	// Child agents have separate working directories. Surface the parent and
	// original session workspaces explicitly, so uploaded challenge files and
	// evidence remain discoverable even after several delegation hops.
	rootID := parent.ID
	_ = s.m.pg.QueryRow(`WITH RECURSIVE lineage(id) AS (
	 SELECT $1 UNION ALL SELECT d.parent_id FROM conversation_delegations d JOIN lineage l ON d.child_id=l.id
	) SELECT id FROM lineage WHERE id NOT IN (SELECT child_id FROM conversation_delegations) LIMIT 1`, parent.ID).Scan(&rootID)
	parentDir := filepath.Join(s.m.dir, "sessions", s.convBusyKey(parent.ID))
	workspaces := "父会话材料目录（只读引用，产物写入自己的工作目录）：" + parentDir
	if rootID != parent.ID {
		workspaces += "\n原始题目/上传附件目录：" + filepath.Join(s.m.dir, "sessions", s.convBusyKey(rootID))
	}
	// 共享信息板（架构层：信息共享，结论独立）。子 agent 拿到的是整棵树**已核实的
	// 客观观察**，不是父 agent 的结论。这样它不必重推已经确认的事实，但必须自己
	// 下判断——若它得出与父不同的结论，那本身就是有价值的分歧信号。
	childTask := task + "\n\n" + workspaces + "\n先核对实际文件与证据；不要假设目录中存在尚未验证的材料。"
	if shared := s.sharedEvidenceBlock(rootID, parent.ID); shared != "" {
		childTask += "\n\n" + shared
	}
	// 交接简报（架构层）：告诉子 agent 上游已经做了什么、兄弟在做什么、哪些路线
	// 已经失败。没有这段，委派只是把同一道题复制给更多 agent 并行重做——实测
	// 父会话自己跑了 217 步、子会话各跑 96~194 步，两边在做同一件事。
	if brief := s.delegationBriefing(parent, rootID); brief != "" {
		childTask += "\n\n" + brief
	}
	if dead := s.deadEndsBlock(parent.ID); dead != "" {
		childTask += "\n\n" + dead
	}
	child, err := s.m.pg.CreateConversation(key, firstLine(task, 80), pin, settings)
	if err != nil {
		r := actool.Errorf(err.Error())
		return nil, &r, nil
	}
	if _, err = s.m.pg.Exec(`INSERT INTO conversation_delegations(parent_id,child_id) VALUES($1,$2)`, parent.ID, child.ID); err != nil {
		r := actool.Errorf(err.Error())
		return nil, &r, nil
	}
	// 继承任务夹：子会话跟着父会话进同一个任务夹，这样一棵 triage→command→solver
	// 的树在侧栏里就归在一个任务下，而不是散落成一堆平级会话。只在子会话尚未被
	// 显式归夹时才继承（SetConversationFolderIfUnfiled 语义）。
	if folderID := s.m.pg.ConversationFolder(parent.ID); folderID > 0 {
		if err := s.m.pg.SetConversationFolderIfUnfiled(child.ID, folderID); err != nil {
			log.Printf("[folder] inherit folder %d for conv %d: %v", folderID, child.ID, err)
		}
	}
	if s.personalChatAgent(child) == nil {
		r := actool.Errorf("child model unavailable")
		return nil, &r, nil
	}
	_, _ = s.m.pg.AppendConvActivity(parent.ID, db.Activity{Worker: parent.AgentKey, Kind: "text", Summary: fmt.Sprintf("已分派给 %s · 会话 #%d", key, child.ID)})
	_, _ = s.m.pg.AppendConvActivity(child.ID, db.Activity{Worker: key, Kind: "user", Summary: firstLine(task, 200), Detail: childTask})
	return &delegationRun{parent: parent, child: child, key: key, prompt: childTask, agent: a, base: ctx}, nil, nil
}

// executeChild runs the prepared child to completion and hands its result back.
//
// The child gets its OWN wall-clock budget, not whatever is left of the parent's.
//
// Why: base here is the parent's tool context, which derives from the parent
// run's MaxDuration deadline. context.WithTimeout can only SHORTEN a deadline,
// never extend one — so a parent that delegated 9 minutes into its own 20-minute
// budget silently gave its child 11 minutes, killed it mid-tool, and reported
// `aborted_tools` / "上游 context 到达 deadline" with no named cause. From the
// outside that reads like a provider fault; from the inside it is arithmetic.
// detachDeadline keeps cancellation (user stop still reaches the child) and drops
// the inherited deadline.
func (s *Server) executeChild(run *delegationRun) actool.Result {
	child, key, a := run.child, run.key, run.agent
	state := "failed"
	defer func() {
		_, _ = s.m.pg.Exec(`UPDATE conversation_delegations SET state=$2 WHERE child_id=$1`, child.ID, state)
	}()
	// Children must respect the SAME live-root budget as parent turns.
	//
	// Waves in the batch paths above cap one spawn site, but a parent can also
	// call delegate_agent repeatedly, and each of those returns immediately with a
	// `go s.executeChild` — so spawn sites do not add up to a global bound. This
	// does. Without it the tree can still reach 3^depth live prefixes, which is
	// the measured shape behind the 17% cache hit rate.
	//
	// Uses the child's whole tree root, so a root that already holds a slot
	// (its own turn is running) does not deadlock against its descendants.
	rootID := child.ID
	if s.m.pg != nil {
		rootID = s.m.pg.ConversationRoot(child.ID)
	}
	// Drop the parent's turn deadline before waiting for a global slot. A child is
	// independently budgeted; otherwise a parent turn ending while this child is
	// queued cancels it before it can start and leaves only its task row behind.
	parentCtx := run.base
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	childBase, stopWatch := detachDeadline(parentCtx)
	defer stopWatch()
	ctx := childBase
	// GLOBAL slot first: at most maxConcurrentChildren children execute at once
	// process-wide. The root semaphore below cannot bound siblings inside one tree
	// (it is re-entrant per root, by design), which is exactly how 9 conversations
	// ended up running at once from a single triage.
	if s.childSlots != nil {
		finishWait := logSlotWait(child.ID, rootID, "child")
		select {
		case s.childSlots <- struct{}{}:
			defer func() { <-s.childSlots }()
			finishWait(nil)
		case <-ctx.Done():
			finishWait(ctx.Err())
			return actool.Errorf("调度排队被取消: " + ctx.Err().Error())
		}
	}
	finishWait := logSlotWait(child.ID, rootID, "root")
	acquireErr := s.roots.acquire(ctx, rootID)
	finishWait(acquireErr)
	if acquireErr == nil {
		defer s.roots.release(rootID)
	} else {
		return actool.Errorf("调度排队被取消: " + acquireErr.Error())
	}
	ca := s.personalChatAgent(child)
	if ca == nil {
		return actool.Errorf("child model unavailable")
	}
	ca = ca.WithExtraTools(s.conversationTools(child))
	// The child's own wall-clock budget. The agent row still controls it; these are
	// the defaults when it does not.
	budget := time.Duration(a.RunSecs) * time.Second
	// Sizing matters: this was `run_seconds` (1200s = 20 min) clamped to 30 min, and
	// the measured effect was that hard single-challenge work died mid-flight —
	// 4 of 5 children in one session ended with `delegation_budget` at exactly
	// 20m0s, one of them mid-`analyze_media`, another mid-`mkdir`. Their findings
	// survived in the activity log but the parent got an abort instead of a result.
	//
	// The data says 20 minutes is not generous: across this install 52 sessions ran
	// past 20 minutes and 9 past 30. A hard CTF challenge that a solver is actually
	// making progress on routinely needs more.
	//
	// So the defaults move up, and the hard ceiling moves up with them. The ceiling
	// still exists — an unbounded child is a runaway — but it is now above the range
	// real work occupies rather than inside it.
	if budget <= 0 {
		budget = defaultChildBudget
	}
	if budget > maxChildBudget {
		budget = maxChildBudget
	}
	runCtx, cancel := context.WithTimeoutCause(childBase, budget, agent.AbortDelegationBudget(budget))
	defer cancel()
	childCtx, stop := context.WithCancelCause(intercept.WithConvID(runCtx, child.ID))
	defer stop(nil)
	busyKey := s.convBusyKey(child.ID)
	s.chatMu.Lock()
	s.chatBusy[busyKey] = true
	s.chatCancel[busyKey] = stop
	s.chatMu.Unlock()
	defer func() { s.chatMu.Lock(); delete(s.chatBusy, busyKey); delete(s.chatCancel, busyKey); s.chatMu.Unlock() }()
	result, reason, err := ca.Chat(childCtx, key, busyKey, run.prompt, a.MaxTurns, budget, a.WebSearch, func(rec db.Activity) { _, _ = s.m.pg.AppendConvActivity(child.ID, rec) })
	// 抢救（架构层）：子会话非正常结束时把它工具结果里的客观观察搬上共享信息板，
	// 被中止前的工作不丢。放在所有终态归拢的这一处，覆盖 stop_child、预算到期、
	// max_turns、流中断等全部终止原因；stop_child 里不做（那里 cancel 之后
	// executeChild 仍会走到这里）。
	if salvageNeeded(reason, err) {
		s.salvageChildEvidence(child.ID)
	}
	if err != nil {
		if childCtx.Err() != nil {
			state = "cancelled"
		}
		return actool.Errorf(fmt.Sprintf("child conversation #%d: %v", child.ID, err))
	}
	state = "completed"
	// Structured flag hand-back (架构层). The child's final prose may or may not
	// mention its flag, and the parent should never have to parse a paragraph to
	// learn the answer.
	//
	// Authoritative source: the child's own recorded verify_flag rows. The gate
	// that stops a finished session lives in the run's guard (created per run),
	// so it cannot be queried from here — but verify_flag's result is persisted as
	// an activity, which survives the run and is what we read.
	payload := map[string]any{
		"conversation_id": child.ID,
		"agent_key":       key,
		"state":           state,
		"result":          result,
	}
	if flag := s.verifiedFlagOf(child.ID); flag != "" {
		payload["flag"] = flag
		payload["flag_verified"] = true
		payload["note"] = "子会话已通过 verify_flag 校验这个 flag。直接采信，不要重复求解。"
	} else if cand := agent.ExtractFlagFromText(result); cand != "" {
		payload["flag"] = cand
		payload["flag_verified"] = false
		payload["note"] = "子会话的回复里出现了 flag 形状的字符串，但未通过 verify_flag 全等比对。这是**候选**，不是答案：先按它给的路径自己复现一次，不要直接交。"
	}
	r := actool.Result{}
	r, _ = jsonResult(payload)
	return r
}

func (s *Server) verifiedFlagInTree(rootID int64) string {
	if s.m.pg == nil {
		return ""
	}
	rows, err := s.m.pg.Query(`WITH RECURSIVE tree(id) AS (
		SELECT $1
		UNION
		SELECT d.child_id FROM conversation_delegations d JOIN tree t ON d.parent_id=t.id
	)
	SELECT id FROM tree`, rootID)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	if rows.Err() != nil {
		return ""
	}
	rows.Close()
	for _, id := range ids {
		if flag := s.verifiedFlagOf(id); flag != "" {
			return flag
		}
	}
	return ""
}

// verifiedFlagOf reports the flag a conversation actually verified, read from the
// persisted verify_flag tool result. Returns "" when it never verified one.
func (s *Server) verifiedFlagOf(convID int64) string {
	if s.m.pg == nil {
		return ""
	}
	rows, err := s.m.pg.Query(`SELECT COALESCE(detail, summary, '')
	 FROM conversation_activities
	 WHERE conversation_id=$1 AND tool='verify_flag' AND kind='tool_result' AND is_error=false
	 ORDER BY id DESC LIMIT 5`, convID)
	if err != nil {
		return ""
	}
	defer rows.Close()
	for rows.Next() {
		var body string
		if rows.Scan(&body) != nil {
			continue
		}
		var out struct {
			Verified bool   `json:"verified"`
			Flag     string `json:"flag"`
		}
		if json.Unmarshal([]byte(body), &out) == nil && out.Verified && out.Flag != "" {
			return out.Flag
		}
	}
	return ""
}

// sharedEvidenceBlock renders the tree's shared observation board for injection
// into a child's task. Bounded: newest 40 entries, each claim clipped, so a long
// campaign cannot blow up a child's opening context.
func (s *Server) sharedEvidenceBlock(rootID, selfID int64) string {
	pg := s.m.pg
	if pg == nil {
		return ""
	}
	rows, err := pg.ListSharedEvidence(rootID, 200)
	if err != nil || len(rows) == 0 {
		return ""
	}
	if len(rows) > 40 {
		rows = rows[len(rows)-40:]
	}
	var b strings.Builder
	b.WriteString("【共享信息板 · 全树已核实的客观观察】\n")
	b.WriteString("下面每一条都是某个 agent 亲自测到/读到的原始事实（带复查方式），**不是结论**。\n")
	b.WriteString("用法：先扫一遍，任何与你任务相关的事实直接采信并跳过重推；但**结论要你自己下**——\n")
	b.WriteString("如果你从这些观察推出的判断与派发人不同，按你自己的判断走，并把你新核实到的事实写回板上（share_evidence）。\n")
	for _, r := range rows {
		who := r.AuthorKey
		if r.AuthorID != selfID {
			who = fmt.Sprintf("%s#%d", r.AuthorKey, r.AuthorID)
		}
		b.WriteString("- [" + who + "] " + clipEvidence(r.Claim, 300))
		if r.Refs != "" {
			b.WriteString("  ↳ " + clipEvidence(r.Refs, 200))
		}
		b.WriteString("\n")
	}
	b.WriteString("（若某条与你的实测冲突，以你的实测为准，并把差异写回板上——冲突本身是信息。）")
	return b.String()
}

func clipEvidence(s string, n int) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\r", "")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func (s *Server) conversationDelegations(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, "invalid conversation")
		return
	}
	rows, err := pg.Query(`WITH RECURSIVE descendants(child_id) AS (
	 SELECT child_id FROM conversation_delegations WHERE parent_id=$1
	 UNION
	 SELECT d.child_id FROM conversation_delegations d JOIN descendants p ON d.parent_id=p.child_id
	) SELECT c.id,c.agent_key,c.title,d.state,d.parent_id FROM descendants tree
	 JOIN conversation_delegations d ON d.child_id=tree.child_id
	 JOIN conversations c ON c.id=d.child_id ORDER BY c.id`, id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer rows.Close()
	type item struct {
		ID         int64         `json:"id"`
		AgentKey   string        `json:"agent_key"`
		Title      string        `json:"title"`
		State      string        `json:"state"`
		ParentID   int64         `json:"parent_id"`
		Running    bool          `json:"running"`
		Activities []ActivityDTO `json:"activities"`
	}
	items := []item{}
	for rows.Next() {
		var v item
		if err = rows.Scan(&v.ID, &v.AgentKey, &v.Title, &v.State, &v.ParentID); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		items = append(items, v)
	}
	if err = rows.Err(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	// The delegation list is also the live operator feed for a parent session.
	// A bounded tail keeps polling cheap while still exposing the latest worker
	// reasoning, tool calls and result messages without opening child tabs.
	s.chatMu.Lock()
	for i := range items {
		items[i].Running = s.chatBusy[s.convBusyKey(items[i].ID)]
		if items[i].Running {
			items[i].State = "running"
		}
	}
	s.chatMu.Unlock()
	for i := range items {
		activity, _, activityErr := pg.ConvActivityPage(items[i].ID, 0, 12)
		if activityErr != nil {
			writeErr(w, 500, activityErr.Error())
			return
		}
		items[i].Activities = make([]ActivityDTO, 0, len(activity))
		for _, record := range activity {
			items[i].Activities = append(items[i].Activities, activityDTO(record))
		}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}
