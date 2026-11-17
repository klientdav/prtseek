package server

import "time"

// Child-run wall-clock budgets (架构层).
//
// A delegated child is an independent run, so it gets its own budget rather than
// whatever remains of its parent's. These are the DEFAULT and CEILING used when an
// agent row does not specify one (or specifies something absurd); the per-agent
// `run_seconds` column still wins inside the range.
//
// Why these numbers. The previous pair was 20 minutes with a 30-minute clamp, and
// it cut real work short: in one session 4 of 5 children ended with
// `delegation_budget` at exactly 20m0s — one mid-`analyze_media`, another between
// `mkdir` and its next command. Their observations survived in the activity log,
// but their parent received an abort instead of a result.
//
// Across this install, 52 sessions ran longer than 20 minutes and 9 longer than 30.
// A hard challenge that a solver is genuinely making progress on needs more time
// than that, so the default sits above the range real work occupies instead of
// inside it. The ceiling still exists — an unbounded child can burn a whole
// afternoon on a wrong hypothesis — but it is now 60 minutes, which is long enough
// that hitting it means something is wrong rather than that the work was hard.
const (
	defaultChildBudget = 40 * time.Minute
	maxChildBudget     = 60 * time.Minute
)
