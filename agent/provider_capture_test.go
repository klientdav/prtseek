package agent

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

// The transport is the only layer that still sees the wire bodies: norma builds
// the request body internally and decodes the SSE response before the recorder
// gets it. This checks the round trip preserves both directions untouched.
func TestDeepSeekWirePrefixStableAcrossToolTurns(t *testing.T) {
	var bodies []string
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		bodies = append(bodies, string(body))
		w.Header().Set("Content-Type", "text/event-stream")
		if len(bodies) == 1 {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"reasoning_content":"checked"}}]}`+"\n\n")
			fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call-1","type":"function","function":{"name":"inspect","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer remote.Close()

	p, err := flashTestConfig(remote.URL).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	tools := flashTestTools()
	ctx := transcript.WithSessionID(t.Context(), "wire-prefix")
	first := llm.CompletionRequest{Messages: []llm.Message{llm.UserText("inspect")}, Tools: tools}
	var acc *llm.Accumulator
	for ev, err := range p.Stream(ctx, first) {
		if err != nil {
			t.Fatal(err)
		}
		if acc == nil {
			acc = llm.NewAccumulator()
		}
		acc.Add(ev)
	}
	assistant := acc.Message()
	second := llm.CompletionRequest{Messages: []llm.Message{
		llm.UserText("inspect"),
		assistant,
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("call-1", "fixture", false)}},
	}, Tools: tools}
	for _, err := range p.Stream(ctx, second) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(bodies) != 2 {
		t.Fatalf("server saw %d requests, want 2", len(bodies))
	}
	for i, body := range bodies {
		if !strings.HasPrefix(body, `{"model":"deepseek-flash","tools":[`) {
			t.Fatalf("request %d did not put tools before messages: %s", i+1, body[:min(len(body), 120)])
		}
	}
	firstMessages := strings.Index(bodies[0], `"messages":[`)
	secondMessages := strings.Index(bodies[1], `"messages":[`)
	if firstMessages < 0 || secondMessages < 0 {
		t.Fatal("messages member missing")
	}
	firstMsgEnd := strings.Index(bodies[0][firstMessages:], `]`)
	if firstMsgEnd < 0 {
		t.Fatal("first messages array end missing")
	}
	stable := bodies[0][:firstMessages+firstMsgEnd]
	if !strings.HasPrefix(bodies[1], stable) {
		t.Fatalf("prefix changed before first request's message close; stable prefix length=%d, first difference=%d", len(stable), commonPrefixLen(bodies[0], bodies[1]))
	}
}

func commonPrefixLen(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

func TestDeepSeekMissingReasoningPrefixStableAcrossTurns(t *testing.T) {
	var bodies []string
	var call atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		bodies = append(bodies, string(body))
		id := call.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call-%d","type":"function","function":{"name":"inspect","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n", id)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer remote.Close()

	p, err := flashTestConfig(remote.URL).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	tools := flashTestTools()
	ctx := transcript.WithSessionID(t.Context(), "missing-reasoning")
	msgs := []llm.Message{llm.UserText("inspect")}
	for turn := 0; turn < 5; turn++ {
		acc := llm.NewAccumulator()
		for ev, err := range p.Stream(ctx, llm.CompletionRequest{Messages: msgs, Tools: tools}) {
			if err != nil {
				t.Fatal(err)
			}
			acc.Add(ev)
		}
		msgs = append(msgs, acc.Message(), llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultText(fmt.Sprintf("call-%d", turn+1), "fixture", false),
		}})
	}
	if len(bodies) != 5 {
		t.Fatalf("server saw %d requests, want 5", len(bodies))
	}
	for i := 1; i < len(bodies); i++ {
		_, _, stableEnd, ok := topLevelMember([]byte(bodies[i-1]), "tools")
		if !ok {
			t.Fatalf("request %d tools member missing", i)
		}
		if !strings.HasPrefix(bodies[i], bodies[i-1][:stableEnd]) {
			t.Fatalf("missing-reasoning prefix regressed at turn %d: stable=%d lcp=%d", i+1, stableEnd, commonPrefixLen(bodies[i-1], bodies[i]))
		}
	}
}

func TestRoundTripCapturesRawBodies(t *testing.T) {
	const sse = "event: message_start\ndata: {\"type\":\"message_start\"}\n\nevent: message_stop\ndata: {}\n\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	}))
	defer srv.Close()

	client, err := quotaAwareHTTPClient("", "")
	if err != nil {
		t.Fatalf("client: %v", err)
	}

	const reqBody = `{"model":"claude","messages":[{"role":"user","content":"hi"}],"tools":[{"name":"t","input_schema":{}}]}`
	req, err := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(reqBody))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	ctx, capt := llmrec.NewCapture(req.Context())
	req = req.WithContext(ctx)

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	_ = resp.Body.Close()

	if string(got) != sse {
		t.Fatal("capture altered the response delivered to norma")
	}
	if capt.RawRequest() != reqBody {
		t.Fatalf("RawRequest()=%q want %q", capt.RawRequest(), reqBody)
	}
	if capt.RawResponse() != sse {
		t.Fatalf("RawResponse()=%q want the raw SSE frames", capt.RawResponse())
	}
}

// A 429 body is read and replaced in-place by the quota check. Capturing must
// still see it, and the replacement body must remain readable downstream.
func TestRoundTripCaptures429BodyAlongsideQuotaRewrite(t *testing.T) {
	const body = `{"error":{"message":"insufficient_quota"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	client, err := quotaAwareHTTPClient("", "")
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	ctx, capt := llmrec.NewCapture(req.Context())
	req = req.WithContext(ctx)

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()

	// Quota exhaustion is normalized to 402 so the router fails over.
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status=%d want 402", resp.StatusCode)
	}
	if capt.RawResponse() != body {
		t.Fatalf("RawResponse()=%q want %q", capt.RawResponse(), body)
	}
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read replaced body: %v", err)
	}
	if string(rest) != body {
		t.Fatalf("replaced body=%q want it still readable", rest)
	}
}

// Recording off = no Capture on the context. The transport must behave exactly
// as before, including the quota rewrite.
func TestRoundTripWithoutCaptureIsUnchanged(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	client, err := quotaAwareHTTPClient("", "")
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	resp, err := client.Post(srv.URL, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != "ok" {
		t.Fatalf("body=%q", got)
	}
}
