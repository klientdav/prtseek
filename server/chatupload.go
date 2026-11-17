package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// maxChatUpload caps a single chat-attachment upload request (memory + spill).
const maxChatUpload = 128 << 20 // 128 MiB

// safeChatID guards the {id} path segment against traversal — task ids are numeric,
// session ids are alnum/_/- ; anything with "/" or ".." is rejected.
var safeChatID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// chatAttachment is one uploaded file as the frontend + agent see it. Path is relative
// to the chat's working dir (e.g. "uploads/report.txt"), which is the agent's CWD, so
// it can Read/Bash the file directly; Name/Size drive the UI card.
type chatAttachment struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	// Abs 是落盘的绝对路径(m.dir 已是绝对)。建任务前暂存(scope=staging)时前端要用它把
	// 提示词写进描述;task/session 走 composeAgentMessage 在后端拼路径,不依赖此字段。
	Abs string `json:"abs,omitempty"`
}

// chatUpload implements method-1 file support: it saves one or more files into a chat's
// working dir under uploads/, so the agent opens them with its existing Read/Bash tools
// and the sent message carries their paths. No LLM-layer change, no multimodal.
//
// POST /api/chat/upload?scope=task|session|staging&id=<id>, multipart field "file"
// (repeatable). Returns {attachments:[{name,path,size,abs}]}. Target dir mirrors the
// agent CWD layout:
//
//	scope=task    → <workDir>/tasks/<id>/uploads/
//	scope=session → <workDir>/sessions/<id>/uploads/
//	scope=staging → <workDir>/drafts/<id>/uploads/   (建任务前暂存:任务尚无 ID,
//	                文件先落这里,前端按返回的 abs 绝对路径写进任务描述)
func (s *Server) chatUpload(w http.ResponseWriter, r *http.Request) {
	var sub string
	taskScoped := false
	switch r.URL.Query().Get("scope") {
	case "task":
		sub = "tasks"
		taskScoped = true
	case "session":
		sub = "sessions"
	case "staging":
		sub = "drafts"
	default:
		writeErr(w, 400, "scope 必须是 task / session / staging")
		return
	}
	id := r.URL.Query().Get("id")
	if !safeChatID.MatchString(id) {
		writeErr(w, 400, "非法 id")
		return
	}
	if taskScoped {
		if s.m.ResolveTask(id) == nil {
			writeErr(w, 404, "task not found")
			return
		}
		if !s.engine.beginTaskOperation(id) {
			writeErr(w, http.StatusConflict, "任务正在删除，无法上传附件")
			return
		}
		defer s.engine.decInflight(id)
	}
	// 会话附件的落盘目录必须与 agent 的工作目录一致。
	//
	// agent 的 CWD 是 <workDir>/sessions/conv-<id>（agent/chat.go 用 busyKey 拼），
	// 而前端上传时传的是裸会话 id（"90"）。早期这里直接拼 sessions/<id>，于是文件
	// 落在 sessions/90/uploads/，agent 却在 sessions/conv-90/ 里找 —— 它报告「附件
	// 不可访问」是完全正确的，因为那个路径确实不存在。
	//
	// 统一按 conv-<id> 落盘即与 agent 的 CWD 对齐；若传进来的 id 已经带了前缀也接受，
	// 避免调用方与存储布局耦合。
	if sub == "sessions" && !strings.HasPrefix(id, "conv-") {
		id = "conv-" + id
	}
	dir := filepath.Join(s.m.dir, sub, id, "uploads")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeErr(w, 500, "建目录失败: "+err.Error())
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxChatUpload)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeErr(w, 400, "解析上传失败或超出大小限制: "+err.Error())
		return
	}
	files := r.MultipartForm.File["file"]
	if len(files) == 0 {
		writeErr(w, 400, "缺少上传文件(表单字段 file)")
		return
	}
	out := make([]chatAttachment, 0, len(files))
	for _, hdr := range files {
		name := filepath.Base(hdr.Filename) // strip any path component
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			continue
		}
		dest := uniqueUploadPath(dir, shellSafeName(name))
		if err := saveUpload(hdr, dest); err != nil {
			writeErr(w, 500, "保存失败: "+err.Error())
			return
		}
		base := filepath.Base(dest)
		out = append(out, chatAttachment{Name: base, Path: "uploads/" + base, Size: hdr.Size, Abs: dest})
	}
	writeJSON(w, 200, map[string]any{"attachments": out})
}

// uniqueUploadPath returns dir/name, or dir/name-1, dir/name-2… when it already exists,
// so re-uploading the same filename never clobbers a prior attachment.
// shellSafeName makes an uploaded filename safe to appear in a shell command.
//
// Why this matters: the upload name becomes part of an absolute path the AGENT
// is told to use, and the agent then writes that path into Bash/PowerShell. A
// browser attachment called "logd_x (1).zip" contains a space and parentheses —
// PowerShell parses the parenthesis, Bash splits on the space — so every command
// the agent composes around it fails. Observed in practice: five consecutive
// failed `ls`/`file` calls on one attachment, which then burned the whole run.
//
// We do NOT delete information: the original name is still shown in the UI card
// (`chatAttachment.Name` keeps it) and in the message manifest. Only the on-disk
// component is normalised, because that is the part that reaches a shell.
func shellSafeName(name string) string {
	// filepath.Ext("...") is "." — a dot-only name has no real extension, and
	// taking one leaves a dangling "." in the stem. Treat it as extension-less.
	ext := filepath.Ext(name)
	if strings.Trim(ext, ".") == "" {
		ext = ""
	}
	stem := strings.TrimSuffix(name, ext)
	var b strings.Builder
	for _, r := range stem {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		case r > 0x7f:
			// Keep CJK: it is shell-safe once quoted, and dropping it would make
			// every Chinese filename collide into the same stem.
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	// Trim only separators that would be inert or misleading at the EDGES. An
	// empty/"".".." stem is fully replaced, not trimmed into a dangling dot.
	clean := strings.Trim(b.String(), ".")
	if clean == "" || strings.Trim(clean, "._-") == "" {
		clean = "upload"
	}
	// Bound the length so the full path stays well under Windows' 260-char limit
	// even when nested several directories deep.
	if r := []rune(clean); len(r) > 80 {
		clean = string(r[:80])
	}
	return clean + ext
}

func uniqueUploadPath(dir, name string) string {
	dest := filepath.Join(dir, name)
	if _, err := os.Stat(dest); os.IsNotExist(err) {
		return dest
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; ; i++ {
		cand := filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, i, ext))
		if _, err := os.Stat(cand); os.IsNotExist(err) {
			return cand
		}
	}
}

// composeAgentMessage appends an attachment manifest to the user's message so the agent
// knows which files were uploaded and where to Read them. baseDir is the agent's working
// dir (its CWD); we emit ABSOLUTE paths (baseDir + relative) so the agent can Read/Bash
// them unambiguously regardless of how it interprets relative paths.
// composeAgentMessage appends an attachment manifest to the user's message so the
// agent knows which files were uploaded and where to Read them. baseDir is the
// agent's working dir (its CWD).
//
// Path choice matters more than it looks. The upload handler returns `abs` — the
// real absolute path on disk as it was written. Reconstructing that from baseDir +
// relative path is an assumption about where the file landed, and when the upload
// and agent directories disagreed (sessions/90 vs sessions/conv-90) the assumption
// produced a path that did not exist: the agent correctly reported "attachment not
// accessible" and the whole turn was lost. Prefer the recorded absolute path; fall
// back to baseDir only for older clients that do not send one.
func composeAgentMessage(msg string, atts []chatAttachment, baseDir string) string {
	if len(atts) == 0 {
		return msg
	}
	var b strings.Builder
	b.WriteString(msg)
	b.WriteString("\n\n【用户上传的附件】(绝对路径，需要时用 Read/Bash 查看)：")
	for _, a := range atts {
		path := a.Abs
		if path == "" {
			path = filepath.Join(baseDir, a.Path)
		}
		fmt.Fprintf(&b, "\n- %s（%s）", path, humanBytes(a.Size))
		// Say plainly when the file is not where we claim. A manifest that names a
		// path the agent then cannot open wastes its whole first turn.
		if _, err := os.Stat(path); err != nil {
			b.WriteString("  ⚠ 该路径当前不可读，请先用 Bash 的 ls 确认实际位置，或请用户重新上传。")
		}
	}
	return b.String()
}

// userActivityWithAttachments builds the persisted 'user' activity. With attachments,
// Detail holds JSON {text, attachments} so the transcript renders text + attachment
// cards; Summary stays the plain text (the list payload omits Detail, lazy-loaded).
func userActivityWithAttachments(worker, text string, atts []chatAttachment) db.Activity {
	a := db.Activity{Worker: worker, Kind: "user", Summary: text}
	if len(atts) > 0 {
		blob, _ := json.Marshal(map[string]any{"text": text, "attachments": atts})
		a.Detail = string(blob)
	}
	return a
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
