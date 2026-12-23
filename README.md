# samsh

**Fast native command runner + smart web distiller + MCP server — one Go binary, zero dependencies.**

AI coding agents are slow on every platform for two concrete reasons. `samsh` removes both.

| Problem | Why it hurts | How samsh fixes it |
|---|---|---|
| Every tool call spawns a fresh shell | 100–300 ms of process-creation + startup before your command even runs, paid on *every* call | One long-lived process. `samsh mcp` keeps a single `Runner` alive; commands are dispatched into it. Measured **0.65 ms/call** vs **27.8 ms/call** for a fresh process — **43× faster** |
| Agents stall after a command finishes | A background process that inherited `stdout` never closes the pipe, so the agent waits for its 25–60 s timeout instead of getting an EOF | samsh drains child pipes itself and stops waiting **150 ms** after the process exits. Measured: **30 s stall → 192 ms** |
| Agents burn context on whole web pages | A 150 KB HTML page overflows the inline cutoff, spills to a temp file, and costs several follow-up round-trips to read | `fetch` returns a compact structural map (heading outline + line numbers) under 8.8 KB, then `--section` / `--lines A-B` / `--find` retrieve exactly what is needed |

## Install from source

```bash
git clone https://github.com/samaidev/samsh
cd samsh
go build -o samsh .
./samsh doctor
```

Prebuilt binaries for Linux / macOS / Windows (amd64 + arm64) are produced by CI — see [Releases](https://github.com/samaidev/samsh/releases). Verify with `SHA256SUMS.txt`.

## Use it

### As a command runner

```bash
$ samsh run 'cat main.go | grep -n func'
12:func main() {
19:func run() error {

$ samsh run 'outline --match run_ src'
src/shell.rs:88: fn run_batch(...)
src/shell.rs:141: fn run_one(...)

$ samsh run 'cd src && pwd'      # cd persists across calls in MCP mode
$ samsh run 'echo hi > out.txt'  # redirects work
```

Pipes (`|`), redirects (`>` `>>`), quoting and `cd` are handled by samsh itself. Anything it does not emulate (`&&`, `;`, `$(...)`, backticks) automatically falls back to the real shell, so nothing silently breaks.

### Deterministic rules (they used to be learned by failure)

An agent driving a Windows host spent a third of its turns discovering these one by one. They are now rules, not surprises.

| Do | Don't | Why |
|---|---|---|
| `C:/dir/file` | `/c/dir/file`, `/cygdrive/c/dir` | MSYS paths only resolve while the line is parsed as POSIX; samsh rewrites them on Windows, but scripts and quoted args can slip through |
| `timeout 30 <cmd>` or `timeout_ms` | bare `timeout 30` with no command | on Windows `timeout.exe` is the cmd sleep builtin and rejects the argument; samsh consumes the prefix and enforces the deadline itself |
| `write PATH "..."` (real newlines) | heredoc with `\n` | `\n` inside double quotes is literal, exactly as in bash; it is never expanded into a newline |
| `wsl -d X -- bash -c "..."` | nested `sh -c "sh -c ..."` | every extra layer eats one round of escaping |
| `run` with `shell=cmd\|bash\|powershell` | guessing the platform default | the interpreter is explicit instead of detected |

`samsh doctor` prints the same table, `samsh run --shell cmd "dir"` pins the interpreter for one call, and a failed command now carries a hint (`hint: ...`) naming the fix instead of only an exit code.

```bash
$ samsh run --shell sh 'echo pinned'
pinned

$ samsh run 'timeout 5 echo fast'
fast

$ samsh run 'write notes.md "line one
line two"'
wrote 19 bytes to notes.md
```

### As an MCP server

```bash
samsh mcp                   # newline-delimited JSON-RPC on stdio
samsh mcp --unrestricted    # disable the root fence (desktop embedders)
```

`--unrestricted` (or `SAMSH_UNRESTRICTED=1`) keeps the working-directory
isolation for servers, but lets a local desktop application use absolute paths
outside the workspace, as its operator expects.

Only **four flat tools** — no `anyOf`/`oneOf` schema bloat, which several clients and their tool-schema compilers handle badly:

| Tool | Purpose |
|---|---|
| `run` | Execute one command; stdout, stderr, exit code |
| `run_batch` | Execute independent commands **in parallel**, all results in one response — removes N−1 model round-trips, which is where most API cost goes |
| `session` | Inspect/mutate the session: `pwd`, `root`, `cd`, `reset`, `cache_clear` |
| `fetch` | Web page → structural map, then `section` / `lines` / `find` |

Every tool carries `_meta: {"anthropic/alwaysLoad": true}` so clients that implement on-demand tool search keep the four tools eagerly loaded.

Wire it into detected clients:

```bash
samsh install --dry-run     # preview, writes nothing
samsh install               # apply; writes .samsh.bak backups first
samsh uninstall             # remove the samsh entry again
```

`install` preserves every other key in the config, strips and re-attaches leading JSONC comments, and refuses to overwrite a config it cannot parse. `--only claude-code,cursor` targets a subset.

### As a Go library

The engine is importable. If you run a server that executes shell commands on
behalf of callers — like [samcommand](https://github.com/samaidev/samcommand) —
you can serve them in-process instead of spawning a shell per request:

```go
import "github.com/samaidev/samsh/samshcore"

r := samshcore.NewRunner(samshcore.Options{
    Root:    "/srv/work",   // filesystem fence
    Timeout: 30 * time.Second,
})
defer samshcore.ClearCaches() // or keep the Runner alive for the process

res := r.Run(ctx, "cat main.go | wc -l")
fmt.Print(res.Stdout)
```

One `Runner` per process is the point: it keeps the caches warm and the working
directory persistent, so repeated commands cost microseconds instead of a fork.

Redirects, pipes, quoting and `cd` are implemented natively. Constructs the
engine does not implement — `&&`, `;`, `$(...)`, backticks — are handed to a
real shell by the engine itself, so `Run` always returns a faithful result
rather than an error you have to detect.

That is convenient, but note the cost: a command routed to the real shell pays
a process spawn, exactly as before. If your server already owns a shell path,
decline those commands up front (`samcommand` does this) instead of letting the
engine spawn a shell you are also equipped to spawn — you would pay twice and
inherit two different timeout policies.

The public surface is deliberately small — `api.go` is the whole contract — so
embedders cannot come to depend on internals.

### As a web distiller

```bash
$ samsh fetch https://go.dev/blog/go1.22
# Go 1.22 is released! - The Go Programming Language
url: https://go.dev/blog/go1.22
size: 344 lines, 6836 bytes | distilled

## Structure (fetch --section NAME | --lines A-B to read)
- L174 The Go Blog
- L176 Go 1.22 is released!
  - L188 Language changes
  - L234 Improved performance
  - L245 Standard library additions

$ samsh fetch https://go.dev/blog/go1.22 --section 'Language changes'
## Language changes

The long-standing "for" loop gotcha with accidental sharing of loop variables
between iterations is now resolved...
```

Pages are cached for one hour (`SAMSH_FETCH_TTL`), so follow-up `--section` lookups are millisecond-cheap.

## Built-in commands

44 commands run **inside the samsh process** — no child spawn at all:

```
basename  cat    count   cp      cut     date    dirname  echo
env       false  fd      find    grep    head    hostname jsonkeys
len       ls     mkdir   mv      nl      outline printenv pwd
realpath  repeat rev     rg      rm      seq     slice    sort
stat      sum    tac     tail    time    touch   tr       true
uniq      wc     which   whoami
```

Pass `SAMSH_NO_BUILTIN=rg,jq` (or `1` for all) to force the external `PATH` binary instead. When an unsupported flag is passed to a read-only built-in, samsh automatically falls back to the external binary — `stat` (any flag) and `sum` (with a file operand, where POSIX `sum` is a checksum tool, not samsh's stdin number-adder) are gated the same way.

`echo` understands `-e`, `-n`, `-E` and combinations (`-en`), so `echo -e "a\nb"` prints two lines exactly as bash/busybox do. `grep` supports `-l`, `--include=`/`--exclude=`, `-r` and `-q` (including bundled flags like `-rl`), and `tr` expands POSIX sets — `tr a-z A-Z`, `tr [:lower:] [:upper:]` — plus the `-d`/`-s`/`-c` modes (`tr -d l`, `tr -s ab`, `tr -cd [:digit:]`, and the long `--delete`/`--squeeze-repeats`/`--complement` forms). `grep -r` labels results with the user-supplied root prefix (`./a.go`) the way GNU does, and `ls` on a missing path reports GNU's `cannot access` + exit 2 even when the fence rejects the absolute path first.

`outline` is the highest-value one: it lists symbol declarations with `path:line` for Go, Rust, Python, JS/TS, Java, C/C++, Ruby, Swift, Kotlin and shell — the cheapest way for an agent to see a codebase's shape without reading a single file.

```
$ samsh run outline
a.go:3: func Hello() {}
a.go:5: type Thing struct{}
b.py:1: def foo():
b.py:4: class Bar:
```

## Performance

Measured on Linux arm64 (Go 1.22), 30 iterations each, warm page cache:

| Workload | samsh CLI | samsh MCP | Speedup |
|---|---|---|---|
| `echo ok` | 29.1 ms | 0.65 ms | 45× |
| `pwd` | 27.4 ms | 0.65 ms | 42× |
| `basename /a/b/c.go` | 28.8 ms | 0.65 ms | 44× |
| Orphaned background pipe | — | **192 ms** (vs 30 s native stall) | 156× |

The CLI column includes process startup — that is the cost an agent pays per call when it does *not* use the long-lived MCP path. Run `samsh doctor` to benchmark your own machine.

Reproduce: `go test ./...` includes `TestOrphanPipeDoesNotHang`, which fails if the grace period regresses.

## Security

- **Filesystem fence.** `--root` / `SAMSH_ROOT` bounds every built-in read, write, unlink, redirect, glob and `cd` to one directory, with eager symlink resolution. It is a guardrail, not an OS sandbox: external binaries (`git`, `cargo`, `python`) run with your normal user token.
- **SSRF protection.** `fetch` blocks cloud metadata (`169.254.169.254`), RFC1918 private ranges, CGNAT, link-local, multicast and non-global unicast, and fails closed on DNS errors. Loopback is allowed for user-initiated fetches (dev servers) but **every cross-origin redirect and all search-triggered fetches escalate to Strict**, which blocks loopback too. Opt into an intranet with `SAMSH_SSRF_ALLOW_CIDRS`.
- **Only http/https.** `file://`, `gopher://` and friends are rejected before any dial.
- **No telemetry.** Nothing leaves the machine. Caches are in-memory and process-scoped.
- **Reversible install.** Every config write backs up to `*.samsh.bak` first, and `uninstall` removes exactly what `install` added.

## Environment variables

| Variable | Default | Effect |
|---|---|---|
| `SAMSH_ROOT` | cwd | Filesystem fence for built-ins |
| `SAMSH_NO_BUILTIN` | — | Comma list of built-ins to bypass, or `1` / `*` for all |
| `SAMSH_TIMEOUT_MS` | `30000` | Per-command timeout for external processes |
| `SAMSH_FETCH_TTL` | `3600` | Warm page-cache lifetime, seconds |
| `SAMSH_SSRF_ALLOW_CIDRS` | — | Extra CIDRs that `fetch` may reach |
| `SAMSH_QUIET` | — | `1` suppresses the interactive timing footnote |
| `SAMSH_UNRESTRICTED` | — | `1` disables the root fence in MCP mode (desktop embedders) |

The timing footnote only prints to **stderr** in a terminal, so `samsh run 'x' > file` and `| wc -l` stay byte-clean.

## Documentation

- [BENCHMARKS.md](BENCHMARKS.md) — methodology, raw numbers, caveats
- [SECURITY.md](SECURITY.md) — threat model and fence semantics
- [CONTRIBUTING.md](CONTRIBUTING.md) — architecture map and checks

## License

MIT — see [LICENSE](LICENSE).
