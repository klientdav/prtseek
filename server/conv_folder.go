package server

// Task folders (任务夹) HTTP surface.
//
// A folder groups conversations and carries one free-form clue page the operator
// writes while solving: measured facts, offsets, screenshots, half-formed ideas.
// The clue page is a document, not agent state — nothing here reaches the model
// unless the operator copies it into a message.

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Autumn-27/artex/db"
)

const (
	maxFolderNameRunes = 120
	maxClueBytes       = 512 << 10 // 512 KiB of Markdown is far past useful
	maxClueImageBytes  = 20 << 20  // 20 MiB per image
)

// clueImageMIME maps the extensions a clue page may embed to their content type.
// Restricted on purpose: this endpoint serves bytes back to the browser, so an
// uploaded .html/.svg would become a stored-XSS primitive on the app's own origin.
var clueImageMIME = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".bmp":  "image/bmp",
}

// pickImageExt returns the canonical extension for an uploaded clue image, or ""
// when the type is not allowed.
func pickImageExt(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if _, ok := clueImageMIME[ext]; ok {
		return ext
	}
	return ""
}

func (s *Server) convFolderRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/conv-folders", s.listConvFolders)
	mux.HandleFunc("POST /api/conv-folders", s.createConvFolder)
	mux.HandleFunc("PATCH /api/conv-folders/{id}", s.updateConvFolder)
	mux.HandleFunc("DELETE /api/conv-folders/{id}", s.deleteConvFolder)
	mux.HandleFunc("POST /api/conv-folders/delete/batch", s.deleteConvFoldersBatch)
	mux.HandleFunc("POST /api/conv-folders/{id}/conversations", s.assignFolderConversation)
	// Clue-page images. Served from the data dir, never from the web root, so a
	// file dropped here can never shadow a real UI asset.
	mux.HandleFunc("POST /api/conv-folders/{id}/assets", s.uploadClueImage)
	mux.HandleFunc("GET /api/clue-assets/{id}/{name}", s.serveClueImage)
}

func (s *Server) listConvFolders(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	includeArchived := r.URL.Query().Get("archived") == "1"
	folders, err := pg.ListConvFolders(includeArchived)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if folders == nil {
		folders = []db.ConvFolder{}
	}
	writeJSON(w, 200, map[string]any{"folders": folders})
}

func (s *Server) createConvFolder(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if utf8.RuneCountInString(strings.TrimSpace(req.Name)) > maxFolderNameRunes {
		writeErr(w, 400, fmt.Sprintf("任务名最多 %d 个字符", maxFolderNameRunes))
		return
	}
	folder, err := pg.CreateConvFolder(req.Name, req.Description)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, folder)
}

func (s *Server) updateConvFolder(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "bad folder id")
		return
	}
	var req struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
		Clue        *string `json:"clue_markdown"`
		Pinned      *bool   `json:"pinned"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if req.Name != nil {
		trimmed := strings.TrimSpace(*req.Name)
		if trimmed == "" {
			writeErr(w, 400, "任务名不能为空")
			return
		}
		if utf8.RuneCountInString(trimmed) > maxFolderNameRunes {
			writeErr(w, 400, fmt.Sprintf("任务名最多 %d 个字符", maxFolderNameRunes))
			return
		}
		req.Name = &trimmed
	}
	if req.Clue != nil && len(*req.Clue) > maxClueBytes {
		writeErr(w, 413, fmt.Sprintf("线索页内容过大（上限 %d KB）", maxClueBytes>>10))
		return
	}
	folder, err := pg.UpdateConvFolder(id, req.Name, req.Description, req.Clue, req.Pinned)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if folder == nil {
		writeErr(w, 404, "任务不存在")
		return
	}
	writeJSON(w, 200, folder)
}

// deleteConvFolder removes the folder only. Its conversations survive and become
// unfiled — a folder is a view over conversations, not their owner.
func (s *Server) deleteConvFolder(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "bad folder id")
		return
	}
	if err := pg.DeleteConvFolder(id); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if err := os.RemoveAll(s.clueAssetDir(id)); err != nil {
		log.Printf("[folder] remove clue assets: %v", err)
	}
	writeJSON(w, 200, map[string]any{"deleted": id})
}

// deleteConvFoldersBatch removes several folders in one call. Like the single
// delete, the conversations inside them survive and fall back to 未归类 — a
// folder is a view over conversations, not their owner, and tidying tasks must
// never destroy threads.
func (s *Server) deleteConvFoldersBatch(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		IDs []int64 `json:"ids"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	ids := make([]int64, 0, len(req.IDs))
	seen := map[int64]struct{}{}
	for _, id := range req.IDs {
		if id <= 0 {
			writeErr(w, 400, "任务 id 无效")
			return
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 || len(ids) > 100 {
		writeErr(w, 400, "ids 数量必须为 1-100")
		return
	}
	type item struct {
		ID  int64 `json:"id"`
		OK  bool  `json:"ok"`
		Err string `json:"error,omitempty"`
	}
	out := make([]item, 0, len(ids))
	for _, id := range ids {
		if err := pg.DeleteConvFolder(id); err != nil {
			out = append(out, item{ID: id, Err: err.Error()})
			continue
		}
		if err := os.RemoveAll(s.clueAssetDir(id)); err != nil {
			log.Printf("[folder] remove clue assets %d: %v", id, err)
		}
		out = append(out, item{ID: id, OK: true})
	}
	writeJSON(w, 200, map[string]any{"items": out})
}

// assignFolderConversation files a conversation into a folder (id 0 = unfile).
func (s *Server) assignFolderConversation(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	folderID, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad folder id")
		return
	}
	var req struct {
		ConversationID int64 `json:"conversation_id"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if req.ConversationID <= 0 {
		writeErr(w, 400, "conversation_id 不能为空")
		return
	}
	if _, err := pg.GetConversation(req.ConversationID); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if err := pg.SetConversationFolder(req.ConversationID, folderID); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// clueAssetDir is where a folder's clue images live on disk.
func (s *Server) clueAssetDir(folderID int64) string {
	return filepath.Join(s.m.dir, "clue-assets", strconv.FormatInt(folderID, 10))
}

// uploadClueImage accepts one image for the clue page and returns the Markdown
// snippet to paste. Returns a ready-to-embed URL rather than a relative path so
// the operator can also open it directly.
func (s *Server) uploadClueImage(w http.ResponseWriter, r *http.Request) {
	folderID, ok := pathInt(r, "id")
	if !ok || folderID <= 0 {
		writeErr(w, 400, "bad folder id")
		return
	}
	pg := s.pg(w)
	if pg == nil {
		return
	}
	if f, err := pg.GetConvFolder(folderID); err != nil || f == nil {
		writeErr(w, 404, "任务不存在")
		return
	}
	dir := s.clueAssetDir(folderID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeErr(w, 500, "建目录失败: "+err.Error())
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxClueImageBytes)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeErr(w, 400, "解析上传失败或超出大小限制: "+err.Error())
		return
	}
	files := r.MultipartForm.File["file"]
	if len(files) == 0 {
		writeErr(w, 400, "缺少上传文件(表单字段 file)")
		return
	}
	hdr := files[0]
	ext := pickImageExt(hdr.Filename)
	if ext == "" {
		writeErr(w, 400, "只支持图片：png / jpg / jpeg / gif / webp / bmp")
		return
	}
	// Random name: an operator pasting the same screenshot twice should get two
	// distinct files (so deleting one does not silently break the other), and a
	// predictable name would let one folder's page reference another's asset.
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		writeErr(w, 500, "生成文件名失败")
		return
	}
	name := hex.EncodeToString(raw[:]) + ext
	dest := filepath.Join(dir, name)
	if err := saveUpload(hdr, dest); err != nil {
		writeErr(w, 500, "保存失败: "+err.Error())
		return
	}
	base := filepath.Base(hdr.Filename)
	url := fmt.Sprintf("/api/clue-assets/%d/%s", folderID, name)
	writeJSON(w, 200, map[string]any{
		"url":      url,
		"name":     name,
		"filename": base,
		"markdown": fmt.Sprintf("![%s](%s)", base, url),
		"size":     hdr.Size,
	})
}

// serveClueImage streams a stored clue image back with its declared type.
func (s *Server) serveClueImage(w http.ResponseWriter, r *http.Request) {
	folderID, ok := pathInt(r, "id")
	if !ok || folderID <= 0 {
		writeErr(w, 400, "bad folder id")
		return
	}
	name := filepath.Base(r.PathValue("name"))
	// filepath.Base already strips traversal; re-check anyway, since this path is
	// the only place raw user input reaches the filesystem read side.
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		writeErr(w, 400, "bad asset name")
		return
	}
	ext := strings.ToLower(filepath.Ext(name))
	mime, ok := clueImageMIME[ext]
	if !ok {
		writeErr(w, 403, "unsupported asset type")
		return
	}
	path := filepath.Join(s.clueAssetDir(folderID), name)
	f, err := os.Open(path)
	if err != nil {
		writeErr(w, 404, "asset not found")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		writeErr(w, 404, "asset not found")
		return
	}
	w.Header().Set("Content-Type", mime)
	// Immutable: the filename is random per upload, so the bytes never change.
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	// Never let the browser sniff this into something executable.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, name, st.ModTime(), f)
}
