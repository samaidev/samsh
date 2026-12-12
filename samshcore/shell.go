package samshcore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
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
	hadQuote := false
	flush := func() {
		if inTok {
			tok := cur.String()
			if hadQuote && !strings.HasPrefix(tok, quotedMark) {
				// [v0.3.8 glob-quote] 记下"这个词来自引号"，路径展开阶段就不
				// 许再把它当通配符（`find . -name "*.go"` 必须原样交给 find，
				// 否则通配展开后 find 收到一串文件名，直接报错）。
				tok = quotedMark + tok
			}
			toks = append(toks, tok)
			cur.Reset()
			inTok = false
			hadQuote = false
		}
	}

	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case ' ', '\t', '\r', '\n':
			flush()
		case '\'':
			inTok = true
			hadQuote = true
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
			hadQuote = true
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
			hadQuote = true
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
	// vars holds shell variables assigned during this Runner's lifetime
	// (`x=5`, `export FOO=bar`). [v0.3.8] Before this every assignment was
	// silently a no-op that also swallowed the rest of the line: `x=5; echo $x`
	// printed an empty line, so agents writing `DIR=/tmp; cd $DIR` broke.
	vars map[string]string
	// runner lets `$( … )` run a sub-command in this same shell state
	// (cwd, variables, $?).
	runner *Runner
}

// expandWords performs the shell's parameter expansion on already-tokenized
// words. [v0.3.6] Before this, samsh never expanded anything: `echo $HOME`
// printed the literal text `$HOME`, `cd $HOME` tried to enter a directory
// named `$HOME`, and an agent reading that concluded "the shell is emulated
// / broken" (the on-device "变量不展开，像是个假 shell" report). Expansion is
// what makes builtins (echo) and externals (`ls $DIR`) agree with a real shell.
func expandWords(words []string, vc *varCtx) []string {
	return expandWordsQ(words, nil, vc)
}

// splitQuoted removes the "this token was quoted" sentinel and reports it per
// token, so glob expansion can skip exactly those words.
func splitQuoted(words []string) ([]string, []bool) {
	out := make([]string, len(words))
	q := make([]bool, len(words))
	for i, w := range words {
		if strings.HasPrefix(w, quotedMark) {
			q[i] = true
			w = strings.TrimPrefix(w, quotedMark)
		}
		out[i] = w
	}
	return out, q
}

// expandWordsQ is expandWords with per-word quote knowledge.
func expandWordsQ(words []string, quoted []bool, vc *varCtx) []string {
	out := make([]string, 0, len(words))
	for i, w := range words {
		isQ := i < len(quoted) && quoted[i]
		w = expandTilde(expandString(w, vc))
		if isQ {
			out = append(out, w)
			continue
		}
		out = append(out, expandGlob(w, vc)...)
	}
	return out
}

// expandTilde rewrites a leading `~` or `~/…` to $HOME. [v0.3.7] Before this,
// `for d in ~/.samcommand; do [ -e "$d" ] …` silently tested a directory
// literally named "~" — the agent saw no output and concluded "this shell has
// no home directory / it is emulated" (the on-device "~ 不展开" report).
// `~user` is left untouched (we have no passwd lookup worth trusting).
func expandTilde(s string) string {
	// Windows 上 `~\AppData` 也是路径分隔符写法，两种都要认。
	if s != "~" && !strings.HasPrefix(s, "~/") && !strings.HasPrefix(s, "~\\") {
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
	s = expandSubstitutions(s, vc)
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
		// ${#NAME}: string length.
		if strings.HasPrefix(name, "#") {
			v, _ := varValue(name[1:], vc)
			return strconv.Itoa(len([]rune(v))), j + k + 2, true
		}
		// ${NAME##pat} / ${NAME#pat} / ${NAME%%pat} / ${NAME%pat}: strip
		// prefix/suffix. Only the `*/`-style patterns agents actually write
		// (basename/dirname idiom) are supported.
		for _, op := range []string{"##", "%%", "#", "%"} {
			if p := strings.Index(name, op); p > 0 && p+len(op) < len(name) {
				base, pat := name[:p], name[p+len(op):]
				v, _ := varValue(base, vc)
				return stripPattern(v, pat, op), j + k + 2, true
			}
		}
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
		// No positional parameters exist; an unset one expands to "" like a
		// real shell. Leaving "$2" literal made `awk "{print $2}"` pass the
		// text through to awk instead of an empty field.
		return "", j + 1, true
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
	if vc != nil && vc.vars != nil {
		if v, ok := vc.vars[name]; ok {
			return v, true
		}
	}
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
	// [v0.3.8] fd-copy operators must stay operators. They contain `>`, so the
	// generic branch below single-quoted them, and re-tokenizing that quote-marked
	// word made `2>&1` a literal argument (`echo hi 2>&1` printed "hi 2>&1",
	// `ls x 2>&1` tried to stat a file named 2>&1).
	if _, _, ok := splitFDcopy(t); ok {
		return t
	}
	if t == "" {
		return "''"
	}
	if !strings.ContainsAny(t, " \t\n\"'\\|>") {
		return t
	}
	// [v0.3.8 requote] Prefer double quotes: single quotes turn `$` into a
	// literal, so a token that had a variable in it (`echo "x $HOME"`) came
	// back from the pipeline split as the literal text `x $HOME`.
	if !strings.ContainsAny(t, "\"`\\") {
		return `"` + t + `"`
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

// stripPattern implements ${VAR#pat}/${VAR##pat}/${VAR%pat}/${VAR%%pat} for
// the `*`/`*/` patterns that appear in real agent scripts (`${P##*/}`).
func stripPattern(v, pat string, op string) string {
	// [v0.3.8] filepath.Match refuses to let `*` cross `/`, so `${HOME##*/}`
	// (the classic "basename via parameter expansion") never matched and the
	// literal path came back. Shell patterns let `*` span the whole string.
	match := func(pat, v string) bool { return shellGlobMatch(pat, v) }
	// longest/shortest prefix strip
	if op == "#" || op == "##" {
		runes := []rune(v)
		best := -1
		for i := 0; i <= len(runes); i++ {
			if match(pat, string(runes[:i])) {
				best = i
				if op == "#" {
					break
				}
			}
		}
		if best >= 0 {
			return string(runes[best:])
		}
		return v
	}
	runes := []rune(v)
	best := -1
	for i := len(runes); i >= 0; i-- {
		if match(pat, string(runes[i:])) {
			best = i
			if op == "%" {
				break
			}
		}
	}
	if best >= 0 {
		return string(runes[:best])
	}
	return v
}

// quotedMark prefixes a token whose characters came from quotes; such a word
// must never be glob-expanded (`find . -name "*.go"` has to reach find intact).
const quotedMark = "\x01"

// hasGlobMeta reports whether a word contains unquoted glob metacharacters.
func hasGlobMeta(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

// expandGlob turns `*.txt` into the sorted matches in the runner's cwd.
// [v0.3.8] There was no pathname expansion at all: `ls *.log` reached the
// builtin as the literal word "*.log" and failed with exit 1, `echo *.txt`
// printed "*.txt" — an agent reading that concluded the directory was empty.
// A pattern with no match is kept literally, exactly like POSIX.
func expandGlob(word string, vc *varCtx) []string {
	if !hasGlobMeta(word) {
		return []string{word}
	}
	dir, base := filepath.Split(word)
	root := dir
	if root == "" {
		root = "."
	}
	if vc != nil && vc.cwd != "" && !filepath.IsAbs(root) {
		root = filepath.Join(vc.cwd, root)
	}
	if _, err := os.Stat(root); err != nil {
		return []string{word}
	}
	ents, err := os.ReadDir(root)
	if err != nil {
		return []string{word}
	}
	var hits []string
	for _, e := range ents {
		name := e.Name()
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(base, ".") {
			continue
		}
		if ok, _ := filepath.Match(base, name); ok {
			hits = append(hits, dir+name)
		}
	}
	if len(hits) == 0 {
		return []string{word}
	}
	sort.Strings(hits)
	return hits
}

// isAssignment reports whether tok is a bare `NAME=value` shell assignment.
func isAssignment(tok string) (string, string, bool) {
	if tok == "" || tok[0] == '=' {
		return "", "", false
	}
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return "", "", false
	}
	name := tok[:eq]
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return "", "", false
	}
	return name, tok[eq+1:], true
}

// shellGlobMatch matches `s` against a shell pattern where `*` also crosses `/`.
func shellGlobMatch(pat, s string) bool {
	var b strings.Builder
	b.WriteString("^")
	for _, c := range pat {
		switch c {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		case '.':
			b.WriteString("\\.")
		case '+', '(', ')', '|', '^', '$', '{', '}', '[', ']', '\\':
			b.WriteString("\\" + string(c))
		default:
			b.WriteRune(c)
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return false
	}
	return re.MatchString(s)
}

// expandSubstitutions handles `$( … )` and `$(( … ))` before variable
// expansion. [v0.3.9] These used to be handed to the system shell; on Windows
// that meant cmd.exe printing its banner instead of the value, so an agent's
// `echo "$(git rev-parse HEAD)"` returned a banner.
func expandSubstitutions(s string, vc *varCtx) string {
	if !strings.Contains(s, "$(") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 >= len(s) || s[i+1] != '(' {
			b.WriteByte(s[i])
			continue
		}
		// 算术：`$(( … ))`
		if i+2 < len(s) && s[i+2] == '(' {
			end := matchParen(s, i+1)
			if end < 0 {
				b.WriteString(s[i:])
				break
			}
			inner := s[i+3 : end-1]
			if v, err := expandArith(exprExpandVars(inner, vc), vc); err == nil {
				b.WriteString(v)
			}
			i = end
			continue
		}
		end := matchParen(s, i+1)
		if end < 0 {
			b.WriteString(s[i:])
			break
		}
		inner := s[i+2 : end]
		if vc != nil && vc.runner != nil {
			res := vc.runner.Run(context.Background(), inner)
			b.WriteString(strings.TrimRight(res.Stdout, "\n"))
		}
		i = end
	}
	return b.String()
}

// exprExpandVars expands plain `$NAME` inside an arithmetic expression so
// `$((n*2))` works (POSIX allows bare names too, handled by expandArith).
func exprExpandVars(s string, vc *varCtx) string {
	return expandString(s, vc)
}

// matchParen returns the index of the `)` matching the `(` at open.
func matchParen(s string, open int) int {
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}
