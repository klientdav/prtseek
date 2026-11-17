// Package sandbox implements the Docker-execution channel for worker Bash calls
// (安全底座①): when enabled and the Docker engine is reachable, every worker
// Bash command is rewritten to run inside a disposable container that mounts
// the run's working directory, so untrusted challenge attachments never touch
// the host directly. When Docker is unavailable the sandbox degrades to a
// no-op and commands run unchanged (current behavior).
//
// Rewriting happens in the Guard's PreToolUse hook via hook.Result.UpdatedInput,
// which the SDK applies before the tool executes — no SDK changes needed.
package sandbox

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Mode reports the sandbox channel's current runtime state.
type Mode string

const (
	ModeOff      Mode = "off"      // setting disabled
	ModeDocker   Mode = "docker"   // rewriting active
	ModeFallback Mode = "fallback" // enabled but engine unreachable → passthrough
)

// Controller decides whether Bash calls run in Docker and builds the
// rewritten command. One per process; safe for concurrent use.
type Controller struct {
	mu        sync.Mutex
	enabled   bool
	image     string
	available *bool // nil = never probed; cached probe result
	lastProbe time.Time
}

// DefaultImage is the sandbox image used when none is configured. It carries
// the common CTF toolchain (python3/pwntools, curl, gdb, binwalk); any image
// referenced by an attachment-specific script should be set via the settings
// API (worker_sandbox_image).
const DefaultImage = "python:3.12-slim"

// Setting keys, read/written through db settings by the server wiring.
const (
	SettingEnabled = "worker_sandbox_enabled"
	SettingImage   = "worker_sandbox_image"
)

const probeTTL = 30 * time.Second

// New builds a controller. enabled mirrors the worker_sandbox_enabled setting
// and is re-read per call by the server resolver; image falls back to DefaultImage.
func New(enabled bool, image string) *Controller {
	if strings.TrimSpace(image) == "" {
		image = DefaultImage
	}
	return &Controller{enabled: enabled, image: image}
}

// SetEnabled flips the switch (settings toggle takes effect without rebuild).
func (c *Controller) SetEnabled(v bool) { c.mu.Lock(); c.enabled = v; c.mu.Unlock() }

// SetImage swaps the sandbox image ("" keeps the previous value).
func (c *Controller) SetImage(v string) {
	v = strings.TrimSpace(v)
	if v == "" {
		return
	}
	c.mu.Lock(); c.image = v; c.mu.Unlock()
}

// Enabled reports the current switch state.
func (c *Controller) Enabled() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.enabled }

// probe runs the cheapest possible engine check and caches it for probeTTL.
func (c *Controller) probe(ctx context.Context) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ok := exec.CommandContext(probeCtx, "docker", "info").Run() == nil
	c.mu.Lock()
	c.available = &ok
	c.lastProbe = time.Now()
	c.mu.Unlock()
	return ok
}

// Mode reports what the next Bash call would do.
func (c *Controller) Mode(ctx context.Context) Mode {
	if !c.Enabled() {
		return ModeOff
	}
	c.mu.Lock()
	cached, at := c.available, c.lastProbe
	c.mu.Unlock()
	if cached != nil && time.Since(at) < probeTTL {
		if *cached {
			return ModeDocker
		}
		return ModeFallback
	}
	if c.probe(ctx) {
		return ModeDocker
	}
	return ModeFallback
}

// Rewrite wraps one Bash command into `docker run --rm … sh -c "<cmd>"` when
// sandboxing is active. ok=false means run unchanged (off or engine down).
//
// The container mounts the run's working directory at /work (matching the
// mount convention of prtseek's own Dockerfile: paths inside and outside the
// container stay readable for artifact output) and runs with no extra
// privileges. Network stays open — CTF tasks legitimately need to reach
// remote challenge servers; egress policy is the proxy's job (安全底座②),
// not the sandbox's.
func (c *Controller) Rewrite(ctx context.Context, workingDir, command string) (string, bool) {
	if c.Mode(ctx) != ModeDocker {
		return command, false
	}
	c.mu.Lock()
	image := c.image
	c.mu.Unlock()

	// Mount the run directory. On Windows the Docker Desktop path translation
	// (J:\… → //j/…) is handled by the CLI itself, so the native path passes
	// through unchanged; forward slashes are equivalent for the -v parser.
	mount := filepath.ToSlash(workingDir)
	if mount == "" {
		mount = "."
	}
	wrapped := fmt.Sprintf(
		`docker run --rm -i -v "%s:/work" -w /work %s sh -c %s`,
		mount, image, shellQuote(command),
	)
	return wrapped, true
}

// shellQuote single-quotes s for POSIX sh. Commands arrive as a single string
// the worker authored; quoting keeps it one argv element of sh -c.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
