package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
)

func TestConvFolderCRUD(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg

	// create
	w := postJSON(t, s.createConvFolder, `{"name":"强网杯-ThemeForge","description":"web+pwn"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	var folder struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &folder); err != nil {
		t.Fatal(err)
	}
	if folder.Name != "强网杯-ThemeForge" {
		t.Errorf("name = %q", folder.Name)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conv_folders WHERE id=$1`, folder.ID) })

	// a folder with no name gets a default rather than failing
	w = postJSON(t, s.createConvFolder, `{"name":"   "}`)
	var fallback struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &fallback)
	if fallback.Name != "新任务" {
		t.Errorf("blank name should default to 新任务, got %q", fallback.Name)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conv_folders WHERE id=$1`, fallback.ID) })

	// clue round-trip
	w = patchJSON(t, s.updateConvFolder, folder.ID, `{"clue_markdown":"## 文件\n- p.bin 4F5E12A0"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("patch clue: %d %s", w.Code, w.Body)
	}
	got, err := pg.GetConvFolder(folder.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.ClueMarkdown, "4F5E12A0") {
		t.Errorf("clue not saved: %q", got.ClueMarkdown)
	}

	// empty name is rejected on update
	w = patchJSON(t, s.updateConvFolder, folder.ID, `{"name":"  "}`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("blank rename should be 400, got %d", w.Code)
	}
}

// Deleting a folder must NOT delete its conversations — a folder is a view.
func TestDeleteConvFolderKeepsConversations(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	folder, err := pg.CreateConvFolder("delete-me", "")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := pg.CreateConversation("solver", "survives", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := pg.SetConversationFolder(conv.ID, folder.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, conv.ID) })

	w := deleteReq(s.deleteConvFolder, folder.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if c, err := pg.GetConversation(conv.ID); err != nil || c == nil {
		t.Fatalf("conversation must survive folder deletion: %v", err)
	}
	if fid := pg.ConversationFolder(conv.ID); fid != 0 {
		t.Errorf("conversation should be unfiled after folder deletion, folder=%d", fid)
	}
}

// A child conversation joins its parent's folder at delegation time.
func TestDelegatedChildInheritsFolder(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	folder, _ := pg.CreateConvFolder("tree-folder", "")
	parent, _ := pg.CreateConversation("command", "parent", nil)
	child, _ := pg.CreateConversation("solver", "child", nil)
	if err := pg.SetConversationFolder(parent.ID, folder.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM conversations WHERE id IN ($1,$2)`, parent.ID, child.ID)
		_, _ = pg.Exec(`DELETE FROM conv_folders WHERE id=$1`, folder.ID)
	})
	// Mirror what delegateConversation does.
	if fid := pg.ConversationFolder(parent.ID); fid > 0 {
		if err := pg.SetConversationFolderIfUnfiled(child.ID, fid); err != nil {
			t.Fatal(err)
		}
	}
	if got := pg.ConversationFolder(child.ID); got != folder.ID {
		t.Errorf("child folder = %d, want %d", got, folder.ID)
	}

	// An explicitly-filed child must not be moved by a later delegation.
	other, _ := pg.CreateConvFolder("other", "")
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM conv_folders WHERE id=$1`, other.ID) })
	if err := pg.SetConversationFolder(child.ID, other.ID); err != nil {
		t.Fatal(err)
	}
	if err := pg.SetConversationFolderIfUnfiled(child.ID, folder.ID); err != nil {
		t.Fatal(err)
	}
	if got := pg.ConversationFolder(child.ID); got != other.ID {
		t.Errorf("explicit filing must win: folder=%d, want %d", got, other.ID)
	}
}

// The conversation list carries folder_id so the sidebar can group.
func TestConversationListExposesFolder(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	folder, _ := pg.CreateConvFolder("list-folder", "")
	conv, _ := pg.CreateConversation("solver", "filed conv", nil)
	if err := pg.SetConversationFolder(conv.ID, folder.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, conv.ID)
		_, _ = pg.Exec(`DELETE FROM conv_folders WHERE id=$1`, folder.ID)
	})
	w := retestRequest(s.pgListConversations, http.MethodGet, 0, "")
	var body struct {
		Conversations []conversationListItem `json:"conversations"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, item := range body.Conversations {
		if item.ID == conv.ID {
			if item.FolderID == nil || *item.FolderID != folder.ID {
				t.Fatalf("folder_id = %v, want %d", item.FolderID, folder.ID)
			}
			return
		}
	}
	t.Fatal("conversation not found in list")
}

// Clue images round-trip through upload and are served with a safe type.
func TestClueImageUploadAndServe(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	folder, _ := pg.CreateConvFolder("img-folder", "")
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM conv_folders WHERE id=$1`, folder.ID)
		_ = removeAllQuiet(s.clueAssetDir(folder.ID))
	})

	png := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("\x00", 64))
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	part, _ := form.CreateFormFile("file", "shot.png")
	_, _ = part.Write(png)
	_ = form.Close()

	r := newMultipartRequest("/", buf.Bytes(), form.FormDataContentType())
	r.SetPathValue("id", fmt.Sprint(folder.ID))
	w := newRecorder()
	s.uploadClueImage(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	var res struct {
		URL      string `json:"url"`
		Markdown string `json:"markdown"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.URL, fmt.Sprintf("/api/clue-assets/%d/", folder.ID)) {
		t.Errorf("unexpected url %q", res.URL)
	}
	if !strings.Contains(res.Markdown, res.URL) {
		t.Errorf("markdown must embed the url: %q", res.Markdown)
	}

	// serve it back
	name := res.URL[strings.LastIndex(res.URL, "/")+1:]
	gr := newPathRequest("/", map[string]string{"id": fmt.Sprint(folder.ID), "name": name})
	gw := newRecorder()
	s.serveClueImage(gw, gr)
	if gw.Code != http.StatusOK {
		t.Fatalf("serve: %d %s", gw.Code, gw.Body)
	}
	if ct := gw.Header().Get("Content-Type"); ct != "image/png" {
		t.Errorf("content-type = %q", ct)
	}
	if gw.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("must send nosniff")
	}
}

// An HTML/SVG upload must be refused: this endpoint serves bytes on the app's own
// origin, so anything executable would be stored XSS.
func TestClueImageRejectsExecutableTypes(t *testing.T) {
	s := newTreeServer(t)
	pg := s.m.pg
	folder, _ := pg.CreateConvFolder("xss-folder", "")
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM conv_folders WHERE id=$1`, folder.ID)
		_ = removeAllQuiet(s.clueAssetDir(folder.ID))
	})
	for _, name := range []string{"evil.html", "evil.svg", "evil.js"} {
		var buf bytes.Buffer
		form := multipart.NewWriter(&buf)
		part, _ := form.CreateFormFile("file", name)
		_, _ = part.Write([]byte("<script>alert(1)</script>"))
		_ = form.Close()
		r := newMultipartRequest("/", buf.Bytes(), form.FormDataContentType())
		r.SetPathValue("id", fmt.Sprint(folder.ID))
		w := newRecorder()
		s.uploadClueImage(w, r)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s should be rejected, got %d", name, w.Code)
		}
	}
}
