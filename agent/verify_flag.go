package agent

// verify_flag: explicit local CTF-flag validation (ported from apagent 0.3.15,
// the upstream this project forked from). Seeing a flag-shaped string is a
// candidate, not a confirmation — this tool gates prove_goal on flags:
// (1) format check against the general "prefix{...}" shape (any competition
// prefix — flag/ctf/DASCTF/qwb/…), (2) exact match against a known flag
// literal found in the task's goal nodes or origin facts (when the challenge
// text embedded one). The decision is written back as an auditable fact.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

func (t *ToolSet) verifyFlag() actool.CoreTool {
	return writeTool("verify_flag",
		"【CTF flag 校验】把一个 flag 候选做显式本地校验，返回 verified（是否与题目已知 flag 全等）、format_ok（形状是否符合 prefix{...}）、status（verified / candidate / invalid）。**没有已知 flag 时 format_ok 只能证明「长得像 flag」——status 是 candidate，不是 verified。** 候选不等于答案；把得到候选的方式写在 source。⚠️禁止对同一解题结果批量枚举大小写/分隔符变体，也禁止在不同题目之间复用同一个猜出来的 flag。",
		obj(map[string]any{
			"flag":   str("flag 候选（完整字符串，含花括号）"),
			"source": str("这个候选从哪来（一句话：什么命令/什么解法得到的）"),
		}, "flag"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Flag   string `json:"flag"`
				Source string `json:"source"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			flag := strings.TrimSpace(a.Flag)
			if flag == "" {
				return actool.Errorf("flag 不能为空"), nil
			}
			if len(flag) > 512 {
				return jsonResult(map[string]any{
					"verified": false, "format_ok": false, "status": "invalid", "flag": flag,
					"reason": "候选长度超过 512，几乎不可能是 flag，请检查是否把整段输出当成了 flag",
					"note":   "status=invalid：这不是 flag，回到证据链",
				})
			}
			// (1) format check: general "prefix{body}" shape — prefix is word chars
			// (covers flag/ctf/DASCTF/比赛名等任意平台前缀), body is non-empty with
			// no braces/newlines. A whitelist is hopeless: competitions invent new
			// prefixes constantly, so shape is the only stable local rule.
			open := strings.Index(flag, "{")
			formatOK := open > 0 &&
				open < len(flag)-2 && // at least one body char between { and }
				strings.HasSuffix(flag, "}") &&
				!strings.ContainsAny(flag, "\r\n") &&
				strings.Count(flag, "{") == 1 && strings.Count(flag, "}") == 1 &&
				allWordChars(flag[:open])

			// (2) exact match against a known flag literal from the task's goal
			// nodes, falling back to origin facts. Placeholder formats like
			// flag{...} (from a UI hint field) are NOT known flags — skipped.
			expected := ""
			if t.ts != nil {
				if goals, err := t.ts.ListByKind(db.KindGoal, 100); err == nil {
					for _, g := range goals {
						expected = extractFlagFromText(string(g.Payload))
						if expected != "" {
							break
						}
					}
				}
				if expected == "" {
					if roots, err := t.ts.ListByKind(db.KindFact, 50); err == nil {
						for _, f := range roots {
							if f.State == db.StateOrigin {
								expected = extractFlagFromText(string(f.Payload))
								if expected != "" {
									break
								}
							}
						}
					}
				}
			}
			if isFlagPlaceholder(expected) {
				expected = ""
			}

			// 三种结果必须分开（架构层）。
			//
			// 修的是这个：任务里没有已知 flag 时，任何「形状对」的字符串一律返回
			// verified=true。引擎的解出闸门正是 key 在这个字段上，于是模型猜一个
			// "flag{e4c3d1d0-…}" 就立刻停手，并把这个猜测提交给三道不同的题——
			// 本机活动库里能直接看到。格式只是「形状像」，不是「答案对」，所以它
			// 现在只对应 candidate，运行继续。
			verified := false
			status := "invalid"
			reason := ""
			switch {
			case !formatOK:
				reason = "格式不符合 CTF flag 形状（应为 prefix{...}：前缀为字母数字/下划线，正文非空、无换行、无多余花括号）"
			case expected != "" && flag == expected:
				verified, status = true, "verified"
				reason = "与题目给出的已知 flag 完全一致"
			case expected != "":
				status = "candidate"
				reason = "与题目给出的已知 flag 不一致（题目已知 flag 为 " + expected + "）；说明本次解题还有缺口，回去继续解，不要猜变体"
			default:
				status = "candidate"
				reason = "格式校验通过；题目未给出已知 flag，无法做全等比对。**这只是候选**：请在原路径上独立复现一次取得相同字符串，或提交平台由判定决定；不要据此宣布解出"
			}

			// Write the decision back as an auditable fact chained to the owner
			// node (worker: its intent) when one is set.
			if t.ts != nil {
				verdict := "rejected"
				if verified {
					verdict = "verified"
				} else if status == "candidate" {
					verdict = "candidate"
				}
				summary := fmt.Sprintf("flag 候选验证 %s：%s", map[bool]string{true: "通过", false: "未通过"}[verified], flag)
				if a.Source != "" {
					summary += "（来源：" + a.Source + "）"
				}
				payload := map[string]any{
					"summary":    summary,
					"detail":     fmt.Sprintf("候选=%s\n格式校验=%v\n已知flag比对=%s\n结论=%s", flag, formatOK, reason, verdict),
					"evidence":   "verify_flag: " + reason,
					"confidence": "observed",
				}
				if id, err := t.ts.AddNode(db.KindFact, payload, 5, "confirmed", t.worker, nil); err == nil && t.ownerNode > 0 {
					_ = t.ts.Link(t.ownerNode, db.RelYields, id)
				}
				t.writes.Facts++
			}
			note := "verified=false：不得用此候选证明目标达成"
			switch status {
			case "verified":
				note = "verified=true：与已知 flag 全等，可以收尾"
			case "candidate":
				note = "status=candidate：形状对但未被证实。继续沿证据链推进或提交平台判定——不要停在这里，也不要换变体碰运气"
			}
			return jsonResult(map[string]any{
				"verified":  verified,
				"format_ok": formatOK,
				"status":    status,
				"reason":    reason,
				"flag":      flag,
				"note":      note,
			})
		})
}

// tNewFlagVerifier builds the verify_flag tool without a per-task ToolSet
// (chat sessions have no exploration store — format-only checking; goal/fact
// comparison activates in task runs where t.ts is set).
func tNewFlagVerifier() actool.CoreTool {
	t := &ToolSet{}
	return t.verifyFlag()
}

// text (goal payload JSON / origin fact). Placeholder bodies ("...", "xxx",
// "…") are skipped — a UI hint like "格式 flag{...}" must never be treated as
// extractFlagFromText pulls the first flag-shaped literal out of arbitrary
// text (goal payload JSON / origin fact). Placeholder bodies ("...", "xxx",
// "…") are skipped — a UI hint like "格式 flag{...}" must never be treated as
// a known answer. Returns "" when no real flag literal is present.
//
// The shape is a general [word]{body} scan, NOT a fixed prefix list: known
// competition prefixes are open-ended (DASCTF, QWB, SUCTF, next month's new
// cup…), and a list both misses new prefixes and lets a shorter prefix inside
// a longer one (the "ctf{" in "DASCTF{") slice out a mangled candidate.
// ExtractFlagFromText exposes the flag scanner to the host (delegation hands a
// child's flag back to its parent without making the parent parse prose).
func ExtractFlagFromText(text string) string { return extractFlagFromText(text) }

func extractFlagFromText(text string) string {
	for start := 0; start < len(text); start++ {
		open := strings.Index(text[start:], "{")
		if open < 0 {
			return ""
		}
		at := start + open
		// prefix = the run of word chars immediately before '{'
		p := at
		for p > 0 && isWordByte(text[p-1]) {
			p--
		}
		if p < at { // non-empty prefix
			end := strings.Index(text[at:], "}")
			if end >= 0 && end <= 200 && !strings.ContainsAny(text[at+1:at+end], "{}\r\n") {
				cand := text[p : at+end+1]
				if !isFlagPlaceholder(cand) {
					return cand
				}
			}
		}
		start = at // advance past this '{' (loop's start++ covers the rest)
	}
	return ""
}

// isWordByte reports whether b is an ASCII letter/digit/underscore.
func isWordByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_'
}

// isFlagPlaceholder reports whether a flag-shaped string is actually a format
// hint rather than a real flag: bodies like "...", "…", "xxx", "xxxx", "XXXX"
// or empty.
func isFlagPlaceholder(flag string) bool {
	open := strings.Index(flag, "{")
	if open < 0 || !strings.HasSuffix(flag, "}") {
		return true
	}
	body := flag[open+1 : len(flag)-1]
	if strings.TrimSpace(body) == "" {
		return true
	}
	lower := strings.ToLower(body)
	switch lower {
	case "...", "…", "xxx", "xxxx", "xxxxx", "your_flag", "your_flag_here", "这里填flag", "示例":
		return true
	}
	// all-same-char bodies (aaa, xxxxx…) are placeholders too.
	if len(lower) > 0 {
		same := true
		for _, r := range lower {
			if r != rune(lower[0]) {
				same = false
				break
			}
		}
		if same && len(lower) <= 6 {
			return true
		}
	}
	return false
}

// allWordChars reports whether every rune is a letter/digit/underscore — the
// allowed flag-prefix alphabet (flag, ctf, DASCTF, SUCTF, …).
func allWordChars(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}
