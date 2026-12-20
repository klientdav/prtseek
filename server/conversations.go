package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/harness"
)

const (
	maxConversationRequestBytes  = 64 << 10
	maxConversationAgentKeyRunes = 120
	maxConversationTitleRunes    = 200
	ctfTriageRunBudget           = 120 * time.Minute
)

func decodeConversationRequest(w http.ResponseWriter, r *http.Request, value any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxConversationRequestBytes)
	if err := decode(r, value); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, "请求正文过大")
		} else {
			writeErr(w, http.StatusBadRequest, err.Error())
		}
		return false
	}
	return true
}

// ---------- conversations (chat page) ----------
//
// A conversation is a ChatGPT-style thread bound to an agent key, independent of
// the pentest task graph. Turns run on ChatAgent; steps persist to
// conversation_activities and the browser POLLS ?since=cursor for live updates
// (no per-conversation SSE broadcaster needed).

type conversationListItem struct {
	personalConversationView
	Running          bool   `json:"running"`
	BackgroundStatus string `json:"background_status,omitempty"`
	BackgroundPaused bool   `json:"background_paused,omitempty"`
	BackgroundTaskID string `json:"background_task_id,omitempty"`
	// ParentID / ChildCount make the delegation tree visible in the sidebar: a
	// child row is normally folded under its parent, and a parent row shows how
	// many sub-sessions it owns. Absent (nil) means "no delegation edge".
	ParentID   *int64 `json:"parent_id,omitempty"`
	ChildCount int    `json:"child_count,omitempty"`
	// FolderID is the 任务夹 this conversation is filed under (absent = unfiled).
	// Children inherit their parent's folder at delegation time, so a whole tree
	// reports the same folder id.
	FolderID *int64 `json:"folder_id,omitempty"`
}

func (s *Server) pgListConversations(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	cs, err := pg.ListConversations()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	items := make([]conversationListItem, 0, len(cs))
	busy := make(map[int64]bool, len(cs))
	s.chatMu.Lock()
	for _, c := range cs {
		busy[c.ID] = s.chatBusy[s.convBusyKey(c.ID)]
	}
	s.chatMu.Unlock()
	// Delegation edges: children fold under their parent in the sidebar, and each
	// parent advertises how many sub-sessions it owns so the folder can show it.
	parents, err := pg.ConversationParentMap()
	if err != nil {
		parents = nil // the list is still useful without the tree
	}
	children := make(map[int64]int, len(parents))
	for _, pid := range parents {
		children[pid]++
	}
	pinned := map[int64]bool{}
	for _, c := range cs {
		if c.Pinned {
			pinned[c.ID] = true
		}
	}
	// 任务夹归属：一次查询拿全表映射，避免每个会话查一次。
	folders, err := pg.ConversationFolderMap()
	if err != nil {
		folders = nil // 列表本身仍然可用，只是不显示归夹
	}
	for _, c := range cs {
		item := conversationListItem{personalConversationView: s.personalConversationView(c), Running: busy[c.ID]}
		if pid, ok := parents[c.ID]; ok {
			// A pinned child stays top-level: the operator asked for it explicitly.
			if !pinned[c.ID] {
				v := pid
				item.ParentID = &v
			}
		}
		if n := children[c.ID]; n > 0 {
			item.ChildCount = n
		}
		if fid, ok := folders[c.ID]; ok && fid > 0 {
			v := fid
			item.FolderID = &v
		}
		if run, err := pg.PersonalBackgroundRun(c.ID, ""); err == nil && run != nil {
			item.BackgroundTaskID = strconv.FormatInt(run.TaskID, 10)
			item.BackgroundStatus = run.State
			if t, ok := s.m.Task(item.BackgroundTaskID); ok {
				life := t.lifecycleSnapshot()
				item.BackgroundPaused = life.Paused
				item.BackgroundStatus = life.Status
				if item.BackgroundStatus == "created" {
					item.BackgroundStatus = "running"
				}
				if life.Paused && !db.IsTerminal(life.Status) {
					item.BackgroundStatus = "paused"
					if run.State == "needs_review" {
						item.BackgroundStatus = run.State
					}
				}
				if run.State == "stopped" {
					item.BackgroundStatus = "stopped"
				}
			}
		}
		items = append(items, item)
	}
	writeJSON(w, 200, map[string]any{"conversations": items})
}

func (s *Server) pgCreateConversation(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		Mode            string `json:"mode"`
		AgentKey        string `json:"agent_key"`
		Title           string `json:"title"`
		LLMProfileID    *int64 `json:"llm_profile_id"`
		ReasoningEffort string `json:"reasoning_effort"`
	}
	if !decodeConversationRequest(w, r, &req) {
		return
	}
	// There is no mode switch: all conversations are CTF operations, while the
	// selected enabled agent defines the operator-designed collaboration graph.
	req.Mode = "ctf"
	var entryErr error
	req.AgentKey, entryErr = workflowEntry(req.Mode, req.AgentKey)
	if entryErr != nil {
		writeErr(w, 400, entryErr.Error())
		return
	}
	if req.AgentKey == "" {
		writeErr(w, 400, "agent_key 不能为空")
		return
	}
	if utf8.RuneCountInString(req.AgentKey) > maxConversationAgentKeyRunes {
		writeErr(w, 400, fmt.Sprintf("agent_key 最多 %d 个字符", maxConversationAgentKeyRunes))
		return
	}
	a, err := pg.GetAgentByKey(req.AgentKey)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if a == nil {
		writeErr(w, 404, "agent 不存在")
		return
	}
	if !a.Enabled || pg.AgentArchived(a.Key) {
		writeErr(w, 400, "Agent 已停用或删除")
		return
	}
	if req.LLMProfileID != nil {
		if _, ok := s.loadProfileConfig(*req.LLMProfileID); !ok {
			writeErr(w, 400, "指定的 LLM 配置不存在或未设置 API Key")
			return
		}
	}
	if err := s.validatePersonalEffort(&db.Conversation{AgentKey: req.AgentKey, LLMProfileID: req.LLMProfileID}, req.ReasoningEffort); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "新对话"
	}
	if utf8.RuneCountInString(title) > maxConversationTitleRunes {
		writeErr(w, 400, fmt.Sprintf("标题最多 %d 个字符", maxConversationTitleRunes))
		return
	}
	c, err := pg.CreateConversation(req.AgentKey, title, req.LLMProfileID, db.PersonalConversationSettings{ReasoningEffort: req.ReasoningEffort})
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, s.personalConversationView(c))
}

func (s *Server) pgUpdateConversation(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	var req struct {
		LLMProfileID    *int64  `json:"llm_profile_id"` // null clears the override
		ReasoningEffort *string `json:"reasoning_effort"`
	}
	if !decodeConversationRequest(w, r, &req) {
		return
	}
	if req.LLMProfileID != nil {
		if _, ok := s.loadProfileConfig(*req.LLMProfileID); !ok {
			writeErr(w, 400, "指定的 LLM 配置不存在或未设置 API Key")
			return
		}
	}
	key, controlKey := s.convBusyKey(c.ID), "background-control-"+strconv.FormatInt(c.ID, 10)
	s.chatMu.Lock()
	if s.chatBusy[key] || s.chatBusy[controlKey] {
		s.chatMu.Unlock()
		writeErr(w, 409, "请等待当前轮结束，后台任务请先暂停再切换模型")
		return
	}
	s.chatBusy[key], s.chatBusy[controlKey] = true, true
	s.chatMu.Unlock()
	defer func() { s.chatMu.Lock(); delete(s.chatBusy, key); delete(s.chatBusy, controlKey); s.chatMu.Unlock() }()
	c, err := pg.GetConversation(c.ID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if c == nil {
		writeErr(w, 404, "conversation not found")
		return
	}
	settings, err := pg.PersonalConversationSettings(c.ID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	effort := settings.ReasoningEffort
	if req.ReasoningEffort != nil {
		effort = *req.ReasoningEffort
	}
	next := *c
	next.LLMProfileID = req.LLMProfileID
	if err := s.validatePersonalEffort(&next, effort); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	run, err := s.preparePersonalProfileChange(c.ID)
	if err != nil {
		writeErr(w, 409, err.Error())
		return
	}
	if err := s.updatePersonalProfile(c, req.LLMProfileID, effort, settings.ResponseLanguage, run); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, s.personalConversationView(&next))
}

// convByID resolves the {id} path value to a conversation (404 if absent).
func (s *Server) convByID(w http.ResponseWriter, r *http.Request) (*db.DB, *db.Conversation, bool) {
	pg := s.pg(w)
	if pg == nil {
		return nil, nil, false
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad conversation id")
		return nil, nil, false
	}
	c, err := pg.GetConversation(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return nil, nil, false
	}
	if c == nil {
		writeErr(w, 404, "conversation not found")
		return nil, nil, false
	}
	return pg, c, true
}

func (s *Server) pgRenameConversation(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	var req struct {
		Title  *string `json:"title"`
		Pinned *bool   `json:"pinned"`
	}
	if !decodeConversationRequest(w, r, &req) {
		return
	}
	if req.Title == nil && req.Pinned == nil {
		writeErr(w, 400, "至少需要提供 title 或 pinned")
		return
	}
	if req.Title != nil {
		title := strings.TrimSpace(*req.Title)
		if title == "" {
			writeErr(w, 400, "标题不能为空")
			return
		}
		if utf8.RuneCountInString(title) > maxConversationTitleRunes {
			writeErr(w, 400, fmt.Sprintf("标题最多 %d 个字符", maxConversationTitleRunes))
			return
		}
		req.Title = &title
	}
	updated, err := pg.UpdateConversation(c.ID, db.ConversationPatch{Title: req.Title, Pinned: req.Pinned})
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if updated == nil {
		writeErr(w, 404, "conversation not found")
		return
	}
	writeJSON(w, 200, updated)
}

func (s *Server) pgDeleteConversation(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	if run, err := pg.PersonalBackgroundRun(c.ID, ""); err != nil {
		writeErr(w, 500, err.Error())
		return
	} else if run != nil {
		writeErr(w, 409, "此会话关联后台执行记录，请保留会话以便回查结果")
		return
	}
	s.cancelConversation(c.ID)
	s.cancelSideWhere(func(p sidequestion.Parent) bool { return p.ConversationID == c.ID })
	if err := pg.DeleteConversation(c.ID); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": c.ID})
}

const maxConversationDeleteBatch = 100

type conversationDeleteItem struct {
	ID    int64  `json:"id"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

func (s *Server) cancelConversation(id int64) {
	busyKey := s.convBusyKey(id)
	s.chatMu.Lock()
	cancel := s.chatCancel[busyKey]
	s.chatMu.Unlock()
	if cancel != nil {
		cancel(agent.AbortChatStoppedByUser)
	}
}

// pgDeleteConversationsBatch deletes up to 100 selected conversations in one
// database statement. Missing ids are reported per item so a stale list does not
// hide what was actually removed.
func (s *Server) pgDeleteConversationsBatch(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var request struct {
		IDs []int64 `json:"ids"`
	}
	if !decodeConversationRequest(w, r, &request) {
		return
	}
	ids := make([]int64, 0, len(request.IDs))
	seen := make(map[int64]struct{}, len(request.IDs))
	for _, id := range request.IDs {
		if id <= 0 {
			writeErr(w, http.StatusBadRequest, "对话 id 无效")
			return
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 || len(ids) > maxConversationDeleteBatch {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("ids 数量必须为 1-%d", maxConversationDeleteBatch))
		return
	}
	for _, id := range ids {
		if run, err := pg.PersonalBackgroundRun(id, ""); err != nil {
			writeErr(w, 500, err.Error())
			return
		} else if run != nil {
			writeErr(w, 409, "所选会话关联后台执行记录，请保留会话以便回查结果")
			return
		}
	}
	for _, id := range ids {
		s.cancelConversation(id)
		s.cancelSideWhere(func(p sidequestion.Parent) bool { return p.ConversationID == id })
	}
	deleted, err := pg.DeleteConversations(ids)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	deletedSet := make(map[int64]struct{}, len(deleted))
	for _, id := range deleted {
		deletedSet[id] = struct{}{}
	}
	items := make([]conversationDeleteItem, 0, len(ids))
	for _, id := range ids {
		_, ok := deletedSet[id]
		item := conversationDeleteItem{ID: id, OK: ok}
		if !ok {
			item.Error = "conversation not found"
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// convArchiveBatch archives or restores up to maxConversationDeleteBatch
// conversations in one call. Same id validation as the delete batch so a stale
// sidebar selection reports per-item results instead of silently dropping rows.
func (s *Server) convArchiveBatch(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var request struct {
		IDs      []int64 `json:"ids"`
		Archived bool    `json:"archived"`
	}
	if !decodeConversationRequest(w, r, &request) {
		return
	}
	ids := make([]int64, 0, len(request.IDs))
	seen := make(map[int64]struct{}, len(request.IDs))
	for _, id := range request.IDs {
		if id <= 0 {
			writeErr(w, http.StatusBadRequest, "对话 id 无效")
			return
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 || len(ids) > maxConversationDeleteBatch {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("ids 数量必须为 1-%d", maxConversationDeleteBatch))
		return
	}
	changed, err := pg.ArchiveConversations(ids, request.Archived)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	changedSet := make(map[int64]struct{}, len(changed))
	for _, id := range changed {
		changedSet[id] = struct{}{}
	}
	items := make([]conversationDeleteItem, 0, len(ids))
	for _, id := range ids {
		_, ok := changedSet[id]
		item := conversationDeleteItem{ID: id, OK: ok}
		if !ok {
			item.Error = "conversation not found"
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) convBusyKey(id int64) string { return "conv-" + strconv.FormatInt(id, 10) }

// pgConversationMessages returns steps after ?since=cursor plus whether a turn is
// still running (so the client knows to keep polling). Same item shape as the task
// activity stream, so the frontend transcript renderer is reused verbatim.
func (s *Server) pgConversationMessages(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit := atoiDefault(q.Get("limit"), 200)
	s.chatMu.Lock()
	running := s.chatBusy[s.convBusyKey(c.ID)]
	s.chatMu.Unlock()

	// Incremental tail: ?since=N returns steps after id N (ASC) — used by the live
	// poll and the post-send fetch. A generous cap so a burst is never dropped.
	if sv := q.Get("since"); sv != "" {
		since, _ := strconv.ParseInt(sv, 10, 64)
		items, cursor, err := pg.ConvActivityList(c.ID, since, max(limit, 1000))
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"items": activityDTOs(items), "cursor": cursor, "running": running, "hasMore": false})
		return
	}

	// History page (reverse pagination): no ?since → the latest page; ?before=N →
	// the page of older steps ending before id N. hasMore lets the client stop
	// loading earlier history once the top of the thread is reached.
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	items, hasMore, err := pg.ConvActivityPage(c.ID, before, limit)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	cursor := before
	if n := len(items); n > 0 {
		cursor = items[n-1].ID
	}
	writeJSON(w, 200, map[string]any{"items": activityDTOs(items), "cursor": cursor, "running": running, "hasMore": hasMore})
}

// pgConversationMsgDetail lazily returns one step's full detail blob.
func (s *Server) pgConversationMsgDetail(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	seq, ok := pathInt(r, "seq")
	if !ok {
		writeErr(w, 400, "bad seq")
		return
	}
	detail, err := pg.ConvActivityDetail(c.ID, seq)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"detail": detail})
}

// pgStopConversation aborts the in-flight run for one conversation (manual stop —
// the run/stop button in the chat UI). It cancels only THIS session's agent run;
// the P3 trigger queue is untouched, so the agent's next queued fire still starts.
func (s *Server) pgStopConversation(w http.ResponseWriter, r *http.Request) {
	_, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	busyKey := s.convBusyKey(c.ID)
	s.chatMu.Lock()
	cancel := s.chatCancel[busyKey]
	s.chatMu.Unlock()
	if cancel == nil {
		writeJSON(w, 200, map[string]any{"status": "idle"}) // nothing running
		return
	}
	cancel(agent.AbortChatStoppedByUser)
	writeJSON(w, 200, map[string]any{"status": "stopping"})
}

// pgSendConversationMessage persists the human turn, then runs the agent in the
// background (steps stream to conversation_activities, polled by the client). One
// in-flight turn per conversation.
func (s *Server) pgSendConversationMessage(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	a, err := pg.GetAgentByKey(c.AgentKey)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if a == nil || !a.Enabled || pg.AgentArchived(c.AgentKey) {
		writeErr(w, 409, "Agent 已停用或删除")
		return
	}
	var req struct {
		Message     string           `json:"message"`
		Attachments []chatAttachment `json:"attachments,omitempty"` // 方式1 上传的文件(路径相对会话工作目录)
		Interrupt   bool             `json:"interrupt,omitempty"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	msg := strings.TrimSpace(req.Message)
	if msg == "" && len(req.Attachments) == 0 {
		writeErr(w, 400, "消息不能为空")
		return
	}
	agentMessage, ok := s.prepareChatMentionMessage(w, msg)
	if !ok {
		return
	}
	if err := s.validatePersonalEffort(c, s.personalConversationSettings(c.ID).ReasoningEffort); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	// Same resolution as the background runner: honour the agent binding / this
	// conversation's chosen profile before falling back to the global config, so a
	// conversation that picked a valid LLM is not rejected just because no global
	// config is active.
	if s.resolveChatAgent(c) == nil {
		writeErr(w, 503, s.chatUnavailableReason())
		return
	}

	busyKey := s.convBusyKey(c.ID)
	if err := s.reserveConversationTurn(r.Context(), busyKey, req.Interrupt); err != nil {
		writeErr(w, 409, err.Error())
		return
	}

	// Framework preflight (架构层): on a CTF role's opening turn, if the input is
	// missing the material a challenge needs, prefix a mandatory preflight block
	// so the model must request the gaps and run a search before burning budget
	// on guesses. Must run BEFORE the user turn is appended (freshness check).
	fresh := conversationIsFresh(pg, c.ID)

	// persist + float the human turn; auto-title the thread from the first message.
	// Worker is the agent key (not "user") so the transcript stays a single lane
	// (no worker chips) — the kind='user' already right-aligns it as a human bubble.
	// With attachments, Detail carries {text, attachments} JSON so the transcript
	// renders attachment cards; without, Detail is the full text (Summary is truncated,
	// so the transcript lazy-loads Detail to show the message untruncated).
	ua := userActivityWithAttachments(c.AgentKey, msg, req.Attachments)
	ua.Summary = firstLine(msg, 200)
	if ua.Detail == "" {
		ua.Detail = msg
	}
	if _, err := pg.AppendConvActivity(c.ID, ua); err != nil {
		log.Printf("[conv %d] append user msg failed: %v", c.ID, err)
	}
	if c.Title == "" || c.Title == "新对话" {
		title := firstLine(msg, 40)
		if title == "" {
			title = "附件消息"
		}
		_ = pg.RenameConversation(c.ID, title)
	}
	_ = pg.TouchConversation(c.ID)

	// Append the uploaded files' ABSOLUTE paths so the ChatAgent opens them with its
	// Read/Bash tools. baseDir = the agent's per-session CWD (<workDir>/sessions/
	// conv-<id>/), matching chatUpload's landing dir and agent/chat.go's sessionWorkDir
	// — busyKey == convBusyKey(c.ID) == "conv-<id>" == that session id.
	baseDir := filepath.Join(s.m.dir, "sessions", busyKey)
	agentMsg := composeAgentMessage(agentMessage, req.Attachments, baseDir)
	if fresh {
		agentMsg = s.preflightForChat(c, agentMsg, len(req.Attachments), 0)
	}
	s.runConversation(c, agentMsg, busyKey, msg)
	writeJSON(w, 202, map[string]any{"status": "accepted"})
}

// reserveConversationTurn serializes an interrupting user message with the
// previous agent turn. Cancellation alone is not enough: the old turn must
// release its busy slot before a new transcript writer may start.
func (s *Server) reserveConversationTurn(ctx context.Context, busyKey string, interrupt bool) error {
	var ticker *time.Ticker
	if interrupt {
		ticker = time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
	}
	for {
		s.chatMu.Lock()
		if !s.chatBusy[busyKey] {
			s.chatBusy[busyKey] = true
			s.chatMu.Unlock()
			return nil
		}
		stop := s.chatCancel[busyKey]
		s.chatMu.Unlock()
		if !interrupt {
			return errors.New("该会话正在处理上一条消息，请稍候")
		}
		if stop != nil {
			stop(agent.AbortChatStoppedByUser)
		}
		select {
		case <-ctx.Done():
			return errors.New("上一轮仍在停止中，请稍后重试；新消息尚未发送")
		case <-ticker.C:
		}
	}
}

// runConversation runs ONE agent turn on a conversation in a background goroutine
// (each conversation is independent → parallel). Steps stream to
// conversation_activities. Shared by the chat HTTP handler and the P3 scheduler.
// busyKey clears when the run ends (best-effort in-flight marker).
func (s *Server) runConversation(c *db.Conversation, msg, busyKey string, userMessage ...string) {
	ctx, cancel := s.conversationRunContext(c.ID, busyKey)
	// Only the human-message handler supplies this field, before adding the
	// attachment manifest. Scheduler/retest prompts must not be labelled as users.
	if len(userMessage) == 1 {
		ctx = intercept.WithReviewContext(ctx, "", intercept.ReviewBackground{Source: intercept.BackgroundUserMessage, Text: userMessage[0]})
	}
	go s.runConversationTurn(ctx, cancel, c, msg, busyKey)
}

// runConversationSync runs ONE agent turn on a conversation and BLOCKS until the
// run ends (clearing busyKey). runConversation wraps it in a goroutine for the
// fire-and-forget chat path; the P3 trigger queue calls it directly so it can wait
// for completion before starting the next queued fire for the same agent.
func (s *Server) runConversationSync(c *db.Conversation, msg, busyKey string) {
	ctx, cancel := s.conversationRunContext(c.ID, busyKey)
	s.runConversationTurn(ctx, cancel, c, msg, busyKey)
}

// Register cancellation before returning 202, so an immediate stop/delete cannot
// miss a background goroutine which has not started yet.
func (s *Server) conversationRunContext(id int64, busyKey string) (context.Context, context.CancelCauseFunc) {
	// Per-run cancellable context so a manual stop (pgStopConversation) can abort
	// just this session. Registered under chatMu so the stop handler can find it.
	ctx, cancel := context.WithCancelCause(intercept.WithConvID(s.ctx, id))
	s.chatMu.Lock()
	s.chatCancel[busyKey] = cancel
	s.chatMu.Unlock()
	return ctx, cancel
}

func (s *Server) runConversationTurn(ctx context.Context, cancel context.CancelCauseFunc, c *db.Conversation, msg, busyKey string) {
	if c.AgentKey == "triage" {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeoutCause(ctx, ctfTriageRunBudget, agent.AbortCTFRunDeadline)
		defer stop()
	}
	// Bound the number of DISTINCT live delegation roots.
	//
	// Per-parent wave width (delegationWaveWidth) caps one level; this caps the
	// whole forest. Both are needed: a task whose children each spawn children has
	// many PARENTS, so a width-only limit still lets 3^depth prefixes advance at
	// once. Every turn of an ongoing root re-enters here, so acquire is per-root
	// re-entrant — a root waits only when a DIFFERENT root holds the slots.
	//
	// The wait is on the turn, not on the conversation: an already-running
	// conversation keeps its slot for the whole turn, and a new one queues. That is
	// the intended shape — spread work across time, do not drop it.
	root := c.ID
	if s.m.pg != nil {
		root = s.m.pg.ConversationRoot(c.ID)
	}
	defer func() {
		cancel(agent.AbortChatTurnFinished)
		s.chatMu.Lock()
		delete(s.chatBusy, busyKey)
		delete(s.chatCancel, busyKey)
		s.chatMu.Unlock()
	}()
	finishWait := logSlotWait(c.ID, root, "root")
	acquireErr := s.roots.acquire(ctx, root)
	finishWait(acquireErr)
	if acquireErr != nil {
		_, _ = s.m.pg.AppendConvActivity(c.ID, db.Activity{Worker: c.AgentKey, Kind: "text", IsError: true, Summary: "会话排队未能开始：" + acquireErr.Error()})
		return
	}
	defer s.roots.release(root)
	language := inferPersonalLanguage(msg, s.personalConversationSettings(c.ID).ResponseLanguage)
	if err := s.m.pg.SetPersonalConversationLanguage(c.ID, language); err != nil {
		_, _ = s.m.pg.AppendConvActivity(c.ID, db.Activity{Kind: "text", IsError: true, Summary: "无法保存本次会话语言设置，请稍后再试。"})
		return
	}
	ctx = agent.WithResponseLanguage(ctx, language)
	if s.runPersonalBackgroundMessage(ctx, c, msg) {
		return
	}
	// Only the first turn executes a historical retest. Follow-up conversation
	// turns may explain the sealed result; the result tool refuses to overwrite it.
	finishStatus, finishReason := "failed", "Agent 未能启动"
	if c.AgentKey == "reporter" {
		manualReview, err := s.isHistoricalFindingReview(c.ID)
		if err != nil {
			finishReason = err.Error()
			_, _ = s.m.pg.Exec(`UPDATE finding_case_review_runs SET state='failed',error=$2 WHERE conversation_id=$1`, c.ID, finishReason)
			return
		}
		if manualReview {
			ctx = agent.WithFindingCaseReview(ctx)
		}
		defer func() {
			state := "done"
			reason := ""
			if finishStatus != "completed" || ctx.Err() != nil {
				state = "failed"
				reason = finishReason
				if ctx.Err() != nil {
					reason = "整理已停止或服务关闭"
				}
			}
			if state == "done" && manualReview {
				if err := s.validateFindingReviewCompletion(c.ID); err != nil {
					state, reason = "failed", err.Error()
				}
			}
			_, _ = s.m.pg.Exec(`UPDATE finding_case_review_runs SET state=$2,error=$3 WHERE conversation_id=$1 AND state='running'`, c.ID, state, reason)
		}()
	}
	if c.AgentKey == db.FindingRetestAgentKey {
		// Read without the run cancellation so an immediate stop still seals pending.
		r, err := s.m.pg.FindingRetestForConversation(context.Background(), c.ID)
		if err != nil {
			// The sealing defer below needs r.ID, which we do not have here. Seal by
			// conversation instead, otherwise the row stays 'pending' forever.
			log.Printf("[conv %d] load retest: %v", c.ID, err)
			if err := s.m.pg.FailPendingRetestForConversation(c.ID, "复测状态读取失败，请重新发起"); err != nil {
				log.Printf("[conv %d] seal retest: %v", c.ID, err)
			}
			return
		}
		if r != nil && r.Status == "pending" {
			defer func() {
				if ctx.Err() != nil {
					finishStatus, finishReason = "stopped", "复测已停止或服务已关闭"
				}
				s.finishRetest(r.ID, finishStatus, finishReason)
			}()
			if ctx.Err() != nil {
				return
			}
			started, err := s.m.pg.StartFindingRetest(ctx, r.ID)
			if err != nil {
				finishReason = err.Error()
				return
			}
			if !started {
				return
			}
		}
	}
	if ctx.Err() != nil {
		return
	}
	// precedence: the conversation agent's own binding → this conversation's pin → global.
	ca := s.resolveChatAgent(c)
	if ca == nil {
		finishReason = s.chatUnavailableReason()
		return
	}
	pg := s.m.pg
	maxTurns := s.agentMaxTurns(c.AgentKey)
	maxDuration := time.Duration(s.agentRunSeconds(c.AgentKey)) * time.Second
	// Triage runs until the task is actually finished, not until a clock expires.
	//
	// Measured on this install: 7 turns ended at 40.3-40.5 minutes — the 2400s
	// budget plus wrap-up — and the triage role finished 97 turns normally against
	// 35 that were cut short. A triage turn that is still mapping material at 40
	// minutes has not failed; it is doing the job.
	//
	// Only triage. Every other role keeps its budget: a solver grinding a wrong
	// hypothesis is exactly what the wall clock is there to stop, and the same
	// install shows solvers ending at 40 minutes far more often than they should.
	//
	// Removing the budget would leave nothing that ends a wedged run, so Chat
	// substitutes a progress watchdog for the unbounded case (agent/unproductive.go):
	// the run may take as long as it keeps completing tool calls, and is cancelled
	// after 20 minutes with none.
	if c.AgentKey == "triage" {
		maxTurns, maxDuration = 0, 0
	}
	webSearch := false
	if a, err := pg.GetAgentByKey(c.AgentKey); err == nil && a != nil {
		webSearch = a.WebSearch
	}
	sessionID := s.convBusyKey(c.ID) // "conv-<id>" transcript session
	emit := func(rec db.Activity) {
		if _, err := pg.AppendConvActivity(c.ID, rec); err != nil {
			log.Printf("[conv %d] append activity failed: %v", c.ID, err)
		}
	}
	// On a manual stop ctx is cancelled; Chat already emits a clean "已手动停止"
	// step, so skip the raw-error entry — only surface genuine failures.
	ca = ca.WithExtraTools(s.conversationTools(c))
	chat := func(message string) (harness.TerminalReason, error) {
		_, reason, err := ca.Chat(ctx, c.AgentKey, sessionID, message, maxTurns, maxDuration, webSearch, emit)
		if err != nil && ctx.Err() == nil {
			_, _ = pg.AppendConvActivity(c.ID, db.Activity{Worker: c.AgentKey, Kind: "text", IsError: true,
				Summary: "（出错：" + err.Error() + "）", Detail: err.Error()})
		}
		return reason, err
	}
	if c.AgentKey == "triage" {
		err := runTriageUntilVerified(ctx, msg, func() bool {
			return s.verifiedFlagInTree(c.ID) != ""
		}, chat, func(attempt int, err error) {
			message := fmt.Sprintf("Triage 执行中断，将在同一会话中退避后重试（第 %d 次）：%v", attempt, err)
			_, _ = pg.AppendConvActivity(c.ID, db.Activity{Worker: c.AgentKey, Kind: "text", Summary: message, Detail: message})
		})
		if err != nil {
			finishReason = err.Error()
		} else {
			finishStatus, finishReason = "completed", ""
		}
	} else if _, err := chat(msg); err != nil {
		finishReason = err.Error()
	} else {
		finishStatus, finishReason = "completed", ""
	}
	_ = pg.TouchConversation(c.ID)
}

const (
	ctfTriageInterruptRetries = 2
	ctfTriageRetryBackoff     = 3 * time.Second
)

func runTriageUntilVerified(ctx context.Context, initialMessage string, verified func() bool, chat func(string) (harness.TerminalReason, error), onRetry func(int, error)) error {
	message := initialMessage
	interruptRetries := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if verified() {
			return nil
		}
		reason, err := chat(message)
		if err != nil {
			if ctx.Err() != nil || (reason != harness.ReasonAbortedTools && reason != harness.ReasonAbortedStreaming) || interruptRetries >= ctfTriageInterruptRetries {
				return err
			}
			interruptRetries++
			if onRetry != nil {
				onRetry(interruptRetries, err)
			}
			timer := time.NewTimer(ctfTriageRetryBackoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		if verified() {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		message = "继续处理这道题：先检查委派树中子会话的最新状态、证据和候选结果；未 verified=true 前不能结束。选择一个尚未验证且最有信息增益的下一步，继续分析、调整或补充委派，并用 verify_flag 校验真实候选。避免重复已失败的路线。"
	}
}

// triggerBehavior is an agent's cached P3 trigger post-processing策略 (see the
// agents table trigger_* columns). Read once per fire in StartTriggeredRun so the
// pump never touches the DB while holding queueMu.
type triggerBehavior struct {
	runMode     string // serial | parallel
	mergeMode   string // by_task | all | none (serial 用;parallel 忽略,每条各自一个会话)
	maxParallel int    // parallel 用的每 agent 并发上限;<=0=不限
}

// readTriggerBehavior loads an agent's策略, falling back to safe defaults
// (serial / all / 5) on any error or unknown enum value.
func (s *Server) readTriggerBehavior(agentKey string) triggerBehavior {
	b := triggerBehavior{runMode: "serial", mergeMode: "all", maxParallel: 5}
	if s.m.pg == nil {
		return b
	}
	a, err := s.m.pg.GetAgentByKey(agentKey)
	if err != nil || a == nil {
		return b
	}
	if a.TriggerRunMode == "parallel" {
		b.runMode = "parallel"
	}
	switch a.TriggerMergeMode {
	case "by_task", "all", "none":
		b.mergeMode = a.TriggerMergeMode
	}
	b.maxParallel = a.TriggerMaxParallel
	return b
}

// StartTriggeredRun enqueues a P3 trigger fire for agentKey and pumps the queue. The
// agent's策略 decides concurrency + merge: serial → run one at a time (optionally
// merging by task / all / none); parallel → run each fire in its own concurrent
// conversation up to trigger_max_parallel. Distinct agents always run concurrently.
func (s *Server) StartTriggeredRun(agentKey, title, message string, taskID int64, mergeable bool, taskDesc, taskGoal string) {
	if s.m.pg == nil || s.chatAgentRef() == nil {
		return
	}
	cfg := s.readTriggerBehavior(agentKey) // DB read BEFORE the lock (never under queueMu)
	s.queueMu.Lock()
	s.triggerCfg[agentKey] = cfg
	s.triggerQ[agentKey] = append(s.triggerQ[agentKey], triggeredRun{agentKey: agentKey, title: title, message: message, taskID: taskID, taskDesc: taskDesc, taskGoal: taskGoal, mergeable: mergeable})
	s.pumpLocked(agentKey)
	s.queueMu.Unlock()
}

// pumpLocked launches queued fires for one agent up to its concurrency limit, then
// returns. Serial → limit 1; parallel → limit = maxParallel (<=0 → unlimited). Each
// launched run re-pumps on completion (runAndPump) to fill the freed slot. Caller
// holds queueMu.
func (s *Server) pumpLocked(agentKey string) {
	if s.ctx.Err() != nil {
		return
	}
	cfg := s.triggerCfg[agentKey]
	limit := 1
	if cfg.runMode == "parallel" {
		if cfg.maxParallel <= 0 {
			limit = math.MaxInt
		} else {
			limit = cfg.maxParallel
		}
	}
	for s.triggerActive[agentKey] < limit && len(s.triggerQ[agentKey]) > 0 {
		item := s.nextTriggerRun(agentKey, cfg)
		s.triggerActive[agentKey]++
		go s.runAndPump(agentKey, item)
	}
}

// runAndPump runs one fire to completion, then decrements the active counter and
// re-pumps to fill the freed slot (cleaning up the agent's maps when fully idle).
func (s *Server) runAndPump(agentKey string, item triggeredRun) {
	s.runTriggeredRun(item)
	s.queueMu.Lock()
	s.triggerActive[agentKey]--
	if s.triggerActive[agentKey] <= 0 && len(s.triggerQ[agentKey]) == 0 {
		delete(s.triggerActive, agentKey)
		delete(s.triggerQ, agentKey)
		delete(s.triggerCfg, agentKey)
	} else {
		s.pumpLocked(agentKey)
	}
	s.queueMu.Unlock()
}

// nextTriggerRun pops the next run from the agent's queue per the merge mode:
//
//	parallel / none → one head item, no merge
//	by_task         → head + all queued same-task mergeable fires merged into one
//	all             → the ENTIRE queue merged into one run (regardless of task/type)
//
// Caller holds queueMu.
func (s *Server) nextTriggerRun(agentKey string, cfg triggerBehavior) triggeredRun {
	q := s.triggerQ[agentKey]
	if q[0].conversationID > 0 || cfg.runMode == "parallel" || cfg.mergeMode == "none" {
		s.triggerQ[agentKey] = q[1:]
		return q[0]
	}
	hasManual := false
	for _, item := range q {
		if item.conversationID > 0 {
			hasManual = true
		}
	}
	if cfg.mergeMode == "all" && !hasManual {
		s.triggerQ[agentKey] = q[:0:0]
		return mergeAllRuns(q)
	}
	// by_task: head + same-task mergeable fires.
	head := q[0]
	if !head.mergeable || head.taskID == 0 {
		s.triggerQ[agentKey] = q[1:]
		return head
	}
	group := []triggeredRun{head}
	rest := q[:0:0] // keep non-matching items in order
	for _, it := range q[1:] {
		if it.conversationID == 0 && it.mergeable && it.taskID == head.taskID {
			group = append(group, it)
		} else {
			rest = append(rest, it)
		}
	}
	s.triggerQ[agentKey] = rest
	return mergeTriggeredRuns(group)
}

// taskContextHeader renders a task's description/goal once. Same-task fires share
// this block, so the scheduler no longer repeats it per event (a long task goal
// times N fires was the dominant bloat). Returns "" for interval/none triggers
// (taskID==0, no task context). desc/goal are truncated to keep even a single copy
// bounded.
func taskContextHeader(taskID int64, desc, goal string) string {
	if desc == "" && goal == "" {
		// No task context to show (interval/none fire, or a merged run that already
		// embedded its per-task headers and cleared these fields).
		return ""
	}
	if goal != "" {
		return fmt.Sprintf("【任务 #%d %s（目标：%s）】", taskID, trunc(desc, 200), trunc(goal, 500))
	}
	return fmt.Sprintf("【任务 #%d %s】", taskID, trunc(desc, 200))
}

// finalTriggerMessage renders the message actually sent to the agent for a single
// (non-merged) fire: the task-context header (written once) followed by the event
// body. Merged runs embed their per-task headers inline and clear taskDesc/taskGoal,
// so this returns their message unchanged.
func finalTriggerMessage(item triggeredRun) string {
	if h := taskContextHeader(item.taskID, item.taskDesc, item.taskGoal); h != "" {
		return h + "\n" + item.message
	}
	return item.message
}

// mergeTriggeredRuns folds several same-task event fires into one run: the shared
// task-context header written ONCE, then each fire's event body, so the agent handles
// the task's burst in a single conversation without repeating the (possibly long)
// task description/goal per event.
func mergeTriggeredRuns(items []triggeredRun) triggeredRun {
	if len(items) == 1 {
		return items[0]
	}
	first := items[0]
	var b strings.Builder
	fmt.Fprintf(&b, "【本会话合并了任务 #%d 的 %d 条触发事件，请一并处理】\n", first.taskID, len(items))
	if h := taskContextHeader(first.taskID, first.taskDesc, first.taskGoal); h != "" {
		fmt.Fprintf(&b, "%s\n", h) // same task → task context appears once
	}
	for i, it := range items {
		fmt.Fprintf(&b, "\n── 触发 %d ──\n%s\n", i+1, it.message)
	}
	return triggeredRun{
		agentKey:  first.agentKey,
		title:     fmt.Sprintf("合并触发 · task#%d · %d 条", first.taskID, len(items)),
		message:   b.String(),
		taskID:    first.taskID,
		mergeable: true,
		// taskDesc/taskGoal left empty: header already embedded above.
	}
}

// mergeAllRuns folds the ENTIRE queued burst into one run (merge_mode='all'),
// regardless of type. Events are grouped by task (tasks in first-appearance order,
// events in their original order within a task), so each task's context header — and
// its possibly long description/goal — is written exactly ONCE even when fires from
// different tasks interleave in the queue. Cross-task chronology is not preserved
// (event bodies carry no timestamps, so per-task grouping reads better for the agent).
func mergeAllRuns(items []triggeredRun) triggeredRun {
	if len(items) == 1 {
		return items[0]
	}
	first := items[0]
	order := []int64{}
	groups := map[int64][]triggeredRun{}
	for _, it := range items {
		if _, seen := groups[it.taskID]; !seen {
			order = append(order, it.taskID)
		}
		groups[it.taskID] = append(groups[it.taskID], it)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "【本会话合并了队列中的 %d 条触发事件（共 %d 个任务），请一并处理】\n", len(items), len(order))
	seq := 0
	for _, tid := range order {
		g := groups[tid]
		if h := taskContextHeader(tid, g[0].taskDesc, g[0].taskGoal); h != "" {
			fmt.Fprintf(&b, "\n%s\n", h) // same task → context appears once, even if interleaved
		}
		for _, it := range g {
			seq++
			fmt.Fprintf(&b, "\n── 触发 %d（task#%d）──\n%s\n", seq, tid, it.message)
		}
	}
	return triggeredRun{
		agentKey:  first.agentKey,
		title:     fmt.Sprintf("合并触发 · 全部 · %d 条", len(items)),
		message:   b.String(),
		taskID:    first.taskID,
		mergeable: true,
		// taskDesc/taskGoal left empty: per-task headers already embedded above.
	}
}

// runTriggeredRun creates the conversation for one queued fire, records the human
// turn, and runs it synchronously (blocks until the run ends). recover keeps a
// panic from killing the drain loop and wedging the agent's queue.
func (s *Server) runTriggeredRun(item triggeredRun) {
	defer func() {
		if r := recover(); r != nil {
			if item.conversationID > 0 {
				_, _ = s.m.pg.Exec(`UPDATE finding_case_review_runs SET state='failed',error=$2 WHERE conversation_id=$1`, item.conversationID, fmt.Sprint(r))
			}
			log.Printf("[trigger] run for %s panicked: %v", item.agentKey, r)
		}
	}()
	pg := s.m.pg
	var c *db.Conversation
	var err error
	if item.conversationID > 0 {
		c, err = pg.GetConversation(item.conversationID)
		_, _ = pg.Exec(`UPDATE finding_case_review_runs SET state='running' WHERE conversation_id=$1`, item.conversationID)
	} else {
		c, err = pg.CreateConversation(item.agentKey, firstLine(item.title, 60), nil)
	}
	if err != nil || c == nil {
		if item.conversationID > 0 {
			_, _ = pg.Exec(`UPDATE finding_case_review_runs SET state='failed',error='整理会话不可用' WHERE conversation_id=$1`, item.conversationID)
		}
		log.Printf("[trigger] create conversation for %s failed: %v", item.agentKey, err)
		return
	}
	msg := finalTriggerMessage(item) // prepend the task-context header for single (non-merged) fires
	if _, err := pg.AppendConvActivity(c.ID, db.Activity{Worker: item.agentKey, Kind: "user", Summary: firstLine(msg, 200), Detail: msg}); err != nil {
		log.Printf("[trigger] append msg failed: %v", err)
	}
	busyKey := s.convBusyKey(c.ID)
	s.chatMu.Lock()
	s.chatBusy[busyKey] = true
	s.chatMu.Unlock()
	s.runConversationSync(c, msg, busyKey)
}

// firstLine returns a single-line, length-capped preview (shared with summaries).
func firstLine(s string, max int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if len([]rune(s)) > max {
		s = string([]rune(s)[:max]) + "…"
	}
	return s
}
