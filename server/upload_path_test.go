package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The failure this pins: the upload handler wrote to <data>/sessions/90/uploads
// while the agent's working directory is <data>/sessions/conv-90. The agent was
// right to report "attachment not accessible" — the path it was told to open did
// not exist, and the whole first turn was lost.
func TestChatUploadLandsInAgentWorkingDir(t *testing.T) {
	s := newTreeServer(t)
	var convID int64
	if err := s.m.pg.QueryRow(`INSERT INTO conversations(agent_key,title) VALUES('triage','upload test') RETURNING id`).Scan(&convID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.m.pg.Exec(`DELETE FROM conversations WHERE id=$1`, convID) })

	// The frontend sends the bare conversation id.
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	part, _ := form.CreateFormFile("file", "chal.zip")
	_, _ = part.Write([]byte("PK\x03\x04fake"))
	_ = form.Close()

	r := newMultipartRequest(fmt.Sprintf("/?scope=session&id=%d", convID), buf.Bytes(), form.FormDataContentType())
	w := newRecorder()
	s.chatUpload(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}

	var res struct {
		Attachments []chatAttachment `json:"attachments"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Attachments) != 1 {
		t.Fatalf("expected 1 attachment, got %d", len(res.Attachments))
	}

	// The landed directory must be the agent's CWD, i.e. conv-<id>.
	wantDir := filepath.Join(s.m.dir, "sessions", fmt.Sprintf("conv-%d", convID), "uploads")
	got := filepath.Dir(res.Attachments[0].Abs)
	if filepath.Clean(got) != filepath.Clean(wantDir) {
		t.Errorf("uploaded to %s, want %s (the agent's working dir)", got, wantDir)
	}
	if _, err := os.Stat(res.Attachments[0].Abs); err != nil {
		t.Errorf("attachment not on disk at its reported path: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(s.m.dir, "sessions")) })
}

// An id that already carries the conv- prefix must not become conv-conv-N.
func TestChatUploadAcceptsPrefixedID(t *testing.T) {
	s := newTreeServer(t)
	id := "conv-4242"
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	part, _ := form.CreateFormFile("file", "a.txt")
	_, _ = part.Write([]byte("x"))
	_ = form.Close()

	r := newMultipartRequest("/?scope=session&id="+id, buf.Bytes(), form.FormDataContentType())
	w := newRecorder()
	s.chatUpload(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	var res struct {
		Attachments []chatAttachment `json:"attachments"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if !strings.Contains(res.Attachments[0].Abs, "sessions"+string(os.PathSeparator)+"conv-4242"+string(os.PathSeparator)) {
		t.Errorf("unexpected path: %s", res.Attachments[0].Abs)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(s.m.dir, "sessions")) })
}

// The manifest must use the recorded absolute path, not a reconstructed one.
func TestComposeAgentMessagePrefersAbsolutePath(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "actually-here.zip")
	if err := os.WriteFile(real, []byte("PK"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A relative path that would resolve somewhere else entirely.
	atts := []chatAttachment{{Name: "x.zip", Path: "uploads/x.zip", Size: 2, Abs: real}}
	out := composeAgentMessage("看这个", atts, filepath.Join(dir, "wrong-base"))
	if !strings.Contains(out, real) {
		t.Errorf("manifest should name the real path %s:\n%s", real, out)
	}
	if strings.Contains(out, "wrong-base") {
		t.Errorf("manifest must not invent a path:\n%s", out)
	}
	if strings.Contains(out, "不可读") {
		t.Error("an existing file must not be flagged unreadable")
	}
}

// A missing file must be called out rather than silently listed as available.
func TestComposeAgentMessageFlagsMissingFile(t *testing.T) {
	dir := t.TempDir()
	atts := []chatAttachment{{Name: "gone.zip", Path: "uploads/gone.zip", Size: 2, Abs: filepath.Join(dir, "gone.zip")}}
	out := composeAgentMessage("看这个", atts, dir)
	if !strings.Contains(out, "不可读") {
		t.Errorf("a missing attachment must be flagged:\n%s", out)
	}
}
