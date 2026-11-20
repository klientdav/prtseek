package guard

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/advisor"
	"github.com/Autumn-27/norma/transcript"
)

// With no judgement model configured, the stall gate must keep behaving exactly
// as before: block with its own message, no consult, no delay.
func TestAdvisorGateInertWithoutConfig(t *testing.T) {
	old := advisor.Resolver
	advisor.Resolver = nil
	t.Cleanup(func() { advisor.Resolver = old })

	g := newAdvisorGate()
	text, ok := g.consult(context.Background(), "Bash", "【停滞检测】原因：同一签名调用 6 次")
	if ok || text != "" {
		t.Fatal("no advisor configured → no advice")
	}
}

// A configured advisor's advice is appended to the stall message.
func TestAdvisorGateAppendsAdvice(t *testing.T) {
	old := advisor.Resolver
	advisor.Resolver = func(context.Context) (advisor.Config, bool) { return advisor.Config{Label: "强模型"}, true }
	t.Cleanup(func() { advisor.Resolver = old })
	g := newAdvisorGate()
	g.consultFn = func(context.Context, advisor.Brief) advisor.Advice {
		return advisor.Advice{Text: "改做内存镜像分析", Model: "强模型"}
	}
	ctx := transcript.WithSessionID(context.Background(), "conv-7")
	text, ok := g.consult(ctx, "Bash", "【停滞检测】原因：同一签名调用 6 次，结果指纹重复")
	if !ok {
		t.Fatal("advice should be returned")
	}
	if !strings.Contains(text, "改做内存镜像分析") {
		t.Errorf("advice missing: %s", text)
	}
	if !strings.Contains(text, "同一签名调用 6 次") {
		t.Errorf("note should restate the stall signature: %s", text)
	}
}

// The same stall must not be re-consulted immediately: the advice is already in
// the run's context, and re-asking spends the strong model on the same question.
// A DIFFERENT decision point, however, is never refused on a count.
func TestAdvisorGateRateLimits(t *testing.T) {
	old := advisor.Resolver
	advisor.Resolver = func(context.Context) (advisor.Config, bool) { return advisor.Config{Label: "m"}, true }
	t.Cleanup(func() { advisor.Resolver = old; advisor.ResetSessionsForTest() })
	advisor.ResetSessionsForTest()

	g := newAdvisorGate()
	var calls int
	g.consultFn = func(context.Context, advisor.Brief) advisor.Advice {
		calls++
		return advisor.Advice{Text: "策略"}
	}
	ctx := transcript.WithSessionID(context.Background(), "conv-8")
	if _, ok := g.consult(ctx, "Bash", "stall"); !ok {
		t.Fatal("first consult should fire")
	}
	if _, ok := g.consult(ctx, "Bash", "stall"); ok {
		t.Error("immediate re-consult must be refused")
	}
	if calls != 1 {
		t.Errorf("consult called %d times, want 1", calls)
	}
}

// No count cap: many consults in a row on different stalls all go through.
func TestAdvisorGateHasNoCallCap(t *testing.T) {
	old := advisor.Resolver
	advisor.Resolver = func(context.Context) (advisor.Config, bool) { return advisor.Config{Label: "m"}, true }
	t.Cleanup(func() { advisor.Resolver = old; advisor.ResetSessionsForTest() })
	advisor.ResetSessionsForTest()

	g := newAdvisorGate()
	var calls int
	g.consultFn = func(context.Context, advisor.Brief) advisor.Advice {
		calls++
		return advisor.Advice{Text: "策略"}
	}
	ctx := transcript.WithSessionID(context.Background(), "conv-cap")
	for i := 0; i < 12; i++ {
		// Distinct signatures: each is a different stuck action, so dedupe must
		// not swallow any of them.
		stall := "本次调用已被拦截。原因：`Bash` 第 " + itoa(i) + " 次结果指纹重复"
		if _, ok := g.consult(ctx, "Bash", stall); !ok {
			t.Fatalf("consult %d refused; there must be no count cap", i)
		}
	}
	if calls != 12 {
		t.Errorf("consult called %d times, want 12", calls)
	}
}

// Deferred CTF tools count as probing: ExecuteExtraTool wrapping inspect_binary
// must trigger, while reporting/control tools must not.
func TestAdvisorProbeUnwrapsDeferredTools(t *testing.T) {
	cases := []struct {
		tool  string
		input string
		want  bool
	}{
		{"Bash", `{"command":"ls"}`, true},
		{"inspect_binary", `{}`, true},
		{"kali_exec", `{}`, true},
		{"ExecuteExtraTool", `{"tool_name":"inspect_binary","params":{}}`, true},
		{"ExecuteExtraTool", `{"tool_name":"run_python","params":{}}`, true},
		{"ExecuteExtraTool", `{"tool_name":"check_children","params":{}}`, false},
		{"ExecuteExtraTool", `{"tool_name":"verify_flag","params":{}}`, false},
		{"share_evidence", `{}`, false},
		{"hypothesis_ledger", `{}`, false},
		{"delegate_agent", `{}`, false},
		{"consult_advisor", `{}`, false},
	}
	for _, c := range cases {
		if got := advisorProbe(c.tool, json.RawMessage(c.input)); got != c.want {
			t.Errorf("advisorProbe(%s, %s) = %v, want %v", c.tool, c.input, got, c.want)
		}
	}
}

// stallSignature must extract the concrete looping action, not a generic phrase:
// "you are stuck" produces generic advice, "this exact command, six times"
// produces a specific one.
func TestStallSignatureExtraction(t *testing.T) {
	msg := "【prtseek 引擎·停滞检测（架构级强制，非目标防御）】\n本次调用已被拦截。原因：`Bash` 这个动作（\"Bash: strings x.bin\"）已连续 6 次没有产生任何新证据（同一签名共调用 8 次，结果指纹重复）。\n\n继续重复不会改变结论。"
	sig := stallSignature(msg)
	if !strings.Contains(sig, "Bash") {
		t.Errorf("signature should name the tool: %q", sig)
	}
	if sig == "同一动作重复执行且无新增证据" {
		t.Errorf("should have extracted the real line, got the fallback")
	}
}

// Malformed/empty stall text must still yield something the advisor can use.
func TestStallSignatureFallback(t *testing.T) {
	if got := stallSignature(""); got == "" {
		t.Error("must never return empty")
	}
}
