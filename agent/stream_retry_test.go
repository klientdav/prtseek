package agent

import (
	"context"
	"errors"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// fakeProvider replays a scripted sequence of stream attempts.
type fakeProvider struct {
	attempts int
	// script[n] is what attempt n emits; the last entry repeats.
	script []func() ([]llm.StreamEvent, error)
	calls  int
}

func (f *fakeProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		idx := f.calls
		if idx >= len(f.script) {
			idx = len(f.script) - 1
		}
		f.calls++
		evs, err := f.script[idx]()
		for _, ev := range evs {
			if !yield(ev, nil) {
				return
			}
		}
		if err != nil {
			yield(llm.StreamEvent{}, err)
		}
	}
}

func (f *fakeProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	f.calls++
	idx := f.calls - 1
	if idx >= len(f.script) {
		idx = len(f.script) - 1
	}
	_, err := f.script[idx]()
	if err != nil {
		return llm.Message{}, "", llm.Usage{}, err
	}
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("done")}}, "end_turn", llm.Usage{}, nil
}

func textEvent(s string) llm.StreamEvent {
	return llm.StreamEvent{Type: llm.SETextDelta, Text: s}
}

func collectStream(p llm.Provider) (string, error) {
	var b strings.Builder
	var lastErr error
	for ev, err := range p.Stream(context.Background(), llm.CompletionRequest{}) {
		if err != nil {
			lastErr = err
			break
		}
		if ev.Type == llm.SETextDelta {
			b.WriteString(ev.Text)
		}
	}
	return b.String(), lastErr
}

func init() {
	// No real waiting in tests.
	streamRetryBackoff = func(int) time.Duration { return 0 }
}

// The exact production failure: a mid-stream reset BEFORE any output.
func TestStreamRetryRecoversFromReset(t *testing.T) {
	reset := errors.New("read tcp 192.168.2.16:57868->172.67.165.148:443: wsarecv: An existing connection was forcibly closed by the remote host.")
	f := &fakeProvider{script: []func() ([]llm.StreamEvent, error){
		func() ([]llm.StreamEvent, error) { return nil, reset },
		func() ([]llm.StreamEvent, error) { return []llm.StreamEvent{textEvent("flag{ok}")}, nil },
	}}
	out, err := collectStream(WithStreamRetry(f, 3))
	if err != nil {
		t.Fatalf("should have recovered: %v", err)
	}
	if out != "flag{ok}" {
		t.Errorf("output = %q", out)
	}
	if f.calls != 2 {
		t.Errorf("expected 2 attempts, got %d", f.calls)
	}
}

// Once output has been delivered, a failure must NOT be replayed: the model has
// visibly committed and a replay would duplicate the text.
func TestStreamRetryDoesNotReplayAfterOutput(t *testing.T) {
	reset := errors.New("connection reset by peer")
	f := &fakeProvider{script: []func() ([]llm.StreamEvent, error){
		func() ([]llm.StreamEvent, error) { return []llm.StreamEvent{textEvent("partial")}, reset },
		func() ([]llm.StreamEvent, error) { return []llm.StreamEvent{textEvent("duplicate")}, nil },
	}}
	out, err := collectStream(WithStreamRetry(f, 3))
	if err == nil {
		t.Fatal("a post-output failure must surface, not be swallowed")
	}
	if out != "partial" {
		t.Errorf("output should be the first attempt only, got %q", out)
	}
	if f.calls != 1 {
		t.Errorf("must not retry after committing output; calls = %d", f.calls)
	}
}

// Deterministic failures must not be retried at all.
func TestStreamRetrySkipsDeterministicErrors(t *testing.T) {
	for _, msg := range []string{
		"status 401 unauthorized",
		"status 400 bad request",
		"context length exceeded",
		"insufficient_quota",
	} {
		f := &fakeProvider{script: []func() ([]llm.StreamEvent, error){
			func() ([]llm.StreamEvent, error) { return nil, errors.New(msg) },
			func() ([]llm.StreamEvent, error) { return []llm.StreamEvent{textEvent("x")}, nil },
		}}
		_, err := collectStream(WithStreamRetry(f, 3))
		if err == nil {
			t.Errorf("%q should surface as an error", msg)
		}
		if f.calls != 1 {
			t.Errorf("%q must not be retried; calls = %d", msg, f.calls)
		}
	}
}

// Cancellation must never be retried — the user or the run budget ended it.
func TestStreamRetryHonoursCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := &fakeProvider{script: []func() ([]llm.StreamEvent, error){
		func() ([]llm.StreamEvent, error) { return nil, context.Canceled },
	}}
	var gotErr error
	for _, err := range WithStreamRetry(f, 3).Stream(ctx, llm.CompletionRequest{}) {
		if err != nil {
			gotErr = err
		}
	}
	if gotErr == nil {
		t.Error("cancellation should surface")
	}
	if f.calls != 1 {
		t.Errorf("cancelled call must not retry; calls = %d", f.calls)
	}
}

// Bounded: it gives up after the configured number of attempts.
func TestStreamRetryIsBounded(t *testing.T) {
	reset := errors.New("wsarecv: forcibly closed")
	f := &fakeProvider{script: []func() ([]llm.StreamEvent, error){
		func() ([]llm.StreamEvent, error) { return nil, reset },
	}}
	_, err := collectStream(WithStreamRetry(f, 2))
	if err == nil {
		t.Fatal("persistent failure must surface")
	}
	if f.calls != 3 { // 1 initial + 2 retries
		t.Errorf("calls = %d, want 3", f.calls)
	}
}

// Buffered pre-output events must be replayed intact on the successful attempt —
// not lost, and not doubled.
func TestStreamRetryReplaysBufferedEventsOnce(t *testing.T) {
	reset := errors.New("eof")
	// SEMessageStart carries no content, so it is safe to replay.
	msgStart := llm.StreamEvent{Type: llm.SEMessageStart}
	f := &fakeProvider{script: []func() ([]llm.StreamEvent, error){
		func() ([]llm.StreamEvent, error) { return []llm.StreamEvent{msgStart}, reset },
		func() ([]llm.StreamEvent, error) { return []llm.StreamEvent{msgStart, textEvent("ok")}, nil },
	}}
	var starts int
	for ev, err := range WithStreamRetry(f, 2).Stream(context.Background(), llm.CompletionRequest{}) {
		if err != nil {
			t.Fatalf("should recover: %v", err)
		}
		if ev.Type == llm.SEMessageStart {
			starts++
		}
	}
	if starts != 1 {
		t.Errorf("message-start emitted %d times, want exactly 1 (no duplication)", starts)
	}
}

// A stream that ends with no error but no terminal event is a truncation.
func TestTransientStreamErrorClassification(t *testing.T) {
	transient := []string{
		"wsarecv: An existing connection was forcibly closed by the remote host.",
		"read tcp 1.2.3.4:5->6.7.8.9:443: i/o timeout",
		"connection reset by peer",
		"unexpected EOF",
		"stream error: stream ID 15; INTERNAL_ERROR",
		"status 503 service unavailable",
		"overloaded_error",
	}
	for _, m := range transient {
		if !transientStreamError(errors.New(m)) {
			t.Errorf("%q should be transient", m)
		}
	}
	deterministic := []string{
		"status 401 unauthorized",
		"context length exceeded",
		"insufficient balance",
		"status 413 payload too large",
	}
	for _, m := range deterministic {
		if transientStreamError(errors.New(m)) {
			t.Errorf("%q must NOT be transient", m)
		}
	}
	if !transientStreamError(io.EOF) {
		t.Error("a bare EOF ends a stream without a terminal event and must be retried")
	}
}

func TestStreamRetryHTTPStatusBodyDoesNotMaskStatus(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   int
	}{
		{520, `<!doctype html><title>authentication status 401</title>upstream down`, 2},
		{400, `{"error":"status 503 timeout"}`, 1},
	} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}))
		p, err := llm.NewProvider(llm.Config{Format: llm.FormatOpenAI, BaseURL: srv.URL, APIKey: "test", Model: "test", HTTPClient: srv.Client(), MaxRetries: -1})
		if err != nil {
			t.Fatal(err)
		}
		_, gotErr := collectStream(WithStreamRetry(WithErrorCompaction(p), 1))
		srv.Close()
		if gotErr == nil || calls != tc.want {
			t.Errorf("status %d calls=%d want=%d err=%v", tc.status, calls, tc.want, gotErr)
		}
	}
}

func TestStreamRetryDoesNotRepeatCommittedTool(t *testing.T) {
	calls := 0
	f := &fakeProvider{script: []func() ([]llm.StreamEvent, error){
		func() ([]llm.StreamEvent, error) {
			return []llm.StreamEvent{{Type: llm.SEToolUseStart, ToolID: "one", ToolName: "Bash"}}, errors.New("unexpected EOF")
		},
	}}
	for ev, _ := range WithStreamRetry(f, 3).Stream(context.Background(), llm.CompletionRequest{}) {
		if ev.Type == llm.SEToolUseStart {
			calls++
		}
	}
	if f.calls != 1 || calls != 1 {
		t.Fatalf("provider attempts=%d tool calls=%d, want 1/1", f.calls, calls)
	}
}

func TestStreamRetryStopsWhenCallerRejectsBufferedEvent(t *testing.T) {
	f := &fakeProvider{script: []func() ([]llm.StreamEvent, error){
		func() ([]llm.StreamEvent, error) {
			return []llm.StreamEvent{{Type: llm.SEMessageStart}, {Type: llm.SEThinkingSignature}, textEvent("ok")}, nil
		},
	}}
	count := 0
	for range WithStreamRetry(f, 1).Stream(context.Background(), llm.CompletionRequest{}) {
		count++
		break
	}
	if count != 1 || f.calls != 1 {
		t.Fatalf("received=%d provider attempts=%d", count, f.calls)
	}
}

func TestStreamRetryRealHTTPStreaming(t *testing.T) {
	if testing.Short() {
		t.Skip("integration")
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("content-type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, _ := hj.Hijack()
				_ = conn.Close()
			}
			return
		}
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n"+
			"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	p, err := llm.NewProvider(llm.Config{Format: llm.FormatOpenAI, BaseURL: srv.URL, APIKey: "test", Model: "test", HTTPClient: srv.Client(), MaxRetries: -1, EmptyResponseRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	out, gotErr := collectStream(WithStreamRetry(WithErrorCompaction(p), 2))
	// Once "partial" has been delivered the model has visibly committed, so the
	// wrapper must refuse to replay. The truncation still surfaces (that is the
	// caller's signal to compact/retry at a layer that may replay), but nothing is
	// duplicated and the provider is not called a second time.
	if gotErr == nil || out != "partial" || calls != 1 {
		t.Fatalf("mid-stream commit must surface, not replay: out=%q calls=%d err=%v", out, calls, gotErr)
	}

	calls = 0
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "<html><title>status 401 from relay</title></html>")
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"recovered\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv2.Close()
	p2, err := llm.NewProvider(llm.Config{Format: llm.FormatOpenAI, BaseURL: srv2.URL, APIKey: "test", Model: "test", HTTPClient: srv2.Client(), MaxRetries: -1, EmptyResponseRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	out, gotErr = collectStream(WithStreamRetry(WithErrorCompaction(p2), 2))
	if gotErr != nil || out != "recovered" || calls != 2 {
		t.Fatalf("502 with misleading body must replay: out=%q calls=%d err=%v", out, calls, gotErr)
	}
}

// attempts <= 0 disables the wrapper entirely.
func TestWithStreamRetryDisabled(t *testing.T) {
	f := &fakeProvider{script: []func() ([]llm.StreamEvent, error){
		func() ([]llm.StreamEvent, error) { return nil, errors.New("wsarecv") },
	}}
	p := WithStreamRetry(f, 0)
	if _, ok := p.(*streamRetryProvider); ok {
		t.Error("attempts=0 must return the provider unwrapped")
	}
	_, err := collectStream(p)
	if err == nil {
		t.Error("unwrapped provider surfaces the error")
	}
}

// A recoverable protocol error (the model produced a bad turn) must be retried;
// a request-shape one (our history is broken) must not.
//
// The measured failure: a run died as model_error after 20 minutes on
// [invalid_arguments], even though its previous 10 turns had all worked. Nothing
// had executed, so re-asking was safe and would very likely have succeeded.
func TestStreamRetryRetriesRecoverableProtocolError(t *testing.T) {
	bad := &FlashProtocolError{Code: "invalid_arguments", Detail: "工具参数必须是完整 JSON 对象"}
	f := &fakeProvider{script: []func() ([]llm.StreamEvent, error){
		func() ([]llm.StreamEvent, error) { return nil, bad },
		func() ([]llm.StreamEvent, error) { return []llm.StreamEvent{textEvent("ok")}, nil },
	}}
	out, err := collectStream(WithStreamRetry(f, 3))
	if err != nil {
		t.Fatalf("a recoverable protocol error must be retried: %v", err)
	}
	if out != "ok" {
		t.Errorf("output = %q", out)
	}
	if f.calls != 2 {
		t.Errorf("calls = %d, want 2", f.calls)
	}
}

func TestStreamRetryDoesNotRetryBrokenHistory(t *testing.T) {
	broken := &FlashProtocolError{Code: "unanswered_tool", Detail: "历史工具调用缺少结果"}
	f := &fakeProvider{script: []func() ([]llm.StreamEvent, error){
		func() ([]llm.StreamEvent, error) { return nil, broken },
		func() ([]llm.StreamEvent, error) { return []llm.StreamEvent{textEvent("x")}, nil },
	}}
	if _, err := collectStream(WithStreamRetry(f, 3)); err == nil {
		t.Fatal("broken history must surface; replaying it cannot help")
	}
	if f.calls != 1 {
		t.Errorf("calls = %d, want 1 (no replay)", f.calls)
	}
}
