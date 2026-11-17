package agent

// providerErrorCompaction: keep upstream error text readable (架构层).
//
// The failure this fixes, verbatim from a real run: a Cloudflare 520 came back
// with a full HTML error page, the SDK formatted it whole into the error string
// (norma `llm/retry.go` does `fmt.Errorf("... status %d: %s", ..., string(data))`
// with no bound), and from there the page — 6 KB of doctype, inline <style> and a
// `<script>` block — travelled into three places at once:
//
//   - the run's terminal summary, so the operator's feedback pane showed a web
//     page instead of "the gateway was down";
//   - the activity transcript, so it will be re-read by every future context;
//   - the token counter, since the error text is billed like any other content.
//
// None of that is diagnostic. What matters from a 520 is: which host, which
// status, and that it was the edge's fault. Everything else is the provider's
// front-end.
//
// So this wrapper rewrites the error on its way out:
//
//	openai: status 520: <!DOCTYPE html>... [HTML error page elided: 6,214 bytes]
//
// The classifier in stream_retry.go still sees the original text (it runs on the
// inner provider's error, before this wrapper), so retry behaviour is unchanged.

import (
	"context"
	"errors"
	"iter"
	"regexp"
	"strings"

	"github.com/Autumn-27/norma/llm"
)

// errorBodyMaxChars bounds the non-HTML payload kept in an error string. Enough
// for a provider's JSON error object ("invalid model: ..."), far short of a page.
const errorBodyMaxChars = 400

// htmlStartRe recognises the beginning of a served page rather than an API error.
var htmlStartRe = regexp.MustCompile(`(?i)^\s*(<!doctype|<html|<head|<meta|<title|<body)`)

// CompactProviderError is the exported entry point for callers outside this
// package (e.g. the task-role LLM layer, which has its own provider chain).
func CompactProviderError(err error) error { return compactProviderError(err) }

func compactProviderError(err error) error {
	if err == nil {
		return nil
	}
	var existing *compactedError
	if errors.As(err, &existing) {
		return err
	}
	msg := err.Error()
	if compacted, ok := compactErrorMessage(msg); ok && compacted != msg {
		return &compactedError{msg: compacted, cause: err}
	}
	return err
}

// compactErrorMessage returns the rewritten text and whether anything changed.
func compactErrorMessage(msg string) (string, bool) {
	// Split "prefix: status 520: <body>" into the head and the body. The SDK's
	// shape is fixed (`%s: status %d: %s`), and gateways we have seen all use it,
	// but if the shape is absent we still try to trim an obvious HTML tail.
	head, body := splitStatusBody(msg)
	if strings.TrimSpace(body) == "" {
		return "", false
	}
	switch {
	case htmlStartRe.MatchString(body):
		title := htmlTitle(body)
		label := "[HTML error page elided"
		if title != "" {
			label += ": " + title
		}
		return head + " " + label + "] (" + itoaBytes(len(body)) + ")", true
	case len(body) > errorBodyMaxChars:
		return head + " " + clipErrBody(body, errorBodyMaxChars), true
	}
	return "", false
}

var httpStatusRe = regexp.MustCompile(`(?i)\b(?:status(?:\s+code)?|http(?:\s+status)?)\s+([1-5][0-9]{2})\b`)

// statusMarker shares the first HTTP status token between compaction and retry.
// Later tokens belong to the response body, which may contain arbitrary text.
func statusMarker(msg string) (start, end, code int, ok bool) {
	loc := httpStatusRe.FindStringSubmatchIndex(msg)
	if loc == nil {
		return 0, 0, 0, false
	}
	digits := msg[loc[2]:loc[3]]
	return loc[0], loc[1], int(digits[0]-'0')*100 + int(digits[1]-'0')*10 + int(digits[2]-'0'), true
}

func splitStatusBody(msg string) (head, body string) {
	_, end, _, ok := statusMarker(msg)
	if !ok {
		if htmlStartRe.MatchString(msg) {
			return "", msg
		}
		return "", ""
	}
	return msg[:end] + ":", strings.TrimLeft(msg[end:], " :\t\r\n")
}

// htmlTitle pulls the page's <title>, which for Cloudflare is the one useful line
// ("furry.vg | 520: Web server is returning an unknown error").
func htmlTitle(body string) string {
	low := strings.ToLower(body)
	i := strings.Index(low, "<title>")
	if i < 0 {
		return ""
	}
	rest := body[i+len("<title>"):]
	j := strings.Index(strings.ToLower(rest), "</title>")
	if j < 0 {
		return ""
	}
	t := strings.TrimSpace(rest[:j])
	// Collapse whitespace and bound it; a title is a label, not content.
	t = strings.Join(strings.Fields(t), " ")
	r := []rune(t)
	if len(r) > 120 {
		t = string(r[:120]) + "…"
	}
	return t
}

// clipErrBody keeps the readable head of a long non-HTML error body.
func clipErrBody(body string, n int) string {
	r := []rune(body)
	if len(r) <= n {
		return body
	}
	return string(r[:n]) + "…(截断，原文 " + itoaBytes(len(body)) + " 字节)"
}

// itoaBytes renders a byte count compactly.
func itoaBytes(n int) string {
	if n < 1024 {
		return itoaSmall(n) + " B"
	}
	whole := n / 1024
	frac := (n % 1024) * 10 / 1024
	return itoaSmall(whole) + "." + itoaSmall(frac) + " KB"
}

func itoaSmall(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// compactedError preserves errors.Is/As through the rewrite.
type compactedError struct {
	msg   string
	cause error
}

func (e *compactedError) Error() string { return e.msg }
func (e *compactedError) Unwrap() error { return e.cause }

// WithErrorCompaction wraps a provider so oversized / HTML error bodies are
// rewritten to a one-line diagnosis before they reach the run, the transcript or
// the token counter.
func WithErrorCompaction(p llm.Provider) llm.Provider {
	if p == nil {
		return p
	}
	if _, ok := p.(*errorCompactingProvider); ok {
		return p
	}
	return &errorCompactingProvider{base: p}
}

type errorCompactingProvider struct{ base llm.Provider }

func (p *errorCompactingProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	msg, stop, usage, err := p.base.Complete(ctx, req)
	return msg, stop, usage, compactProviderError(err)
}

func (p *errorCompactingProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		for ev, err := range p.base.Stream(ctx, req) {
			if err != nil {
				if !yield(llm.StreamEvent{}, compactProviderError(err)) {
					return
				}
				return
			}
			if !yield(ev, nil) {
				return
			}
		}
	}
}
