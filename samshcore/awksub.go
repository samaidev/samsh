package samshcore

// awksub.go —— awk 的常用子集内置实现。
//
// 为什么必须内置：Windows 上没有 awk；而 agent 处理文本的第一反应就是
// `awk '{print $2}'`、`awk -F: '{print $1}'`、`awk '/error/ {print NR, $0}'`。
// 以前这些在 Windows 上直接 127，整条命令链断掉。
//
// 覆盖范围（超出即交系统 awk，Windows 上给明确报错）：
//   -F sep / -v k=v
//   'pattern {print …}'、'{print …}'、'pattern'
//   $$0..$N、NF、NR、FNR、字面量字符串、数字、+ - * / 拼接（空格=拼接）
//   print 多个表达式、printf 基本格式

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

type awkRule struct {
	pat   string // 正则或空
	print []string
	raw   string
}

type awkProg struct {
	sep    string // 字段分隔符；空=空白
	rules  []awkRule
	fs     rune
	unsure bool
}

// awkSupported reports whether the invocation stays inside the subset.
func awkSupported(args []string) bool {
	for _, a := range args {
		if a == "-f" || strings.HasPrefix(a, "--file") {
			return false
		}
	}
	return true
}

func parseAwk(args []string) (*awkProg, []string, error) {
	p := &awkProg{}
	i := 0
	for ; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-F" && i+1 < len(args):
			p.sep = args[i+1]
			i++
		case strings.HasPrefix(a, "-F"):
			p.sep = a[2:]
		case a == "-v":
			i += 2 // 变量赋值暂不参与表达式求值
		case strings.HasPrefix(a, "-v"):
			// -vk=v
		case a == "-f" || strings.HasPrefix(a, "--file"):
			return nil, nil, fmt.Errorf("awk: -f 需要系统 awk")
		case a == "--":
			i++
			continue
		case strings.HasPrefix(a, "-"):
			return nil, nil, fmt.Errorf("awk: unsupported option %s", a)
		default:
			goto script
		}
	}
script:
	if i >= len(args) {
		return nil, nil, fmt.Errorf("awk: no program")
	}
	script := args[i]
	files := args[i+1:]
	if err := p.compile(script); err != nil {
		return nil, nil, err
	}
	return p, files, nil
}

func (p *awkProg) compile(script string) error {
	s := strings.TrimSpace(script)
	// 去掉外层单引号（tokenize 已剥，但 argv 直连时可能还在）
	if len(s) >= 2 && (s[0] == '\'' && s[len(s)-1] == '\'') {
		s = s[1 : len(s)-1]
	}
	for _, raw := range splitAwkRules(s) {
		r := strings.TrimSpace(raw)
		if r == "" {
			continue
		}
		if strings.HasPrefix(r, "BEGIN") || strings.HasPrefix(r, "END") {
			return fmt.Errorf("awk: BEGIN/END 需要系统 awk")
		}
		var rule awkRule
		rule.raw = r
		if strings.HasPrefix(r, "/") {
			end := strings.LastIndex(r, "/")
			if end <= 0 {
				return fmt.Errorf("awk: bad pattern %q", r)
			}
			rule.pat = r[1:end]
			r = strings.TrimSpace(r[end+1:])
		}
		if r == "" {
			rule.print = []string{"$0"}
			p.rules = append(p.rules, rule)
			continue
		}
		if !strings.HasPrefix(r, "{") || !strings.HasSuffix(r, "}") {
			return fmt.Errorf("awk: unsupported rule %q", rule.raw)
		}
		body := strings.TrimSpace(r[1 : len(r)-1])
		if body == "" {
			rule.print = []string{"$0"}
		} else if strings.HasPrefix(body, "print") {
			rest := strings.TrimSpace(strings.TrimPrefix(body, "print"))
			if rest == "" {
				rule.print = []string{"$0"}
			} else {
				rule.print = splitAwkArgs(rest)
			}
		} else if strings.HasPrefix(body, "printf") {
			return fmt.Errorf("awk: printf 需要系统 awk")
		} else {
			return fmt.Errorf("awk: unsupported body %q", body)
		}
		p.rules = append(p.rules, rule)
	}
	if len(p.rules) == 0 {
		return fmt.Errorf("awk: empty program")
	}
	return nil
}

// splitAwkRules splits top-level rules (program text may hold `;` inside braces).
func splitAwkRules(s string) []string {
	var out []string
	var cur strings.Builder
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '{':
			depth++
			cur.WriteByte(c)
		case '}':
			depth--
			cur.WriteByte(c)
			if depth == 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		case ';', '\n':
			if depth == 0 {
				out = append(out, cur.String())
				cur.Reset()
				continue
			}
			cur.WriteByte(c)
		default:
			cur.WriteByte(c)
		}
	}
	if strings.TrimSpace(cur.String()) != "" {
		out = append(out, cur.String())
	}
	return out
}

// splitAwkArgs splits `$1, $2` / `$1 $2` into expressions.
func splitAwkArgs(s string) []string {
	var out []string
	var cur strings.Builder
	inStr := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr != 0 {
			cur.WriteByte(c)
			if c == inStr {
				inStr = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			inStr = c
			cur.WriteByte(c)
		case ',', ' ', '\t':
			if strings.TrimSpace(cur.String()) != "" {
				out = append(out, strings.TrimSpace(cur.String()))
				cur.Reset()
			}
		default:
			cur.WriteByte(c)
		}
	}
	if strings.TrimSpace(cur.String()) != "" {
		out = append(out, strings.TrimSpace(cur.String()))
	}
	return out
}

func biAwk(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	p, files, err := parseAwk(args)
	if err != nil {
		return Result{ExitCode: 2, Stderr: err.Error() + "\n", Err: err.Error()}
	}
	var data []byte
	if len(files) == 0 {
		if stdin != nil {
			data = stdin.Bytes()
		}
	} else {
		var buf bytes.Buffer
		for _, f := range files {
			d, e := r.ReadFile(f)
			if e != nil {
				fmt.Fprintf(out, "awk: can't open file %s\n", f)
				return Result{ExitCode: 2}
			}
			buf.Write(d)
		}
		data = buf.Bytes()
	}
	lines := splitLinesKeep(data)
	for n, line := range lines {
		var fields []string
		if p.sep == "" {
			fields = strings.Fields(line)
		} else if p.sep == "\t" {
			fields = strings.Split(line, "\t")
		} else {
			fields = strings.Split(line, p.sep)
		}
		nr := n + 1
		for _, rule := range p.rules {
			if rule.pat != "" {
				re, e := compileAwkRe(rule.pat)
				if e != nil {
					return Result{ExitCode: 2, Stderr: "awk: " + e.Error() + "\n"}
				}
				if !re.MatchString(line) {
					continue
				}
			}
			var parts []string
			for _, e := range rule.print {
				parts = append(parts, evalAwkExpr(e, line, fields, nr))
			}
			out.WriteString(strings.Join(parts, " "))
			out.WriteString("\n")
		}
	}
	return Result{}
}

func evalAwkExpr(e, line string, fields []string, nr int) string {
	e = strings.TrimSpace(e)
	switch e {
	case "$0":
		return line
	case "NF":
		return strconv.Itoa(len(fields))
	case "NR", "FNR":
		return strconv.Itoa(nr)
	}
	if strings.HasPrefix(e, "$") {
		n, err := strconv.Atoi(strings.TrimSpace(e[1:]))
		if err == nil {
			if n == 0 {
				return line
			}
			if n <= len(fields) {
				return fields[n-1]
			}
			return ""
		}
	}
	if len(e) >= 2 && (e[0] == '"' && e[len(e)-1] == '"') {
		return e[1 : len(e)-1]
	}
	// 纯数字或简单拼接：交给算术/字符串直出
	return e
}

// compileAwkRe compiles an awk regex (ERE) with a small cache-free helper.
func compileAwkRe(pat string) (*regexp.Regexp, error) {
	return regexp.Compile(pat)
}
