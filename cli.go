package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func lookPathImpl(name string) (string, error) { return exec.LookPath(name) }

// pathsAbs returns the absolute, cleaned form of p (cwd relative).
func pathsAbs(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

// cmdRun implements `samsh run`.
//
//	samsh run "cmd | cmd > file"
//	samsh run -- argv...
func cmdRun(args []string) int {
	raw, _ := hasFlag(args, "raw") // accepted for CLI symmetry, unused here
	_ = raw
	maxCharsS, args := splitFlag(args, "max-chars")
	quiet := os.Getenv("SAMSH_QUIET") == "1"
	if q, rest := hasFlag(args, "q"); q {
		quiet = true
		args = rest
	}
	if q, rest := hasFlag(args, "quiet"); q {
		quiet = true
		args = rest
	}
	maxChars := 0
	if maxCharsS != "" {
		if n, err := atoiSafe(maxCharsS); err == nil {
			maxChars = n
		}
	}

	// argv already separated by the OS: never re-split it, or a filename like
	// "a.go" would fracture into "a" and ".go".
	var argv []string
	if len(args) > 0 && args[0] == "--" {
		argv = args[1:]
	} else {
		argv = args
	}
	if len(argv) == 0 {
		fmt.Fprintln(os.Stderr, "samsh run: no command given")
		return 2
	}

	r := NewRunner()
	ctx, cancel := context.WithTimeout(context.Background(), r.Timeout+5*time.Second)
	defer cancel()

	var res Result
	switch {
	case len(argv) == 1:
		// One string: the classic `samsh run "cmd | cmd > file"` form.
		res = r.Run(ctx, argv[0])
	case looksLikeQuoted(strings.Join(argv, " ")):
		// Shell syntax present: join and let the tokenizer do its job.
		res = r.Run(ctx, strings.Join(argv, " "))
	default:
		res = r.RunArgv(ctx, argv)
	}

	// stdout stays byte-for-byte clean so pipes and redirects work.
	if res.Stdout != "" {
		if maxChars > 0 && len(res.Stdout) > maxChars {
			os.Stdout.WriteString(res.Stdout[:maxChars])
			os.Stdout.WriteString("\n... [truncated]\n")
		} else {
			os.Stdout.WriteString(res.Stdout)
		}
	}
	if res.Stderr != "" {
		os.Stderr.WriteString(res.Stderr)
	}
	if res.Err != "" && isWindows() {
		os.Stderr.WriteString("error: " + res.Err + "\n")
	}
	// Timing footnote goes to stderr only when interactive, so `| wc -l` is safe.
	if !quiet && isTerminal(os.Stderr) {
		fmt.Fprintf(os.Stderr, "samsh: %.2f ms", res.Millis)
		if res.Builtin != "" {
			fmt.Fprintf(os.Stderr, " (builtin %s)", res.Builtin)
		}
		fmt.Fprintln(os.Stderr)
	}
	return res.ExitCode
}

func joinArgv(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = quoteToken(a)
	}
	return strings.Join(parts, " ")
}

// cmdFetch implements `samsh fetch`.
func cmdFetch(args []string) int {
	raw, args := hasFlag(args, "raw")
	maxCharsS, args := splitFlag(args, "max-chars")
	sectionS, args := splitFlag(args, "section")
	linesS, args := splitFlag(args, "lines")
	findS, args := splitFlag(args, "find")

	maxChars := InlineBudget
	if maxCharsS != "" {
		n, err := atoiSafe(maxCharsS)
		if err != nil || n < 0 {
			fmt.Fprintf(os.Stderr, "samsh fetch: bad --max-chars %q\n", maxCharsS)
			return 2
		}
		maxChars = n
	}
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "samsh fetch: missing url")
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f := NewFetcher(LoopbackOnly)
	doc, err := f.Fetch(ctx, args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "samsh fetch: %v\n", err)
		return 1
	}

	var body string
	switch {
	case findS != "":
		body, err = doc.Find(findS)
	case linesS != "":
		var from, to int
		var ok bool
		if from, to, ok = parseLineRange(linesS); !ok {
			fmt.Fprintln(os.Stderr, "samsh fetch: --lines must look like 120-160")
			return 2
		}
		body, err = doc.Lines(from, to)
	case sectionS != "":
		body, err = doc.Section(sectionS)
	case raw || maxChars == 0:
		body = doc.Markdown
	default:
		body = doc.Distilled
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "samsh fetch: %v\n", err)
		return 1
	}
	if maxChars > 0 && len(body) > maxChars {
		body = body[:maxChars] + fmt.Sprintf("\n... [truncated to %d chars; use --section / --lines / --find]", maxChars)
	}
	fmt.Print(body)
	if !strings.HasSuffix(body, "\n") {
		fmt.Println()
	}
	if os.Getenv("SAMSH_QUIET") != "1" && isTerminal(os.Stderr) {
		fmt.Fprintf(os.Stderr, "samsh: %d raw bytes -> %d shown\n", doc.RawBytes, len(body))
	}
	return 0
}

// isTerminal reports whether f looks like a character device (a tty).
func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}
