package samshcore

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// builtinFunc runs entirely inside the samsh process: no child spawn, no shell
// startup, shared caches.
type builtinFunc func(ctx context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result

var builtins map[string]builtinFunc

func init() {
	builtins = map[string]builtinFunc{
		"echo":      biEcho,
		"export":    biExport,
		"unset":     biUnset,
		"pwd":       biPwd,
		"true":      biTrue,
		"false":     biFalse,
		"basename":  biBasename,
		"dirname":   biDirname,
		"hostname":  biHostname,
		"whoami":    biWhoami,
		"printenv":  biPrintenv,
		"date":      biDate,
		"time":      biTime,
		"cat":       biCat,
		"ls":        biLs,
		"head":      biHead,
		"tail":      biTail,
		"wc":        biWc,
		"grep":      biGrep,
		"rg":        biGrep,
		"fd":        biFd,
		"find":      biFindDispatch,
		"test":      biTest,
		"[":         biTest,
		"sha256sum": biSha256Sum,
		"md5sum":    biMd5Sum,
		"shasum":    biShasum,
		"sed":       biSed,
		"printf":    biPrintf,
		"diff":      biDiff,
		"awk":       biAwk,
		"ps":        biPs,
		"chmod":     biChmod,
		"tee":       biTee,
		"sleep":     biSleep,
		"xargs":     biXargs,
		"slice":     biSlice,
		"outline":   biOutline,
		"count":     biCount,
		"sum":       biSum,
		"env":       biEnv,
		"which":     biWhich,
		"mkdir":     biMkdir,
		"rm":        biRm,
		"cp":        biCp,
		"mv":        biMv,
		"touch":     biTouch,
		"stat":      biStat,
		"realpath":  biRealpath,
		"seq":       biSeq,
		"rev":       biRev,
		"uniq":      biUniq,
		"tr":        biTr,
		"cut":       biCut,
		"sort":      biSortWords,
		"nl":        biNl,
		"tac":       biTac,
		"repeat":    biRepeat,
		"len":       biLen,
		"jsonkeys":  biJSONKeys,
		"write":     biWrite,
	}
}

// builtinNameList returns every built-in command name, sorted.
func builtinNameList() []string {
	names := make([]string, 0, len(builtins))
	for n := range builtins {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// PrintBuiltins writes the built-in command list to stdout.
func PrintBuiltins() { printBuiltins() }

func printBuiltins() {
	names := make([]string, 0, len(builtins))
	for n := range builtins {
		names = append(names, n)
	}
	sort.Strings(names)
	fmt.Printf("samsh %d built-in commands (zero child processes):\n", len(names))
	for i, n := range names {
		fmt.Printf("  %-10s", n)
		if (i+1)%6 == 0 {
			fmt.Println()
		}
	}
	if len(names)%6 != 0 {
		fmt.Println()
	}
}

// ---------------------------------------------------------------- write

// biWrite creates a file from its arguments (or from stdin) without going
// through a shell.
//
//	write notes.md "line one
//	line two"      -- real newlines survive
//	write -a log.txt "more"          -- append
//	cat x | write copy.txt           -- stdin when no content argument
//
// This is the supported answer to the heredoc trap: `\n` inside double quotes
// is literal, so a generated script must carry real newlines or use `write`.
func biWrite(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	appendMode := false
	var rest []string
	for _, a := range args {
		if a == "-a" || a == "--append" {
			appendMode = true
			continue
		}
		rest = append(rest, a)
	}
	if len(rest) == 0 {
		return Result{ExitCode: 2, Err: "usage: write [-a] PATH [CONTENT]"}
	}
	path := rest[0]
	var data []byte
	if len(rest) > 1 {
		data = []byte(strings.Join(rest[1:], " "))
	} else if stdin != nil {
		data = stdin.Bytes()
	}
	abs, err := r.fence(path)
	if err != nil {
		return Result{ExitCode: 1, Err: err.Error()}
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return Result{ExitCode: 1, Err: err.Error()}
	}
	flag := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if appendMode {
		flag = os.O_CREATE | os.O_WRONLY | os.O_APPEND
	}
	f, err := os.OpenFile(abs, flag, 0o644)
	if err != nil {
		return Result{ExitCode: 1, Err: err.Error()}
	}
	defer f.Close()
	n, err := f.Write(data)
	if err != nil {
		return Result{ExitCode: 1, Err: err.Error()}
	}
	fmt.Fprintf(out, "wrote %d bytes to %s\n", n, path)
	return Result{}
}

// ---------------------------------------------------------------- basics

func biEcho(_ context.Context, _ *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	newline := true
	escape := false
	// [v0.3.13] POSIX echo flags: -n, -e, -E and combinations (-en, -ne…).
	// `echo -e "a\nb"` used to print the literal `-e a\nb`, and every
	// downstream pipe (wc -l, grep, sort…) then saw garbage. busybox/ash
	// hosts speak `echo -e` natively, so agents hit this immediately.
	// GNU echo treats `--` and a bare `-` as plain text; so do we.
flagLoop:
	for len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' && !strings.HasPrefix(args[0], "--") {
		for _, c := range args[0][1:] {
			switch c {
			case 'e':
				escape = true
			case 'n':
				newline = false
			case 'E':
				escape = false
			default:
				break flagLoop // not a flag: print it as text
			}
		}
		args = args[1:]
	}
	text := strings.Join(args, " ")
	if escape {
		text = string(decodeEscapes(text))
	}
	out.WriteString(text)
	if newline {
		out.WriteByte('\n')
	}
	return Result{}
}

func biPwd(_ context.Context, r *Runner, _ []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	out.WriteString(r.Cwd())
	out.WriteByte('\n')
	return Result{}
}

func biTrue(_ context.Context, _ *Runner, _ []string, _ *bytes.Buffer, _ *bytes.Buffer) Result {
	return Result{}
}

func biFalse(_ context.Context, _ *Runner, _ []string, _ *bytes.Buffer, _ *bytes.Buffer) Result {
	return Result{ExitCode: 1}
}

func biBasename(_ context.Context, _ *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	if len(args) == 0 {
		return Result{ExitCode: 1, Err: "basename: missing operand"}
	}
	// [v0.3.9] POSIX 语义：只看 `/`，不随宿主平台变。之前 Windows 上
	// `basename /a/b/c.txt` 走 filepath.Base，把 `/` 全当普通字符保留；
	// `dirname` 又会把 `/a/b` 变成 `\a\b`，同一个脚本两平台输出不同。
	out.WriteString(posixBase(args[0]))
	out.WriteByte('\n')
	return Result{}
}

func biDirname(_ context.Context, _ *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	if len(args) == 0 {
		return Result{ExitCode: 1, Err: "dirname: missing operand"}
	}
	out.WriteString(posixDir(args[0]))
	out.WriteByte('\n')
	return Result{}
}

func biHostname(_ context.Context, _ *Runner, _ []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	h, _ := os.Hostname()
	out.WriteString(h)
	out.WriteByte('\n')
	return Result{}
}

func biWhoami(_ context.Context, _ *Runner, _ []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	u := os.Getenv("USER")
	if u == "" {
		u = os.Getenv("USERNAME")
	}
	if u == "" {
		u = "unknown"
	}
	out.WriteString(u)
	out.WriteByte('\n')
	return Result{}
}

func biPrintenv(_ context.Context, _ *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	if len(args) == 0 {
		for _, kv := range os.Environ() {
			out.WriteString(kv)
			out.WriteByte('\n')
		}
		return Result{}
	}
	code := 0
	for _, k := range args {
		v, ok := os.LookupEnv(k)
		if !ok {
			code = 1
			continue
		}
		out.WriteString(v)
		out.WriteByte('\n')
	}
	return Result{ExitCode: code}
}

func biEnv(_ context.Context, _ *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	return biPrintenv(context.Background(), nil, args, nil, out)
}

func biDate(_ context.Context, _ *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	layout := "2006-01-02T15:04:05Z07:00"
	switch {
	case len(args) > 0 && (args[0] == "+%s" || args[0] == "--epoch"):
		out.WriteString(strconv.FormatInt(time.Now().Unix(), 10))
		out.WriteByte('\n')
		return Result{}
	case len(args) > 0 && strings.HasPrefix(args[0], "+"):
		layout = translateDateFormat(strings.TrimPrefix(args[0], "+"))
	case len(args) > 0 && args[0] == "-u":
		return biDateUTC(out)
	}
	out.WriteString(time.Now().Format(layout))
	out.WriteByte('\n')
	return Result{}
}

func biDateUTC(out *bytes.Buffer) Result {
	out.WriteString(time.Now().UTC().Format("Mon Jan  2 15:04:05 UTC 2006"))
	out.WriteByte('\n')
	return Result{}
}

// translateDateFormat maps the handful of strftime verbs agents actually use.
func translateDateFormat(f string) string {
	rep := strings.NewReplacer(
		"%Y", "2006", "%m", "01", "%d", "02",
		"%H", "15", "%M", "04", "%S", "05",
		"%b", "Jan", "%B", "January", "%a", "Mon", "%A", "Monday",
		"%Z", "MST", "%z", "-0700", "%%", "%", "%F", "2006-01-02",
		"%T", "15:04:05", "%s", "-",
	)
	return rep.Replace(f)
}

func biTime(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	start := time.Now()
	var res Result
	if len(args) > 0 {
		restore := r.CwdPath
		res = r.Run(context.Background(), strings.Join(args, " "))
		r.CwdPath = restore
		out.WriteString(res.Stdout)
	} else if stdin != nil {
		out.Write(stdin.Bytes())
	}
	el := time.Since(start)
	elapsed := float64(el.Microseconds()) / 1000.0
	if res.ExitCode == 0 && (len(res.Stdout) > 0 || stdin != nil) {
		// informational only, keeps stdout clean
	}
	res.Stderr += fmt.Sprintf("real %.2fms\n", elapsed)
	return res
}

func biWhich(_ context.Context, _ *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	code := 0
	for _, a := range args {
		if p, err := execLookPath(a); err == nil {
			out.WriteString(p)
			out.WriteByte('\n')
		} else {
			code = 1
		}
	}
	return Result{ExitCode: code}
}

// ---------------------------------------------------------------- files

func biCat(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	if len(args) == 0 {
		if stdin != nil {
			out.Write(stdin.Bytes())
		}
		return Result{}
	}
	number, rest := hasFlag(args, "n")
	lineNo := 1
	for _, a := range rest {
		data, err := r.CachedFile(a)
		if err != nil {
			return Result{ExitCode: 1, Err: "cat: " + err.Error(), Stderr: "cat: " + a + ": no such file\n"}
		}
		if number {
			sc := bufio.NewScanner(bytes.NewReader(data))
			sc.Buffer(make([]byte, 1<<20), 1<<20)
			for sc.Scan() {
				fmt.Fprintf(out, "%6d\t%s\n", lineNo, sc.Text())
				lineNo++
			}
			continue
		}
		out.Write(data)
	}
	return Result{}
}

func biLs(_ context.Context, r *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	long, all, byTime, reverse := false, false, false, false
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			rest = append(rest, args[i+1:]...)
			break
		}
		if len(a) > 1 && a[0] == '-' {
			for _, c := range a[1:] {
				switch c {
				case 'l':
					long = true
				case 'a':
					all = true
				case 't':
					byTime = true
				case 'r':
					reverse = true
				case '1': // one entry per line is the default output
				default:
					return Result{ExitCode: 2, Err: "ls: unsupported flag " + a}
				}
			}
			continue
		}
		rest = append(rest, a)
	}
	if len(rest) > 1 {
		// [v0.3.8] `ls *.txt` reaches us with one arg per match; the builtin
		// only ever looked at rest[0] and silently dropped the others (one
		// line of output for four files).
		code := 0
		var errBuf strings.Builder
		for _, t := range rest {
			sub := &bytes.Buffer{}
			if res := lsOne(r, t, long, all, byTime, reverse, sub); res.ExitCode != 0 {
				code = res.ExitCode
				// [v0.3.14] lsOne now reports "cannot access" via Stderr;
				// the wrapper used to drop it, losing GNU's message in
				// multi-target listings.
				if res.Stderr != "" {
					errBuf.WriteString(res.Stderr)
				}
			}
			out.Write(sub.Bytes())
		}
		if errBuf.Len() > 0 {
			return Result{ExitCode: code, Stderr: errBuf.String()}
		}
		return Result{ExitCode: code}
	}
	target := "."
	if len(rest) > 0 {
		target = rest[0]
	}
	abs, err := r.fence(target)
	if err != nil {
		// [v0.3.14] GNU parity on the exit code: `ls /nope` reports exit 2
		// with "cannot access". A missing path can fail the fence first
		// (absolute paths outside the root), which used to surface as a
		// bare fence error with exit 1 — an agent diffing `$?` against
		// bash saw 1 vs 2. Nonexistence is public knowledge (bash's own ls
		// prints it), so report it the GNU way.
		if _, serr := os.Stat(target); serr != nil {
			return Result{ExitCode: 2, Err: "ls: cannot access '" + target + "': No such file or directory",
				Stderr: "ls: cannot access '" + target + "': No such file or directory\n"}
		}
		return Result{ExitCode: 1, Err: err.Error()}
	}
	info, err := os.Stat(abs)
	if err != nil {
		// GNU wording: agents match on "No such file or directory".
		msg := "ls: cannot access '" + target + "': No such file or directory\n"
		return Result{ExitCode: 2, Err: "ls: " + err.Error(), Stderr: msg}
	}
	if !info.IsDir() {
		if long {
			// [v0.3.8] `ls -l file` used to print only the bare name, so
			// `ls -l x | awk '{print $1}'` returned "x" instead of the mode.
			ow, gr := fileOwnerGroup(info)
			fmt.Fprintf(out, "%s %d %s %s %d %s %s\n",
				info.Mode().String(), 1, ow, gr, info.Size(),
				info.ModTime().Format("Jan _2 15:04"), target)
			return Result{}
		}
		out.WriteString(target + "\n")
		return Result{}
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return Result{ExitCode: 1, Err: err.Error()}
	}
	type row struct {
		name string
		dir  bool
		fi   os.FileInfo
	}
	rows := make([]row, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if !all && strings.HasPrefix(name, ".") {
			continue
		}
		fi, _ := e.Info()
		rows = append(rows, row{name: name, dir: e.IsDir(), fi: fi})
	}
	if all {
		// [v0.3.8] `ls -a` must list . and .. (line counts of `ls -la | wc -l`
		// were off by two, and `ls -a` users look for dotfiles *plus* these).
		if fi, e := os.Stat(abs); e == nil {
			rows = append(rows, row{name: ".", dir: true, fi: fi})
			if pf, e2 := os.Stat(filepath.Join(abs, "..")); e2 == nil {
				rows = append(rows, row{name: "..", dir: true, fi: pf})
			}
		}
	}
	if byTime {
		// `ls -lt`: newest first (real ls semantics), `-ltr` reverses it.
		sort.SliceStable(rows, func(i, j int) bool {
			var ti, tj time.Time
			if rows[i].fi != nil {
				ti = rows[i].fi.ModTime()
			}
			if rows[j].fi != nil {
				tj = rows[j].fi.ModTime()
			}
			if ti.Equal(tj) {
				return rows[i].name < rows[j].name
			}
			return ti.After(tj)
		})
	} else {
		sort.Slice(rows, func(i, j int) bool { return rows[i].name < rows[j].name })
	}
	if reverse {
		for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
			rows[i], rows[j] = rows[j], rows[i]
		}
	}
	pad := 0
	if long && len(rows) > 1 {
		for _, e := range rows {
			if e.fi != nil {
				if n := len(strconv.FormatInt(e.fi.Size(), 10)); n > pad {
					pad = n
				}
			}
		}
		if pad < 8 {
			pad = 8
		}
	}
	if long {
		// [v0.3.8] GNU prints "total <blocks>" first; its absence shifted every
		// `ls -la | wc -l` / `sed -n 2p` style script by one line.
		var blocks int64
		for _, e := range rows {
			if e.fi != nil {
				blocks += (e.fi.Size() + 511) / 512
			}
		}
		fmt.Fprintf(out, "total %d\n", blocks)
	}
	for _, e := range rows {
		name := e.name
		if !long {
			// [v0.3.8] GNU `ls -1` prints bare names; the builtin appended "/"
			// to directories, which made `for f in $(ls)` produce "sub/" and
			// every later path join wrong.
			out.WriteString(name + "\n")
			continue
		}
		// [v0.3.6 ls-long-order] 输出顺序与 GNU `ls -l` 一致：
		// mode 链接数 owner group size 月日时分 名字。
		// 以前打成 "12-12 19:36 4096 drwxr-xr-x name"（时间在最前、名字在
		// 最后），PC Guy 上的 agent 直接判断"这不是真 ls，是模拟文件系统"。
		size := int64(0)
		mod := time.Time{}
		mode := "-rw-r--r--"
		owner, group := "-", "-"
		if e.fi != nil {
			size, mod = e.fi.Size(), e.fi.ModTime()
			mode = e.fi.Mode().String()
			owner, group = fileOwnerGroup(e.fi)
		} else if e.dir {
			mode = "drwxr-xr-x"
		}
		fmt.Fprintf(out, "%s %d %s %s %d %s %s%s\n",
			mode, 1, owner, group, size, mod.Format("Jan _2 15:04"), name, "")
	}
	return Result{}
}

// headTailArgs parses `head`/`tail` arguments: -n N, -nN and the -N shorthand.
// It returns n = -1 when a flag is not supported.
func headTailArgs(args []string) (int, []string) {
	n := 10
	var files []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			files = append(files, args[i+1:]...)
			break
		}
		if len(a) > 1 && a[0] == '-' {
			if a == "-n" {
				if i+1 >= len(args) {
					return -1, nil
				}
				v, err := atoiSafe(args[i+1])
				if err != nil {
					return -1, nil
				}
				n = v
				i++
				continue
			}
			if strings.HasPrefix(a, "-n") {
				v, err := atoiSafe(a[2:])
				if err != nil {
					return -1, nil
				}
				n = v
				continue
			}
			if v, err := atoiSafe(a[1:]); err == nil {
				n = v
				continue
			}
			return -1, nil
		}
		files = append(files, a)
	}
	return n, files
}

// builtinHandles reports whether the built-in for name can run these arguments
// faithfully. An unsupported flag returns false so the call falls back to the
// real binary instead of reading the flag as a path or file name.
func builtinHandles(name string, args []string) bool {
	switch name {
	case "ls":
		for _, a := range args {
			if a == "--" {
				return true
			}
			if len(a) > 1 && a[0] == '-' {
				for _, c := range a[1:] {
					switch c {
					case 'l', 'a', '1', 't', 'r':
					default:
						return false
					}
				}
			}
		}
		return true
	case "find":
		// [v0.3.9] GNU 谓词子集改由内置实现（三平台一致）。Windows 上原来的
		// 委派会命中 C:\Windows\System32\find.exe（在文件里搜字符串），
		// 输出完全无关。超出子集的谓词（-exec/-size/…）仍然交系统 find。
		return findSupported(args)
	case "test", "[":
		return true
	case "awk":
		return awkSupported(args)
	case "diff", "printf", "tee":
		return true
	case "chmod":
		// [v0.3.9] Windows 没有权限位却天天有人 `chmod +x`：内置为无操作，
		// 避免 agent 因为 127 判定"脚本没权限执行"而反复重试。
		return isWindows()
	case "sleep":
		// 只看秒数/后缀，不支持的写法交系统 sleep
		for _, a := range args {
			if len(a) > 0 && (a[0] < '0' || a[0] > '9') {
				return false
			}
		}
		return true
	case "xargs":
		return true
	case "ps":
		return isWindows() // POSIX 主机交给系统 ps
	case "sed":
		// [v0.3.9] 常用子集内置：macOS 的 BSD sed 不认 GNU 的 `-i 's/a/b/' f`，
		// Windows 没有 sed。超出子集的脚本仍交系统 sed。
		return sedSupported(args)
	case "head", "tail":
		n, _ := headTailArgs(args)
		return n >= 0
	case "stat":
		// [v0.3.13] The builtin only implements the default summary
		// format: `stat -c %s f` printed "-c: no such file" plus the
		// summary and exit 1. Any flag means the caller wants real
		// stat semantics → the external binary.
		for _, a := range args {
			if strings.HasPrefix(a, "-") && a != "-" {
				return false
			}
		}
		return true
	case "sum":
		// [v0.3.13] Name clash: samsh's sum adds the numbers piped in
		// (`seq 1 10 | sum` → 55), POSIX sum prints a BSD checksum per
		// file operand. Piped usage stays in-process; any file operand
		// goes to the real binary so `sum f.txt` returns a checksum.
		for _, a := range args {
			if !strings.HasPrefix(a, "-") {
				return false
			}
		}
		return true
	case "tr":
		// [v0.3.14] The builtin implements translate plus the -d/-s/-c
		// POSIX modes (short and long forms). Anything else (-t, -u,
		// --help…) is exactly the case where the caller wants real tr
		// semantics → the external binary.
		for _, a := range args {
			if a == "--delete" || a == "--squeeze-repeats" || a == "--complement" {
				continue
			}
			if len(a) > 1 && a[0] == '-' && !strings.HasPrefix(a, "--") {
				for _, c := range a[1:] {
					switch c {
					case 'd', 's', 'c', 'C':
					default:
						return false
					}
				}
			}
		}
		return true
	}
	return true
}

func modeString(isDir bool) string {
	if isDir {
		return "drwxr-xr-x"
	}
	return "-rw-r--r--"
}

func biStat(_ context.Context, r *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	if len(args) == 0 {
		return Result{ExitCode: 1, Err: "stat: missing operand"}
	}
	code := 0
	for _, a := range args {
		abs, err := r.fence(a)
		if err != nil {
			code = 1
			continue
		}
		fi, err := os.Stat(abs)
		if err != nil {
			code = 1
			fmt.Fprintf(out, "%s: no such file\n", a)
			continue
		}
		fmt.Fprintf(out, "%s: size=%d mode=%s isdir=%v mtime=%s\n",
			a, fi.Size(), fi.Mode().String(), fi.IsDir(), fi.ModTime().Format(time.RFC3339))
	}
	return Result{ExitCode: code}
}

func biRealpath(_ context.Context, r *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	if len(args) == 0 {
		return Result{ExitCode: 1, Err: "realpath: missing operand"}
	}
	abs, err := r.fence(args[0])
	if err != nil {
		return Result{ExitCode: 1, Err: err.Error()}
	}
	if real, e := filepath.EvalSymlinks(abs); e == nil {
		abs = real
	}
	out.WriteString(abs)
	out.WriteByte('\n')
	return Result{}
}

func biMkdir(_ context.Context, r *Runner, args []string, _ *bytes.Buffer, _ *bytes.Buffer) Result {
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		abs, err := r.fence(a)
		if err != nil {
			return Result{ExitCode: 1, Err: err.Error()}
		}
		if err := os.MkdirAll(abs, 0o755); err != nil {
			return Result{ExitCode: 1, Err: err.Error()}
		}
	}
	return Result{}
}

func biTouch(_ context.Context, r *Runner, args []string, _ *bytes.Buffer, _ *bytes.Buffer) Result {
	now := time.Now()
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		abs, err := r.fence(a)
		if err != nil {
			return Result{ExitCode: 1, Err: err.Error()}
		}
		if _, err := os.Stat(abs); err == nil {
			os.Chtimes(abs, now, now)
			continue
		}
		f, err := os.Create(abs)
		if err != nil {
			return Result{ExitCode: 1, Err: err.Error()}
		}
		f.Close()
	}
	return Result{}
}

func biRm(_ context.Context, r *Runner, args []string, _ *bytes.Buffer, _ *bytes.Buffer) Result {
	recursive, rest := hasFlag(args, "r")
	if !recursive {
		recursive, rest = hasFlag(rest, "rf")
	}
	force, rest := hasFlag(rest, "f")
	for _, a := range rest {
		if a == "-rf" || a == "-Rf" {
			recursive, force = true, true
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		abs, err := r.fence(a)
		if err != nil {
			return Result{ExitCode: 1, Err: err.Error()}
		}
		if abs == r.Root {
			return Result{ExitCode: 1, Err: "rm: refusing to remove the root fence"}
		}
		var rmErr error
		if recursive {
			rmErr = os.RemoveAll(abs)
		} else {
			rmErr = os.Remove(abs)
		}
		if rmErr != nil && !force {
			return Result{ExitCode: 1, Err: "rm: " + rmErr.Error()}
		}
	}
	return Result{}
}

func biCp(_ context.Context, r *Runner, args []string, _ *bytes.Buffer, _ *bytes.Buffer) Result {
	var paths []string
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			paths = append(paths, a)
		}
	}
	if len(paths) < 2 {
		return Result{ExitCode: 1, Err: "cp: need source and destination"}
	}
	dst, err := r.fence(paths[len(paths)-1])
	if err != nil {
		return Result{ExitCode: 1, Err: err.Error()}
	}
	for _, src := range paths[:len(paths)-1] {
		s, err := r.fence(src)
		if err != nil {
			return Result{ExitCode: 1, Err: err.Error()}
		}
		data, err := os.ReadFile(s)
		if err != nil {
			return Result{ExitCode: 1, Err: "cp: " + err.Error()}
		}
		target := dst
		if fi, err := os.Stat(dst); err == nil && fi.IsDir() {
			target = filepath.Join(dst, filepath.Base(s))
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return Result{ExitCode: 1, Err: "cp: " + err.Error()}
		}
	}
	return Result{}
}

func biMv(_ context.Context, r *Runner, args []string, _ *bytes.Buffer, _ *bytes.Buffer) Result {
	var paths []string
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			paths = append(paths, a)
		}
	}
	if len(paths) != 2 {
		return Result{ExitCode: 1, Err: "mv: need source and destination"}
	}
	s, err := r.fence(paths[0])
	if err != nil {
		return Result{ExitCode: 1, Err: err.Error()}
	}
	d, err := r.fence(paths[1])
	if err != nil {
		return Result{ExitCode: 1, Err: err.Error()}
	}
	if fi, e := os.Stat(d); e == nil && fi.IsDir() {
		d = filepath.Join(d, filepath.Base(s))
	}
	if err := os.Rename(s, d); err != nil {
		return Result{ExitCode: 1, Err: "mv: " + err.Error()}
	}
	return Result{}
}

// ---------------------------------------------------------------- text

func biHead(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	n, files := headTailArgs(args)
	if n < 0 {
		return Result{ExitCode: 2, Err: "head: unsupported flag"}
	}
	data := fromFilesOrStdin(r, files, stdin)
	if data == nil {
		return Result{ExitCode: 1, Err: "head: no input"}
	}
	lines := splitLines(data)
	if n > len(lines) {
		n = len(lines)
	}
	for _, l := range lines[:n] {
		out.WriteString(l)
		out.WriteByte('\n')
	}
	return Result{}
}

func biTail(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	n, files := headTailArgs(args)
	if n < 0 {
		return Result{ExitCode: 2, Err: "tail: unsupported flag"}
	}
	data := fromFilesOrStdin(r, files, stdin)
	if data == nil {
		return Result{ExitCode: 1, Err: "tail: no input"}
	}
	lines := splitLines(data)
	if n > len(lines) {
		n = len(lines)
	}
	for _, l := range lines[len(lines)-n:] {
		out.WriteString(l)
		out.WriteByte('\n')
	}
	return Result{}
}

// biSlice prints an inclusive 1-based line range: slice 120-160 file.txt
func biSlice(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	if len(args) == 0 {
		return Result{ExitCode: 1, Err: "slice: usage: slice A-B [file]"}
	}
	startS, endS, ok := strings.Cut(args[0], "-")
	if !ok {
		return Result{ExitCode: 1, Err: "slice: range must be A-B"}
	}
	start, err1 := strconv.Atoi(startS)
	end, err2 := strconv.Atoi(endS)
	if err1 != nil || err2 != nil || start < 1 {
		return Result{ExitCode: 1, Err: "slice: invalid range " + args[0]}
	}
	data := fromFilesOrStdin(r, args[1:], stdin)
	if data == nil {
		return Result{ExitCode: 1, Err: "slice: no input"}
	}
	lines := splitLines(data)
	if start > len(lines) {
		return Result{}
	}
	if end > len(lines) {
		end = len(lines)
	}
	for i := start; i <= end; i++ {
		out.WriteString(lines[i-1])
		out.WriteByte('\n')
	}
	return Result{}
}

func biTac(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	data := fromFilesOrStdin(r, args, stdin)
	if data == nil {
		return Result{ExitCode: 1, Err: "tac: no input"}
	}
	lines := splitLines(data)
	for i := len(lines) - 1; i >= 0; i-- {
		out.WriteString(lines[i])
		out.WriteByte('\n')
	}
	return Result{}
}

func biNl(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	data := fromFilesOrStdin(r, args, stdin)
	if data == nil {
		return Result{ExitCode: 1, Err: "nl: no input"}
	}
	for i, l := range splitLines(data) {
		fmt.Fprintf(out, "%6d\t%s\n", i+1, l)
	}
	return Result{}
}

func biWc(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	// [v0.3.8] -w / -c / -m were unknown: the flag token itself became a file
	// name, fromFilesOrStdin returned nil and wc exited 1 — `echo *.txt | wc -w`
	// was a hard failure, not a wrong number.
	var rest []string
	onlyLines, onlyWords, onlyBytes := false, false, false
	for _, a := range args {
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			for _, c := range a[1:] {
				switch c {
				case 'l':
					onlyLines = true
				case 'w':
					onlyWords = true
				case 'c', 'm':
					onlyBytes = true
				}
			}
			continue
		}
		rest = append(rest, a)
	}
	data := fromFilesOrStdin(r, rest, stdin)
	if data == nil {
		return Result{ExitCode: 1, Err: "wc: no input"}
	}
	lines := bytes.Count(data, []byte("\n"))
	if len(data) > 0 && data[len(data)-1] != '\n' {
		lines++
	}
	label := ""
	if len(rest) == 1 {
		// [v0.3.8] GNU wc prints "N file"; dropping the name broke every
		// `wc -l x | awk '{print $1}'`-style script and made multi-file calls
		// indistinguishable.
		label = " " + rest[0]
	}
	if onlyWords || onlyBytes || onlyLines {
		var parts []string
		if onlyLines {
			parts = append(parts, strconv.Itoa(lines))
		}
		if onlyWords {
			parts = append(parts, strconv.Itoa(len(bytes.Fields(data))))
		}
		if onlyBytes {
			parts = append(parts, strconv.Itoa(len(data)))
		}
		fmt.Fprintf(out, "%s%s\n", strings.Join(parts, " "), label)
		return Result{}
	}
	if len(rest) > 1 {
		// one line per file, then the total
		totalL, totalW, totalB := 0, 0, 0
		for _, p := range rest {
			d := fromFilesOrStdin(r, []string{p}, nil)
			if d == nil {
				continue
			}
			l := bytes.Count(d, []byte("\n"))
			if len(d) > 0 && d[len(d)-1] != '\n' {
				l++
			}
			w := len(bytes.Fields(d))
			fmt.Fprintf(out, "%d %d %d %s\n", l, w, len(d), p)
			totalL += l
			totalW += w
			totalB += len(d)
		}
		fmt.Fprintf(out, "%d %d %d total\n", totalL, totalW, totalB)
		return Result{}
	}
	fmt.Fprintf(out, "%d %d %d%s\n", lines, len(bytes.Fields(data)), len(data), label)
	return Result{}
}

func biGrep(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	var pattern string
	var paths []string
	ignoreCase := false
	invert := false
	countOnly := false
	lineNums := false // [v0.3.8] GNU grep only numbers lines with -n; the
	// builtin used to number EVERY match ("2:beta 2"), so `grep beta a.txt`
	// output could not be compared with the real grep.
	fixed := false
	onlyMatch := false
	// [v0.3.13] -l was silently swallowed by the unknown-flag branch, so
	// `grep -rl "main" . --include=*.go` printed every matching line of every
	// file instead of the file list — a completely different command.
	listFiles := false
	quiet := false
	var includeFilters []string // -g/--glob and --include, OR-combined
	var excludeFilters []string // --exclude
	// [v0.3.13] GNU getopt bundles short flags: `grep -rl pat .` used to
	// hit the unknown-flag branch as one token "-rl", silently dropping
	// -l and printing matching lines instead of the file list. Expand
	// argument-less bundles (-rl, -in, -vl…) before parsing.
	args = expandShortFlagBundle(args, "ivcnoNFlqRr")
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-i":
			ignoreCase = true
		case a == "-v":
			invert = true
		case a == "-c" || a == "--count" || a == "--counts":
			countOnly = true
		case a == "-n":
			lineNums = true
		case a == "-o" || a == "--only-matching":
			onlyMatch = true
		case a == "-N" || a == "--no-line-number":
			lineNums = false
		case a == "-F":
			fixed = true
		case a == "-g" || a == "--glob":
			if i+1 < len(args) {
				includeFilters = append(includeFilters, args[i+1])
				i++
			}
		case a == "-l" || a == "--files-with-matches" || a == "--file-with-matches":
			listFiles = true
		case a == "-q" || a == "--quiet" || a == "--silent":
			quiet = true
		case a == "-r" || a == "-R" || a == "--recursive":
			// Directories were already walked recursively; the flag used to
			// fall into the unknown-flag branch, which is fine per se — but
			// accepting it keeps grep -r invocations on the builtin path.
		case a == "--include":
			if i+1 < len(args) {
				includeFilters = append(includeFilters, args[i+1])
				i++
			}
		case a == "--exclude":
			if i+1 < len(args) {
				excludeFilters = append(excludeFilters, args[i+1])
				i++
			}
		case strings.HasPrefix(a, "--include="):
			includeFilters = append(includeFilters, strings.TrimPrefix(a, "--include="))
		case strings.HasPrefix(a, "--exclude="):
			excludeFilters = append(excludeFilters, strings.TrimPrefix(a, "--exclude="))
		case a == "-e" || a == "--regexp":
			if i+1 < len(args) {
				pattern = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "-"):
			// ignore unknown short flags
		default:
			if pattern == "" && !fixed && len(paths) == 0 {
				pattern = a
			} else {
				paths = append(paths, a)
			}
		}
	}
	if pattern == "" {
		return Result{ExitCode: 2, Err: "grep: no pattern"}
	}
	var re *regexp.Regexp
	var err error
	if fixed {
		re = regexp.MustCompile(regexp.QuoteMeta(pattern))
	} else {
		p := pattern
		if ignoreCase {
			p = "(?i)" + p
		}
		re, err = regexp.Compile(p)
		if err != nil {
			return Result{ExitCode: 2, Err: "grep: " + err.Error()}
		}
	}

	type target struct {
		label string
		data  []byte
	}
	var targets []target

	if len(paths) == 0 {
		if stdin == nil {
			return Result{ExitCode: 1, Err: "grep: no input"}
		}
		targets = append(targets, target{"(stdin)", stdin.Bytes()})
	} else {
		for _, p := range paths {
			abs, ferr := r.fence(p)
			if ferr != nil {
				continue
			}
			fi, serr := os.Stat(abs)
			if serr != nil {
				continue
			}
			if fi.IsDir() {
				files, _ := r.CachedTree(p)
				rootRel, _ := filepath.Rel(r.Cwd(), abs)
				for _, f := range files {
					if !globFiltersAllow(includeFilters, excludeFilters, f) {
						continue
					}
					if isBinaryName(f) {
						continue
					}
					data, e := r.CachedFile(f)
					if e != nil {
						continue
					}
					targets = append(targets, target{grepLabel(p, rootRel, f), data})
				}
				continue
			}
			data, e := r.CachedFile(p)
			if e != nil {
				continue
			}
			targets = append(targets, target{p, data})
		}
	}

	matches := 0
	for _, t := range targets {
		lines := splitLines(t.data)
		fileMatches := 0
		for i, l := range lines {
			hit := re.MatchString(l)
			if invert {
				hit = !hit
			}
			if !hit {
				continue
			}
			fileMatches++
			matches++
			if countOnly || quiet || listFiles {
				continue
			}
			if onlyMatch { // -o: print only the matched substrings
				for _, m := range re.FindAllString(l, -1) {
					out.WriteString(m + "\n")
				}
				continue
			}
			if len(targets) > 1 {
				if lineNums {
					fmt.Fprintf(out, "%s:%d:%s\n", t.label, i+1, l)
				} else {
					fmt.Fprintf(out, "%s:%s\n", t.label, l)
				}
				continue
			}
			if lineNums {
				fmt.Fprintf(out, "%d:%s\n", i+1, l)
			} else {
				out.WriteString(l + "\n")
			}
		}
		// [v0.3.13] -l: one line per file that matched, no line
		// content. GNU precedence: -l beats -c for printing, while
		// the exit status still reflects whether anything matched.
		if listFiles {
			if fileMatches > 0 {
				out.WriteString(t.label + "\n")
			}
			continue
		}
		if countOnly && len(targets) > 1 {
			fmt.Fprintf(out, "%s:%d\n", t.label, fileMatches)
		} else if countOnly {
			fmt.Fprintf(out, "%d\n", fileMatches)
		}
	}
	if matches == 0 {
		return Result{ExitCode: 1}
	}
	return Result{}
}

// grepLabel renders a walked file the way GNU grep labels it: the
// user-supplied root joined with the file's position under it. CachedTree
// yields cwd-relative paths ("t1.go"), while GNU prints "./t1.go" for
// `grep -r pat .`, "src/t1.go" for root "src" and "/etc/x" for an absolute
// root. The v0.3.13 release notes called the bare-name form a shared
// CachedTree convention and left it; fixing it at the grep layer only keeps
// every other caller (ls/find/fd) unchanged.
func grepLabel(root, rootRel, walked string) string {
	if rootRel == "." {
		return "./" + walked
	}
	if inner, ok := strings.CutPrefix(walked, rootRel+"/"); ok {
		r := strings.TrimSuffix(root, "/")
		if r == "" {
			r = "/"
		}
		return r + "/" + inner
	}
	return walked
}

// globFiltersAllow applies --include (OR of any) and --exclude (any wins)
// filters to a candidate path, matching against the base name first and the
// full path second — the same two-pass check globMatch already used.
func globFiltersAllow(include, exclude []string, path string) bool {
	for _, e := range exclude {
		if globMatch(e, path) {
			return false
		}
	}
	if len(include) == 0 {
		return true
	}
	for _, g := range include {
		if globMatch(g, path) {
			return true
		}
	}
	return false
}

// expandShortFlagBundle splits bundled short flags ("-rl" → "-r","-l")
// when every character in the bundle is one of the known argument-less short
// flags. Anything else (-e, -g, --include, -n=1, file names) passes through
// untouched.
func expandShortFlagBundle(args []string, known string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if len(a) > 2 && a[0] == '-' && a[1] != '-' && !strings.Contains(a, "=") {
			bundle := true
			for _, c := range a[1:] {
				if !strings.ContainsRune(known, c) {
					bundle = false
					break
				}
			}
			if bundle {
				for _, c := range a[1:] {
					out = append(out, "-"+string(c))
				}
				continue
			}
		}
		out = append(out, a)
	}
	return out
}

func globMatch(pattern, path string) bool {
	ok, err := filepath.Match(pattern, filepath.Base(path))
	if err == nil && ok {
		return true
	}
	ok, err = filepath.Match(pattern, filepath.ToSlash(path))
	return err == nil && ok
}

func isBinaryName(p string) bool {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico", ".pdf",
		".zip", ".gz", ".tar", ".exe", ".dll", ".so", ".dylib", ".woff", ".woff2", ".ttf":
		return true
	}
	return false
}

// biFd lists files whose path matches a pattern (substring or glob).
func biFd(_ context.Context, r *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	pattern := ""
	root := "."
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		if pattern == "" {
			pattern = a
			continue
		}
		root = a
	}
	files, err := r.CachedTree(root)
	if err != nil {
		return Result{ExitCode: 1, Err: "fd: " + err.Error()}
	}
	n := 0
	for _, f := range files {
		hit := false
		if pattern == "" {
			hit = true
		} else if strings.ContainsAny(pattern, "*?[") {
			hit = globMatch(pattern, f)
		} else {
			hit = strings.Contains(strings.ToLower(f), strings.ToLower(pattern))
		}
		if hit {
			out.WriteString(f + "\n")
			n++
		}
	}
	if n == 0 {
		return Result{ExitCode: 1}
	}
	return Result{}
}

// biCount reports per-file match counts across a tree: count PATTERN [dir]
func biCount(_ context.Context, r *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	if len(args) == 0 {
		return Result{ExitCode: 1, Err: "count: usage: count PATTERN [dir]"}
	}
	pattern := args[0]
	root := "."
	if len(args) > 1 {
		root = args[1]
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return Result{ExitCode: 2, Err: "count: " + err.Error()}
	}
	files, err := r.CachedTree(root)
	if err != nil {
		return Result{ExitCode: 1, Err: err.Error()}
	}
	total, fileHits := 0, 0
	for _, f := range files {
		if isBinaryName(f) {
			continue
		}
		data, e := r.CachedFile(f)
		if e != nil {
			continue
		}
		c := len(re.FindAllIndex(data, -1))
		if c > 0 {
			fileHits++
			total += c
			fmt.Fprintf(out, "%s:%d\n", f, c)
		}
	}
	fmt.Fprintf(out, "TOTAL %d matches in %d files\n", total, fileHits)
	return Result{}
}

// biOutline lists symbol declarations with path:line — the cheapest way for an
// agent to see a codebase's shape without reading files.
func biOutline(_ context.Context, r *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	matchPattern := ""
	var root string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--match" && i+1 < len(args):
			matchPattern = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--match="):
			matchPattern = strings.TrimPrefix(args[i], "--match=")
		case !strings.HasPrefix(args[i], "-"):
			root = args[i]
		}
	}
	if root == "" {
		root = "."
	}
	var re *regexp.Regexp
	if matchPattern != "" {
		var err error
		re, err = regexp.Compile(matchPattern)
		if err != nil {
			return Result{ExitCode: 2, Err: "outline: " + err.Error()}
		}
	}
	files, err := r.CachedTree(root)
	if err != nil {
		return Result{ExitCode: 1, Err: err.Error()}
	}
	decl := declRegex()
	shown := 0
	for _, f := range files {
		ext := strings.ToLower(filepath.Ext(f))
		if _, ok := decl[ext]; !ok {
			continue
		}
		data, e := r.CachedFile(f)
		if e != nil {
			continue
		}
		for i, line := range splitLines(data) {
			l := strings.TrimSpace(line)
			if len(l) == 0 || len(l) > 200 {
				continue
			}
			if !decl[ext].MatchString(line) {
				continue
			}
			if re != nil && !re.MatchString(l) && !re.MatchString(f) {
				continue
			}
			fmt.Fprintf(out, "%s:%d: %s\n", f, i+1, l)
			shown++
			if shown >= 400 {
				fmt.Fprintf(out, "... truncated at 400 declarations\n")
				return Result{}
			}
		}
	}
	if shown == 0 {
		return Result{ExitCode: 1, Err: "outline: no declarations found"}
	}
	return Result{}
}

func declRegex() map[string]*regexp.Regexp {
	return map[string]*regexp.Regexp{
		".go":    regexp.MustCompile(`^(func|type|var|const)\s`),
		".rs":    regexp.MustCompile(`^(pub\s+)?(async\s+)?(fn|struct|enum|trait|impl|mod|const|static)\s`),
		".py":    regexp.MustCompile(`^(def|class|async\s+def)\s`),
		".js":    regexp.MustCompile(`^(export\s+)?(async\s+)?(function|class|const|let|var)\s`),
		".ts":    regexp.MustCompile(`^(export\s+)?(async\s+)?(function|class|interface|type|const|let|enum)\s`),
		".tsx":   regexp.MustCompile(`^(export\s+)?(async\s+)?(function|class|interface|type|const|let|enum)\s`),
		".jsx":   regexp.MustCompile(`^(export\s+)?(async\s+)?(function|class|const)\s`),
		".java":  regexp.MustCompile(`^\s*(public|private|protected)?\s*(static\s+)?(final\s+)?(class|interface|enum|[\w<>\[\]]+\s+\w+\s*\()`),
		".c":     regexp.MustCompile(`^[A-Za-z_][\w \*]*\s+\**\w+\s*\([^;]*$`),
		".cpp":   regexp.MustCompile(`^[A-Za-z_][\w :\*&]*\s+\**\w+\s*\([^;]*$`),
		".h":     regexp.MustCompile(`^(typedef|struct|enum|class)\s|^[A-Za-z_][\w \*]*\s+\**\w+\s*\([^;]*$`),
		".rb":    regexp.MustCompile(`^\s*(def|class|module)\s`),
		".sh":    regexp.MustCompile(`^[A-Za-z_]\w*\s*\(\)\s*\{`),
		".swift": regexp.MustCompile(`^\s*(public\s+|private\s+)?(func|class|struct|enum|protocol|extension)\s`),
		".kt":    regexp.MustCompile(`^\s*(public\s+|private\s+|internal\s+)?(fun|class|object|interface)\s`),
	}
}

// ---------------------------------------------------------------- json / misc

func biJSONKeys(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	data := fromFilesOrStdin(r, args, stdin)
	if data == nil {
		return Result{ExitCode: 1, Err: "jsonkeys: no input"}
	}
	keys, err := topLevelKeys(data)
	if err != nil {
		return Result{ExitCode: 2, Err: "jsonkeys: " + err.Error()}
	}
	for _, k := range keys {
		out.WriteString(k + "\n")
	}
	return Result{}
}

func biSeq(_ context.Context, _ *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	start, end, step := 1, 1, 1
	switch len(args) {
	case 1:
		end, _ = strconv.Atoi(args[0])
	case 2:
		start, _ = strconv.Atoi(args[0])
		end, _ = strconv.Atoi(args[1])
	default:
		if len(args) >= 3 {
			start, _ = strconv.Atoi(args[0])
			step, _ = strconv.Atoi(args[1])
			end, _ = strconv.Atoi(args[2])
		}
	}
	if step == 0 {
		return Result{ExitCode: 2, Err: "seq: step cannot be zero"}
	}
	if step > 0 {
		for i := start; i <= end; i += step {
			fmt.Fprintf(out, "%d\n", i)
		}
	} else {
		for i := start; i >= end; i += step {
			fmt.Fprintf(out, "%d\n", i)
		}
	}
	return Result{}
}

func biRev(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	data := fromFilesOrStdin(r, args, stdin)
	if data == nil {
		return Result{ExitCode: 1, Err: "rev: no input"}
	}
	for _, l := range splitLines(data) {
		rs := []rune(l)
		for i, j := 0, len(rs)-1; i < j; i, j = i+1, j-1 {
			rs[i], rs[j] = rs[j], rs[i]
		}
		out.WriteString(string(rs) + "\n")
	}
	return Result{}
}

func biUniq(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	count, rest := hasFlag(args, "c")
	data := fromFilesOrStdin(r, rest, stdin)
	if data == nil {
		return Result{ExitCode: 1, Err: "uniq: no input"}
	}
	lines := splitLines(data)
	prev := ""
	run := 0
	flush := func() {
		if run == 0 {
			return
		}
		if count {
			fmt.Fprintf(out, "%7d %s\n", run, prev)
		} else {
			out.WriteString(prev + "\n")
		}
	}
	for _, l := range lines {
		if l == prev {
			run++
			continue
		}
		flush()
		prev, run = l, 1
	}
	flush()
	return Result{}
}

func biTr(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	// [v0.3.14] POSIX tr modes. The builtin used to read args[0]/args[1] as
	// FROM/TO unconditionally, so `tr -d l` translated the set "-d" (no 'l'
	// or 'd' in "hello" → output unchanged) and `tr -s ab` translated "-s".
	// -d, -s, -c/-C and their long forms are real modes now; unknown flags
	// are rejected (builtinHandles routes them to the external binary).
	var del, squeeze, complement bool
	var ops []string
	for _, a := range args {
		switch {
		case a == "--delete":
			del = true
		case a == "--squeeze-repeats":
			squeeze = true
		case a == "--complement":
			complement = true
		case len(a) > 1 && a[0] == '-' && !strings.HasPrefix(a, "--"):
			for _, c := range a[1:] {
				switch c {
				case 'd':
					del = true
				case 's':
					squeeze = true
				case 'c', 'C':
					complement = true
				default:
					return Result{ExitCode: 1, Err: fmt.Sprintf("tr: invalid option -- '%c'", c)}
				}
			}
		default:
			ops = append(ops, a)
		}
	}
	if len(ops) < 1 {
		return Result{ExitCode: 1, Err: "tr: missing operand"}
	}
	// How many leading operands are SETs: translate takes two, single-set
	// modes (-d, bare -s) take one. Anything beyond that keeps the legacy
	// samsh extension of naming input files.
	sets := 2
	if (del || squeeze) && len(ops) < 2 {
		sets = 1
	}
	if len(ops) < sets {
		return Result{ExitCode: 1, Err: "tr: missing operand"}
	}
	data := fromFilesOrStdin(r, ops[sets:], stdin)
	if data == nil {
		return Result{ExitCode: 1, Err: "tr: no input"}
	}
	// [v0.3.8] tr must decode C escapes: `tr " " "\n"` used to map space to a
	// literal backslash-n, turning `echo a b | tr ' ' '\n'` into one line
	// "a\\nb" — an agent piping that into a loop got one bogus item.
	// [v0.3.13] POSIX SET syntax: ranges and classes. `tr a-z A-Z` used to
	// translate only 'a' because the set was read as the literal runes
	// a, '-', z — `echo abc | tr a-z A-Z` returned "Abc".
	set1 := expandTrSet(ops[0])
	var set2 []rune
	if len(ops) >= 2 {
		set2 = expandTrSet(ops[1])
	}
	inSet1 := make(map[rune]bool, len(set1))
	for _, c := range set1 {
		inSet1[c] = true
	}

	var sb strings.Builder
	switch {
	case del:
		// tr -d SET: delete every rune in SET (-c: every rune NOT in SET).
		// With -s too, GNU deletes SET1 first, then squeezes SET2 (SET1
		// when no second operand was given).
		for _, c := range string(data) {
			// keep runes outside SET1, or — with -c — runes inside SET1
			if inSet1[c] == complement {
				sb.WriteRune(c)
			}
		}
		if squeeze && len(ops) >= 2 {
			sq := squeezeSet(set2)
			out.WriteString(squeezeRuns(sb.String(), sq))
			return Result{}
		}
		out.WriteString(sb.String())
		return Result{}
	case squeeze:
		// tr -s SET: collapse runs of SET runes to one. With two operands
		// GNU translates first, then squeezes SET2.
		if len(ops) >= 2 {
			translated := translateRunes(string(data), set1, set2, complement)
			out.WriteString(squeezeRuns(translated, squeezeSet(set2)))
		} else {
			out.WriteString(squeezeRuns(string(data), squeezeSet(set1)))
		}
		return Result{}
	default:
		out.WriteString(translateRunes(string(data), set1, set2, complement))
	}
	return Result{}
}

// translateRunes maps runes of s from set1 onto set2 (GNU rules: a shorter
// TO repeats its last rune; with --complement runes NOT in set1 map to the
// last rune of set2 while set1 runes pass through unchanged).
func translateRunes(s string, set1, set2 []rune, complement bool) string {
	if len(set2) == 0 {
		return s
	}
	m := make(map[rune]rune, len(set1))
	for i, c := range set1 {
		if i < len(set2) {
			m[c] = set2[i]
		} else {
			m[c] = set2[len(set2)-1]
		}
	}
	last := set2[len(set2)-1]
	var sb strings.Builder
	for _, c := range s {
		if complement {
			if _, ok := m[c]; ok {
				sb.WriteRune(c)
			} else {
				sb.WriteRune(last)
			}
			continue
		}
		if rep, ok := m[c]; ok {
			sb.WriteRune(rep)
		} else {
			sb.WriteRune(c)
		}
	}
	return sb.String()
}

// squeezeSet builds the set of runes whose runs collapse under -s.
func squeezeSet(set []rune) map[rune]bool {
	m := make(map[rune]bool, len(set))
	for _, c := range set {
		m[c] = true
	}
	return m
}

// squeezeRuns collapses each run of a rune in sq to a single occurrence.
func squeezeRuns(s string, sq map[rune]bool) string {
	var sb strings.Builder
	var prev rune
	first := true
	for _, c := range s {
		if !first && c == prev && sq[c] {
			continue
		}
		sb.WriteRune(c)
		prev = c
		first = false
	}
	return sb.String()
}

// expandTrSet expands POSIX tr SET syntax on top of the C escapes
// decodeEscapes already handles: `a-z`/`0-9`/`A-Z` ranges and `[:class:]`
// names (alpha digit alnum upper lower space blank punct print graph cntrl
// xdigit). A trailing or escaped '-' stays literal, exactly as in GNU tr.
func expandTrSet(s string) []rune {
	rs := decodeEscapes(s)
	var out []rune
	for i := 0; i < len(rs); i++ {
		// [:class:]
		if rs[i] == '[' && i+1 < len(rs) && rs[i+1] == ':' {
			for j := i + 2; j+1 < len(rs); j++ {
				if rs[j] == ':' && rs[j+1] == ']' {
					if cls := trClassRunes(string(rs[i+2 : j])); len(cls) > 0 {
						out = append(out, cls...)
						i = j + 1
					}
					break
				}
			}
			continue
		}
		// range: a-z (a trailing '-' is literal)
		if i+2 < len(rs) && rs[i+1] == '-' && rs[i] <= rs[i+2] {
			for c := rs[i]; c <= rs[i+2]; c++ {
				out = append(out, c)
			}
			i += 2
			continue
		}
		out = append(out, rs[i])
	}
	return out
}

// trClassRunes returns the rune set for a POSIX character class name, or nil
// when the name is not recognised (the set is then treated literally).
func trClassRunes(name string) []rune {
	var out []rune
	addRange := func(lo, hi rune) {
		for c := lo; c <= hi; c++ {
			out = append(out, c)
		}
	}
	switch name {
	case "alpha":
		addRange('a', 'z')
		addRange('A', 'Z')
	case "digit":
		addRange('0', '9')
	case "alnum":
		addRange('a', 'z')
		addRange('A', 'Z')
		addRange('0', '9')
	case "upper":
		addRange('A', 'Z')
	case "lower":
		addRange('a', 'z')
	case "space":
		out = append(out, ' ', '\t', '\n', '\r', '\v', '\f')
	case "blank":
		out = append(out, ' ', '\t')
	case "punct":
		addRange('!', '/') // ! " # $ % & ' ( ) * + , - . /
		addRange(':', '@') // : ; < = > ? @
		addRange('[', '`') // [ \ ] ^ _ `
		addRange('{', '~') // { | } ~
	case "print":
		addRange(' ', '~')
	case "graph":
		addRange('!', '~')
	case "cntrl":
		addRange(0, 0x1f)
		out = append(out, 0x7f)
	case "xdigit":
		addRange('0', '9')
		addRange('a', 'f')
		addRange('A', 'F')
	default:
		return nil
	}
	return out
}

func biCut(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	delim := "\t"
	fields := "1"
	var paths []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-d" || a == "--delimiter":
			if i+1 < len(args) {
				delim = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "-d") && len(a) > 2:
			// [v0.3.8] `cut -d" " -f2` arrives as the single token "-d " —
			// the old parser only understood the separate form, so every
			// attached `-dX` fell through to "paths" and cut exited 1.
			delim = a[2:]
			if delim == "--output-delimiter" {
				//
			}
		case a == "-f" || a == "--fields":
			if i+1 < len(args) {
				fields = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "-f") && len(a) > 2:
			fields = a[2:]
		default:
			paths = append(paths, a)
		}
	}
	want := map[int]bool{}
	for _, part := range strings.Split(fields, ",") {
		part = strings.TrimSpace(part)
		if a, b, ok := strings.Cut(part, "-"); ok {
			s, _ := strconv.Atoi(a)
			e, _ := strconv.Atoi(b)
			if s == 0 {
				s = 1
			}
			for k := s; k <= e; k++ {
				want[k] = true
			}
			continue
		}
		if n, err := strconv.Atoi(part); err == nil {
			want[n] = true
		}
	}
	data := fromFilesOrStdin(r, paths, stdin)
	if data == nil {
		return Result{ExitCode: 1, Err: "cut: no input"}
	}
	for _, l := range splitLines(data) {
		parts := strings.Split(l, delim)
		var picked []string
		for i, p := range parts {
			if want[i+1] {
				picked = append(picked, p)
			}
		}
		out.WriteString(strings.Join(picked, delim) + "\n")
	}
	return Result{}
}

func biSortWords(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	numeric, rest := hasFlag(args, "n")
	reverse, rest := hasFlag(rest, "r")
	data := fromFilesOrStdin(r, rest, stdin)
	if data == nil {
		return Result{ExitCode: 1, Err: "sort: no input"}
	}
	lines := splitLines(data)
	if numeric {
		sort.SliceStable(lines, func(i, j int) bool {
			a, _ := strconv.ParseFloat(strings.TrimSpace(lines[i]), 64)
			b, _ := strconv.ParseFloat(strings.TrimSpace(lines[j]), 64)
			return a < b
		})
	} else {
		sort.Strings(lines)
	}
	if reverse {
		for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
			lines[i], lines[j] = lines[j], lines[i]
		}
	}
	for _, l := range lines {
		out.WriteString(l + "\n")
	}
	return Result{}
}

func biRepeat(_ context.Context, _ *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	if len(args) < 2 {
		return Result{ExitCode: 1, Err: "repeat: usage: repeat N TEXT"}
	}
	n, err := strconv.Atoi(args[0])
	if err != nil || n < 0 {
		return Result{ExitCode: 2, Err: "repeat: bad count"}
	}
	for i := 0; i < n; i++ {
		out.WriteString(strings.Join(args[1:], " ") + "\n")
	}
	return Result{}
}

func biLen(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	data := fromFilesOrStdin(r, args, stdin)
	if data == nil {
		return Result{ExitCode: 1, Err: "len: no input"}
	}
	fmt.Fprintf(out, "%d\n", len(data))
	return Result{}
}

func biSum(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	data := fromFilesOrStdin(r, args, stdin)
	if data == nil {
		return Result{ExitCode: 1, Err: "sum: no input"}
	}
	total := 0.0
	for _, f := range strings.Fields(string(data)) {
		if v, err := strconv.ParseFloat(f, 64); err == nil {
			total += v
		}
	}
	fmt.Fprintf(out, "%g\n", total)
	return Result{}
}

// ---------------------------------------------------------------- helpers

func fromFilesOrStdin(r *Runner, paths []string, stdin *bytes.Buffer) []byte {
	if len(paths) == 0 {
		if stdin == nil {
			return nil
		}
		return stdin.Bytes()
	}
	if paths[0] == "-" {
		if stdin == nil {
			return nil
		}
		return stdin.Bytes()
	}
	data, err := r.CachedFile(paths[0])
	if err != nil {
		return nil
	}
	return data
}

func splitLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	s := string(data)
	s = strings.TrimSuffix(s, "\n")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// execLookPath is a thin indirection so tests can stub it.
var execLookPath = lookPath

func lookPath(name string) (string, error) {
	return exec.LookPath(name)
}

func biCopyTo(dst *bytes.Buffer, src io.Reader) {
	io.Copy(dst, src)
}

// decodeEscapes turns the C escapes tr/grep understand into real runes.
func decodeEscapes(s string) []rune {
	var out []rune
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		if rs[i] == '\\' && i+1 < len(rs) {
			switch rs[i+1] {
			case 'n':
				out = append(out, '\n')
				i++
				continue
			case 't':
				out = append(out, '\t')
				i++
				continue
			case 'r':
				out = append(out, '\r')
				i++
				continue
			case 'a':
				out = append(out, '\a')
				i++
				continue
			case 'b':
				out = append(out, '\b')
				i++
				continue
			case 'f':
				out = append(out, '\f')
				i++
				continue
			case 'v':
				out = append(out, '\v')
				i++
				continue
			case 'e': // ESC, as in GNU echo/tr
				out = append(out, 0x1b)
				i++
				continue
			case '\\':
				out = append(out, '\\')
				i++
				continue
			case '0':
				out = append(out, 0)
				i++
				continue
			}
		}
		out = append(out, rs[i])
	}
	return out
}

// lsOne renders one path the way `ls` would (used for multi-arg listings).
func lsOne(r *Runner, target string, long, all, byTime, reverse bool, out *bytes.Buffer) Result {
	abs, err := r.fence(target)
	if err != nil {
		// [v0.3.14] Same GNU-parity rule as biLs: a missing target is
		// exit 2 with the "cannot access" wording even when the raw
		// path also trips the fence.
		if _, serr := os.Stat(target); serr != nil {
			return Result{ExitCode: 2, Err: "ls: cannot access '" + target + "'",
				Stderr: "ls: cannot access '" + target + "': No such file or directory\n"}
		}
		return Result{ExitCode: 1, Err: err.Error()}
	}
	info, err := os.Stat(abs)
	if err != nil {
		// [v0.3.14] GNU prints "cannot access" on stderr; this used to go
		// into the stdout buffer, so `ls a /nope` mixed the message into
		// the listing where bash keeps the streams apart.
		return Result{ExitCode: 2, Err: "ls: " + err.Error(),
			Stderr: "ls: cannot access '" + target + "': No such file or directory\n"}
	}
	if !info.IsDir() {
		if long {
			ow, gr := fileOwnerGroup(info)
			fmt.Fprintf(out, "%s %d %s %s %d %s %s\n",
				info.Mode().String(), 1, ow, gr, info.Size(),
				info.ModTime().Format("Jan _2 15:04"), target)
			return Result{}
		}
		out.WriteString(target + "\n")
		return Result{}
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return Result{ExitCode: 1, Err: err.Error()}
	}
	var names []string
	for _, e := range entries {
		if !all && strings.HasPrefix(e.Name(), ".") {
			continue
		}
		names = append(names, e.Name())
	}
	if all {
		names = append([]string{".", ".."}, names...)
	}
	sort.Strings(names)
	if reverse {
		for i, j := 0, len(names)-1; i < j; i, j = i+1, j-1 {
			names[i], names[j] = names[j], names[i]
		}
	}
	for _, n := range names {
		p := filepath.Join(abs, n)
		fi, e := os.Stat(p)
		if e != nil {
			continue
		}
		if long {
			ow, gr := fileOwnerGroup(fi)
			fmt.Fprintf(out, "%s %d %s %s %d %s %s\n",
				fi.Mode().String(), 1, ow, gr, fi.Size(),
				fi.ModTime().Format("Jan _2 15:04"), n)
			continue
		}
		out.WriteString(n + "\n")
	}
	return Result{}
}

// biExport sets (and exports) a shell variable: `export NAME=value`.
// [v0.3.8] `export` did not exist at all — `export SAM_TEST=1; echo $SAM_TEST`
// printed an empty line, which breaks every "set an env var, then run a tool"
// instruction an agent writes.
func biExport(ctx context.Context, _ *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	vc := vcOf(ctx)
	for _, a := range args {
		if n, v, ok := isAssignment(a); ok {
			if vc != nil {
				if vc.vars == nil {
					vc.vars = map[string]string{}
				}
				vc.vars[n] = v
			}
			_ = os.Setenv(n, v) // exported: child processes must see it
			continue
		}
		if a == "" {
			continue
		}
		if vc != nil && vc.vars != nil {
			if v, ok := vc.vars[a]; ok {
				_ = os.Setenv(a, v)
				continue
			}
		}
		if v, ok := os.LookupEnv(a); ok {
			fmt.Fprintf(out, "export %s=\"%s\"\n", a, v)
		}
	}
	return Result{}
}

// biUnset removes a variable from the session store and the environment.
func biUnset(ctx context.Context, _ *Runner, args []string, _ *bytes.Buffer, _ *bytes.Buffer) Result {
	vc := vcOf(ctx)
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		if vc != nil && vc.vars != nil {
			delete(vc.vars, a)
		}
		_ = os.Unsetenv(a)
	}
	return Result{}
}

// posixBase / posixDir implement the POSIX string rules (only `/` separates),
// so `dirname /a/b/c.txt` is "/a/b" on every platform.
func posixBase(p string) string {
	if p == "" {
		return "."
	}
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" {
		return "/"
	}
	if i := strings.LastIndexByte(trimmed, '/'); i >= 0 {
		return trimmed[i+1:]
	}
	return trimmed
}

func posixDir(p string) string {
	if p == "" {
		return "."
	}
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" {
		return "/"
	}
	i := strings.LastIndexByte(trimmed, '/')
	if i < 0 {
		return "."
	}
	if i == 0 {
		return "/"
	}
	return trimmed[:i]
}
