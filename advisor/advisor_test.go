package advisor

import (
	"context"
	"errors"
	"iter"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// stubProvider records the request and returns a scripted reply.
type stubProvider struct {
	reply string
	err   error
	req   llm.CompletionRequest
	calls int
}

func (s *stubProvider) Complete(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	s.calls++
	s.req = req
	if s.err != nil {
		return llm.Message{}, "", llm.Usage{}, s.err
	}
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock(s.reply)}}, "stop", llm.Usage{}, nil
}

func (s *stubProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(func(llm.StreamEvent, error) bool) {}
}

func withResolver(t *testing.T, cfg Config, ok bool) {
	t.Helper()
	old := Resolver
	Resolver = func(context.Context) (Config, bool) { return cfg, ok }
	t.Cleanup(func() { Resolver = old })
}

// The dossier must carry the four things an advisor needs to give a real answer,
// and must keep the earlier (already-failed) attempts so it does not re-suggest them.
func TestBriefRendersDossier(t *testing.T) {
	out := renderBrief(Brief{
		Role:      "solver",
		Objective: "从 heapdump 里恢复 flag{...}",
		Attempted: []string{"strings heap.bin | grep flag → 无命中", "jhat 过滤 String → OOM"},
		Evidence:  []string{"heap.bin 是 HPROF，size=1.2GB，JDK 11"},
		DeadEnds:  []string{"全量 strings 扫描（已证伪：无 flag 形状字符串）"},
		StuckOn:   "同一命令重复 6 次，输出指纹一致",
	})
	for _, want := range []string{
		"从 heapdump 里恢复",
		"jhat 过滤 String → OOM", // newest first
		"HPROF",
		"全量 strings 扫描",
		"同一命令重复 6 次",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("brief missing %q:\n%s", want, out)
		}
	}
	// Newest attempt must come before the older one.
	if strings.Index(out, "jhat") > strings.Index(out, "strings heap.bin") {
		t.Error("attempts should render newest-first")
	}
}

func TestBriefIsBounded(t *testing.T) {
	var acts []string
	for i := 0; i < 200; i++ {
		acts = append(acts, strings.Repeat("很长的动作描述", 40))
	}
	out := renderBrief(Brief{Role: "solver", Objective: "x", Attempted: acts})
	if len([]rune(out)) > maxBriefChars+200 {
		t.Errorf("brief not bounded: %d runes", len([]rune(out)))
	}
	if !strings.Contains(out, "已截断") {
		t.Error("truncation must be visible to the advisor")
	}
}

// A healthy consult returns the model's text and is marked non-fallback.
func TestConsultReturnsAdvice(t *testing.T) {
	stub := &stubProvider{reply: "1. 判断：题型判错了\n2. 下一步：先 file 一下"}
	withResolver(t, Config{Provider: stub, Model: "strong-model", Label: "强模型"}, true)
	adv := Consult(context.Background(), Brief{Role: "solver", Objective: "解 X"})
	if adv.Fallback {
		t.Error("a successful consult must not be marked fallback")
	}
	if !strings.Contains(adv.Text, "题型判错了") {
		t.Errorf("text = %q", adv.Text)
	}
	// The note names the operator's label, not the raw model id — the run should
	// see "which configured model judged this", not an internal id.
	if adv.Model != "强模型" {
		t.Errorf("model = %q, want the configured label", adv.Model)
	}
	// It must ask for a decision, not an essay: bounded output and no tools.
	if stub.req.MaxTokens <= 0 || stub.req.MaxTokens > 4096 {
		t.Errorf("MaxTokens = %d, want a bounded budget", stub.req.MaxTokens)
	}
	if len(stub.req.Tools) != 0 {
		t.Error("an advisor consult must never carry tools")
	}
}

// No advisor configured → the stuck run still gets actionable text, marked so.
func TestConsultWithoutAdvisorFallsBack(t *testing.T) {
	withResolver(t, Config{}, false)
	adv := Consult(context.Background(), Brief{Role: "solver", Objective: "解 X", StuckOn: "重复 6 次"})
	if !adv.Fallback {
		t.Error("no advisor must be marked fallback")
	}
	if !strings.Contains(adv.Text, "换模态") {
		t.Errorf("fallback should name concrete escape routes: %q", adv.Text)
	}
	if !strings.Contains(adv.Text, "未配置判断模型") {
		t.Error("fallback should say the feature is unset so the operator can fix it")
	}
}

// A failing consult must never propagate an error: the run is blocked on this.
func TestConsultErrorIsNonFatal(t *testing.T) {
	stub := &stubProvider{err: errors.New("gateway timeout")}
	withResolver(t, Config{Provider: stub, Label: "m"}, true)
	adv := Consult(context.Background(), Brief{Role: "solver", Objective: "解 X"})
	if !adv.Fallback {
		t.Error("a failed consult must fall back")
	}
	if !strings.Contains(adv.Text, "换模态") {
		t.Error("fallback text must still be actionable")
	}
}

// The consult budget must stop a stuck run from spending the strong model
// repeatedly on the same session.
func TestConsultBudgetPerSession(t *testing.T) {
	old := sessions
	sessions = map[string]*state{}
	t.Cleanup(func() { sessions = old })

	if !Allow("s1") {
		t.Fatal("first consult must be allowed")
	}
	Record("s1", Advice{Text: "a"})
	// Immediately again: refused (cooldown).
	if Allow("s1") {
		t.Error("a second consult inside the cooldown must be refused")
	}
	// A different session is unaffected.
	if !Allow("s2") {
		t.Error("other sessions must have their own budget")
	}
}

// The injected note must make clear the advice outranks the run's own plan,
// otherwise the model treats it as noise and repeats the dead end.
func TestNoteFramesAdviceAsDirective(t *testing.T) {
	note := Note(Advice{Text: "先做 file 再做 binwalk", Model: "强模型"}, "同一命令重复 6 次")
	for _, want := range []string{"判断模型介入", "同一命令重复 6 次", "强模型", "先做 file 再做 binwalk", "优先于你原先的计划"} {
		if !strings.Contains(note, want) {
			t.Errorf("note missing %q:\n%s", want, note)
		}
	}
}

// A FAILED consult must not spend the session's budget.
//
// Measured: the configured judgement model returned "No available channel for
// model gpt-6-luna" on its first call. That failure consumed the session's
// allowance, so all 5 later stall triggers fell back to the generic redirect —
// with nothing indicating the strong model had never answered once.
func TestFailedConsultDoesNotSpendBudget(t *testing.T) {
	oldSessions := sessions
	sessions = map[string]*state{}
	t.Cleanup(func() { sessions = oldSessions })

	// A failure is recorded but must not consume allowance.
	Record("s-fail", Advice{Fallback: true, Text: "generic fallback"})
	// Immediately after, a success is still possible: the cooldown is the only gate
	// and it is measured from the last attempt, so advance past it.
	mu.Lock()
	if st := sessions["s-fail"]; st != nil {
		st.lastAt = time.Now().Add(-2 * cooldown)
	}
	mu.Unlock()
	if !Allow("s-fail") {
		t.Fatal("a failed consult must not exhaust the session budget")
	}
	// A SUCCESS does spend it.
	Record("s-fail", Advice{Text: "real advice"})
	mu.Lock()
	st := sessions["s-fail"]
	used := st.used
	st.lastAt = time.Now().Add(-2 * cooldown)
	mu.Unlock()
	if used != 1 {
		t.Errorf("successful consult should spend one unit, got %d", used)
	}
}

// The allowance replenishes after the window, so a long campaign can be advised
// more than twice.
func TestBudgetReplenishesAfterWindow(t *testing.T) {
	oldSessions := sessions
	sessions = map[string]*state{}
	t.Cleanup(func() { sessions = oldSessions })

	for i := 0; i < budgetPerSession; i++ {
		Record("s-long", Advice{Text: "advice"})
	}
	mu.Lock()
	st := sessions["s-long"]
	// Exhausted right now.
	mu.Unlock()
	if Allow("s-long") {
		t.Fatal("budget should be exhausted inside the window")
	}
	mu.Lock()
	sessions["s-long"].windowAt = time.Now().Add(-2 * budgetWindow)
	sessions["s-long"].lastAt = time.Now().Add(-2 * cooldown)
	sessions["s-long"].used = budgetPerSession
	mu.Unlock()
	if !Allow("s-long") {
		t.Fatal("the allowance must replenish after the window — a run stuck at hour two deserves advice too")
	}
	_ = st
}
