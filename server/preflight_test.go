package server

import (
	"strings"
	"testing"
)

func TestCTFPreflightTriggersOnMissingMaterial(t *testing.T) {
	// bare attachment message: no challenge text, no flag format, no explicit target
	blk := ctfPreflight(nil, "看这个", 1)
	if blk == "" {
		t.Fatal("short message should still get a baseline block")
	}
	for _, want := range []string{"框架预检", "直接开工", "假设"} {
		if !strings.Contains(blk, want) {
			t.Errorf("preflight missing %q", want)
		}
	}
}

// Missing material must not become a question: the whole point of this revision
// is that a bare attachment starts the run instead of stalling it.
func TestCTFPreflightNeverAsksAQuestion(t *testing.T) {
	for _, msg := range []string{"看这个", "帮我看看", ""} {
		blk := ctfPreflight(nil, msg, 1)
		if strings.Contains(blk, "向用户索要") || strings.Contains(blk, "立即用**一句话**向用户") {
			t.Errorf("preflight must not instruct asking the user; msg=%q:\n%s", msg, blk)
		}
		if !strings.Contains(blk, "不要因为它们停下来等输入") {
			t.Errorf("preflight must state the run continues; msg=%q", msg)
		}
	}
}

// A missing flag format defaults to the generic shape rather than blocking.
func TestCTFPreflightDefaultsFlagFormat(t *testing.T) {
	blk := ctfPreflight(nil, "分析一下附件里的东西", 1)
	if !strings.Contains(blk, "flag{...}") {
		t.Errorf("missing flag format must default to the generic shape:\n%s", blk)
	}
}

// The preflight must forbid looking up public writeups: solving is the job, and
// a writeup hit turns the agent into a rubber stamp for a stranger's thesis.
func TestCTFPreflightForbidsPublicWriteups(t *testing.T) {
	blk := ctfPreflight(nil, "看这个", 1)
	for _, want := range []string{"禁止", "题解", "WP"} {
		if !strings.Contains(blk, want) {
			t.Errorf("preflight must forbid public writeups, missing %q in:\n%s", want, blk)
		}
	}
	if strings.Contains(blk, "web_search") {
		t.Error("preflight must not demand a web_search of the challenge (that is the writeup-hunting path)")
	}
}

func TestCTFPreflightSilentWhenComplete(t *testing.T) {
	full := "题目：远航星频率观测终端。附件 clip.mp4 是观测影像，已知 flag 格式 flag{xxxx}，" +
		"目标服务 http://1.2.3.4:8080 ，请解出 flag。"
	if blk := ctfPreflight(nil, full, 0); blk != "" {
		t.Errorf("complete input should not trigger preflight, got: %s", blk)
	}
}

func TestHasFlagShape(t *testing.T) {
	yes := []string{"flag{abc}", "DASCTF{x}", "qwb{1}", "flag格式: xxx", "flag 为 xxx"}
	no := []string{"看这个", "flag", "{}", "x{y"}
	for _, s := range yes {
		if !hasFlagShape(strings.ToLower(s)) {
			t.Errorf("hasFlagShape(%q) = false", s)
		}
	}
	for _, s := range no {
		if hasFlagShape(strings.ToLower(s)) {
			t.Errorf("hasFlagShape(%q) = true", s)
		}
	}
}

func TestLooksLikeHostPort(t *testing.T) {
	yes := []string{"nc 1.2.3.4 8080", "服务在 10.0.0.1:8080", "nc.exe host 9999"}
	for _, s := range yes {
		if !looksLikeHostPort(strings.ToLower(s)) {
			t.Errorf("looksLikeHostPort(%q) = false", s)
		}
	}
	if looksLikeHostPort("nothing here") {
		t.Error("plain text matched host:port")
	}
}

func TestIsCTFSolverRole(t *testing.T) {
	for _, k := range []string{"triage", "command", "solver"} {
		if !isCTFSolverRole(k) {
			t.Errorf("%s should be a CTF role", k)
		}
	}
	for _, k := range []string{"writeup", "personal", "auto", ""} {
		if isCTFSolverRole(k) {
			t.Errorf("%s must not be treated as a solving role", k)
		}
	}
}
