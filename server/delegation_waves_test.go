package server

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Waves must cap how many children of ONE parent run at once, without dropping
// any work.
//
// This is the property that matters for cache hit rate: each concurrent child
// advances its own prompt prefix, and a prefix only hits while it is resident.
// Measured 2026-11-15: 79 live conversations in one two-minute window → 17% hit
// rate, against 91% at low concurrency with byte-identical requests.
func TestBatchRunsInWavesOfAtMostWidth(t *testing.T) {
	var live, peak int32
	var mu sync.Mutex
	done := []int{}

	run := func(i int) {
		n := atomic.AddInt32(&live, 1)
		mu.Lock()
		if n > peak {
			peak = n
		}
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		atomic.AddInt32(&live, -1)
		mu.Lock()
		done = append(done, i)
		mu.Unlock()
	}

	// Same wave loop as the handler: chunks of delegationWaveWidth, each awaited.
	const tasks = 7
	for start := 0; start < tasks; start += delegationWaveWidth {
		end := start + delegationWaveWidth
		if end > tasks {
			end = tasks
		}
		var wg sync.WaitGroup
		for i := start; i < end; i++ {
			i := i
			wg.Add(1)
			go func() { defer wg.Done(); run(i) }()
		}
		wg.Wait()
	}

	if got := int(peak); got > delegationWaveWidth {
		t.Fatalf("peak concurrency %d exceeded wave width %d", got, delegationWaveWidth)
	}
	// Every task still ran: waves shape timing, they do not drop work.
	if len(done) != tasks {
		t.Fatalf("only %d of %d tasks ran", len(done), tasks)
	}
}

// A cancelled context must stop the remaining waves rather than launching them.
func TestBatchStopsLaunchingWavesOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := 0
	const tasks = 9
	for start := 0; start < tasks; start += delegationWaveWidth {
		if ctx.Err() != nil {
			break
		}
		end := start + delegationWaveWidth
		if end > tasks {
			end = tasks
		}
		var wg sync.WaitGroup
		for i := start; i < end; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				started++
				cancel() // the first wave cancels mid-flight
			}()
		}
		wg.Wait()
	}
	if started >= tasks {
		t.Fatalf("cancel did not stop later waves: %d of %d started", started, tasks)
	}
}

// The root semaphore is re-entrant per root: every turn of an ongoing root passes
// through acquire, and a root must never deadlock against itself.
func TestLiveRootsReentrantPerRoot(t *testing.T) {
	l := newLiveRoots(2)
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		if err := l.acquire(ctx, 7); err != nil {
			t.Fatalf("re-acquire failed: %v", err)
		}
	}
	if got := l.inUse(); got != 1 {
		t.Fatalf("inUse = %d, want 1 (one root holds one slot)", got)
	}
	l.release(7)
	if got := l.inUse(); got != 0 {
		t.Fatalf("inUse = %d after release, want 0", got)
	}
}

// Distinct roots block once the cap is reached, and unblock on release.
func TestLiveRootsCapsDistinctRoots(t *testing.T) {
	l := newLiveRoots(2)
	ctx := context.Background()
	if err := l.acquire(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := l.acquire(ctx, 2); err != nil {
		t.Fatal(err)
	}
	// Third root must wait until a slot frees.
	acquired := make(chan struct{})
	go func() {
		if l.acquire(ctx, 3) == nil {
			close(acquired)
		}
	}()
	select {
	case <-acquired:
		t.Fatal("third root acquired past the cap")
	case <-time.After(50 * time.Millisecond):
	}
	l.release(1)
	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("third root did not acquire after release")
	}
}

// Waiting for a slot must respect context cancellation.
func TestLiveRootsAcquireHonoursContext(t *testing.T) {
	l := newLiveRoots(1)
	_ = l.acquire(context.Background(), 1)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := l.acquire(ctx, 2); err == nil {
		t.Fatal("expected a context error while the cap is full")
	}
}

// Releasing a root that holds nothing must not corrupt the count (it is called
// from deferred cleanup paths that may run twice).
func TestLiveRootsReleaseIsIdempotent(t *testing.T) {
	l := newLiveRoots(2)
	_ = l.acquire(context.Background(), 5)
	l.release(5)
	l.release(5)
	l.release(99)
	if got := l.inUse(); got != 0 {
		t.Fatalf("inUse = %d, want 0", got)
	}
	// Slots are still available: the over-release must not have drained them.
	for i := 0; i < 2; i++ {
		if err := l.acquire(context.Background(), int64(100+i)); err != nil {
			t.Fatalf("slot %d unavailable after over-release: %v", i, err)
		}
	}
}

// A nil semaphore is a no-op, so callers do not need a nil guard.
func TestLiveRootsNilIsInert(t *testing.T) {
	var l *liveRoots
	if err := l.acquire(context.Background(), 1); err != nil {
		t.Fatalf("nil acquire: %v", err)
	}
	l.release(1)
	if got := l.inUse(); got != 0 {
		t.Fatalf("inUse = %d", got)
	}
}

func TestLogSlotWaitReportsOutcomeWithoutRawErrors(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	for _, tt := range []struct {
		err   error
		state string
	}{
		{fmt.Errorf("private detail: %w", context.Canceled), "canceled"},
		{context.DeadlineExceeded, "deadline_exceeded"},
		{fmt.Errorf("private detail"), "failed"},
	} {
		output.Reset()
		finish := logSlotWait(42, 7, "child")
		finish(tt.err)
		lines := output.String()
		prefix := "[conversation-queue] conversation=42 root=7 slot=child state="
		if !strings.Contains(lines, prefix+tt.state+" wait_ms=") {
			t.Errorf("missing outcome %q", tt.state)
		}
		if strings.Contains(lines, "private detail") {
			t.Error("queue log exposed the raw error")
		}
	}
	output.Reset()
	finish := logSlotWait(42, 7, "child")
	finish(nil)
	if output.Len() != 0 {
		t.Error("immediate slot admission should not emit queue logs")
	}
}

func BenchmarkWaveLoop(b *testing.B) {
	for i := 0; i < b.N; i++ {
		var wg sync.WaitGroup
		for j := 0; j < delegationWaveWidth; j++ {
			wg.Add(1)
			go func() { defer wg.Done() }()
		}
		wg.Wait()
	}
}

var _ = fmt.Sprintf
