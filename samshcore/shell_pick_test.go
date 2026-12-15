package samshcore

// shell_pick_test.go — [v0.3.12 wsl-guard] Regression tests for the Windows
// shell resolution: `bash` must never resolve to the WSL launcher.

import (
	"context"
	"strings"
	"testing"
)

func TestWSLLauncherStub(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{`C:\Windows\System32\bash.exe`, true},
		{`c:\windows\system32\BASH.EXE`, true},
		{`C:/Windows/System32/bash.exe`, true},
		{`C:\Windows\SysWOW64\bash.exe`, true},
		{`C:\Windows\Sysnative\bash.exe`, true},
		{`C:\Program Files\Git\bin\bash.exe`, false},
		{`C:\Program Files\Git\usr\bin\bash.exe`, false},
		{`/bin/bash`, false},
		{`/usr/local/bin/bash`, false},
		{`bash`, false},
		{`bash.exe`, false},
		{``, false},
		{`C:\Windows\System32\cmd.exe`, false},
	}
	for _, c := range cases {
		if got := wslLauncherStub(c.path); got != c.want {
			t.Errorf("wslLauncherStub(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}

// TestShellInvocationNeverResolvesToWSL is the regression guard: whatever the
// host looks like, a forced bash mode must not hand the line to System32's
// bash.exe. On a Windows runner with Git for Windows this returns Git Bash; on
// a Windows runner without it, cmd.exe. Never the launcher.
func TestShellInvocationNeverResolvesToWSL(t *testing.T) {
	for _, mode := range []string{"bash", "sh", "auto", ""} {
		r := NewRunner(Options{Shell: mode})
		prog, args := r.shellInvocation("echo hi")
		if prog == "" {
			t.Fatalf("mode %q: empty interpreter", mode)
		}
		if wslLauncherStub(prog) {
			t.Fatalf("mode %q: resolved to the WSL launcher %q (args=%v)", mode, prog, args)
		}
		if len(args) == 0 {
			t.Fatalf("mode %q: interpreter %q with no args", mode, prog)
		}
	}
}

// TestPosixBashWindowsIsNotStub documents the contract of the helper itself.
func TestPosixBashWindowsIsNotStub(t *testing.T) {
	if p := posixBashWindows(); p != "" && wslLauncherStub(p) {
		t.Fatalf("posixBashWindows returned the WSL launcher %q", p)
	}
}

// TestFallbackCommandStillRuns proves the chosen fallback is a working
// interpreter rather than just a non-stub string.
func TestFallbackCommandStillRuns(t *testing.T) {
	r := NewRunner(Options{Shell: "bash"})
	prog, args := r.shellInvocation("echo samsh-shell-ok")
	argv := append(append([]string{}, args...), "echo samsh-shell-ok")
	out, code, stderr, err := r.execExternal(context.Background(), prog, argv, nil)
	if err != nil || code != 0 {
		t.Fatalf("fallback %q failed: code=%d err=%v stderr=%s", prog, code, err, stderr)
	}
	if !strings.Contains(string(out)+stderr, "samsh-shell-ok") {
		t.Fatalf("fallback %q produced stdout=%q stderr=%q", prog, out, stderr)
	}
}
