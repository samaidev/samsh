// Package samshcore is the reusable engine behind the samsh CLI and MCP
// server. It is imported directly by samcommand so remote execution pays the
// same low per-command cost as local execution.
//
// The public surface is deliberately small and stable:
//
//	r := samshcore.NewRunner(samshcore.Options{Root: "/srv/work"})
//	res := r.Run(ctx, "cat main.go | wc -l")
//	if res.Builtin != "" { /* handled in-process, no child spawned */ }
//
// Everything else -- the built-in command table, the filesystem cache, the
// pipe-drain grace period -- is an implementation detail.
package samshcore

import (
	"context"
	"os"
	"path/filepath"
	"time"
)

// Options configures a Runner.
type Options struct {
	// Root is the filesystem fence. Empty means the process working directory.
	// Relative built-in paths are resolved against it, and nothing outside it
	// may be read or written by a built-in.
	Root string
	// Cwd is the logical working directory. Empty means Root.
	Cwd string
	// Timeout bounds a single external command. Zero means 30s.
	Timeout time.Duration
	// Unrestricted disables the Root fence: absolute paths outside Root and
	// `cd` anywhere are allowed. Embedders that already police their own
	// filesystem access (a desktop app whose operator is the user, e.g.
	// PC Guy) need this: the fence is right for a multi-tenant server, wrong
	// for a local tool where absolute paths are normal.
	Unrestricted bool
	// Shell forces the interpreter: "" or "auto" (platform default), "bash",
	// "sh", "cmd" or "powershell". cmd/powershell also disable the in-process
	// fast path, because emulating their semantics would be wrong.
	Shell string
}

// NewRunner builds a Runner from Options.
func NewRunner(o Options) *Runner {
	root := o.Root
	if root == "" {
		root, _ = os.Getwd()
	}
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	cwd := o.Cwd
	if cwd == "" {
		cwd = root
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}
	to := o.Timeout
	if to <= 0 {
		to = 30 * time.Second
	}
	shell, _ := NormalizeShell(o.Shell)
	return &Runner{Root: root, CwdPath: cwd, Timeout: to, Unrestricted: o.Unrestricted, Shell: shell}
}

// BuildVersion is stamped by the release build. It is exported so embedding
// applications can report which engine they carry.
var BuildVersion = "0.3.8"

// Version returns the engine version.
func Version() string { return BuildVersion }

// HasBuiltin reports whether name is handled in-process. An embedding
// application can use this to decide whether it is worth attempting a
// samsh run at all before falling back to its own executor.
func HasBuiltin(name string) bool {
	_, ok := builtins[name]
	return ok && !builtinDisabled(name)
}

// BuiltinNames returns every in-process command name, sorted.
func BuiltinNames() []string { return builtinNameList() }

// IsBuiltinDisabled reports whether the operator opted out of a built-in via
// SAMSH_NO_BUILTIN. Exported so embedders honour the same switch.
func IsBuiltinDisabled(name string) bool { return builtinDisabled(name) }

// CacheStats reports the filesystem cache counters for diagnostics.
func CacheStats() (entries int, bytes int64, hits, misses int64) {
	return cacheStore.Stats()
}

// ClearCaches drops the filesystem cache and the warm web page cache. Safe to
// call between deployments so a redeploy never serves stale file contents.
func ClearCaches() {
	cacheStore = NewFSCache(64 << 20)
	// Rebuild rather than just emptying the map: a bare map reset would leave
	// maxSize at zero, silently turning the bounded cache into an unbounded one.
	fresh := newPageCache(maxPageCacheBytes)
	pageCache.mu.Lock()
	pageCache.entries = fresh.entries
	pageCache.maxSize = fresh.maxSize
	pageCache.size = 0
	pageCache.lastSweep = fresh.lastSweep
	pageCache.clock = 0
	pageCache.mu.Unlock()
}

// RunSimple is the convenience entry point for embedders that do not need the
// timed variant. It behaves exactly like Runner.Run.
func (r *Runner) RunSimple(ctx context.Context, line string) Result {
	return r.Run(ctx, line)
}

// Handled reports whether the result came from an in-process built-in, which
// tells the caller no child process was spawned for this command.
func (r Result) Handled() bool { return r.Builtin != "" }

// ---------------------------------------------------------------------------
// Small helpers shared with the CLI layer. They live in this package so the
// command-line front end and any embedder parse flags identically.
// ---------------------------------------------------------------------------

// HasFlag removes the first occurrence of -name from args and reports whether
// it was present, returning the remaining arguments.
func HasFlag(args []string, name string) (bool, []string) { return hasFlag(args, name) }

// SplitFlag removes -name VALUE (or -name=VALUE) from args and returns the
// value alongside the remaining arguments.
func SplitFlag(args []string, name string) (string, []string) { return splitFlag(args, name) }

// AtoiSafe parses a decimal integer and returns an error instead of a partial
// value on malformed input.
func AtoiSafe(s string) (int, error) { return atoiSafe(s) }

// QuoteToken renders one argv element so it survives re-tokenization.
func QuoteToken(s string) string { return quoteToken(s) }

// IsWindows reports whether the engine runs on Windows.
func IsWindows() bool { return isWindows() }

// LooksLikeQuoted reports whether s contains shell quoting or separators.
func LooksLikeQuoted(s string) bool { return looksLikeQuoted(s) }

// EnvOr returns the value of environment variable k, or def when unset.
func EnvOr(k, def string) string { return envOr(k, def) }

// BuiltinCount reports how many built-in commands are registered.
func BuiltinCount() int { return len(builtins) }

// StripCD recognises a line that is only a `cd` invocation and returns its
// argument. The second result is false when the line does other work.
func StripCD(line string) (string, bool) { return stripCD(line) }

// DoCD changes the runner's logical working directory, refusing to leave the
// root fence.
func (r *Runner) DoCD(target string) Result { return r.doCD(target) }

// SplitTimeoutPrefix exposes the GNU `timeout DURATION` prefix parser so a host
// application can honour the same deadline before handing a line to a Runner.
func SplitTimeoutPrefix(line string) (string, time.Duration, bool) { return splitTimeoutPrefix(line) }

// NormalizeMSYSPath rewrites `/c/dir` (or `/cygdrive/c/dir`) into `C:\\dir`
// on Windows and reports whether it changed anything.
func NormalizeMSYSPath(p string) (string, bool) { return normalizeMSYSPath(p) }
