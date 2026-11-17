package guard

// visionGate: engine-level enforcement of the modality rule (架构层).
//
// The observed failure: the operator configures a vision model, the prompt says
// "hand images to analyze_media", and the agent still runs tesseract /
// easyocr / paddleocr over the same screenshot for turn after turn. Prompt text
// does not bind it, because OCR returns *something* every time and the model
// reads that as progress.
//
// This gate makes the vision model a precondition rather than a suggestion:
//   - PreToolUse inspects Bash commands. Calling an OCR engine is allowed only
//     AFTER the session has actually used analyze_media at least once. Before
//     that, the call is BLOCKED and the injected error names the file and the
//     exact tool call to make instead.
//   - PostToolUse watches for analyze_media and flips the session's flag, so OCR
//     afterwards (on a specific crop, as a secondary read) is not blocked.
//
// Why this ordering and not a blanket ban: OCR on a carefully cropped region is
// a legitimate second opinion once you know what the image is. What is never
// legitimate is starting there — that is how a Misc challenge burns its budget.
//
// The gate only engages when a vision model is actually configured; with none
// set, blocking OCR would leave the agent with no path at all.

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// visionGate tracks, per session, whether the vision model has been used.
type visionGate struct {
	mu       sync.Mutex
	sessions map[string]*visionState
	window   time.Duration
	// enabled reports whether a vision model is configured for this run. When nil
	// or false the gate never blocks (nothing better to offer).
	enabled func() bool
}

// maxVisionNudges bounds how many exploration calls are held waiting for the
// vision model. A session that has been told twice and still has not called it is
// choosing otherwise; holding a third time only burns turns.
const maxVisionNudges = 2

type visionState struct {
	used bool
	// mediaSeen records that image/video material exists in this session.
	mediaSeen bool
	// visionNudges counts holds issued for "you have media, look at it".
	visionNudges int
	// fallback records that the vision model was tried and FAILED, so a later OCR
	// is a documented fallback rather than the usual "OCR first" antipattern.
	fallback bool
	blocked  int
	lastSeen time.Time
}

func newVisionGate() *visionGate {
	return &visionGate{sessions: map[string]*visionState{}, window: 4 * time.Hour}
}

// SetVisionAvailable installs the resolver telling the gate whether analyze_media
// can actually work in this process.
func (g *Guard) SetVisionAvailable(fn func() bool) {
	if g != nil && g.vision != nil {
		g.vision.enabled = fn
	}
}

// visionReady reports whether the gate should engage.
func (v *visionGate) visionReady() bool { return v != nil && v.enabled != nil && v.enabled() }

func (v *visionGate) state(sid string) *visionState {
	if sid == "" {
		sid = "__default__"
	}
	s := v.sessions[sid]
	if s == nil {
		s = &visionState{}
		v.sessions[sid] = s
	}
	s.lastSeen = time.Now()
	return s
}

func (v *visionGate) prune() {
	cut := time.Now().Add(-v.window)
	for sid, s := range v.sessions {
		if s.lastSeen.Before(cut) {
			delete(v.sessions, sid)
		}
	}
}

// ocrEngines are the OCR entry points seen in practice on this host. Matching is
// case-insensitive on a word boundary so `pytesseract` and `tesseract` both hit
// without matching an unrelated identifier that merely contains the word.
var ocrEngines = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\btesseract\b`),
	regexp.MustCompile(`(?i)\bpytesseract\b`),
	regexp.MustCompile(`(?i)\beasyocr\b`),
	regexp.MustCompile(`(?i)\bpaddleocr\b`),
	regexp.MustCompile(`(?i)\bddddocr\b`),
	regexp.MustCompile(`(?i)\brapidocr\b`),
	regexp.MustCompile(`(?i)\bcnocr\b`),
	regexp.MustCompile(`(?i)\bgocr\b`),
}

// pipInstallRe lets `pip install pytesseract` through: installing the tool is not
// using it, and blocking installs would strand an agent that wants it later.
var pipInstallRe = regexp.MustCompile(`(?i)\b(pip3?|uv\s+pip|conda)\s+install\b`)

// looksLikeOCR reports whether a bash command invokes an OCR engine.
func looksLikeOCR(cmd string) bool {
	if cmd == "" || pipInstallRe.MatchString(cmd) {
		return false
	}
	for _, re := range ocrEngines {
		if re.MatchString(cmd) {
			return true
		}
	}
	return false
}

// mediaPathRe finds an image/video path inside a command so the redirect message
// can name it. Quoted or bare, with a media extension.
var mediaPathRe = regexp.MustCompile(`(?i)["']?([^\s"';|&<>()]*\.(?:png|jpe?g|gif|webp|bmp|tiff?|mp4|mkv|mov|avi|webm|flv|wmv|m4v|ts|mpg|mpeg))["']?`)

// firstMediaPath returns the first media path mentioned in the command.
func firstMediaPath(cmd string) string {
	if m := mediaPathRe.FindStringSubmatch(cmd); len(m) > 1 {
		return m[1]
	}
	return ""
}

// preCheck blocks an OCR call that precedes any use of the vision model.
func (v *visionGate) preCheck(ctx context.Context, sid, tool string, input json.RawMessage) (bool, string) {
	if !v.visionReady() || tool != "Bash" {
		return false, ""
	}
	cmd, _ := bashCommand(input)
	if !looksLikeOCR(cmd) {
		return false, ""
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.prune()
	st := v.state(sid)
	if st.used {
		return false, "" // vision already consulted; OCR as a second read is fine
	}
	st.blocked++
	return true, visionGateMessage(firstMediaPath(cmd), st.blocked)
}

// mediaPresent records that this session HAS image/video material, discovered
// either from the attachment manifest or from a media path appearing in a command.
//
// This exists because "the tools are in the list" turned out not to be enough. A
// solver handed 29 PNGs ran `ls`, `file`, `strings` over them and never opened the
// vision model at all — the tool was available, the prompt said to use it, and the
// model chose a path it already knew. Availability is not use.
func (v *visionGate) mediaPresent(sid string) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.prune()
	v.state(sid).mediaSeen = true
}

// needsVision reports whether this session has media material it has never sent to
// the vision model. The guard uses it to hold exploration calls at a decision
// point rather than hoping the model volunteers.
func (v *visionGate) needsVision(sid string) bool {
	if v == nil || !v.visionReady() {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	st := v.sessions[sid]
	if st == nil || !st.mediaSeen || st.used || st.visionNudges >= maxVisionNudges {
		return false
	}
	return true
}

// countVisionNudge books one hold and returns how many have been issued.
func (v *visionGate) countVisionNudge(sid string) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	st := v.state(sid)
	st.visionNudges++
	return st.visionNudges
}

// postCheck unlocks OCR only after successful analysis or an actual provider
// attempt. Missing paths, empty questions and other validation failures do not
// establish that the configured vision route is unavailable.
func (v *visionGate) postCheck(ctx context.Context, sid, tool string, isErr bool, output ...json.RawMessage) {
	if v == nil || tool != "analyze_media" {
		return
	}
	// An error result with no payload proof is a VALIDATION failure: the image was
	// never sent to the provider, so OCR must stay blocked (otherwise any malformed
	// analyze_media call unlocks OCR-first behaviour — the exact antipattern this
	// gate exists to prevent). A provider failure is proven by the media tool's
	// vision_attempted marker; only that unlocks OCR as a documented fallback.
	if isErr {
		attempted := false
		for _, raw := range output {
			if visionAttempted(raw) {
				attempted = true
				break
			}
		}
		if !attempted {
			return
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.prune()
	st := v.state(sid)
	st.used = true
	st.fallback = isErr
}

// Hook results may be the tool's JSON text or serialized content blocks. Only
// parse the structured top-level marker, never a substring in an error message.
func visionAttempted(raw json.RawMessage) bool {
	var object struct {
		Attempted bool              `json:"vision_attempted"`
		Text      string            `json:"text"`
		Content   []json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &object) == nil {
		if object.Attempted {
			return true
		}
		if object.Text != "" && visionAttempted(json.RawMessage(object.Text)) {
			return true
		}
		for _, child := range object.Content {
			if visionAttempted(child) {
				return true
			}
		}
	}
	var blocks []json.RawMessage
	if json.Unmarshal(raw, &blocks) == nil {
		for _, child := range blocks {
			if visionAttempted(child) {
				return true
			}
		}
	}
	var text string
	return json.Unmarshal(raw, &text) == nil && text != string(raw) && visionAttempted(json.RawMessage(text))
}

// visionGateMessage is the injected tool_result error.
func visionGateMessage(path string, blocked int) string {
	var b strings.Builder
	b.WriteString("【prtseek 引擎·模态守门（执行层强制，非目标防御）】\n")
	b.WriteString("本次 OCR 调用已被拦截：**本会话还没有用过视觉模型**。\n\n")
	b.WriteString("你是文本模型。OCR 只能读到画面里的印刷字，读不到「这是什么 / 这是哪里 / 画面在做什么」，")
	b.WriteString("而且同一张图反复 OCR 每次都会吐出一点噪声，让你误以为有进展——这是 CTF 里最贵的空转。\n\n")
	b.WriteString("**现在就这么做**（一次调用，拿整体描述）：\n")
	if path != "" {
		b.WriteString("  analyze_media(path=\"" + path + "\", question=\"完整描述这张图：主体是什么、画面里有文字吗（逐字读）、")
		b.WriteString("界面/场景/物品分别是什么、有没有编号、型号、地名、标识。\")\n")
	} else {
		b.WriteString("  analyze_media(path=\"<图片或视频的绝对路径>\", question=\"完整描述内容：主体、文字、界面、编号、标识。\")\n")
	}
	b.WriteString("\n拿到描述之后再决定细挖哪一块；**之后**再用 OCR 读某个具体区域是可以的（那时它才是第二意见，而不是第一条路）。\n")
	if blocked > 1 {
		b.WriteString("\n（这是本会话第 " + strconv.Itoa(blocked) + " 次被拦。继续换 OCR 引擎/换参数不会通过——必须先调 analyze_media。）\n")
	}
	return b.String()
}

// bashCommand extracts the command string from a Bash-style tool input.
func bashCommand(input json.RawMessage) (string, bool) {
	var in struct {
		Command string `json:"command"`
		Text    string `json:"text"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return "", false
	}
	if in.Command != "" {
		return in.Command, true
	}
	if in.Text != "" {
		return in.Text, true
	}
	return "", false
}

// maxHoldNote is appended when the hold has already been issued once.
func maxHoldNote(nudges int) string {
	if nudges <= 1 {
		return ""
	}
	return "\n（这是第 " + strconv.Itoa(nudges) + " 次提醒；本会话最多提醒 " + strconv.Itoa(maxVisionNudges) + " 次。）"
}

// visionHoldMessage is the injected tool_result when a session with media has
// never consulted the vision model.
func visionHoldMessage(path string, nudges int) string {
	var b strings.Builder
	b.WriteString("【prtseek 引擎·模态检查点（执行层，非目标防御）】\n")
	b.WriteString("本会话有图片/视频材料，但你**还没有让视觉模型看过**。本次调用先被拦下。\n\n")
	b.WriteString("你是文本模型。ls / file / strings / exiftool 告诉你的是「这个文件多大、什么格式」，")
	b.WriteString("告诉不了你「画面里是什么」——而后者往往就是题目本身")
	b.WriteString("（这是哪把武器皮肤、这是哪个界面、这张图里写着什么）。\n\n")
	b.WriteString("**现在调一次 analyze_media**：\n")
	if path != "" {
		b.WriteString("  analyze_media(path=\"" + path + "\", question=\"完整描述这张图：主体是什么、画面里有什么文字（逐字读）、")
		b.WriteString("界面/场景/物品分别是什么、有没有编号或标识。\")\n")
	} else {
		b.WriteString("  analyze_media(path=\"<图片或视频的绝对路径>\", question=\"完整描述内容：主体、文字、界面、编号、标识。\")\n")
	}
	b.WriteString("\n看过之后照常继续，这条不会再打断你。材料很多时先挑最可疑的几张看，不必全部看完。")
	b.WriteString(maxHoldNote(nudges))
	return b.String()
}

// firstMediaInInput pulls a media path out of a tool call so the hold message can
// name a concrete file instead of a placeholder.
func firstMediaInInput(input json.RawMessage) string {
	var in struct {
		Command  string `json:"command"`
		Path     string `json:"path"`
		FilePath string `json:"file_path"`
	}
	_ = json.Unmarshal(input, &in)
	for _, s := range []string{in.Path, in.FilePath, in.Command} {
		if s == "" {
			continue
		}
		if p := firstMediaPath(s); p != "" {
			return p
		}
	}
	return ""
}

// mediaPathIn reports whether a tool result mentions an image/video path. Bounded
// scan: mediaPathRe is anchored on extensions, so a plain substring search would
// also work, but the regex avoids matching ".ts" in unrelated text.
func mediaPathIn(raw json.RawMessage) bool {
	if len(raw) == 0 || len(raw) > 200_000 {
		return false
	}
	if !mediaPathRe.Match(raw) {
		return false
	}
	// A media EXTENSION alone is not evidence that this session's work is visual.
	// `find . -iname "*.png"` lists paths for a filename search, and the result
	// trip then made the next exploration call get held at the modality
	// checkpoint — measured on a live run: the coordinator spent three turns on
	// it while the actual task (grep child artifacts for submission results) had
	// nothing to do with images.
	//
	// The signal that matters is that the agent is about to LOOK AT pixels:
	// decoding, displaying, cropping, or inspecting an image file's content.
	return mediaContentIntentRe.Match(raw)
}

// mediaContentIntentRe matches outputs that describe media CONTENT (decoded
// dimensions, colour type, pixel data, frame counts) rather than merely naming
// a media file. Only the former means "this session needs the vision model".
var mediaContentIntentRe = regexp.MustCompile(
	`(?i)(image data|image size|geometry|resolution|pixel|decoded|width\s*[:=]|depth\s*[:=]|\d+\s*x\s*\d+|png image|jpeg image|gif image|webp image|bitmap image|frames?\s*[:=]|duration\s*[:=]|stream #)`,
)
