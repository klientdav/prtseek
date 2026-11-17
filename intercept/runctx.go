package intercept

import "context"

// Run-context values the engine sets once per run and the advisor brief reads.
//
// These live here rather than in agent because they are runtime facts about the
// run, not about any one tool: the objective (what the run is trying to do) and
// the session key (whose budget the advisor consult is charged to).

const runObjectiveKey ctxKey = 10
const runSessionKey ctxKey = 11
const runRoleKey ctxKey = 12

// WithRunBrief attaches the run's objective / role / session key.
func WithRunBrief(ctx context.Context, objective, role, sessionKey string) context.Context {
	if objective != "" {
		ctx = context.WithValue(ctx, runObjectiveKey, objective)
	}
	if role != "" {
		ctx = context.WithValue(ctx, runRoleKey, role)
	}
	if sessionKey != "" {
		ctx = context.WithValue(ctx, runSessionKey, sessionKey)
	}
	return ctx
}

// ObjectiveFromContext returns the run's stated objective ("" if unset).
func ObjectiveFromContext(ctx context.Context) string {
	v, _ := ctx.Value(runObjectiveKey).(string)
	return v
}

// RoleFromContext returns the agent key driving the run ("" if unset).
func RoleFromContext(ctx context.Context) string {
	v, _ := ctx.Value(runRoleKey).(string)
	return v
}

// SessionKeyFromContext returns the run's session key ("" if unset).
func SessionKeyFromContext(ctx context.Context) string {
	v, _ := ctx.Value(runSessionKey).(string)
	return v
}
