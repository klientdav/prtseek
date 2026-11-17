package server

import (
	"testing"
	"time"
)

// A child's budget must sit ABOVE the range real work occupies, not inside it.
//
// Measured: with the old 20-minute default, 4 of 5 children in one session died at
// exactly 20m0s with `delegation_budget` — one mid-analyze_media, another between
// mkdir and its next command. Across this install 52 sessions ran past 20 minutes
// and 9 past 30, so the old ceiling was cutting into productive work.
func TestChildBudgetDefaults(t *testing.T) {
	if defaultChildBudget < 30*time.Minute {
		t.Errorf("default child budget %s is below the observed P90 of real work", defaultChildBudget)
	}
	if maxChildBudget <= defaultChildBudget {
		t.Errorf("ceiling %s must be above the default %s, otherwise it is not a ceiling", maxChildBudget, defaultChildBudget)
	}
	// Still bounded: an unbounded child can burn an afternoon on a wrong hypothesis.
	if maxChildBudget > 2*time.Hour {
		t.Errorf("ceiling %s is too large to be a runaway guard", maxChildBudget)
	}
}

// The clamp must honour a per-agent value inside the range, and cap anything above.
func TestChildBudgetClamp(t *testing.T) {
	clamp := func(secs int) time.Duration {
		budget := time.Duration(secs) * time.Second
		if budget <= 0 {
			budget = defaultChildBudget
		}
		if budget > maxChildBudget {
			budget = maxChildBudget
		}
		return budget
	}
	cases := []struct {
		in   int
		want time.Duration
	}{
		{0, defaultChildBudget},  // unset → default
		{1200, 20 * time.Minute}, // explicit short budget honoured
		{2400, 40 * time.Minute}, // the new CTF default
		{7200, maxChildBudget},   // absurd → capped
		{-5, defaultChildBudget}, // invalid → default
	}
	for _, c := range cases {
		if got := clamp(c.in); got != c.want {
			t.Errorf("clamp(%d) = %s, want %s", c.in, got, c.want)
		}
	}
}
