package agent

// write_clue: the solving agent's own clue log, shown to the human (架构层).
//
// The clue page is NOT the operator's scratchpad — it is the agent's running
// account of what it found, written AS IT WORKS so a human watching the run can
// follow the reasoning without reading a 400-step transcript.
//
// Two properties make that work, and neither is optional:
//
//  1. APPEND, not replace. The agent writes one entry per discovery; the page is
//     the accumulated history. A tool that let the model rewrite the whole page
//     would let one confused turn erase the run's only readable record.
//
//  2. It is the agent's text, unedited. No summarisation, no filtering — the
//     value is that a human sees what the agent actually believed at the time,
//     including the wrong turns. Downstream agents read shared_evidence instead;
//     this is for people.
//
// Each entry is stamped with the author role and time, so a delegated solver's
// entries are distinguishable from the coordinator's.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	actool "github.com/Autumn-27/norma/tool"
)

// ClueStore is wired by the server to the folder tables. nil = tool unavailable.
var ClueStore func() *db.DB

func clueEnabled() bool { return ClueStore != nil }

const writeClueDesc = `把一条**重要**线索追加到本任务的「线索区」——这是写给人看的解题记录，不是给 agent 的，也不是流水账。

**只写重要的**。判断标准：如果这条内容三天后你自己都不会再翻，就不要写。

该写（四类，其余不写）：
- 关键卡点或突破点：让你从无解变有解的那一个发现
- 已确认的客观事实：文件格式/密钥/偏移/接口行为，别人据此能复现
- 放弃的路线 + 原因：省掉下一个人重走的机会
- 当前假设与下一步打算

不该写：
- 每条命令的输出、常规 ls/cat/strings 结果
- 日常思考过程
- 已经写进 share_evidence 的内容（那是给 agent 的，不用抄一份给人）
- 「我完成了解题」这类空话

节奏：一道题通常只需要 2-5 条线索。超过 8 条大概率是在记流水账，先想要不要合并。

格式：
- Markdown，可以代码块、列表、表格；不要贴大段原始输出
- 一条线索一条记录；工具是追加，不要重写整页
- 有图片就写文件绝对路径

这不是给下游 agent 的交接材料——那是 share_evidence 的职责。线索区可以包含你的判断和推测。`

// writeClue appends one Markdown section to the current conversation's task
// folder clue page.
func writeClue() actool.CoreTool {
	return writeTool("write_clue", writeClueDesc,
		obj(map[string]any{
			"title": str("这条线索的短标题，会作为三级标题（例如『p.bin 是 UE pak』）"),
			"body":  str("Markdown 正文：你发现了什么、依据是什么、下一步。不要贴原始大段输出。"),
		}, "body"),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			if !clueEnabled() {
				return actool.Errorf("线索区未接线，本工具不可用"), nil
			}
			convID := intercept.ConvIDFromContext(ctx)
			if convID == 0 {
				return actool.Errorf("当前运行没有会话上下文，无法定位线索区"), nil
			}
			var in struct {
				Title string `json:"title"`
				Body  string `json:"body"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return actool.Errorf("无效参数: " + err.Error()), nil
			}
			body := strings.TrimSpace(in.Body)
			if body == "" {
				return actool.Errorf("body 不能为空"), nil
			}
			store := ClueStore()
			if store == nil {
				return actool.Errorf("线索区未接线，本工具不可用"), nil
			}
			// The folder is the conversation's OWN filing, else its root's — a
			// delegated solver inherits its parent's folder, so its clues land on
			// the same page the operator is watching.
			folderID := store.ConversationFolder(convID)
			if folderID == 0 {
				folderID = store.ConversationFolder(store.ConversationRoot(convID))
			}
			if folderID == 0 {
				return actool.Errorf("本会话不属于任何任务，没有线索区可写。请让用户先把它归入一个任务。"), nil
			}
			folder, err := store.GetConvFolder(folderID)
			if err != nil || folder == nil {
				return actool.Errorf("读不到线索区所在任务"), nil
			}
			author := ""
			if c, err := store.GetConversation(convID); err == nil && c != nil {
				author = c.AgentKey
			}
			entry := renderClueEntry(in.Title, body, author, time.Now())
			if err := store.AppendClueMarkdown(folderID, entry); err != nil {
				return actool.Errorf("写入线索区失败: " + err.Error()), nil
			}
			return jsonResult(map[string]any{
				"folder_id": folderID,
				"folder":    folder.Name,
				"note":      "已追加到线索区（人可见）。继续解题，有新的发现再追加一条。",
			})
		})
}

// renderClueEntry formats one appended section.
func renderClueEntry(title, body, author string, at time.Time) string {
	title = strings.TrimSpace(title)
	if title == "" {
		title = "线索"
	}
	var b strings.Builder
	b.WriteString("\n\n### " + title + "\n")
	b.WriteString(fmt.Sprintf("\n_%s · %s_\n\n", author, at.Format("01-02 15:04")))
	b.WriteString(strings.TrimRight(body, "\n"))
	b.WriteString("\n")
	return b.String()
}

func tNewWriteClue() actool.CoreTool { return writeClue() }
