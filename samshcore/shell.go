package samshcore

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode"
)

// tokenize splits a command line the way a POSIX shell would for the subset we
// support: whitespace separation, single/double quotes, backslash escapes, and
// the operator tokens | > >> 2> 2>>.
// backslashEscapes reports whether `\` acts as an escape character. On POSIX
// shells it does; on Windows it is the path separator and must stay literal.
func backslashEscapes() bool { return !isWindows() }

func tokenize(s string) ([]string, error) {
	var toks []string
	var cur strings.Builder
	inTok := false
	flush := func() {
		if inTok {
			toks = append(toks, cur.String())
			cur.Reset()
			inTok = false
		}
	}

	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case ' ', '\t', '\r', '\n':
			flush()
		case '\'':
			inTok = true
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return nil, errors.New("syntax error: unterminated single quote")
			}
			// [v0.3.6 quote-literal] 单引号里的 `$` 是字面量：打上哨兵，
			// 展开阶段（expandWords）跳过它，避免 `echo '$HOME'` 被展开。
			cur.WriteString(strings.ReplaceAll(s[i+1:i+1+j], "$", literalDollar))
			i += j + 1
		case '"':
			inTok = true
			i++
			closed := false
			for ; i < len(s); i++ {
				if s[i] == '\\' && i+1 < len(s) {
					switch s[i+1] {
					case '"', '\\', '$', '`':
						// `\$` must stay literal through expansion.
						if s[i+1] == '$' {
							cur.WriteString(literalDollar)
						} else {
							cur.WriteByte(s[i+1])
						}
						i++
						continue
					}
					// `\n` and `\t` are NOT escapes inside double quotes -- a
					// POSIX shell leaves them literal. Translating them silently
					// turned every heredoc-style script into broken source; the
					// rule is now: real newlines survive, `\n` stays two bytes.
					cur.WriteByte(s[i])
					continue
				}
				if s[i] == '"' {
					closed = true
					break
				}
				cur.WriteByte(s[i])
			}
			if !closed {
				return nil, errors.New("syntax error: unterminated double quote")
			}
		case '\\':
			inTok = true
			if !backslashEscapes() {
				// Windows: `\` is a path separator, not an escape. Treating it
				// as one turned `cat C:\Users\x` into `cat C:Usersx` and made
				// every absolute path unusable for embedding desktop apps.
				cur.WriteByte('\\')
				continue
			}
			if i+1 < len(s) {
				// `\$` outside quotes is literal too — same sentinel rule.
				if s[i+1] == '$' {
					cur.WriteString(literalDollar)
				} else {
					cur.WriteByte(s[i+1])
				}
				i++
			}
		case '|':
			flush()
			toks = append(toks, "|")
		case '>':
			flush()
			op := ">"
			if i+1 < len(s) && s[i+1] == '>' {
				op = ">>"
				i++
			}
			if n := len(toks); n > 0 && (toks[n-1] == "2" || toks[n-1] == "1") {
				fd := toks[n-1]
				toks = toks[:n-1]
				op = fd + op
			}
			// [FIX fd-dup] `2>&1` / `>&1` / `>&2`: the target is an FD COPY,
			// not a file. The old tokenizer stopped after the `>` and let
			// `&1` fall through as the NEXT token — parseRedirects then took
			// it as the redirect PATH: fenced hosts hard-failed every
			// `2>&1` with "path escapes root fence \"/\": …&1", and
			// unrestricted hosts silently wrote a junk file named `&1` and
			// lost stderr entirely. Consume `&1` / `&2` into the op token
			// itself so parseRedirects can recognise the duplication.
			if i+2 < len(s) && s[i+1] == '&' && (s[i+2] == '1' || s[i+2] == '2') &&
				(op == ">" || op == ">>" || op == "1>" || op == "1>>" || op == "2>" || op == "2>>") {
				op += "&" + string(s[i+2])
				i += 2
			}
			toks = append(toks, op)
		default:
			inTok = true
			cur.WriteByte(c)
		}
	}
	flush()
	return toks, nil
}

// literalDollar marks a `$` that must survive expansion: it came from single
// quotes or from `\$`. Restored to a plain `$` after expansion.
const literalDollar = "\x00"

// varCtx carries the values `$?` and `$PWD` need. Environment lookups fall
// back to the process environment, so a nil ctx is still usable.
type varCtx struct {
	cwd  string
	exit int
}

// expandWords performs the shell's parameter expansion on already-tokenized
// words. [v0.3.6] Before this, samsh never expanded anything: `echo $HOME`
// printed the literal text `$HOME`, `cd $HOME` tried to enter a directory
// named `$HOME`, and an agent reading that concluded "the shell is emulated
// / broken" (the on-device "变量不展开，像是个假 shell" report). Expansion is
// what makes builtins (echo) and externals (`ls $DIR`) agree with a real shell.
func expandWords(words []string, vc *varCtx) []string {
	out := make([]string, len(words))
	for i, w := range words {
		out[i] = expandTilde(expandString(w, vc))
	}
	return out
}

// expandTilde rewrites a leading `~` or `~/…` to $HOME. [v0.3.7] Before this,
// `for d in ~/.samcommand; do [ -e "$d" ] …` silently tested a directory
// literally named "~" — the agent saw no output and concluded "this shell has
// no home directory / it is emulated" (the on-device "~ 不展开" report).
// `~user` is left untouched (we have no passwd lookup worth trusting).
func expandTilde(s string) string {
	if s != "~" && !strings.HasPrefix(s, "~/") {
		return s
	}
	home := os.Getenv("HOME")
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	if home == "" {
		return s
	}
	return home + s[1:]
}

// expandString expands $NAME, ${NAME}, $? and $PWD inside one word.
// Unknown names expand to the empty string, as in POSIX.
func expandString(s string, vc *varCtx) string {
	if !strings.ContainsAny(s, "$\x00") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == 0 { // literalDollar
			b.WriteByte('$')
			continue
		}
		if c != '$' {
			b.WriteByte(c)
			continue
		}
		val, next, ok := lookupVar(s, i, vc)
		if !ok {
			b.WriteByte('$')
			continue
		}
		b.WriteString(val)
		i = next - 1
	}
	return b.String()
}

// lookupVar reads the variable starting at s[i]=='$'. next is the index just
// past the reference.
func lookupVar(s string, i int, vc *varCtx) (string, int, bool) {
	j := i + 1
	if j >= len(s) {
		return "", i + 1, false
	}
	if s[j] == '{' {
		k := strings.IndexByte(s[j+1:], '}')
		if k < 0 {
			return "", i + 1, false
		}
		name := s[j+1 : j+1+k]
		// ${NAME:-default} / ${NAME-default}: empty/unset fallbacks.
		if p := strings.Index(name, ":-"); p >= 0 {
			base, def := name[:p], name[p+2:]
			if v, ok := varValue(base, vc); ok && v != "" {
				return v, j + k + 2, true
			}
			return def, j + k + 2, true
		}
		v, _ := varValue(name, vc)
		return v, j + k + 2, true
	}
	// $? and $$ are single-character specials.
	if s[j] == '?' || s[j] == '$' || s[j] == '#' || s[j] == '@' || s[j] == '*' {
		switch s[j] {
		case '?':
			if vc == nil {
				return "0", j + 1, true
			}
			return strconv.Itoa(vc.exit), j + 1, true
		case '$':
			return strconv.Itoa(os.Getpid()), j + 1, true
		case '#':
			return "0", j + 1, true
		}
		return "", j + 1, true
	}
	if s[j] >= '0' && s[j] <= '9' {
		// Positional parameters are not a thing here; keep the text as-is.
		return "", i + 1, false
	}
	k := j
	for k < len(s) && (s[k] == '_' || s[k] >= '0' && s[k] <= '9' ||
		s[k] >= 'a' && s[k] <= 'z' || s[k] >= 'A' && s[k] <= 'Z') {
		k++
	}
	if k == j {
		return "", i + 1, false
	}
	v, _ := varValue(s[j:k], vc)
	return v, k, true
}

// varValue resolves one variable name. PWD comes from the runner (a builtin
// `cd` never touches the process environment), everything else from the
// environment.
func varValue(name string, vc *varCtx) (string, bool) {
	switch name {
	case "PWD":
		if vc != nil && vc.cwd != "" {
			return vc.cwd, true
		}
	case "OLDPWD":
	}
	if v, ok := os.LookupEnv(name); ok {
		return v, true
	}
	return "", false
}

// splitPipelines splits on unquoted | into stage strings.
func splitPipelines(line string) ([]string, error) {
	toks, err := tokenize(line)
	if err != nil {
		return nil, err
	}
	var stages []string
	var cur []string
	for _, t := range toks {
		if t == "|" {
			if len(cur) == 0 {
				return nil, errors.New("syntax error: empty pipeline stage")
			}
			stages = append(stages, rejoin(cur))
			cur = nil
			continue
		}
		cur = append(cur, quoteToken(t))
	}
	if len(cur) > 0 {
		stages = append(stages, rejoin(cur))
	}
	if len(stages) == 0 {
		return nil, errors.New("empty command")
	}
	return stages, nil
}

func rejoin(toks []string) string { return strings.Join(toks, " ") }

// quoteToken re-quotes a token so it survives the second tokenize pass.
func quoteToken(t string) string {
	if t == ">" || t == ">>" || t == "2>" || t == "2>>" || t == "1>" || t == "1>>" {
		return t
	}
	if t == "" {
		return "''"
	}
	if !strings.ContainsAny(t, " \t\n\"'\\|>") {
		return t
	}
	return "'" + strings.ReplaceAll(t, "'", `'\''`) + "'"
}

func atoiSafe(s string) (int, error) { return strconv.Atoi(strings.TrimSpace(s)) }

// splitFlag parses "--name=value" or "--name value".
func splitFlag(args []string, name string) (string, []string) {
	out := make([]string, 0, len(args))
	val, found := "", false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--"+name {
			if i+1 < len(args) {
				val, found = args[i+1], true
				i++
			}
			continue
		}
		if strings.HasPrefix(a, "--"+name+"=") {
			val, found = strings.TrimPrefix(a, "--"+name+"="), true
			continue
		}
		out = append(out, a)
	}
	if !found {
		return "", out
	}
	return val, out
}

func hasFlag(args []string, name string) (bool, []string) {
	out := make([]string, 0, len(args))
	found := false
	for _, a := range args {
		if a == "--"+name || a == "-"+name {
			found = true
			continue
		}
		out = append(out, a)
	}
	return found, out
}

func isWordByte(b byte) bool {
	return b == '_' || unicode.IsLetter(rune(b)) || unicode.IsDigit(rune(b))
}

func itoa(i int) string { return strconv.Itoa(i) }

func errf(format string, a ...any) error { return fmt.Errorf(format, a...) }

// listItem is one command list entry: the command line plus the operator that
// precedes it ("", "&&", "||", ";").
type listItem struct {
	Op  string
	Cmd string
}

// splitList splits a command line on top-level `&&`, `||` and `;` while
// respecting quotes, so an embedder can run `a && b` without paying a shell
// spawn. Pipes stay inside each item — splitPipelines handles those.
func splitList(line string) ([]listItem, error) {
	var items []listItem
	op := ""
	var cur strings.Builder
	inSingle, inDouble := false, false
	flush := func(next string) error {
		cmd := strings.TrimSpace(cur.String())
		if cmd == "" {
			return errors.New("syntax error: empty command in list")
		}
		items = append(items, listItem{Op: op, Cmd: cmd})
		cur.Reset()
		op = next
		return nil
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case inSingle:
			cur.WriteByte(c)
			if c == '\'' {
				inSingle = false
			}
		case inDouble:
			cur.WriteByte(c)
			if c == '\\' && i+1 < len(line) {
				i++
				cur.WriteByte(line[i])
				continue
			}
			if c == '"' {
				inDouble = false
			}
		case c == '\'':
			inSingle = true
			cur.WriteByte(c)
		case c == '"':
			inDouble = true
			cur.WriteByte(c)
		case c == '&' && i+1 < len(line) && line[i+1] == '&':
			i++
			if err := flush("&&"); err != nil {
				return nil, err
			}
		case c == '|' && i+1 < len(line) && line[i+1] == '|':
			i++
			if err := flush("||"); err != nil {
				return nil, err
			}
		case c == ';':
			if err := flush(";"); err != nil {
				return nil, err
			}
		default:
			cur.WriteByte(c)
		}
	}
	if inSingle || inDouble {
		return nil, errors.New("syntax error: unterminated quote")
	}
	cmd := strings.TrimSpace(cur.String())
	if cmd != "" {
		items = append(items, listItem{Op: op, Cmd: cmd})
	}
	return items, nil
}
