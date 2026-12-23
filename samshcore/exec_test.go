package samshcore

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testRunner builds a Runner fenced to a fresh temp dir with a few fixtures.
func testRunner(t *testing.T) *Runner {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"a.go":    "package x\n\nfunc Hello() {}\n\ntype Thing struct{}\n",
		"b.py":    "def foo():\n    pass\n\nclass Bar:\n    pass\n",
		"log.txt": "alpha 1\nbeta 2\ngamma 3\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "c.go"), []byte("func Nested() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return &Runner{Root: dir, CwdPath: dir, Timeout: 10 * time.Second}
}

func TestTokenize(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{`echo hello`, []string{"echo", "hello"}},
		{`echo "a b"`, []string{"echo", "a b"}},
		{`echo 'a b'`, []string{"echo", "a b"}},
		{`cat a.go | wc -l`, []string{"cat", "a.go", "|", "wc", "-l"}},
		{`echo x > out.txt`, []string{"echo", "x", ">", "out.txt"}},
		{`echo x >> out.txt`, []string{"echo", "x", ">>", "out.txt"}},
	}
	for _, c := range cases {
		got, err := tokenize(c.in)
		if err != nil {
			t.Fatalf("tokenize(%q) error: %v", c.in, err)
		}
		got, _ = splitQuoted(got)
		if strings.Join(got, "\x00") != strings.Join(c.want, "\x00") {
			t.Errorf("tokenize(%q)\n got %v\nwant %v", c.in, got, c.want)
		}
	}
}

func TestTokenizeUnterminated(t *testing.T) {
	if _, err := tokenize(`echo "unclosed`); err == nil {
		t.Error("expected error for unterminated double quote")
	}
	if _, err := tokenize(`echo 'unclosed`); err == nil {
		t.Error("expected error for unterminated single quote")
	}
}

func TestSplitPipelines(t *testing.T) {
	stages, err := splitPipelines(`cat a.go | grep func | wc -l`)
	if err != nil {
		t.Fatal(err)
	}
	if len(stages) != 3 {
		t.Fatalf("got %d stages: %v", len(stages), stages)
	}
}

func TestBuiltinEcho(t *testing.T) {
	r := testRunner(t)
	res := r.Run(context.Background(), "echo hello world")
	if res.Stdout != "hello world\n" {
		t.Errorf("stdout = %q", res.Stdout)
	}
	if res.ExitCode != 0 {
		t.Errorf("exit = %d", res.ExitCode)
	}
	if res.Builtin != "echo" {
		t.Errorf("builtin = %q", res.Builtin)
	}
}

func TestBuiltinPwdTracksCwd(t *testing.T) {
	r := testRunner(t)
	res := r.Run(context.Background(), "pwd")
	if strings.TrimSpace(res.Stdout) != r.Root {
		t.Errorf("pwd = %q, root = %q", res.Stdout, r.Root)
	}
}

func TestCatAndWc(t *testing.T) {
	r := testRunner(t)
	res := r.Run(context.Background(), "cat log.txt")
	if !strings.Contains(res.Stdout, "beta 2") {
		t.Errorf("cat missing content: %q", res.Stdout)
	}
	res = r.Run(context.Background(), "cat log.txt | wc -l")
	if strings.TrimSpace(res.Stdout) != "3" {
		t.Errorf("wc -l = %q, want 3", res.Stdout)
	}
}

func TestGrepLineNumbers(t *testing.T) {
	r := testRunner(t)
	res := r.Run(context.Background(), "grep -n func a.go")
	if !strings.Contains(res.Stdout, "3:func Hello() {}") {
		t.Errorf("grep output = %q", res.Stdout)
	}
}

func TestGrepNoMatchExitCode(t *testing.T) {
	r := testRunner(t)
	res := r.Run(context.Background(), "grep -n zzzz a.go")
	if res.ExitCode != 1 {
		t.Errorf("exit = %d, want 1", res.ExitCode)
	}
}

func TestSliceRange(t *testing.T) {
	r := testRunner(t)
	res := r.Run(context.Background(), "slice 2-3 log.txt")
	want := "beta 2\ngamma 3\n"
	if res.Stdout != want {
		t.Errorf("slice = %q, want %q", res.Stdout, want)
	}
}

func TestOutlineFindsDeclarations(t *testing.T) {
	r := testRunner(t)
	res := r.Run(context.Background(), "outline")
	if !strings.Contains(res.Stdout, "a.go:3: func Hello() {}") {
		t.Errorf("outline = %q", res.Stdout)
	}
	if !strings.Contains(res.Stdout, "b.py:1: def foo():") {
		t.Errorf("outline missing python decl: %q", res.Stdout)
	}
}

func TestRedirectWritesFile(t *testing.T) {
	r := testRunner(t)
	res := r.Run(context.Background(), "echo persisted > out.txt")
	if res.ExitCode != 0 {
		t.Fatalf("redirect failed: %+v", res)
	}
	data, err := os.ReadFile(filepath.Join(r.Root, "out.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(data)) != "persisted" {
		t.Errorf("file content = %q", data)
	}
}

func TestFenceBlocksEscape(t *testing.T) {
	r := testRunner(t)
	res := r.Run(context.Background(), "cat ../../etc/passwd")
	if res.ExitCode == 0 {
		t.Errorf("fence should have blocked traversal: %+v", res)
	}
}

func TestCDPersists(t *testing.T) {
	r := testRunner(t)
	if res := r.Run(context.Background(), "cd sub"); res.ExitCode != 0 {
		t.Fatalf("cd failed: %+v", res)
	}
	res := r.Run(context.Background(), "pwd")
	if !strings.HasSuffix(strings.TrimSpace(res.Stdout), "sub") {
		t.Errorf("pwd after cd = %q", res.Stdout)
	}
}

func TestCDRefusesEscape(t *testing.T) {
	r := testRunner(t)
	res := r.Run(context.Background(), "cd ../..")
	if res.ExitCode == 0 {
		t.Error("cd should refuse to leave the root fence")
	}
}

func TestBuiltinDisable(t *testing.T) {
	t.Setenv("SAMSH_NO_BUILTIN", "echo")
	if !builtinDisabled("echo") {
		t.Error("echo should be disabled")
	}
	if builtinDisabled("cat") {
		t.Error("cat should stay enabled")
	}
}

// Unsupported flags on a built-in must fall back to the real binary instead of
// being read as a path. Supported shorthand such as `ls -1` and `head -1` must
// still run in-process with the right meaning.
func TestUnsupportedBuiltinFlagFallsBack(t *testing.T) {
	if isWindows() {
		t.Skip("needs coreutils ")
	}
	r := testRunner(t)
	ctx := context.Background()

	res := r.Run(ctx, "ls -R")
	if res.Builtin != "" {
		t.Fatalf("ls -R should fall back, ran built-in: %+v", res)
	}
	res = r.Run(ctx, "head -c 3 log.txt")
	if res.Builtin != "" {
		t.Fatalf("head -c should fall back, ran built-in: %+v", res)
	}

	res = r.Run(ctx, "ls -1")
	if res.Builtin != "ls" || !strings.Contains(res.Stdout, "a.go") {
		t.Fatalf("ls -1 = %+v", res)
	}
	res = r.Run(ctx, "head -1 log.txt")
	if res.Builtin != "head" || strings.TrimSpace(res.Stdout) != "alpha 1" {
		t.Fatalf("head -1 = %+v", res)
	}
	res = r.Run(ctx, "tail -1 log.txt")
	if res.Builtin != "tail" || strings.TrimSpace(res.Stdout) != "gamma 3" {
		t.Fatalf("tail -1 = %+v", res)
	}
	res = r.Run(ctx, "head -n1 log.txt")
	if res.Builtin != "head" || strings.TrimSpace(res.Stdout) != "alpha 1" {
		t.Fatalf("head -n1 = %+v", res)
	}
}

func TestJSONKeys(t *testing.T) {
	r := testRunner(t)
	os.WriteFile(filepath.Join(r.Root, "d.json"), []byte(`{"b":1,"a":2}`), 0o644)
	res := r.Run(context.Background(), "jsonkeys d.json")
	if strings.TrimSpace(res.Stdout) != "a\nb" {
		t.Errorf("jsonkeys = %q", res.Stdout)
	}
}

func TestOrphanPipeDoesNotHang(t *testing.T) {
	if isWindows() {
		t.Skip("unix-only pipe test")
	}
	r := testRunner(t)
	// The background sleep inherits stdout and would hold it open for 30s.
	start := time.Now()
	res := r.Run(context.Background(), "sh -c 'sleep 30 & echo done'")
	elapsed := time.Since(start)
	if elapsed > 5*time.Second {
		t.Fatalf("orphan pipe stalled for %s — grace period not working", elapsed)
	}
	if !strings.Contains(res.Stdout, "done") {
		t.Errorf("stdout = %q", res.Stdout)
	}
}

// TestFenceResolvesSimpleFilename pins down the resolution path used by every
// file-reading built-in. It failed on Windows in CI with an empty result, which
// pointed at fence() rather than at the built-ins themselves.
func TestFenceResolvesSimpleFilename(t *testing.T) {
	r := testRunner(t)

	abs, err := r.fence("a.go")
	if err != nil {
		t.Fatalf("fence(a.go) error: %v (root=%q cwd=%q)", err, r.Root, r.Cwd())
	}
	if !filepath.IsAbs(abs) {
		t.Fatalf("fence returned a non-absolute path: %q", abs)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("fenced path does not exist: %q: %v", abs, err)
	}

	// CachedFile is the accessor every file built-in goes through.
	data, err := r.CachedFile("a.go")
	if err != nil {
		t.Fatalf("CachedFile(a.go): %v (root=%q cwd=%q)", err, r.Root, r.Cwd())
	}
	if !strings.Contains(string(data), "func Hello") {
		t.Fatalf("CachedFile returned wrong content: %q", data)
	}
}

// Unrestricted mode must let an embedder read/write outside Root — a desktop
// app whose operator is the user, not a multi-tenant server.
func TestUnrestrictedAllowsAbsoluteOutsideRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "a.txt")
	if err := os.WriteFile(target, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := NewRunner(Options{Root: root, Unrestricted: true})
	res := r.Run(context.Background(), "cat "+target)
	if res.ExitCode != 0 || strings.Contains(res.Stderr, "fence") {
		t.Fatalf("unrestricted cat failed: %+v", res)
	}
	if strings.TrimSpace(res.Stdout) != "hello" {
		t.Fatalf("unexpected stdout %q", res.Stdout)
	}
	if cd := r.Run(context.Background(), "cd "+outside); cd.ExitCode != 0 {
		t.Fatalf("unrestricted cd failed: %+v", cd)
	}
}

// TestUnrestrictedCDThenRelativePath is the regression test for the bug where
// `cd /outside/root && ls relative/file` resolved the relative path against
// Root instead of Cwd(): fence() ran the withinRoot check even in Unrestricted
// mode, so Cwd() was silently replaced by Root before the path was joined.
func TestUnrestrictedCDThenRelativePath(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	// Create a file outside Root that we can reference by relative path after cd.
	target := filepath.Join(outside, "data.txt")
	if err := os.WriteFile(target, []byte("found\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := NewRunner(Options{Root: root, Unrestricted: true})

	// cd to the outside directory, then reference the file by relative name.
	if res := r.Run(context.Background(), "cd "+outside); res.ExitCode != 0 {
		t.Fatalf("cd failed: %+v", res)
	}
	if r.Cwd() != outside {
		t.Fatalf("Cwd after cd = %q, want %q", r.Cwd(), outside)
	}

	// ls must find the file by relative name.
	res := r.Run(context.Background(), "ls data.txt")
	if res.ExitCode != 0 {
		t.Fatalf("ls data.txt after cd failed: %+v (cwd=%q root=%q)", res, r.Cwd(), r.Root)
	}
	if !strings.Contains(res.Stdout, "data.txt") {
		t.Errorf("ls output = %q, want to contain data.txt", res.Stdout)
	}

	// cat must read the right file.
	res = r.Run(context.Background(), "cat data.txt")
	if res.ExitCode != 0 {
		t.Fatalf("cat data.txt after cd failed: %+v", res)
	}
	if strings.TrimSpace(res.Stdout) != "found" {
		t.Errorf("cat output = %q, want 'found'", res.Stdout)
	}

	// grep must search the right file.
	res = r.Run(context.Background(), "grep -c found data.txt")
	if res.ExitCode != 0 {
		t.Fatalf("grep data.txt after cd failed: %+v", res)
	}
	if strings.TrimSpace(res.Stdout) != "1" {
		t.Errorf("grep -c output = %q, want 1", res.Stdout)
	}

	// The compound form `cd X && ls Y` must also work.
	r2 := NewRunner(Options{Root: root, Unrestricted: true})
	res = r2.Run(context.Background(), "cd "+outside+" && ls data.txt")
	if res.ExitCode != 0 {
		t.Fatalf("compound cd && ls failed: %+v", res)
	}
	if !strings.Contains(res.Stdout, "data.txt") {
		t.Errorf("compound ls output = %q", res.Stdout)
	}
}

// The default stays fenced.
func TestDefaultStaysFenced(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	r := NewRunner(Options{Root: root})
	res := r.Run(context.Background(), "cat "+filepath.Join(outside, "nope.txt"))
	if !strings.Contains(res.Stderr, "fence") && !strings.Contains(res.Err, "fence") {
		t.Fatalf("expected fence rejection, got %+v", res)
	}
}

// On Windows `\` is a path separator, not an escape: an absolute path must
// survive tokenization and reach the built-in intact.
func TestWindowsBackslashPaths(t *testing.T) {
	if !isWindows() {
		t.Skip("windows only")
	}
	r := NewRunner(Options{Unrestricted: true})
	dir := t.TempDir()
	target := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(target, []byte("win\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := r.Run(context.Background(), "cat "+target)
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "win" {
		t.Fatalf("backslash path mangled: %+v", res)
	}
	if cd := r.Run(context.Background(), "cd "+dir); cd.ExitCode != 0 {
		t.Fatalf("cd with backslashes failed: %+v", cd)
	}
}

// `&&` / `||` / `;` must run in-process with shell short-circuit semantics so
// embedders never pay a shell spawn for a command list.
func TestCommandLists(t *testing.T) {
	r := NewRunner(Options{Root: t.TempDir()})
	cases := []struct {
		line string
		want string
		code int
	}{
		{"echo a && echo b", "a\nb", 0},
		{"false && echo no", "", 1},
		{"false || echo fallback", "fallback", 0},
		{"echo one; echo two", "one\ntwo", 0},
		{"echo 'a; b'", "a; b", 0},
		{"echo \"x && y\"", "x && y", 0},
	}
	for _, c := range cases {
		res := r.Run(context.Background(), c.line)
		if strings.TrimSpace(res.Stdout) != c.want {
			t.Errorf("%q → stdout %q, want %q (res %+v)", c.line, res.Stdout, c.want, res)
		}
	}
	// `&&` must not run the right-hand side when the left fails.
	res := r.Run(context.Background(), "false && echo no")
	if strings.Contains(res.Stdout, "no") {
		t.Fatalf("&& did not short-circuit: %+v", res)
	}
	if res.ExitCode != 1 {
		t.Fatalf("exit code not propagated: %+v", res)
	}
	// 每段输出都要保留，不能只剩最后一段（v0.3.4 的 `;` 列表会吞掉前面的 stdout）。
	res = r.Run(context.Background(), "echo one; echo two")
	if strings.TrimSpace(res.Stdout) != "one\ntwo" {
		t.Fatalf("; list lost earlier stdout: %q", res.Stdout)
	}
	// stderr 与 stdout 必须各自成流：`2>` 不能把 stdout 一并吞掉。
	res = r.Run(context.Background(), "echo out; echo err 1>&2")
	if strings.TrimSpace(res.Stdout) != "out" {
		t.Fatalf("stdout polluted/lost with stderr present: stdout=%q stderr=%q", res.Stdout, res.Stderr)
	}
	if !strings.Contains(res.Stderr, "err") {
		t.Fatalf("stderr lost: %+v", res)
	}
	// A semicolon after a failing command still runs the next one.
	res = r.Run(context.Background(), "false; echo after")
	if !strings.Contains(res.Stdout, "after") {
		t.Fatalf("; did not continue: %+v", res)
	}
}

// [FIX fd-dup] `2>&1` & friends: the tokenizer must keep the FD copy in ONE
// token so parseRedirects sees a duplication, not a filename "&1".
func TestTokenizeFDDup(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{`ls x 2>&1`, []string{"ls", "x", "2>&1"}},
		{`ls x >&1`, []string{"ls", "x", ">&1"}},
		{`cmd a 1>&2`, []string{"cmd", "a", "1>&2"}},
		// A file literally named "&1" (rare, but legal when quoted) still wins:
		{`echo hi > '&1'`, []string{"echo", "hi", ">", "&1"}},
	}
	for _, c := range cases {
		got, err := tokenize(c.in)
		if err != nil {
			t.Fatalf("tokenize(%q) error: %v", c.in, err)
		}
		got, _ = splitQuoted(got)
		if len(got) != len(c.want) {
			t.Fatalf("tokenize(%q) = %v, want %v", c.in, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("tokenize(%q) = %v, want %v", c.in, got, c.want)
			}
		}
	}
}

// The regression that started it: a fenced runner used to hard-fail every
// `2>&1` with "path escapes root fence …&1". Now stderr merges into stdout,
// no file named `&1` is created, and the fence is untouched.
func TestFDDupStderrMergedIntoStdout(t *testing.T) {
	r := testRunner(t) // fenced — the old code 400'd here
	out, code, stderr, err := r.execExternalWithTimeout(
		context.Background(), "sh", []string{"-c", "echo out-line; echo err-line >&2"},
		nil, 10*time.Second, true)
	if err != nil {
		t.Fatalf("exec error: %v", err)
	}
	if code != 0 {
		t.Fatalf("exit code = %d, stderr=%q", code, stderr)
	}
	if !strings.Contains(string(out), "out-line") || !strings.Contains(string(out), "err-line") {
		t.Fatalf("merged stdout missing streams: %q", string(out))
	}
	if strings.Contains(string(out), "escapes root fence") {
		t.Fatalf("fd-dup leaked into the fence path: %q", out)
	}
}

// End-to-end through the segment pipeline: `cat missing 2>&1` must surface the
// error text IN stdout (that is what the caller asked for) and never create a
// junk file named `&1` in an unrestricted runner.
func TestFDDupEndToEndNoJunkFile(t *testing.T) {
	r := testRunner(t)
	r.Unrestricted = true // the zagent embedding — the old code wrote a junk `&1` file here
	res := r.Run(context.Background(), "cat definitely-missing-file-xyz 2>&1")
	if res.ExitCode == 0 {
		t.Fatalf("missing cat should fail, got %+v", res)
	}
	if !strings.Contains(res.Stdout, "definitely-missing-file-xyz") {
		t.Fatalf("stderr not merged into stdout: out=%q err=%q", res.Stdout, res.Stderr)
	}
	if strings.Contains(res.Stderr, "escapes root fence") || strings.Contains(res.Stdout, "escapes root fence") {
		t.Fatalf("fence error surfaced for an fd-dup: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(r.Root, "&1")); err == nil {
		t.Fatalf("junk file `&1` was created — stderr went to a file, not the stream")
	}
}

func TestFenceDevNullAndRootSlash(t *testing.T) {
	ctx := context.Background()

	t.Run("devnull under non-root fence", func(t *testing.T) {
		r := NewRunner(Options{Root: t.TempDir()})
		res := r.Run(ctx, "echo hi 2>/dev/null")
		if res.ExitCode != 0 || res.Err != "" {
			t.Fatalf("exit=%d err=%q stderr=%q", res.ExitCode, res.Err, res.Stderr)
		}
		if strings.TrimSpace(res.Stdout) != "hi" {
			t.Fatalf("stdout=%q", res.Stdout)
		}
	})

	t.Run("devnull stdin under root slash", func(t *testing.T) {
		r := NewRunner(Options{Root: "/"})
		res := r.Run(ctx, "echo hi 2>/dev/null")
		if res.ExitCode != 0 || res.Err != "" {
			t.Fatalf("exit=%d err=%q stderr=%q", res.ExitCode, res.Err, res.Stderr)
		}
		if strings.TrimSpace(res.Stdout) != "hi" {
			t.Fatalf("stdout=%q", res.Stdout)
		}
	})

	t.Run("absolute path under root slash", func(t *testing.T) {
		r := NewRunner(Options{Root: "/"})
		res := r.Run(ctx, "echo x >/dev/null")
		if res.ExitCode != 0 || res.Err != "" {
			t.Fatalf("exit=%d err=%q stderr=%q", res.ExitCode, res.Err, res.Stderr)
		}
	})

	t.Run("stderr file redirect keeps stdout (builtin)", func(t *testing.T) {
		r := NewRunner(Options{Root: t.TempDir()})
		res := r.Run(ctx, "echo hi 2>/dev/null")
		if res.ExitCode != 0 || res.Err != "" {
			t.Fatalf("exit=%d err=%q stderr=%q", res.ExitCode, res.Err, res.Stderr)
		}
		if strings.TrimSpace(res.Stdout) != "hi" {
			t.Fatalf("stdout=%q", res.Stdout)
		}
	})

	t.Run("stderr file redirect keeps stdout (external)", func(t *testing.T) {
		r := NewRunner(Options{Root: t.TempDir(), Unrestricted: true})
		res := r.Run(ctx, "printf hi 2>/dev/null")
		if res.ExitCode != 0 || res.Err != "" {
			t.Fatalf("exit=%d err=%q stderr=%q", res.ExitCode, res.Err, res.Stderr)
		}
		if strings.TrimSpace(res.Stdout) != "hi" {
			t.Fatalf("stdout=%q", res.Stdout)
		}
	})

	t.Run("stderr file redirect captures stderr to file", func(t *testing.T) {
		r := NewRunner(Options{Root: t.TempDir()})
		// ls writes ONLY to stderr here; the redirect must land it in
		// err.txt (inside the fence root), which cat then prints.
		// ls writes ONLY to stderr here; the redirect must land it in
		// err.txt (inside the fence root), which cat then prints. The probe
		// path is RELATIVE on purpose: a fenced runner rejects absolute
		// argument paths outside its root by design.
		res := r.Run(ctx, "ls no-such-file-xyz 2>err.txt ; cat err.txt")
		if res.ExitCode != 0 || res.Err != "" {
			t.Fatalf("exit=%d err=%q stderr=%q", res.ExitCode, res.Err, res.Stderr)
		}
		if strings.TrimSpace(res.Stdout) == "" {
			t.Fatalf("stdout empty — stderr redirect did not capture: stderr=%q", res.Stderr)
		}
		// ls error text differs across platforms ("No such file" vs
		// "no such file") — compare case-insensitively.
		if !strings.Contains(strings.ToLower(res.Stdout), "no such file") {
			t.Fatalf("stdout=%q", res.Stdout)
		}
	})

	t.Run("fence still rejects outside paths", func(t *testing.T) {
		out := t.TempDir()
		inner := filepath.Join(out, "fence")
		if err := os.MkdirAll(inner, 0o755); err != nil {
			t.Fatal(err)
		}
		r := NewRunner(Options{Root: inner})
		res := r.Run(ctx, "echo hi > /etc/samsh_fence_probe")
		if res.ExitCode == 0 || res.Err == "" {
			t.Fatalf("expected fence rejection, got exit=%d err=%q", res.ExitCode, res.Err)
		}
	})
}

// [v0.3.6] 变量展开：`echo $HOME` 曾经打印字面量 "$HOME"，让 agent 以为
// shell 是模拟的（PC Guy 会话里的原话：「echo "test $HOME" 输出 test $HOME，
// 没有展开，这个 shell 可能不是 bash」）。
func TestVarExpansion(t *testing.T) {
	r := NewRunner(Options{Root: t.TempDir()})
	t.Setenv("SAMSH_T1", "abc")
	cases := []struct{ line, want string }{
		{`echo $SAMSH_T1`, "abc\n"},
		{`echo ${SAMSH_T1}`, "abc\n"},
		{`echo "v=$SAMSH_T1"`, "v=abc\n"},
		{`echo '$SAMSH_T1'`, "$SAMSH_T1\n"},
		{`echo \$SAMSH_T1`, "$SAMSH_T1\n"},
		{`echo ${SAMSH_UNSET_VAR:-def}`, "def\n"},
		{`echo a${SAMSH_UNSET_VAR}b`, "ab\n"},
	}
	for _, c := range cases {
		if isWindows() && c.line == `echo \$SAMSH_T1` {
			// Windows 上 `\` 是路径分隔符，不是转义符（见 backslashEscapes），
			// 所以 `\$X` 原样保留。
			continue
		}
		got := r.Run(context.Background(), c.line).Stdout
		if got != c.want {
			t.Fatalf("%s => %q want %q", c.line, got, c.want)
		}
	}
	// $? 要跟着上一条命令走
	res := r.Run(context.Background(), `false; echo $?`)
	if strings.TrimSpace(res.Stdout) != "1" {
		t.Fatalf("$? => %q want 1", res.Stdout)
	}
	// $PWD 跟着内置 cd 走（cd 不改进程环境）
	sub := filepath.Join(r.Cwd(), "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	r.Run(context.Background(), `cd sub`)
	if got := strings.TrimSpace(r.Run(context.Background(), `echo $PWD`).Stdout); got != sub {
		t.Fatalf("$PWD => %q want %q", got, sub)
	}
}

// [v0.3.6] ls -l 必须是 GNU 列序（mode 链接 owner group size 月日 时间 名字），
// 名字在最后。以前打成 "12-12 19:36 4096 drwxr-xr-x name"。
func TestLsLongGNUOrder(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := NewRunner(Options{Root: dir})
	out := r.Run(context.Background(), `ls -l`).Stdout
	// [v0.3.8] GNU lists "total <blocks>" first; the entry line is the last one.
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	line := lines[len(lines)-1]
	if !strings.HasPrefix(lines[0], "total ") {
		t.Fatalf("missing total line: %q", out)
	}
	if !strings.HasSuffix(line, " a.go") {
		t.Fatalf("name must be last: %q", line)
	}
	fields := strings.Fields(line)
	if len(fields) < 8 {
		t.Fatalf("too few fields: %q", line)
	}
	// Windows 没有 POSIX 权限位：Go 统一报 -rw-rw-rw-，所以只在 POSIX 上钉死。
	if !isWindows() && fields[0] != "-rw-r--r--" {
		t.Fatalf("mode first: %q", fields[0])
	}
	if !strings.Contains(line, " 1 ") {
		t.Fatalf("size column missing: %q", line)
	}
}

// [v0.3.9] GNU find 谓词改由内置可移植实现处理：Windows 上没有 GNU find，
// PATH 里的 find.exe 是"在文件里搜字符串"，委派等于静默错结果。
func TestFindHandlesGNUInline(t *testing.T) {
	if !builtinHandles("find", []string{".", "-name", "*.go"}) {
		t.Fatal("-name 必须走内置可移植实现")
	}
	if !builtinHandles("find", []string{".", "-maxdepth", "1", "-type", "f"}) {
		t.Fatal("-maxdepth/-type 必须走内置")
	}
	if builtinHandles("find", []string{".", "-exec", "echo", "{}", ";"}) {
		t.Fatal("-exec 必须交系统 find（超出内置子集）")
	}
}

// TestTildeExpansion — [v0.3.7] a leading ~ / ~/… must resolve to $HOME.
// The on-device report: `for d in ~/.samcommand; do [ -e "$d" ] && echo $d; done`
// printed nothing although the directory existed — "~ 不展开".
func TestTildeExpansion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".samcommand"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := NewRunner(Options{Root: home})
	if got := strings.TrimSpace(r.Run(context.Background(), `echo ~`).Stdout); got != home {
		t.Fatalf("echo ~ = %q want %q", got, home)
	}
	got := r.Run(context.Background(), `for d in ~/.samcommand; do [ -e "$d" ] && echo "YES:$d"; done`).Stdout
	if !strings.Contains(got, "YES:"+home+"/.samcommand") {
		t.Fatalf("tilde test -e failed: %q", got)
	}
	if got := r.Run(context.Background(), `echo ~root/x`).Stdout; !strings.Contains(got, "~root/x") {
		t.Fatalf("~user must stay literal: %q", got)
	}
}

// [v0.3.8] 差分测试（samsh vs bash，85 条）暴露的这一批：多参数 ls、wc -w、
// ls -l 的 total 行、引号感知通配、export/VAR=val、${VAR##*/}、管道退出码。
func TestV038DiffRegressions(t *testing.T) {
	dir := t.TempDir()
	r := NewRunner(Options{Root: dir})
	run := func(cmd string) Result { return r.Run(context.Background(), cmd) }

	if res := run(`echo a > a.txt; echo b > b.txt`); res.ExitCode != 0 {
		t.Fatalf("setup: %+v", res)
	}
	// 1. `ls *.txt` 必须列出每个匹配，而不是只列第一个
	if got := run(`ls *.txt`).Stdout; got != "a.txt\nb.txt\n" {
		t.Errorf("ls *.txt = %q", got)
	}
	// 2. wc -w / -c 不能把标志当文件名
	if got := run(`echo one two three | wc -w`).Stdout; got != "3\n" {
		t.Errorf("wc -w = %q", got)
	}
	// 3. ls -l 先打 total 行（GNU 行序），`| wc -l` 才对得上
	if out := run(`ls -l`).Stdout; !strings.HasPrefix(out, "total ") {
		t.Errorf("ls -l must start with total: %q", out)
	}
	// 4. 引号里的通配符不许展开（find -name "*.txt"）
	if got := run(`find . -maxdepth 1 -name "*.txt"`); got.ExitCode != 0 || !strings.Contains(got.Stdout, "./a.txt") {
		t.Errorf("quoted glob: rc=%d out=%q err=%q", got.ExitCode, got.Stdout, got.Stderr)
	}
	// 5. 变量赋值与 export 在会话内生效
	if got := run(`x=5; echo $x`).Stdout; got != "5\n" {
		t.Errorf("x=5: %q", got)
	}
	if got := run(`export SAM_T=7; echo $SAM_T`).Stdout; got != "7\n" {
		t.Errorf("export: %q", got)
	}
	// 6. ${VAR##*/}：`*` 必须能跨 `/`
	if got := run(`echo ${HOME##*/}`).Stdout; got == "" || strings.Contains(got, "/") {
		t.Errorf("${HOME##*/} = %q", got)
	}
	// 7. 管道退出码取末段
	if got := run(`ls nope 2>&1 | wc -l`); got.ExitCode != 0 {
		t.Errorf("pipeline rc must be last stage, got %d", got.ExitCode)
	}
	// 8. `2>&1` 是操作符，不能变成 ls 的参数
	if got := run(`ls nope 2>&1`); strings.Contains(got.Stdout+got.Stderr, "2>&1") &&
		!strings.Contains(got.Stderr, "cannot access 'nope'") {
		t.Errorf("2>&1 leaked as argument: %q|%q", got.Stdout, got.Stderr)
	}
	// 9. 双引号里的变量仍要展开（splitPipelines 重引号不能改成单引号）
	if got := run(`echo "x $HOME"`).Stdout; strings.Contains(got, "$HOME") {
		t.Errorf("quoted var not expanded: %q", got)
	}
}

// [v0.3.9] Windows/macOS 真机上暴露的一批：这些命令在 Windows 上根本不存在
// （printf/awk/diff/sha256sum/test/find/sed），在 macOS 上是 BSD 变体
// （sed -i 报 invalid command code）。全部按 POSIX 语义内置，三平台一致。
func TestV039PortableCore(t *testing.T) {
	dir := t.TempDir()
	r := NewRunner(Options{Root: dir})
	run := func(cmd string) Result { return r.Run(context.Background(), cmd) }

	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.txt", "alpha 1\nbeta 2\ngamma 3\n")

	cases := []struct{ cmd, want string }{
		{`printf "%s-%s\n" a b`, "a-b\n"},
		{`printf "x\ny\n" | tail -1`, "y\n"},
		{`awk '{print $2}' a.txt`, "1\n2\n3\n"},
		{`awk -F" " '{print $1}' a.txt`, "alpha\nbeta\ngamma\n"},
		{`awk '{print NF}' a.txt`, "2\n2\n2\n"},
		{`sed -n "1,2p" a.txt`, "alpha 1\nbeta 2\n"},
		{`sed "s/alpha/A/" a.txt`, "A 1\nbeta 2\ngamma 3\n"},
		{`sed "s/\([a-z]*\) \([0-9]\)/\2-\1/" a.txt`, "1-alpha\n2-beta\n3-gamma\n"},
		{`find . -name "*.txt"`, "./a.txt\n"},
		{`find . -maxdepth 1 -type f -name "a*"`, "./a.txt\n"},
		{`[ -f a.txt ] && echo file`, "file\n"},
		{`[ 3 -gt 2 ] && echo gt`, "gt\n"},
		{`[ "a" != "b" ] && echo ne`, "ne\n"},
		{`test -z "" && echo empty`, "empty\n"},
		{`echo $((1+2))`, "3\n"},
		{`echo "n=$((3*4))"`, "n=12\n"},
		{`echo "$(echo nested)"`, "nested\n"},
		{`for f in a.txt b.txt; do echo "F=$f"; done`, "F=a.txt\nF=b.txt\n"},
		{`if [ -f a.txt ]; then echo has; fi`, "has\n"},
		{`if [ -f nope ]; then echo a; else echo b; fi`, "b\n"},
	}
	for _, c := range cases {
		if got := run(c.cmd).Stdout; got != c.want {
			t.Errorf("%s\n got %q\nwant %q", c.cmd, got, c.want)
		}
	}

	// diff：相同返回 0，不同返回 1
	if res := run(`cp a.txt b.txt; diff a.txt b.txt`); res.ExitCode != 0 {
		t.Errorf("diff same: rc=%d %q", res.ExitCode, res.Stdout)
	}
	write("c.txt", "alpha 1\n")
	if res := run(`diff a.txt c.txt`); res.ExitCode != 1 {
		t.Errorf("diff differ: rc=%d", res.ExitCode)
	}
	// 校验和：与 Go 标准库一致
	sum := run(`sha256sum a.txt`).Stdout
	if len(strings.Fields(sum)) != 2 || len(strings.Fields(sum)[0]) != 64 || !strings.HasSuffix(sum, "  a.txt\n") {
		t.Errorf("sha256sum format: %q", sum)
	}
	// /dev/null 重定向必须在所有平台成功（Windows 上是 NUL）
	if res := run(`sha256sum a.txt >/dev/null; echo rc=$?`); res.Stdout != "rc=0\n" {
		t.Errorf("devnull redirect: %q", res.Stdout)
	}
	// basename/dirname 用 POSIX 规则（不受宿主机分隔符影响）
	if got := run(`dirname /a/b/c.txt`).Stdout; got != "/a/b\n" {
		t.Errorf("dirname: %q", got)
	}
	if got := run(`basename /a/b/c.txt`).Stdout; got != "c.txt\n" {
		t.Errorf("basename: %q", got)
	}
}

// [v0.3.9 tilde-redirect] 真机上 agent 写 `printf x > ~/f` 时被 fence 拒为
// "path escapes root fence /"，因为 `~` 没展开。这条错误会把整条命令判失败。
func TestTildeRedirectAndNewBuiltins(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	// Windows 上 filepath.Clean("/") 是*当前盘*的根，~ 落在别的盘时会被
	// fence 拒掉。这里按 HOME 所在卷取根。
	root := "/"
	if isWindows() {
		root = filepath.VolumeName(dir) + `\`
	}
	r := NewRunner(Options{Root: root})
	run := func(cmd string) Result { return r.Run(context.Background(), cmd) }

	if res := run(`printf "hi\n" > ~/log.txt`); res.ExitCode != 0 {
		t.Fatalf("tilde redirect rc=%d %q %q", res.ExitCode, res.Stdout, res.Stderr)
	}
	if res := run(`cat ~/log.txt`); res.Stdout != "hi\n" {
		t.Fatalf("tilde read: %q", res.Stdout)
	}
	// tee / sleep / xargs / chmod 必须在所有平台可用（Windows 上原本不存在）
	if res := run(`echo abc | tee ~/t.txt`); res.Stdout != "abc\n" || res.ExitCode != 0 {
		t.Fatalf("tee: %q rc=%d", res.Stdout, res.ExitCode)
	}
	if res := run(`cat ~/t.txt`); res.Stdout != "abc\n" {
		t.Fatalf("tee file: %q", res.Stdout)
	}
	if res := run(`sleep 0.01; echo slept`); res.Stdout != "slept\n" {
		t.Fatalf("sleep: %q", res.Stdout)
	}
	if res := run(`printf "a.txt\nb.txt\n" | xargs echo GOT`); res.Stdout != "GOT a.txt b.txt\n" {
		t.Fatalf("xargs: %q", res.Stdout)
	}
	if res := run(`chmod +x ~/t.txt; echo rc=$?`); res.Stdout != "rc=0\n" {
		t.Fatalf("chmod: %q", res.Stdout)
	}
}

// TestSourceAndDotGotoRealShell: `source`, `.`, and `eval` are shell built-ins
// samsh does not implement. They must be handed to the real shell so that
// `source venv/bin/activate && python server.py` actually runs python instead
// of failing with "source: not found" (exit 127) and short-circuiting.
func TestSourceAndDotGotoRealShell(t *testing.T) {
	if isWindows() {
		t.Skip("needs POSIX shell")
	}
	r := NewRunner(Options{Root: t.TempDir(), Unrestricted: true})

	// `source` must go to real shell (not exit 127 "source: not found").
	res := r.Run(context.Background(), "source /dev/null && echo ok")
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "ok") {
		t.Errorf("source /dev/null && echo ok: exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}

	// `.` (dot) must also go to real shell.
	res = r.Run(context.Background(), ". /dev/null && echo ok")
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "ok") {
		t.Errorf(". /dev/null && echo ok: exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}

	// `eval` must go to real shell.
	res = r.Run(context.Background(), `eval "echo hello"`)
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "hello") {
		t.Errorf(`eval "echo hello": exit=%d stdout=%q`, res.ExitCode, res.Stdout)
	}

	// `nohup CMD && CMD` must go to real shell (job control + state).
	// Use `nohup true` so it works even without `setsid` in PATH.
	res = r.Run(context.Background(), "nohup true && echo done")
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "done") {
		t.Errorf("nohup true && echo done: exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}
}

// TestNeedsRealShellBuiltinDetection tests the detection logic directly.
func TestNeedsRealShellBuiltinDetection(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{"source venv/bin/activate", true},
		{"source venv/bin/activate && python server.py", true},
		{". ./env.sh", true},
		{". /etc/profile", true},
		{"eval 'echo hi'", true},
		{"exec python server.py", true},
		{"nohup setsid echo hi && echo done", true},
		{"setsid echo hi && echo done", true},
		// Not shell builtins:
		{"./script.sh", false},
		{"echo hello", false},
		{"ls -la", false},
		{"cat file.txt | grep foo", false},
		{"cd /tmp && ls", false},
	}
	for _, c := range cases {
		got := needsRealShell(c.line)
		if got != c.want {
			t.Errorf("needsRealShell(%q) = %v, want %v", c.line, got, c.want)
		}
	}
}

// [v0.3.11 cd-mark] stripCD re-joined tokenizer output including the internal
// quote mark, so `cd "my dir"` reached doCD as "\x01my dir" and failed with
// "no such directory". On Windows every backslash path carries the mark, which
// broke `cd C:\...` outright.
func TestCDQuotedPathAndQuotedMarkName(t *testing.T) {
	base := t.TempDir()
	quoted := filepath.Join(base, "with space")
	if err := os.MkdirAll(quoted, 0o755); err != nil {
		t.Fatal(err)
	}
	r := NewRunner(Options{Root: base})
	if res := r.Run(context.Background(), `cd "with space"`); res.ExitCode != 0 {
		t.Fatalf("cd quoted dir failed: %+v", res)
	}
	if r.Cwd() != quoted {
		t.Fatalf("Cwd = %q, want %q", r.Cwd(), quoted)
	}
	if isWindows() {
		return
	}
	// A real \x01 inside a directory name must survive: it is a legal Unix
	// filename byte, not only a tokenizer marker.
	special := filepath.Join(base, "ctl\x01dir")
	if err := os.MkdirAll(special, 0o755); err != nil {
		t.Skipf("filesystem rejects control chars: %v", err)
	}
	r2 := NewRunner(Options{Root: base, Unrestricted: true})
	if res := r2.Run(context.Background(), "cd "+special); res.ExitCode != 0 {
		t.Fatalf("cd control-char dir failed: %+v", res)
	}
	if r2.Cwd() != special {
		t.Fatalf("Cwd = %q, want %q", r2.Cwd(), special)
	}
}

// [v0.3.13] echo -e/-n/-E regressions: `echo -e "a\nb"` used to print the
// literal "-e a\nb", corrupting every downstream pipe.
func TestEchoEscapes(t *testing.T) {
	r := testRunner(t)
	cases := []struct {
		cmd  string
		want string
	}{
		{`echo -e "a\nb"`, "a\nb\n"},
		{`echo -n noNewline`, "noNewline"},
		{`echo -en "x\tz"`, "x\tz"},
		{`echo -ne "p\nq"`, "p\nq"},
		{`echo -E "a\nb"`, "a\\nb\n"}, // -E keeps escapes literal
		{`echo -e -E '\n'`, "\\n\n"},
		{`echo --`, "--\n"}, // GNU echo prints -- literally
		{`echo -x`, "-x\n"}, // unknown flag is text, not consumed
		{`echo -`, "-\n"},   // bare dash is text
		{`echo plain`, "plain\n"},
	}
	for _, c := range cases {
		res := r.Run(context.Background(), c.cmd)
		if res.Stdout != c.want {
			t.Errorf("%s: stdout = %q, want %q", c.cmd, res.Stdout, c.want)
		}
	}
}

// [v0.3.13] grep -l / --include / -q regressions: -l was swallowed by the
// unknown-flag branch, so `grep -rl pat .` printed matching lines instead of
// the file list.
func TestGrepListFilesAndFilters(t *testing.T) {
	r := testRunner(t)
	res := r.Run(context.Background(), `grep -rl func .`)
	if strings.Contains(res.Stdout, "func") {
		t.Errorf("-l printed line content: %q", res.Stdout)
	}
	if !strings.Contains(res.Stdout, "a.go") || !strings.Contains(res.Stdout, "sub/c.go") {
		t.Errorf("-l missing files: %q", res.Stdout)
	}
	if res.ExitCode != 0 {
		t.Errorf("exit = %d", res.ExitCode)
	}

	res = r.Run(context.Background(), `grep -l beta log.txt`)
	if res.Stdout != "log.txt\n" {
		t.Errorf("single-file -l = %q", res.Stdout)
	}

	res = r.Run(context.Background(), `grep -rl func . --include=*.py`)
	if res.ExitCode != 1 || res.Stdout != "" {
		t.Errorf("--include=*.py should have no match: rc=%d out=%q", res.ExitCode, res.Stdout)
	}
	res = r.Run(context.Background(), `grep -rl def . --include=*.py`)
	// [v0.3.14] recursive results carry the user-supplied root prefix now,
	// matching GNU: `grep -rl pat .` prints ./b.py, not b.py.
	if res.Stdout != "./b.py\n" {
		t.Errorf("--include=*.py = %q, want ./b.py", res.Stdout)
	}
	res = r.Run(context.Background(), `grep -rl func . --exclude=c.go`)
	if !strings.Contains(res.Stdout, "a.go") || strings.Contains(res.Stdout, "sub/c.go") {
		t.Errorf("--exclude broken: %q", res.Stdout)
	}

	res = r.Run(context.Background(), `grep -q beta log.txt`)
	if res.ExitCode != 0 || res.Stdout != "" {
		t.Errorf("-q match: rc=%d out=%q", res.ExitCode, res.Stdout)
	}
	res = r.Run(context.Background(), `grep -q zzzz log.txt`)
	if res.ExitCode != 1 || res.Stdout != "" {
		t.Errorf("-q no-match: rc=%d out=%q", res.ExitCode, res.Stdout)
	}
}

// [v0.3.13] tr SET syntax: ranges (a-z) and classes ([:lower:]).
func TestTrRangesAndClasses(t *testing.T) {
	r := testRunner(t)
	res := r.Run(context.Background(), `cat log.txt | tr a-z A-Z`)
	if res.Stdout != "ALPHA 1\nBETA 2\nGAMMA 3\n" {
		t.Errorf("tr range = %q", res.Stdout)
	}
	res = r.Run(context.Background(), `cat log.txt | tr [:lower:] [:upper:]`)
	if res.Stdout != "ALPHA 1\nBETA 2\nGAMMA 3\n" {
		t.Errorf("tr class = %q", res.Stdout)
	}
	res = r.Run(context.Background(), `echo abc | tr abc x-y`)
	if res.Stdout != "xyy\n" {
		t.Errorf("tr shorter TO = %q, want xyy", res.Stdout)
	}
	res = r.Run(context.Background(), `echo "a b" | tr " " "\n"`)
	if res.Stdout != "a\nb\n" {
		t.Errorf("tr escape = %q", res.Stdout)
	}
}

// [v0.3.14] tr POSIX modes: -d/-s/-c were never parsed — `tr -d l` used to
// read the SET pair ("-d","l") and translate nothing ("hello" → "hello").
func TestTrDeleteSqueezeComplement(t *testing.T) {
	r := testRunner(t)
	run := func(cmd string) Result { return r.Run(context.Background(), cmd) }
	if got := run(`echo hello | tr -d l`); got.Stdout != "heo\n" {
		t.Errorf("tr -d = %q, want heo", got.Stdout)
	}
	if got := run(`echo hello | tr --delete l`); got.Stdout != "heo\n" {
		t.Errorf("tr --delete = %q, want heo", got.Stdout)
	}
	if got := run(`echo aabbbcc | tr -s ab`); got.Stdout != "abcc\n" {
		t.Errorf("tr -s = %q, want abcc", got.Stdout)
	}
	if got := run(`echo abc123 | tr -d [:digit:]`); got.Stdout != "abc\n" {
		t.Errorf("tr -d class = %q, want abc", got.Stdout)
	}
	// -cd keeps digits only; GNU deletes the trailing newline too
	if got := run(`echo abc123 | tr -cd [:digit:]`); got.Stdout != "123" {
		t.Errorf("tr -cd = %q, want 123 (no trailing newline)", got.Stdout)
	}
	// two sets with -s: translate first, then squeeze SET2
	if got := run(`echo aa bb | tr -s ab xy`); got.Stdout != "x y\n" {
		t.Errorf("tr -s two sets = %q, want 'x y'", got.Stdout)
	}
	// -d with -s: delete SET1, then squeeze SET2
	if got := run(`echo aaxbb | tr -ds a x`); got.Stdout != "xbb\n" {
		t.Errorf("tr -ds = %q, want xbb", got.Stdout)
	}
	// complement translate: runes outside SET1 take the last rune of SET2
	// (GNU translates the trailing newline too — no trailing \n in output)
	if got := run(`echo abc123 | tr -c [:digit:] x`); got.Stdout != "xxx123x" {
		t.Errorf("tr -c = %q, want xxx123x", got.Stdout)
	}
	// the v0.3.13 translate behaviour must survive the rewrite
	if got := run(`cat log.txt | tr a-z A-Z`); got.Stdout != "ALPHA 1\nBETA 2\nGAMMA 3\n" {
		t.Errorf("tr translate = %q", got.Stdout)
	}
	// unknown flags fall back to the external binary
	if builtinHandles("tr", []string{"-t", "ab", "xy"}) {
		t.Error("tr -t should fall back to external")
	}
	if !builtinHandles("tr", []string{"-d", "l"}) {
		t.Error("tr -d should stay in-process")
	}
	if !builtinHandles("tr", []string{"a-z", "A-Z"}) {
		t.Error("plain tr should stay in-process")
	}
}

// [v0.3.14] GNU parity: `ls /missing` reports exit 2 with "cannot access"
// on stderr — whether the fence rejects the absolute path first or os.Stat
// does. It used to be exit 1 with a fence error, so `ls /nope; echo $?`
// printed rc=1 where bash prints rc=2.
func TestLsNonexistentExitCode(t *testing.T) {
	r := testRunner(t)
	res := r.Run(context.Background(), `ls /no_such_path_zzz`)
	if res.ExitCode != 2 {
		t.Errorf("missing abs: rc=%d, want 2", res.ExitCode)
	}
	if strings.Contains(res.Stdout, "cannot access") {
		t.Errorf("message leaked to stdout: %q", res.Stdout)
	}
	if !strings.Contains(res.Stderr, "cannot access '/no_such_path_zzz'") {
		t.Errorf("stderr missing GNU wording: %q", res.Stderr)
	}
	res = r.Run(context.Background(), `ls nope_missing`)
	if res.ExitCode != 2 || !strings.Contains(res.Stderr, "cannot access 'nope_missing'") {
		t.Errorf("missing rel: rc=%d stderr=%q", res.ExitCode, res.Stderr)
	}
	// composite command: $? must carry the builtin's exit code
	res = r.Run(context.Background(), `ls /no_such_path_zzz; echo rc=$?`)
	if res.Stdout != "rc=2\n" {
		t.Errorf("composite stdout=%q, want 'rc=2'", res.Stdout)
	}
}

// [v0.3.14] grep -r labels walked files with the user-supplied root prefix
// the way GNU does: "./a.go" for root ".", "sub/c.go" for root "sub".
func TestGrepRecursivePathPrefix(t *testing.T) {
	r := testRunner(t)
	res := r.Run(context.Background(), `grep -rl Hello . --include=*.go`)
	if res.Stdout != "./a.go\n" {
		t.Errorf("grep -rl . = %q, want ./a.go", res.Stdout)
	}
	res = r.Run(context.Background(), `grep -rl Nested sub`)
	if res.Stdout != "sub/c.go\n" {
		t.Errorf("grep -rl sub = %q, want sub/c.go", res.Stdout)
	}
	res = r.Run(context.Background(), `grep -r Hello . --include=*.go`)
	if res.Stdout != "./a.go:func Hello() {}\n" {
		t.Errorf("grep -r . = %q", res.Stdout)
	}
}

// [v0.3.13] stat/sum gate: flags (stat) and file operands (sum) must fall
// back to the real binaries on every entry path, including RunArgv.
func TestStatAndSumFallback(t *testing.T) {
	if builtinHandles("stat", []string{"-c", "%s", "log.txt"}) {
		t.Error("stat -c should fall back to external")
	}
	if !builtinHandles("stat", []string{"log.txt"}) {
		t.Error("plain stat should stay in-process")
	}
	if builtinHandles("sum", []string{"log.txt"}) {
		t.Error("sum with a file operand should fall back (POSIX checksum)")
	}
	if !builtinHandles("sum", []string{}) {
		t.Error("piped sum (no operands) should stay in-process")
	}

	r := testRunner(t)
	// RunArgv used to skip the builtinHandles gate entirely.
	res := r.RunArgv(context.Background(), []string{"stat", "-c", "%s", "log.txt"})
	if res.Builtin == "stat" {
		t.Errorf("RunArgv stat -c hit the builtin: %q", res.Stdout)
	}
	if strings.Contains(res.Stdout, "no such file") {
		t.Errorf("RunArgv stat -c printed builtin garbage: %q", res.Stdout)
	}
	// Piped number-summing keeps working through the builtin.
	res = r.Run(context.Background(), `seq 1 10 | sum`)
	if strings.TrimSpace(res.Stdout) != "55" {
		t.Errorf("seq 1 10 | sum = %q, want 55", res.Stdout)
	}
}
