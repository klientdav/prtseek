package server

// Stream-retry wiring for chat/provider construction.
//
// The task roles already had a same-provider stream retry (server/task_llm.go).
// The chat path — where CTF solving runs — had none, so a single mid-stream reset
// from a CDN edge ended the whole run as `model_error`. See
// agent/stream_retry.go for the mechanism and the safety rule.

import "github.com/Autumn-27/artex/agent"

// streamRetryAttemptsFor resolves how many same-provider replays a profile gets.
//
// The profile's own retry setting wins (negative = off, 0 = default); otherwise
// the shared default. Reading it per call means an operator can tighten or disable
// retries per profile without a restart.
func streamRetryAttemptsFor(cfg agent.Config) int {
	if cfg.Retry.StreamAttempts != 0 {
		return max(cfg.Retry.StreamAttempts, 0)
	}
	return agent.DefaultStreamRetryAttempts
}
