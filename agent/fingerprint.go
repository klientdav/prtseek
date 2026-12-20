package agent

// challenge_fingerprint: 把「这是什么材料」从模型的自由判断，变成一次机械计算。
//
// 它解决的问题不是识别文件格式（inspect_binary 已经做了），而是「识别完之后往哪走」。
// 强网杯初赛的失败样本里，最贵的一类错误是：材料特征已经足以排除 90% 的方向，模型
// 却选了剩下 10% 里最贵的那条。neuron_shuffle 就是典型——926 个唯一值、值域连续，
// 这是「置换/索引 + 可枚举种子」的强指纹，但模型去穷举结构置换，9 分钟没有回头。
//
// 这个工具做三件事，一次调用完成：
//   1. 对每个附件算一组廉价、可复现的统计量（格式、熵、唯一字节、重复块、数字画像）；
//   2. 把这些统计量映射成命名信号；
//   3. 用 agent/priors.go 的先验表匹配出「top 假设 + 最便宜的判别实验」。
//
// 输出落盘到 <workdir>/fingerprint.json，下游 Command/Solver 直接读，不必重算。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Autumn-27/artex/intercept"
	actool "github.com/Autumn-27/norma/tool"
)

const (
	fingerprintMaxRead    = 64 << 20 // 与 inspect_binary 一致：再大就不做全量统计
	fingerprintNumberScan = 8 << 20  // 数字画像只看前 8 MiB，足够判断值池
	fingerprintMaxTokens  = 500000   // 超过就标记 truncated，避免病态输入拖死工具
	fingerprintMaxUnique  = 200000   // 唯一值表上限，防内存膨胀
	fingerprintBlockBytes = 16
	fingerprintMaxBlocks  = 8192
)

const fingerprintDesc = `对附件做一次机械指纹，并给出「top 假设 + 最便宜的判别实验」。

返回：每个文件的格式/熵/唯一字节数/零字节比例/重复块比例/可打印比例，以及数字画像
（总数、唯一值数、值域、是否连续、是否小值池、是否含日期型数字）。然后按先验表
（agent/priors.go）匹配出最多 5 条假设，每条带一个 probe——一个能在几分钟内证伪它
的最小实验，以及常见错路（pitfall）。

**这是拿到附件的第一个动作**，先于 Bash/inspect_binary 的方向判断。hypotheses 是先验，
不是结论：先跑 probe，再决定投入。结果会写到 <workdir>/fingerprint.json 供下游读取。

paths 和 prompt 至少给一个。prompt 传题面原文，用于关键词匹配（如 nc/host:port、VNC、
LWE、ARX 等）；没有题面就只传 paths。`

type fingerprintFile struct {
	Path               string         `json:"path"`
	Size               int64          `json:"size"`
	Magic              string         `json:"magic"`
	Entropy            float64        `json:"entropy"`
	UniqueBytes        int            `json:"unique_bytes"`
	ZeroRatio          float64        `json:"zero_ratio"`
	RepeatedBlockRatio float64        `json:"repeated_block_ratio"`
	PrintableRatio     float64        `json:"printable_ratio"`
	TextLike           bool           `json:"text_like"`
	Numbers            *numberProfile `json:"numbers,omitempty"`
	Notes              []string       `json:"notes,omitempty"`
}

// numberProfile is the part of the fingerprint that actually selects a prior.
//
// The four numbers that matter: how many tokens, how many DISTINCT values, the
// range, and whether the distinct set fills that range. A permutation of 0..N-1
// looks completely different from 20k random ids under these four, and the
// difference decides between "enumerate a seed" and "enumerate a structure".
type numberProfile struct {
	Count      int      `json:"count"`
	Unique     int      `json:"unique"`
	Min        uint64   `json:"min"`
	Max        uint64   `json:"max"`
	Contiguous bool     `json:"contiguous"`
	SmallPool  bool     `json:"small_pool"`
	DateLike   []uint64 `json:"date_like,omitempty"`
	Truncated  bool     `json:"truncated,omitempty"`
}

type fingerprintCard struct {
	SchemaVersion int               `json:"schema_version"`
	GeneratedAt   string            `json:"generated_at"`
	Files         []fingerprintFile `json:"files"`
	Signals       []string          `json:"signals"`
	Hypotheses    []priorHit        `json:"hypotheses"`
	Next          []string          `json:"next_probes"`
	Errors        []string          `json:"errors,omitempty"`
	WrittenTo     string            `json:"written_to,omitempty"`
	Note          string            `json:"note"`
}

const fingerprintNote = "hypotheses 是先验不是结论：先跑对应 probe 证伪，再决定投入。指纹只覆盖机械可算的特征，题面语义仍需自己判断。"

var (
	hostPortRe = regexp.MustCompile(`(?i)\b(?:nc|ncat|socat)\s+\S+\s+\d{2,5}\b`)
	ipPortRe   = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}:\d{2,5}\b`)
)

func challengeFingerprint() actool.CoreTool {
	return writeTool("challenge_fingerprint", fingerprintDesc,
		obj(map[string]any{
			"paths": map[string]any{
				"type":        "array",
				"items":       str("文件绝对路径"),
				"description": "要分析的附件绝对路径列表；多附件会额外触发「先建清单」先验",
			},
			"prompt": str("题面/任务描述原文（可选）。用于关键词匹配（nc/host:port、VNC、LWE、ARX 等）；没有题面就只传 paths"),
		}),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			var in struct {
				Paths  []string `json:"paths"`
				Prompt string   `json:"prompt"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return actool.Errorf("无效参数: " + err.Error()), nil
			}
			if len(in.Paths) == 0 && strings.TrimSpace(in.Prompt) == "" {
				return actool.Errorf("至少给 paths 或 prompt：没有材料也没有题面时，本工具无从指纹"), nil
			}
			card, err := buildFingerprintCard(in.Paths, in.Prompt)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if dir := strings.TrimSpace(intercept.WorkingDirectoryFromContext(ctx)); dir != "" {
				path := filepath.Join(dir, "fingerprint.json")
				if b, e := json.MarshalIndent(card, "", "  "); e == nil {
					if e := os.WriteFile(path, b, 0o644); e == nil {
						card.WrittenTo = path
					}
				}
			}
			return jsonResult(card)
		})
}

func tNewChallengeFingerprint() actool.CoreTool { return challengeFingerprint() }

func buildFingerprintCard(paths []string, prompt string) (*fingerprintCard, error) {
	card := &fingerprintCard{
		SchemaVersion: 1,
		GeneratedAt:   time.Now().Format(time.RFC3339),
		Note:          fingerprintNote,
	}
	sigs := map[string]bool{}
	var corpus strings.Builder
	corpus.WriteString(strings.ToLower(prompt))

	analyzed := 0
	for _, p := range dedupePaths(paths) {
		ff, fs, err := analyzeFingerprintFile(p)
		if err != nil {
			card.Errors = append(card.Errors, err.Error())
			continue
		}
		analyzed++
		card.Files = append(card.Files, ff)
		for k := range fs {
			sigs[k] = true
		}
		corpus.WriteString(" ")
		corpus.WriteString(strings.ToLower(filepath.Base(p)))
	}
	if analyzed == 0 && strings.TrimSpace(prompt) == "" {
		if len(card.Errors) > 0 {
			return nil, fmt.Errorf("所有附件都读不了：%s", strings.Join(card.Errors, "；"))
		}
		return nil, fmt.Errorf("没有可分析的材料")
	}

	if len(card.Files) >= 3 {
		sigs[sigFilesMany] = true
	}
	for k := range promptSignals(prompt) {
		sigs[k] = true
	}
	card.Signals = sortedSignalNames(sigs)

	hits := topPriors(matchPriors(sigs, corpus.String()), 5)
	card.Hypotheses = hits
	for i, h := range hits {
		if i >= 3 {
			break
		}
		card.Next = append(card.Next, h.Title+"："+h.Probe)
	}
	if len(hits) == 0 {
		card.Next = append(card.Next,
			"没有先验命中：先用 inspect_binary 建立材料清单、图片/视频用 analyze_media 看一次，"+
				"再用 hypothesis_ledger 记下第一条假设与能证伪它的最小实验。")
	}
	return card, nil
}

// analyzeFingerprintFile returns the per-file facts and the signal set they imply.
func analyzeFingerprintFile(path string) (fingerprintFile, map[string]bool, error) {
	sigs := map[string]bool{}
	st, err := os.Stat(path)
	if err != nil {
		return fingerprintFile{}, sigs, fmt.Errorf("读不到文件 %s: %w", path, err)
	}
	if st.IsDir() {
		return fingerprintFile{}, sigs, fmt.Errorf("%s 是目录，请传具体文件", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return fingerprintFile{}, sigs, fmt.Errorf("打开文件失败 %s: %w", path, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, fingerprintMaxRead))
	if err != nil {
		return fingerprintFile{}, sigs, fmt.Errorf("读取文件失败 %s: %w", path, err)
	}

	ff := fingerprintFile{Path: path, Size: st.Size()}
	if st.Size() > fingerprintMaxRead {
		ff.Notes = append(ff.Notes, "文件超过 64 MiB，只统计了前 64 MiB")
	}

	magic, sig := fingerprintMagic(data)
	ff.Magic = magic
	if sig != "" {
		sigs[sig] = true
	}

	ff.Entropy = shannonEntropy(data)
	switch {
	case ff.Entropy >= 7.9:
		sigs[sigEntropyHigh] = true
	case ff.Entropy < 3.0 && len(data) > 0:
		sigs[sigEntropyLow] = true
	}

	sample := data
	if len(sample) > 1<<20 {
		sample = sample[:1<<20]
	}
	ff.UniqueBytes = uniqueByteCount(sample)
	ff.ZeroRatio = ratioOf(sample, 0)
	ff.RepeatedBlockRatio = repeatedBlockRatio(data)
	ff.PrintableRatio = printableRatio(data)
	ff.TextLike = isPrintableText(data)
	if ff.TextLike {
		sigs[sigText] = true
	}
	if ff.UniqueBytes <= 64 && len(data) >= 4096 {
		sigs[sigSmallAlphabet] = true
	}
	if ff.RepeatedBlockRatio >= 0.30 {
		sigs[sigRepeatedBlock] = true
	}

	numScan := data
	if len(numScan) > fingerprintNumberScan {
		numScan = numScan[:fingerprintNumberScan]
	}
	if np := scanNumbers(numScan); np != nil && np.Count > 0 {
		ff.Numbers = np
		if np.SmallPool {
			sigs[sigNumbersSmall] = true
		}
		if np.Contiguous {
			sigs[sigNumbersRange] = true
		}
		if len(np.DateLike) > 0 {
			sigs[sigDateLike] = true
		}
	}

	return ff, sigs, nil
}

// fingerprintMagic adds the container formats identifyMagic does not name, then
// falls back to it so there is exactly one magic table in the package.
func fingerprintMagic(d []byte) (string, string) {
	if len(d) >= 4 && d[0] == 0x1a && d[1] == 0x45 && d[2] == 0xdf && d[3] == 0xa3 {
		return "Matroska/WebM 容器", sigMatroska
	}
	if len(d) >= 4 && string(d[:4]) == "OggS" {
		return "Ogg 容器", ""
	}
	if len(d) >= 4 && string(d[:4]) == "fLaC" {
		return "FLAC 音频", ""
	}
	m := identifyMagic(d)
	return m, signalForMagic(m)
}

func signalForMagic(m string) string {
	switch {
	case strings.HasPrefix(m, "ELF"):
		return sigELF
	case strings.HasPrefix(m, "PE"):
		return sigPE
	case strings.Contains(m, "图片"):
		return sigImage
	case strings.Contains(m, "pcap"):
		return sigPcap
	case strings.Contains(m, "ZIP"):
		return sigZip
	case strings.Contains(m, "压缩"):
		return sigArchive
	case strings.Contains(m, "PDF"):
		return sigPDF
	case strings.Contains(m, "SQLite"):
		return sigSQLite
	case m == "纯文本":
		return sigText
	}
	return ""
}

func promptSignals(prompt string) map[string]bool {
	out := map[string]bool{}
	if strings.TrimSpace(prompt) == "" {
		return out
	}
	if hostPortRe.MatchString(prompt) || ipPortRe.MatchString(prompt) {
		out[sigInteractive] = true
	}
	return out
}

func uniqueByteCount(d []byte) int {
	var seen [256]bool
	n := 0
	for _, b := range d {
		if !seen[b] {
			seen[b] = true
			n++
		}
	}
	return n
}

func ratioOf(d []byte, want byte) float64 {
	if len(d) == 0 {
		return 0
	}
	n := 0
	for _, b := range d {
		if b == want {
			n++
		}
	}
	return round3(float64(n) / float64(len(d)))
}

func printableRatio(d []byte) float64 {
	n := len(d)
	if n > 4096 {
		n = 4096
	}
	if n == 0 {
		return 0
	}
	ok := 0
	for _, b := range d[:n] {
		if b == '\n' || b == '\r' || b == '\t' || (b >= 0x20 && b < 0x7f) {
			ok++
		}
	}
	return round3(float64(ok) / float64(n))
}

// repeatedBlockRatio is a cheap ECB/repeated-frame detector: 1 - distinct/total
// over the first 128 KiB. A ratio near 0 means every block is new (compressed or
// encrypted); a high ratio means structure the agent should look at directly.
func repeatedBlockRatio(d []byte) float64 {
	n := len(d) / fingerprintBlockBytes
	if n > fingerprintMaxBlocks {
		n = fingerprintMaxBlocks
	}
	if n < 2 {
		return 0
	}
	seen := make(map[[fingerprintBlockBytes]byte]struct{}, n)
	for i := 0; i < n; i++ {
		var block [fingerprintBlockBytes]byte
		copy(block[:], d[i*fingerprintBlockBytes:(i+1)*fingerprintBlockBytes])
		seen[block] = struct{}{}
	}
	return round3(1 - float64(len(seen))/float64(n))
}

// scanNumbers profiles integer tokens in the material.
//
// Deliberately not a full parser: it reads ASCII digit runs and stops at 18
// digits so a 300-digit RSA modulus cannot overflow. What it is for is shape,
// not value — "20k tokens, 926 distinct, 0..925" is the signal that selects the
// seed-enumeration prior, and that survives the simplification.
func scanNumbers(d []byte) *numberProfile {
	if len(d) == 0 {
		return nil
	}
	p := &numberProfile{}
	seen := make(map[uint64]struct{}, 1024)
	var cur uint64
	var digits int
	var tooLong, inNum, first bool

	flush := func() {
		if !inNum {
			return
		}
		if !tooLong {
			p.Count++
			if p.Count <= fingerprintMaxTokens {
				if len(seen) < fingerprintMaxUnique {
					seen[cur] = struct{}{}
				}
				if !first || cur < p.Min {
					p.Min = cur
				}
				if !first || cur > p.Max {
					p.Max = cur
				}
				first = true
				if cur >= 20000101 && cur <= 20991231 && isDateShape(cur) && len(p.DateLike) < 12 {
					p.DateLike = append(p.DateLike, cur)
				}
			} else {
				p.Truncated = true
			}
		}
		cur, digits, tooLong, inNum = 0, 0, false, false
	}

	for _, b := range d {
		if b >= '0' && b <= '9' {
			inNum = true
			if digits < 18 {
				cur = cur*10 + uint64(b-'0')
				digits++
			} else {
				tooLong = true
			}
			continue
		}
		flush()
	}
	flush()

	p.Unique = len(seen)
	if p.Count > 0 && p.Unique > 0 {
		if p.Max >= p.Min && p.Max-p.Min+1 == uint64(p.Unique) && p.Unique <= 100000 {
			p.Contiguous = true
		}
		// 小值池：唯一值不多，且总数至少是唯一值的 3 倍（有重复 → 更像索引/置换）。
		if p.Unique >= 16 && p.Unique <= 8192 && p.Count >= p.Unique*3 {
			p.SmallPool = true
		}
	}
	return p
}

func isDateShape(v uint64) bool {
	m := (v / 100) % 100
	day := v % 100
	return m >= 1 && m <= 12 && day >= 1 && day <= 31
}

func round3(v float64) float64 {
	return float64(int(v*1000+0.5)) / 1000
}

func sortedSignalNames(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func dedupePaths(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, p := range in {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}
