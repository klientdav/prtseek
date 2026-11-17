package agent

// session_note: a per-run scratchpad that survives context compaction.
//
// Why this is not just write_clue: the clue page is a human-facing narrative and
// lives in the task folder. This is the agent's own short-term memory — the three
// facts it cannot afford to lose while the run is long ("flag is XOR'd with the
// 4th byte of the filename", "port 24347 speaks a 12-byte header"). Compaction
// rewrites the message history and the model can lose those; a note read back at
// the start of the next turn cannot be compacted away.
//
// Bounded and small on purpose: this is a sticky note, not a notebook. The cap is
// enforced so it never becomes another context sink.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/Autumn-27/artex/intercept"
	actool "github.com/Autumn-27/norma/tool"
)

const (
	sessionNoteFile    = "NOTES.md"
	sessionNoteMaxChar = 6000
)

const sessionNoteDesc = `读写本会话的短时便签（不是线索区、也不给人看）。

用途：记下**你不能忘、但可能在上下文压缩后丢掉**的几个事实——密钥推导式、协议头格式、关键偏移、已确认的约束。
每次压缩后第一件事应该是读它；发现自己要反复回查同一个事实时，先写进来。

- read：返回当前便签全文（空则返回空串）
- write：**整体替换**便签内容（不是追加）——便签只留"现在还需要记住的"，过时的要删掉
- append：追加一段

限制：内容上限约 ` + "6000" + ` 字符。不要往里贴原始输出。`

// sessionNotePath is the scratchpad for one run, next to the working directory.
func sessionNotePath(workDir string) string {
	return filepath.Join(workDir, sessionNoteFile)
}

func sessionNote() actool.CoreTool {
	return writeTool("session_note", sessionNoteDesc,
		obj(map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"read", "write", "append"},
				"description": "read = 读全文；write = 整体替换；append = 追加一段",
			},
			"content": str("write/append 时的内容（Markdown）。read 时忽略。"),
		}, "action"),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			var in struct {
				Action  string `json:"action"`
				Content string `json:"content"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return actool.Errorf("无效参数: " + err.Error()), nil
			}
			dir := intercept.WorkingDirectoryFromContext(ctx)
			if dir == "" {
				return actool.Errorf("当前运行没有工作目录，无法定位便签"), nil
			}
			path := sessionNotePath(dir)
			switch in.Action {
			case "read":
				data, err := os.ReadFile(path)
				if os.IsNotExist(err) {
					return jsonResult(map[string]any{"content": "", "note": "便签还是空的"})
				}
				if err != nil {
					return actool.Errorf("读便签失败: " + err.Error()), nil
				}
				return jsonResult(map[string]any{"content": string(data)})
			case "write", "append":
				body := strings.TrimSpace(in.Content)
				if body == "" {
					return actool.Errorf("content 不能为空"), nil
				}
				var next string
				if in.Action == "append" {
					prev, _ := os.ReadFile(path)
					next = strings.TrimRight(string(prev), "\n")
					if next != "" {
						next += "\n\n"
					}
					next += body
				} else {
					next = body
				}
				if r := []rune(next); len(r) > sessionNoteMaxChar {
					return actool.Errorf("便签超过上限（" + itoaRune(len(r)) + " > " + itoaRune(sessionNoteMaxChar) +
						" 字符）。便签只留现在还需要记住的；过时的内容请删掉，或把完整记录写进 write_clue。"), nil
				}
				if err := os.WriteFile(path, []byte(next+"\n"), 0o644); err != nil {
					return actool.Errorf("写便签失败: " + err.Error()), nil
				}
				return jsonResult(map[string]any{
					"ok": true, "chars": len([]rune(next)),
					"note": "已保存。上下文压缩后可以用 session_note read 找回。",
				})
			}
			return actool.Errorf("action 必须是 read / write / append"), nil
		})
}

// itoaRune formats an int without pulling strconv in for two call sites.
func itoaRune(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func tNewSessionNote() actool.CoreTool { return sessionNote() }
