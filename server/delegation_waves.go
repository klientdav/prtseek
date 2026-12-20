package server

// Concurrency shaping for delegation (架构层).
//
// THE PROBLEM THIS SOLVES IS NOT "TOO MUCH WORK". It is "too many live prompt
// prefixes at the same instant".
//
// Prompt caches match a byte prefix per (session, upstream). A request hits only
// if THAT prefix is already resident. So the quantity that governs hit rate is
// how many DISTINCT prefixes are being advanced concurrently — not how much work
// the fleet has queued.
//
// Measured 2026-11-15 against a single gateway: 79 separate conversations issued
// model requests inside the same two-minute window, every one of them advancing
// its own prefix, and the hit rate for that period was 17%. Two hours earlier,
// with the identical binary and identical request bytes but ~100x fewer live
// prefixes, it was 91%. The client bytes were verified identical between
// consecutive turns (99.6-99.8% common prefix), so the loss was purely "the
// prefix I need is not resident right now".
//
// Hence the shape used here:
//
//   - WIDTH is capped per parent. A parent advancing 6 children at once keeps 6
//     prefixes live for as long as they run; 3 at once halves that immediately.
//   - WORK IS NOT CUT. The batch still runs to completion, just in waves. The
//     later waves also start with the earlier waves' findings already on the
//     board, which measurably reduces duplicated exploration.
//
// Deliberately NOT done: lowering context window, max_tokens or reasoning
// effort. Those trade capability for a smaller win, and none of them changes how
// many prefixes are live.

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"
)

const queueWaitLogThreshold = 100 * time.Millisecond

func logSlotWait(conversationID, rootID int64, slot string) func(error) {
	start := time.Now()
	return func(err error) {
		elapsed := time.Since(start)
		if err == nil && elapsed < queueWaitLogThreshold {
			return
		}
		state := "admitted"
		switch {
		case errors.Is(err, context.Canceled):
			state = "canceled"
		case errors.Is(err, context.DeadlineExceeded):
			state = "deadline_exceeded"
		case err != nil:
			state = "failed"
		}
		log.Printf("[conversation-queue] conversation=%d root=%d slot=%s state=%s wait_ms=%d", conversationID, rootID, slot, state, elapsed.Milliseconds())
	}
}

const (
	// delegationWaveWidth is how many children of ONE parent may run at the same
	// time. Chosen from the measured curve: hit rate holds around 83-84% up to
	// ~5 live prefixes and falls to 78% at 6-10 and 47% beyond 11. Three leaves
	// headroom for the parent itself to keep its own prefix advancing.
	//
	// This is a WIDTH limit, not a total-work limit: a batch of six still runs
	// all six, in two waves.
	delegationWaveWidth = 3

	// maxLiveRoots bounds how many DISTINCT top-level conversations may run
	// concurrently across the whole server. Separate from the per-parent width
	// above because a fan-out tree's leaves are separate parents: capping width
	// alone would still let N independent trees each run 3-wide.
	//
	// Measured peak on this host: 79 live conversations from a SINGLE root task
	// (one triage conversation spawned 39 children, which spawned their own). The
	// root cap is what actually bounds that shape, since per-parent width only
	// sees one level at a time.
	maxLiveRoots = 6

	// maxConcurrentChildren caps how many delegated children EXECUTE at once,
	// across every parent and every tree in the process.
	//
	// Why the other two limits are not enough: delegationWaveWidth bounds one
	// parent's batch, and maxLiveRoots bounds distinct trees — but siblings inside
	// one tree re-enter the root semaphore freely (they must, or a root deadlocks
	// against its own descendants). So two parents each running a wave of 3 puts 6
	// children in flight inside a single tree, and the root semaphore sees one.
	//
	// Measured 2026-11-16 on this host: two parents spawned 3+3 children inside two
	// seconds while three earlier solvers were still running — 9 concurrent
	// conversations. Per-minute prefix traffic peaked at 1.45M tokens and the cache
	// hit rate fell to 20.6%. The same run at 3-4 concurrent sessions sat at
	// 85-96%. The published curve over 18k samples agrees: 1-3 active sessions
	// ~92%, 7-10 ~33%, 11+ ~18%.
	//
	// Queueing here costs wall-clock, not capability: the work still runs, just
	// fewer prefixes advancing at the same instant.
	//
	// Tuned down from 3 on 2026-11-16 after the gateway measured curve: delta
	// hit rate holds at 100% with 1-3 concurrent sessions and collapses to a 0%
	// median from 4 upward (58/306 calls under 30% in one run, cached counts
	// pinned at the shared system-prompt prefix ~2176). The cap counts CHILDREN
	// only; the parent advances its own prefix alongside, so 3+1 live prefixes
	// was still 4 — inside the collapse zone. 2+1=3 sits on the safe side of
	// the measured cliff.
	maxConcurrentChildren = 2
)

// liveRoots is a counting semaphore over distinct delegation ROOTS.
//
// It exists because the tree shape defeats per-parent limits: with width 3 and
// depth 4 a single task can still reach 3^4 = 81 live leaves, each with its own
// prefix. Bounding the number of simultaneously-active roots converts "one
// challenge saturates the cache" into "one challenge occupies one of six slots".
type liveRoots struct {
	mu    sync.Mutex
	sem   chan struct{}
	roots map[int64]bool // root conversation id → currently holding a slot
}

func newLiveRoots(n int) *liveRoots {
	if n <= 0 {
		n = maxLiveRoots
	}
	return &liveRoots{sem: make(chan struct{}, n), roots: map[int64]bool{}}
}

// acquire takes a slot for this root, blocking until one is free or ctx ends.
//
// Re-entrant per root on purpose: a root that is already holding a slot must not
// deadlock against its own descendants, and every turn of an ongoing root passes
// through here.
func (l *liveRoots) acquire(ctx context.Context, root int64) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	if l.roots[root] {
		l.mu.Unlock()
		return nil // this root already holds a slot
	}
	l.mu.Unlock()

	select {
	case l.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	l.mu.Lock()
	l.roots[root] = true
	l.mu.Unlock()
	return nil
}

// release frees the root's slot. Safe to call for a root that does not hold one.
func (l *liveRoots) release(root int64) {
	if l == nil {
		return
	}
	l.mu.Lock()
	held := l.roots[root]
	delete(l.roots, root)
	l.mu.Unlock()
	if !held {
		return
	}
	select {
	case <-l.sem:
	default:
	}
}

// inUse reports how many roots currently hold a slot (for tests and diagnostics).
func (l *liveRoots) inUse() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.roots)
}
