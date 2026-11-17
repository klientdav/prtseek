package agent

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/intercept"
)

func makeZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := zip.NewWriter(f)
	for name, body := range files {
		fw, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write([]byte(body))
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func makeTarGz(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gz.Close()
}

func runExtract(t *testing.T, dir, path string) map[string]any {
	t.Helper()
	in, _ := json.Marshal(map[string]any{"path": path})
	res, err := tNewExtractArchive().Call(intercept.WithReviewWorkingDirectory(context.Background(), dir), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("tool error: %s", res.Flatten())
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestExtractZip(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "chal.zip")
	makeZip(t, src, map[string]string{
		"readme.txt":        "hint: password is in the filename",
		"src/flag_check.py": "print('hi')",
		"src/data.bin":      strings.Repeat("x", 2000),
	})
	out := runExtract(t, dir, src)
	if n, _ := out["file_count"].(float64); n != 3 {
		t.Errorf("file_count = %v, want 3", out["file_count"])
	}
	dest := out["dest"].(string)
	// Files must actually be on disk.
	if _, err := os.Stat(filepath.Join(dest, "readme.txt")); err != nil {
		t.Errorf("readme.txt not extracted: %v", err)
	}
	notable, _ := out["notable"].([]any)
	joined := ""
	for _, n := range notable {
		joined += n.(string) + " "
	}
	if !strings.Contains(joined, "readme") {
		t.Errorf("notable should surface readme: %v", notable)
	}
	largest, _ := out["largest"].([]any)
	if len(largest) == 0 || !strings.Contains(largest[0].(string), "data.bin") {
		t.Errorf("largest should be data.bin: %v", largest)
	}
}

// Zip-slip must be refused: an entry named ../../evil must not be written outside
// the destination directory.
func TestExtractZipRefusesTraversal(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "evil.zip")
	makeZip(t, src, map[string]string{
		"../../escaped.txt": "pwned",
		"ok.txt":            "fine",
	})
	out := runExtract(t, dir, src)
	dest := out["dest"].(string)
	// The traversal file must not exist above dest.
	if _, err := os.Stat(filepath.Join(dest, "..", "..", "escaped.txt")); err == nil {
		t.Error("zip-slip escaped the destination directory")
	}
	// The safe entry still extracts.
	if _, err := os.Stat(filepath.Join(dest, "ok.txt")); err != nil {
		t.Errorf("safe entry not extracted: %v", err)
	}
	notes, _ := out["notes"].([]any)
	joined := ""
	for _, n := range notes {
		joined += n.(string) + " "
	}
	if !strings.Contains(joined, "穿越") && !strings.Contains(joined, "可疑") {
		t.Errorf("traversal should be reported: %v", notes)
	}
}

func TestExtractTarGz(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "chal.tar.gz")
	makeTarGz(t, src, map[string]string{
		"a/hint.md": "# hint",
		"a/big.bin": strings.Repeat("y", 3000),
	})
	out := runExtract(t, dir, src)
	if n, _ := out["file_count"].(float64); n != 2 {
		t.Errorf("file_count = %v, want 2", out["file_count"])
	}
	if _, err := os.Stat(filepath.Join(out["dest"].(string), "a", "hint.md")); err != nil {
		t.Errorf("hint.md not extracted: %v", err)
	}
}

func TestExtractRejectsUnknownFormat(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "x.7z")
	if err := os.WriteFile(src, []byte("not really 7z"), 0o644); err != nil {
		t.Fatal(err)
	}
	in, _ := json.Marshal(map[string]any{"path": src})
	res, _ := tNewExtractArchive().Call(intercept.WithReviewWorkingDirectory(context.Background(), dir), in, nil)
	if !res.IsError || !strings.Contains(res.Flatten(), "7z") {
		t.Errorf("unsupported format should say which tool to use: %s", res.Flatten())
	}
}

// The listing must stay bounded even for a big archive.
func TestExtractListingBounded(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "many.zip")
	files := map[string]string{}
	for i := 0; i < 600; i++ {
		files[filepath.Join("d", "f"+itoaRune(i)+".txt")] = "x"
	}
	makeZip(t, src, files)
	out := runExtract(t, dir, src)
	sample, _ := out["sample"].([]any)
	if len(sample) > archiveListPreview {
		t.Errorf("sample not capped: %d entries", len(sample))
	}
}
