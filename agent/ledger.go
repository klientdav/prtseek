package agent

// hypothesis_ledger: a mechanical budget guard for CTF solving.
//
// The failure mode it targets is not "the model doesn't know a fact" but "the
// model keeps running low-yield actions because nothing forces it to account
// for them". A run that OCR'd the same screenshot fifteen times with no new
// evidence was never told, in a form it could act on, that it had stalled.
//
// The ledger lives in <workdir>/hypothesis_ledger.json so it survives across
// turns and is auditable. Each entry records what the action EXPECTED to add
// and what it ACTUALLY added; the tool itself computes the verdict, so "no
// increment" is decided by the data, not by the model's optimism.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Autumn-27/artex/advisor"
	"github.com/Autumn-27/artex/intercept"
	actool "github.com/Autumn-27/norma/tool"
)

const (
	ledgerFile     = "hypothesis_ledger.json"
	ledgerMaxStale = 3 // 连续无增量动作上限，达到即强制换路径
	ledgerKeepTail = 60
)

// HypothesisEntry is one recorded action.
type HypothesisEntry struct {
	N         int       `json:"n"`
	Action    string    `json:"action"`
	Expected  string    `json:"expected"`  // 预期新增什么证据
	Actual    string    `json:"actual"`    // 实际新增什么（空 = 无增量）
	Increment bool      `json:"increment"` // 本工具据 Actual 判定
	Path      string    `json:"path"`      // 所属路线/假设名
	Verdict   string    `json:"verdict"`   // keep | switch_required
	CreatedAt time.Time `json:"created_at"`
}

// HypothesisLedger is the on-disk shape.
type HypothesisLedger struct {
	Entries   []HypothesisEntry `json:"entries"`
	SwitchAt  int               `json:"switch_required_at"` // 最近一次被要求换路径的序号
	UpdatedAt time.Time         `json:"updated_at"`
}

// loadLedger reads the ledger; a missing file yields an empty one.
func loadLedger(dir string) (*HypothesisLedger, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("工作目录未知，无法保存假设账本")
	}
	path := filepath.Join(dir, ledgerFile)
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &HypothesisLedger{}, nil
		}
		return nil, err
	}
	var l HypothesisLedger
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("假设账本损坏（%v），已重置", err)
	}
	return &l, nil
}

func (l *HypothesisLedger) save(dir string) error {
	if len(l.Entries) > ledgerKeepTail {
		l.Entries = l.Entries[len(l.Entries)-ledgerKeepTail:]
	}
	l.UpdatedAt = time.Now()
	b, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, ledgerFile), b, 0o644)
}

// staleRun counts trailing entries with no increment.
func (l *HypothesisLedger) staleRun() int {
	n := 0
	for i := len(l.Entries) - 1; i >= 0 && !l.Entries[i].Increment; i-- {
		n++
	}
	return n
}

// hypothesisLedger is the tool. writeTool (not readTool) because it mutates the
// ledger and is part of the run's decision surface.
func (t *ToolSet) hypothesisLedger() actool.CoreTool {
	return writeTool(
		"hypothesis_ledger",
		"【假设账本·强制止损】在**阶段转换**时记一条：换路线、换了假设、或一条路线连续几步都没进展。记「动作(expected) → 预期新增 → 实际新增(actual)」。不要每个工具调用都记——本账本要的是路线级的判断，不是命令流水账；几步就能完成的简单任务不必建账本。工具按 actual 判定本次是否有增量，并统计连续无增量次数；连续 "+fmt.Sprint(ledgerMaxStale)+" 次无增量会返回 switch_required=true，此时**必须换路线**（换假设/换模态/转检索/问人），不得在同一路线继续试。actual 写「尚未知」「待确认」这类还没出结果的描述算零增量——那里只写这次动作真正带回的新证据。可选的 path 是你当前所处的路线名（如 'OCR识别截图文字'、'位平面隐写'），用于区分不同路线。\n\n也可用 status=true 只查看当前账本状态与是否已触发换路径。",
		obj(map[string]any{
			"action":   str("你刚做的这一个动作（一句话，具体到命令/工具）"),
			"expected": str("做这个动作前你预期它会新增什么证据"),
			"actual":   str("这次动作真正带回的新证据（数字/路径/返回值）；没有任何新证据就留空或写『无』——不要为了过关硬凑，也不要写『尚未知』『待确认』，那些算零增量"),
			"path":     str("当前路线/假设名，如『OCR读截图』『位平面分析』；换路线时改它"),
			"status":   map[string]any{"type": "boolean", "description": "true = 只查询账本状态，不新增条目"},
		}),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			dir := intercept.WorkingDirectoryFromContext(ctx)
			if strings.TrimSpace(dir) == "" {
				return actool.Errorf("工作目录未知：假设账本需要会话/任务工作目录才能保存"), nil
			}
			l, err := loadLedger(dir)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			var in struct {
				Action   string `json:"action"`
				Expected string `json:"expected"`
				Actual   string `json:"actual"`
				Path     string `json:"path"`
				Status   bool   `json:"status"`
			}
			_ = json.Unmarshal(raw, &in)
			if in.Status {
				return jsonResult(ledgerStatus(l))
			}
			if strings.TrimSpace(in.Action) == "" {
				return actool.Errorf("action 必填（一句话描述你做了什么）"), nil
			}
			actual := strings.TrimSpace(in.Actual)
			coerced := ""
			if isNoIncrement(actual) {
				if actual != "" {
					coerced = noIncrementNote(actual)
				}
				actual = ""
			}
			e := HypothesisEntry{
				N:         len(l.Entries) + 1,
				Action:    strings.TrimSpace(in.Action),
				Expected:  strings.TrimSpace(in.Expected),
				Actual:    actual,
				Increment: actual != "",
				Path:      strings.TrimSpace(in.Path),
				CreatedAt: time.Now(),
			}
			stale := l.staleRun() // count BEFORE appending this entry
			if !e.Increment && stale+1 >= ledgerMaxStale {
				e.Verdict = "switch_required"
				l.SwitchAt = e.N
			} else {
				e.Verdict = "keep"
			}
			l.Entries = append(l.Entries, e)
			if err := l.save(dir); err != nil {
				return actool.Errorf("保存假设账本失败: " + err.Error()), nil
			}
			out := ledgerStatus(l)
			out["entry"] = e
			out["switch_required"] = e.Verdict == "switch_required"
			if coerced != "" {
				out["actual_note"] = coerced
			}
			if e.Verdict == "switch_required" {
				out["must_do"] = fmt.Sprintf(
					"已连续 %d 个动作零增量（路线：%s）。**强制换路径**：停止在同一路线重试，按序考虑——①换模态（analyze_media 让视觉模型直接看 / 让用户描述画面）；②查参考资料（官方格式规范、工具文档、公开标识数据库：游戏物品库/地标索引/字体目录/编号体系——**不是**本题题解）；③换假设（题型判定是否错了）；④确认是否真的缺材料——只有完全没有可分析材料或需要落点/凭证时才问用户。任选其一，并在下一次记账时把 path 改成新路线。",
					stale+1, e.Path)
				// 判断模型介入（架构层）。这里是"卡住"最可靠的机械信号：连续 N 次
				// 零增量。同一模型读同一份上下文只会产出第 N+1 个同样的想法，所以
				// 换一个更强/更贵的模型看一遍「已经试过什么、确认了什么、哪条死了」，
				// 让它给出下一步策略。返回的文本直接进这条 tool_result。
				if advice, ok := consultAdvisorForStall(ctx, advisor.Brief{
					Role:      intercept.RoleFromContext(ctx),
					Objective: briefObjective(ctx),
					Attempted: recentAttempts(l, 12),
					Evidence:  boardObservations(ctx),
					StuckOn: fmt.Sprintf("同一路线「%s」连续 %d 个动作没有新增证据，当前路线累计 %d 次动作",
						e.Path, stale+1, pathCount(l, e.Path)),
				}); ok {
					out["advisor"] = advice.Text
					out["advisor_model"] = advice.Model
					out["must_do"] = advice.Text
					out["advisor_note"] = "上一条策略来自配置的判断模型，它只看到了目标、近期失败记录与共享证据摘要，不是完整历史。结合新证据判断是否采用。"
				}
			}
			return jsonResult(out)
		},
	)
}

// noEvidenceStems are openers that declare the action produced nothing new.
//
// MATCHED AS PREFIXES, DELIBERATELY. The measured failure (conv-797, a 26-minute
// solver that did use the ledger) was actual =
// "尚未知（上一次错误折叠得到 9.3 残差；本次修正求和方向后重测）". The old
// exact-match list did not contain it, so a run that had just said "I don't know
// the result yet" was scored INCREMENT — the one thing the ledger exists to
// prevent. Any text that OPENS by declaring no result declares no result; what
// follows is context, which belongs in action/expected, not actual.
var noEvidenceStems = []string{
	"尚未", "尚不", "未知", "待定", "待确认", "待验证", "还没", "未能", "暂无",
	"无新增", "无增量", "没有新增", "没有结果", "无结果", "仍在", "还在",
	"tbd", "unknown", "pending", "not yet", "still ", "no new", "n/a", "none", "nil",
}

// noEvidenceExact are complete "nothing" answers that no prefix names.
var noEvidenceExact = []string{"无", "没有", "nothing", "-", "—", "0"}

// isNoIncrement reports whether s amounts to "no new evidence".
func isNoIncrement(s string) bool {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return true
	}
	for _, w := range noEvidenceExact {
		if s == w {
			return true
		}
	}
	for _, stem := range noEvidenceStems {
		if strings.HasPrefix(s, stem) {
			return true
		}
	}
	return false
}

// noIncrementNote explains a coercion to the model. The old code blanked the
// field silently, so the run never learned that its "尚未知（…）" had been read
// as nothing — it believed it had recorded progress.
//
// Kept under ~100 runes: this text is appended to a tool result in the message
// tail, which is re-sent on every subsequent request.
func noIncrementNote(original string) string {
	return "actual 以「" + firstRunes(original, 10) + "」开头，判为零增量（声明了还没结果，不是没写）。actual 只写这次真正带回的新证据；连续 " + fmt.Sprint(ledgerMaxStale) + " 次零增量会强制换路径。"
}

func firstRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func ledgerStatus(l *HypothesisLedger) map[string]any {
	stale := l.staleRun()
	paths := map[string]int{}
	for _, e := range l.Entries {
		if e.Path != "" {
			paths[e.Path]++
		}
	}
	return map[string]any{
		"total_actions": len(l.Entries),
		"stale_run":     stale,
		"stale_limit":   ledgerMaxStale,
		"switch_due":    stale >= ledgerMaxStale,
		"paths":         paths,
		"recent":        recentEntries(l, 8),
		"guidance":      "阶段转换（换路线/换假设/连续几步无进展）时记一条；连续 " + fmt.Sprint(ledgerMaxStale) + " 次零增量必须换路径。",
	}
}

func recentEntries(l *HypothesisLedger, n int) []HypothesisEntry {
	if len(l.Entries) <= n {
		return l.Entries
	}
	return l.Entries[len(l.Entries)-n:]
}

// tNewHypothesisLedger builds the ledger tool for chat sessions (which have no
// per-task ToolSet); the workdir comes from the context at call time.
func tNewHypothesisLedger() actool.CoreTool {
	t := &ToolSet{}
	return t.hypothesisLedger()
}
