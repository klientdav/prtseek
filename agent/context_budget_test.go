package agent

import (
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

// The compactor only sees messages, so the window handed to it must be reduced by
// the system prompt + tool schemas. Without this the run overruns the real limit.
func TestEffectiveWindowSubtractsStaticOverhead(t *testing.T) {
	got := effectiveWindowForCompaction(128000, 30000)
	if got != 98000 {
		t.Errorf("effective window = %d, want 98000", got)
	}
	// Floored so norma's own reserves stay sane.
	if got := effectiveWindowForCompaction(64000, 60000); got != 16000 {
		t.Errorf("effective window = %d, want floor 16000", got)
	}
	// No overhead → unchanged.
	if got := effectiveWindowForCompaction(200000, 0); got != 200000 {
		t.Errorf("effective window = %d, want 200000", got)
	}
}

// Tool schemas are a large, invisible per-request cost; the estimator must produce
// a non-trivial number for a realistic tool set and scale with tool count.
func TestEstimateToolSchemaTokensScales(t *testing.T) {
	small := EstimateToolSchemaTokens(actool.DefaultTools())
	if small <= 0 {
		t.Fatalf("default tool set estimate = %d, want > 0", small)
	}
	big := append(actool.DefaultTools(), actool.DefaultTools()...)
	if EstimateToolSchemaTokens(big) < small*2 {
		t.Errorf("doubling the tools should at least double the cost: %d vs %d", small, EstimateToolSchemaTokens(big))
	}
	// A long description must dominate a short one.
	unknown := EstimateToolSchemaTokens(nil)
	if unknown != 0 {
		t.Errorf("empty tool list = %d, want 0", unknown)
	}
}

func TestEstimateTextTokensCJKAware(t *testing.T) {
	// Chinese text is ~1 token per 1-2 runes; a byte-based estimate would
	// triple-count it because of UTF-8.
	cjk := strings.Repeat("上", 100)
	ascii := strings.Repeat("a", 100)
	ct := estimateTextTokens(cjk)
	at := estimateTextTokens(ascii)
	if ct == 0 || at == 0 {
		t.Fatal("estimates must be non-zero")
	}
	// 100 CJK runes should not cost 3x 100 ASCII chars.
	if ct > at*2 {
		t.Errorf("CJK estimate %d is more than double ASCII %d (byte-based overcounting)", ct, at)
	}
}

func TestEstimateMessagesSplitsToolResults(t *testing.T) {
	msgs := []llm.Message{
		llm.UserText(strings.Repeat("u", 400)),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock(strings.Repeat("a", 400))}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultText("t1", strings.Repeat("r", 4000), false),
		}},
	}
	cats := EstimateMessagesTokens(msgs)
	if cats.ToolResults <= 0 {
		t.Error("tool results must be counted separately — that is the unbounded part")
	}
	if cats.ToolResults <= cats.UserText {
		t.Error("a 4000-char tool result should outweigh a 400-char user message")
	}
	if cats.Messages != cats.ToolResults+cats.AssistantText+cats.UserText {
		t.Error("Messages must equal the sum of its parts")
	}
}

func TestSplitSkillsMemory(t *testing.T) {
	sys := "你是 CTF Solver。\n\n## 历史任务经验（跨任务沉淀）\n- 一条经验\n\n其余正文"
	skills, memory := splitSkillsMemory(sys)
	if memory <= 0 {
		t.Error("the lessons block must be attributed to memory")
	}
	if skills != 0 {
		t.Errorf("no skills listing present, got %d", skills)
	}
	// Attribution must not exceed the whole prompt.
	total := estimateTextTokens(sys)
	if skills+memory > total {
		t.Errorf("skills+memory (%d) exceeds the whole system prompt (%d)", skills+memory, total)
	}
}

func TestBuildContextCategoriesConsistent(t *testing.T) {
	tools := actool.DefaultTools()
	msgs := []llm.Message{llm.UserText(strings.Repeat("x", 2000))}
	cats := BuildContextCategories("你是助手。\n\n## 历史任务经验\n- 经验", tools, msgs)
	if cats.ToolSchemas <= 0 {
		t.Error("tool schemas must be non-zero for a real tool set")
	}
	if cats.Memory <= 0 {
		t.Error("memory must be non-zero when a lessons block is present")
	}
	if cats.SystemPrompt < 0 {
		t.Error("system prompt must never go negative after attribution")
	}
	if cats.Total() <= cats.Messages {
		t.Error("total must include the static overhead, not just messages")
	}
}

func TestTopToolSchemasOrdered(t *testing.T) {
	costs := TopToolSchemas(actool.DefaultTools(), 5)
	if len(costs) == 0 {
		t.Fatal("expected per-tool costs")
	}
	if len(costs) > 5 {
		t.Errorf("limit not honoured: %d", len(costs))
	}
	for i := 1; i < len(costs); i++ {
		if costs[i-1].Tokens < costs[i].Tokens {
			t.Errorf("not sorted descending at %d: %v", i, costs)
		}
	}
}
