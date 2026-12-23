package samshcore

import (
	"bytes"
	"context"
	"strings"
)

// RunArgv executes an already-separated argv without re-tokenizing it, so a
// filename containing spaces or shell metacharacters survives intact.
func (r *Runner) RunArgv(ctx context.Context, argv []string) Result {
	if len(argv) == 0 {
		return Result{ExitCode: 2, Err: "empty command"}
	}
	// A single argument means the caller passed a full command line.
	if len(argv) == 1 {
		return r.Run(ctx, argv[0])
	}

	var buf bytes.Buffer
	var res Result
	// [v0.3.13] builtinHandles gates the shell path (exec.go) but was
	// skipped here, so an argv call like ["stat","-c","%s",f] hit the
	// builtin and printed garbage while the identical command string
	// fell through to the real stat. Both entry points now agree.
	if fn, ok := builtins[argv[0]]; ok && !builtinDisabled(argv[0]) && builtinHandles(argv[0], argv[1:]) {
		res = fn(ctx, r, argv[1:], nil, &buf)
		res.Builtin = argv[0]
	} else {
		out, code, stderr, err := r.execExternal(ctx, argv[0], argv[1:], nil)
		res = Result{Stdout: string(out), ExitCode: code, Stderr: stderr}
		if err != nil {
			res.Err = err.Error()
		}
	}
	if res.Stdout == "" {
		res.Stdout = buf.String()
	}
	return res
}

// looksLikeQuoted reports whether s contains shell quoting or separators, in
// which case the caller wants shell semantics rather than a literal argv.
func looksLikeQuoted(s string) bool {
	return strings.ContainsAny(s, "\"'|>;&$`")
}
