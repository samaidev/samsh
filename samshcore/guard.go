package samshcore

// Deterministic rules that used to be learned by trial and error.
//
// Every item here exists because an agent burned a round trip on it:
//
//  1. `timeout 35 prog` — on Windows the prefix hits C:\Windows\System32\timeout.exe
//     (the cmd sleep command) and dies with "默认选项不允许超过 1 次". We consume
//     the prefix ourselves and turn it into a real deadline.
//  2. `/c/govm` MSYS paths — they work only while the line happens to be parsed
//     as POSIX; in cmd mode `/c/govm` is a relative path and resolves to
//     `<cwd>\c\govm`. We rewrite them to `C:\govm` on Windows instead of failing.
//  3. `heredoc`-style `\n` — turned into a real newline by the tokenizer, which
//     silently corrupts every script written that way. `\n` now stays literal,
//     and `write` is the supported way to create a file.
//  4. failures — a bare exit code teaches nothing; the hints below name the fix.

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------- timeout prefix

// splitTimeoutPrefix recognises a leading `timeout DURATION` (GNU coreutils
// form, duration as bare seconds or with an s/m/h/ms suffix) and returns the
// remaining command plus the requested deadline.
//
// It only fires when the token after `timeout` is a valid duration, so the
// cmd.exe built-in `timeout /t 5` and a program genuinely named timeout are
// left untouched.
func splitTimeoutPrefix(line string) (string, time.Duration, bool) {
	toks, err := tokenize(line)
	if err != nil || len(toks) < 3 {
		return line, 0, false
	}
	if toks[0] != "timeout" && toks[0] != "gtimeout" {
		return line, 0, false
	}
	d, ok := parseDurationToken(toks[1])
	if !ok {
		return line, 0, false
	}
	// Re-emit the remainder verbatim so quoting survives.
	rest := strings.TrimSpace(line)
	rest = strings.TrimSpace(rest[len(toks[0]):])
	rest = strings.TrimSpace(rest[len(toks[1]):])
	if rest == "" {
		return line, 0, false
	}
	return rest, d, true
}

// parseDurationToken accepts "30", "30s", "1500ms", "2m", "1h".
func parseDurationToken(tok string) (time.Duration, bool) {
	if tok == "" || strings.HasPrefix(tok, "-") || strings.HasPrefix(tok, "/") {
		return 0, false
	}
	unit := time.Second
	num := tok
	switch {
	case strings.HasSuffix(tok, "ms"):
		unit, num = time.Millisecond, strings.TrimSuffix(tok, "ms")
	case strings.HasSuffix(tok, "s"):
		unit, num = time.Second, strings.TrimSuffix(tok, "s")
	case strings.HasSuffix(tok, "m"):
		unit, num = time.Minute, strings.TrimSuffix(tok, "m")
	case strings.HasSuffix(tok, "h"):
		unit, num = time.Hour, strings.TrimSuffix(tok, "h")
	}
	n, err := strconv.ParseFloat(num, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return time.Duration(n * float64(unit)), true
}

// ---------------------------------------------------------------- MSYS paths

var msysDriveRe = regexp.MustCompile(`^/(?:cygdrive/)?([A-Za-z])(/.*)?$`)

// normalizeMSYSPath turns a POSIX-style Windows path into its native form:
// `/c/govm` -> `C:\govm`, `/cygdrive/c/govm` -> `C:\govm`.
//
// Only MSYS/Cygwin drive paths are touched: `/usr/bin` and friends are left
// alone because on Windows they are not drive-qualified and rewriting them
// would invent a drive that the user never named.
func normalizeMSYSPath(p string) (string, bool) {
	if !isWindows() || p == "" {
		return p, false
	}
	m := msysDriveRe.FindStringSubmatch(p)
	if m == nil {
		return p, false
	}
	drive := strings.ToUpper(m[1]) + ":"
	rest := m[2]
	if rest == "" {
		rest = string(filepath.Separator)
	}
	return filepath.Clean(drive + rest), true
}

// rewriteMSYSArgs rewrites MSYS drive paths inside one argv slice.
func rewriteMSYSArgs(args []string) []string {
	if !isWindows() {
		return args
	}
	for i, a := range args {
		if n, ok := normalizeMSYSPath(a); ok {
			args[i] = n
		}
	}
	return args
}

// ---------------------------------------------------------------- failure hints

// hintFor returns a one-line, actionable hint for a failed command, or "" when
// the failure is self-explanatory. The text is what the model should have been
// told up front, so it is phrased as a rule, not as an apology.
func hintFor(command string, exitCode int, stderr string) string {
	low := strings.ToLower(stderr)
	first := firstToken(command)

	switch {
	case exitCode == 127 || exitCode == 9009 || strings.Contains(low, "is not recognized"):
		if first == "timeout" || first == "gtimeout" {
			return "hint: `timeout` is not the GNU tool on Windows (timeout.exe is a sleep builtin). " +
				"Write `timeout 30 <cmd>` (seconds) and samsh enforces the deadline itself, or pass timeout_ms."
		}
		if strings.Contains(command, "/c/") || strings.Contains(command, "/cygdrive/") {
			return "hint: use `C:/path`, not `/c/path`. samsh rewrites `/c/...` on Windows, " +
				"but MSYS-style paths inside quotes or scripts are not always visible to it."
		}
		if first == "sed" || first == "awk" || first == "find" || first == "rg" {
			return "hint: `" + first + "` is not installed on this host. " +
				"samsh built-ins cover find/rg/grep/head/tail/slice/outline — prefer those."
		}
	case strings.Contains(low, "unterminated") || strings.Contains(low, "syntax error"):
		return "hint: quoting failed. Prefer one flat command, put file contents through `write PATH \"...\"` " +
			"with real newlines, and avoid nested `sh -c \"...\"` layers."
	case strings.Contains(low, "unsupported command") && first == "sed":
		return "hint: this `sed` rejected the script. Use `slice A-B` / `head -n N` / `tail -n N` " +
			"for line ranges instead of sed arithmetic."
	}
	return ""
}

// firstToken returns the leading word of a command line, or "".
func firstToken(line string) string {
	f := strings.Fields(line)
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

// hintBlock is the compact "can / cannot" table surfaced in tool descriptions
// and `samsh doctor`, so the rules are known before the first failure.
func hintBlock() string {
	return strings.Join([]string{
		"Rules (saves a retry each):",
		"  paths      use C:/dir/file (never /c/dir, /cygdrive/c/dir)",
		"  timeouts   use `timeout 30 <cmd>` or timeout_ms (never bare `timeout 30` alone: on Windows that is the sleep builtin)",
		"  file write use `write PATH \"...\"` or the write tool; heredoc + \\n is not expanded",
		"  quoting    one shell layer only: `wsl -d X -- bash -c \"...\"` beats nested sh -c",
		"  shell      pass shell=cmd|bash|powershell when the platform default is wrong",
	}, "\n")
}

// ShellHint returns the rules table for callers that print help.
func ShellHint() string { return hintBlock() }

// ForcedShellOnly reports whether a forced shell mode disables the in-process
// fast path: cmd and powershell have no POSIX semantics, so every line must go
// through them, while bash/sh still behave like the native path.
func ForcedShellOnly(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "cmd", "cmd.exe", "powershell", "pwsh", "ps":
		return true
	}
	return false
}

// NormalizeShell validates a shell mode and returns its canonical name.
func NormalizeShell(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "auto":
		return "", nil
	case "bash":
		return "bash", nil
	case "sh":
		return "sh", nil
	case "cmd", "cmd.exe":
		return "cmd", nil
	case "powershell", "pwsh", "ps":
		return "powershell", nil
	}
	return "", fmt.Errorf("unknown shell %q: use auto, bash, sh, cmd or powershell", mode)
}
