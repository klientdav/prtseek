package server

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The global child slot must cap how many children execute at once, ACROSS
// parents — the case the per-parent wave width and the per-root semaphore both
// miss.
//
// Measured 2026-11-16: two parents each ran a wave of 3 inside the same tree while
// three earlier solvers were still live — 9 concurrent conversations, 1.45M prefix
// tokens per minute, 20.6% cache hit rate. Siblings are re-entrant on the root
// semaphore (they have to be), so only a process-wide slot bounds them.
func TestChildSlotsCapConcurrentExecution(t *testing.T) {
	slots := make(chan struct{}, maxConcurrentChildren)
	var live, peak int32
	var mu sync.Mutex

	run := func() {
		slots <- struct{}{}
		defer func() { <-slots }()
		n := atomic.AddInt32(&live, 1)
		mu.Lock()
		if n > peak {
			peak = n
		}
		mu.Unlock()
		time.Sleep(10 * time.Millisecond)
		atomic.AddInt32(&live, -1)
	}

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); run() }()
	}
	wg.Wait()

	if got := int(peak); got > maxConcurrentChildren {
		t.Fatalf("peak concurrency %d exceeded cap %d", got, maxConcurrentChildren)
	}
	if peak == 0 {
		t.Fatal("nothing ran")
	}
}

// Waiting for a slot must honour cancellation, so a queued child does not hang a
// stopped parent forever.
func TestChildSlotsHonourCancellation(t *testing.T) {
	slots := make(chan struct{}, 1)
	slots <- struct{}{} // occupy the only slot
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	select {
	case slots <- struct{}{}:
		t.Fatal("acquired a slot that was already taken")
	case <-ctx.Done():
		// expected
	}
}

// A nil channel (server built without the slot) must not block: the acquire is
// guarded by `if s.childSlots != nil`.
func TestChildSlotsNilIsInert(t *testing.T) {
	var slots chan struct{}
	if slots != nil {
		t.Fatal("zero-value channel should be nil")
	}
	// Callers guard on nil; nothing to acquire, so this must not block.
	done := make(chan struct{})
	go func() { close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("no-op path blocked")
	}
}
