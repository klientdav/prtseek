package agent

// Context budgeting (架构层).
//
// The failure this addresses: norma's compactor estimates the context from
// MESSAGES ONLY — `compaction.count()` calls EstimateTokens(llm.MessagesForAPI(msgs))
// and never sees the system prompt or the tool schemas, both of which are sent on
// every single request. With ten built-in tools plus skills plus a couple of MCP
// servers, that invisible overhead is tens of thousands of tokens. The compactor
// therefore believed the window was far emptier than it was, and the run blew
// through the real limit instead of compacting in time. That is why a challenge
// could fill the context "all at once".
//
// Two things happen here:
//  1. Static overhead (system prompt + tool schemas) is measured, and the window
//     handed to the compactor is reduced by it. The compactor then fires at the
//     right absolute point — the fix, without forking the SDK.
//  2. The same measurement feeds the context panel, so the operator sees the
//     same breakdown Claude Code shows: messages / system prompt / tools /
//     skills / memory / free space.

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

// bytesPerToken is the same rough ratio norma's estimator uses (~4 chars/token
// for mixed English/JSON). Chinese text is denser per character, so this
// UNDER-estimates CJK-heavy prompts; the floor is deliberate — under-counting
// makes the compactor fire later, and we would rather correct it with the
// measured numbers below than with a fudge factor.
const bytesPerToken = 4

// estimateTextTokens approximates the token footprint of a string.
func estimateTextTokens(s string) int {
	if s == "" {
		return 0
	}
	// Count runes, not bytes: one CJK rune is ~1 token while costing 3 UTF-8
	// bytes, and system prompts here are largely Chinese.
	runes := 0
	for range s {
		runes++
	}
	return runes / 2 // ~2 runes/token blended across CJK and ASCII
}

// EstimateToolSchemaTokens approximates the tokens a tool list costs on every
// request. Tool schemas are JSON (ASCII-heavy), so the byte ratio applies.
func EstimateToolSchemaTokens(tools []actool.CoreTool) int {
	total := 0
	for _, t := range tools {
		total += len(t.Name())
		total += len(t.Description())
		if p := t.Prompt(); p != "" {
			total += len(p)
		}
		if schema := t.InputSchema(); schema != nil {
			if b, err := json.Marshal(schema); err == nil {
				total += len(b)
			}
		}
		total += 24 // per-tool JSON envelope (name/description/schema keys)
	}
	return total / bytesPerToken
}

// ContextCategories is the per-category breakdown shown in the context panel.
// Every field is an estimate in tokens; the UI renders them in this order.
type ContextCategories struct {
	SystemPrompt int `json:"system_prompt"`
	ToolSchemas  int `json:"tool_schemas"`
	Skills       int `json:"skills"`
	Memory       int `json:"memory"`
	Messages     int `json:"messages"`
	// ToolResults is the portion of Messages that is tool output — the part that
	// grows without bound and the part that delegation/truncation targets.
	ToolResults int `json:"tool_results"`
	// AssistantText / UserText split the rest of Messages.
	AssistantText int `json:"assistant_text"`
	UserText      int `json:"user_text"`
}

// Total is the estimated occupancy of everything except free space.
func (c ContextCategories) Total() int {
	return c.SystemPrompt + c.ToolSchemas + c.Skills + c.Memory + c.Messages
}

// splitSkillsMemory separates the injected skills listing and the lessons/memory
// block out of the system prompt text, so the panel can show them as their own
// rows instead of lumping them into "system prompt". Both are appended by
// deferredSystem/chatSystem in recognizable sections.
func splitSkillsMemory(systemText string) (skills, memory int) {
	// The lessons block starts with this heading (server/lessons.go).
	const lessonsHeading = "## 历史任务经验"
	if i := strings.Index(systemText, lessonsHeading); i >= 0 {
		memory = estimateTextTokens(systemText[i:])
	}
	// Skills arrive through the Skill meta-tool's Prompt(), which the schema
	// estimator already counted; here we only catch a prose listing if a role
	// embeds one.
	const skillsMark = "可用技能"
	if i := strings.Index(systemText, skillsMark); i >= 0 {
		end := len(systemText)
		if j := strings.Index(systemText[i:], "\n\n"); j > 0 {
			end = i + j
		}
		skills = estimateTextTokens(systemText[i:end])
	}
	return skills, memory
}

// EstimateMessagesTokens approximates the conversation history footprint and
// splits it by content type, mirroring the categories an operator cares about.
func EstimateMessagesTokens(msgs []llm.Message) ContextCategories {
	var out ContextCategories
	for _, m := range msgs {
		for _, b := range m.Content {
			switch b.Type {
			case llm.BlockText:
				if m.Role == llm.RoleUser {
					out.UserText += estimateTextTokens(b.Text)
				} else {
					out.AssistantText += estimateTextTokens(b.Text)
				}
			case llm.BlockThinking:
				// Thinking blocks are dropped by MessagesForAPI in most adapters;
				// count them under assistant text so the number is never zero-sum.
				out.AssistantText += estimateTextTokens(b.Thinking)
			case llm.BlockToolUse:
				out.AssistantText += estimateTextTokens(b.Name) + estimateTextTokens(string(b.Input))
			case llm.BlockToolResult:
				for _, cb := range b.Content {
					if cb.Type == llm.BlockText {
						out.ToolResults += estimateTextTokens(cb.Text)
					}
				}
			}
		}
	}
	out.Messages = out.ToolResults + out.AssistantText + out.UserText
	return out
}

// BuildContextCategories assembles the full breakdown for the panel.
func BuildContextCategories(systemText string, tools []actool.CoreTool, msgs []llm.Message) ContextCategories {
	out := EstimateMessagesTokens(msgs)
	out.ToolSchemas = EstimateToolSchemaTokens(tools)
	out.Skills, out.Memory = splitSkillsMemory(systemText)
	systemOnly := estimateTextTokens(systemText) - out.Skills - out.Memory
	if systemOnly < 0 {
		systemOnly = 0
	}
	out.SystemPrompt = systemOnly
	return out
}

// StaticOverheadTokens is what every request carries before a single message:
// the system prompt plus the tool schemas. The compactor cannot see either, so
// the window we hand it must be reduced by this amount.
func StaticOverheadTokens(systemText string, tools []actool.CoreTool) int {
	return estimateTextTokens(systemText) + EstimateToolSchemaTokens(tools)
}

// effectiveWindowForCompaction subtracts the static overhead from the model's
// window and floors the result so the threshold math stays positive.
//
// The floor matters: compaction's own reserves (summary budget + buffer) are
// computed from whatever window it is given, so handing it a very small number
// would make it fire on every turn. 16k is the smallest window where norma's
// reserves (8000 output + 13000 buffer) still leave a sane trigger.
func effectiveWindowForCompaction(modelWindow, staticOverhead int) int {
	const minEffective = 16000
	w := modelWindow - staticOverhead
	if w < minEffective {
		w = minEffective
	}
	return w
}

// TopToolSchemas returns the N most expensive tools by schema size, largest
// first, for the panel's "what is eating my context" detail.
func TopToolSchemas(tools []actool.CoreTool, n int) []ToolSchemaCost {
	costs := make([]ToolSchemaCost, 0, len(tools))
	for _, t := range tools {
		c := ToolSchemaCost{Name: t.Name()}
		c.Tokens = EstimateToolSchemaTokens([]actool.CoreTool{t})
		if c.Tokens > 0 {
			costs = append(costs, c)
		}
	}
	sort.Slice(costs, func(i, j int) bool {
		if costs[i].Tokens != costs[j].Tokens {
			return costs[i].Tokens > costs[j].Tokens
		}
		return costs[i].Name < costs[j].Name
	})
	if n > 0 && len(costs) > n {
		costs = costs[:n]
	}
	return costs
}

// ToolSchemaCost is one tool's per-request schema cost.
type ToolSchemaCost struct {
	Name   string `json:"name"`
	Tokens int    `json:"tokens"`
}

// toolOutputCap is the per-tool-output character cap fed to the model.
//
// The SDK default is 30000 chars (~7.5k tokens). On a 128k window a single
// verbose Bash call then costs 6% of the context, and an exploratory chain of
// them is what makes a challenge "fill the context all at once". Every agent
// here sets ToolOutputDir, so the overflow is preserved on disk and the model
// gets a path pointer — capping the head is cheap, not lossy.
//
// CTF runs get the tighter cap: their tool output is the dominant context
// consumer (strings, hexdump, trial-run logs, decompiler dumps), and the model
// can always grep the file. Other agents keep a middle value.
func toolOutputCap(ctf bool) int {
	if ctf {
		return 10000 // ~2.5k tokens
	}
	return 20000 // ~5k tokens
}
