package guard

// shellPathGuard: engine-level protection against unquoted paths in shell input
// (架构层).
//
// The failure: the operator uploads "logd_315a (1).zip". The agent is handed its
// absolute path in the attachment manifest and writes it into Bash or PowerShell
// without quotes. PowerShell parses the parenthesis as a subexpression, Bash
// splits on the space — every command built around it fails, and the agent
// retries variations of the same broken quoting until the run is spent on a
// filename instead of on the challenge. Observed: five consecutive failed
// `ls`/`file` calls on one attachment, then the run never got to solving.
//
// WHY THIS IS NARROW: deciding where one unquoted path ends and the next
// argument begins is not decidable from the string alone — `cp /tmp/a b.txt
// /tmp/c d.txt` has two paths with spaces, and any rule that splits them can
// also split a single legitimately-spaced path. A wrong rewrite corrupts a
// command the model wrote correctly, which is worse than the bug it fixes.
//
// So the gate only fires when it is CERTAIN: the statement must reduce to
// "command, then exactly ONE path-shaped span that runs to end of statement".
// That covers the real failure (a single attachment path at the end of a `file`,
// `ls`, `cat`, `unzip -l` call) and never touches a command with several
// ambiguous arguments. Everything else is left byte-for-byte alone.

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/Autumn-27/norma/hook"
)

// shellSpecialChars break a bare argument. Space and parentheses are the common
// ones in browser-downloaded filenames; the rest round out the set.
const shellSpecialChars = " ()&;|<>`'\""

// leadingPathRe matches a path that starts a statement (also used to detect the
// "already quoted" case so we do not double-wrap).
var leadingPathRe = regexp.MustCompile(`^(?:[A-Za-z]:[\\/]|\\\\|\.{1,2}[\\/]|/)`)

// quoteSingleTrailingPath quotes the single path argument of a simple command.
//
// Accepted shape:  <command words> <path-to-end-of-statement>
// where <command words> contains no path separator. Anything else is refused.
func quoteSingleTrailingPath(stmt string) (string, bool) {
	s := strings.TrimRight(stmt, " \t")
	trail := stmt[len(s):]
	if s == "" {
		return stmt, false
	}
	// Find the LAST whitespace-delimited token start that begins a path.
	idx := -1
	for i := len(s) - 1; i > 0; i-- {
		if s[i-1] == ' ' || s[i-1] == '\t' {
			if leadingPathRe.MatchString(s[i:]) {
				idx = i
				break
			}
		}
	}
	// Also allow the path to be the very first word (e.g. `/tmp/a b/x.sh`).
	if idx < 0 && leadingPathRe.MatchString(s) {
		idx = 0
	}
	if idx < 0 {
		return stmt, false
	}
	head, path := s[:idx], s[idx:]
	if !looksLikePath(path) || !mustQuote(path) {
		return stmt, false
	}
	// The head must not itself contain a path — "cp a b /x y" is ambiguous.
	if strings.ContainsAny(head, `/\`) {
		return stmt, false
	}
	return head + quoteForShell(path) + trail, true
}

// looksLikePath reports whether a span is clearly a filesystem path.
func looksLikePath(tok string) bool {
	if tok == "" || strings.HasPrefix(tok, "-") {
		return false
	}
	return leadingPathRe.MatchString(tok)
}

// mustQuote reports whether a span needs quoting to survive the shell.
func mustQuote(tok string) bool {
	return strings.ContainsAny(tok, shellSpecialChars)
}

// quoteForShell wraps a span in double quotes, escaping what stays meaningful
// inside them. Both Bash and PowerShell treat \" as an escaped quote; PowerShell
// also treats a backtick as its escape character inside double quotes.
func quoteForShell(tok string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range tok {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '`':
			b.WriteString("``")
		case '$':
			b.WriteString(`\$`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// statementSep splits a command into independently-parseable statements WITHOUT
// losing the separators (odd indices hold them).
//
// ORDER IS CRITICAL and Go's regexp does NOT prefer the longest alternative — it
// prefers the leftmost match, then the FIRST alternative that matches. Putting a
// lone `|` before `||` therefore splits `a && b` into `a &` + `& b`, silently
// destroying the operator. Multi-character separators must all come first.
var statementSep = regexp.MustCompile(`(&&|\|\||;|\n|\|)`)

// splitStatements splits a command at statement separators, KEEPING them.
//
// It cannot use regexp.Split: with a capturing group Go returns only the captured
// groups interleaved, and the captured group is itself the separator — so the
// actual separator text is dropped and `a && b` becomes `a ` + ` b`, silently
// destroying the operator. A manual scan is both simpler and provably lossless.
func splitStatements(cmd string) (parts []string) {
	loc := statementSep.FindAllStringIndex(cmd, -1)
	prev := 0
	for _, m := range loc {
		parts = append(parts, cmd[prev:m[0]], cmd[m[0]:m[1]])
		prev = m[1]
	}
	parts = append(parts, cmd[prev:])
	return parts
}

// quotePathsInCommand rewrites the single unsafe trailing path of each statement.
// Returns the original string when nothing needed changing.
func quotePathsInCommand(cmd string) (string, bool) {
	if cmd == "" {
		return cmd, false
	}
	if strings.Contains(cmd, `"`) {
		// Already contains quoting somewhere — the boundary is no longer guessable
		// without a real parser. Refuse rather than risk corrupting it.
		return cmd, false
	}
	parts := splitStatements(cmd)
	changed := false
	for i := 0; i < len(parts); i += 2 { // even indices are statements
		if fixed, ok := quoteSingleTrailingPath(parts[i]); ok {
			parts[i] = fixed
			changed = true
		}
	}
	if !changed {
		return cmd, false
	}
	return strings.Join(parts, ""), true
}

// shellPathPreCheck runs on Bash/shell input and rewrites the command in place.
func (g *Guard) shellPathPreCheck(ctx context.Context, ev hook.Event, input json.RawMessage) (json.RawMessage, bool) {
	switch ev.ToolName {
	case "Bash", "shell_open":
	default:
		return nil, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(input, &fields) != nil || fields == nil {
		return nil, false
	}
	var command, shell string
	_ = json.Unmarshal(fields["command"], &command)
	_ = json.Unmarshal(fields["shell"], &shell)
	// POSIX and PowerShell have different quoting rules. Leave explicit Windows
	// shells untouched rather than turning a valid call into a different command.
	if command == "" || (shell != "" && shell != "bash" && shell != "sh") {
		return nil, false
	}
	fixed, changed := quotePathsInCommand(command)
	if !changed {
		return nil, false
	}
	fields["command"], _ = json.Marshal(fixed)
	out, err := json.Marshal(fields) // retain shell and every other original field
	return out, err == nil
}
