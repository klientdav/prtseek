package server

// Entry preflight (架构层): before a CTF turn starts, the FRAMEWORK inspects the
// opening message and records what the operator actually supplied versus what
// the agent will have to infer. This is not a prompt suggestion — it is text the
// framework guarantees is present, so the model starts from a stated baseline
// instead of silently assuming.
//
// Policy (2026-11 revision): this block NEVER gates the start. The operator may
// paste the full statement, or drop a single attachment with no context at all;
// both are valid inputs. Missing material is recorded and worked around, not
// turned into a question that stalls the run. Only two things stop the agent:
// nothing to look at, and no authorization.
//
// Retrieval policy: public writeups are forbidden. Searching for someone else's
// solution is not solving, and a hit actively poisons a run — the agent starts
// confirming another person's thesis instead of deriving its own. Reference
// lookups ARE allowed and named in the block: official format specs, tool
// documentation, and public identifier tables (a game's item database, a
// landmark index, a font catalogue) — data a challenge expects you to consult.

import (
	"strings"

	"github.com/Autumn-27/artex/db"
)

// ctfPreflight inspects the conversation's opening message and returns a
// baseline block to prepend. It returns "" only when the input needs no framing
// at all (a complete challenge statement with a stated flag format and target),
// in which case the user's own words already carry everything.
func ctfPreflight(c *db.Conversation, firstMessage string, attachmentCount int) string {
	msg := strings.ToLower(firstMessage)
	hasTarget := attachmentCount > 0 ||
		strings.Contains(msg, "http://") || strings.Contains(msg, "https://") ||
		looksLikeHostPort(msg) || containsPathLike(msg)
	hasFlagFormat := hasFlagShape(msg)
	hasChallengeText := len([]rune(strings.TrimSpace(firstMessage))) >= 40
	if hasChallengeText && hasFlagFormat && hasTarget {
		return ""
	}

	var inferred []string
	if !hasChallengeText {
		inferred = append(inferred, "没有题面原文——题型、考点、约束都要从附件本身推出来")
	}
	if !hasFlagFormat {
		inferred = append(inferred, "flag 格式未给出——先按 `flag{...}` / 任意 `前缀{...}` 处理，`verify_flag` 按通用形状校验，不用等前缀")
	}
	if !hasTarget {
		inferred = append(inferred, "目标未明说——以附件为准；需要远程地址时会直接说明")
	}

	var b strings.Builder
	b.WriteString("【框架预检·本轮基线（系统自动判定，不是让你提问）】\n")
	b.WriteString("**直接开工。** 下面的缺失项按默认方式处理，不要因为它们停下来等输入：\n")
	for _, m := range inferred {
		b.WriteString("  · " + m + "\n")
	}
	b.WriteString("\n**规则**：\n")
	b.WriteString("1. 缺什么就先按默认假设推进，把假设写进 `hypothesis_ledger`；后面拿到新信息再修正。\n")
	b.WriteString("2. 只有两种情况值得打断用户：①**完全没有可分析的材料**（没有附件、没有题面、没有地址）；②需要落点/凭证而手上没有。其余一律自己推。\n")
	b.WriteString("3. 允许联网查**参考资料**：官方格式/协议规范、工具文档、公开标识数据库（游戏物品库、地标索引、字体目录、编号体系）。\n")
	b.WriteString("4. **禁止**检索本题的题解/WP/公开解答。这题由你从手上的材料解出来；照着别人的思路走会让你给他的结论背书，他错你一起错。\n\n")
	b.WriteString("——（以下为用户原始输入）——\n")
	return b.String()
}

// hasFlagShape reports whether the text contains any prefix{...} flag literal
// shape (flag{…}, DASCTF{…}, qwb{…}, …) or a Chinese statement of the format.
func hasFlagShape(s string) bool {
	if strings.Contains(s, "flag{") || strings.Contains(s, "flag格式") || strings.Contains(s, "flag 格式") ||
		strings.Contains(s, "flag为") || strings.Contains(s, "flag 为") {
		return true
	}
	open := strings.Index(s, "{")
	if open <= 0 {
		return false
	}
	// a word-ish run before '{' and a '}' after it
	j := open
	for j > 0 {
		ch := s[j-1]
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_' {
			j--
			continue
		}
		break
	}
	if j == open {
		return false
	}
	k := strings.Index(s[open:], "}")
	return k > 0
}

// looksLikeHostPort detects ip:port / host:port.
func looksLikeHostPort(s string) bool {
	if strings.Contains(s, "nc ") || strings.Contains(s, "nc.exe ") {
		return true
	}
	for _, f := range strings.Fields(s) {
		if i := strings.LastIndex(f, ":"); i > 0 && i < len(f)-1 {
			tail := f[i+1:]
			if len(tail) <= 5 && allDigits(tail) {
				return true
			}
		}
	}
	return false
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// containsPathLike detects a file path or common archive extension.
func containsPathLike(s string) bool {
	for _, ext := range []string{".zip", ".rar", ".7z", ".tar", ".gz", ".png", ".jpg", ".jpeg", ".gif",
		".bmp", ".mp4", ".mkv", ".pcap", ".pcapng", ".elf", ".exe", ".py", ".sage", ".bin", ".txt", ".docx"} {
		if strings.Contains(s, ext) {
			return true
		}
	}
	return strings.Contains(s, "c:\\") || strings.Contains(s, "/") && strings.Contains(s, ".")
}

// preflightForChat applies the CTF baseline to a chat message when the agent is
// a CTF solver role and this is the conversation's opening turn.
func (s *Server) preflightForChat(c *db.Conversation, msg string, attLen int, priorTurns int) string {
	if c == nil || !isCTFSolverRole(c.AgentKey) {
		return msg
	}
	if priorTurns > 0 { // only the opening turn; later turns get the stall watch instead
		return msg
	}
	if blk := ctfPreflight(c, msg, attLen); blk != "" {
		return blk + msg
	}
	return msg
}

// isCTFSolverRole lists the roles that actually solve (triage hands off).
func isCTFSolverRole(key string) bool {
	switch key {
	case "triage", "command", "solver":
		return true
	}
	return false
}

// conversationIsFresh reports whether the conversation has no prior activity
// (i.e. the message being sent is its opening turn).
func conversationIsFresh(pg *db.DB, convID int64) bool {
	if pg == nil {
		return false
	}
	acts, _, err := pg.ConvActivityList(convID, 0, 1)
	if err != nil {
		return false
	}
	return len(acts) == 0
}
