package samshcore

// sed.go —— 跨平台 sed 子集。
//
// 真机问题：macOS 是 BSD sed，`sed -i 's/a/b/' f` 直接报
// "sed: 1: "f": invalid command code f"（BSD 的 -i 必须带备份后缀参数）；
// Windows 上根本没有 sed。agent 改配置文件的第一反应就是 sed -i，所以这一条
// 在三平台上必须行为一致 —— 这里按 GNU 语义实现常用子集，超出子集的脚本
// （a/i/c/y、地址范围、`w` 等）继续交系统 sed，Windows 上给出明确报错。

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

type sedCmd struct {
	addrLine  int // >0：只匹配该行
	addrLast  bool
	addrRe    *regexp.Regexp
	rangeEnd  *sedAddr
	rangeOpen bool // 运行期状态：区间已打开
	kind      byte // 's' 'p' 'd' 'q' '='
	re        *regexp.Regexp
	repl      string
	global    bool
	nth       int // s///N
	printFlag bool
}

type sedAddr struct {
	line int
	last bool
	re   *regexp.Regexp
}

type sedProgram struct {
	quiet    bool
	extended bool // -E/-r；默认按 BRE 解析（与 GNU/BSD sed 一致）
	cmds     []sedCmd
}

// sedSupported tries to parse the invocation; failure means "hand it to the
// system sed" (or report an explicit error on hosts without one).
func sedSupported(args []string) bool {
	_, _, _, _, err := sedParse(args)
	return err == nil
}

func sedParse(args []string) (prog *sedProgram, scripts []string, files []string, inPlace bool, err error) {
	prog = &sedProgram{}
	suffix := ""
	var exprs []string
	i := 0
	for ; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-n" || a == "--quiet" || a == "--silent":
			prog.quiet = true
		case a == "-E" || a == "-r" || a == "--regexp-extended":
			prog.extended = true
		case a == "-e" || a == "--expression":
			if i+1 >= len(args) {
				return nil, nil, nil, false, fmt.Errorf("option requires an argument -- e")
			}
			exprs = append(exprs, args[i+1])
			i++
		case strings.HasPrefix(a, "-e") && len(a) > 2:
			exprs = append(exprs, a[2:])
		case a == "-i" || a == "--in-place":
			inPlace = true
			// GNU 的 `-i` 不带后缀；BSD 要求 `-i ''`。两种写法都吃掉。
			if i+1 < len(args) && args[i+1] == "" {
				i++
			}
		case strings.HasPrefix(a, "-i"):
			inPlace = true
			suffix = a[2:]
		case strings.HasPrefix(a, "--in-place="):
			inPlace = true
			suffix = strings.TrimPrefix(a, "--in-place=")
		case a == "-s" || a == "-u" || a == "--unbuffered":
			// 无操作
		case strings.HasPrefix(a, "-") && a != "-":
			return nil, nil, nil, false, fmt.Errorf("unsupported option %s", a)
		default:
			// 第一个非选项：没有 -e 时是脚本，否则是文件
			if len(exprs) == 0 {
				exprs = append(exprs, a)
			} else {
				files = append(files, a)
			}
		}
	}
	if len(exprs) == 0 {
		return nil, nil, nil, false, fmt.Errorf("no script specified")
	}
	for _, e := range exprs {
		if perr := prog.compile(e); perr != nil {
			return nil, nil, nil, false, perr
		}
	}
	_ = suffix
	return prog, exprs, files, inPlace, nil
}

func (p *sedProgram) compile(script string) error {
	for _, raw := range splitSedScript(script) {
		c := strings.TrimSpace(raw)
		if c == "" {
			continue
		}
		if err := p.compileOne(c); err != nil {
			return err
		}
	}
	return nil
}

// splitSedScript splits on `;` and newlines outside of s<d>…<d>…<d> groups.
func splitSedScript(s string) []string {
	var out []string
	var cur strings.Builder
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == 's' && (cur.Len() == 0 || isSedAddrEnd(cur.String())) && i+1 < len(runes) && !isAlnum(runes[i+1]) {
			// 拷贝整个 s 命令（三段定界）
			d := runes[i+1]
			cur.WriteRune(r)
			cur.WriteRune(d)
			i += 2
			for seg := 0; seg < 2 && i < len(runes); {
				if runes[i] == '\\' && i+1 < len(runes) {
					cur.WriteRune(runes[i])
					cur.WriteRune(runes[i+1])
					i += 2
					continue
				}
				if runes[i] == d {
					seg++
					if seg == 1 {
						cur.WriteRune(runes[i])
						i++
						continue
					}
					// 结束时还要带走 flags
					cur.WriteRune(runes[i])
					i++
					for i < len(runes) && (isAlnum(runes[i]) || runes[i] == 'g' || runes[i] == 'p') {
						cur.WriteRune(runes[i])
						i++
					}
					seg++
					i--
					break
				}
				cur.WriteRune(runes[i])
				i++
			}
			continue
		}
		if r == ';' || r == '\n' {
			out = append(out, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteRune(r)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func isSedAddrEnd(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return true
	}
	// 允许 "3"、"$"、"/re/"，或这些东西后的空白（已在 TrimSpace 中处理）
	if s == "$" || isNumericArg(s) {
		return true
	}
	return strings.HasPrefix(s, "/") && strings.HasSuffix(s, "/") && len(s) >= 2
}

func isAlnum(r rune) bool {
	return r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_'
}

func (p *sedProgram) compileOne(c string) error {
	var cmd sedCmd
	// 地址
	if strings.HasPrefix(c, "/") {
		// /re/ 地址（转义感知）
		end := -1
		runes := []rune(c)
		for i := 1; i < len(runes); i++ {
			if runes[i] == '\\' {
				i++
				continue
			}
			if runes[i] == '/' {
				end = i
				break
			}
		}
		if end < 0 {
			return fmt.Errorf("unterminated address regex")
		}
		re, err := regexp.Compile(p.regex(string(runes[1:end])))
		if err != nil {
			return err
		}
		cmd.addrRe = re
		c = strings.TrimSpace(string(runes[end+1:]))
	} else if c == "$" || (len(c) > 0 && c[0] >= '0' && c[0] <= '9') {
		j := 0
		for j < len(c) && c[j] >= '0' && c[j] <= '9' {
			j++
		}
		if j > 0 {
			n := 0
			fmt.Sscanf(c[:j], "%d", &n)
			cmd.addrLine = n
			c = strings.TrimSpace(c[j:])
		} else {
			cmd.addrLast = true
			c = strings.TrimSpace(c[1:])
		}
	}
	// `A,B cmd`：区间地址（`1,2p`、`/start/,/end/d` 这类 agent 常用写法）
	if strings.HasPrefix(c, ",") {
		rest := c[1:]
		addr, tail, err := parseSedAddr(rest, p.extended)
		if err != nil {
			return err
		}
		cmd.rangeEnd = addr
		c = strings.TrimSpace(tail)
	}
	if c == "" {
		return fmt.Errorf("missing command")
	}
	cmd.kind = c[0]
	switch cmd.kind {
	case 'p', 'd', 'q', '=':
		if strings.TrimSpace(c[1:]) != "" && cmd.kind != 'q' {
			return fmt.Errorf("unsupported command tail %q", c)
		}
		p.cmds = append(p.cmds, cmd)
		return nil
	case 's':
		if len(c) < 2 {
			return fmt.Errorf("unterminated `s' command")
		}
		d := c[1]
		parts, flags, err := splitSedSubst(c[2:], d)
		if err != nil {
			return err
		}
		re, err := regexp.Compile(p.regex(parts[0]))
		if err != nil {
			return err
		}
		cmd.re = re
		cmd.repl = parts[1]
		for _, f := range flags {
			switch f {
			case 'g':
				cmd.global = true
			case 'p':
				cmd.printFlag = true
			case 'i', 'I':
				// 大小写不敏感：Go 用 (?i) 前缀表达
				cmd.re = regexp.MustCompile("(?i)" + p.regex(parts[0]))
			default:
				if f >= '0' && f <= '9' {
					cmd.nth = cmd.nth*10 + int(f-'0')
				}
			}
		}
		p.cmds = append(p.cmds, cmd)
		return nil
	default:
		return fmt.Errorf("unsupported command %q", string(cmd.kind))
	}
}

// regex converts a BRE (default) into the ERE dialect Go understands. Without
// this `s/\([a-z]*\) \([0-9]\)/\2-\1/` silently matched nothing — the single
// most common sed idiom an agent writes when it wants a backreference.
func (p *sedProgram) regex(pat string) string {
	if p.extended {
		return pat
	}
	var b strings.Builder
	runes := []rune(pat)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == '\\' && i+1 < len(runes) {
			n := runes[i+1]
			switch n {
			case '(', ')', '{', '}', '+', '?', '|':
				b.WriteRune(n) // BRE 里这些是元字符，ERE 里同义
			case '1', '2', '3', '4', '5', '6', '7', '8', '9':
				b.WriteString("\\" + string(n)) // 反向引用在 Go 里不支持，交给上层处理
			default:
				b.WriteRune('\\')
				b.WriteRune(n)
			}
			i++
			continue
		}
		switch r {
		case '(', ')', '{', '}', '+', '?', '|':
			b.WriteRune('\\')
			b.WriteRune(r) // BRE 里裸的这些是字面量
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// parseSedAddr parses one address (line number, $, or /re/) from the front.
func parseSedAddr(s string, extended bool) (*sedAddr, string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, "", fmt.Errorf("missing address")
	}
	if s[0] == '$' {
		return &sedAddr{last: true}, s[1:], nil
	}
	if s[0] >= '0' && s[0] <= '9' {
		j := 0
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		n, _ := strconv.Atoi(s[:j])
		return &sedAddr{line: n}, s[j:], nil
	}
	if s[0] == '/' {
		runes := []rune(s)
		for i := 1; i < len(runes); i++ {
			if runes[i] == '\\' {
				i++
				continue
			}
			if runes[i] == '/' {
				prog := &sedProgram{extended: extended}
				re, err := regexp.Compile(prog.regex(string(runes[1:i])))
				if err != nil {
					return nil, "", err
				}
				return &sedAddr{re: re}, string(runes[i+1:]), nil
			}
		}
		return nil, "", fmt.Errorf("unterminated address regex")
	}
	return nil, "", fmt.Errorf("bad address %q", s)
}

func splitSedSubst(s string, d byte) ([2]string, string, error) {
	var parts [2]string
	var cur strings.Builder
	idx := 0
	compiled := ""
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == '\\' && i+1 < len(runes) {
			// 保留转义（\1 反向引用、\n 换行都要交给替换阶段处理）
			cur.WriteRune(r)
			i++
			cur.WriteRune(runes[i])
			continue
		}
		if byte(r) == d && idx < 2 {
			parts[idx] = cur.String()
			cur.Reset()
			idx++
			if idx == 2 {
				compiled = string(runes[i+1:])
				break
			}
			continue
		}
		cur.WriteRune(r)
	}
	if idx < 2 {
		return parts, "", fmt.Errorf("unterminated `s' command")
	}
	return parts, compiled, nil
}

// biSed runs the parsed program. Substitution honours \1..\9, \n, \t and &.
func biSed(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	prog, _, files, inPlace, err := sedParse(args)
	if err != nil {
		return Result{ExitCode: 2, Stderr: "sed: " + err.Error() + "\n", Err: err.Error()}
	}
	run := func(data []byte, w *bytes.Buffer) int {
		lines := splitLinesKeep(data)
		for i := range prog.cmds {
			prog.cmds[i].rangeOpen = false
		}
		var after []string // 供 `d` 使用的删除标记
		for i, line := range lines {
			ln := i + 1
			deleted := false
			quit := false
			for ci := range prog.cmds {
				c := prog.cmds[ci]
				if !prog.cmds[ci].matchesRange(ln, len(lines), line) {
					continue
				}
				switch c.kind {
				case 's':
					line, _ = sedSubstitute(c, line)
					if c.printFlag {
						after = append(after, line)
					}
				case 'p':
					after = append(after, line)
				case 'd':
					deleted = true
				case 'q':
					quit = true
				case '=':
					after = append(after, fmt.Sprint(ln))
				}
				if deleted || quit {
					break
				}
			}
			if !deleted && !prog.quiet {
				w.WriteString(line)
				w.WriteString("\n")
			}
			for _, a := range after {
				w.WriteString(a)
				w.WriteString("\n")
			}
			after = nil
			if quit {
				break
			}
		}
		return 0
	}

	if inPlace {
		code := 0
		for _, f := range files {
			data, err := r.ReadFile(f)
			if err != nil {
				fmt.Fprintf(out, "sed: %s: No such file or directory\n", f)
				code = 2
				continue
			}
			var buf bytes.Buffer
			run(data, &buf)
			path := r.resolve(f)
			if werr := os.WriteFile(path, buf.Bytes(), 0o644); werr != nil {
				fmt.Fprintf(out, "sed: %s: %v\n", f, werr)
				code = 4
			}
		}
		return Result{ExitCode: code}
	}
	if len(files) == 0 {
		var buf bytes.Buffer
		run(readAll(stdin), &buf)
		out.Write(buf.Bytes())
		return Result{}
	}
	code := 0
	for _, f := range files {
		data, err := r.ReadFile(f)
		if err != nil {
			fmt.Fprintf(out, "sed: %s: No such file or directory\n", f)
			code = 2
			continue
		}
		run(data, out)
	}
	return Result{ExitCode: code}
}

func readAll(b *bytes.Buffer) []byte {
	if b == nil {
		return nil
	}
	return b.Bytes()
}

func splitLinesKeep(data []byte) []string {
	s := strings.TrimSuffix(string(data), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// matchesRange evaluates the address (single or `A,B` range) for this line and
// keeps the open/closed state on the command itself.
func (c *sedCmd) matchesRange(ln, total int, line string) bool {
	if c.rangeEnd == nil {
		return c.matches(ln, total, line)
	}
	startHit := c.matches(ln, total, line)
	endHit := c.rangeEnd.hit(ln, total, line)
	if c.rangeOpen {
		if endHit {
			c.rangeOpen = false
		}
		return true
	}
	if startHit {
		c.rangeOpen = !endHit
		return true
	}
	return false
}

func (a *sedAddr) hit(ln, total int, line string) bool {
	if a == nil {
		return false
	}
	if a.line > 0 {
		return ln == a.line
	}
	if a.last {
		return ln == total
	}
	if a.re != nil {
		return a.re.MatchString(line)
	}
	return false
}

func (c sedCmd) matches(ln, total int, line string) bool {
	if c.addrLine > 0 && ln != c.addrLine {
		return false
	}
	if c.addrLast && ln != total {
		return false
	}
	if c.addrRe != nil && !c.addrRe.MatchString(line) {
		return false
	}
	return true
}

func sedSubstitute(c sedCmd, line string) (string, bool) {
	repl := c.repl
	// \n / \t 在替换里是真换行/制表符；\1..\9 交给 regexp 的 $1 语法
	repl = strings.ReplaceAll(repl, `\n`, "\n")
	repl = strings.ReplaceAll(repl, `\t`, "\t")
	r := regexp.MustCompile(`\\([0-9])`)
	repl = r.ReplaceAllString(repl, "$$$1")
	repl = strings.ReplaceAll(repl, `\&`, "\x00AMP\x00")
	repl = strings.ReplaceAll(repl, "&", "${0}")
	repl = strings.ReplaceAll(repl, "\x00AMP\x00", "&")
	if c.global {
		return c.re.ReplaceAllString(line, repl), true
	}
	if c.nth > 1 {
		// s///N：替换第 N 个匹配
		locs := c.re.FindAllStringIndex(line, c.nth)
		if len(locs) < c.nth {
			return line, false
		}
		loc := locs[c.nth-1]
		sub := c.re.FindStringSubmatch(line[loc[0]:loc[1]])
		piece := c.re.ReplaceAllString(line[loc[0]:loc[1]], repl)
		_ = sub
		return line[:loc[0]] + piece + line[loc[1]:], true
	}
	loc := c.re.FindStringIndex(line)
	if loc == nil {
		return line, false
	}
	return line[:loc[0]] + c.re.ReplaceAllString(line[loc[0]:loc[1]], repl) + line[loc[1]:], true
}
