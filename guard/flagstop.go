package guard

// flagStop: engine-level termination once a flag is verified (架构层).
//
// The failure: a solver calls verify_flag, gets verified=true, and then keeps
// working — reading more files, probing more endpoints, delegating diagnostics —
// because nothing in the system says "you are done". The prompt's closing line
// ("请上报并停止尝试其他变体") is one sentence among thousands and does not bind a
// model that believes finishing the writeup is part of the job. Observed: after a
// verified flag the main agent ran 25 more thinking turns, 17 Bash calls and 4
// delegations, and the parent never learned the child had one too.
//
// So the engine records the verified flag per session and, from that point on:
//   - blocks every further tool call except the ones that REPORT (writeup tools,
//     verify_flag itself, the evidence board), and
//   - the block message states the flag and what remains, so the model's next
//     action is to answer rather than to explore.
//
// The loop still needs to end, so this terminates as a redirect to the final
// answer, not a hard kill — the model must still produce the closing message.

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

)

// flagStopState is per session: the verified flag, when, and how many calls have
// been redirected.
type flagStopState struct {
	flag      string
	at        time.Time
	redirects int
}

type flagStop struct {
	mu       sync.Mutex
	sessions map[string]*flagStopState
	window   time.Duration
}

func newFlagStop() *flagStop {
	return &flagStop{sessions: map[string]*flagStopState{}, window: 12 * time.Hour}
}

// toolsAllowedAfterFlag may still run once a flag is verified: they report the
// result rather than continue solving.
//
// Rationale per entry:
//   - verify_flag: re-checking the same candidate is harmless and the model
//     sometimes wants confirmation.
//   - Write/Edit: the writeup and exp script are the deliverable.
//   - share_evidence / read_shared_evidence: telling the rest of the tree.
//   - hypothesis_ledger: closing the book.
//   - delegate_agent: report upward — a child must be able to hand its flag back.
var toolsAllowedAfterFlag = map[string]bool{
	"verify_flag":          true,
	"Write":                true,
	"Edit":                 true,
	"MultiEdit":            true,
	"share_evidence":       true,
	"read_shared_evidence": true,
	"hypothesis_ledger":    true,
	"delegate_agent":       true,
	"delegate_agents":      true,
	"TodoWrite":            true,
}

func (f *flagStop) state(sid string) *flagStopState {
	if sid == "" {
		sid = "__default__"
	}
	s := f.sessions[sid]
	if s == nil {
		s = &flagStopState{}
		f.sessions[sid] = s
	}
	return s
}

func (f *flagStop) prune() {
	cut := time.Now().Add(-f.window)
	for sid, s := range f.sessions {
		if s.at.Before(cut) {
			delete(f.sessions, sid)
		}
	}
}

// record marks a session as finished.
//
// Two sources, both structural (never prose):
//   - verify_flag returning verified=true — this session solved it;
//   - a delegation tool returning flag_verified=true — a child solved it and the
//     host handed the answer back. Without this, a parent would keep exploring
//     after its child already had the flag, which is exactly the failure this
//     gate exists to prevent.
func (f *flagStop) record(sid, tool string, result json.RawMessage, isErr bool) {
	if f == nil || isErr {
		return
	}
	var flag string
	switch tool {
	case "verify_flag":
		var out struct {
			Verified bool   `json:"verified"`
			Flag     string `json:"flag"`
		}
		if json.Unmarshal(result, &out) == nil && out.Verified {
			flag = out.Flag
		}
	case "delegate_agent", "delegate_agents":
		flag = verifiedFlagFromDelegation(result)
	}
	if strings.TrimSpace(flag) == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prune()
	st := f.state(sid)
	if st.flag == "" {
		st.flag = flag
		st.at = time.Now()
	}
}

// verifiedFlagFromDelegation pulls a verified flag out of a delegate tool result.
// The shape is either one payload or {results:[{result:{...}}]} for the parallel
// variant, so it walks both.
func verifiedFlagFromDelegation(result json.RawMessage) string {
	var single struct {
		Flag         string `json:"flag"`
		FlagVerified bool   `json:"flag_verified"`
	}
	if json.Unmarshal(result, &single) == nil && single.FlagVerified && single.Flag != "" {
		return single.Flag
	}
	var batch struct {
		Results []struct {
			Result struct {
				Flag         string `json:"flag"`
				FlagVerified bool   `json:"flag_verified"`
			} `json:"result"`
		} `json:"results"`
	}
	if json.Unmarshal(result, &batch) == nil {
		for _, r := range batch.Results {
			if r.Result.FlagVerified && r.Result.Flag != "" {
				return r.Result.Flag
			}
		}
	}
	return ""
}

// preCheck blocks a post-flag call that is not a reporting tool.
func (f *flagStop) preCheck(sid, tool string) (bool, string) {
	if f == nil {
		return false, ""
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prune()
	st := f.state(sid)
	if st.flag == "" || toolsAllowedAfterFlag[tool] {
		return false, ""
	}
	st.redirects++
	return true, flagStopMessage(st.flag, tool, st.redirects)
}

// solvedFlag returns the verified flag for a session, if any. Used by the context
// panel and by delegation so a parent can learn a child's flag without the child
// having to say it in prose.
func (f *flagStop) solvedFlag(sid string) string {
	if f == nil {
		return ""
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state(sid).flag
}

// flagStopMessage is the injected tool_result: it states the answer and what is
// still worth doing.
func flagStopMessage(flag, tool string, redirects int) string {
	var b strings.Builder
	b.WriteString("【prtseek 引擎·已解出，停止推进（执行层强制）】\n")
	b.WriteString("你在本会话中已经通过 verify_flag 校验了 flag：\n\n    " + flag + "\n\n")
	b.WriteString("因此 `" + tool + "` 已被拦截。**继续探索不会产生新答案**，只会消耗预算，并可能让你把这题做坏。\n\n")
	b.WriteString("现在应当收尾：\n")
	b.WriteString("1. 如果需要写 WRITEUP / exp 脚本 → 用 Write（这个仍然允许）。\n")
	b.WriteString("2. 如果你是被派来的子 agent → 用 delegate_agent 把 flag 和关键证据回传给上游。\n")
	b.WriteString("3. 否则**直接给出最终答复**：说明 flag、校验状态、以及最短复现路径。\n\n")
	b.WriteString("这个拦截会一直生效到本轮结束")
	if redirects > 1 {
		fmt.Fprintf(&b, "（这是第 %d 次被拦，换别的探索工具也一样）", redirects)
	}
	b.WriteString("。")
	return b.String()
}
