package agent

import (
	"context"
	"errors"
	"iter"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// The real Cloudflare 520 body, which is what reached the operator's terminal.
const cf520 = `openai: status 520: <!DOCTYPE html>
<!--[if lt IE 7]> <html class="no-js ie6 oldie" lang="en-US"> <![endif]-->
<html class="no-js" lang="en-US">
<head>
<title>furry.vg | 520: Web server is returning an unknown error</title>
<meta charset="UTF-8" />
<link rel="stylesheet" id="cf_styles-css" href="/cdn-cgi/styles/main.css" />
</head>
<body>
<div id="cf-wrapper"><div id="cf-error-details" class="p-0">
<h1><span>Web server is returning an unknown error</span><span class="code-label">Error code 520</span></h1>
<p>There is an unknown connection issue between Cloudflare and the origin web server.</p>
</div></div>
<script>(function(){function d(){var b=a.getElementById("cf-footer-item-ip")}var a=document;})();</script>
</body>
</html>`

// A 520 must not dump the page into the error string, but must still say what
// happened and where.
func TestCompactHTMLStatusError(t *testing.T) {
	out, ok := compactErrorMessage(cf520)
	if !ok {
		t.Fatal("an HTML status body must be compacted")
	}
	if len(out) > 300 {
		t.Errorf("compacted error is %d chars, want a one-liner:\n%s", len(out), out)
	}
	for _, want := range []string{"status 520", "HTML error page elided", "furry.vg", "520"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
	// The page's markup must be gone.
	for _, banned := range []string{"<!DOCTYPE", "<script", "cf_styles-css", "getElementById"} {
		if strings.Contains(out, banned) {
			t.Errorf("markup %q leaked into %q", banned, out)
		}
	}
}

// A short JSON error body is kept verbatim: it is the diagnostic.
func TestCompactKeepsShortJSONError(t *testing.T) {
	msg := `openai: status 400: {"error":{"message":"invalid model"}}`
	if out, ok := compactErrorMessage(msg); ok {
		t.Errorf("a short JSON error should pass through unchanged, got %q", out)
	}
}

// A long non-HTML body is clipped, not dropped.
func TestCompactClipsLongJSONError(t *testing.T) {
	msg := "openai: status 400: " + strings.Repeat(`{"k":"v"},`, 200)
	out, ok := compactErrorMessage(msg)
	if !ok {
		t.Fatal("an oversized body must be clipped")
	}
	if len([]rune(out)) > errorBodyMaxChars+120 {
		t.Errorf("clipped error is %d runes:\n%s", len([]rune(out)), out)
	}
	if !strings.Contains(out, "截断") {
		t.Errorf("clipping must be visible: %q", out)
	}
}

// Anything without a status marker is left alone.
func TestCompactLeavesPlainErrors(t *testing.T) {
	for _, msg := range []string{
		"context deadline exceeded",
		"wsarecv: An existing connection was forcibly closed by the remote host.",
		"DeepSeek 会话完整性错误 [invalid_arguments]: 工具参数必须是完整 JSON 对象",
	} {
		if out, ok := compactErrorMessage(msg); ok {
			t.Errorf("%q should pass through, got %q", msg, out)
		}
	}
}

// The wrapper must not break errors.Is/As chains (the retry classifier and the
// task router both inspect the error).
func TestCompactionPreservesCause(t *testing.T) {
	inner := errors.New(cf520)
	wrapped := compactProviderError(inner)
	if wrapped == inner {
		t.Fatal("should have been rewritten")
	}
	if !errors.Is(wrapped, inner) {
		t.Error("rewritten error must still unwrap to the original")
	}
}

func TestCompactionIsIdempotent(t *testing.T) {
	inner := errors.New("provider: status 520: " + strings.Repeat("upstream down ", 100))
	once := compactProviderError(inner)
	twice := compactProviderError(once)
	if twice != once || twice.Error() != once.Error() {
		t.Fatalf("repeated compaction changed an already compacted error: %q -> %q", once, twice)
	}
	if !errors.Is(twice, inner) {
		t.Fatal("compaction lost original cause")
	}
	p := WithErrorCompaction(&fakeProvider{})
	if WithErrorCompaction(p) != p {
		t.Fatal("repeated provider wrapper must be idempotent")
	}
}

func TestCompactUsesFirstStatusMarker(t *testing.T) {
	msg := "provider: status code 520: <!doctype html><title>status 401 authentication failed</title><script>secret</script>"
	out, ok := compactErrorMessage(msg)
	if !ok || strings.Contains(out, "<script>") || !strings.HasPrefix(out, "provider: status code 520:") {
		t.Fatalf("unexpected compaction: %q", out)
	}
}

// A flash protocol error must survive: it carries a typed Code the router reads.
func TestCompactionPreservesProtocolError(t *testing.T) {
	proto := &FlashProtocolError{Code: "unanswered_tool", Detail: "历史工具调用缺少结果"}
	if got := compactProviderError(proto); got != proto {
		t.Errorf("protocol error must pass through untouched, got %T", got)
	}
}

// --- the 520 retry gap -----------------------------------------------------

// The measured failure: Cloudflare's 520 ended an 8-turn run because neither the
// SDK's retry list nor ours contained it. Any 5xx must be retryable.
func TestTransientCoversAll5xx(t *testing.T) {
	for _, code := range []int{500, 501, 502, 503, 504, 505, 520, 521, 522, 523, 524, 525, 527, 529, 530} {
		msg := "openai: status " + itoaSmall(code) + ": upstream down"
		if !transientStreamError(errors.New(msg)) {
			t.Errorf("status %d must be retryable", code)
		}
	}
	// 4xx stays deterministic.
	for _, code := range []int{400, 401, 403, 404, 422} {
		msg := "openai: status " + itoaSmall(code) + ": bad"
		if transientStreamError(errors.New(msg)) {
			t.Errorf("status %d must NOT be retryable", code)
		}
	}
}

// The error text from the real run, end to end through the wrapper.
func TestStreamRetryRecoversFrom520(t *testing.T) {
	rate := 0
	orig := streamRetryBackoff
	streamRetryBackoff = func(int) time.Duration { rate = 1; return 0 }
	defer func() { streamRetryBackoff = orig }()
	_ = rate

	body := errors.New(cf520)
	f := &fakeProvider{script: []func() ([]llm.StreamEvent, error){
		func() ([]llm.StreamEvent, error) { return nil, body },
		func() ([]llm.StreamEvent, error) { return []llm.StreamEvent{textEvent("ok")}, nil },
	}}
	out, err := collectStream(WithStreamRetry(f, 3))
	if err != nil {
		t.Fatalf("a 520 must be replayed: %v", err)
	}
	if out != "ok" {
		t.Errorf("output = %q", out)
	}
}

// End to end: a 520 that persists surfaces as one line, not a web page.
func TestCompactionEndToEnd(t *testing.T) {
	f := &fakeProvider{script: []func() ([]llm.StreamEvent, error){
		func() ([]llm.StreamEvent, error) { return nil, errors.New(cf520) },
	}}
	var got error
	for _, err := range WithErrorCompaction(f).Stream(context.Background(), llm.CompletionRequest{}) {
		if err != nil {
			got = err
		}
	}
	if got == nil {
		t.Fatal("expected an error")
	}
	if len(got.Error()) > 300 || strings.Contains(got.Error(), "<script") {
		t.Errorf("error still carries the page:\n%s", got.Error())
	}
	if !strings.Contains(got.Error(), "status 520") {
		t.Errorf("error lost the status: %q", got.Error())
	}
}

var _ = iter.Seq2[llm.StreamEvent, error](nil)
