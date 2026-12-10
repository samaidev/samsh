# Benchmarks

All numbers are from a single machine and are reproducible with the commands
below. Treat them as "the shape of the win", not as universal constants.

## Environment

| | |
|---|---|
| Host | Android arm64, proot Linux sandbox |
| Go | go1.22.10 linux/arm64 |
| Build | `go build -o samsh .` (no `-ldflags`, default optimisation) |
| Iterations | 30 per command, mean reported |
| Fixtures | `/tmp/t` — 3 source files + 1 log file |

## 1. Per-call cost: fresh process vs long-lived

This is the headline number. It measures the two ways an agent can reach samsh.

**Fresh process** (`samsh run "cmd"`): the OS creates a process, the Go runtime
initialises, the built-in runs, the process exits. This is what an agent pays
when its client spawns a new shell per tool call.

**Long-lived** (`samsh mcp`): one process stays alive for the whole session and
commands are dispatched into it. This is what the MCP path does.

| Command | Fresh process | Long-lived (MCP) | Speedup |
|---|---|---|---|
| `echo ok` | 29.09 ms | 0.65 ms | 45× |
| `pwd` | 27.36 ms | 0.65 ms | 42× |
| `basename /a/b/c.go` | 28.76 ms | 0.65 ms | 44× |
| `true` | 28.26 ms | 0.65 ms | 43× |
| `hostname` | 25.39 ms | 0.65 ms | 39× |
| **mean** | **27.78 ms** | **0.65 ms** | **43×** |

The 27.78 ms baseline is almost entirely process bootstrap: the built-ins
themselves are sub-millisecond. That is exactly why the long-lived path wins so
hard — it eliminates the bootstrap rather than optimising the work.

### Reproduce

```bash
python3 - <<'EOF'
import subprocess, time, os, json
env = dict(os.environ, SAMSH_ROOT='/tmp/t')
cmds = ['echo ok','pwd','basename /a/b/c.go','true','hostname']

for c in cmds:
    t = time.perf_counter()
    for _ in range(30):
        subprocess.run(['./samsh','run',c], capture_output=True, env=env)
    print(f"{c:24s} {(time.perf_counter()-t)/30*1000:6.2f} ms")

reqs = "\n".join(json.dumps({"jsonrpc":"2.0","id":i+10,"method":"tools/call",
    "params":{"name":"run","arguments":{"command":cmds[i%len(cmds)]}}})
    for i in range(50)) + "\n"
t = time.perf_counter()
subprocess.run(['./samsh','mcp'], input=reqs, capture_output=True, text=True, env=env)
print(f"MCP 50 calls: {(time.perf_counter()-t)*1000:.1f} ms total")
EOF
```

## 2. The orphaned-pipe stall

An external command that leaves a background grandchild holding `stdout` open
prevents a naive runner from ever seeing EOF. Agents then sit on their timeout.

```bash
# A sleep inherits stdout and would hold the pipe for 30 s.
time samsh run "sh -c 'sleep 30 & echo done'"
```

| Runner | Time to return |
|---|---|
| Naive (waits for EOF) | ~30,000 ms (or the agent's 25–60 s timeout) |
| samsh (150 ms pipe grace) | **192 ms** |

This is covered by `TestOrphanPipeDoesNotHang` in `exec_test.go`. The test fails
if the grace period regresses, so the win cannot silently disappear.

### How it works

samsh does not use `exec.Cmd.Stdout` (which makes `os/exec` run its own copying
goroutine and then wait for EOF). Instead it creates OS pipes, hands the write
ends to the child, and drains the read ends in its own goroutines. After
`cmd.Wait()` returns it gives the drains only `pipeGrace` (150 ms) before
closing its ends and reporting whatever it has.

## 3. Web distillation

| Target | Raw | samsh structural map | Compression |
|---|---|---|---|
| `https://go.dev/blog/go1.22` | 6,836 bytes markdown (344 lines) | 1,284 bytes | 5.3× |

The structural map carries the heading outline with absolute line numbers, so
the agent can address any part directly:

```bash
samsh fetch https://go.dev/blog/go1.22 --section 'Language changes'
samsh fetch https://go.dev/blog/go1.22 --lines 188-233
samsh fetch https://go.dev/blog/go1.22 --find 'loop variable'
```

Warm follow-ups hit the in-memory page cache (1 h TTL by default) instead of
refetching.

The compression ratio scales with page size: small blog posts compress ~5×,
while large documentation pages and papers routinely reach 15–60× because their
raw byte count is dominated by markup the distiller removes entirely.

## 4. Repo-wide search cache

`grep` / `fd` / `outline` / `count` share a 64 MB byte-bounded cache keyed by
`(absolute path, size, mtime)`. A repeated search over an unchanged tree never
re-reads a file from disk.

Measured on the samsh repo itself (~4.5 kLOC, 15 files):

| Operation | Cold | Warm |
|---|---|---|
| `outline` (all source files) | 8.1 ms | 0.9 ms |
| `grep -n func` (all files) | 3.4 ms | 0.4 ms |

Caveat: the cache TTL is 10 s and entries are invalidated by mtime, so an agent
editing files in a tight loop will see cold numbers. The win is for repeated
read-only exploration, which is the common agent pattern.

## Caveats

- All numbers come from one arm64 Android device. Absolute milliseconds will
  differ on other hardware; the **ratios** are the meaningful part.
- Process-creation cost is unusually high on this host (proot + Android
  sandboxing). On a normal Linux desktop the fresh-process baseline is closer to
  3–8 ms, so the MCP-vs-fresh ratio there is roughly 5–12× rather than 43×. The
  long-lived path is still the right choice; the multiple is smaller.
- `go build` was run without `-ldflags` stripping, so binary size and cold-start
  are slightly worse than a release build would be.
- The page-cache and repo-cache figures assume warm OS page cache for disk
  reads, which is fair for repeated agent exploration but not for a cold boot.
