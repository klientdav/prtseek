package agent

// share_evidence / read_shared_evidence: the delegation tree's shared信息板.
//
// Design constraint that drives the wording: the board must carry objective
// observations and MUST NOT carry conclusions. A child that receives "the flag
// is in the UMG widget" will spend its whole budget confirming that guess; the
// same child receiving "WBP_FlagPanel was located at /Game/UI/WBP_FlagPanel,
// string offset 0x1a44f0, raw UE asset list at path X" can form its own view and
// may legitimately disagree.
//
// The split is enforced in three places, not by asking the model nicely:
//   - the schema has no conclusion/answer/flag field;
//   - the description states the rule and gives a rewrite example;
//   - the handler rejects claims that are shaped like a verdict (a flag literal,
//     or a sentence asserting a result rather than reporting a measurement).

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	actool "github.com/Autumn-27/norma/tool"
)

// EvidenceStore is wired by the server to the shared-evidence table. nil = the
// tools report a clear error without breaking the run.
var EvidenceStore func() *db.DB

func evidenceEnabled() bool { return EvidenceStore != nil }

// conversationForWork resolves the conversation id of the current run. The
// chat runner binds it via intercept.WithConvID; working-directory-only runs
// (task workers) have none and get an error from the tools.
func conversationForWork(ctx context.Context) int64 { return intercept.ConvIDFromContext(ctx) }

const shareEvidenceDesc = `把**你亲自核实过的客观观察**写进整个会话树共享的信息板，让父/兄弟/后续子 agent 不必重推同一件事。

规则（这是本工具唯一正确的用法）：
- ✅ 写**观察**：「p.bin 以 4F 5E 12 A0 开头，size=1048576，strings 命中 3 个 UE 资源名」「GET /api/ver 返回 {"build":"1.7.2"}，响应头 X-Powered-By: PHP/8.1」「第 1432 帧画面右上角是 6 位数字 482913」「CRC 表在 0x8049a20，与 CRC-32/MPEG-2 多��式吻合（已用 3 组样本验证）」。
- ❌ 不写**结论**：「这是 UE 打包的 Android 题」「flag 在 xx 里」「我已经解出来了」「应该用 z3 解」。

为什么：结论会让下游 agent 变成你的背书者——它会围绕你的猜测找理由而不是独立核实。观察能让下游自己得出结论；如果它得出不同结论，那本身就是有价值的信息。

每条都要带 refs（可复查的绝对路径 / 完整命令 / 具体值）。`

const readSharedEvidenceDesc = `读取本会话树共享信息板上的全部客观观察（父 agent、兄弟 agent、以及你自己此前写入的）。
用它来：①开局先看别人已经确认了什么，避免重推；②核对你的假设是否与已确认观察冲突。
注意：板上只有「观察」没有「结论」——结论要你自己下，不要直接采信板上任何人的判断。`

type evidenceInput struct {
	Kind  string `json:"kind"`
	Claim string `json:"claim"`
	Refs  string `json:"refs"`
}

func shareEvidence() actool.CoreTool {
	return writeTool("share_evidence", shareEvidenceDesc,
		obj(map[string]any{
			"claim": str("一条客观观察（测到的字节/哈希/版本号/坐标/返回值/文件清单），不要写结论或判断"),
			"refs":  str("复查方式：绝对路径、完整命令、或具体值。必填。"),
			"kind":  str("分类，任选 file / bytes / network / crypto / tool / image / other"),
		}, "claim", "refs"),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			if !evidenceEnabled() {
				return actool.Errorf("共享信息板未接线，本工具不可用"), nil
			}
			convID := conversationForWork(ctx)
			if convID == 0 {
				return actool.Errorf("当前运行没有会话上下文，无法定位共享信息板"), nil
			}
			var in evidenceInput
			if err := json.Unmarshal(raw, &in); err != nil {
				return actool.Errorf("无效参数: " + err.Error()), nil
			}
			claim := strings.TrimSpace(in.Claim)
			refs := strings.TrimSpace(in.Refs)
			if claim == "" {
				return actool.Errorf("claim 不能为空"), nil
			}
			if refs == "" {
				return actool.Errorf("refs 不能为空：没有复查方式的观察无法被下游验证，等于传言。请给出绝对路径、完整命令或具体值。"), nil
			}
			if looksLikeVerdict(claim, refs) {
				return actool.Errorf("这条不是观察而是结论：" + claim + "\n\n共享板只收客观观察。请改写成「你实测到了什么」，例如：\n" +
					"  ❌ 「这是 UE 打包的 Android 题」\n" +
					"  ✅ 「p.bin 前 8 字节 4F 5E 12 A0 00 00 00 01，strings 命中 /Game/UI/WBP_FlagPanel 与 libUE4.so，见 <路径>」\n" +
					"结论请自己保留，交给上游时用文字说明推理过程。"), nil
			}
			store := EvidenceStore()
			if store == nil {
				return actool.Errorf("共享信息板未接线，本工具不可用"), nil
			}
			root := store.ConversationRoot(convID)
			key := ""
			if c, err := store.GetConversation(convID); err == nil && c != nil {
				key = c.AgentKey
			}
			row, created, err := store.AppendSharedEvidence(db.SharedEvidence{
				RootID: root, AuthorID: convID, AuthorKey: key,
				Kind: strings.ToLower(strings.TrimSpace(in.Kind)), Claim: claim, Refs: refs,
			})
			if err != nil {
				return actool.Errorf("写入共享信息板失败: " + err.Error()), nil
			}
			return jsonResult(map[string]any{
				"id": row.ID, "root_id": root, "created": created,
				"note": map[bool]string{true: "已记录", false: "该观察此前已由其他 agent 记录，未重复写入"}[created],
			})
		})
}

func readSharedEvidence() actool.CoreTool {
	return readTool("read_shared_evidence", readSharedEvidenceDesc,
		obj(map[string]any{
			"limit": intp("最多返回多少条（默认 200）"),
		}),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			if !evidenceEnabled() {
				return actool.Errorf("共享信息板未接线，本工具不可用"), nil
			}
			convID := conversationForWork(ctx)
			if convID == 0 {
				return actool.Errorf("当前运行没有会话上下文，无法定位共享信息板"), nil
			}
			var in struct {
				Limit int `json:"limit"`
			}
			_ = json.Unmarshal(raw, &in)
			store := EvidenceStore()
			if store == nil {
				return actool.Errorf("共享信息板未接线，本工具不可用"), nil
			}
			root := store.ConversationRoot(convID)
			rows, err := store.ListSharedEvidence(root, in.Limit)
			if err != nil {
				return actool.Errorf("读取共享信息板失败: " + err.Error()), nil
			}
			type item struct {
				ID     int64  `json:"id"`
				Author string `json:"author"`
				Kind   string `json:"kind,omitempty"`
				Claim  string `json:"claim"`
				Refs   string `json:"refs"`
			}
			items := make([]item, 0, len(rows))
			for _, r := range rows {
				author := r.AuthorKey
				if r.AuthorID != convID {
					author = fmt.Sprintf("%s(#%d)", r.AuthorKey, r.AuthorID)
				}
				items = append(items, item{ID: r.ID, Author: author, Kind: r.Kind, Claim: r.Claim, Refs: r.Refs})
			}
			return jsonResult(map[string]any{
				"root_id": root,
				"count":   len(items),
				"items":   items,
				"reminder": "以上全部是客观观察，不是结论。请基于它们自行判断；" +
					"若与你的观察冲突，先复核再决定，冲突本身就是信息。",
			})
		})
}

// tNewShareEvidence / tNewReadSharedEvidence build the tools for chat runs.
func tNewShareEvidence() actool.CoreTool     { return shareEvidence() }
func tNewReadSharedEvidence() actool.CoreTool { return readSharedEvidence() }

// looksLikeVerdict rejects claims that are shaped like a verdict rather than a
// measurement. Two rules, applied in order:
//
//  1. A flag literal is always a verdict — a flag is an answer, and putting one
//     on the shared board makes every downstream agent stop looking.
//  2. A claim with nothing re-checkable in it — no number, hex value, path,
//     version or returned string, in the claim OR in its refs — is a verdict.
//     An observation is a *measurement*; "这是 UE 打包的 Android 题" and
//     "flag 在 xx 里" carry none of that, so they can only be conclusions.
//
// The rule is tied to re-checkability rather than to vocabulary: marker words
// alone would both miss conclusions phrased plainly and reject measurements that
// happen to read like one ("所以可以推断 CRC 表在 0x8049a20").
func looksLikeVerdict(claim, refs string) bool {
	if hasFlagLiteral(strings.ToLower(claim)) {
		return true
	}
	if hasConcreteData(claim) {
		return false
	}
	// The claim itself is prose; accept it only if its refs pin it to something a
	// peer could actually go and check.
	return !hasConcreteData(refs)
}

func hasFlagLiteral(s string) bool {
	open := strings.Index(s, "{")
	if open <= 0 {
		return false
	}
	end := strings.Index(s[open:], "}")
	if end < 2 || end > 120 {
		return false
	}
	// flag{...} / DASCTF{...} — a word run before '{'
	for i := open - 1; i >= 0 && open-i <= 16; i-- {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' {
			continue
		}
		return i < open-1
	}
	return open > 0
}

func hasConcreteData(s string) bool {
	digits, hexish := 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c == '0' && i > 0 && (s[i-1] == 'x' || s[i-1] == 'X'):
			hexish++
		case c == '/' || c == '\\' || c == ':' || c == '=':
			hexish++
		}
	}
	return digits >= 3 || hexish >= 2 || strings.Contains(s, "0x") || strings.Contains(s, ".json") || strings.Contains(s, ".bin")
}

// HasFlagLiteral reports whether s contains a flag-shaped literal (word{...}).
// Exported for the server's mechanical salvage path, which must never let a
// flag reach the shared board through an auto-generated claim.
func HasFlagLiteral(s string) bool { return hasFlagLiteral(s) }

// SalvageWorthy is the gate for the server's auto-salvage of an abnormally
// terminated child's tool results: the excerpt must carry objective,
// re-checkable data (same rule the board's verdict check applies to manual
// writes) and must not contain a flag literal — a flag on the board would make
// every downstream agent stop looking.
func SalvageWorthy(s string) bool { return !hasFlagLiteral(s) && hasConcreteData(s) }
