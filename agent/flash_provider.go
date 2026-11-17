package agent

// DeepSeek-specific integrity belongs in the host, not a writable module cache.
// The generic SDK remains responsible for HTTP retries and wire serialization.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"iter"
	"log"
	"os"
	"strings"
	"sync"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

// FlashCapabilities distinguishes API limits from our local working-set choice.
// WorkingContextTokens is an engineering default, not the model's capacity.
type FlashCapabilities struct {
	WorkingContextTokens int      `json:"working_context_tokens"`
	MaxOutputTokens      int      `json:"max_output_tokens"`
	DefaultThinking      bool     `json:"default_thinking"`
	ReasoningEfforts     []string `json:"reasoning_efforts"`
	Source               string   `json:"source"`
}

// IsDeepSeekFlash deliberately recognizes documented aliases, not every model
// containing "deepseek". A vendor prefix is accepted for routed profiles.
//
// DATE-SUFFIXED BUILDS: vendors ship the same model under both a stable alias
// ("deepseek-v4.1-flash") and a pinned build ("deepseek-v4.1-flash-1017"). An
// exact-match table silently stops recognizing the stable alias the moment the
// operator picks it — which is exactly what happened: the effort picker showed
// "该模型尚未确认可调强度" for a model whose capabilities the table already knew.
// So the pinned-build suffix is stripped before matching.
func IsDeepSeekFlash(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	model = strings.TrimPrefix(model, "deepseek/")
	model = trimBuildDate(model)
	switch model {
	case "deepseek-flash", "deepseek-v4.1-flash", "deepseek-v4-flash":
		return true
	}
	return false
}

// trimBuildDate removes a trailing -YYYYMMDD pinned-build suffix, so
// "deepseek-v4.1-flash-1017" and "deepseek-v4.1-flash" classify identically.
func trimBuildDate(model string) string {
	i := strings.LastIndex(model, "-")
	if i < 0 {
		return model
	}
	suffix := model[i+1:]
	switch len(suffix) {
	case 4, 6, 8:
	default:
		return model
	}
	for _, r := range suffix {
		if r < '0' || r > '9' {
			return model
		}
	}
	return model[:i]
}

func FlashModelCapabilities(model string) (FlashCapabilities, bool) {
	if !IsDeepSeekFlash(model) {
		return FlashCapabilities{}, false
	}
	return FlashCapabilities{
		WorkingContextTokens: 128000,
		MaxOutputTokens:      393216,
		DefaultThinking:      true,
		ReasoningEfforts:     []string{"low", "high", "max"},
		Source:               "https://api-docs.deepseek.com/api/create-chat-completion",
	}, true
}

// FlashProtocolError is deterministic per *input*, which is why it must not be
// replayed blindly — but "deterministic" is not the same as "fatal to the run".
//
// Two very different situations share this type:
//
//   - HISTORY integrity (unanswered_tool / orphan_tool_result / duplicate_tool_id
//     / synthetic_reasoning): the request we are about to send is malformed. No
//     amount of retrying fixes it, and pretending it succeeded would corrupt the
//     conversation. These stay fatal.
//
//   - RESPONSE shape (invalid_arguments / truncated_tool / invalid_frame …): the
//     model produced a bad turn. Nothing was executed, nothing was committed, so
//     replaying the identical request is safe and usually succeeds — the model
//     samples differently. Observed in this build: a run died as `model_error`
//     after 20 minutes on `invalid_arguments`, even though the previous 10 turns
//     had all worked. That is exactly the case a replay fixes and a hard stop
//     throws away.
type FlashProtocolError struct {
	Code   string
	Detail string
}

func (e *FlashProtocolError) Error() string {
	return "DeepSeek 会话完整性错误 [" + e.Code + "]: " + e.Detail
}

// Recoverable reports whether replaying the same request may succeed. True for
// response-shape problems (the model misbehaved this once), false for request
// problems (our history is broken, so every replay fails identically).
func (e *FlashProtocolError) Recoverable() bool {
	switch e.Code {
	case "invalid_arguments", "truncated_tool", "incomplete_stream",
		"invalid_frame", "invalid_tool_frame", "invalid_tool_index",
		"invalid_tool_type", "changed_tool_id", "oversize_tool", "oversize_frame":
		return true
	}
	return false
}

func flashError(code, detail string) error { return &FlashProtocolError{Code: code, Detail: detail} }

type flashProvider struct {
	base llm.Provider
	cfg  Config
	mu   sync.Mutex
	// Recovery is only from an authentic response of THIS provider and session.
	// No fabricated placeholder is ever substituted for a missing reasoning turn.
	cache      map[string]string
	cacheOrder []string
	cacheBytes int
}

func newFlashProvider(base llm.Provider, cfg Config) *flashProvider {
	return &flashProvider{base: base, cfg: cfg, cache: make(map[string]string)}
}

func (p *flashProvider) thinking(req llm.CompletionRequest) bool {
	mode := p.cfg.ThinkingType
	if req.Thinking != "" {
		mode = req.Thinking
	}
	return mode != "disabled" // official Flash default is enabled
}

func flashReasoning(m llm.Message) string {
	var b strings.Builder
	for _, block := range m.Content {
		if block.Type == llm.BlockThinking {
			b.WriteString(block.Thinking)
		}
	}
	value := b.String()
	if strings.TrimSpace(value) == "" || strings.TrimSpace(value) == "(reasoning elided by context compaction)" {
		return "" // An old SDK placeholder is not authentic model reasoning.
	}
	return value
}

func flashIdentity(ctx context.Context, m llm.Message) string {
	sid := transcript.SessionIDFrom(ctx)
	if sid == "" {
		return "" // Never share an anonymous recovery bucket across conversations.
	}
	clean := llm.Message{Role: m.Role}
	for _, b := range m.Content {
		if b.Type != llm.BlockThinking {
			clean.Content = append(clean.Content, b)
		}
	}
	data, _ := json.Marshal(clean)
	hash := sha256.Sum256(data)
	return sid + ":" + hex.EncodeToString(hash[:])
}

func (p *flashProvider) remember(ctx context.Context, m llm.Message) {
	if len(m.ToolUses()) == 0 {
		return
	}
	key, reasoning := flashIdentity(ctx, m), flashReasoning(m)
	if key == "" || reasoning == "" || len(reasoning) > 2*1024*1024 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.cache[key]; exists {
		return
	}
	p.cache[key] = reasoning
	p.cacheOrder = append(p.cacheOrder, key)
	p.cacheBytes += len(reasoning)
	for len(p.cacheOrder) > 256 || p.cacheBytes > 16*1024*1024 {
		old := p.cacheOrder[0]
		p.cacheOrder = p.cacheOrder[1:]
		p.cacheBytes -= len(p.cache[old])
		delete(p.cache, old)
	}
}

// prepare keeps complete tool exchanges intact before Norma can silently drop
// half pairs. It clones the outer structures because history belongs to the host.
func (p *flashProvider) prepare(ctx context.Context, req llm.CompletionRequest) (llm.CompletionRequest, error) {
	if req.MaxTokens < 0 || req.MaxTokens > 393216 {
		return req, flashError("output_budget", "max_tokens 必须为 1..393216，或 0 使用模型默认值")
	}
	if p.thinking(req) {
		req.Temperature = nil // documented no-op in thinking mode; avoid false control
	}
	req.Messages = append([]llm.Message(nil), req.Messages...)
	pending := map[string]bool{}
	seen := map[string]bool{}
	for i, m := range req.Messages {
		if m.Role == llm.RoleAssistant {
			if len(pending) != 0 {
				return req, flashError("unanswered_tool", "历史工具调用缺少结果；请从完整检查点恢复，不要重复执行已有副作用")
			}
			uses := m.ToolUses()
			for _, block := range m.Content {
				if block.Type == llm.BlockThinking && strings.TrimSpace(block.Thinking) == "(reasoning elided by context compaction)" {
					return req, flashError("synthetic_reasoning", "历史含旧 SDK 生成的思考占位，不能作为原始模型思考回传")
				}
			}
			for _, call := range uses {
				if err := validateFlashTool(call); err != nil {
					return req, err
				}
				if seen[call.ID] {
					return req, flashError("duplicate_tool_id", "历史中有重复的工具调用 ID")
				}
				pending[call.ID], seen[call.ID] = true, true
			}
			// Reasoning recovery is only valid for the ASSISTANT TURN THIS REQUEST
			// ENDS WITH — i.e. the most recent turn, whose reply is the one being
			// continued. Re-injecting reasoning into an OLDER turn changes that turn
			// relative to the request that was sent last time, which breaks the
			// cached prefix at that index and at every index after it.
			//
			// That is not hypothetical: the cache is prefix-based, so one rewritten
			// turn in the middle of a long history costs the whole tail. Backfilling
			// an entire history (what this loop used to do) means every request
			// after the first recovery attempt shares almost nothing with its
			// predecessor.
			lastAssistant := lastAssistantIndex(req.Messages)
			if i == lastAssistant && len(uses) > 0 && len(req.Tools) > 0 && p.thinking(req) && flashReasoning(m) == "" {
				key := flashIdentity(ctx, m)
				p.mu.Lock()
				reasoning := p.cache[key]
				p.mu.Unlock()
				if reasoning == "" {
					// The official API may legitimately return zero reasoning text,
					// even in enabled/high mode. Missing text alone cannot prove loss.
					continue
				}
				blocks := make([]llm.ContentBlock, 0, len(m.Content)+1)
				blocks = append(blocks, llm.ContentBlock{Type: llm.BlockThinking, Thinking: reasoning})
				req.Messages[i].Content = append(blocks, m.Content...)
			}
			continue
		}
		for _, b := range m.Content {
			if b.Type == llm.BlockToolResult {
				if !pending[b.ToolUseID] {
					return req, flashError("orphan_tool_result", "工具结果没有对应的待完成调用，或被重复写入")
				}
				delete(pending, b.ToolUseID)
			}
		}
	}
	if len(pending) != 0 {
		return req, flashError("unanswered_tool", "请求中包含没有结果的工具调用；请先恢复原工具状态")
	}
	elideOldReasoning(req.Messages)
	truncateReasoning(req.Messages)
	return req, nil
}

// keepRecentReasoning is how many assistant turns keep their reasoning_content.
//
// ZERO, DELIBERATELY. This was 3, as a "compress thinking first" policy, and it
// made every run drastically slower. The reason is prefix caching:
//
// A sliding window like "keep the newest 3" moves ONE STEP ON EVERY TURN. Turn N
// drops the reasoning of turn N-3, so the message at that index changes, so the
// cached prefix breaks there — and everything after it is re-processed at full
// price. Measured on a synthetic 12-turn run: from turn 4 onward the request
// shared only 8-59% of its prefix with the previous one. On real runs the effect
// was exactly this shape — main sessions that never hit the elide path sat at
// 92-98% cache hits while solver sub-sessions, which run long enough to engage
// it, sat at 14-26% and burned 2-3M input tokens per run.
//
// The earlier measurement that motivated the elide (a 70,132-character thinking
// block inflating a prompt from 16k to 58k tokens) was real, but the trade was
// wrong: it optimised prompt SIZE while destroying prefix REUSE, and reuse is
// worth far more than the tokens it saves.
//
// The growth problem is handled where it belongs — compaction, which rewrites
// history once at a threshold instead of sliding every turn. A one-time rewrite
// costs one cache miss; a per-turn rewrite costs one every turn.
const keepRecentReasoning = 1000000

// debugReasoningElide gates the elide log line.
var debugReasoningElide = os.Getenv("PRTSEEK_DEBUG_ELIDE") != ""

// elideOldReasoning drops reasoning_content from all but the newest few assistant
// turns. Mutates req.Messages in place (the slice was already copied by prepare).
//
// It is currently a no-op for every realistic history length (see
// keepRecentReasoning). It is kept rather than deleted so the policy can be
// re-tuned from one constant, and so the reasoning about WHY the obvious
// implementation is wrong lives next to the code.
func elideOldReasoning(msgs []llm.Message) {
	if keepRecentReasoning <= 0 {
		return
	}
	// Find assistant turns that actually carry reasoning, newest last.
	var idx []int
	for i, m := range msgs {
		if m.Role != llm.RoleAssistant {
			continue
		}
		for _, b := range m.Content {
			if b.Type == llm.BlockThinking && strings.TrimSpace(b.Thinking) != "" {
				idx = append(idx, i)
				break
			}
		}
	}
	if len(idx) <= keepRecentReasoning {
		return
	}
	elided := len(idx) - keepRecentReasoning
	if debugReasoningElide {
		log.Printf("[reasoning-elide] dropping %d of %d reasoning turns (keep=%d)", elided, len(idx), keepRecentReasoning)
	}
	for _, i := range idx[:elided] {
		kept := make([]llm.ContentBlock, 0, len(msgs[i].Content))
		for _, b := range msgs[i].Content {
			if b.Type == llm.BlockThinking {
				// Drop the block entirely rather than blanking its text: the wire
				// serializer omits reasoning_content when no thinking block exists,
				// and an empty block would still emit the (empty) field.
				continue
			}
			kept = append(kept, b)
		}
		if len(kept) == 0 {
			// A thinking-only turn must not become a bare assistant message; keep a
			// text placeholder so role alternation and "content or tool_calls" hold.
			kept = []llm.ContentBlock{llm.TextBlock("…")}
		}
		msgs[i].Content = kept
	}
}

// lastAssistantIndex returns the index of the final assistant message, or -1.
// Only that turn may have its reasoning reconstructed: it is the reply the next
// request continues, so it is appended to (not rewritten within) the history.
func lastAssistantIndex(msgs []llm.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == llm.RoleAssistant {
			return i
		}
	}
	return -1
}

func validateFlashTool(b llm.ContentBlock) error {
	if b.ID == "" || b.Name == "" {
		return flashError("incomplete_tool", "工具调用缺少 ID 或名称")
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal(b.Input, &args); err != nil || args == nil {
		return flashError("invalid_arguments", "工具参数必须是完整 JSON 对象，拒绝替换为默认空参数")
	}
	return nil
}

func validateFlashResponse(msg llm.Message, stop string) error {
	uses := msg.ToolUses()
	if len(uses) == 0 {
		return nil
	}
	if stop != "tool_use" && stop != "end_turn" {
		return flashError("truncated_tool", "模型工具回复未完整结束（"+stop+"）；本次工具没有执行")
	}
	seen := map[string]bool{}
	for _, call := range uses {
		if err := validateFlashTool(call); err != nil {
			return err
		}
		if seen[call.ID] {
			return flashError("duplicate_tool_id", "同一回复包含重复工具调用 ID")
		}
		seen[call.ID] = true
	}
	return nil
}

func (p *flashProvider) validateResponse(req llm.CompletionRequest, msg llm.Message, stop string) error {
	if err := validateFlashResponse(msg, stop); err != nil {
		return err
	}
	for _, block := range msg.Content {
		if block.Type == llm.BlockThinking && strings.TrimSpace(block.Thinking) == "(reasoning elided by context compaction)" {
			return flashError("synthetic_reasoning", "工具回复包含思考占位文本；本次工具未执行")
		}
	}
	return nil
}

func (p *flashProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	req, err := p.prepare(ctx, req)
	if err != nil {
		return llm.Message{}, "", llm.Usage{}, err
	}
	msg, stop, usage, err := p.base.Complete(ctx, req)
	if err == nil {
		err = p.validateResponse(req, msg, stop)
	}
	if err != nil {
		return llm.Message{}, stop, usage, err
	}
	p.remember(ctx, msg)
	return msg, stop, usage, nil
}

func (p *flashProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		req, err := p.prepare(ctx, req)
		if err != nil {
			yield(llm.StreamEvent{}, err)
			return
		}
		acc := llm.NewAccumulator()
		// Buffer executable events until the entire response is valid. Reasoning
		// and text remain live, while a dropped stream cannot trigger a tool.
		var tools, terminal []llm.StreamEvent
		for ev, err := range p.base.Stream(ctx, req) {
			if err != nil {
				yield(llm.StreamEvent{}, err)
				return
			}
			acc.Add(ev)
			switch ev.Type {
			case llm.SEToolUseStart, llm.SEToolInputJSON:
				tools = append(tools, ev)
			case llm.SEMessageDelta, llm.SEMessageStop:
				terminal = append(terminal, ev)
			default:
				if !yield(ev, nil) {
					return
				}
			}
		}
		msg := acc.Message()
		if acc.StopReason == "" {
			yield(llm.StreamEvent{}, flashError("incomplete_stream", "SSE 缺少 finish_reason；未执行任何缓冲的工具调用"))
			return
		}
		if err := p.validateResponse(req, msg, acc.StopReason); err != nil {
			yield(llm.StreamEvent{}, err)
			return
		}
		p.remember(ctx, msg)
		for _, ev := range append(tools, terminal...) {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

var _ llm.Provider = (*flashProvider)(nil)
var _ error = (*FlashProtocolError)(nil)
