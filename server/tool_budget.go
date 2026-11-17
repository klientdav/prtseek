package server

// Tool-schema budget wiring (架构层): lets the operator trade eager tool schemas
// for a deferred catalogue, without rebuilding the agent on every change.

import (
	"strconv"
	"strings"
)

// defaultToolBudget is the eager schema budget in tokens for CTF runs.
//
// Measured on this build: the eager floor (Bash/Read/Write + the four decision
// tools) is 1741 tokens for 7 tools; the deferrable remainder is 1041 tokens for 5
// tools. A budget of 1800 therefore keeps the floor eager and moves everything
// else into the catalogue — the tool overhead drops from 3842 to 1741 tokens, and
// the agent can still reach every deferred tool on demand.
//
// Set the setting to 0 to disable deferral entirely (send every schema).
const defaultToolBudget = 1800

// toolBudget reads the configured budget (tokens). Unset → defaultToolBudget;
// explicitly 0 → 0 (deferral off).
func (s *Server) toolBudget() int {
	if s.m.pg == nil {
		return defaultToolBudget
	}
	v, ok, err := s.m.pg.GetSetting(settingToolBudget)
	if err != nil || !ok || strings.TrimSpace(v) == "" {
		return defaultToolBudget
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return defaultToolBudget
	}
	return n
}
