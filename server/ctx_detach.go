package server

import (
	"context"
	"errors"
	"sync"

	"github.com/Autumn-27/artex/agent"
)

// detachDeadline returns a context that keeps ctx's values and its USER-initiated
// cancellation, but not its deadline — plus a cleanup func.
//
// Why this exists. A delegated child used to run under
// `context.WithTimeout(parentToolCtx, budget)`. context.WithTimeout can only
// SHORTEN a deadline, never extend one, so the child silently inherited whatever
// remained of the parent's wall-clock budget: a parent that delegated 9 minutes
// into a 20-minute run gave its child 11 minutes, killed it mid-tool, and the run
// then reported `aborted_tools` / "上游 context 到达 deadline" with no named
// cause. From the outside that reads like a provider fault; from the inside it is
// arithmetic. A child is an independent run, so its budget has to start now.
//
// The hard part is deciding what to forward. Forwarding everything would defeat
// the point (the parent's own deadline is exactly what we are escaping).
// Forwarding nothing would leak children: pressing Stop on the parent must stop
// the whole tree, because the user asked for it.
//
// So the rule is: forward CANCELLATION, not DEADLINES. Both surface as
// `<-ctx.Done()`, so we discriminate by cause:
//
//   - context.Canceled (or any named AbortCause): the user stopped the run, the
//     task was deleted, the process is shutting down → propagate.
//   - context.DeadlineExceeded: this run simply used up its own wall clock →
//     do not propagate. The child has its own budget and its result is still
//     worth writing; killing it would throw away work the parent already paid
//     for.
func detachDeadline(parent context.Context) (context.Context, func()) {
	if parent.Done() == nil {
		return parent, func() {}
	}
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(parent))
	stop := make(chan struct{})
	var once sync.Once
	go func() {
		select {
		case <-parent.Done():
			cause := context.Cause(parent)
			// A conversation turn's normal cleanup and its private wall-clock
			// budget are not a request to stop independently budgeted children.
			if errors.Is(cause, context.DeadlineExceeded) || isNormalTurnCompletion(cause) {
				return
			}
			cancel(cause)
		case <-stop:
		}
	}()
	cleanup := func() {
		once.Do(func() { close(stop) })
		cancel(context.Canceled)
	}
	return ctx, cleanup
}

func isNormalTurnCompletion(cause error) bool {
	return errors.Is(cause, agent.AbortChatTurnFinished) || errors.Is(cause, agent.AbortWorkFinished)
}
