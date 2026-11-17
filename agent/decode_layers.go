package agent

// decode_layers: try the common encoding layers on a string and show what each
// one yields.
//
// The failure it removes: a Misc challenge hands you `ZmxhZ3t4eXp9` or
// `666c61677b...` and the agent burns turns writing throwaway scripts for
// base64 → hex → rot13 one at a time, each round trip leaving another copy of the
// blob in the context. This does the whole first sweep in one call and prints a
// table, so the run moves on to the part that actually needs thought.
//
// Deliberately NOT an auto-decoder that "solves" the chain: choosing which layer
// to trust is the analysis. It reports candidates and flags the ones that look
// like a result (a flag shape appears, or the output is clean printable text).

import (
	"context"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	actool "github.com/Autumn-27/norma/tool"
)

const (
	decodeMaxInput  = 200000
	decodeMaxOutput = 600
)

const decodeLayersDesc = `对一个字符串把常见编码/变换各试一遍，一次列出结果（base64/base32/hex/URL/rot13/
反转/摩尔斯/二进制/十进制字节/HTML实体）。

用途：Misc 编码题、挖到可疑字符串时，先用它扫一遍，别一个个写脚本试。
它会标出「像结果」的那些（出现 flag 形状，或解出来是干净可打印文本）。

参数 input 可以是原始字符串，也可以是文件路径（用 path 传）。
不是自动解题——选哪一层可信仍是你的判断。`

func decodeLayers() actool.CoreTool {
	return readTool("decode_layers", decodeLayersDesc,
		obj(map[string]any{
			"input": str("待解码的字符串"),
			"path":  str("或：文件路径（读文件内容作为 input）"),
		}),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			var in struct {
				Input string `json:"input"`
				Path  string `json:"path"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return actool.Errorf("无效参数: " + err.Error()), nil
			}
			text := in.Input
			if strings.TrimSpace(in.Path) != "" {
				data, err := readTextForDecode(in.Path)
				if err != nil {
					return actool.Errorf(err.Error()), nil
				}
				text = data
			}
			text = strings.TrimSpace(text)
			if text == "" {
				return actool.Errorf("input 与 path 至少要给一个"), nil
			}
			if len(text) > decodeMaxInput {
				return actool.Errorf("输入过长（上限 " + itoaRune(decodeMaxInput>>10) + " KB）；先截取可疑的那一段"), nil
			}
			return jsonResult(map[string]any{
				"input_preview": clipChars(text, 120),
				"candidates":    decodeCandidates(text),
				"note":          "按 likely=true 优先看；一层解不出就把它解出来的结果再喂进来继续剥。",
			})
		})
}

type decodeCandidate struct {
	Method  string `json:"method"`
	Result  string `json:"result"`
	Chars   int    `json:"chars"`
	Likely  bool   `json:"likely"`
	Why     string `json:"why,omitempty"`
}

// decodeCandidates runs every transform that applies to the input.
func decodeCandidates(s string) []decodeCandidate {
	var out []decodeCandidate
	add := func(method, result, why string) {
		result = strings.TrimSpace(result)
		if result == "" {
			return
		}
		out = append(out, decodeCandidate{
			Method: method,
			Result: clipChars(result, decodeMaxOutput),
			Chars:  len([]rune(result)),
			Likely: looksLikeResult(result),
			Why:    why,
		})
	}

	compact := strings.Join(strings.Fields(s), "")

	// base64 — try standard and URL-safe variants.
	if r, ok := tryBase64(s); ok {
		add("base64", r, "标准字母表")
	}
	if r, ok := tryBase64URL(s); ok {
		add("base64url", r, "URL 安全字母表")
	}
	if r, ok := tryBase32(compact); ok {
		add("base32", r, "")
	}
	if r, ok := tryHex(compact); ok {
		add("hex", r, "偶数长度且全为十六进制字符")
	}
	if r, ok := tryURLDecode(s); ok {
		add("url", r, "含 %XX 转义")
	}
	if r := rot13(s); r != s {
		add("rot13", r, "")
	}
	if r, ok := tryReverse(s); ok {
		add("reverse", r, "倒序后像文本")
	}
	if r, ok := tryMorse(s); ok {
		add("morse", r, "")
	}
	if r, ok := tryBinary(compact); ok {
		add("binary", r, "8 位二进制分组")
	}
	// Decimal bytes are separated BY whitespace, so this needs the original
	// string — the compacted form has no separators left.
	if r, ok := tryDecimalBytes(strings.TrimSpace(s)); ok {
		add("decimal-bytes", r, "空格/逗号分隔的十进制字节")
	}
	if r, ok := tryHTMLEntities(s); ok {
		add("html-entities", r, "")
	}
	if r, ok := tryGBKHex(compact); ok {
		add("hex(utf-8)", r, "")
	}
	return out
}

// looksLikeResult reports whether a decode output looks like a payload rather than
// another encoding layer.
func looksLikeResult(s string) bool {
	if extractFlagFromText(s) != "" {
		return true
	}
	// Printable alone is NOT evidence: English prose rot13'd or reversed is still
	// printable, and marking it likely sends the agent down a dead end.
	if !utf8.ValidString(s) {
		return false
	}
	printable, total, letters := 0, 0, 0
	for _, r := range s {
		total++
		if r == '\n' || r == '\t' || (r >= 0x20 && r != 0x7f && (r < 0x7f || r > 0x9f)) {
			printable++
		}
		// Require SOME letters: a reversed list of numbers is still all-printable,
		// and reporting it as a decoded payload sends the agent down a dead end.
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r > 0x7f {
			letters++
		}
	}
	if total < 4 || printable*100/total < 90 || letters*100/total < 30 {
		return false
	}
	// Secondary signal: decoded text that mixes letters, digits and punctuation in
	// a flag-like proportion, or that a CTF would call a "result" (contains a
	// brace, an underscore, or a base64-ish run). Otherwise treat it as another
	// layer and let the model decide.
	return strings.ContainsAny(s, "{}_") || looksStructured(s)
}

// looksStructured reports whether text has the shape of a payload rather than
// natural language: many digits/symbols relative to spaces, or no spaces at all
// in a longish token.
func looksStructured(s string) bool {
	spaces, symbols, n := 0, 0, 0
	for _, r := range s {
		n++
		switch {
		case r == ' ':
			spaces++
		case r >= '0' && r <= '9', strings.ContainsRune(`!@#$%^&*()-+=[]|;:,.?/`+"\\"+`~`, r):
			symbols++
		}
	}
	if n == 0 {
		return false
	}
	if spaces == 0 && n >= 8 {
		return true
	}
	return symbols*100/n >= 25
}

// ---------- individual transforms ----------

func tryBase64(s string) (string, bool) {
	compact := strings.Join(strings.Fields(s), "")
	if len(compact) < 4 || len(compact)%4 != 0 {
		return "", false
	}
	if !regexp.MustCompile(`^[A-Za-z0-9+/]+={0,2}$`).MatchString(compact) {
		return "", false
	}
	b, err := base64.StdEncoding.DecodeString(compact)
	if err != nil {
		return "", false
	}
	return string(b), true
}

func tryBase64URL(s string) (string, bool) {
	compact := strings.Join(strings.Fields(s), "")
	if len(compact) < 4 || !strings.ContainsAny(compact, "-_") {
		return "", false
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(compact, "="))
	if err != nil {
		return "", false
	}
	return string(b), true
}

func tryBase32(s string) (string, bool) {
	if len(s) < 8 || !regexp.MustCompile(`^[A-Z2-7]+=*$`).MatchString(s) {
		return "", false
	}
	b, err := base32.StdEncoding.DecodeString(s)
	if err != nil {
		return "", false
	}
	return string(b), true
}

func tryHex(s string) (string, bool) {
	if len(s) < 2 || len(s)%2 != 0 || !regexp.MustCompile(`^[0-9a-fA-F]+$`).MatchString(s) {
		return "", false
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return "", false
	}
	return string(b), true
}

func tryURLDecode(s string) (string, bool) {
	if !strings.Contains(s, "%") {
		return "", false
	}
	d, err := url.QueryUnescape(s)
	if err != nil || d == s {
		return "", false
	}
	return d, true
}

func rot13(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return 'a' + (r-'a'+13)%26
		case r >= 'A' && r <= 'Z':
			return 'A' + (r-'A'+13)%26
		}
		return r
	}, s)
}

func tryReverse(s string) (string, bool) {
	r := []rune(s)
	for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
		r[i], r[j] = r[j], r[i]
	}
	rev := string(r)
	if rev == s || !looksLikeResult(rev) {
		return "", false
	}
	return rev, true
}

var morseTable = map[string]string{
	".-": "A", "-...": "B", "-.-.": "C", "-..": "D", ".": "E", "..-.": "F",
	"--.": "G", "....": "H", "..": "I", ".---": "J", "-.-": "K", ".-..": "L",
	"--": "M", "-.": "N", "---": "O", ".--.": "P", "--.-": "Q", ".-.": "R",
	"...": "S", "-": "T", "..-": "U", "...-": "V", ".--": "W", "-..-": "X",
	"-.--": "Y", "--..": "Z", "-----": "0", ".----": "1", "..---": "2",
	"...--": "3", "....-": "4", ".....": "5", "-....": "6", "--...": "7",
	"---..": "8", "----.": "9", "..--.-": "_", ".-.-.-": ".", "--..--": ",",
	"...-..-": "$", "-.-.--": "!",
}

func tryMorse(s string) (string, bool) {
	if !regexp.MustCompile(`^[.\-\s/|]+$`).MatchString(s) || !strings.ContainsAny(s, ".-") {
		return "", false
	}
	// Word separators: "/" or "|" or two+ spaces.
	words := regexp.MustCompile(`\s*[/|]\s*|\s{2,}`).Split(strings.TrimSpace(s), -1)
	var b strings.Builder
	for wi, w := range words {
		if wi > 0 {
			b.WriteByte(' ')
		}
		for _, code := range strings.Fields(w) {
			ch, ok := morseTable[code]
			if !ok {
				return "", false
			}
			b.WriteString(ch)
		}
	}
	return b.String(), true
}

func tryBinary(s string) (string, bool) {
	if len(s) < 8 || len(s)%8 != 0 || !regexp.MustCompile(`^[01]+$`).MatchString(s) {
		return "", false
	}
	var b strings.Builder
	for i := 0; i < len(s); i += 8 {
		var v byte
		for j := 0; j < 8; j++ {
			v <<= 1
			if s[i+j] == '1' {
				v |= 1
			}
		}
		b.WriteByte(v)
	}
	return b.String(), true
}

func tryDecimalBytes(s string) (string, bool) {
	if !regexp.MustCompile(`^\d{1,3}([\s,]+\d{1,3})*$`).MatchString(s) {
		return "", false
	}
	fields := regexp.MustCompile(`[\s,]+`).Split(s, -1)
	var b strings.Builder
	for _, f := range fields {
		v := 0
		for _, r := range f {
			v = v*10 + int(r-'0')
		}
		if v < 0 || v > 255 {
			return "", false
		}
		b.WriteByte(byte(v))
	}
	return b.String(), true
}

func tryHTMLEntities(s string) (string, bool) {
	if !strings.Contains(s, "&#") && !strings.Contains(s, "&lt;") && !strings.Contains(s, "&amp;") {
		return "", false
	}
	repl := strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&", "&quot;", `"`, "&#39;", "'", "&nbsp;", " ")
	out := repl.Replace(s)
	out = regexp.MustCompile(`&#(\d+);`).ReplaceAllStringFunc(out, func(m string) string {
		n := 0
		for _, r := range m[2 : len(m)-1] {
			n = n*10 + int(r-'0')
		}
		if n > 0 && n <= 0x10FFFF {
			return string(rune(n))
		}
		return m
	})
	return out, out != s
}

// tryGBKHex is a naming convenience: hex bytes that decode to valid UTF-8 CJK are
// reported separately from plain hex so the model can tell an ASCII payload from
// a Chinese one.
func tryGBKHex(s string) (string, bool) {
	if len(s) < 4 || len(s)%2 != 0 || !regexp.MustCompile(`^[0-9a-fA-F]+$`).MatchString(s) {
		return "", false
	}
	b, err := hex.DecodeString(s)
	if err != nil || !utf8.Valid(b) {
		return "", false
	}
	// Only interesting when it contains non-ASCII (otherwise plain `hex` covers it).
	hasNonASCII := false
	for _, r := range string(b) {
		if r > 0x7f {
			hasNonASCII = true
			break
		}
	}
	if !hasNonASCII {
		return "", false
	}
	return string(b), true
}

// readTextForDecode loads a file as text, capping at the input limit.
func readTextForDecode(path string) (string, error) {
	data, err := readFileCapped(path, decodeMaxInput)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func tNewDecodeLayers() actool.CoreTool { return decodeLayers() }

// readFileCapped reads at most max bytes from a path.
func readFileCapped(path string, max int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, max)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, err
	}
	return buf[:n], nil
}
