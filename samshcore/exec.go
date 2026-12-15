package samshcore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ErrTimedOut marks a result whose deadline expired. Callers should test it
// with errors.Is: the wrapper still carries the duration for the message.
var ErrTimedOut = errors.New("timed out")

// Result is the outcome of one command.
type Result struct {
	Stdout   string  `json:"stdout"`
	Stderr   string  `json:"stderr"`
	ExitCode int     `json:"exit_code"`
	Millis   float64 `json:"duration_ms"`
	TimedOut bool    `json:"timed_out,omitempty"`
	Err      string  `json:"error,omitempty"`
	Builtin  string  `json:"builtin,omitempty"`
}

// Runner executes commands for one workspace. It is created once per process
// and reused for every call, so repeated commands never pay shell-startup cost.
type Runner struct {
	Root    string        // filesystem fence for built-in file operations
	CwdPath string        // logical cwd (always inside Root)
	Timeout time.Duration // per external command timeout
	// Unrestricted turns off the Root filesystem fence (see Options).
	Unrestricted bool
	// Shell forces the interpreter for lines that need a real shell, and for
	// every line when cmd/powershell is forced (POSIX emulation would be a lie
	// there). Empty or "auto" keeps the platform default.
	Shell string
}

// varCtxKey carries the per-Run expansion context ($?, $PWD). It lives in the
// context so parallel runs of one Runner cannot race (Runner itself is never
// mutated).
type varCtxKey struct{}

func withVarCtx(ctx context.Context, r *Runner) (context.Context, *varCtx) {
	vc := &varCtx{cwd: r.Cwd(), runner: r}
	return context.WithValue(ctx, varCtxKey{}, vc), vc
}

func vcOf(ctx context.Context) *varCtx {
	vc, _ := ctx.Value(varCtxKey{}).(*varCtx)
	return vc
}

// Cwd returns the logical working directory.
func (r *Runner) Cwd() string {
	if r.CwdPath == "" {
		return r.Root
	}
	return r.CwdPath
}

// LogicalGetwd returns the working directory the user thinks they are in.
//
// os.Getwd goes through getcwd(), which on macOS resolves every symlink: in a
// temp dir under /var/folders it reports /private/var/folders. bash keeps the
// logical path, so `pwd` printed different text than the shell the agent was
// told about (and any `pwd`-based string compare failed on macOS only).
func LogicalGetwd() string {
	wd, err := os.Getwd()
	if err != nil {
		wd = "."
	}
	if pwd := os.Getenv("PWD"); pwd != "" && filepath.IsAbs(pwd) {
		if sameDir(pwd, wd) {
			return pwd
		}
	}
	// macOS: getcwd() 会把 /var、/tmp 这类符号链接展开成 /private/var。
	// 逻辑路径存在且同一个目录时，退回逻辑写法（和 bash 的 pwd 一致）——
	// 否则同一个目录在两处显示不同字符串，agent 的路径比较全部失效。
	if strings.HasPrefix(wd, "/private/") {
		if logical := strings.TrimPrefix(wd, "/private"); logical != "" && sameDir(logical, wd) {
			return logical
		}
	}
	return wd
}

func sameDir(a, b string) bool {
	fa, err1 := os.Stat(a)
	fb, err2 := os.Stat(b)
	if err1 != nil || err2 != nil {
		return false
	}
	return os.SameFile(fa, fb)
}

// resolve turns a user path into a concrete filesystem path without enforcing
// the fence. Read-only predicates (`test -f`, `find`) must be able to look at
// a path even when a fenced host would refuse to write it.
func (r *Runner) resolve(p string) string {
	if p == "" {
		return r.Cwd()
	}
	if n, ok := normalizeMSYSPath(p); ok {
		p = n
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(r.Cwd(), p)
	}
	return filepath.Clean(p)
}

// RunWithTimeout executes a command with an explicit timeout instead of the
// Runner's default. It is the concurrency-safe entry point: nothing on the
// Runner is mutated, so parallel callers (run_batch) cannot race.
func (r *Runner) RunWithTimeout(ctx context.Context, line string, timeout time.Duration) Result {
	start := time.Now()
	ctx, _ = withVarCtx(ctx, r) // 一次 Run 一个展开上下文，$? 在列表内连续
	res := r.runWithTimeout(ctx, line, timeout)
	res.Millis = float64(time.Since(start).Microseconds()) / 1000.0
	return res
}

// Run executes a command string and reports how long it took.
func (r *Runner) Run(ctx context.Context, line string) Result {
	start := time.Now()
	ctx, _ = withVarCtx(ctx, r)
	res := r.run(ctx, line)
	res.Millis = float64(time.Since(start).Microseconds()) / 1000.0
	return res
}

func (r *Runner) run(ctx context.Context, line string) Result {
	return r.runWithTimeout(ctx, line, r.Timeout)
}

func (r *Runner) runWithTimeout(ctx context.Context, line string, timeout time.Duration) Result {
	res := r.runLine(ctx, line, timeout)
	if vc := vcOf(ctx); vc != nil {
		vc.exit = res.ExitCode
	}
	return res
}

// runLine is runWithTimeout without the $? bookkeeping, so every return path
// (including the real-shell and cd fast paths) still updates `$?`.
func (r *Runner) runLine(ctx context.Context, line string, timeout time.Duration) Result {
	line = strings.TrimSpace(line)
	if line == "" {
		return Result{}
	}
	// `timeout 30 <cmd>`: consume the GNU prefix ourselves. On Windows the bare
	// token would otherwise hit C:\Windows\System32\timeout.exe, which is the
	// cmd sleep builtin and rejects the argument ("默认选项不允许超过 1 次").
	if rest, d, ok := splitTimeoutPrefix(line); ok {
		line = rest
		if d > 0 {
			timeout = d
		}
	}
	// A forced cmd/powershell mode means the caller wants that interpreter's
	// semantics for everything, not our POSIX-ish fast path.
	if ForcedShellOnly(r.Shell) {
		return r.runRealShellWithTimeout(ctx, line, timeout)
	}
	// [v0.3.9] for/while/if/case 先由内置解释器执行（POSIX 平台上原来是交
	// /bin/sh，Windows 上交给 cmd.exe 只能拿到版权横幅 + 提示符）。
	if startsControlStatement(line) {
		if res, ok := r.runControl(ctx, line); ok {
			return res
		}
		return Result{ExitCode: 2, Stderr: "samsh: 无法解释的复合语句（仅支持 for/while/if/case 的单行形式）\n",
			Err: "unsupported control statement"}
	}
	if needsRealShell(line) {
		return r.runRealShellWithTimeout(ctx, line, timeout)
	}
	// `a && b`, `a || b`, `a; b`: run each item in-process, short-circuiting
	// like a shell. This keeps command lists off the shell-spawn path, which
	// is where an agent spends most of its per-call latency.
	if items, err := splitList(line); err != nil {
		return Result{ExitCode: 2, Err: err.Error(), Stderr: err.Error()}
	} else if len(items) > 1 || (len(items) == 1 && items[0].Op != "") {
		return r.runList(ctx, items, timeout)
	}
	// Leading `cd`: handled in-process so the cwd persists across calls.
	if rest, ok := stripCD(line); ok {
		return r.doCD(rest)
	}

	segments, err := splitPipelines(line)
	if err != nil {
		return Result{ExitCode: 2, Err: err.Error()}
	}

	var prev *bytes.Buffer
	var last Result
	for i, seg := range segments {
		out, res := r.runSegmentWithTimeout(ctx, seg, prev, timeout)
		if i == len(segments)-1 {
			// [v0.3.8 pipe-rc] A pipeline's status is the LAST stage's status
			// (`ls nope 2>&1 | head -2` exits 0 in bash). Returning the first
			// failing stage made guards like `cmd | head && next` misfire.
			last = res
		} else if last.ExitCode == 0 {
			last.ExitCode = res.ExitCode
		}
		prev = out
		if prev == nil {
			prev = bytes.NewBuffer(nil)
		}
	}
	// The final stage (or the only stage) owns stdout.
	if prev != nil {
		last.Stdout = prev.String()
	} else if last.Builtin != "" && last.Stdout == "" {
		last.Stdout = ""
	}
	return last
}

// needsRealShell reports whether the line uses syntax we do not emulate.
func needsRealShell(line string) bool {
	// `&&`, `||` and `;` are handled natively by runList; what still needs a
	// real shell is command substitution and multi-line scripts.
	// [v0.3.9] `$( … )` / `$(( … ))` 现在由内置展开（见 expandSubstitutions）。
	// 只剩反引号形式需要真 shell —— 以前 $( ) 也交出去，Windows 上就变成
	// cmd 的版权横幅，agent 拿到的是噪声。
	if strings.Contains(line, "`") {
		return true
	}
	// A newline inside quotes is file content (`write a.txt "one\ntwo"` with a
	// real break), not shell structure: forcing a shell there made the line
	// run in /bin/sh, where the built-in did not exist.
	if hasUnquotedNewline(line) {
		return true
	}
	// [v0.3.7] Compound statements: samsh has no parser for them, and the old
	// behaviour was `for: not found` (exit 127) — an agent writing the single
	// most common bash idiom (`for f in *.go; do …; done`) got "this shell is
	// broken". Hand the whole line to the system shell instead.
	if startsControlStatement(line) {
		return true
	}
	// [v0.3.10] Shell built-ins we do not implement: `source`, `.` (dot),
	// `eval`, `set`, `alias`, `exec`. These mutate the current shell's state
	// (functions, aliases, options, environment) and cannot be emulated by
	// spawning an external process — `source venv/bin/activate` would become
	// `exec("source", …)` → exit 127, short-circuiting the `&&` chain so the
	// real command never runs. Also detect `nohup`/`setsid` as a list head
	// when followed by `&&`: the wrapper output (`nohup setsid CMD > /dev/null
	// 2>&1 &`) is pure shell syntax samsh cannot parse (the trailing `&` is
	// background, not a pipeline).
	return usesShellBuiltin(line)
}

// usesShellBuiltin reports whether the line contains a shell built-in that
// samsh does not implement. We check the first word of each `&&`/`||`/`;`
// segment so that `nohup setsid source x && python y` is caught, and we also
// catch `source`/`.`/`eval` anywhere as a bare word.
func usesShellBuiltin(line string) bool {
	// Fast path: check the whole line for bare keywords that are always
	// shell-only when they appear as a command word.
	// `source` is never an external program on POSIX.
	if isCommandWord(line, "source") || isCommandWord(line, "eval") ||
		isCommandWord(line, "exec") || isCommandWord(line, "alias") {
		return true
	}
	// `.` (dot) as a command: `. venv/bin/activate` or `. ./env.sh`.
	// Distinguish from `.` as a path (./script) or in `source.` regex.
	if dotAsCommand(line) {
		return true
	}
	// `nohup` or `setsid` at the start of the line with `&&` later: the
	// combination involves shell job control (`&`) or state mutation that
	// samsh's in-process executor cannot handle faithfully.
	if (startsWithWord(line, "nohup") || startsWithWord(line, "setsid")) &&
		strings.Contains(line, "&&") {
		return true
	}
	return false
}

// isCommandWord reports whether `word` appears as a standalone command word
// in the line (preceded by start, space, `;`, `&&`, `||`, or `|`).
func isCommandWord(line, word string) bool {
	n := len(word)
	for i := 0; i+n <= len(line); i++ {
		if line[i:i+n] != word {
			continue
		}
		// Check the boundary before the word.
		if i > 0 {
			c := line[i-1]
			if c != ' ' && c != '\t' && c != ';' && c != '&' && c != '|' {
				continue
			}
		}
		// Check the boundary after the word.
		j := i + n
		if j < len(line) {
			c := line[j]
			if c != ' ' && c != '\t' && c != ';' && c != '\n' {
				continue
			}
		}
		return true
	}
	return false
}

// startsWithWord reports whether the line starts with `word` followed by a
// space or tab (after optional leading whitespace).
func startsWithWord(line, word string) bool {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if !strings.HasPrefix(line[i:], word) {
		return false
	}
	j := i + len(word)
	return j >= len(line) || line[j] == ' ' || line[j] == '\t'
}

// dotAsCommand reports whether the line uses `.` as the dot (source) builtin:
// a leading `.` followed by a space and a path argument.
func dotAsCommand(line string) bool {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	// Must start with ". " or "./" is a path, not dot-command.
	if i >= len(line) || line[i] != '.' {
		return false
	}
	j := i + 1
	if j >= len(line) {
		return false
	}
	// `. ` or `.\t` → dot command. `./` → relative path, not a builtin.
	return line[j] == ' ' || line[j] == '\t'
}

// hasUnquotedNewline reports whether the line breaks outside any quotes.
func hasUnquotedNewline(line string) bool {
	inSingle, inDouble := false, false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '\n', '\r':
			if !inSingle && !inDouble {
				return true
			}
		}
	}
	return false
}

// runList executes a `&&` / `||` / `;` list with shell short-circuiting.
func (r *Runner) runList(ctx context.Context, items []listItem, timeout time.Duration) Result {
	var last Result
	var out, errOut strings.Builder
	exit := 0
	started := time.Now()
	for _, it := range items {
		switch it.Op {
		case "&&":
			if exit != 0 {
				continue
			}
		case "||":
			if exit == 0 {
				continue
			}
		}
		last = r.runWithTimeout(ctx, it.Cmd, timeout)
		// 每一段的输出都要累积：以前这里只留最后一段的 Result，
		// `echo a; echo b` 会只吐 b（stdout 被"吞"掉的真实原因）。
		out.WriteString(last.Stdout)
		errOut.WriteString(last.Stderr)
		exit = last.ExitCode
		if last.TimedOut || ctx.Err() != nil {
			break
		}
	}
	last.Stdout = out.String()
	last.Stderr = errOut.String()
	last.ExitCode = exit
	last.Millis = float64(time.Since(started).Microseconds()) / 1000.0
	return last
}

// stripCD recognises lines that are *only* a `cd` invocation.
func stripCD(line string) (string, bool) {
	toks, err := tokenize(line)
	if err != nil || len(toks) == 0 || toks[0] != "cd" {
		return "", false
	}
	for _, t := range toks {
		if t == "|" || strings.HasPrefix(t, ">") {
			return "", false
		}
	}
	// [v0.3.11 cd-mark] Tokenize marks quote-derived words with quotedMark so
	// glob expansion leaves them alone. Here the line is only a `cd`, and the
	// mark was reaching doCD: on Windows every backslash path carries it, so
	// `cd C:\dir` failed with "no such directory: \x01C:\dir". Drop it.
	args := make([]string, 0, len(toks)-1)
	for _, t := range toks[1:] {
		args = append(args, strings.TrimPrefix(t, quotedMark))
	}
	return strings.Join(args, " "), true
}

func (r *Runner) doCD(target string) Result {
	target = strings.TrimSpace(target)
	// `/c/govm` only works while the line is parsed as POSIX. Normalising it
	// here keeps `cd /c/govm` and `cd C:/govm` equivalent on Windows.
	if fixed, ok := normalizeMSYSPath(target); ok {
		target = fixed
	}
	if target == "" || target == "~" {
		target = r.Root
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(r.Cwd(), target)
	}
	target = filepath.Clean(target)
	if !r.Unrestricted && !withinRoot(target, r.Root) {
		return Result{ExitCode: 1, Stderr: "cd: path escapes root fence: " + target,
			Err: "path escapes root fence"}
	}
	info, err := os.Stat(target)
	if err != nil || !info.IsDir() {
		return Result{ExitCode: 1, Stderr: "cd: no such directory: " + target}
	}
	r.CwdPath = target
	return Result{}
}

// runSegment executes one pipeline stage: redirection, built-in, or external.
func (r *Runner) runSegment(ctx context.Context, seg string, stdin *bytes.Buffer) (*bytes.Buffer, Result) {
	return r.runSegmentWithTimeout(ctx, seg, stdin, r.Timeout)
}

func (r *Runner) runSegmentWithTimeout(ctx context.Context, seg string, stdin *bytes.Buffer, timeout time.Duration) (*bytes.Buffer, Result) {
	toks, err := tokenize(seg)
	if err != nil {
		return nil, Result{ExitCode: 2, Err: err.Error()}
	}
	words, redir, err := parseRedirects(toks)
	if err != nil {
		return nil, Result{ExitCode: 2, Err: err.Error()}
	}
	if len(words) == 0 {
		return nil, Result{}
	}
	// [v0.3.6 expand] 参数展开放在最后一遍 tokenize 之后：更早的分词只是
	// 为了切 pipeline，重复展开会把 `echo $X`（X 里恰好含 $）展开两次。
	vc := vcOf(ctx)
	if vc != nil {
		vc.cwd = r.Cwd() // builtin cd 只动 Runner，$PWD 要跟着走
	}
	words, quoted := splitQuoted(words)
	words = expandWordsQ(words, quoted, vc)
	if redir != nil && redir.path != "" {
		redir.path = expandString(strings.TrimPrefix(redir.path, quotedMark), vc)
	}

	// [v0.3.8 assign] `NAME=value` / `A=1 B=2 cmd` / `NAME=value` alone.
	// Before this an assignment was dispatched as an external command named
	// "x=5" (exit 127) or, worse, silently dropped the rest of the line.
	if vc != nil {
		for len(words) > 1 {
			n, v, ok := isAssignment(words[0])
			if !ok {
				break
			}
			if vc.vars == nil {
				vc.vars = map[string]string{}
			}
			vc.vars[n] = v
			words = words[1:]
		}
		if n, v, ok := isAssignment(words[0]); ok {
			if vc.vars == nil {
				vc.vars = map[string]string{}
			}
			vc.vars[n] = v
			return nil, Result{}
		}
	}

	var buf bytes.Buffer
	name := words[0]
	var res Result

	if fn, ok := builtins[name]; ok && !builtinDisabled(name) && builtinHandles(name, words[1:]) {
		res = fn(ctx, r, words[1:], stdin, &buf)
		res.Builtin = name
	} else {
		out, code, stderr, err := r.execExternalFd(ctx, name, words[1:], stdin, timeout, redir)
		res = Result{ExitCode: code, Stderr: stderr}
		if err != nil {
			res.Err = err.Error()
			res.TimedOut = errors.Is(err, ErrTimedOut)
			if code == 0 {
				res.ExitCode = 127
			}
		}
		buf.Write(out)
	}

	if res.ExitCode != 0 && !strings.Contains(res.Stderr, "hint:") {
		if h := hintFor(seg, res.ExitCode, res.Stderr); h != "" {
			if res.Stderr != "" && !strings.HasSuffix(res.Stderr, "\n") {
				res.Stderr += "\n"
			}
			res.Stderr += h
		}
	}

	// [FIX fd-dup] An FD copy (`2>&1` …) merges the redirected stream into the
	// pipeline stdout instead of opening a file. For builtins the merge is an
	// append (we only see the streams after the fact); externals already
	// merged at the pipe level, so Stderr is empty there.
	if redir != nil && redir.dup && redir.dupToStderr {
		// stdout → stderr：管道缓冲区的内容属于 stderr 流。
		merged := buf.String()
		buf.Reset()
		res.Stderr = merged + res.Stderr
		return nil, res
	}
	if redir != nil && redir.dup {
		if res.Stderr != "" {
			if buf.Len() > 0 && !bytes.HasSuffix(buf.Bytes(), []byte("\n")) {
				buf.WriteByte('\n')
			}
			buf.WriteString(res.Stderr)
		}
		res.Stderr = ""
		return &buf, res
	}
	if redir != nil && !redir.stderr {
		// stdout file redirect: the pipeline content IS the redirected
		// stream — write it out and report nothing on stdout.
		if werr := r.writeRedirect(redir, buf.Bytes()); werr != nil {
			res.ExitCode = 1
			res.Err = werr.Error()
			res.Stderr += redir.path + ": " + werr.Error() + "\n"
		}
		return nil, res
	}
	if redir != nil {
		// [FIX 2026-12-12 stderr-redirect] A stderr file redirect (`2>file`)
		// writes the STDERR stream, not the pipeline stdout. The old code
		// wrote buf unconditionally, so `cmd 2>/dev/null` ate stdout — the
		// on-device "echo RC=$? 吞掉整行" symptom.
		if werr := r.writeRedirect(redir, []byte(res.Stderr)); werr != nil {
			res.ExitCode = 1
			res.Err = werr.Error()
			res.Stderr += redir.path + ": " + werr.Error() + "\n"
		} else {
			res.Stderr = ""
		}
		return &buf, res
	}
	return &buf, res
}

type redirect struct {
	path   string
	append bool
	// stderr marks a redirect of the STDERR stream (`2>file` / `2>>file`).
	// Everything else (`>file`, `>>file`, `1>file`) redirects stdout.
	stderr bool
	// dup reports an FD-copy redirect (`2>&1` / `>&1` / `1>&2` …) instead of a
	// file redirect: the stream is MERGED into another stream rather than
	// written to a file. See the [FIX fd-dup] note in tokenize.
	dup bool
	// dupToStderr marks a stdout→stderr copy (`1>&2`): stdout must end up on
	// the stderr stream. 以前所有 dup 都无条件并进 stdout，`echo x 1>&2` 会
	// 反向落在 stdout 上（on-device 看到的"err 跑到 out 里"就是这个）。
	dupToStderr bool
}

// splitFDcopy 解析 `<fd>>&<fd>` 形状（`2>&1` / `1>&2` / `>&1` / `>>&2`），
// 返回源 fd、目标 fd。src 为空视作 1。
func splitFDcopy(tok string) (src, dst string, ok bool) {
	i := strings.Index(tok, ">&")
	if i < 0 {
		return "", "", false
	}
	head := strings.TrimRight(tok[:i], ">")
	tail := tok[i+2:]
	if tail != "1" && tail != "2" {
		return "", "", false
	}
	switch head {
	case "", "1", "2":
		if head == "" {
			head = "1"
		}
		return head, tail, true
	}
	return "", "", false
}

func parseRedirects(toks []string) ([]string, *redirect, error) {
	var words []string
	var red *redirect
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		switch t {
		case ">", ">>", "1>", "1>>", "2>", "2>>":
			if i+1 >= len(toks) {
				return nil, nil, errors.New("syntax error: redirection without target")
			}
			red = &redirect{path: toks[i+1], append: strings.HasSuffix(t, ">>"), stderr: strings.HasPrefix(t, "2")}
			i++
		// [FIX fd-dup] FD copies (any `<fd><redirect>&<fd>` shape the tokenizer
		// emits: `2>&1`, `>&1`, `>>&1`, `1>&2`, `2>&2`, …). `…>&1` merges the
		// redirected stream into the pipeline stdout (the 99% agent case: keep
		// stderr visible without touching the fence or creating files).
		// `…>&2` copies a stream INTO stderr — our model keeps stdout as the
		// primary pipeline buffer, so a stdout→stderr dup is a no-op there
		// (the streams stay separate), and stderr→stderr is trivially one.
		// Either way: no file open, no fence.
		default:
			if src, dst, ok := splitFDcopy(t); ok {
				switch {
				case src == "2" && dst == "1":
					red = &redirect{dup: true} // stderr 并进 stdout
				case dst == "2":
					red = &redirect{dup: true, dupToStderr: true} // stdout 并进 stderr；2>&2 为恒等
				default:
					// `>&1` / `1>&1`：stdout → stdout，语义上是恒等，
					// 但保留历史上的"顺带把 stderr 也并过来"行为（对
					// stderr 为空的命令完全等价，agent 侧只依赖这一条）。
					red = &redirect{dup: true}
				}
			} else {
				words = append(words, t)
			}
		}
	}
	return words, red, nil
}

// unquoteRedirectPath removes any quoting artifacts the tokenizer kept on a
// redirection target (`> "a b.txt"`, and the internal \x01 quoted marker).
func unquoteRedirectPath(p string) string {
	p = strings.ReplaceAll(p, "\x01", "")
	if len(p) >= 2 {
		if (p[0] == '"' && p[len(p)-1] == '"') || (p[0] == '\'' && p[len(p)-1] == '\'') {
			p = p[1 : len(p)-1]
		}
	}
	return p
}

func (r *Runner) writeRedirect(red *redirect, data []byte) error {
	// Null sink: 丢弃即可，不要真去打开设备（Windows 上 NUL + O_CREATE
	// 会因为共享模式失败，`cmd >/dev/null` 就变成 rc=1）。
	if red.path == "/dev/null" || strings.EqualFold(red.path, "nul") {
		return nil
	}
	// [v0.3.9 tilde-redirect] 重定向目标不做引号/波浪号展开时，`> ~/x`
	// 会被当成字面量 "~" 目录，fence 直接报 "path escapes root fence /"。
	// 真机上 agent 大量使用 `cmd > ~/log.txt`，这条一错就整条命令失败。
	target := expandTilde(unquoteRedirectPath(red.path))
	path, err := r.fence(target)
	if err != nil {
		return err
	}
	flags := os.O_CREATE | os.O_WRONLY
	if red.append {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(data)
	return err
}

// pipeGrace is how long we wait for a completed child's output to flush before
// we stop caring about its pipes. 150 ms is plenty for normal output and orders
// of magnitude below the 25-60 s an agent otherwise burns on a leaked pipe.
const pipeGrace = 150 * time.Millisecond

// execExternal runs a real OS process.
//
// The critical trick: we do NOT use exec's pipe-copying goroutines. We hand the
// child OS level pipes and drain them ourselves in goroutines, then after the
// process exits we wait only pipeGrace for the drains to finish. A background
// grandchild that inherited stdout and stays alive can therefore never hold us
// hostage until a 25-60 s agent timeout.
func (r *Runner) execExternal(ctx context.Context, name string, args []string, stdin *bytes.Buffer) ([]byte, int, string, error) {
	return r.execExternalWithTimeout(ctx, name, args, stdin, r.Timeout, false)
}

// execExternalFd 依据 dup 重定向的方向选择子进程的 fd 接线。
func (r *Runner) execExternalFd(ctx context.Context, name string, args []string, stdin *bytes.Buffer, timeout time.Duration, red *redirect) ([]byte, int, string, error) {
	if red != nil && red.dup && red.dupToStderr {
		out, code, stderr, err := r.execExternalWithTimeout(ctx, name, args, stdin, timeout, false)
		return nil, code, string(out) + stderr, err
	}
	return r.execExternalWithTimeout(ctx, name, args, stdin, timeout, red != nil && red.dup)
}

func (r *Runner) execExternalWithTimeout(ctx context.Context, name string, args []string, stdin *bytes.Buffer, timeout time.Duration, mergeStderr bool) ([]byte, int, string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// On Windows `/c/govm` is not an absolute path: without this rewrite the
	// child resolves it against the cwd and reports "no such file".
	if fixed, ok := normalizeMSYSPath(name); ok {
		name = fixed
	}
	args = rewriteMSYSArgs(args)
	cmd := exec.CommandContext(cctx, name, args...)
	// GUI hosts (PC Guy / ZAgent desktop shells) must never flash a console
	// window for every command they run: CREATE_NO_WINDOW on Windows, no-op
	// elsewhere. Output capture is unaffected (explicit pipes below).
	hideConsole(cmd)
	cmd.Dir = r.Cwd()

	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, 127, "", err
	}
	// [FIX fd-dup] `2>&1` at the segment level: hand the child the SAME pipe
	// for stdout and stderr so the merge is a true byte interleave, and skip
	// the second pipe entirely (one drain goroutine, no errBuf).
	var errR, errW *os.File
	if mergeStderr {
		cmd.Stderr = outW
	} else {
		errR, errW, err = os.Pipe()
		if err != nil {
			outR.Close()
			outW.Close()
			return nil, 127, "", err
		}
	}

	var inR *os.File
	if stdin != nil && stdin.Len() > 0 {
		inR, err = pipeFromBytes(stdin.Bytes())
		if err != nil {
			outR.Close()
			outW.Close()
			if errR != nil {
				errR.Close()
			}
			if errW != nil {
				errW.Close()
			}
			return nil, 127, "", err
		}
		cmd.Stdin = inR
	}

	cmd.Stdout = outW
	if !mergeStderr {
		cmd.Stderr = errW
	}

	if err := cmd.Start(); err != nil {
		for _, f := range []*os.File{outR, outW, errR, errW, inR} {
			if f != nil {
				f.Close()
			}
		}
		return nil, 127, "", err
	}
	// Parent must drop the write ends or the drains never see EOF.
	outW.Close()
	if errW != nil {
		errW.Close()
	}
	if inR != nil {
		inR.Close()
	}

	var outBuf, errBuf lockedBuffer
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); drain(outR, &outBuf) }()
	if errR != nil {
		wg.Add(1)
		go func() { defer wg.Done(); drain(errR, &errBuf) }()
	}

	waitErr := cmd.Wait()

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(pipeGrace):
		// Leaked pipe: stop waiting, close our ends, report what we have.
		outR.Close()
		if errR != nil {
			errR.Close()
		}
	}

	out := outBuf.snapshot()
	stderr := errBuf.snapshot()

	if cctx.Err() == context.DeadlineExceeded {
		// Report the deadline that actually fired, not the Runner default.
		return out, 124, string(stderr), fmt.Errorf("%w after %s", ErrTimedOut, timeout)
	}
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			code := ee.ExitCode()
			if code < 0 {
				code = 137
			}
			return out, code, string(stderr), nil
		}
		return out, 127, string(stderr), waitErr
	}
	return out, 0, string(stderr), nil
}

// drain copies from f into buf until EOF or error, then closes f.
func drain(f *os.File, buf *lockedBuffer) {
	defer f.Close()
	chunk := make([]byte, 32*1024)
	for {
		n, err := f.Read(chunk)
		if n > 0 {
			buf.Write(chunk[:n])
		}
		if err != nil {
			return
		}
	}
}

func pipeFromBytes(b []byte) (*os.File, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	go func() {
		defer w.Close()
		w.Write(b)
	}()
	return r, nil
}

func (r *Runner) runRealShellWithTimeout(ctx context.Context, line string, timeout time.Duration) Result {
	shell, args := r.shellInvocation(line)
	// Real shells resolve `2>&1` themselves — no fd-dup merge needed here.
	out, code, stderr, err := r.execExternalWithTimeout(ctx, shell, args, nil, timeout, false)
	res := Result{Stdout: string(out), ExitCode: code, Stderr: stderr}
	if err != nil {
		res.Err = err.Error()
		res.TimedOut = errors.Is(err, ErrTimedOut)
	}
	if code != 0 {
		if h := hintFor(line, code, stderr); h != "" {
			if res.Stderr != "" && !strings.HasSuffix(res.Stderr, "\n") {
				res.Stderr += "\n"
			}
			res.Stderr += h
		}
	}
	return res
}

// shellInvocation picks the interpreter for one line from the forced Shell
// mode, falling back to the platform default.
func (r *Runner) shellInvocation(line string) (string, []string) {
	switch strings.ToLower(r.Shell) {
	case "bash":
		if isWindows() {
			// [v0.3.12 wsl-guard] Git for Windows only. The old list ended
			// with the bare name "bash", which LookPath resolves to
			// C:\Windows\System32\bash.exe — the WSL launcher. A line sent
			// through it ran inside a Linux VM with a different filesystem,
			// PATH and /proc while the caller believed it was on the host.
			// Falling back to cmd.exe is the honest outcome: a POSIX-only
			// command then fails visibly instead of answering with the VM's
			// numbers.
			if p := posixBashWindows(); p != "" {
				return p, []string{"-lc", line}
			}
			return "cmd", []string{"/c", line}
		}
		if _, err := exec.LookPath("bash"); err == nil {
			return "bash", []string{"-c", line}
		}
		return "/bin/sh", []string{"-c", line}
	case "sh":
		if isWindows() {
			for _, cand := range []string{"C:\\Program Files\\Git\\usr\\bin\\sh.exe", "sh"} {
				if p, err := exec.LookPath(cand); err == nil && !wslLauncherStub(p) {
					return p, []string{"-c", line}
				}
			}
			return "cmd", []string{"/c", line}
		}
		return "/bin/sh", []string{"-c", line}
	case "cmd":
		return "cmd", []string{"/c", line}
	case "powershell":
		return "powershell", []string{"-NoProfile", "-Command", line}
	}
	if isWindows() {
		return "cmd", []string{"/c", line}
	}
	// [v0.3.10] The auto path used to hard-code /bin/sh, but the lines that
	// reach it are bash-isms (`source venv/bin/activate`, `for f in *; do`,
	// `[[ ... ]]`): dash rejected `source` with exit 127 and the `&&` chain
	// short-circuited. Prefer bash when it exists; /bin/sh stays the fallback
	// for minimal images.
	if _, err := exec.LookPath("bash"); err == nil {
		return "bash", []string{"-c", line}
	}
	return "/bin/sh", []string{"-c", line}
}

// fence resolves a user path and guarantees it stays under Root.
//
// In Unrestricted mode the Root fence is off: cd may go anywhere and relative
// paths resolve against Cwd() exactly as a real shell would. The old code
// still ran the withinRoot check in Unrestricted mode, so after `cd` to a
// directory outside Root every built-in (ls, cat, grep, …) silently resolved
// relative paths back against Root — the command looked successful but read
// the wrong files.
func (r *Runner) fence(p string) (string, error) {
	if p == "" {
		p = "."
	}
	// [v0.3.9] `/c/govm` 是 MSYS 写法。以前只有 `cd` 会归一化，其它内置
	// （cat/ls/grep >）在 Windows 上把它当相对路径拼到 cwd 后面，报
	// "no such file"，agent 只能猜"这个路径时好时坏"。所有路径入口统一归一化。
	if n, ok := normalizeMSYSPath(p); ok {
		p = n
	}
	if !filepath.IsAbs(p) {
		base := r.Cwd()
		if !r.Unrestricted {
			root := filepath.Clean(r.Root)
			if !withinRoot(base, root) {
				base = root
			}
		}
		p = filepath.Join(base, p)
	}
	p = filepath.Clean(p)
	// [FIX 2026-12-12 devnull-fence] /dev/null is the canonical null sink and
	// every agent shell idiom redirects noise there (`2>/dev/null`). It
	// carries no data and creates nothing, so it is exempt from the fence —
	// rejecting it broke standard commands on every fenced host.
	if p == "/dev/null" || p == "NUL" || p == "nul" {
		// Windows 上没有 /dev/null，等价物是 NUL 设备。以前这里对 Windows
		// 直接放行给 fence，于是 `cmd 2>/dev/null` 变成"路径越界"，整条命令
		// rc=1 —— Windows 上的 agent 只要写一次 2>/dev/null 就卡住。
		if runtime.GOOS == "windows" {
			return "NUL", nil
		}
		return "/dev/null", nil
	}
	if r.Unrestricted {
		return p, nil
	}
	root := filepath.Clean(r.Root)
	if !withinRoot(p, root) {
		return "", fmt.Errorf("path escapes root fence %q: %s", root, p)
	}
	// Resolve symlinks, but compare against a canonicalised root too. On Windows
	// EvalSymlinks expands 8.3 short names (RUNNER~1 -> runneradmin), so a
	// root captured in short form would never prefix-match the expanded path and
	// every single file access would be rejected as an escape.
	if real, err := filepath.EvalSymlinks(p); err == nil {
		canonRoot := root
		if rr, rerr := filepath.EvalSymlinks(root); rerr == nil {
			canonRoot = filepath.Clean(rr)
		}
		if !withinRoot(real, canonRoot) {
			return "", fmt.Errorf("symlink escapes root fence: %s -> %s", p, real)
		}
	}
	return p, nil
}

// withinRoot reports whether path is root itself or lives beneath it.
//
// The comparison is case-insensitive on Windows and macOS, whose filesystems
// are case-preserving but case-insensitive: a legitimate path could otherwise
// be rejected purely because two callers spelled the drive or directory
// differently.
func withinRoot(path, root string) bool {
	if root == "" {
		return false
	}
	a, b := filepath.Clean(path), filepath.Clean(root)
	if isCaseInsensitiveFS() {
		a, b = strings.ToLower(a), strings.ToLower(b)
	}
	if a == b {
		return true
	}
	// [FIX 2026-12-12 root-sep] A root of "/" (or any path ending in a
	// separator) made this test look for a doubled separator ("//..."), so
	// EVERY absolute path was rejected as an escape — a fenced runner with
	// Root "/" could not redirect to /dev/null or read any absolute path.
	// Trim the trailing separator before re-adding it: "/" -> "/" still
	// prefix-matches every path, and normal roots are unchanged.
	return strings.HasPrefix(a, strings.TrimSuffix(b, string(os.PathSeparator))+string(os.PathSeparator))
}

// isCaseInsensitiveFS reports whether path comparison should ignore case.
func isCaseInsensitiveFS() bool {
	switch runtime.GOOS {
	case "windows", "darwin":
		return true
	}
	return false
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) snapshot() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]byte, b.buf.Len())
	copy(out, b.buf.Bytes())
	return out
}

func builtinDisabled(name string) bool {
	v := os.Getenv("SAMSH_NO_BUILTIN")
	if v == "" {
		return false
	}
	if v == "1" || v == "*" || v == "all" {
		return true
	}
	for _, part := range strings.Split(v, ",") {
		if strings.TrimSpace(part) == name {
			return true
		}
	}
	return false
}

func isWindows() bool { return os.PathSeparator == '\\' }

// ReadFile is the fenced read helper used by built-ins.
func (r *Runner) ReadFile(name string) ([]byte, error) {
	path, err := r.fence(name)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

// WriteFile is the fenced write helper used by built-ins.
func (r *Runner) WriteFile(name string, data []byte) error {
	path, err := r.fence(name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// Resolve maps a possibly relative path to an absolute fenced path.
func (r *Runner) Resolve(p string) (string, error) { return r.fence(p) }

// startsControlStatement reports whether the line opens a shell compound
// statement (for/while/until/if/case/select) that samsh cannot parse itself.
// Leading assignments and `env`-style prefixes are skipped.
func startsControlStatement(line string) bool {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	j := i
	for j < len(line) {
		c := line[j]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			j++
			continue
		}
		break
	}
	switch line[i:j] {
	case "for", "while", "until", "if", "case", "select":
		// require a delimiter right after the keyword so `foreach`/`iffy`
		// style command names still go through the fast path
		if j < len(line) {
			switch line[j] {
			case ' ', '\t', '(', '[':
				return true
			}
		}
	}
	return false
}
