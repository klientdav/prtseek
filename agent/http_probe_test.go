package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A probe sweep must characterise a target in one call and stay compact.
func TestHTTPProbeSweep(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "test-server/1.0")
		w.Header().Set("X-Powered-By", "PHP/8.1")
		switch r.URL.Path {
		case "/", "/index.html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html><body>welcome</body></html>"))
		case "/robots.txt":
			_, _ = w.Write([]byte("Disallow: /secret-admin\n"))
		case "/favicon.ico":
			_, _ = w.Write([]byte("\x00\x00\x01\x00fake-icon"))
		case "/flag.txt":
			_, _ = w.Write([]byte("flag{probe_found_it}"))
		case "/admin/":
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	in, _ := json.Marshal(map[string]any{"url": srv.URL, "with_body": true})
	res, err := tNewHTTPProbe().Call(context.Background(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("tool error: %s", res.Flatten())
	}
	out := res.Flatten()

	// The root's fingerprint must be captured.
	for _, want := range []string{"test-server/1.0", "PHP/8.1"} {
		if !strings.Contains(out, want) {
			t.Errorf("root fingerprint missing %q", want)
		}
	}
	// A found flag body must come back.
	if !strings.Contains(out, "flag{probe_found_it}") {
		t.Errorf("flag.txt body not returned")
	}
	// 403 must be distinguishable from 404.
	if !strings.Contains(out, `"status":403`) {
		t.Errorf("403 for /admin/ not reported: %.600s", out)
	}
	// favicon hash must be present for fingerprinting.
	if !strings.Contains(out, "favicon_sha256") {
		t.Errorf("favicon hash missing")
	}
	// Compact: 26 probes must not dump whole pages.
	if len(out) > 8000 {
		t.Errorf("probe output too large: %d chars", len(out))
	}
}

func TestHTTPProbeCustomPaths(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	in, _ := json.Marshal(map[string]any{"url": srv.URL, "paths": "/a,/b"})
	res, _ := tNewHTTPProbe().Call(context.Background(), in, nil)
	if res.IsError {
		t.Fatalf("%s", res.Flatten())
	}
	// https note: only the custom paths plus the root characterisation request.
	hasA, hasB := false, false
	for _, p := range seen {
		if p == "/a" {
			hasA = true
		}
		if p == "/b" {
			hasB = true
		}
		if p == "/robots.txt" {
			t.Error("custom paths must replace the default list")
		}
	}
	if !hasA || !hasB {
		t.Errorf("custom paths not requested: %v", seen)
	}
}

func TestHTTPProbeRejectsBadScheme(t *testing.T) {
	for _, u := range []string{"ftp://x", "example.com", ""} {
		in, _ := json.Marshal(map[string]any{"url": u})
		res, _ := tNewHTTPProbe().Call(context.Background(), in, nil)
		if !res.IsError {
			t.Errorf("url %q should be rejected", u)
		}
	}
}

// An unreachable host must return a compact error, not hang or dump a stack.
func TestHTTPProbeUnreachable(t *testing.T) {
	in, _ := json.Marshal(map[string]any{"url": "http://127.0.0.1:1", "paths": "/"})
	res, _ := tNewHTTPProbe().Call(context.Background(), in, nil)
	if res.IsError {
		t.Fatalf("connection failure should be reported inside the result, not as a tool error: %s", res.Flatten())
	}
	if len(res.Flatten()) > 4000 {
		t.Errorf("unreachable target produced too much output: %d", len(res.Flatten()))
	}
}

func TestLooksInteresting(t *testing.T) {
	for _, p := range []string{"/", "/robots.txt", "/.git/config", "/flag"} {
		if !looksInteresting(p) {
			t.Errorf("%s should fetch a body", p)
		}
	}
	for _, p := range []string{"/actuator", "/v2/api-docs"} {
		if looksInteresting(p) {
			t.Errorf("%s should not fetch a body by default", p)
		}
	}
}
