package samshcore

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The four cases below are the exact traps an agent hit while driving PC Guy
// with the old engine. Each one used to cost a round trip of guessing.

func TestSplitTimeoutPrefix(t *testing.T) {
	cases := []struct {
		line string
		rest string
		want time.Duration
		ok   bool
	}{
		{"timeout 35 ./whvbz.exe", "./whvbz.exe", 35 * time.Second, true},
		{"timeout 1500ms ./a.sh", "./a.sh", 1500 * time.Millisecond, true},
		{"timeout 2m go test ./...", "go test ./...", 2 * time.Minute, true},
		// cmd.exe's own sleep builtin: must stay untouched.
		{"timeout /t 5", "timeout /t 5", 0, false},
		{"timeout", "timeout", 0, false},
		{"echo timeout 5", "echo timeout 5", 0, false},
	}
	for _, c := range cases {
		rest, d, ok := splitTimeoutPrefix(c.line)
		if ok != c.ok || rest != c.rest || d != c.want {
			t.Errorf("splitTimeoutPrefix(%q) = (%q, %v, %v), want (%q, %v, %v)",
				c.line, rest, d, ok, c.rest, c.want, c.ok)
		}
	}
}

// `timeout 30 <cmd>` must actually bound the run instead of hitting the Windows
// sleep builtin, and a timeout must be reported rather than silently swallowed.
func TestTimeoutPrefixEnforcesDeadline(t *testing.T) {
	r := NewRunner(Options{})
	res := r.Run(context.Background(), "timeout 1 sh -c 'sleep 5'")
	if !res.TimedOut {
		t.Fatalf("expected timeout, got exit=%d err=%q stderr=%q", res.ExitCode, res.Err, res.Stderr)
	}
}

// A double-quoted `\n` is literal in POSIX shells. Translating it to a real
// newline silently corrupted every generated script.
func TestDoubleQuoteKeepsBackslashLiteral(t *testing.T) {
	r := NewRunner(Options{})
	res := r.Run(context.Background(), `echo "line1\nline2"`)
	if res.ExitCode != 0 {
		t.Fatalf("echo failed: %+v", res)
	}
	if strings.Contains(strings.TrimRight(res.Stdout, "\n"), "\n") {
		t.Fatalf("\\n was expanded into a newline: %q", res.Stdout)
	}
	if !strings.Contains(res.Stdout, `line1\nline2`) {
		t.Fatalf("expected literal \\n, got %q", res.Stdout)
	}
}

// `write` is the supported replacement for heredocs.
func TestWriteBuiltin(t *testing.T) {
	dir := t.TempDir()
	r := NewRunner(Options{Root: dir})
	res := r.Run(context.Background(), "write sub/a.txt \"one\ntwo\"")
	if res.ExitCode != 0 {
		t.Fatalf("write failed: %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(dir, "sub", "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "one\ntwo" {
		t.Fatalf("content = %q, want two real lines", string(got))
	}
	// Append mode keeps the earlier bytes.
	if res := r.Run(context.Background(), "write -a sub/a.txt more"); res.ExitCode != 0 {
		t.Fatalf("append failed: %+v", res)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "sub", "a.txt")); !strings.HasSuffix(string(got), "more") {
		t.Fatalf("append lost data: %q", string(got))
	}
}

func TestNormalizeShell(t *testing.T) {
	for _, in := range []string{"", "auto", "AUTO"} {
		if out, err := NormalizeShell(in); err != nil || out != "" {
			t.Errorf("NormalizeShell(%q) = (%q, %v), want empty", in, out, err)
		}
	}
	if out, err := NormalizeShell("ps"); err != nil || out != "powershell" {
		t.Errorf("NormalizeShell(ps) = (%q, %v)", out, err)
	}
	if _, err := NormalizeShell("fish"); err == nil {
		t.Error("expected an error for an unknown shell")
	}
}

func TestForcedShellOnly(t *testing.T) {
	for _, m := range []string{"cmd", "cmd.exe", "powershell", "pwsh"} {
		if !ForcedShellOnly(m) {
			t.Errorf("ForcedShellOnly(%q) = false, want true", m)
		}
	}
	for _, m := range []string{"", "auto", "bash", "sh"} {
		if ForcedShellOnly(m) {
			t.Errorf("ForcedShellOnly(%q) = true, want false", m)
		}
	}
}

// /c/govm only resolves while the line is parsed as POSIX; rewriting it to
// C:\govm keeps `cd /c/govm` working in both modes.
func TestNormalizeMSYSPath(t *testing.T) {
	if !isWindows() {
		if _, ok := normalizeMSYSPath("/c/govm"); ok {
			t.Fatal("MSYS rewriting must be Windows-only")
		}
		return
	}
	cases := map[string]string{
		`/c/govm`:          `C:\govm`,
		`/cygdrive/d/work`: `D:\work`,
		`/c`:               `C:\`,
	}
	for in, want := range cases {
		got, ok := normalizeMSYSPath(in)
		if !ok || got != want {
			t.Errorf("normalizeMSYSPath(%q) = (%q, %v), want %q", in, got, ok, want)
		}
	}
	if _, ok := normalizeMSYSPath("/usr/bin"); ok {
		t.Error("/usr/bin is not drive-qualified and must be left alone")
	}
}

// Failure hints must name the fix, not just the symptom.
func TestHintForNamesTheFix(t *testing.T) {
	if h := hintFor("timeout 5 x", 9009, "'timeout' is not recognized"); !strings.Contains(h, "timeout 30") {
		t.Errorf("timeout hint missing the rule: %q", h)
	}
	if h := hintFor("sed -n '10,20p' f.go", 1, "sed: unsupported command e"); h == "" {
		t.Error("expected a hint for the sed failure")
	}
	if h := hintFor("echo ok", 1, "some unrelated error"); h != "" {
		t.Errorf("unexpected hint for an unrelated failure: %q", h)
	}
}
