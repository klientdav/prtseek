package vision

import (
	"context"
	"strings"
	"testing"
)

func TestSupported(t *testing.T) {
	for _, p := range []string{"a.png", "b.JPG", "c.jpeg", "d.webp", "e.bmp", "f.tiff"} {
		if !Supported(p) {
			t.Errorf("Supported(%q) = false", p)
		}
	}
	for _, p := range []string{"a.pdf", "b.mp4", "c.txt", "noext"} {
		if Supported(p) {
			t.Errorf("Supported(%q) = true", p)
		}
	}
}

func TestSupportedVideo(t *testing.T) {
	for _, p := range []string{"a.mp4", "b.MKV", "c.mov", "d.webm"} {
		if !SupportedVideo(p) {
			t.Errorf("SupportedVideo(%q) = false", p)
		}
	}
	if SupportedVideo("a.png") {
		t.Error("png must not be a video")
	}
}

func TestAnalyzeRejects(t *testing.T) {
	ctx := context.Background()
	img := Image{MIME: "image/png", Data: []byte("x")}

	if _, err := Analyze(ctx, Config{Model: "m", APIKey: "k"}, nil, "q"); err == nil {
		t.Error("no images should error")
	}
	if _, err := Analyze(ctx, Config{Model: "m", APIKey: "k"}, []Image{img}, "  "); err == nil {
		t.Error("empty question should error")
	}
	if _, err := Analyze(ctx, Config{Model: "m"}, []Image{img}, "q"); err == nil {
		t.Error("empty key should error")
	}
	if _, err := Analyze(ctx, Config{APIKey: "k"}, []Image{img}, "q"); err == nil {
		t.Error("empty model should error")
	}
	if _, err := Analyze(ctx, Config{Format: "bogus", Model: "m", APIKey: "k"}, []Image{img}, "q"); err == nil {
		t.Error("unknown format should error")
	}
}

func TestBaseURL(t *testing.T) {
	cases := []struct{ in, def, want string }{
		{"", "https://api.openai.com/v1", "https://api.openai.com/v1"},
		{"https://gw.example.com/v1/", "x", "https://gw.example.com/v1"},
		{"  https://gw.example.com/v1  ", "x", "https://gw.example.com/v1"},
	}
	for _, c := range cases {
		cfg := Config{BaseURL: c.in}
		if got := cfg.baseURL(c.def); got != c.want {
			t.Errorf("baseURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestFindFFmpegEnvOverride(t *testing.T) {
	t.Setenv(FFmpegPathEnv, "/custom/ffmpeg")
	if got := FindFFmpeg(); got != "/custom/ffmpeg" {
		t.Errorf("FindFFmpeg() = %q, want env value", got)
	}
}

func TestLoadImageRejectsBadType(t *testing.T) {
	if _, err := LoadImage("nonexistent.pdf"); err == nil {
		t.Error("pdf should be rejected before stat")
	} else if !strings.Contains(err.Error(), "不支持") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("abcdef", 3); got != "abc…" {
		t.Errorf("truncate = %q", got)
	}
	if got := truncate("ab", 10); got != "ab" {
		t.Errorf("truncate short = %q", got)
	}
}
