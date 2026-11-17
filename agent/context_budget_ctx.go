package agent

// ContextBudget carries the context accounting a run was built with, from the
// runner (which knows the system prompt and tool list) to the host (which serves
// it to the context panel).
//
// It is BOTH attached to the context (for anything downstream in the same run)
// and recorded in a process-wide registry keyed by session id (for the HTTP
// handler, which runs outside the agent's context and would otherwise have to
// rebuild the prompt — risking a panel that describes a different prompt than
// the one actually sent).

import (
	"context"
	"sync"
	"time"

	"github.com/Autumn-27/norma/transcript"
)

type contextBudgetKey struct{}

// ContextBudget is the per-run context split, in tokens.
type ContextBudget struct {
	// ModelWindow is the model's configured context window.
	ModelWindow int
	// StaticOverhead is the system prompt + tool schemas, sent on every request
	// and invisible to the compactor.
	StaticOverhead int
	// Effective is the window handed to the compactor after subtracting above.
	Effective int
	// Categories is the static half of the breakdown; message categories are
	// computed from live history by the caller.
	Categories ContextCategories
	// Tools is the per-tool schema cost, largest first.
	Tools []ToolSchemaCost
	// Recorded is when this run assembled its prompt.
	Recorded time.Time
}

// WithContextBudget attaches the run's context accounting.
func WithContextBudget(ctx context.Context, b ContextBudget) context.Context {
	if b.Recorded.IsZero() {
		b.Recorded = time.Now()
	}
	if sid := transcript.SessionIDFrom(ctx); sid != "" {
		budgets.store(sid, b)
	}
	return context.WithValue(ctx, contextBudgetKey{}, b)
}

// ContextBudgetFrom retrieves the run's context accounting from the context.
func ContextBudgetFrom(ctx context.Context) (ContextBudget, bool) {
	b, ok := ctx.Value(contextBudgetKey{}).(ContextBudget)
	return b, ok
}

// RecordedContextBudget returns the last accounting recorded for a session, so
// an HTTP handler can serve the exact numbers the run was built with.
func RecordedContextBudget(sessionID string) (ContextBudget, bool) {
	return budgets.load(sessionID)
}

// budgetRegistry keeps the latest budget per session. Bounded and pruned: these
// are small structs but sessions accumulate over a long-lived server.
type budgetRegistry struct {
	mu    sync.Mutex
	byID  map[string]ContextBudget
	order []string
}

const budgetRegistryCap = 256

var budgets = &budgetRegistry{byID: map[string]ContextBudget{}}

func (r *budgetRegistry) store(sid string, b ContextBudget) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.byID[sid]; !exists {
		r.order = append(r.order, sid)
	}
	r.byID[sid] = b
	for len(r.order) > budgetRegistryCap {
		old := r.order[0]
		r.order = r.order[1:]
		delete(r.byID, old)
	}
}

func (r *budgetRegistry) load(sid string) (ContextBudget, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.byID[sid]
	return b, ok
}
