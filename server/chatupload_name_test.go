package server

import "testing"

// Uploaded filenames are normalised so the on-disk name is shell-safe, while the
// original stays visible in the UI card. A name like "logd_315a (1).zip" used to
// break every command the agent built around it.
func TestShellSafeName(t *testing.T) {
	cases := map[string]string{
		"logd_315a (1).zip": "logd_315a__1_.zip",
		"a b&c.bin":         "a_b_c.bin",
		"题目 附件.zip":         "题目_附件.zip",
		"...":               "upload",
		"ok-file_v2.tar.gz": "ok-file_v2.tar.gz",
	}
	for in, want := range cases {
		if got := shellSafeName(in); got != want {
			t.Errorf("shellSafeName(%q) = %q, want %q", in, got, want)
		}
	}
}
