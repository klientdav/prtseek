package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/advisor"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/guard"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
)

// ChatAgent is the generic, task-independent conversational runner behind the chat
// page. It generalizes MainAgent.Chat: any agent (built-in OR a custom one, by
// key) can be chatted with, multi-turn history resumed from the transcript. It is
// a PURE ASSISTANT — base tools are the SDK DefaultTools (Bash/Read/Write/Edit/
// LS/Glob/Grep) plus whatever skills/MCP the key is made visible; NO pentest
// graph/task context is injected (that stays exclusive to MainAgent).
type ChatAgent struct {
	prov           llm.Provider
	model          string
	workDir        string
	tx             *transcript.Store
	window         int
	proxyAddr      string
	proxyCACert    string
	webSearch      WebSearchOpts
	guard          *guard.Guard // optional; nil disables intercept hooks for chat
	nonStreamingFn func() bool  // resolver: use non-streaming (Complete) path? (nil = streaming)
	noaEnabledFn   func() bool  // resolver: use experimental noa compaction? (nil = off)
	maxTokensFn    func() int   // resolver: per-reply output cap (nil/0 = send no cap)
	extraToolsFn   func(context.Context, string) []actool.CoreTool
	// toolBudgetFn supplies the eager tool-schema token budget for CTF runs
	// (0 = no deferral). Read per run so the setting takes effect without a rebuild.
	toolBudgetFn func() int
	// lessonsFn, when set, supplies prior-task lessons for the triage system
	// prompt (安全底座④). Empty string renders nothing extra.
	lessonsFn func(agentKey string) string
	// lessons freezes the rendered block PER CONVERSATION. Shared by pointer so a
	// WithExtraTools copy keeps using the same freezer — see lessonFreezer.
	lessons *lessonFreezer
}

// lessonFreezer memoizes the rendered lessons block per conversation.
//
// WHY THIS EXISTS. The block was re-queried on every send and spliced into the
// MIDDLE of the system prompt. Any parallel task calling save_lesson therefore
// changed it, and since prompt caches match a byte PREFIX, every running
// triage/command/solver session lost its ENTIRE cached prefix on its next
// request — not just the lessons section. Measured 2026-11-15: requests whose
// input had grown (pure append, no rewrite) still came back with a cached count
// equal to the static header alone.
//
// WHY THE GRANULARITY IS THE CONVERSATION, NOT THE AGENT. A ChatAgent is not
// per-conversation: server.chatAgent is built once at startup and serves every
// conversation ("one ChatAgent serves many agent keys"), and each turn even runs
// on a fresh WithExtraTools copy. Memoizing on the instance would therefore have
// frozen the block at process start (lessons never refresh) while ALSO being
// discarded every turn by the copy. Keying on sessionID gives the intended
// semantics: stable for the life of a conversation, and the next conversation
// sees lessons saved since.
//
// Sharing a *lessonFreezer across copies is also what keeps this safe: copies
// share both the map and the mutex. Memoizing on a mutex-guarded struct field
// would have been two locks over one map.
type lessonFreezer struct {
	mu   sync.Mutex
	memo map[string]string
}

// lessonFreezerMaxEntries bounds the memo. Entries are never removed explicitly —
// a conversation simply stops being asked about once it ends — so without a cap a
// long-lived process would accumulate one ~1KB block per (conversation, role)
// forever. A few hundred conversations per day over weeks is thousands of entries.
//
// On overflow the whole memo is dropped rather than evicting one key. That is the
// cheap correct choice here: every survivor would be re-rendered on its next turn
// anyway, a re-render costs one SQLite read, and wholesale eviction cannot leak a
// stale block. It also avoids needing LRU bookkeeping on the hot path.
const lessonFreezerMaxEntries = 512

// lessonBlock returns the block for (session, agentKey), rendering it on first
// use and reusing it thereafter. A nil freezer renders fresh every time.
func (f *lessonFreezer) block(sessionID, agentKey string, render func() string) string {
	if f == nil {
		return render()
	}
	key := sessionID + "/" + agentKey
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.memo[key]; ok {
		return v
	}
	v := render()
	if f.memo == nil || len(f.memo) >= lessonFreezerMaxEntries {
		// Dropping everything is a one-line policy that cannot go stale; see the
		// constant's comment for why it beats evicting a single entry.
		f.memo = make(map[string]string, lessonFreezerMaxEntries)
	}
	f.memo[key] = v
	return v
}

func (c *ChatAgent) WithExtraTools(fn func(context.Context, string) []actool.CoreTool) *ChatAgent {
	copy := *c // the only shared state is *lessonFreezer, a pointer — no lock is copied
	copy.extraToolsFn = fn
	// Defensive only. NewChatAgent always installs a freezer, so this branch is
	// unreachable from production code; it exists so a zero-value ChatAgent (tests,
	// future constructors) cannot nil-deref on the lessons path. Note it gives the
	// COPY a private freezer and does not touch the original — a nil original means
	// each copy freezes independently, which degrades to "re-query every turn"
	// rather than breaking. Writing back to c would need its own lock for no gain.
	if copy.lessons == nil {
		copy.lessons = &lessonFreezer{}
	}
	return &copy
}

// SetLessonsFn wires the prior-lessons supplier for the triage system prompt
// (安全底座④). nil = no injection (lessons still reachable via list_lessons).
func (c *ChatAgent) SetLessonsFn(fn func(agentKey string) string) { c.lessonsFn = fn }

// SetToolBudget wires the eager tool-schema token budget for CTF runs.
// nil or a resolver returning 0 disables deferral (all schemas sent).
func (c *ChatAgent) SetToolBudget(fn func() int) { c.toolBudgetFn = fn }

func (c *ChatAgent) toolBudget() int {
	if c.toolBudgetFn == nil {
		return 0
	}
	return c.toolBudgetFn()
}

// lessonsBlock resolves the injected lessons text for one agent key: only the
// default CTF triage/command/solver roles get it, and only when wired.
//
// sessionID scopes the freeze — see lessonFreezer for why it is the conversation
// and not the agent instance.
func (c *ChatAgent) lessonsBlock(sessionID, agentKey string) string {
	fn := c.lessonsFn
	if fn == nil {
		return ""
	}
	switch agentKey {
	case "triage", "command", "solver":
	default:
		return ""
	}
	return c.lessons.block(sessionID, agentKey, func() string { return fn(agentKey) })
}

func NewChatAgent(prov llm.Provider, model, workDir string, tx *transcript.Store, window int) *ChatAgent {
	return &ChatAgent{prov: prov, model: model, workDir: workDir, tx: tx, window: window, lessons: &lessonFreezer{}}
}

// SetNonStreaming wires a resolver deciding whether chat runs use the
// non-streaming model path (true = non-streaming). nil/unset = streaming.
func (c *ChatAgent) SetNonStreaming(fn func() bool) { c.nonStreamingFn = fn }

func (c *ChatAgent) nonStreaming() bool { return c.nonStreamingFn != nil && c.nonStreamingFn() }

// SetNoaEnabled wires a resolver deciding whether chat runs use the experimental
// noa context-compression mechanism. nil/unset = off (built-in compaction). Read
// per run so the settings toggle takes effect without rebuilding the agent.
func (c *ChatAgent) SetNoaEnabled(fn func() bool) { c.noaEnabledFn = fn }

// SetMaxTokens wires a resolver for the per-reply output cap. nil/unset or 0 =
// send no cap and let the endpoint decide. Read per run, like nonStreaming.
func (c *ChatAgent) SetMaxTokens(fn func() int) { c.maxTokensFn = fn }

func (c *ChatAgent) maxTokens() int {
	if c.maxTokensFn == nil {
		return 0
	}
	return c.maxTokensFn()
}

// SetProxy points the chat agent's WebFetch/Bash at the recording proxy plus the
// CA cert it trusts (empty addr = direct). Kept for parity with the other agents.
func (c *ChatAgent) SetProxy(addr, caCert string) { c.proxyAddr, c.proxyCACert = addr, caCert }

// SetWebSearch selects the web_search backend for the chat agent (off by default).
func (c *ChatAgent) SetWebSearch(o WebSearchOpts) { c.webSearch = o }

// SetGuard attaches a guard (with user-configured intercept rules) to this chat
// agent. Must be called before Chat; safe to call multiple times.
func (c *ChatAgent) SetGuard(g *guard.Guard) { c.guard = g }

// chatWorkDirSpec returns a working-directory notice appended to every chat
// agent's system prompt. Mirrors artifactSpec but without pentest-specific
// wording ("payload", "抓响应体") that would be odd in a general assistant.
func chatWorkDirSpec(workDir string) string {
	return "\n\n**文件输出规约**：需要写文件时，一律写到工作目录 " + workDir + "（这是默认 CWD，相对路径即落在这里，也可用该绝对路径）——不要写 /tmp 或其他绝对路径。" +
		"\n**路径一律加双引号**：文件名常带空格和括号（浏览器下载的附件尤其如此）。写进 Bash/PowerShell 命令时，整条路径必须用双引号包住——不加引号时 PowerShell 把括号当子表达式、Bash 在空格处断开，命令会失败在文件名上而不是题目上。引擎会兜底补引号，但你自己写对能省一轮。"
}

// chatSystem renders the DB-managed prompt body for agentKey. Custom agents have
// no per-key in-code default, so DefaultAssistantPrompt is the render fallback.
// lessonsBlock, when non-empty, carries prior-task lessons injected into triage
// (安全底座④); the host builds it from the challenge type once known — before
// that, triage calls list_lessons itself.
//
// The ordering below is a cache decision, not a wording one. Prefix caching is
// byte-prefix matching: the reusable region of a cache entry ends at the first
// byte where two requests differ, so content placed BEFORE the role-specific
// body survives a role switch and content placed after it does not.
// CTFEvidencePriority and sharedEvidenceSpec are identical text for every CTF
// role, so they go first — they become a common prefix shared by triage,
// command, solver and writeup instead of being stranded behind ~7 characters of
// "你是 CTF ". The rest of the order (role body → role method → dir spec) keeps
// each role's own text contiguous, which is what makes consecutive turns within
// one role stay fully cacheable.
func chatSystem(agentKey, dataDir, workDir string, lessonsBlock ...string) string {
	var prompt string
	if ctfRoleMethod(agentKey) != "" {
		prompt = CTFEvidencePriority + "\n\n" + sharedEvidenceSpec(agentKey) + "\n\n"
	}
	prompt += renderSystem(agentKey, DefaultAssistantPrompt, chatVars{DataDir: dataDir, Now: nowStr()})
	if agentKey == "triage" {
		prompt += "\n\n协作约定：材料足够时应调用 delegate_agent 将结构化材料清单交给 command；缺少题面时按附件反推，不能只用文字声称已经分工。" +
			"\n混合题（Web+Pwn、Reverse+Crypto、Misc+渗透链）判定题型时**同时列出全部子题型与各自入口**（如『Web找转发接口 + 内网C++解码服务』），不要只报主题型——command 依赖这个清单拆接力段。" +
			"\n派发给 command 时给**你实测到的客观事实**（文件清单、大小、魔数、返回值），不要给你的判断。判断会让 command 变成给你的猜测背书。"
	}
	if agentKey == "command" {
		prompt += "\n\n协作约定：delegate_agents 派发跨题型接力段时，前段 Solver 的产物（协议格式、算法常量、泄漏地址、可达服务清单、chain_state.json）必须以路径+关键值写进后段任务书，禁止后段从零重推；长链题读工作目录 chain_state.json 从断点续派。"
	}
	if m := ctfRoleMethod(agentKey); m != "" {
		prompt += "\n\n" + m
	}
	for _, extra := range lessonsBlock {
		prompt += extra
	}
	return prompt + chatWorkDirSpec(workDir)
}

func chatTodos(ctf bool) *actool.TodoStore {
	if ctf {
		return nil
	}
	return actool.NewTodoStore()
}

// CTFSessionTools returns the per-conversation CTF tools for one agent key.
//
// These MUST be appended AFTER AugmentTools, not into its base list.
// AugmentTools runs ToolResolve, which drops any tool that has a row in the
// tools table but is not bound to the current agent. analyze_media,
// hypothesis_ledger and verify_flag DO have seed rows (bound to "worker", the
// pentest executor), so putting them in the base list meant the four CTF roles
// were handed a silently stripped tool list — the prompts told the model to call
// analyze_media and the tool was not there, which is why it fell back to OCR.
// Appending after the filter puts them under code control only.
//
// Exported so the delegation path and tests build the same list.
func CTFSessionTools(agentKey string) []actool.CoreTool {
	if ctfRoleMethod(agentKey) == "" {
		return nil // only the four CTF roles carry these
	}
	var out []actool.CoreTool
	// 跨任务经验库（安全底座④）：triage 起手查、writeup 收尾存；其余角色亦可查。
	if lessonsEnabled() {
		out = append(out, tNewToolSetLessons()...)
	}
	// verify_flag：flag 候选显式校验，防「看到 flag 形状的字符串就当拿到 flag」。
	if ctfRoleMethod(agentKey) != "" {
		out = append(out, tNewFlagVerifier())
	}
	// analyze_media：图片/视频交给视觉模型读。这是模态缺口的唯一正解，且
	// guard 的模态守门会拦掉「没用过视觉模型就上 OCR」的调用，所以它必须在。
	if visionEnabled() {
		out = append(out, tNewAnalyzeMedia())
	}
	// hypothesis_ledger：机械式止损，连续零增量达阈值强制换路径。
	out = append(out, tNewHypothesisLedger())
	// share_evidence / read_shared_evidence：整棵树共享客观观察，但各自下结论。
	out = append(out, tNewShareEvidence(), tNewReadSharedEvidence())
	// write_clue：把「发现了什么」追加到任务线索区，供人阅读。与 share_evidence
	// 分工不同——后者只收可复查的客观观察给 agent 用，前者是给人看的解题记录。
	if clueEnabled() {
		out = append(out, tNewWriteClue())
	}
	// session_note：跨上下文压缩的便签。线索区是给人的叙事，这个是给 agent 自己的
	// 短时记忆——压缩会把历史重写掉，写进便签的事实不会。
	out = append(out, tNewSessionNote())
	// inspect_binary：一次调用回答「这是什么文件」。Reverse/Pwn/Forensics/Misc 的
	// 第一步都是识别未知附件，而它返回的是压缩摘要而不是四份原始 dump。
	out = append(out, tNewInspectBinary())
	// challenge_fingerprint：在 inspect_binary 之后回答「往哪走」。它把格式/熵/
	// 数字画像映射成先验假设与最便宜的判别实验；neuron_shuffle 那种「926 个唯一值
	// 摆在眼前却去穷举置换」的错路，靠它拦在第一分钟。
	out = append(out, tNewChallengeFingerprint())
	// run_python：写脚本 + 执行 + 回结果，一次调用代替三次往返。CTF 里 crypto/
	// reverse/misc 大量是「写个 solve.py 跑一下」。
	out = append(out, tNewRunPython())
	// kali_exec：本机是 Windows 且 WSL/docker 不可用；ELF 运行和 Linux 工具链
	// 全部走 Kali VM。作为常驻工具而不是提示词指引——conv-833/843 两次失败
	// 的根因就是执行环境缺位，指引只能省轮次，工具才真正打开那条路。
	out = append(out, tNewKaliExec())
	// decode_layers：把常见编码一次试遍，别一个个写脚本试。
	out = append(out, tNewDecodeLayers())
	// extract_archive：解包并列结构，替代 unzip -l + unzip + find 三轮。
	out = append(out, tNewExtractArchive())
	// http_probe：Web 题开局扫一遍，替代十几个手写 curl。
	out = append(out, tNewHTTPProbe())
	// consult_advisor：主动求助判断模型。自动触发只在机械停滞时发生，而「需要
	// 判断 / 两个假设冲突 / 下一步不明确」是模型自己知道、引擎看不出来的情况。
	// 与自动触发共享同一份预算与冷却，所以它不能用来刷调用。
	if advisor.Enabled() {
		out = append(out, NewConsultAdvisorTool())
	}
	return out
}

// sharedEvidenceSpec is appended to every CTF role so each agent knows the board
// exists and what belongs on it. This is prose only — the enforcement lives in
// the share_evidence handler, which rejects verdict-shaped claims.
func sharedEvidenceSpec(agentKey string) string {
	if ctfRoleMethod(agentKey) == "" || !evidenceEnabled() {
		return ""
	}
	return "\n\n**共享信息板（全树可见）**：开工先用 `read_shared_evidence` 看这条题目的其他 agent 已经核实了什么，别重推。" +
		"\n你亲自测到的客观事实（字节、哈希、版本号、偏移、返回体、画面描述）用 `share_evidence` 写回去，附复查方式（绝对路径/完整命令/具体值）。" +
		"\n**只写观察，不写结论**：\"p.bin 以 4F5E12A0 开头\" 是观察；\"这是 UE 题\" 是结论。写结论会让下游变成给你的猜测背书，" +
		"而写观察能让它独立推导——它的分歧对整棵树都是信息。工具会拒收无数据、无复查方式的内容。"
}

// chatVars carries the runtime variables a custom agent's prompt may reference.
// DataDir (server data root) + Now (server wall-clock, refreshed each turn) are the
// universal ones; any other {{.X}} fails to render and falls back to
// DefaultAssistantPrompt.
type chatVars struct{ DataDir, Now string }

// Chat runs ONE turn of a conversation with the agent identified by agentKey,
// resuming prior history keyed by sessionID. maxTurns is the per-turn agent step
// budget (0 = unlimited). maxDuration is the wall-clock run budget per turn
// (0 = unlimited); the timer resets each time Chat is called, so a new user
// message always starts a fresh countdown. webSearch gates network search for
// THIS agent (the global backend/key still come from the chat agent's config,
// but each agent decides on/off). emit receives each execution step (thinking /
// tool_use / tool_result / text / result), tagged with the agent key as the
// worker lane.
func (c *ChatAgent) Chat(ctx context.Context, agentKey, sessionID, message string, maxTurns int, maxDuration time.Duration, webSearch bool, emit func(db.Activity)) (string, harness.TerminalReason, error) {
	persistentGoal := agentKey == "personal" && PersonalPersistentGoal(message)
	if persistentGoal {
		// The user explicitly requested a persistent foreground goal. Keep the
		// existing cancellation and final-answer paths, but avoid settlement
		// solely because this run reached the usual step or time budget.
		maxTurns, maxDuration = 0, 0
	}
	// A run told to ignore its budget must also be able to STOP.
	//
	// MaxDuration is what ends a stuck run. Removing it without a replacement
	// leaves the SDK's own backstops as the only ceiling (maxLoopIterations and
	// whatever the provider does), which is not a budget an operator can reason
	// about. So the wall clock is replaced, not dropped: the run keeps going as
	// long as it keeps producing tool turns, and a watchdog cancels it after
	// unproductiveBudget of pure model time with no progress.
	unbounded := maxTurns == 0 && maxDuration == 0
	if unbounded || agentKey == "triage" {
		var stopWatch func()
		ctx, stopWatch = withUnproductiveWatchdog(ctx, unproductiveBudget)
		defer stopWatch()
	}
	// gate the global web-search opts by this agent's own flag.
	ws := c.webSearch
	if !webSearch {
		ws.Enabled = false
	}

	// Per-session working directory: <workDir>/sessions/<sessionID>/
	// Isolates file writes across conversations, mirroring how workers use i<intentID>/.
	sessionWorkDir := filepath.Join(c.workDir, "sessions", sessionID)
	_ = os.MkdirAll(sessionWorkDir, 0o755)
	ctx = intercept.WithReviewWorkingDirectory(ctx, sessionWorkDir)

	// Pure assistant: DefaultTools as the base; AugmentTools layers in the key's
	// visible skills/MCP and lets the DB tools table filter/override. DefaultTools
	// have no tools-table rows, so they always pass through.
	ctf := ctfRoleMethod(agentKey) != ""
	base := HostDefaultTools()
	if ctf {
		// Delegation, not SDK background tasks, owns CTF parallelism. Sleep and
		// TodoWrite add competing control paths without helping solve a challenge.
		base = defaultToolsExcept("Sleep")
	}
	ctx = WithRunInfo(ctx, RunInfo{SessionID: sessionID})
	// Run brief: what this run is trying to do, who it is, and which session key
	// its advisor consults are charged to. The judgement-model consult reads these
	// (agent/advisor_brief.go) so its dossier describes THIS run rather than a
	// generic "you are stuck".
	ctx = intercept.WithRunBrief(ctx, firstLine(message, 600), agentKey, sessionID)
	tools, def, cleanup := AugmentTools(ctx, agentKey, base)
	defer cleanup()
	// WebFetch 用自有实现（GBK 解码 / 浏览器 UA / 不走系统代理 / 可读错误）替换
	// SDK 版本；EnableWebFetch 置 false 以免注入两份同名工具。
	tools = append(tools, NewWebFetchTool())
	if ctf {
		for _, t := range CTFSessionTools(agentKey) {
			tools = append(tools, GuardTool(t))
		}
	}
	if c.extraToolsFn != nil {
		for _, t := range c.extraToolsFn(ctx, agentKey) {
			tools = append(tools, GuardTool(t))
		}
	}
	// 工具瘦身（架构层）：CTF 角色只保留真正需要的工具。
	//
	//  - 删掉与 Bash 重复的包装工具（LS/Glob/Grep）和用不上的 MultiEdit。实测 Grep
	//    一个 schema 就占 614 token（整个工具预算的 19%），而 `rg` 在 Bash 里一样能用。
	//  - 剩下的工具里，再按预算把不常用的挪进延迟表：schema 不发，只留名字。
	var dropped map[string]string
	if ctf {
		tools, dropped = dropCtfTools(tools)
		if names := ctfDeferredNames(agentKey, tools, c.toolBudget()); len(names) > 0 {
			def.Deferred = append(def.Deferred, names...)
			if def.Unlock != nil {
				def.Unlock.Add(names...)
			}
		}
	}

	system, boundary := deferredSystem(chatSystem(agentKey, c.workDir, sessionWorkDir, c.lessonsBlock(sessionID, agentKey))+droppedToolsNote(dropped)+responseLanguageBlock(ctx), def)
	// 静态开销（系统提示 + 工具 schema）每次请求都发送，但 norma 的压缩器只统计
	// messages，看不见这部分。不把它从窗口里扣掉，压缩器会以为窗口还很空，run 直接
	// 撞穿真实上限——这是「上下文一下子满了」的根因。
	staticOverhead := StaticOverheadTokens(strings.Join(system, "\n\n"), tools)
	compactionWindow := effectiveWindowForCompaction(c.window, staticOverhead)
	ctx = WithContextBudget(ctx, ContextBudget{
		ModelWindow:    c.window,
		StaticOverhead: staticOverhead,
		Effective:      compactionWindow,
		Categories:     BuildContextCategories(strings.Join(system, "\n\n"), tools, nil),
	})
	opts := agentcore.Options{
		Provider:               c.prov,
		SystemPrompt:           system,
		DynamicBoundary:        boundary,
		Tools:                  tools,
		DeferredTools:          def.Deferred,
		UnlockSet:              def.Unlock,
		PermissionMode:         permission.ModeBypass,
		DisableBackgroundTasks: agentKey == "personal" || ctf,
		EnableWebFetch:         false, // SDK 版已弃用：改用 agent.NewWebFetchTool()（见 webfetch.go）
		WebFetchProxy:          c.proxyAddr,
		WebFetchCACert:         c.proxyCACert,
		// 联网搜索(可选)。ddgs 无需 key；brave-free 需 BraveKey；tavily 需 TavilyKey。
		// WebSearchProxy 是独立出口代理(http/https/socks5)，与记录流量的 MITM 代理无关；空则直连。
		EnableWebSearch:       ws.Enabled,
		WebSearchBackend:      ws.Backend,
		BraveSearchAPIKey:     ws.BraveKey,
		TavilySearchAPIKey:    ws.TavilyKey,
		DeepSeekSearchBaseURL: ws.DeepSeekBaseURL,
		DeepSeekSearchAPIKey:  ws.DeepSeekAPIKey,
		DeepSeekSearchModel:   ws.DeepSeekModel,
		WebSearchProxy:        ws.Proxy,
		BashEnv:               proxyEnv(c.proxyAddr, c.proxyCACert), // Bash 子命令默认走代理+信任 CA
		WorkingDir:            sessionWorkDir,
		MaxTurns:              maxTurns,
		MaxDuration:           maxDuration,
		Compaction:            compactionConfig(compactionWindow),
		Todos:                 chatTodos(ctf),
		// large tool output spills to cmd-output/ under the session dir.
		// 上限按角色收紧：CTF 场景里最占上下文的就是工具输出（strings/hexdump/
		// 试运行日志），SDK 默认 30000 字符 ≈ 7.5k token，一次就吃掉 128k 窗口的 6%。
		// 收到 10000 字符（≈2.5k token），超出的仍然落盘、模型拿路径指针，需要时
		// 再 grep —— 这比让它们堆进上下文便宜得多。
		ToolOutputDir:      filepath.Join(sessionWorkDir, "cmd-output"),
		MaxToolOutputChars: toolOutputCap(ctf),
		// 命中预算(步数)→ SDK 跑收尾:输出一句总结。Prompt 与收尾轮数按本 agent key 后台可编辑
		// (自定义 agent 各自一份;留空/0 用通用默认:10 轮)。
		Settlement:   wrapupSettlement(agentKey, nil),
		NonStreaming: c.nonStreaming(), // 该 profile 选非流式时走 Provider.Complete
		MaxTokens:    c.maxTokens(),    // 0 = 不发上限,由服务端默认值决定
	}
	if persistentGoal {
		opts.SystemPrompt = append(opts.SystemPrompt, "本轮用户明确要求持续推进目标。不要因尝试过几个方向、写出阶段总结或保存检查点就结束；继续依据新证据探索。只有取得可验证结果、用户中止，或明确说明环境/授权/可行路线的实际阻塞时才给最终答复。")
	}
	if c.guard != nil {
		// Pin the difficulty clock at the START of this run. The gate measures
		// wall-clock time on one challenge; without this it would start counting
		// from the first tool call, which can be minutes into the run.
		c.guard.StartSession(sessionID)
		opts.Hooks = c.guard.Hooks()
	}
	if c.tx != nil { // persist raw human↔AI conversation; one accumulating file per thread
		opts.Transcript = c.tx
		opts.SessionID = sessionID
	}
	// 实验功能:开启后由 noa 接管上下文压缩(归档集中在 <workDir>/noa/<SessionID> 下,持久)。
	enableNoa(&opts, c.noaEnabledFn, c.workDir, "chat-"+sessionID, noaWarn("chat-"+sessionID))
	ctx = attachSideCapture(ctx, &opts)
	if agentKey == "triage" || agentKey == "command" || agentKey == "solver" || agentKey == "writeup" {
		ctx = WithResearchOptimization(ctx, true)
		ctx = withoutResearchGuide(ctx)
	}
	if err := AttachResearchRuntime(ctx, &opts, c.model, sessionWorkDir, message); err != nil {
		return "", "", err
	}
	personalSessionOptions(ctx, &opts)
	s := agentcore.NewSession(opts)
	defer s.Close()
	// reload prior conversation so the agent has context across turns (each Chat is
	// a fresh session). First turn: no file yet → Resume loads nothing and proceeds.
	if c.tx != nil {
		if err := resumeSession(s, sessionID); err != nil {
			return "", "", err
		}
	}
	// re-unlock skill-gated MCPs from prior Skill() calls in the reloaded history so
	// revealed tools stay callable across the fresh session.
	seedUnlockFromHistory(s.Messages(), def.UnlockSkill)
	// Wrap emit so completed tool results report progress to the watchdog. Wrapped
	// here, not at the caller, because every chat path (web, child delegation,
	// scheduler) goes through this one function.
	report := progressReporter(ctx, emit)
	text, reason, err := captureRunSession(ctx, s, message, func(r db.Activity) {
		if report != nil {
			r.Worker = agentKey
			report(r)
		}
	})
	return text, reason, err
}
