package samshcore

// portable.go —— 跨平台可移植层。
//
// 为什么需要它（真机踩坑，不是推测）：
//   - Windows 上根本没有 `[`、`test`、`find`(GNU)、`sha256sum`、`md5sum`、`sed`。
//     其中 `find` 最危险：PATH 里能命中 C:\Windows\System32\find.exe，那是
//     "在文件里搜字符串"的 FIND，`find . -name "*.go"` 会输出
//     "FIND: 参数格式不正确" 或者去搜索文件名里的字面文本，agent 拿到的是垃圾。
//   - macOS 上是 BSD 变体：`sed -i 's/a/b/' f` 直接报
//     "sed: 1: ...: invalid command code"，`sha256sum`/`md5sum` 不存在
//     （只有 shasum -a 256）。
//
// 策略：这些命令按 POSIX/GNU 语义内置实现，三平台行为完全一致；内置覆盖不到
// 的复杂用法（`find -exec`、`sed` 的 `a/i/c` 等）继续交系统命令，Windows 上
// 则给出明确报错而不是静默错结果。

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------- test

// biTest implements POSIX `test` / `[`. Agents write `[ -f x ] && …` in nearly
// every task; on Windows that used to be "not recognized as an internal or
// external command" and the whole `&&` chain silently died.
func biTest(_ context.Context, r *Runner, args []string, _ *bytes.Buffer, _ *bytes.Buffer) Result {
	if len(args) > 0 && args[len(args)-1] == "]" {
		args = args[:len(args)-1]
	}
	ok, err := evalTest(r, args)
	if err != nil {
		return Result{ExitCode: 2, Stderr: "test: " + err.Error() + "\n", Err: err.Error()}
	}
	if !ok {
		return Result{ExitCode: 1}
	}
	return Result{}
}

func evalTest(r *Runner, a []string) (bool, error) {
	// 去掉前置 `!`（可多次，POSIX 只允许一次，这里宽松处理）
	neg := false
	for len(a) > 0 && a[0] == "!" {
		neg = !neg
		a = a[1:]
	}
	res, err := evalTestExpr(r, a)
	if err != nil {
		return false, err
	}
	if neg {
		return !res, nil
	}
	return res, nil
}

func evalTestExpr(r *Runner, a []string) (bool, error) {
	switch len(a) {
	case 0:
		return false, nil
	case 1:
		return a[0] != "", nil
	case 2:
		switch a[0] {
		case "-e", "-a":
			return testExists(r, a[1])
		case "-f":
			return testStat(r, a[1], func(fi os.FileInfo) bool { return fi.Mode().IsRegular() }), nil
		case "-d":
			return testStat(r, a[1], func(fi os.FileInfo) bool { return fi.IsDir() }), nil
		case "-L", "-h":
			return testSymlink(r, a[1]), nil
		case "-s":
			return testStat(r, a[1], func(fi os.FileInfo) bool { return fi.Size() > 0 }), nil
		case "-r":
			_, err := os.Open(r.resolve(a[1]))
			return err == nil, nil
		case "-w":
			p := r.resolve(a[1])
			f, err := os.OpenFile(p, os.O_WRONLY, 0)
			if err != nil {
				return false, nil
			}
			_ = f.Close()
			return true, nil
		case "-x":
			return testExecutable(r, a[1]), nil
		case "-z":
			return a[1] == "", nil
		case "-n":
			return a[1] != "", nil
		}
		return false, fmt.Errorf("unknown unary operator %q", a[0])
	case 3:
		// `A op B`
		x, op, y := a[0], a[1], a[2]
		switch op {
		case "=", "==":
			return x == y, nil
		case "!=":
			return x != y, nil
		case "<":
			return x < y, nil
		case ">":
			return x > y, nil
		case "-eq", "-ne", "-lt", "-le", "-gt", "-ge":
			xi, e1 := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
			yi, e2 := strconv.ParseInt(strings.TrimSpace(y), 10, 64)
			if e1 != nil || e2 != nil {
				return false, fmt.Errorf("integer expression expected: %s %s %s", x, op, y)
			}
			switch op {
			case "-eq":
				return xi == yi, nil
			case "-ne":
				return xi != yi, nil
			case "-lt":
				return xi < yi, nil
			case "-le":
				return xi <= yi, nil
			case "-gt":
				return xi > yi, nil
			default:
				return xi >= yi, nil
			}
		}
		// `-a`/`-o` 组合，或 `! A`
		if op == "-a" || op == "-o" {
			l, err := evalTestExpr(r, []string{x})
			if err != nil {
				return false, err
			}
			rr, err := evalTestExpr(r, []string{y})
			if err != nil {
				return false, err
			}
			if op == "-a" {
				return l && rr, nil
			}
			return l || rr, nil
		}
		return false, fmt.Errorf("unknown binary operator %q", op)
	}
	// 多参数：按 `-a` 拆开递归（`-o` 优先级更低，先按 `-o` 切成若干组）
	for i, t := range a {
		if t == "-o" {
			l, err := evalTestExpr(r, a[:i])
			if err != nil {
				return false, err
			}
			if l {
				return true, nil
			}
			return evalTest(r, a[i+1:])
		}
	}
	for i, t := range a {
		if t == "-a" {
			l, err := evalTestExpr(r, a[:i])
			if err != nil {
				return false, err
			}
			if !l {
				return false, nil
			}
			return evalTest(r, a[i+1:])
		}
	}
	return false, fmt.Errorf("too many arguments")
}

func testStat(r *Runner, p string, pred func(os.FileInfo) bool) bool {
	fi, err := os.Stat(r.resolve(p))
	return err == nil && pred(fi)
}

func testExists(r *Runner, p string) (bool, error) {
	p = r.resolve(p)
	if _, err := os.Lstat(p); err == nil {
		return true, nil
	}
	if _, err := os.Stat(p); err == nil {
		return true, nil
	}
	return false, nil
}

func testSymlink(r *Runner, p string) bool {
	fi, err := os.Lstat(r.resolve(p))
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

func testExecutable(r *Runner, p string) bool {
	fi, err := os.Stat(r.resolve(p))
	if err != nil {
		return false
	}
	if isWindows() {
		// Windows 没有 x 位：文件存在即视为可执行，扩展名在 PATHEXT 里更准
		ext := strings.ToUpper(filepath.Ext(p))
		switch ext {
		case ".EXE", ".BAT", ".CMD", ".COM", ".PS1":
			return true
		}
		return false
	}
	return fi.Mode()&0o111 != 0
}

// ----------------------------------------------------------------------- find

// biFindGNU implements the GNU predicate subset agents actually use, so
// `find . -name '*.go' -type f` behaves identically on Windows, macOS and
// Linux. Anything outside the subset is reported (never silently wrong).
type findOpts struct {
	roots     []string
	maxDepth  int // -1 = unlimited
	minDepth  int
	names     []findPat
	types     []byte // 'f' 'd' 'l'
	print0    bool
	printNil  bool
	quiet     bool
	fileOnly  bool
	dirOnly   bool
	pathPats  []findPat
	sizeNone  bool
	extraNote []string
}

type findPat struct {
	pat     string
	icase   bool
	whole   bool
	negated bool
}

func biFindGNU(_ context.Context, r *Runner, args []string, _ *bytes.Buffer, out *bytes.Buffer) Result {
	o := findOpts{maxDepth: -1, minDepth: 0}
	i := 0
	// 前导路径（GNU 允许省略，默认 "."）
	for i < len(args) && !strings.HasPrefix(args[i], "-") && args[i] != "!" && args[i] != "(" {
		o.roots = append(o.roots, args[i])
		i++
	}
	if len(o.roots) == 0 {
		o.roots = []string{"."}
	}
	for i < len(args) {
		a := args[i]
		i++
		switch a {
		case "-maxdepth":
			if i < len(args) {
				if n, err := strconv.Atoi(args[i]); err == nil {
					o.maxDepth = n
				}
				i++
			}
		case "-mindepth":
			if i < len(args) {
				if n, err := strconv.Atoi(args[i]); err == nil {
					o.minDepth = n
				}
				i++
			}
		case "-name", "-iname", "-path", "-ipath":
			if i >= len(args) {
				return Result{ExitCode: 1, Stderr: "find: missing argument to `" + a + "'\n"}
			}
			p := findPat{pat: args[i], icase: a == "-iname" || a == "-ipath", whole: a == "-path" || a == "-ipath"}
			i++
			if a == "-name" || a == "-iname" {
				o.names = append(o.names, p)
			} else {
				o.pathPats = append(o.pathPats, p)
			}
		case "-type":
			if i < len(args) {
				if len(args[i]) > 0 {
					o.types = append(o.types, args[i][0])
				}
				i++
			}
		case "-print":
			// 默认已打印
		case "-print0":
			o.print0 = true
		case "-not", "!":
			// 否定作用于紧随其后的谓词：转成 negated 标记（只对下一条生效）
			if i < len(args) {
				next := args[i]
				i++
				switch next {
				case "-name", "-iname":
					if i < len(args) {
						o.names = append(o.names, findPat{pat: args[i], icase: next == "-iname", negated: true})
						i++
					}
				case "-type":
					if i < len(args) && len(args[i]) > 0 {
						o.types = append(o.types, args[i][0]|0x80) // 高位置 1 表示否定
						i++
					}
				default:
					o.extraNote = append(o.extraNote, next)
				}
			}
		case "-a", "-and":
			// 谓词之间默认就是 AND
		case "-o", "-or", "-exec", "-execdir", "-delete", "-size", "-mtime",
			"-mmin", "-newer", "-perm", "-user", "-group", "-printf", "-regex":
			return Result{ExitCode: 2,
				Stderr: "find: `" + a + "' 需要系统 find（本内置只支持 -name/-iname/-path/-type/-maxdepth/-mindepth/-print0）\n",
				Err:    "unsupported find predicate " + a}
		default:
			if strings.HasPrefix(a, "-") {
				return Result{ExitCode: 2, Stderr: "find: unknown predicate `" + a + "'\n",
					Err: "unknown find predicate " + a}
			}
		}
	}

	matches := func(rel, name string, isDir bool) bool {
		for _, t := range o.types {
			neg := t&0x80 != 0
			want := byte(t &^ 0x80)
			var hit bool
			switch want {
			case 'f':
				hit = !isDir
			case 'd':
				hit = isDir
			case 'l':
				hit = false
			}
			if hit == neg {
				return false
			}
		}
		for _, p := range o.names {
			hit := findMatch(p, name)
			if p.negated {
				hit = !hit
			}
			if !hit {
				return false
			}
		}
		for _, p := range o.pathPats {
			if !findMatch(p, rel) {
				return false
			}
		}
		return true
	}

	code := 0
	n := 0
	emit := func(p string) {
		if o.print0 {
			out.WriteString(p)
			out.WriteByte(0)
		} else {
			out.WriteString(p + "\n")
		}
		n++
	}
	for _, root := range o.roots {
		abs := r.resolve(root)
		if _, err := os.Lstat(abs); err != nil {
			fmt.Fprintf(out, "find: '%s': No such file or directory\n", root)
			code = 1
			continue
		}
		// GNU 打印路径时保留调用者写法（./x 而不是 /abs/x）
		walkPrefix := strings.TrimSuffix(root, "/")
		if walkPrefix == "" {
			walkPrefix = "/"
		}
		base := abs
		err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			relp, e := filepath.Rel(base, p)
			if e != nil {
				return nil
			}
			depth := 0
			if relp != "." {
				depth = len(strings.Split(filepath.ToSlash(relp), "/"))
			}
			isDir := d.IsDir()
			disp := walkPrefix
			if relp != "." {
				if strings.HasSuffix(disp, "/") {
					disp += filepath.ToSlash(relp)
				} else {
					disp += "/" + filepath.ToSlash(relp)
				}
			}
			if depth > o.maxDepth && o.maxDepth >= 0 {
				if isDir {
					return filepath.SkipDir
				}
				return nil
			}
			if depth >= o.minDepth && matches(disp, d.Name(), isDir) && !(depth == 0 && len(o.names) > 0 && !matches(disp, d.Name(), isDir)) {
				emit(disp)
			}
			return nil
		})
		if err != nil {
			fmt.Fprintf(out, "find: %v\n", err)
			code = 1
		}
	}
	if n == 0 && code == 0 {
		code = 0 // GNU find 无匹配也是 0
	}
	return Result{ExitCode: code}
}

func findMatch(p findPat, s string) bool {
	pat, str := p.pat, s
	if p.icase {
		pat, str = strings.ToLower(pat), strings.ToLower(str)
	}
	if p.whole {
		return shellGlobMatch(pat, str)
	}
	ok, err := filepath.Match(pat, str)
	return err == nil && ok
}

// findSupported reports whether the args stay inside the built-in subset, so
// the dispatcher knows it can answer without a system find (Windows has none,
// and its find.exe is a completely different program).
func findSupported(args []string) bool {
	for i, a := range args {
		switch a {
		case "-name", "-iname", "-path", "-ipath", "-type", "-maxdepth",
			"-mindepth", "-print", "-print0", "-not", "!", "-a", "-and":
		default:
			if strings.HasPrefix(a, "-") && !isNumericArg(a) {
				return false
			}
		}
		_ = i
	}
	return true
}

func isNumericArg(s string) bool {
	if s == "" {
		return false
	}
	_, err := strconv.Atoi(s)
	return err == nil
}

// ------------------------------------------------------------------ checksums

// biSha256Sum / biMd5Sum / biShasum: Windows has none of them and macOS has
// only `shasum`. Agents verify releases with `sha256sum -c`-style pipelines, so
// these must exist everywhere with identical output.
func biSha256Sum(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	return checksumCmd(r, args, stdin, out, "sha256")
}

func biMd5Sum(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	return checksumCmd(r, args, stdin, out, "md5")
}

// biShasum handles `shasum -a 256 file` / `-a 1`.
func biShasum(ctx context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	algo := "sha256"
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-a" && i+1 < len(args):
			algo = args[i+1]
			i++
		case strings.HasPrefix(a, "-a") && len(a) > 2:
			algo = a[2:]
		case a == "-b" || a == "-t" || a == "--binary" || a == "--text":
			// 忽略
		default:
			rest = append(rest, a)
		}
	}
	if algo == "1" || algo == "md5" {
		return biMd5Sum(ctx, r, rest, stdin, out)
	}
	return checksumCmd(r, rest, stdin, out, "sha256")
}

func checksumCmd(r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer, algo string) Result {
	check := false
	var files []string
	for _, a := range args {
		if a == "-c" || a == "--check" {
			check = true
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			continue
		}
		files = append(files, a)
	}
	sum := func(data []byte) string {
		if algo == "md5" {
			s := md5.Sum(data)
			return hex.EncodeToString(s[:])
		}
		s := sha256.Sum256(data)
		return hex.EncodeToString(s[:])
	}
	if check {
		// 读清单文件（或 stdin），逐行校验
		var listing []byte
		if len(files) > 0 {
			data, err := r.ReadFile(files[0])
			if err != nil {
				return Result{ExitCode: 1, Stderr: "sha256sum: " + files[0] + ": No such file or directory\n"}
			}
			listing = data
		} else if stdin != nil {
			listing = stdin.Bytes()
		}
		bad := 0
		for _, line := range strings.Split(strings.TrimRight(string(listing), "\n"), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			f := strings.Fields(line)
			if len(f) < 2 {
				continue
			}
			want := f[0]
			name := strings.TrimPrefix(strings.Join(f[1:], " "), "*")
			data, err := r.ReadFile(name)
			if err != nil {
				fmt.Fprintf(out, "%s: FAILED open or read\n", name)
				bad++
				continue
			}
			if got := sum(data); got == strings.ToLower(want) {
				fmt.Fprintf(out, "%s: OK\n", name)
			} else {
				fmt.Fprintf(out, "%s: FAILED\n", name)
				bad++
			}
		}
		if bad > 0 {
			return Result{ExitCode: 1}
		}
		return Result{}
	}
	code := 0
	if len(files) == 0 {
		var data []byte
		if stdin != nil {
			data = stdin.Bytes()
		}
		fmt.Fprintf(out, "%s  -\n", sum(data))
		return Result{}
	}
	for _, f := range files {
		data, err := r.ReadFile(f)
		if err != nil {
			fmt.Fprintf(out, "sha256sum: %s: No such file or directory\n", f)
			code = 1
			continue
		}
		fmt.Fprintf(out, "%s  %s\n", sum(data), f)
	}
	return Result{ExitCode: code}
}

// biFindDispatch routes GNU-style find to the portable implementation and the
// fd-style `find PATTERN` shorthand to the cached tree walker.
func biFindDispatch(ctx context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			return biFindGNU(ctx, r, args, stdin, out)
		}
	}
	return biFd(ctx, r, args, stdin, out)
}

// biPs gives Windows a `ps -ef`-shaped listing (tasklist), because the real
// instructor-level need is `ps -ef | grep <name>` and cmd has nothing at all.
// On POSIX hosts the builtin steps aside for the system ps.
func biPs(ctx context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	if !isWindows() {
		return Result{ExitCode: 127, Stderr: "ps: 内置仅用于 Windows\n", Err: "not handled"}
	}
	_ = ctx
	_ = r
	res, code, stderr, err := runExternalCapture("tasklist", []string{"/FO", "CSV", "/NH"}, stdin)
	if err != nil || code != 0 {
		_ = stderr
		return Result{ExitCode: 1, Stderr: "ps: tasklist failed\n"}
	}
	out.WriteString("  PID  CMD\n")
	for _, line := range strings.Split(strings.TrimRight(string(res), "\r\n"), "\n") {
		line = strings.TrimSpace(strings.Trim(line, "\r"))
		if line == "" {
			continue
		}
		f := strings.Split(line, `","`)
		if len(f) < 2 {
			continue
		}
		name := strings.Trim(f[0], `"`)
		pid := strings.Trim(f[1], `"`)
		fmt.Fprintf(out, "%5s  %s\n", pid, name)
	}
	return Result{}
}

// runExternalCapture is the small helper biPs needs: run a program, return its
// combined stdout. Kept here so portable.go has no dependency on exec.go guts.
func runExternalCapture(name string, args []string, stdin *bytes.Buffer) ([]byte, int, string, error) {
	cmd := exec.Command(name, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin.Bytes())
	}
	var out bytes.Buffer
	var errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			return nil, 1, errb.String(), err
		}
	}
	return out.Bytes(), code, errb.String(), nil
}

// ------------------------------------------------------------------ 其它缺口

// biChmod: Windows 没有权限位，agent 却天天写 `chmod +x script.sh`。
// POSIX 上照常改权限，Windows 上成功返回（它本来就不需要 x 位）。
func biChmod(_ context.Context, r *Runner, args []string, _ *bytes.Buffer, _ *bytes.Buffer) Result {
	recursive := false
	var rest []string
	for _, a := range args {
		if a == "-R" || a == "-r" || a == "--recursive" {
			recursive = true
			continue
		}
		rest = append(rest, a)
	}
	if len(rest) < 2 {
		return Result{ExitCode: 1, Stderr: "chmod: usage: chmod MODE FILE...\n"}
	}
	if isWindows() {
		return Result{}
	}
	mode, err := parseMode(rest[0])
	if err != nil {
		return Result{ExitCode: 1, Stderr: "chmod: " + err.Error() + "\n", Err: err.Error()}
	}
	code := 0
	for _, f := range rest[1:] {
		p := r.resolve(f)
		if recursive {
			_ = filepath.Walk(p, func(path string, info os.FileInfo, e error) error {
				if e == nil {
					_ = os.Chmod(path, mode)
				}
				return nil
			})
			continue
		}
		if e := os.Chmod(p, mode); e != nil {
			fmt.Fprintf(os.Stderr, "chmod: %s: %v\n", f, e)
			code = 1
		}
	}
	return Result{ExitCode: code}
}

func parseMode(s string) (os.FileMode, error) {
	if n, err := strconv.ParseUint(s, 8, 32); err == nil {
		return os.FileMode(n), nil
	}
	// +x / a+x / u+w 之类
	if strings.HasPrefix(s, "+") {
		s = "a" + s
	}
	who, op, perms := s, byte(0), ""
	for i := 0; i < len(s); i++ {
		if s[i] == '+' || s[i] == '-' || s[i] == '=' {
			who, op, perms = s[:i], s[i], s[i+1:]
			break
		}
	}
	var m os.FileMode
	apply := func(add bool, bits os.FileMode) {
		if add {
			m |= bits
		} else {
			m &^= bits
		}
	}
	for _, p := range perms {
		switch p {
		case 'r':
			if strings.ContainsAny(who, "au") {
				apply(op != '-', 0o400)
			}
			if strings.ContainsAny(who, "ag") {
				apply(op != '-', 0o040)
			}
			if strings.ContainsAny(who, "ao") {
				apply(op != '-', 0o004)
			}
		case 'w':
			if strings.ContainsAny(who, "au") {
				apply(op != '-', 0o200)
			}
			if strings.ContainsAny(who, "ag") {
				apply(op != '-', 0o020)
			}
			if strings.ContainsAny(who, "ao") {
				apply(op != '-', 0o002)
			}
		case 'x':
			if strings.ContainsAny(who, "au") {
				apply(op != '-', 0o100)
			}
			if strings.ContainsAny(who, "ag") {
				apply(op != '-', 0o010)
			}
			if strings.ContainsAny(who, "ao") {
				apply(op != '-', 0o001)
			}
		}
	}
	return m, nil
}

// biTee: `cmd | tee log` 是 agent 记录输出最常用的写法，Windows 没有 tee。
func biTee(_ context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	appendMode := false
	var files []string
	for _, a := range args {
		if a == "-a" || a == "--append" {
			appendMode = true
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		files = append(files, a)
	}
	var data []byte
	if stdin != nil {
		data = stdin.Bytes()
	}
	for _, f := range files {
		path, err := r.fence(f)
		if err != nil {
			return Result{ExitCode: 1, Stderr: "tee: " + err.Error() + "\n"}
		}
		flags := os.O_CREATE | os.O_WRONLY
		if appendMode {
			flags |= os.O_APPEND
		} else {
			flags |= os.O_TRUNC
		}
		fh, err := os.OpenFile(path, flags, 0o644)
		if err != nil {
			return Result{ExitCode: 1, Stderr: "tee: " + f + ": " + err.Error() + "\n"}
		}
		_, _ = fh.Write(data)
		_ = fh.Close()
	}
	out.Write(data)
	return Result{}
}

// biSleep: Windows 上 `sleep` 不存在（只有 timeout.exe，那是别的东西）。
func biSleep(ctx context.Context, _ *Runner, args []string, _ *bytes.Buffer, _ *bytes.Buffer) Result {
	total := 0.0
	for _, a := range args {
		s := strings.TrimSpace(a)
		mult := 1.0
		switch {
		case strings.HasSuffix(s, "ms"):
			mult, s = 0.001, strings.TrimSuffix(s, "ms")
		case strings.HasSuffix(s, "s"):
			s = strings.TrimSuffix(s, "s")
		case strings.HasSuffix(s, "m"):
			mult, s = 60, strings.TrimSuffix(s, "m")
		case strings.HasSuffix(s, "h"):
			mult, s = 3600, strings.TrimSuffix(s, "h")
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
			total += f * mult
		}
	}
	if total <= 0 {
		return Result{}
	}
	if total > 600 {
		total = 600 // 防跑飞：agent 写 sleep 99999 时不要让整个会话挂住
	}
	select {
	case <-time.After(time.Duration(total * float64(time.Second))):
	case <-ctx.Done():
		return Result{ExitCode: 124, TimedOut: true}
	}
	return Result{}
}

// biXargs: 支持 `xargs [-n N] [-I {}] CMD`（agent 最常见的两种形态）。
// Windows 没有 xargs，而 `find … | xargs grep -l` 是标准作业流。
func biXargs(ctx context.Context, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result {
	nPer := 0
	replace := ""
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-n" && i+1 < len(args):
			nPer, _ = strconv.Atoi(args[i+1])
			i++
		case strings.HasPrefix(a, "-n"):
			nPer, _ = strconv.Atoi(a[2:])
		case a == "-I" && i+1 < len(args):
			replace = args[i+1]
			i++
		case strings.HasPrefix(a, "-I"):
			replace = a[2:]
		case a == "-0":
			// NUL 分隔暂不支持，退回空白分隔
		case strings.HasPrefix(a, "-"):
			// 其它选项忽略
		default:
			rest = append(rest, a)
		}
	}
	if len(rest) == 0 {
		rest = []string{"echo"}
	}
	var items []string
	if stdin != nil {
		items = strings.Fields(string(stdin.Bytes()))
	}
	if len(items) == 0 {
		return Result{}
	}
	runOne := func(batch []string) Result {
		argv := append([]string{}, rest...)
		if replace != "" {
			for i := range argv {
				argv[i] = strings.ReplaceAll(argv[i], replace, strings.Join(batch, " "))
			}
		} else {
			argv = append(argv, batch...)
		}
		var b bytes.Buffer
		res := r.Run(ctx, strings.Join(quoteArgv(argv), " "))
		b.WriteString(res.Stdout)
		out.Write(b.Bytes())
		return res
	}
	if replace != "" {
		res := Result{}
		for _, it := range items {
			res = runOne([]string{it})
			if res.ExitCode != 0 {
				return res
			}
		}
		return res
	}
	size := nPer
	if size <= 0 {
		size = len(items)
	}
	res := Result{}
	for i := 0; i < len(items); i += size {
		end := i + size
		if end > len(items) {
			end = len(items)
		}
		res = runOne(items[i:end])
		if res.ExitCode != 0 {
			return res
		}
	}
	return res
}

// quoteArgv renders an argv so our own tokenizer reads it back identically.
func quoteArgv(argv []string) []string {
	out := make([]string, len(argv))
	for i, a := range argv {
		out[i] = quoteToken(a)
	}
	return out
}
