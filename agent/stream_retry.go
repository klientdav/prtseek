package agent

// streamRetryProvider: retry a streaming call that failed BEFORE any output was
// delivered (架构层).
//
// The failure this fixes, verbatim from a real run:
//
//	read tcp 192.168.2.16:57868->172.67.165.148:443: wsarecv: An existing
//	connection was forcibly closed by the remote host.
//
// after 20 model turns, which ended the whole intent as `model_error`. The target
// is a Cloudflare edge; a mid-stream RST there is routine background noise, not a
// sign that the request was wrong.
//
// Why the SDK cannot cover it: norma's `MaxRetries` only retries ESTABLISHMENT —
// before the 200 arrives. Once a stream has started, a dropped connection is
// returned to the caller verbatim. `server/task_llm.go` patches this for the task
// roles, but the chat path (where CTF solving actually happens) had no equivalent,
// so a single RST killed an entire solving run.
//
// Safety rule: replays are only permitted while NOTHING has been handed to the
// caller. Once a text delta, thinking delta, or tool call has been emitted, the
// model has visibly committed and a replay would duplicate output or repeat a tool
// side effect. That is why the provider buffers events until the first committed
// one, then passes everything through unbuffered.

import (
	"context"
	"errors"
	"io"
	"iter"
	"strings"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// DefaultStreamRetryAttempts is the standard number of same-provider replays for
// a call that failed before delivering output.
const DefaultStreamRetryAttempts = streamRetryAttempts

const (
	// streamRetryAttempts is how many times one request is replayed on a
	// transient mid-stream failure. Kept small: a deterministic failure does not
	// clear on retry, and each replay re-sends the whole prompt.
	streamRetryAttempts = 3
	// streamRetryCap bounds the exponential backoff.
	streamRetryCap = 8 * time.Second
)

// streamRetryBackoff is the wait before attempt n (0-based). A variable so tests
// can zero it.
var streamRetryBackoff = func(attempt int) time.Duration {
	d := 400 * time.Millisecond * (1 << attempt)
	if d > streamRetryCap {
		d = streamRetryCap
	}
	return d
}

// transientStreamError reports whether err is worth replaying.
//
// Included: socket-level resets and closures, timeouts, premature EOF, and the
// provider's own transient signals (overloaded, 5xx, stream-internal 429).
// Excluded: anything deterministic — a malformed request, auth failure, context
// overflow, or a protocol-integrity error will fail identically on replay.
func transientStreamError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false // the caller or the run budget ended it; not our failure
	}
	// A recoverable protocol error means the model produced a bad turn — nothing
	// was executed, so re-asking (the model samples again) is the right move and
	// usually works. A non-recoverable one means our own request is malformed and
	// every replay fails identically.
	var proto *FlashProtocolError
	if errors.As(err, &proto) {
		return proto.Recoverable()
	}
	if errors.Is(err, io.EOF) {
		return true // a stream that ends without a terminal event is truncated
	}
	s := strings.ToLower(err.Error())
	// The HTTP status outranks arbitrary text in a gateway's response body.
	if _, _, code, ok := statusMarker(s); ok {
		return code >= 500 || code == 408 || code == 429
	}
	// Deterministic rejections: replay cannot help.
	for _, fatal := range []string{
		"status 400", "status 401", "status 403", "status 404", "status 422",
		"too long", "context length", "context_length", "maximum context", "status 413",
		"insufficient balance", "insufficient_quota", "quota exhausted",
		"invalid_api_key", "authentication",
	} {
		if strings.Contains(s, fatal) {
			return false
		}
	}
	// Transport-level resets, in the several spellings the platforms use.
	for _, transient := range []string{
		"wsarecv", "wsasend", "forcibly closed", "connection reset",
		"connection aborted", "broken pipe", "unexpected eof", "eof",
		"timeout", "timed out", "i/o timeout", "tls handshake",
		"temporarily unavailable", "no such host", "network is unreachable",
		"stream error", "internal_error", "overloaded", "server error",
		"status 429",
		"bad gateway", "service unavailable", "gateway timeout",
	} {
		if strings.Contains(s, transient) {
			return true
		}
	}
	return false
}

// streamRetryProvider wraps a provider with the retry above.
type streamRetryProvider struct {
	base     llm.Provider
	attempts int
}

// WithStreamRetry wraps prov so a stream that dies before emitting anything is
// replayed. attempts <= 0 disables the wrapper (returns prov unchanged), which is
// how a profile can opt out.
func WithStreamRetry(prov llm.Provider, attempts int) llm.Provider {
	if prov == nil || attempts <= 0 {
		return prov
	}
	return &streamRetryProvider{base: prov, attempts: attempts}
}

func (p *streamRetryProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	// A non-streaming call is atomic: either it produced a message or it did not,
	// so any transient failure is safe to retry outright.
	var lastErr error
	for attempt := 0; attempt <= p.attempts; attempt++ {
		msg, stop, usage, err := p.base.Complete(ctx, req)
		if err == nil {
			return msg, stop, usage, nil
		}
		lastErr = err
		if ctx.Err() != nil || attempt == p.attempts || !transientStreamError(err) {
			break
		}
		if !sleepCtx(ctx, streamRetryBackoff(attempt)) {
			break
		}
	}
	return llm.Message{}, "", llm.Usage{}, lastErr
}

func (p *streamRetryProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		for attempt := 0; ; attempt++ {
			committed := false
			var pending []llm.StreamEvent
			var streamErr error

			for ev, err := range p.base.Stream(ctx, req) {
				if err != nil {
					streamErr = err
					break
				}
				if !committed {
					if !commitsOutput(ev) {
						pending = append(pending, ev)
						continue
					}
					// First committed event: flush the buffer, then stream live.
					committed = true
					for _, buffered := range pending {
						if !yield(buffered, nil) {
							return
						}
					}
					pending = nil
				}
				if !yield(ev, nil) {
					return
				}
			}

			if streamErr == nil {
				// A complete turn: the buffered reasoning was never emitted. Emit it
				// now so a caller that shows thinking (the transcript does) still sees
				// it — but only after the turn actually finished, never mid-stream.
				for _, buffered := range pending {
					if !yield(buffered, nil) {
						return
					}
				}
				return
			}
			// Only a failure before commitment is retryable — after that the model
			// has already produced visible output and a replay would duplicate it.
			if committed || ctx.Err() != nil ||
				attempt >= p.attempts || !transientStreamError(streamErr) {
				yield(llm.StreamEvent{}, streamErr)
				return
			}
			if !sleepCtx(ctx, streamRetryBackoff(attempt)) {
				yield(llm.StreamEvent{}, streamErr)
				return
			}
		}
	}
}

// commitsOutput reports whether an event means the model has visibly produced
// something a replay would duplicate.
//
// THINKING DOES NOT COMMIT (this was a real bug, measured). The first version
// treated a thinking delta as commitment, so this run died:
//
//	8 turns, 4 minutes → model emits one sentence of reasoning
//	→ CDN resets the connection → replay refused → whole run discarded
//
// Reasoning is not the answer: it is not shown as the final reply, it starts no
// tool, and a replay that DROPS the buffered reasoning reproduces it verbatim
// from the model. So reasoning before any visible output is exactly as safe to
// replay as no output at all — and that is the common shape of a mid-thought
// reset.
//
// What does commit:
//   - visible text (the user would see it twice);
//   - a tool call starting or its arguments (a replay would re-run the tool);
//   - the terminal message events (the turn is over; there is nothing to replay).
func commitsOutput(ev llm.StreamEvent) bool {
	switch ev.Type {
	case llm.SETextDelta:
		return ev.Text != ""
	case llm.SEToolInputJSON:
		// Arguments belong to a tool call that has already started; SEToolUseStart
		// below has committed by then, but guard this independently in case a
		// provider emits fragments without a start frame.
		return ev.Text != ""
	case llm.SEToolUseStart, llm.SEMessageDelta, llm.SEMessageStop:
		return true
	}
	return false
}

// sleepCtx waits for d, returning false if the context ended first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
