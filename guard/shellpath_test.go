package guard

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Autumn-27/norma/hook"
)

func TestQuotePathsInCommand(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		changed bool
	}{
		// The real-world failure: browser attachment with a space and parens.
		{
			`file J:\ai\新建文件夹\prtseek\data\sessions\conv-42\uploads\logd_315a (1).zip`,
			`file "J:\ai\新建文件夹\prtseek\data\sessions\conv-42\uploads\logd_315a (1).zip"`,
			true,
		},
		// A path-only command.
		{`/tmp/my script.sh`, `"/tmp/my script.sh"`, true},
		// Already quoted anywhere → refuse to touch the whole command.
		{`file "J:\x\a b.zip"`, `file "J:\x\a b.zip"`, false},
		// Safe paths: untouched, byte for byte.
		{`cat /etc/passwd`, `cat /etc/passwd`, false},
		{`ls ./a/b.bin`, `ls ./a/b.bin`, false},
		{`grep -r flag .`, `grep -r flag .`, false},
		{`echo hello`, `echo hello`, false},
		// Ambiguous: several path-shaped args. Refuse rather than guess.
		{`cp /tmp/a b.txt /tmp/c d.txt`, `cp /tmp/a b.txt /tmp/c d.txt`, false},
		// Each statement is judged on its own: the first is already valid and is
		// left alone, the second gets its trailing path quoted.
		{`cat /tmp/x && cat /tmp/a b.txt`, `cat /tmp/x && cat "/tmp/a b.txt"`, true},
		// Each statement is judged alone. Here the second statement's head
		// (`file`) is clean, so only its path is quoted.
		{`echo ok && file /tmp/a b.zip`, `echo ok && file "/tmp/a b.zip"`, true},
		{`true; file /tmp/x y.bin`, `true; file "/tmp/x y.bin"`, true},
	}
	for _, c := range cases {
		got, changed := quotePathsInCommand(c.in)
		if got != c.want || changed != c.changed {
			t.Errorf("quotePathsInCommand(%q)\n got  %q changed=%v\n want %q changed=%v", c.in, got, changed, c.want, c.changed)
		}
	}
}

func TestQuoteForShellEscapes(t *testing.T) {
	if got := quoteForShell(`a "b" $c`); got != `"a \"b\" \$c"` {
		t.Errorf("got %q", got)
	}
}

// A command that is already valid must come back identical, because the hook
// rewrites real commands in production.
func TestQuotePathsLeavesOrdinaryCommandsAlone(t *testing.T) {
	ordinary := []string{
		`python3 solve.py`,
		`strings ./p.bin | head -50`,
		`grep -rn "flag{" .`,
		`for f in *.zip; do unzip -l "$f"; done`,
		`curl -s http://1.2.3.4:8080/api/ver`,
		`go test ./...`,
		`mkdir -p out && cp a.bin out/`,
	}
	for _, cmd := range ordinary {
		if got, changed := quotePathsInCommand(cmd); changed || got != cmd {
			t.Errorf("ordinary command was modified:\n in  %q\n out %q", cmd, got)
		}
	}
}

// Bash and shell_open both go through the hook; other tools must not be touched.
func TestShellPathPreCheckToolScope(t *testing.T) {
	g := New()
	in, _ := json.Marshal(map[string]any{"command": `file /tmp/a b.zip`})
	if _, ok := g.shellPathPreCheck(context.Background(), hook.Event{ToolName: "Read"}, in); ok {
		t.Error("Read must not be rewritten")
	}
	out, ok := g.shellPathPreCheck(context.Background(), hook.Event{ToolName: "Bash"}, in)
	if !ok {
		t.Fatal("Bash with an unsafe path should be rewritten")
	}
	var parsed struct{ Command string `json:"command"` }
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Command != `file "/tmp/a b.zip"` {
		t.Errorf("command = %q", parsed.Command)
	}
}
