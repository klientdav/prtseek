package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// The watchdog must cancel a run that stops producing tool results.
func TestWatchdogFiresOnNoProgress(t *testing.T) {
	ctx, stop := withUnproductiveWatchdog(context.Background(), 120*time.Millisecond)
	defer stop()

	select {
	case <-ctx.Done():
		if !errors.Is(context.Cause(ctx), AbortNoProgress) {
			t.Fatalf("cause = %v, want AbortNoProgress", context.Cause(ctx))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watchdog never fired on a run with no progress")
	}
}

// Every completed tool result must push the deadline out, so a long run that keeps
// working is never cancelled. This is the property the whole change rests on: it is
// what makes "run until finished" safe.
func TestWatchdogSurvivesContinuousProgress(t *testing.T) {
	ctx, stop := withUnproductiveWatchdog(context.Background(), 150*time.Millisecond)
	defer stop()
	report := progressReporter(ctx, func(db.Activity) {})

	deadline := time.Now().Add(900 * time.Millisecond)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			t.Fatalf("cancelled despite steady progress: %v", context.Cause(ctx))
		}
		report(db.Activity{Kind: "tool_result"})
		time.Sleep(30 * time.Millisecond)
	}
}

// A tool that STARTED and never finished is the failure being caught, so a start is
// not progress. Thinking and usage frames are equally meaningless: a wedged
// provider can emit either without doing any work.
func TestWatchdogIgnoresNonProgressFrames(t *testing.T) {
	ctx, stop := withUnproductiveWatchdog(context.Background(), 120*time.Millisecond)
	defer stop()
	report := progressReporter(ctx, func(db.Activity) {})

	go func() {
		for ctx.Err() == nil {
			report(db.Activity{Kind: "tool_use"})
			report(db.Activity{Kind: "thinking"})
			report(db.Activity{Kind: "usage"})
			report(db.Activity{Kind: "tool_result", IsError: true})
			time.Sleep(10 * time.Millisecond)
		}
	}()

	select {
	case <-ctx.Done():
		// expected
	case <-time.After(3 * time.Second):
		t.Fatal("non-progress frames kept the watchdog alive")
	}
}

// With no watchdog on the context (budgeted runs) the reporter must pass through
// untouched — an unbudgeted-only feature must not change the budgeted path.
func TestProgressReporterPassthroughWithoutWatchdog(t *testing.T) {
	var n int32
	out := progressReporter(context.Background(), func(db.Activity) { atomic.AddInt32(&n, 1) })
	out(db.Activity{Kind: "tool_result"})
	if n != 1 {
		t.Fatalf("emit called %d times, want 1", n)
	}
}

// A nil emit must stay nil so callers can keep their nil check.
func TestProgressReporterNilEmit(t *testing.T) {
	ctx, stop := withUnproductiveWatchdog(context.Background(), time.Second)
	defer stop()
	if got := progressReporter(ctx, nil); got != nil {
		t.Fatal("nil emit became non-nil")
	}
}

// stop() must be safe to call twice and must actually halt the goroutine.
func TestWatchdogStopIsIdempotent(t *testing.T) {
	ctx, stop := withUnproductiveWatchdog(context.Background(), 50*time.Millisecond)
	stop()
	stop()
	time.Sleep(150 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatalf("watchdog fired after stop(): %v", context.Cause(ctx))
	}
}
