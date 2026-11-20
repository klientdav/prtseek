package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// A child must get its own wall-clock budget, not the remainder of its parent's.
//
// The measured failure: delegateConversation derived its context from the
// parent's tool context with context.WithTimeout. WithTimeout can only shorten a
// deadline, so a parent delegating 9 minutes into a 20-minute run silently gave
// its child 11 minutes — the child was killed mid-tool and the parent reported
// "上游 context 到达 deadline" with no named cause.
func TestDetachDeadlineExtendsBudget(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	child, stop := detachDeadline(parent)
	defer stop()

	if _, ok := child.Deadline(); ok {
		t.Fatal("child must not inherit the parent's deadline")
	}
	if err := child.Err(); err != nil {
		t.Fatalf("fresh child context should be live: %v", err)
	}
	// It must outlive the parent's own budget running out: that is the parent's
	// arithmetic, not the child's.
	time.Sleep(300 * time.Millisecond)
	if child.Err() != nil {
		t.Fatalf("child was cut short by the parent's budget: %v", child.Err())
	}
}

// A real cancellation (user stop, task delete, shutdown) must still reach the
// child — pressing Stop has to stop the whole tree.
func TestDetachDeadlineForwardsCancellation(t *testing.T) {
	parent, cancel := context.WithCancelCause(context.Background())
	child, stop := detachDeadline(parent)
	defer stop()
	cancel(context.Canceled)
	deadline := time.Now().Add(2 * time.Second)
	for child.Err() == nil {
		if time.Now().After(deadline) {
			t.Fatal("parent cancellation must propagate to the child")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDetachDeadlineForwardsCTFRunDeadline(t *testing.T) {
	parent, cancel := context.WithCancelCause(context.Background())
	child, stop := detachDeadline(parent)
	defer stop()
	cancel(agent.AbortCTFRunDeadline)
	select {
	case <-child.Done():
		if !errors.Is(context.Cause(child), agent.AbortCTFRunDeadline) {
			t.Fatalf("child cause = %v, want CTF run deadline", context.Cause(child))
		}
	case <-time.After(time.Second):
		t.Fatal("CTF run deadline must stop delegated descendants")
	}
}

// A parent with no deadline needs no wrapper at all.
func TestDetachDeadlineNoopWithoutDeadline(t *testing.T) {
	parent := context.Background()
	child, stop := detachDeadline(parent)
	defer stop()
	if child != parent {
		t.Fatal("context without a deadline should be returned unchanged")
	}
}

// stall detection must fire on the shape that precedes every measured dead end.
func TestDeriveStallDetectsLoop(t *testing.T) {
	loop := []string{
		"Bash|python scan.py", "Bash|python scan.py", "Bash|python scan.py",
		"Bash|ls", "Read|/tmp/x",
	}
	v := deriveStall(loop)
	if v == nil || !v.Repeated {
		t.Fatalf("3-of-5 identical actions must be flagged: %+v", v)
	}
	if v.Count != 3 {
		t.Errorf("count = %d, want 3", v.Count)
	}

	// Genuine iteration: same tool, different second word, is not a loop.
	progress := []string{"Bash|python a.py", "Bash|python b.py", "Bash|rg key", "Bash|python c.py"}
	if v := deriveStall(progress); v.Repeated {
		t.Errorf("varied work flagged as a stall: %+v", v)
	}

	// Too little data to judge.
	if v := deriveStall([]string{"Bash|ls"}); v == nil || v.Repeated {
		t.Errorf("one action must not be a stall: %+v", v)
	}
}

// toolSignature must collapse volatile arguments so cosmetic retries collide.
func TestToolSignatureNormalizes(t *testing.T) {
	a := toolSignature("Bash", `{"command":"python solve.py --timeout 5","timeout_ms":5000,"run_in_background":true}`)
	b := toolSignature("Bash", `{"command":"python solve.py --timeout 9","timeout_ms":9000}`)
	if a != b {
		t.Errorf("cosmetic differences must not change the signature:\n a=%q\n b=%q", a, b)
	}
	c := toolSignature("Bash", `{"command":"python other.py"}`)
	if a == c {
		t.Error("a different script must produce a different signature")
	}
}

// A parent must not be able to end a conversation outside its own delegation
// tree: the id arrives from model output, so it is untrusted.
func TestStopChildOwnershipCheck(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	parent, err := pg.CreateConversation("solver", "parent", nil)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := pg.CreateConversation("solver", "unrelated", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id IN ($1,$2)`, parent.ID, foreign.ID) })

	tool := s.stopChildTool(parent)
	in, _ := json.Marshal(map[string]any{"conversation_id": foreign.ID, "reason": "test"})
	res, err := tool.Call(context.Background(), in, nil)
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if !res.IsError {
		t.Fatal("stopping a conversation outside the tree must be refused")
	}
	if !strings.Contains(res.Flatten(), "不在本会话的委派树下") {
		t.Errorf("unexpected message: %s", res.Flatten())
	}
}

// stop_child must never interrupt a parent that is not a CTF role.
func TestStopChildExposedOnlyToDelegators(t *testing.T) {
	s := &Server{}
	for _, key := range []string{"triage", "command", "solver", "writeup"} {
		var found bool
		for _, tl := range s.conversationTools(&db.Conversation{AgentKey: key})(context.Background(), key) {
			if tl.Name() == "stop_child" {
				found = true
			}
		}
		if !found {
			t.Errorf("%s cannot stop a stuck child", key)
		}
	}
}

// The benchmark's biggest failure, reproduced: eleven conversations in one
// delegation tree all ended in the same minute, every one reporting
// "上游 context 到达 deadline". That is not eleven unlucky runs — the children
// shared the parent's deadline, so when the root's budget ran out the whole tree
// died together. Each level must get its own budget.
func TestDetachedDeadlineDoesNotCascade(t *testing.T) {
	root, cancelRoot := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancelRoot()

	// A parent turn derives its tool context from the run, as harness does.
	parentTool := root

	// Level 1 child: own budget, parent deadline detached.
	child1, stop1 := detachDeadline(parentTool)
	defer stop1()
	child1, cancel1 := context.WithTimeoutCause(child1, 5*time.Second, nil)
	defer cancel1()

	// Level 2 child: derives from level 1's tool context, detaches again.
	child2, stop2 := detachDeadline(child1)
	defer stop2()
	child2, cancel2 := context.WithTimeoutCause(child2, 5*time.Second, nil)
	defer cancel2()

	time.Sleep(300 * time.Millisecond) // root budget long gone

	if child1.Err() != nil {
		t.Fatalf("level 1 child died with the root: %v", child1.Err())
	}
	if child2.Err() != nil {
		t.Fatalf("level 2 child died with the root: %v", child2.Err())
	}
}

// The judgement-model setting must round-trip, and pointing it at a missing
// profile must be refused rather than silently stored.
func TestAdvisorProfileSetting(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg

	if got := s.advisorProfileID(); got != 0 {
		t.Fatalf("unset should be 0, got %d", got)
	}
	if err := s.setAdvisorProfile(999999); err == nil {
		t.Error("a non-existent profile must be refused")
	}
	p, err := pg.SaveProfile(&db.LLMProfile{Name: "judge-" + t.Name(), Format: "openai", Model: "strong", APIKey: "sk-test-1234", Streaming: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM llm_profiles WHERE id=$1`, p) })

	if err := s.setAdvisorProfile(p); err != nil {
		t.Fatal(err)
	}
	if got := s.advisorProfileID(); got != p {
		t.Errorf("advisorProfileID = %d, want %d", got, p)
	}
	// 0 clears it.
	if err := s.setAdvisorProfile(0); err != nil {
		t.Fatal(err)
	}
	if got := s.advisorProfileID(); got != 0 {
		t.Errorf("after clear = %d, want 0", got)
	}
}

// A parent that guesses which files a child produced reads paths that never
// existed. Measured: work-36/AccessLogValve.html, a.out, a.py — three failures
// on files no child ever wrote. check_children must say what actually exists.
func TestChildArtifactsListsRealFiles(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	child, err := pg.CreateConversation("solver", "artifact child", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, child.ID) })

	root := filepath.Join(s.m.dir, "sessions", s.convBusyKey(child.ID))
	if err := os.MkdirAll(filepath.Join(root, "cmd-output"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".research"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"FINAL.txt", "probe.py", "notes.md"} {
		if err := os.WriteFile(filepath.Join(root, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Machinery must not be listed as a deliverable.
	if err := os.WriteFile(filepath.Join(root, "cmd-output", "output-1.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := childArtifacts(s, child.ID)
	want := map[string]bool{"FINAL.txt": true, "probe.py": true, "notes.md": true}
	if len(got) != len(want) {
		t.Fatalf("artifacts = %v, want %v", got, want)
	}
	for _, g := range got {
		if !want[g] {
			t.Errorf("unexpected artifact %q", g)
		}
	}
}

// buildChildrenFixture creates n children under one parent, each with `files`
// artifact files, so worst-case payloads can be measured.
func buildChildrenFixture(t *testing.T, s *Server, n, files int) (*db.Conversation, []int64) {
	t.Helper()
	pg := s.m.pg
	parent, err := pg.CreateConversation("command", "ctx parent", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, parent.ID) })
	var ids []int64
	for i := 0; i < n; i++ {
		child, err := pg.CreateConversation("solver", "child", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pg.Exec(`INSERT INTO conversation_delegations(parent_id,child_id) VALUES($1,$2)`, parent.ID, child.ID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, child.ID) })
		root := filepath.Join(s.m.dir, "sessions", s.convBusyKey(child.ID))
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		for f := 0; f < files; f++ {
			name := filepath.Join(root, fmt.Sprintf("%s-%03d.txt", strings.Repeat("d", 40), f))
			if err := os.WriteFile(name, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		// Give each child many bulky tool calls so the digest's per-child cost is
		// realistic (a real solver's tail is long; a 2-record stub is not).
		big := strings.Repeat("很长的子会话输出内容", 60)
		for k := 0; k < 12; k++ {
			if _, err := pg.AppendConvActivity(child.ID, db.Activity{Kind: "tool_use", Tool: "Bash", Detail: big}); err != nil {
				t.Fatal(err)
			}
			if _, err := pg.AppendConvActivity(child.ID, db.Activity{Kind: "tool_result", Tool: "Bash", Detail: big}); err != nil {
				t.Fatal(err)
			}
		}
		ids = append(ids, child.ID)
	}
	return parent, ids
}

// THE CONTEXT BOMB. A digest over many children with many files each must stay
// inside its ceiling — measured before this fix at 219k chars for 8 children.
func TestCheckChildrenDigestIsBounded(t *testing.T) {
	s := newTreeServer(t)
	parent, _ := buildChildrenFixture(t, s, 12, 60)
	tool := s.checkChildrenTool(parent)
	res, err := tool.Call(context.Background(), json.RawMessage(`{"limit":20}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("call failed: %s", res.Flatten())
	}
	body := res.Flatten()
	if len(body) > checkChildrenMaxChars+800 {
		t.Errorf("digest payload = %d chars, ceiling is %d", len(body), checkChildrenMaxChars)
	}
	// The elision must be stated, not silent.
	if !strings.Contains(body, "省略") && !strings.Contains(body, "只展开") {
		t.Errorf("truncation must be visible:\n%.400s", body)
	}
}

// A detail call for one child is bounded too, and reports the artifact COUNT
// rather than inlining a file list.
func TestCheckChildrenDetailIsBounded(t *testing.T) {
	s := newTreeServer(t)
	parent, ids := buildChildrenFixture(t, s, 2, 60)
	tool := s.checkChildrenTool(parent)
	in, _ := json.Marshal(map[string]any{"conversation_id": ids[0]})
	res, err := tool.Call(context.Background(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("call failed: %s", res.Flatten())
	}
	body := res.Flatten()
	if len(body) > checkChildrenMaxChars {
		t.Errorf("detail payload = %d chars, ceiling is %d", len(body), checkChildrenMaxChars)
	}
	if !strings.Contains(body, "artifact_count") {
		t.Errorf("detail should carry the artifact count: %.300s", body)
	}
	// The file list itself must NOT be inlined.
	if strings.Contains(body, `"artifacts":[`) {
		t.Error("detail must not inline the file list; that is what artifacts=true is for")
	}
}

// artifacts=true returns the real names, capped, with a pointer for the rest.
func TestCheckChildrenArtifactsOnRequest(t *testing.T) {
	s := newTreeServer(t)
	parent, ids := buildChildrenFixture(t, s, 1, 120)
	tool := s.checkChildrenTool(parent)
	in, _ := json.Marshal(map[string]any{"conversation_id": ids[0], "artifacts": true})
	res, err := tool.Call(context.Background(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("call failed: %s", res.Flatten())
	}
	body := res.Flatten()
	if !strings.Contains(body, "artifact_count") || !strings.Contains(body, `"artifacts":[`) {
		t.Errorf("artifacts call should list names: %.300s", body)
	}
	if len(body) > childArtifactChars+1200 {
		t.Errorf("artifact list = %d chars, ceiling is %d", len(body), childArtifactChars)
	}
	if !strings.Contains(body, "只列出") {
		t.Errorf("capped list must say so: %.300s", body)
	}
}

// A child outside the tree cannot be inspected for artifacts either.
func TestCheckChildrenArtifactsOwnership(t *testing.T) {
	s := newTreeServer(t)
	parent, _ := buildChildrenFixture(t, s, 1, 1)
	foreign, err := s.m.pg.CreateConversation("solver", "unrelated", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.m.pg.Exec(`DELETE FROM conversations WHERE id=$1`, foreign.ID) })
	tool := s.checkChildrenTool(parent)
	in, _ := json.Marshal(map[string]any{"conversation_id": foreign.ID, "artifacts": true})
	res, _ := tool.Call(context.Background(), in, nil)
	if !res.IsError {
		t.Fatal("artifacts of a conversation outside the tree must be refused")
	}
}

// The digest must not carry the expensive detail fields at all.
func TestCheckChildrenDigestOmitsDetailFields(t *testing.T) {
	s := newTreeServer(t)
	parent, _ := buildChildrenFixture(t, s, 3, 5)
	tool := s.checkChildrenTool(parent)
	res, _ := tool.Call(context.Background(), json.RawMessage(`{}`), nil)
	body := res.Flatten()
	for _, banned := range []string{`"last_text"`, `"last_result"`, `"shared_observations"`, `"artifacts"`} {
		if strings.Contains(body, banned) {
			t.Errorf("digest must not carry %s: %.300s", banned, body)
		}
	}
}

// The probe cache must be keyed by the SELECTED PROFILE, not just the kind.
// Switching the vision model and reopening the page used to show the OLD model's
// healthy result — false reassurance about exactly the thing being checked.
func TestProbeCacheKeyIncludesProfile(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	a, err := pg.SaveProfile(&db.LLMProfile{Name: "probe-a-" + t.Name(), Format: "openai", Model: "m-a", APIKey: "sk-a-1234", Streaming: true})
	if err != nil {
		t.Fatal(err)
	}
	b, err := pg.SaveProfile(&db.LLMProfile{Name: "probe-b-" + t.Name(), Format: "openai", Model: "m-b", APIKey: "sk-b-1234", Streaming: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM llm_profiles WHERE id IN ($1,$2)`, a, b) })

	if err := s.setVisionProfile(a); err != nil {
		t.Fatal(err)
	}
	if got := s.specialProfileID("vision"); got != a {
		t.Fatalf("specialProfileID = %d, want %d", got, a)
	}
	if err := s.setVisionProfile(b); err != nil {
		t.Fatal(err)
	}
	if got := s.specialProfileID("vision"); got != b {
		t.Fatalf("after switch specialProfileID = %d, want %d", got, b)
	}

	// Prime the cache for profile A under its key, then confirm B does not read it.
	s.probeMu.Lock()
	s.probeCache = map[string]probeCacheEntry{
		"vision:" + strconv.FormatInt(a, 10): {at: time.Now(), res: probeResult{OK: true, ProfileID: a, Model: "m-a"}},
	}
	s.probeMu.Unlock()
	res := s.probeSpecial(context.Background(), "vision", false)
	if res.FromCache && res.ProfileID == a {
		t.Fatal("cache from profile A was served while profile B is selected")
	}
}
