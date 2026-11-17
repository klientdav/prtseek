package agent

// inspect_binary: one call that answers "what is this file", which is otherwise
// three or four Bash round trips (`file`, `xxd | head`, `strings | head`,
// `stat`) and four separate large outputs dumped into the context.
//
// This is the single highest-value tool to add for CTF: every Reverse / Pwn /
// Forensics / Misc run starts with identifying an unknown artifact, and the
// wrapper returns a COMPACT structured summary — magic, size, hashes, entropy,
// architecture, sections, the first N printable strings — instead of raw output.
//
// Why a dedicated tool rather than letting the agent compose Bash:
//   - the output is bounded and pre-digested, so it costs ~200 tokens instead of
//     the ~2000 that `xxd` + `strings` + `readelf` would;
//   - it cannot be done wrong (encoding of the path, flag order, missing tools);
//   - one round trip instead of four.

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	actool "github.com/Autumn-27/norma/tool"
)

const (
	inspectMaxFileBytes = 64 << 20 // refuse to hash an enormous file
	inspectStringCount  = 40       // printable strings to surface
	inspectStringMinLen = 5
	inspectHeadBytes    = 64
)

const inspectBinaryDesc = `一次性回答「这个文件是什么」——比你自己串 file/xxd/strings/readelf 省一次往返，
而且返回的是**压缩过的结构化摘要**（约 200 token），不是把整份 dump 灌进上下文。

返回：大小、magic 类型、MD5/SHA1/SHA256、熵（判断是否加密/压缩）、可执行架构、
ELF/PE 节表与权限位、前 64 字节 hex+ascii、前 40 条可打印字符串。

适用：Reverse / Pwn / Forensics / Misc 拿到未知附件的第一步。
不适用：已知格式想深挖细节——那时用 Bash 跑 binwalk/readelf/objdump。`

type binaryReport struct {
	Path       string   `json:"path"`
	Size       int64    `json:"size"`
	Magic      string   `json:"magic"`
	MD5        string   `json:"md5"`
	SHA1       string   `json:"sha1"`
	SHA256     string   `json:"sha256"`
	Entropy    float64  `json:"entropy"`
	EntropyTag string   `json:"entropy_hint,omitempty"`
	Arch       string   `json:"arch,omitempty"`
	Sections   []string `json:"sections,omitempty"`
	HeadHex    string   `json:"head_hex"`
	HeadASCII  string   `json:"head_ascii"`
	Strings    []string `json:"strings"`
	Notes      []string `json:"notes,omitempty"`
}

func inspectBinary() actool.CoreTool {
	return readTool("inspect_binary", inspectBinaryDesc,
		obj(map[string]any{
			"path": str("文件绝对路径"),
		}, "path"),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			var in struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return actool.Errorf("无效参数: " + err.Error()), nil
			}
			path := strings.TrimSpace(in.Path)
			if path == "" {
				return actool.Errorf("path 不能为空"), nil
			}
			rep, err := inspectFile(ctx, path)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return jsonResult(rep)
		})
}

func inspectFile(ctx context.Context, path string) (*binaryReport, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("读不到文件: %w", err)
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%s 是目录，请传具体文件", path)
	}
	if st.Size() > inspectMaxFileBytes {
		return nil, fmt.Errorf("文件过大（%d MB），不做全量哈希；用 Bash 的 xxd/strings 局部看", st.Size()>>20)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读文件失败: %w", err)
	}

	md5sum := md5.Sum(data)
	sha1sum := sha1.Sum(data)
	sha256sum := sha256.Sum256(data)
	rep := &binaryReport{
		Path:   path,
		Size:   st.Size(),
		Magic:  identifyMagic(data),
		MD5:    hex.EncodeToString(md5sum[:]),
		SHA1:   hex.EncodeToString(sha1sum[:]),
		SHA256: hex.EncodeToString(sha256sum[:]),
	}
	rep.Entropy = shannonEntropy(data)
	switch {
	case rep.Entropy >= 7.9:
		rep.EntropyTag = "接近 8.0：已加密/已压缩，直接 strings 大概率没结果"
	case rep.Entropy >= 7.0:
		rep.EntropyTag = "偏高：可能含压缩段或加密段"
	case rep.Entropy < 3.0 && len(data) > 0:
		rep.EntropyTag = "很低：大量重复字节，可能是填充或位图"
	}

	rep.HeadHex, rep.HeadASCII = headDump(data, inspectHeadBytes)
	rep.Strings = topStrings(data, inspectStringCount, inspectStringMinLen)

	if len(data) > 4 && data[0] == 0x7f && data[1] == 'E' && data[2] == 'L' && data[3] == 'F' {
		rep.Arch = elfArch(data)
		rep.Sections = elfSections(ctx, path)
	} else if len(data) > 0x40 && data[0] == 'M' && data[1] == 'Z' {
		rep.Arch = peArch(data)
	}

	if looksPack(rep) {
		rep.Notes = append(rep.Notes,
			"magic/节表提示这可能是加壳或被改写的可执行文件；先确认是不是壳，再决定要不要脱。")
	}
	return rep, nil
}

// identifyMagic names the format from the leading bytes. Deliberately a small
// table of what these roles actually meet: an exhaustive libmagic clone would be
// a dependency for marginal value.
func identifyMagic(d []byte) string {
	sig := func(off int, b ...byte) bool {
		if len(d) < off+len(b) {
			return false
		}
		for i, c := range b {
			if d[off+i] != c {
				return false
			}
		}
		return true
	}
	switch {
	case sig(0, 0x7f, 'E', 'L', 'F'):
		return "ELF 可执行/目标文件"
	case sig(0, 'M', 'Z'):
		return "PE / DOS 可执行"
	case sig(0, 0x89, 'P', 'N', 'G'):
		return "PNG 图片"
	case sig(0, 0xff, 0xd8, 0xff):
		return "JPEG 图片"
	case sig(0, 'G', 'I', 'F', '8'):
		return "GIF 图片"
	case sig(0, 'R', 'I', 'F', 'F') && sig(8, 'W', 'A', 'V', 'E'):
		return "WAV 音频"
	case sig(0, 'R', 'I', 'F', 'F') && sig(8, 'A', 'V', 'I', ' '):
		return "AVI 视频"
	case sig(0, 'R', 'I', 'F', 'F') && sig(8, 'W', 'E', 'B', 'P'):
		return "WebP 图片"
	case sig(0, 'P', 'K', 0x03, 0x04):
		return "ZIP 压缩包（也可能是 apk/docx/jar）"
	case sig(0, 0x1f, 0x8b):
		return "gzip 压缩"
	case sig(0, '7', 'z', 0xbc, 0xaf, 0x27, 0x1c):
		return "7z 压缩包"
	case sig(0, 'R', 'a', 'r', '!'):
		return "RAR 压缩包"
	case sig(0, 0xfd, '7', 'z', 'X', 'Z', 0x00):
		return "xz 压缩"
	case sig(0, 'B', 'Z', 'h'):
		return "bzip2 压缩"
	case sig(0, 0x28, 0xb5, 0x2f, 0xfd):
		return "zstd 压缩"
	case sig(0, '%', 'P', 'D', 'F'):
		return "PDF 文档"
	case sig(0, 0xd0, 0xcf, 0x11, 0xe0):
		return "OLE 复合文档（doc/xls/msi）"
	case sig(0, 0x50, 0x4b) && sig(2, 0x05, 0x06):
		return "ZIP 空归档"
	case sig(0, 0x00, 0x61, 0x73, 0x6d):
		return "WebAssembly 模块"
	case sig(0, 0xca, 0xfe, 0xba, 0xbe):
		return "Java class / Mach-O fat"
	case sig(0, 0xcf, 0xfa, 0xed, 0xfe) || sig(0, 0xce, 0xfa, 0xed, 0xfe):
		return "Mach-O 可执行"
	case sig(0, 0xd4, 0xc3, 0xb2, 0xa1) || sig(0, 0xa1, 0xb2, 0xc3, 0xd4):
		return "pcap 流量包"
	case sig(0, 0x0a, 0x0d, 0x0d, 0x0a):
		return "pcapng 流量包"
	case sig(0, 'S', 'Q', 'L', 'i', 't', 'e'):
		return "SQLite 数据库"
	}
	if len(d) >= 12 && sig(4, 'f', 't', 'y', 'p') {
		return "ISO BMFF 容器（mp4/mov/heic）"
	}
	if isPrintableText(d) {
		return "纯文本"
	}
	return "未知（看 head_hex 判断）"
}

func isPrintableText(d []byte) bool {
	n := len(d)
	if n > 4096 {
		n = 4096
	}
	if n == 0 {
		return false
	}
	printable := 0
	for _, b := range d[:n] {
		if b == '\n' || b == '\r' || b == '\t' || (b >= 0x20 && b < 0x7f) {
			printable++
		}
	}
	return printable*100/n > 92
}

// shannonEntropy returns bits per byte (0..8).
func shannonEntropy(d []byte) float64 {
	if len(d) == 0 {
		return 0
	}
	// Sample large files: entropy of the first 1 MiB is representative and keeps
	// the tool fast on a 60 MB binary.
	sample := d
	if len(sample) > 1<<20 {
		sample = sample[:1<<20]
	}
	var counts [256]int
	for _, b := range sample {
		counts[b]++
	}
	total := float64(len(sample))
	var e float64
	for _, c := range counts {
		if c == 0 {
			continue
		}
		p := float64(c) / total
		e -= p * math.Log2(p)
	}
	return math.Round(e*100) / 100
}

func headDump(d []byte, n int) (hexPart, asciiPart string) {
	if len(d) < n {
		n = len(d)
	}
	var h, a strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&h, "%02x ", d[i])
		if i%8 == 7 {
			h.WriteString(" ")
		}
		if d[i] >= 0x20 && d[i] < 0x7f {
			a.WriteByte(d[i])
		} else {
			a.WriteByte('.')
		}
	}
	return strings.TrimSpace(h.String()), a.String()
}

// topStrings extracts printable ASCII runs. Bounded both per-string and in count
// so the output stays small.
var printableRun = regexp.MustCompile(`[\x20-\x7e]{5,}`)

func topStrings(d []byte, limit, minLen int) []string {
	sample := d
	if len(sample) > 4<<20 {
		sample = sample[:4<<20]
	}
	seen := map[string]bool{}
	out := []string{}
	for _, m := range printableRun.FindAll(sample, 4000) {
		s := strings.TrimSpace(string(m))
		if len(s) < minLen || seen[s] {
			continue
		}
		// Skip runs that are obviously machine noise (all same char, long base64
		// blobs) — they push the interesting strings out of the budget.
		if len(s) > 120 || mostlySameChar(s) {
			continue
		}
		seen[s] = true
		out = append(out, s)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func mostlySameChar(s string) bool {
	if len(s) < 8 {
		return false
	}
	counts := map[rune]int{}
	for _, r := range s {
		counts[r]++
	}
	best := 0
	for _, c := range counts {
		if c > best {
			best = c
		}
	}
	return best*10 >= len([]rune(s))*9
}

func elfArch(d []byte) string {
	if len(d) < 20 {
		return ""
	}
	class := "32-bit"
	if d[4] == 2 {
		class = "64-bit"
	}
	endian := "LE"
	if d[5] == 2 {
		endian = "BE"
	}
	machine := "unknown"
	if len(d) >= 19 {
		var m uint16
		if d[5] == 2 {
			m = uint16(d[18])<<8 | uint16(d[19])
		} else {
			m = uint16(d[19])<<8 | uint16(d[18])
		}
		switch m {
		case 3:
			machine = "x86"
		case 62:
			machine = "x86-64"
		case 40:
			machine = "ARM"
		case 183:
			machine = "AArch64"
		case 8:
			machine = "MIPS"
		case 243:
			machine = "RISC-V"
		default:
			machine = fmt.Sprintf("machine#%d", m)
		}
	}
	return "ELF " + class + " " + endian + " " + machine
}

func peArch(d []byte) string {
	if len(d) < 0x40 {
		return "PE"
	}
	off := int(uint32(d[0x3c]) | uint32(d[0x3d])<<8 | uint32(d[0x3e])<<16 | uint32(d[0x3f])<<24)
	if off+6 >= len(d) || d[off] != 'P' || d[off+1] != 'E' {
		return "PE（DOS 头）"
	}
	var m uint16 = uint16(d[off+4]) | uint16(d[off+5])<<8
	switch m {
	case 0x14c:
		return "PE x86"
	case 0x8664:
		return "PE x86-64"
	case 0xaa64:
		return "PE ARM64"
	}
	return "PE machine#" + itoaRune(int(m))
}

// elfSections reads section names via `readelf` when available. Absent on Windows,
// so the report simply omits them rather than failing.
func elfSections(ctx context.Context, path string) []string {
	if runtime.GOOS == "windows" {
		return nil
	}
	bin, err := exec.LookPath("readelf")
	if err != nil {
		return nil
	}
	c, cancel := context.WithTimeout(ctx, 8e9)
	defer cancel()
	out, err := exec.CommandContext(c, bin, "-S", "-W", path).Output()
	if err != nil {
		return nil
	}
	var secs []string
	for _, line := range bytes.Split(out, []byte("\n")) {
		f := strings.Fields(string(line))
		if len(f) < 8 || !strings.HasPrefix(f[0], "[") {
			continue
		}
		// [Nr] Name Type Address Off Size ...
		name := f[1]
		if len(f) >= 3 {
			secs = append(secs, name+"("+f[2]+")")
		}
		if len(secs) >= 24 {
			break
		}
	}
	return secs
}

// looksPack flags the obvious "this is not the real program" triples.
func looksPack(r *binaryReport) bool {
	name := strings.ToLower(filepath.Base(r.Path))
	for _, marker := range []string{"upx", "aspack", "themida", "vmprotect", "enigma"} {
		if strings.Contains(name, marker) {
			return true
		}
	}
	if r.Entropy >= 7.9 && (strings.HasPrefix(r.Magic, "ELF") || strings.HasPrefix(r.Magic, "PE")) {
		return true
	}
	return false
}

func tNewInspectBinary() actool.CoreTool { return inspectBinary() }
