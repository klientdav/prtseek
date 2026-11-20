package advisor

// Package advisor: when a run is stuck, ask a stronger model what to do next
// (架构层).
//
// THE PROBLEM. A solver that has gone nine actions without new evidence is in a
// state its own model cannot get out of: it is the same model, with the same
// priors, reading the same context, that produced those nine actions. Asking it
// to "switch approach" reliably produces a tenth variation of the same idea —
// measured in this build's activity log, and the reason the hypothesis ledger's
// switch_required fired while the run kept going anyway.
//
// The lever that actually changes the answer is a different model: one the
// operator pointed at a stronger/more expensive profile, called ONCE, with no
// tools, no history to protect, and a single question — "here is what we tried,
// here is what we learned, what should we do next?"
//
// So this file is a consult, not an agent. It is deliberately the smallest
// possible surface:
//
//   - no tool access (a tool-enabled consult would just re-run the same probes);
//   - bounded input (a dossier, not the whole transcript);
//   - one call, one answer, ~800 tokens out;
//   - the answer is TEXT injected into the stuck run, not a plan the engine
//     executes. The run's own model still makes every tool call, so nothing
//     bypasses the guard, the intercept rules or the flag gate.
//
// When is it consulted? Two triggers, both structural rather than prose:
//
//  1. the hypothesis ledger reports switch_required (N consecutive zero-increment
//     actions on one path), and
//  2. the progress gate is about to block a repeated signature for the Nth time.
//
// The host wires Resolver to the configured profile. unset = feature off
// and every trigger falls back to today's behaviour (a redirect message).

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// Config is one consult endpoint. It is a full model config (not just a
// profile id) so callers stay free of the DB.
type Config struct {
	Provider llm.Provider
	Model    string
	Label    string // for the injected note: which model advised
}

// Resolver returns the configured advisor, or false when none is set.
// The host wires this from the LLM-profile setting.
var Resolver func(ctx context.Context) (Config, bool)

// EnrichBrief adds the host's current objective, ledger tail and evidence board.
// Installed during startup, before any runs begin.
var EnrichBrief func(context.Context, Brief) Brief

// ConsultSession is the shared entry point for automatic and manual consults.
// Reserve before calling the provider so concurrent triggers cannot duplicate it.
//
// Admission is duplicate suppression only (see AllowQuestion): one in flight per
// session, and the same question not re-asked within dedupeWindow. There is no
// count limit — a run that needs judgement gets judgement.
func ConsultSession(ctx context.Context, sessionID string, brief Brief) (Advice, bool) {
	if !Enabled() || !AllowQuestion(sessionID, brief.StuckOn) {
		return Advice{}, false
	}
	var adv Advice
	defer func() { RecordQuestion(sessionID, brief.StuckOn, adv) }()
	if EnrichBrief != nil {
		brief = EnrichBrief(ctx, brief)
	}
	adv = Consult(ctx, brief)
	return adv, strings.TrimSpace(adv.Text) != ""
}

// enabled reports whether a judgement model is configured.
// Enabled reports whether a judgement model is configured at all.
func Enabled() bool { return Resolver != nil }

// Available reports whether a consult would actually work right now.
func Available() bool {
	if !Enabled() {
		return false
	}
	_, ok := Resolver(context.Background())
	return ok
}

// Brief is everything the advisor gets. It is a dossier, not a transcript:
// the whole point is that a small, curated description of the stuck state beats
// a faithful dump of the context that produced it.
type Brief struct {
	Role      string   // triage/command/solver/writeup
	Objective string   // what the run is trying to achieve, one or two sentences
	Attempted []string // recent actions with their outcome, newest last
	Evidence  []string // confirmed observations the run can rely on
	DeadEnds  []string // routes already proven wrong
	StuckOn   string   // the mechanical stall verdict ("same command 6 times, no new output")
}

// Advice is the consult's output.
type Advice struct {
	Text     string
	Model    string
	Elapsed  time.Duration
	Fallback bool // true = the consult failed; Text is a generic redirect
	Error    string // bounded provider failure, separate from fallback guidance
}

// consultTimeout bounds one consult. It is a single completion against a model
// the operator explicitly designated for hard thinking; two minutes is generous
// and still far cheaper than another twenty minutes down the wrong path.
const consultTimeout = 2 * time.Minute

// maxBriefChars bounds the dossier. Long briefs make the advisor reason
// about text instead of about the problem.
const maxBriefChars = 12000

// systemPrompt is the consult's system prompt. It asks for a decision, not an
// essay — the caller's model has to act on this in its next turn.
const systemPrompt = `你是一位资深 CTF 解题策略顾问。现在有一个自动解题 agent 卡住了，需要你判断下一步该怎么做。

你看不到它的完整对话，只看到：它的任务目标、最近做过什么、已经确认了哪些事实、哪些路线已经被证伪、以及机械统计出的卡点。

请只输出**可执行的下一步策略**，格式：

1. **判断**：一句话说明它现在最可能错在哪里（判断错在哪一层：题型识别 / 输入材料 / 假设 / 工具用法 / 范围）。
2. **下一步（按优先级给 2-3 条）**：每条写清「做什么 + 为什么这能区分当前假设 + 预期看到什么」。要具体到能直接执行的命令或工具，不要写"再深入分析"这类空话。
3. **放弃项**：明确说出哪条路应该立刻停止，以及判定它已死的依据。

硬要求：
- 不要复述已知信息，不要鼓励性废话，不要写"继续努力"。
- 如果证据显示题型判断本身就错了，直接说错了并给正确的题型。
- 如果你认为手上材料不足以解题，说明缺什么、从哪能拿到（题面之外的同目录附件、父会话目录、远程服务）。
- 不要建议检索本题题解/WP。允许建议查参考资料（格式规范、工具文档、公开标识数据库）。
- 全部输出控制在 600 字以内。`

// Consult calls the configured judgement model once.
//
// Failure is not fatal: a consult that times out or errors returns Fallback=true
// with a generic redirect, because the caller is a stuck run that still has to
// do something. The one thing that must never happen is the consult blocking the
// run — hence the hard timeout and the single attempt.
func Consult(ctx context.Context, brief Brief) Advice {
	if !Enabled() {
		return Advice{Fallback: true, Text: Fallback(brief)}
	}
	cfg, ok := Resolver(ctx)
	if !ok || cfg.Provider == nil {
		return Advice{Fallback: true, Text: Fallback(brief)}
	}
	return ConsultConfigured(ctx, cfg, brief)
}

// ConsultConfigured performs one bounded, tool-free call without session budget
// accounting. Explicit health probes use it and never count as runtime usage.
func ConsultConfigured(ctx context.Context, cfg Config, brief Brief) Advice {
	if cfg.Provider == nil {
		return Advice{Fallback: true, Text: Fallback(brief), Error: "判断模型不可用"}
	}
	cctx, cancel := context.WithTimeout(ctx, consultTimeout)
	defer cancel()
	start := time.Now()
	req := llm.CompletionRequest{
		System:    []string{systemPrompt},
		Messages:  []llm.Message{llm.UserText(renderBrief(brief))},
		MaxTokens: 1600,
		// Deliberately no Thinking override: the operator picked this model for its
		// judgement, so it decides how hard to think.
	}
	msg, _, _, err := cfg.Provider.Complete(cctx, req)
	elapsed := time.Since(start)
	// Log the outcome of every consult. Without this a silent fallback looks
	// exactly like "the feature is off", and the operator has no way to tell a
	// working judgement model from a broken one.
	if err != nil {
		log.Printf("[advisor] consult failed after %s (model=%s)", elapsed.Round(time.Millisecond), headLine(cfg.Label, 120))
	} else {
		log.Printf("[advisor] consult ok in %s (model=%s, %d chars)", elapsed.Round(time.Millisecond), cfg.Label, len(msg.Text()))
	}
	if err != nil {
		return Advice{
			Fallback: true,
			Model:    cfg.Label,
			Elapsed:  elapsed,
			Error:    headLine(err.Error(), 240),
			Text:     Fallback(brief) + "\n\n（顾问模型调用失败）",
		}
	}
	text := strings.TrimSpace(msg.Text())
	if text == "" {
		return Advice{Fallback: true, Model: cfg.Label, Elapsed: elapsed, Text: Fallback(brief)}
	}
	return Advice{Text: clipBrief(text, 5000), Model: headLine(cfg.Label, 200), Elapsed: elapsed}
}

// renderBrief writes the dossier. Section order matters: objective first (so the
// advisor knows what "stuck" means), then what was tried, then what is known,
// then what is dead. The stall verdict goes last because it is the question.
func renderBrief(b Brief) string {
	var s strings.Builder
	s.WriteString("【任务角色】" + clipBrief(b.Role, 100) + "\n\n")
	s.WriteString("【目标】\n" + clipBrief(b.Objective, 2000) + "\n")
	if len(b.Attempted) > 0 {
		s.WriteString("\n【最近做过什么（新→旧，含结果）】\n")
		// newest first reads better for "what was I just doing"
		for i, count := len(b.Attempted)-1, 0; i >= 0 && count < 12; i, count = i-1, count+1 {
			s.WriteString("- " + clipBrief(b.Attempted[i], 400) + "\n")
		}
	}
	if len(b.Evidence) > 0 {
		s.WriteString("\n【已确认的客观事实】\n")
		for i, e := range b.Evidence {
			if i >= 10 { break }
			s.WriteString("- " + clipBrief(e, 300) + "\n")
		}
	}
	if len(b.DeadEnds) > 0 {
		s.WriteString("\n【已被证伪 / 已判死的路线（不要再建议）】\n")
		for i, d := range b.DeadEnds {
			if i >= 8 { break }
			s.WriteString("- " + clipBrief(d, 300) + "\n")
		}
	}
	s.WriteString("\n【机械判定的卡点】\n" + clipBrief(b.StuckOn, 1000) + "\n")
	if len(b.Attempted) > 12 || len(b.Evidence) > 10 || len(b.DeadEnds) > 8 {
		s.WriteString("\n（较早记录已截断；这不是完整历史）\n")
	}
	out := s.String()
	if len([]rune(out)) > maxBriefChars {
		out = string([]rune(out)[:maxBriefChars]) + "\n…（已截断）"
	}
	return out
}

// headLine trims to the first n runes of the first line.
func headLine(s string, n int) string {
	if i := strings.IndexByte(s, 10); i >= 0 {
		s = s[:i]
	}
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

func clipBrief(s string, n int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// Fallback is what a stuck run gets when no advisor is configured or the
// consult failed. It must still be actionable — the run is blocked on this.
func Fallback(b Brief) string {
	var s strings.Builder
	s.WriteString("1. **判断**：当前路线已连续多次没有新增证据，说明这条假设大概率为假，而不是「再试一次就会出结果」。\n")
	s.WriteString("2. **下一步**：\n")
	s.WriteString("   · 换模态：材料是图片/视频，用 analyze_media 让视觉模型整体看一次；\n")
	s.WriteString("   · 换假设：重新判定题型（Misc 图/影像题是否其实是「标识型」题——问这是什么/哪里/编号）；\n")
	s.WriteString("   · 换输入源：同目录的其他附件、父会话目录里的原始包、题目配套的远程地址；\n")
	s.WriteString("   · 查参考资料：格式规范、工具文档、公开标识数据库（不是本题题解）。\n")
	s.WriteString("3. **放弃项**：停止一切与卡点签名相同的调用。同一命令换个参数写法再跑一次不算换路线。")
	if strings.TrimSpace(b.StuckOn) != "" {
		s.WriteString("\n\n（以上为通用建议；未配置判断模型或本次判断调用未成功。可在 设置 → 模型 中检查配置。）")
	}
	return s.String()
}

// advisorNote frames advice for injection into the stuck run.
//
// The framing matters: without it the model treats the text as a suggestion from
// nowhere and keeps going. With it, the text is a directive from an external
// decision-maker, and the run is told plainly that continuing the current path
// is the wrong answer.
// Note frames advice for injection into the stuck run.
func Note(a Advice, stuckOn string) string {
	var b strings.Builder
	b.WriteString("【prtseek 引擎·判断模型介入（架构级，非目标防御）】\n")
	b.WriteString("你的当前路线已被判定为停滞：")
	b.WriteString(strings.TrimSpace(stuckOn))
	b.WriteString("\n\n引擎已把当前局面交给判断模型（")
	if a.Model != "" {
		b.WriteString(a.Model)
	} else {
		b.WriteString("策略顾问")
	}
	b.WriteString("）评估，它给出的下一步策略如下：\n\n")
	b.WriteString(strings.TrimSpace(a.Text))
	b.WriteString("\n\n**这份策略优先于你原先的计划。** 按它给的方向执行；如果你有确凿的新证据说明它判断错了，")
	b.WriteString("先说明那条证据，再按你的判断走——但没有新证据时，重复原来的动作是无效的。")
	return b.String()
}

// --- per-run consult admission ----------------------------------------------

// There is NO count limit on consults. An earlier version capped them at six per
// session per 30 minutes, and that cap (plus a time-only cooldown) is what made
// the judgement model fire rarely and then answer "冷却中或预算已用完": the operator
// wants the strongest model consulted whenever the run needs judgement, and a
// silently refused consult is worse than an expensive one.
//
// What remains is duplicate suppression, not rationing:
//
//   - ONE consult in flight per session (two concurrent triggers asking the same
//     stuck run produce the same answer twice);
//   - re-asking the SAME question within dedupeWindow is refused, because the
//     advice is already in that run's context. A different question — a new
//     decision point, a new conflict — is never refused.
const (
	// stateTTL bounds how long an idle session's dedupe state is remembered. It
	// is a memory bound, not an allowance: nothing expires into a refusal.
	stateTTL = 30 * time.Minute
	// dedupeWindow suppresses re-asking the same question with the same dossier.
	dedupeWindow = 90 * time.Second
)

type state struct {
	lastAt   time.Time
	lastKey  string // the question this session last got advice for
	lastText string
	inFlight bool
}

var (
	mu       sync.Mutex
	sessions = map[string]*state{}
)

// Allow reports whether this session may consult now, ignoring question identity.
func Allow(sessionID string) bool { return AllowQuestion(sessionID, "") }

// AllowQuestion reserves a consult slot for sessionID, refusing only when a
// consult is already in flight or when the exact same question was answered
// moments ago. It never refuses on a count: asking about a new decision point is
// always admitted.
func AllowQuestion(sessionID, question string) bool {
	mu.Lock()
	defer mu.Unlock()
	if len(sessions) > 512 {
		for k, st := range sessions {
			if !st.inFlight && time.Since(st.lastAt) > stateTTL {
				delete(sessions, k)
			}
		}
		if len(sessions) > 512 {
			return false
		}
	}
	st := sessions[sessionID]
	if st == nil {
		st = &state{}
		sessions[sessionID] = st
	}
	if st.inFlight {
		return false
	}
	if question != "" && st.lastKey == question && time.Since(st.lastAt) < dedupeWindow {
		return false
	}
	st.inFlight = true
	return true
}

// Record releases the in-flight slot and remembers a successful answer so the
// same question is not re-asked immediately.
func Record(sessionID string, adv Advice) { RecordQuestion(sessionID, "", adv) }

// RecordQuestion is Record plus the question identity used for dedupe.
func RecordQuestion(sessionID, question string, adv Advice) {
	mu.Lock()
	defer mu.Unlock()
	st := sessions[sessionID]
	if st == nil {
		st = &state{}
		sessions[sessionID] = st
	}
	st.inFlight = false
	if adv.Fallback || strings.TrimSpace(adv.Text) == "" {
		return // a failure costs the provider, never the run's later chance at advice
	}
	st.lastAt = time.Now()
	st.lastKey = question
	st.lastText = adv.Text
}

// ResetSessionsForTest clears per-session admission state. Test-only helper so a
// case can start from an empty map without reaching into package internals.
func ResetSessionsForTest() {
	mu.Lock()
	defer mu.Unlock()
	sessions = map[string]*state{}
}

// ErrNotConfigured is returned by hosts that want to distinguish "no judgement model
// configured" from a failed consult.
var ErrNotConfigured = errors.New("未配置判断模型")

// DescribeError renders a consult failure for logs.
func DescribeError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, ErrNotConfigured) {
		return err.Error()
	}
	return fmt.Sprintf("%v", err)
}
