package agent

import (
	"sort"
	"strings"
)

// 先验表：指纹 → 假设 → 最便宜的判别实验（架构层，不是提示词层）。
//
// 为什么需要这张表。复盘本项目的失败会话，最贵的错误不是「工具不会用」，而是
// 「第一步走错方向」：neuron_shuffle 的 926 个唯一值已经摆在材料里，模型却去穷举
// 结构分组与行列置换，28 轮 / 8 分 46 秒 / 430 万候选全部落空，直到有人把
// 「小值池 → PRNG 日期种子」这条先验递到面前。工具决定执行速度，先验决定有没有解。
//
// 提示词里的建议是散文，模型读完可以忽略；这里是机械匹配：指纹命中就必出假设，
// 每条假设都绑定一个能在几分钟内证伪的探针。匹配结果由 challenge_fingerprint
// 返回，并落到 <workdir>/fingerprint.json，供下游 Command/Solver 直接读。
//
// 表是数据，不是策略：新增先验 = 在 ctfPriors 里加一条；新增可计算的指纹 =
// fingerprint.go 里加一个信号。匹配逻辑只有 matchPriors 一处。

// 指纹信号名。计算在 fingerprint.go，匹配在本文件；两边共用常量，
// 避免字符串拼写漂移导致先验静默失配（失配不会报错，只会让先验永远不触发）。
const (
	sigText          = "format.text"
	sigImage         = "format.image"
	sigMatroska      = "format.matroska"
	sigPcap          = "format.pcap"
	sigZip           = "format.zip"
	sigArchive       = "format.archive"
	sigELF           = "format.elf"
	sigPE            = "format.pe"
	sigPDF           = "format.pdf"
	sigSQLite        = "format.sqlite"
	sigEntropyHigh   = "entropy.high"
	sigEntropyLow    = "entropy.low"
	sigSmallAlphabet = "bytes.small_alphabet"
	sigRepeatedBlock = "blocks.repeated"
	sigNumbersSmall  = "numbers.small_pool"
	sigNumbersRange  = "numbers.contiguous"
	sigDateLike      = "numbers.date_like"
	sigFilesMany     = "files.many"
	sigInteractive   = "prompt.interactive"
)

// ctfPrior is one row of the table.
//
// Matching rules (all optional, but at least one of the three must hit):
//   - Signals:    every listed signal must be present
//   - AnySignals: at least one listed signal must be present
//   - Keywords:   at least one substring must appear in the prompt or a filename
//
// Probe is the point of the row: a discriminating experiment, not a vague hint.
// A prior without a cheap probe is a belief, and beliefs are what this table
// exists to replace.
type ctfPrior struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`
	Signals    []string `json:"signals,omitempty"`
	AnySignals []string `json:"any_signals,omitempty"`
	Keywords   []string `json:"keywords,omitempty"`
	Hypothesis string   `json:"hypothesis"`
	Probe      string   `json:"probe"`
	Budget     string   `json:"budget,omitempty"`
	Pitfall    string   `json:"pitfall,omitempty"`
}

// ctfPriors is ordered by how often the pattern actually appears in CTF work,
// not by sophistication. The first rows are the ones that rescue mid-tier
// challenges; the lattice/GUI rows are the ones that stop hours of空转.
var ctfPriors = []ctfPrior{
	{
		ID:         "small_pool_permutation",
		Title:      "小值池 / 置换序列",
		AnySignals: []string{sigNumbersSmall, sigNumbersRange},
		Hypothesis: "材料里的数字是置换/索引/标签序列（唯一值远少于总数）。先假设它由某个 PRNG 生成、种子来自可枚举的小空间（日期、时间戳、固定常量），而不是先假设编码或加密。",
		Probe:      "先算三个数：总数 N、唯一值 U、值域 [min,max]。若 U ≤ 4096 且覆盖连续区间，直接枚举种子：numpy default_rng(YYYYMMDD) / RandomState(seed) / Go math/rand(seed) / Python random(seed)，每个候选重放前 8 个值，与文件前 8 个值比对；命中后再解全量。",
		Budget:     "10–20 分钟；先跑 1 万个候选。",
		Pitfall:    "不要先穷举结构分组/行列置换——那是 O(N!) 的空间；种子空间通常只有 10^4–10^6。",
	},
	{
		ID:      "date_seed",
		Title:   "日期型种子",
		Signals: []string{sigDateLike},
		Hypothesis: "材料里出现合法日期（YYYYMMDD），很可能就是 PRNG/加密的种子或密钥来源。",
		Probe:      "取所有 8 位日期，按 ±3 天扩展，配合 numpy / Go / Java / Python 的常见 PRNG 各试一遍；先比对前几个输出，再解全量。",
		Budget:     "5–10 分钟。",
	},
	{
		ID:         "mkv_multistream",
		Title:      "多轨容器（Matroska/WebM）",
		Signals:    []string{sigMatroska},
		Hypothesis: "多轨容器里，flag 更可能在某一轨的帧序列/时间轴里，而不是在某条轨的可打印字符串里。",
		Probe:      "ffprobe -show_streams 列全部轨；逐轨导出后，对同尺寸帧做逐像素跨帧方差（时间稳定性），先找出哪一轨有结构化信号，再深挖那一轨。",
		Budget:     "15–30 分钟。",
		Pitfall:    "不要先逐帧 OCR 或逐帧 strings——成本高且通常无增量。",
	},
	{
		ID:         "pcap_layers",
		Title:      "流量分层",
		Signals:    []string{sigPcap},
		Hypothesis: "流量题的关键在协议分层与流重组，不在单包 payload。",
		Probe:      "tshark -q -z io,phs 看分层；再 tshark -T fields 导出每个流的长度/端口；对可疑流 follow 并导出原始字节，最后才看内容。",
		Budget:     "20–40 分钟。",
		Pitfall:    "不要先 strings 整个 pcap。",
	},
	{
		ID:         "image_modality",
		Title:      "图片：先语义后像素",
		Signals:    []string{sigImage},
		Hypothesis: "图片题先看整体语义，再看像素层；两者顺序反了会浪费大量轮次。",
		Probe:      "先 analyze_media 让视觉模型描述一次（主体、布局、文字、场景）；再按描述决定位平面/通道/调色板/EXIF/标识数据库哪一条。",
		Pitfall:    "反复 OCR 同一张图是零增量的典型死路。",
	},
	{
		ID:         "high_entropy_blob",
		Title:      "高熵数据块",
		Signals:    []string{sigEntropyHigh},
		Hypothesis: "高熵块是加密/压缩数据；密钥或参数几乎一定在题面、文件名或同目录的其他文件里。",
		Probe:      "先确认密钥/IV/参数是否已在材料中（题面、文件名、常量、其他附件）；没有就先找参数，别爆破。",
		Budget:     "先花 10 分钟找参数，再决定是否爆破。",
		Pitfall:    "直接 strings / 暴力猜密钥通常是浪费时间。",
	},
	{
		ID:         "zip_structure",
		Title:      "归档结构优先",
		Signals:    []string{sigZip},
		Hypothesis: "先看归档结构，再看内容：多文件、注释、伪加密位、文件名编码都可能承载信息。",
		Probe:      "unzip -l -v 看条目/压缩方法/注释；检查通用位标记的加密位（伪加密）；再决定是否 extract_archive。",
	},
	{
		ID:         "elf_reverse",
		Title:      "ELF：先校验分支后全量反编译",
		Signals:    []string{sigELF},
		Hypothesis: "先定位输入到校验分支，再看关键常量；全量反编译是最后一步，不是第一步。",
		Probe:      "checksec → 主函数 → 校验分支；strings 找 flag 形状/提示语；确认是逐字节比较、哈希、还是变换，再决定动态还是静态。",
		Pitfall:    "不要一上来就全量反编译所有函数。",
	},
	{
		ID:         "arx_custom_cipher",
		Title:      "自定义 ARX / 轮函数",
		Keywords:   []string{"arx", "rotl", "rotr", "循环移位", "自定义加密", "中间相遇", "mitm"},
		Hypothesis: "自定义 ARX/轮函数在状态空间小时，中间相遇比符号执行快几个数量级。",
		Probe:      "先估状态位数与轮数：状态 ≤ 32 bit 且可拆两半 → 枚举一半建表、枚举另一半查表；先用 2^20 量级验证方向。",
		Budget:     "先 10 分钟估复杂度，再决定跑不跑。",
		Pitfall:    "不要先上 angr/z3 跑完整搜索——符号执行在 ARX 上很容易爆炸。",
	},
	{
		ID:         "lattice_crypto",
		Title:      "格题先算可行性",
		Keywords:   []string{"lwe", "ring-lwe", "ntru", "bkz", "lll", "格", "lattice", "svp", "coppersmith"},
		Hypothesis: "格/Coppersmith 题先算可行性：维度、β、样本数决定能不能在时间盒内跑完。",
		Probe:      "写下 (n, q, β, 样本数)，用 fpylll 在小维度（如 n/4）跑一次看是否出短向量；不可行就换攻击面（部分泄露/小密钥/结构），不要硬跑全量。",
		Budget:     "先 5 分钟算参数，再决定是否投入小时级计算。",
		Pitfall:    "没有 fpylll/G6K 和小时级预算时，直接开跑 BKZ 是最常见的空转。",
	},
	{
		ID:         "interactive_service",
		Title:      "多轮交互服务",
		Signals:    []string{sigInteractive},
		Hypothesis: "多轮交互服务，状态在连接里；每次重连都会丢状态，协议题会永远卡在第一轮。",
		Probe:      "先建立一个持久连接（pwntools remote / 自写 socket 脚本），把完整 transcript 落盘；确认每一轮的前置条件与可复用状态。",
		Pitfall:    "用一次性 Bash + nc 反复重连。",
	},
	{
		ID:         "gui_desktop",
		Title:      "需要真实 GUI",
		Keywords:   []string{"vnc", "远程桌面", "desktop", "kiosk", "x11", "d-bus", "dbus", "窗口管理器"},
		Hypothesis: "这题需要真实 GUI 交互（窗口管理器/文件管理器/终端/D-Bus），纯命令行猜快捷键通常一步都走不对。",
		Probe:      "先确认环境里有没有 VNC/浏览器/xdotool；截图交给视觉模型定位控件，再用坐标点击；把每一步的截图落盘。",
		Pitfall:    "在无头环境里硬猜 GUI 操作顺序。",
	},
	{
		ID:         "many_attachments",
		Title:      "多附件先建清单",
		Signals:    []string{sigFilesMany},
		Hypothesis: "多附件通常有主从关系：先建立文件清单与相互引用（哈希、文件名、时间），再决定主攻哪个。",
		Probe:      "对每个附件跑一次 challenge_fingerprint/inspect_binary，列出格式、大小、哈希、时间；找同名/同哈希/互补格式，再决定顺序。",
	},
	{
		ID:         "text_puzzle",
		Title:      "文本材料先判定结构",
		Signals:    []string{sigText},
		Hypothesis: "文本材料先做编码/语言/结构判定，不要直接猜 flag。",
		Probe:      "统计字符集、行长度、重复模式；试 decode_layers 一次；再决定是古典密码、编码、还是结构化数据（JSON/CSV/日志）。",
	},
}

// priorHit is a matched row plus why it matched, so the model can audit the
// recommendation instead of treating it as an oracle.
type priorHit struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`
	Score      int      `json:"score"`
	Hypothesis string   `json:"hypothesis"`
	Probe      string   `json:"probe"`
	Budget     string   `json:"budget,omitempty"`
	Pitfall    string   `json:"pitfall,omitempty"`
	Matched    []string `json:"matched"`
}

// matchPriors scores every row against the observed signals and the keyword
// corpus (prompt + filenames, already lowercased here so callers cannot forget).
//
// Signal hits weigh more than keyword hits: a computed fingerprint is evidence,
// a word in the prompt is a hint. Ties break on ID so the output is stable
// across runs — a recommendation that reorders itself looks like new information.
func matchPriors(signals map[string]bool, corpus string) []priorHit {
	corpus = strings.ToLower(corpus)
	var hits []priorHit
	for _, p := range ctfPriors {
		score := 0
		var matched []string

		if len(p.Signals) > 0 {
			ok := true
			for _, s := range p.Signals {
				if !signals[s] {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
			score += 3 * len(p.Signals)
			matched = append(matched, p.Signals...)
		}

		anyHit := 0
		for _, s := range p.AnySignals {
			if signals[s] {
				anyHit++
				matched = append(matched, s)
			}
		}
		if len(p.AnySignals) > 0 && anyHit == 0 {
			continue
		}
		score += 2 * anyHit

		kwHit := 0
		for _, k := range p.Keywords {
			if strings.Contains(corpus, strings.ToLower(k)) {
				kwHit++
				matched = append(matched, "kw:"+k)
			}
		}
		if len(p.Keywords) > 0 && kwHit == 0 {
			continue
		}
		score += kwHit

		// A row with no criteria at all would match everything; refuse it.
		if len(p.Signals) == 0 && len(p.AnySignals) == 0 && len(p.Keywords) == 0 {
			continue
		}
		if score <= 0 {
			continue
		}
		hits = append(hits, priorHit{
			ID: p.ID, Title: p.Title, Score: score,
			Hypothesis: p.Hypothesis, Probe: p.Probe,
			Budget: p.Budget, Pitfall: p.Pitfall,
			Matched: matched,
		})
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].ID < hits[j].ID
	})
	return hits
}

// topPriors caps the recommendation list. More than five and the model starts
// treating it as a menu to browse instead of a first move to execute.
func topPriors(hits []priorHit, n int) []priorHit {
	if n <= 0 || len(hits) <= n {
		return hits
	}
	return hits[:n]
}
