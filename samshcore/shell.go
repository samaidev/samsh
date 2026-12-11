package samshcore

import (
	"errors"
	"fmt"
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
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
		case '"':
			inTok = true
			i++
			closed := false
			for ; i < len(s); i++ {
				if s[i] == '\\' && i+1 < len(s) {
					switch s[i+1] {
					case '"', '\\', '$', '`':
						cur.WriteByte(s[i+1])
						i++
						continue
					case 'n':
						cur.WriteByte('\n')
						i++
						continue
					case 't':
						cur.WriteByte('\t')
						i++
						continue
					}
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
				cur.WriteByte(s[i+1])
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
			toks = append(toks, op)
		default:
			inTok = true
			cur.WriteByte(c)
		}
	}
	flush()
	return toks, nil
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
