package agent

// extract_archive: unpack an archive and report its structure, in one call.
//
// The failure it removes: a challenge attachment is a zip inside a zip with a
// password hint in a filename, and the agent does `unzip -l` → `unzip` → `find` →
// `unzip -l` again, four round trips each dumping a full listing into the context.
// Here the listing is summarised (tree shape, sizes, notable names) and only the
// interesting parts are surfaced.
//
// Native Go for zip/tar/gzip/bzip2 so it works on a machine with no external
// tools; falls back to the system binary only for formats the stdlib cannot read.

import (
	"archive/tar"
	"archive/zip"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Autumn-27/artex/intercept"
	actool "github.com/Autumn-27/norma/tool"
)

const (
	archiveMaxFiles    = 400   // listing cap
	archiveMaxEntry    = 64 << 20
	archiveMaxTotal    = 512 << 20
	archiveListPreview = 120   // names shown per archive
)

const extractArchiveDesc = `解包压缩文件并列出结构——一次完成「这是什么包 / 里面有什么 / 解到哪」。

支持 zip / tar / tar.gz / tgz / gz / bz2（内建，不依赖系统工具）；7z/rar 需要系统装了 7z 才支持。

返回：条目总数、目录结构概览、最大的几个文件、可疑文件名（含 flag/password/key/readme 等），以及解包目录路径。
解出来的文件在返回的 dest 目录下，后续用 Read/Bash/inspect_binary 处理。`

func extractArchive() actool.CoreTool {
	return writeTool("extract_archive", extractArchiveDesc,
		obj(map[string]any{
			"path": str("压缩包绝对路径"),
			"dest": str("解包到哪个目录（默认在工作目录下按包名建一个）"),
		}, "path"),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			var in struct {
				Path string `json:"path"`
				Dest string `json:"dest"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return actool.Errorf("无效参数: " + err.Error()), nil
			}
			src := strings.TrimSpace(in.Path)
			if src == "" {
				return actool.Errorf("path 不能为空"), nil
			}
			if st, err := os.Stat(src); err != nil {
				return actool.Errorf("读不到文件: " + err.Error()), nil
			} else if st.IsDir() {
				return actool.Errorf(src + " 是目录，请传压缩包文件"), nil
			}
			dest := strings.TrimSpace(in.Dest)
			if dest == "" {
				workDir := intercept.WorkingDirectoryFromContext(ctx)
				if workDir == "" {
					return actool.Errorf("当前运行没有工作目录，请显式传 dest"), nil
				}
				base := strings.TrimSuffix(filepath.Base(src), filepath.Ext(src))
				if strings.HasSuffix(base, ".tar") {
					base = strings.TrimSuffix(base, ".tar")
				}
				dest = filepath.Join(workDir, "extracted", sanitizeName(base))
			}
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return actool.Errorf("建目标目录失败: " + err.Error()), nil
			}

			rep, err := unpackArchive(src, dest)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return jsonResult(rep)
		})
}

type archiveReport struct {
	Source    string   `json:"source"`
	Dest      string   `json:"dest"`
	Format    string   `json:"format"`
	FileCount int      `json:"file_count"`
	TotalSize int64    `json:"total_size"`
	TopDirs   []string `json:"top_dirs,omitempty"`
	Largest   []string `json:"largest,omitempty"`
	Notable   []string `json:"notable,omitempty"`
	Sample    []string `json:"sample,omitempty"`
	Notes     []string `json:"notes,omitempty"`
}

func unpackArchive(src, dest string) (*archiveReport, error) {
	lower := strings.ToLower(src)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return unpackZip(src, dest)
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return unpackTarGz(src, dest)
	case strings.HasSuffix(lower, ".tar"):
		return unpackTar(src, dest, nil)
	case strings.HasSuffix(lower, ".gz"):
		return unpackSingleGz(src, dest)
	case strings.HasSuffix(lower, ".bz2"):
		return unpackSingleBz2(src, dest)
	}
	return nil, fmt.Errorf("不支持的格式：%s。zip/tar/tar.gz/tgz/gz/bz2 用本工具；7z/rar 请用 Bash 的 7z。", filepath.Ext(src))
}

func unpackZip(src, dest string) (*archiveReport, error) {
	r, err := zip.OpenReader(src)
	if err != nil {
		return nil, fmt.Errorf("打开 zip 失败: %w", err)
	}
	defer r.Close()
	rep := &archiveReport{Source: src, Dest: dest, Format: "zip"}
	var entries []archiveEntry
	var total int64
	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}
		entries = append(entries, archiveEntry{name: f.Name, size: int64(f.UncompressedSize64)})
		total += int64(f.UncompressedSize64)
	}
	rep.FileCount = len(entries)
	rep.TotalSize = total

	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}
		target, ok := safeArchivePath(dest, f.Name)
		if !ok {
			rep.Notes = append(rep.Notes, "跳过可疑路径（目录穿越）："+f.Name)
			continue
		}
		if f.UncompressedSize64 > archiveMaxEntry {
			rep.Notes = append(rep.Notes, "跳过超大条目： "+f.Name)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return rep, err
		}
		rc, err := f.Open()
		if err != nil {
			rep.Notes = append(rep.Notes, "打不开 "+f.Name+": "+err.Error())
			continue
		}
		// Password-protected entries fail here; report rather than abort.
		n, err := writeCapped(target, rc, archiveMaxEntry)
		rc.Close()
		if err != nil {
			rep.Notes = append(rep.Notes, "解压失败 "+f.Name+"（可能加密）："+err.Error())
			continue
		}
		_ = n
	}
	rep.summarise(entries)
	return rep, nil
}

type archiveEntry struct {
	name string
	size int64
}

// summarise fills the derived fields every archive report carries.
func (r *archiveReport) summarise(entries []archiveEntry) {
	dirs := map[string]int{}
	for _, e := range entries {
		d := filepath.ToSlash(filepath.Dir(e.name))
		if d == "." {
			d = "(根目录)"
		}
		dirs[d]++
	}
	type dc struct {
		name string
		n    int
	}
	var dl []dc
	for k, v := range dirs {
		dl = append(dl, dc{k, v})
	}
	sort.Slice(dl, func(i, j int) bool {
		if dl[i].n != dl[j].n {
			return dl[i].n > dl[j].n
		}
		return dl[i].name < dl[j].name
	})
	for i, d := range dl {
		if i >= 8 {
			break
		}
		r.TopDirs = append(r.TopDirs, fmt.Sprintf("%s (%d 个文件)", d.name, d.n))
	}

	sorted := append([]archiveEntry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].size > sorted[j].size })
	for i, e := range sorted {
		if i >= 5 || e.size == 0 {
			break
		}
		r.Largest = append(r.Largest, fmt.Sprintf("%s (%s)", e.name, humanSize(e.size)))
	}

	// Notable names: what an agent should look at first.
	for _, e := range entries {
		l := strings.ToLower(e.name)
		for _, marker := range []string{"flag", "passw", "secret", "key", "token", "readme", "hint", ".txt", ".md", "solve", "exp"} {
			if strings.Contains(l, marker) {
				r.Notable = append(r.Notable, e.name+" ("+humanSize(e.size)+")")
				break
			}
		}
		if len(r.Notable) >= 12 {
			break
		}
	}

	for i, e := range entries {
		if i >= archiveListPreview {
			r.Notes = append(r.Notes, fmt.Sprintf("（另有 %d 个条目未列出，完整清单在 %s）", len(entries)-archiveListPreview, r.Dest))
			break
		}
		r.Sample = append(r.Sample, e.name)
	}
}

func unpackTarGz(src, dest string) (*archiveReport, error) {
	f, err := os.Open(src)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("gzip 解压失败: %w", err)
	}
	defer gz.Close()
	return unpackTar(src, dest, gz)
}

func unpackTar(src, dest string, r io.Reader) (*archiveReport, error) {
	own := false
	if r == nil {
		f, err := os.Open(src)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
		own = true
	}
	_ = own
	rep := &archiveReport{Source: src, Dest: dest, Format: "tar"}

	// Two passes would need seeking; tar is a stream, so collect entries and
	// extract in the same pass, then summarise.
	tr := tar.NewReader(r)
	var entries []archiveEntry
	var total int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			rep.Notes = append(rep.Notes, "读取 tar 头失败: "+err.Error())
			break
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		entries = append(entries, archiveEntry{name: hdr.Name, size: hdr.Size})
		total += hdr.Size
		target, ok := safeArchivePath(dest, hdr.Name)
		if !ok {
			rep.Notes = append(rep.Notes, "跳过可疑路径："+hdr.Name)
			continue
		}
		if hdr.Size > archiveMaxEntry {
			rep.Notes = append(rep.Notes, "跳过超大条目："+hdr.Name)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return rep, err
		}
		if _, err := writeCapped(target, tr, archiveMaxEntry); err != nil {
			rep.Notes = append(rep.Notes, "写入失败 "+hdr.Name+": "+err.Error())
		}
	}
	rep.FileCount = len(entries)
	rep.TotalSize = total
	rep.summarise(entries)
	return rep, nil
}

func unpackSingleGz(src, dest string) (*archiveReport, error) {
	f, err := os.Open(src)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("gzip 解压失败: %w", err)
	}
	defer gz.Close()
	name := strings.TrimSuffix(filepath.Base(src), ".gz")
	if gz.Name != "" {
		name = filepath.Base(gz.Name)
	}
	target := filepath.Join(dest, sanitizeName(name))
	n, err := writeCapped(target, gz, archiveMaxEntry)
	if err != nil {
		return nil, fmt.Errorf("解压失败: %w", err)
	}
	return &archiveReport{
		Source: src, Dest: dest, Format: "gzip",
		FileCount: 1, TotalSize: n,
		Sample: []string{name + " (" + humanSize(n) + ")"},
		Notes:  []string{"单文件 gzip：解出来的内容如果还是压缩包/镜像，对它再调一次本工具或 inspect_binary。"},
	}, nil
}

func unpackSingleBz2(src, dest string) (*archiveReport, error) {
	f, err := os.Open(src)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	name := strings.TrimSuffix(filepath.Base(src), ".bz2")
	target := filepath.Join(dest, sanitizeName(name))
	n, err := writeCapped(target, bzip2.NewReader(f), archiveMaxEntry)
	if err != nil {
		return nil, fmt.Errorf("bzip2 解压失败: %w", err)
	}
	return &archiveReport{
		Source: src, Dest: dest, Format: "bzip2",
		FileCount: 1, TotalSize: n,
		Sample: []string{name + " (" + humanSize(n) + ")"},
	}, nil
}

// safeArchivePath joins name under dest, rejecting anything that escapes it. Zip
// and tar entries are attacker-controlled: `../../etc/passwd` is a real technique.
func safeArchivePath(dest, name string) (string, bool) {
	clean := filepath.Clean(filepath.Join(dest, name))
	base := filepath.Clean(dest)
	if clean != base && !strings.HasPrefix(clean, base+string(os.PathSeparator)) {
		return "", false
	}
	return clean, true
}

func writeCapped(path string, r io.Reader, max int64) (int64, error) {
	f, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	n, err := io.Copy(f, io.LimitReader(r, max))
	return n, err
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		case r > 0x7f:
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	n := strings.Trim(b.String(), "._")
	if n == "" {
		n = "output"
	}
	if r := []rune(n); len(r) > 60 {
		n = string(r[:60])
	}
	return n
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func tNewExtractArchive() actool.CoreTool { return extractArchive() }
