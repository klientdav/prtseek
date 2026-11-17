package server

// 抢救（架构层）：子会话非正常结束（被上游 stop_child、预算到期、max_turns、
// 流中断、模型故障）时，把它工具结果里的客观观察机械地搬上共享信息板。
//
// 动机：stop_child / 超时打断的是「执行」，不是「发现」。子会话跑了几十分钟
// 测到的字节、路径、版本号只落在它自己的 conversation_activities 里；共享板
// 上没有，兄弟会话和重派的新方向就要重推同一件事。机械规则（不调模型）从
// tool_result 明细里挑出带具体数据的条目补写上去，损失即可控又可追（kind=salvaged）。
//
// 过滤规则与人工写入同一把尺子（agent/evidence.go 的 looksLikeVerdict 底层）：
// 只收带具体数据的观察，flag 形状的字符串一律拦下。写入走 AppendSharedEvidence
// 的 (root_id, claim) 去重，重跑安全。所有 DB 错误只记日志，绝不影响子会话的
// 终态处理。

import (
	"encoding/json"
	"fmt"
	"log"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/harness"
)

const (
	salvageScanRows   = 30  // 最多回看的 tool_result 行数（新→旧）
	salvageMaxRows    = 4   // 每次终止最多写板的行数
	salvageClaimChars = 240 // 每条 claim 的字符上限
	salvageRefChars   = 120 // refs 里工具参数的字符上限
)

// salvageNeeded 是唯一的触发判定：任何非 completed 的终态（含 ctx 取消时
// reason 为空）都抢救。max_turns / timeout 在 norma 里 Terminal.Err == nil，
// 只能靠 reason 区分——这也是 Chat 现在把 reason 传出来的原因。
func salvageNeeded(reason harness.TerminalReason, err error) bool {
	return err != nil || reason != harness.ReasonCompleted
}

// salvageChildEvidence 扫描子会话最近的 tool_result 行，把带具体数据的条目
// 写进整棵委派树的共享信息板。廉价、可失败：出错记日志继续，绝不 panic。
func (s *Server) salvageChildEvidence(childID int64) {
	pg := s.m.pg
	if pg == nil || childID <= 0 {
		return
	}
	rows, err := pg.Query(`SELECT id, COALESCE(tool,''), COALESCE(tool_use_id,''), is_error, COALESCE(detail, summary, '')
	 FROM conversation_activities WHERE conversation_id=$1 AND kind='tool_result'
	 ORDER BY id DESC LIMIT $2`, childID, salvageScanRows)
	if err != nil {
		log.Printf("[salvage] conv %d: 查询 tool_result: %v", childID, err)
		return
	}
	defer rows.Close()

	type candidate struct {
		rowID  int64
		tool   string
		useID  string
		detail string
	}
	var cands []candidate
	for rows.Next() {
		var c candidate
		var detail string
		var isErr bool
		if rows.Scan(&c.rowID, &c.tool, &c.useID, &isErr, &detail) != nil {
			continue
		}
		c.detail = detail
		cands = append(cands, c)
	}
	// ORDER BY id DESC 拿到的是新→旧，扫描按此顺序即可优先保留最新观察。

	root := pg.ConversationRoot(childID)
	key := ""
	if c, err := pg.GetConversation(childID); err == nil && c != nil {
		key = c.AgentKey
	}

	written, scanned := 0, 0
	for _, c := range cands {
		if written >= salvageMaxRows {
			break
		}
		if c.detail == "" || agent.HasFlagLiteral(c.detail) {
			continue
		}
		claim := oneLine(c.detail, salvageClaimChars)
		if !agent.SalvageWorthy(claim) {
			continue
		}
		scanned++
		refs := salvageRefs(pg, childID, c.rowID, c.tool, c.useID)
		if _, created, err := pg.AppendSharedEvidence(db.SharedEvidence{
			RootID: root, AuthorID: childID, AuthorKey: key,
			Kind: "salvaged", Claim: claim, Refs: refs,
		}); err != nil {
			log.Printf("[salvage] conv %d: 写入共享板: %v", childID, err)
			continue
		} else if created {
			written++
		}
	}
	if written > 0 {
		_, _ = pg.AppendConvActivity(childID, db.Activity{
			Worker:  "上游",
			Kind:    "text",
			Summary: fmt.Sprintf("子会话异常结束后，已自动抢救 %d 条工具输出中的客观观察进共享信息板（检查 %d 条）", written, scanned),
		})
	}
}

// salvageRefs 组装可复查的来源说明：优先引用配对 tool_use 的首个关键参数
// （与 toolSignature 相同的取参顺序），配不上对时退回指向子会话的行号指针。
func salvageRefs(pg *db.DB, childID, rowID int64, tool, useID string) string {
	arg := ""
	if useID != "" {
		var useDetail string
		if err := pg.QueryRow(`SELECT COALESCE(detail, summary, '')
		 FROM conversation_activities WHERE conversation_id=$1 AND kind='tool_use' AND tool_use_id=$2
		 ORDER BY id DESC LIMIT 1`, childID, useID).Scan(&useDetail); err == nil && useDetail != "" {
			var m map[string]any
			if json.Unmarshal([]byte(useDetail), &m) == nil {
				for _, k := range []string{"command", "path", "file_path", "pattern"} {
					if v, ok := m[k].(string); ok && v != "" {
						arg = oneLine(v, salvageRefChars)
						break
					}
				}
			}
		}
	}
	tail := fmt.Sprintf("子会话#%d tool_result #%d", childID, rowID)
	switch {
	case tool != "" && arg != "":
		return fmt.Sprintf("%s: %s — %s", tool, arg, tail)
	case tool != "":
		return fmt.Sprintf("%s — %s", tool, tail)
	default:
		return tail + "（工具输出）"
	}
}
