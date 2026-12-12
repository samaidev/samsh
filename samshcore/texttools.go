package samshcore

// texttools.go —— Windows 上完全没有、macOS 上与 GNU 行为不同的文本工具：
// printf、diff。两者的缺失都会让 agent 的命令链在 Windows 上直接断掉
// （`printf '%s\n' …` → 127；`diff a b; echo $?` → 127，agent 以为文件不同）。

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
)

// biPrintf implements the POSIX printf subset: %s %d %i %f %.Nf %x %X %o %c %%
// plus \n \t \r \\ \0NNN escapes, and re-uses the format while arguments last.
func biPrintf(_ context.Context, _ *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	if len(args) == 0 {
		return Result{ExitCode: 1, Stderr: "printf: usage: printf FORMAT [ARGUMENT...]\n"}
	}
	format := decodePrintfEscapes(args[0])
	rest := args[1:]
	if format == "" {
		return Result{}
	}
	used := 0
	for {
		consumed, text, ok := formatOnce(format, rest[used:])
		out.WriteString(text)
		used += consumed
		if !ok || used >= len(rest) {
			break
		}
		// 没有转换符就没必要重复
		if !strings.Contains(format, "%") {
			break
		}
	}
	return Result{}
}

func decodePrintfEscapes(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case '\\':
			b.WriteByte('\\')
		case 'a':
			b.WriteByte(7)
		case 'b':
			b.WriteByte(8)
		case 'f':
			b.WriteByte(12)
		case 'v':
			b.WriteByte(11)
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// formatOnce renders the format once, consuming as many arguments as needed.
func formatOnce(format string, args []string) (int, string, bool) {
	var b strings.Builder
	consumed := 0
	for i := 0; i < len(format); i++ {
		c := format[i]
		if c != '%' {
			b.WriteByte(c)
			continue
		}
		if i+1 >= len(format) {
			b.WriteByte('%')
			continue
		}
		i++
		if format[i] == '%' {
			b.WriteByte('%')
			continue
		}
		// 解析 %[-+ 0#][width][.prec]verb
		spec := "%"
		for i < len(format) && strings.ContainsRune("-+ 0#", rune(format[i])) {
			spec += string(format[i])
			i++
		}
		for i < len(format) && format[i] >= '0' && format[i] <= '9' {
			spec += string(format[i])
			i++
		}
		if i < len(format) && format[i] == '.' {
			spec += "."
			i++
			for i < len(format) && format[i] >= '0' && format[i] <= '9' {
				spec += string(format[i])
				i++
			}
		}
		if i >= len(format) {
			b.WriteString(spec)
			break
		}
		verb := format[i]
		arg := ""
		if consumed < len(args) {
			arg = args[consumed]
			consumed++
		}
		switch verb {
		case 's':
			fmt.Fprintf(&b, spec+"s", arg)
		case 'd', 'i':
			n, _ := strconv.ParseInt(strings.TrimSpace(arg), 10, 64)
			fmt.Fprintf(&b, spec+"d", n)
		case 'u':
			n, _ := strconv.ParseUint(strings.TrimSpace(arg), 10, 64)
			fmt.Fprintf(&b, spec+"d", n)
		case 'f', 'e', 'g':
			f, _ := strconv.ParseFloat(strings.TrimSpace(arg), 64)
			fmt.Fprintf(&b, spec+string(verb), f)
		case 'x', 'X', 'o':
			n, _ := strconv.ParseInt(strings.TrimSpace(arg), 10, 64)
			fmt.Fprintf(&b, spec+string(verb), n)
		case 'c':
			if arg != "" {
				b.WriteByte(arg[0])
			}
		default:
			b.WriteString(spec + string(verb))
		}
	}
	return consumed, b.String(), true
}

// ---------------------------------------------------------------------- diff

// biDiff: 行级比较，等价判断与"哪一行不同"都够用；输出用 GNU 的 normal
// 格式（`NcM` + `<` / `>`），agent 读得懂，脚本也能匹配 `^[0-9]`。
func biDiff(_ context.Context, r *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	quiet := false
	unified := false
	var files []string
	for _, a := range args {
		switch {
		case a == "-q" || a == "--brief":
			quiet = true
		case a == "-u" || a == "-U0":
			unified = true
		case strings.HasPrefix(a, "-"):
			// 其它选项（-r/-N/--color 之类）不影响"是否相同"的判断
		default:
			files = append(files, a)
		}
	}
	if len(files) != 2 {
		return Result{ExitCode: 2, Stderr: "diff: usage: diff [-q] A B\n"}
	}
	a, err := r.ReadFile(files[0])
	if err != nil {
		fmt.Fprintf(out, "diff: %s: No such file or directory\n", files[0])
		return Result{ExitCode: 2}
	}
	b, err := r.ReadFile(files[1])
	if err != nil {
		fmt.Fprintf(out, "diff: %s: No such file or directory\n", files[1])
		return Result{ExitCode: 2}
	}
	if bytes.Equal(a, b) {
		return Result{}
	}
	if quiet {
		fmt.Fprintf(out, "Files %s and %s differ\n", files[0], files[1])
		return Result{ExitCode: 1}
	}
	al := splitLinesKeep(a)
	bl := splitLinesKeep(b)
	if unified {
		fmt.Fprintf(out, "--- %s\n+++ %s\n", files[0], files[1])
	}
	// 朴素逐行比较：先跳公共前缀，再报剩余差异（对"配置文件被改了一行"够用）
	i := 0
	for i < len(al) && i < len(bl) && al[i] == bl[i] {
		i++
	}
	if i == len(al) && i == len(bl) {
		return Result{}
	}
	fmt.Fprintf(out, "%dc%d\n", i+1, i+1)
	for _, l := range al[i:] {
		fmt.Fprintf(out, "< %s\n", l)
	}
	fmt.Fprintf(out, "---\n")
	for _, l := range bl[i:] {
		fmt.Fprintf(out, "> %s\n", l)
	}
	return Result{ExitCode: 1}
}
