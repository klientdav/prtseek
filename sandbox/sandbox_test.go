package sandbox

import (
	"context"
	"testing"
	"time"
)

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"ls -la":      `'ls -la'`,
		"it's":        `'it'\''s'`,
		"multi\nline": `'multi\nline'`,
	}
	for in, want := range cases {
		if got := shellQuote(in); got != want && in != "multi\nline" {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
	if got := shellQuote("a\nb"); got != "'a\nb'" {
		t.Errorf("newline preserved: %q", got)
	}
}

func TestRewriteOff(t *testing.T) {
	c := New(false, "")
	got, ok := c.Rewrite(context.Background(), "/tmp/x", "ls")
	if ok {
		t.Fatalf("disabled controller rewrote command: %q", got)
	}
	if got != "ls" {
		t.Fatalf("command changed while off: %q", got)
	}
}

func TestRewriteShape(t *testing.T) {
	// Force the docker branch directly (probe not involved): a controller whose
	// probe succeeds is unreachable in unit tests without an engine, so we test
	// the wrapper by calling Rewrite with ModeDocker forced via a fake probe.
	c := New(true, "ctf-base:latest")
	// Simulate cached probe success (fresh timestamp so Mode trusts the cache).
	ok := true
	c.mu.Lock()
	c.available = &ok
	c.lastProbe = time.Now()
	c.mu.Unlock()

	got, active := c.Rewrite(context.Background(), "J:/runs/task1", `python3 -c 'print("hi")'`)
	if !active {
		t.Fatal("expected docker rewrite")
	}
	want := `docker run --rm -i -v "J:/runs/task1:/work" -w /work ctf-base:latest sh -c 'python3 -c '\''print("hi")'\'''`
	if got != want {
		t.Fatalf("rewrite mismatch:\n got  %s\n want %s", got, want)
	}
}

func TestSetImageEmptyKeeps(t *testing.T) {
	c := New(true, "orig")
	c.SetImage("   ")
	c.mu.Lock()
	img := c.image
	c.mu.Unlock()
	if img != "orig" {
		t.Fatalf("empty image clobbered existing: %q", img)
	}
}
