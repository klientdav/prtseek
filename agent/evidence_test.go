package agent

import (
	"testing"
)

func TestLooksLikeVerdictRejectsConclusions(t *testing.T) {
	// A conclusion has neither an answer literal nor anything re-checkable, and
	// neither does its refs (an empty refs string is already rejected upstream).
	conclusions := []string{
		"这是 UE 打包的 Android 题",
		"flag 在 xx 里",
		"我已经解出来了",
		"所以应该用 z3 解",
		"结论：这是一个标识型题目",
		"我判断 flag 就是那个字符串",
	}
	for _, c := range conclusions {
		if !looksLikeVerdict(c, "") {
			t.Errorf("looksLikeVerdict(%q) = false, want true (it is a conclusion)", c)
		}
	}
}

func TestLooksLikeVerdictRejectsFlagLiteralEvenWithRefs(t *testing.T) {
	// A flag on the shared board stops every downstream agent from looking.
	for _, c := range []string{"flag{abc123}", "DASCTF{deadbeef}"} {
		if !looksLikeVerdict(c, "见 /tmp/out.txt") {
			t.Errorf("a flag literal must be rejected even with refs: %q", c)
		}
	}
}

func TestLooksLikeVerdictAcceptsObservations(t *testing.T) {
	observations := []string{
		"p.bin 以 4F 5E 12 A0 开头，size=1048576",
		"GET /api/ver 返回 {\"build\":\"1.7.2\"}，响应头 X-Powered-By: PHP/8.1",
		"第 1432 帧画面右上角是 6 位数字 482913",
		"CRC 表在 0x8049a20，与 CRC-32/MPEG-2 多项式吻合（3 组样本验证）",
		"strings 命中 /Game/UI/WBP_FlagPanel 与 libUE4.so",
		"app 崩溃在 0x4012ab，RIP 可控偏移 72",
		// a measurement that happens to read like a conclusion but carries data
		"所以可以推断 CRC 表在 0x8049a20",
	}
	for _, o := range observations {
		if looksLikeVerdict(o, "") {
			t.Errorf("looksLikeVerdict(%q) = true, want false (it is an observation)", o)
		}
	}
}

func TestLooksLikeVerdictProseClaimWithCheckableRefs(t *testing.T) {
	// Plain prose as the claim is acceptable when refs pin it to something a peer
	// can go and re-measure — that is the whole function of refs.
	claim := "程序在解析输入后崩了"
	refs := "cd /work && gdb -batch -ex run -ex bt ./fw_a < crash.txt  →  0x4012ab"
	if looksLikeVerdict(claim, refs) {
		t.Error("a prose claim backed by a concrete re-check command must be accepted")
	}
}

func TestHasFlagLiteral(t *testing.T) {
	yes := []string{"flag{abc}", "dasctf{x}", "qwb{1}"}
	no := []string{"{}", "{abc}", "x{y", "no braces here"}
	for _, s := range yes {
		if !hasFlagLiteral(s) {
			t.Errorf("hasFlagLiteral(%q) = false", s)
		}
	}
	for _, s := range no {
		if hasFlagLiteral(s) {
			t.Errorf("hasFlagLiteral(%q) = true", s)
		}
	}
}

func TestHasConcreteData(t *testing.T) {
	if !hasConcreteData("offset 0x4012ab") {
		t.Error("hex offset should count as data")
	}
	if !hasConcreteData("/path/to/file.bin") {
		t.Error("a path should count as data")
	}
	if hasConcreteData("this is just prose") {
		t.Error("plain prose has no data")
	}
}
