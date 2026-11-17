package server

// Per-conversation context accounting for the right-hand context panel.
//
// Two figures are reported and they are NOT the same thing — conflating them is
// what makes a context gauge useless:
//
//	prompt_tokens  = the size of the prompt on the most recent model call, i.e.
//	                 how much of the context window is occupied RIGHT NOW.
//	spent_*        = the thread's cumulative spend (cost), taken from the last
//	                 terminal result row.
//
// The subtlety that produced a 2.8M "occupancy" on a 128k window: the SDK's
// KindUsage event carries CUMULATIVE session usage (harness/query.go emits
// `l.usage`, which is a running total that also survives resume). Storing that
// number as the row's token columns is right for a cost ledger, but it is not
// occupancy. A single model call's prompt size is the DELTA between consecutive
// cumulative rows — so that is what this file computes.
//
// Sources, in order:
//  1. the two newest kind='usage' rows → occupancy is their difference;
//  2. a single kind='usage' row → it is the first turn, so cumulative == the call;
//  3. otherwise the newest kind='result' row (same reasoning when it is the only one).

import (
	"net/http"
	"strconv"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

type convContext struct {
	ConversationID int64 `json:"conversation_id"`
	// PromptTokens is the size of the prompt on the most recent model call —
	// what occupies the context window.
	PromptTokens     int `json:"prompt_tokens"`
	InputTokens      int `json:"input_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens"`
	OutputTokens     int `json:"output_tokens"`
	// Cumulative spend for the whole thread (last terminal row, not a sum — the
	// rows themselves are cumulative, so summing them would multiply-count).
	SpentInputTokens  int `json:"spent_input_tokens"`
	SpentOutputTokens int `json:"spent_output_tokens"`
	// WindowTokens is the compaction window the run was built with.
	WindowTokens int `json:"window_tokens"`
	// CompactAtTokens is the token count at which the SDK actually summarizes,
	// so the gauge can show the real danger line rather than the raw window.
	CompactAtTokens int `json:"compact_at_tokens"`
	Percent         int `json:"percent"`
	// Steps is the number of activity rows (proxy for conversation length).
	Steps int `json:"steps"`
	// Model is the effective model id, for the panel header.
	Model string `json:"model"`
	// Source says where the occupancy figure came from: live|result|none.
	Source string `json:"source"`
	// OpenAIWire is true when the run used an OpenAI-format endpoint, where
	// input_tokens already contains the cached portion (see the occupancy block).
	OpenAIWire bool `json:"openai_wire"`
	// Categories is the per-category breakdown (system prompt / tool schemas /
	// skills / memory / messages split into tool results, assistant and user
	// text). This is the detailed view Claude Code shows — it answers "what is
	// eating my context", which a single percentage cannot.
	Categories ContextBreakdown `json:"categories"`
	// StaticOverhead is what every request carries before any message: system
	// prompt + tool schemas. The compactor cannot see it.
	StaticOverhead int `json:"static_overhead"`
	// EffectiveWindow is the window the compactor was actually given
	// (model window minus StaticOverhead), so the panel can explain the gauge.
	EffectiveWindow int `json:"effective_window"`
	// TopTools lists the most expensive tool schemas, largest first.
	TopTools []agent.ToolSchemaCost `json:"top_tools,omitempty"`
}

// ContextBreakdown mirrors agent.ContextCategories for the wire.
type ContextBreakdown struct {
	SystemPrompt  int `json:"system_prompt"`
	ToolSchemas   int `json:"tool_schemas"`
	Skills        int `json:"skills"`
	Memory        int `json:"memory"`
	Messages      int `json:"messages"`
	ToolResults   int `json:"tool_results"`
	AssistantText int `json:"assistant_text"`
	UserText      int `json:"user_text"`
	Total         int `json:"total"`
	Free          int `json:"free"`
	// Denominator is what every row above is a share OF: the context window.
	// Rows therefore sum to 100% (used + free = window). Distinct from Total,
	// which is only the used part.
	Denominator int `json:"denominator"`
}

type usageRow struct {
	kind   string
	in     int
	out    int
	cr     int
	cw     int
	isTerm bool
}

// convContextStats builds the context panel payload for one conversation.
func (s *Server) convContextStats(c *db.Conversation) (convContext, error) {
	out := convContext{ConversationID: c.ID, Source: "none"}
	cfg, _, _ := s.personalProfileConfig(c)
	out.Model = cfg.Model
	// The input_tokens column means different things per wire format; the panel
	// must not double-count on OpenAI. See the occupancy comment below.
	out.OpenAIWire = cfg.Format == llm.FormatOpenAI || cfg.Format == llm.FormatOpenAIResponses
	window := s.compactionWindowFor(c)
	out.WindowTokens = window
	out.CompactAtTokens = agent.CompactTriggerTokens(window)

	// The newest few usage rows (cumulative) plus the newest terminal row. Two
	// usage rows are enough to form a delta; the terminal row supplies spend.
	rows, err := s.m.pg.Query(`SELECT kind, COALESCE(input_tokens,0), COALESCE(output_tokens,0),
	 COALESCE(cache_read_tokens,0), COALESCE(cache_write_tokens,0)
	 FROM conversation_activities
	 WHERE conversation_id=$1 AND kind IN ('usage','result')
	 ORDER BY id DESC LIMIT 8`, c.ID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	var usage []usageRow
	var terminal *usageRow
	for rows.Next() {
		var r usageRow
		if err := rows.Scan(&r.kind, &r.in, &r.out, &r.cr, &r.cw); err != nil {
			return out, err
		}
		if r.kind == "result" {
			if terminal == nil {
				v := r
				terminal = &v
			}
			continue
		}
		usage = append(usage, r)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}

	// Occupancy: a single call's prompt size, i.e. the delta between the two most
	// recent cumulative usage rows.
	//
	// CRITICAL: how the prompt size is derived depends on the wire format, because
	// the two conventions disagree about whether cached tokens are included in
	// input_tokens —
	//
	//	OpenAI:    input_tokens = prompt_tokens, which ALREADY CONTAINS cached_tokens
	//	           (norma llm/openai.go: InputTokens=PromptTokens, CacheReadTokens=CachedTokens)
	//	Anthropic: input_tokens EXCLUDES cache_read/cache_creation
	//
	// Summing input+cache_read+cache_write is therefore correct on Anthropic and
	// exactly 2× on OpenAI. That bug showed a 128k run as 199k "99%" while the
	// compactor — which gates on the provider's own number — had nothing to do.
	openAIWire := out.OpenAIWire
	combine := func(in, cr, cw int) int {
		if openAIWire {
			return in // prompt_tokens already includes the cached portion
		}
		return in + cr + cw
	}
	switch {
	case len(usage) >= 2:
		cur, prev := usage[0], usage[1]
		out.InputTokens, out.CacheReadTokens, out.CacheWriteTokens = cur.in-prev.in, cur.cr-prev.cr, cur.cw-prev.cw
		out.PromptTokens = combine(out.InputTokens, out.CacheReadTokens, out.CacheWriteTokens)
		out.OutputTokens = maxInt(0, cur.out-prev.out)
		out.Source = "live"
	case len(usage) == 1:
		cur := usage[0]
		out.InputTokens, out.CacheReadTokens, out.CacheWriteTokens = cur.in, cur.cr, cur.cw
		out.PromptTokens = combine(cur.in, cur.cr, cur.cw)
		out.OutputTokens = cur.out
		out.Source = "live"
	case terminal != nil:
		out.InputTokens, out.CacheReadTokens, out.CacheWriteTokens = terminal.in, terminal.cr, terminal.cw
		out.PromptTokens = combine(terminal.in, terminal.cr, terminal.cw)
		out.OutputTokens = terminal.out
		out.Source = "result"
	}

	// Spend is the last cumulative figure, not a sum over rows.
	if terminal != nil {
		out.SpentInputTokens, out.SpentOutputTokens = terminal.in, terminal.out
	} else if len(usage) > 0 {
		cur := usage[0]
		out.SpentInputTokens, out.SpentOutputTokens = cur.in, cur.out
	}

	if out.PromptTokens > 0 && window > 0 {
		out.Percent = out.PromptTokens * 100 / window
		if out.Percent > 100 {
			out.Percent = 100
		}
	}
	_ = s.m.pg.QueryRow(`SELECT count(*) FROM conversation_activities WHERE conversation_id=$1`, c.ID).Scan(&out.Steps)
	s.fillContextBreakdown(c, &out)
	return out, nil
}

// fillContextBreakdown adds the per-category split. The static half (system
// prompt + tool schemas) is rebuilt here from the same inputs the runner uses;
// the message half is derived from the live prompt_tokens figure rather than
// re-estimating history, so the categories always sum to the number the
// provider actually reported.
//
// Scaling note: messages are split in proportion to the SHAPE derived from the
// transcript, then scaled so tool_results+assistant+user == prompt_tokens −
// static. Without that scaling the panel would show an estimate next to an
// exact figure and the two would disagree, which is worse than no breakdown.
func (s *Server) fillContextBreakdown(c *db.Conversation, out *convContext) {
	cats, tools := s.staticContextFor(c)
	static := cats.SystemPrompt + cats.ToolSchemas + cats.Skills + cats.Memory
	out.StaticOverhead = static
	out.EffectiveWindow = compressWindow(out.WindowTokens, static)

	// Shape of the message half, from the recorded transcript.
	shape := s.messageShape(c.ID)
	msgTotal := out.PromptTokens - static
	if msgTotal < 0 {
		msgTotal = 0
	}
	shaped := shape.ToolResults + shape.AssistantText + shape.UserText
	out.Categories = ContextBreakdown{
		SystemPrompt: cats.SystemPrompt,
		ToolSchemas:  cats.ToolSchemas,
		Skills:       cats.Skills,
		Memory:       cats.Memory,
	}
	if shaped > 0 && msgTotal > 0 {
		out.Categories.ToolResults = msgTotal * shape.ToolResults / shaped
		out.Categories.AssistantText = msgTotal * shape.AssistantText / shaped
		out.Categories.UserText = msgTotal - out.Categories.ToolResults - out.Categories.AssistantText
	} else if msgTotal > 0 {
		// No per-kind shape available (activity rows without details, e.g. a run
		// whose steps were pruned). The panel must still add up: put the whole
		// message half into one row rather than silently losing it, otherwise the
		// gauge says 100k while the breakdown sums to 3k and the operator cannot
		// tell which number is lying.
		out.Categories.UserText = msgTotal
	}
	out.Categories.Messages = out.Categories.ToolResults + out.Categories.AssistantText + out.Categories.UserText
	out.Categories.Total = static + out.Categories.Messages
	// Free is measured against the WINDOW, while Total only counts what is in
	// use. Those are two different denominators, so the panel cannot divide every
	// row by Total and also draw Free on the same bar — the percentages summed to
	// ~130% and the numbers did not look like they belonged to one chart.
	//
	// Fixed here rather than in the UI: the wire now carries an explicit
	// Denominator that every row (including Free) is a share of, so the rows sum
	// to 100% by construction.
	if out.WindowTokens > out.Categories.Total {
		out.Categories.Free = out.WindowTokens - out.Categories.Total
	}
	out.Categories.Denominator = out.WindowTokens
	if out.Categories.Denominator < out.Categories.Total {
		out.Categories.Denominator = out.Categories.Total
	}
	out.TopTools = topToolsForPanel(tools)
}

// messageShape estimates the composition of the conversation history from the
// activity log. It uses byte volume per kind, which is what actually drives
// token count, and is cheap to compute from the DB.
func (s *Server) messageShape(convID int64) agent.ContextCategories {
	var shape agent.ContextCategories
	rows, err := s.m.pg.Query(`SELECT COALESCE(kind,''),
	 COALESCE(sum(length(COALESCE(detail, summary, ''))),0)
	 FROM conversation_activities WHERE conversation_id=$1
	 GROUP BY COALESCE(kind,'')`, convID)
	if err != nil {
		return shape
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var chars int64
		if err := rows.Scan(&kind, &chars); err != nil {
			return shape
		}
		tokens := int(chars) / 3 // mixed CJK/ASCII
		switch kind {
		case "tool_result":
			shape.ToolResults += tokens
		case "tool_use", "text", "thinking", "result":
			shape.AssistantText += tokens
		case "user":
			shape.UserText += tokens
		}
	}
	return shape
}

// staticContextFor reports the static half of the context split: the tool list
// the run would build (built-in tools + the CTF session tools), and their schema
// cost. The system-prompt text is not reconstructed here — the run records its
// real budget keyed by session (agent.RecordedContextBudget), and that record is
// preferred when present. This function is the fallback for a conversation that
// has not run yet, where only the tool overhead is knowable.
func (s *Server) staticContextFor(c *db.Conversation) (agent.ContextCategories, []actool.CoreTool) {
	tools := agent.HostDefaultTools()
	if agent.IsCTFRole(c.AgentKey) {
		tools = append(tools, agent.CTFSessionTools(c.AgentKey)...)
	}
	// System prompt: the role's template, resolved the same way the runner does
	// (DB override first, then the code default). It is not rendered with live
	// variables here — the parts that vary per run are small, and the point of
	// this row is to show that the prompt itself has a real cost.
	sysText := agent.SystemPromptText(c.AgentKey)
	return agent.BuildContextCategories(sysText, tools, nil), tools
}

// compressWindow mirrors agent.effectiveWindowForCompaction for reporting.
func compressWindow(modelWindow, static int) int {
	const minEffective = 16000
	w := modelWindow - static
	if w < minEffective {
		w = minEffective
	}
	return w
}

func topToolsForPanel(tools []actool.CoreTool) []agent.ToolSchemaCost {
	return agent.TopToolSchemas(tools, 6)
}

// compactionWindowFor resolves the context window the conversation's runs are
// built with. Mirrors personalChatAgent → cfg.CompactionWindow().
func (s *Server) compactionWindowFor(c *db.Conversation) int {
	cfg, _, ok := s.personalProfileConfig(c)
	if !ok {
		return 200000
	}
	return cfg.CompactionWindow()
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (s *Server) conversationContext(w http.ResponseWriter, r *http.Request) {
	_, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	stats, err := s.convContextStats(c)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, stats)
}

// conversationDelegationTree returns the whole tree rooted at the conversation
// (or, when the conversation is itself a child, rooted at its root) as a flat
// node list with parent ids — the sidebar renders it as a collapsible folder
// tree. Kept separate from conversationDelegations (which is the live operator
// feed for one parent) because the sidebar needs the tree even while collapsed.
func (s *Server) conversationDelegationTree(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, "invalid conversation")
		return
	}
	root := pg.ConversationRoot(id)
	type node struct {
		ID       int64  `json:"id"`
		ParentID int64  `json:"parent_id"`
		AgentKey string `json:"agent_key"`
		Title    string `json:"title"`
		State    string `json:"state"`
		Running  bool   `json:"running"`
	}
	// One query for the whole subtree, including the root (parent_id 0).
	rows, err := pg.Query(`WITH RECURSIVE tree(id) AS (
	 SELECT $1
	 UNION
	 SELECT d.child_id FROM conversation_delegations d JOIN tree t ON d.parent_id=t.id
	) SELECT c.id, COALESCE(d.parent_id,0), c.agent_key, c.title, COALESCE(d.state,'')
	 FROM tree t JOIN conversations c ON c.id=t.id
	 LEFT JOIN conversation_delegations d ON d.child_id=c.id
	 ORDER BY c.id`, root)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer rows.Close()
	out := []node{}
	for rows.Next() {
		var n node
		if err := rows.Scan(&n.ID, &n.ParentID, &n.AgentKey, &n.Title, &n.State); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.chatMu.Lock()
	for i := range out {
		if s.chatBusy[s.convBusyKey(out[i].ID)] {
			out[i].Running = true
			out[i].State = "running"
		}
	}
	s.chatMu.Unlock()
	writeJSON(w, 200, map[string]any{"root_id": root, "items": out})
}
