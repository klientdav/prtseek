package agent

// A run with no step and no time budget still needs SOMETHING that ends it.
//
// Why. `run_seconds` is what stops a stuck run: when it expires, the SDK's
// toolCtx closes and the in-flight tool is interrupted. Removing that budget
// (so a task can run until it is actually finished) removes the only thing that
// notices "this has been thinking for 40 minutes with nothing to show". The
// SDK's own backstops are not a substitute: maxLoopIterations counts TURNS, and
// a turn that never returns from the provider never increments it.
//
// What replaces it. A progress watchdog, not a clock. The run is allowed to take
// as long as it keeps producing tool RESULTS — that is the only observable that
// means work actually happened, and it is exactly the signal the wall clock
// ignores. When `budget` passes with no new tool result, the run is cancelled
// with a named cause so the operator sees "made no progress for N minutes"
// rather than an anonymous deadline.
//
// Deliberately NOT a cap on total runtime. A CTF challenge legitimately takes
// hours; a run grinding on one hypothesis does not, and this separates the two
// without knowing anything about the task.

import (
	"context"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
)

// unproductiveBudget is how long a run may go without a completed tool call
// before it is treated as stuck.
//
// Sized from the measured tail of legitimate single steps: the slowest p99 model
// turn on this install plus a long tool. A single `analyze_media` on video, a
// BKZ run, or an `apt install` can each take several minutes, so the window has
// to clear those comfortably; 20 minutes is roughly 4x the worst observed step
// and still short enough that a genuinely wedged run is caught within one
// sitting.
const unproductiveBudget = 20 * time.Minute

// AbortNoProgress names a watchdog cancellation, so the terminal message says
// what happened instead of surfacing a bare "context canceled".
var AbortNoProgress = Causef("no_progress", "长时间没有产生任何工具结果",
	"本次运行在 %s 内没有完成任何工具调用（模型请求或工具卡住），看门狗已中止本轮。"+
		"这不是步数或时长预算：只要持续有工具结果返回，本轮可以一直跑下去。", unproductiveBudget)

// withUnproductiveWatchdog returns a context that is cancelled with
// AbortNoProgress when no progress is reported for `budget`. The returned func
// stops the watchdog and releases it.
//
// Progress is reported through the context value (see progressReporter) so the
// emit callback the agent already receives stays a plain func(db.Activity).
func withUnproductiveWatchdog(parent context.Context, budget time.Duration) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	w := &progressWatch{budget: budget, cancel: cancel, done: make(chan struct{})}
	ctx = context.WithValue(ctx, progressWatchKey{}, w)
	go w.run()
	return ctx, w.stop
}

type progressWatchKey struct{}

// progressWatch fires AbortNoProgress when no tool result arrives within budget.
type progressWatch struct {
	budget time.Duration
	cancel context.CancelCauseFunc
	once   sync.Once
	done   chan struct{}

	mu   sync.Mutex
	last time.Time
}

func (w *progressWatch) run() {
	w.mu.Lock()
	w.last = time.Now()
	w.mu.Unlock()
	// Check at a fraction of the budget so a stall is caught close to the line
	// rather than up to a full window late.
	tick := w.budget / 8
	if tick < time.Second {
		tick = time.Second
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-t.C:
			w.mu.Lock()
			idle := time.Since(w.last)
			w.mu.Unlock()
			if idle >= w.budget {
				w.cancel(AbortNoProgress)
				return
			}
		}
	}
}

// progress records that the run did something observable.
func (w *progressWatch) progress() {
	w.mu.Lock()
	w.last = time.Now()
	w.mu.Unlock()
}

func (w *progressWatch) stop() {
	w.once.Do(func() { close(w.done) })
}

// progressReporter returns a wrapper around emit that keeps the watchdog alive.
//
// A completed tool result is the progress signal, not a tool START: a tool that
// is called and never returns is precisely the failure this catches. Thinking
// and usage frames are ignored for the same reason — a wedged provider can emit
// either without making progress.
func progressReporter(ctx context.Context, emit func(db.Activity)) func(db.Activity) {
	w, _ := ctx.Value(progressWatchKey{}).(*progressWatch)
	if w == nil || emit == nil {
		return emit
	}
	return func(a db.Activity) {
		if a.Kind == "tool_result" && !a.IsError {
			w.progress()
		}
		emit(a)
	}
}
