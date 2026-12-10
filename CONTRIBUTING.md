# Contributing to samsh

## Ground rules

1. **Zero third-party dependencies.** `go.mod` must stay dependency-free. If a
   feature seems to need a library, implement the narrow part you need.
2. **No CGO.** Cross-compilation must work from any host to any target with
   `GOOS`/`GOARCH` alone.
3. **Every behavioural claim needs a test.** If you touch the pipe grace period,
   the fence, or the distiller, add a test that fails without your fix.
4. **Keep the MCP surface flat.** Exactly four tools, no `anyOf` / `oneOf` in
   any schema. Schema unions break several clients' tool compilers.

## Before you open a PR

```bash
gofmt -l .            # must print nothing
go vet ./...          # must be clean
go test ./...         # must pass
go build -o samsh .   # must build
./samsh doctor        # sanity check on your machine
```

CI runs the same set on Linux, macOS and Windows, plus a cross-compile matrix.

## Architecture map

The binary has three faces over one core.

```
main.go        verb dispatch: run / fetch / mcp / install / uninstall / doctor
   │
   ├── cli.go        `run` and `fetch` as one-shot CLI commands
   ├── mcp.go        stdio JSON-RPC server; 4 tool schemas; batch execution
   ├── install.go    client config discovery, JSONC-safe edits, backups
   └── doctor.go     environment report + self benchmark
   │
   ├── exec.go       ★ the core: Runner, pipeline stages, redirects, fence,
   │                   and the 150 ms pipe-grace that kills orphan stalls
   ├── argv.go       RunArgv — executes a pre-split argv without re-tokenizing
   ├── shell.go      tokenizer (quotes, escapes, |, >, >>) and pipeline splitter
   ├── builtins.go   44 in-process commands
   ├── cache.go      byte-bounded (path,size,mtime) cache for files and trees
   ├── fetch.go      SSRF-guarded HTTP + page cache + section/lines/find
   ├── distill.go    HTML→markdown and markdown→structural map
   └── jsonkeys.go   top-level JSON key extraction
```

### The three load-bearing pieces

**`Runner` (exec.go).** Created once per process and reused. It owns the root
fence, the logical cwd, the timeout, and dispatching to built-ins or external
processes. Because it persists, `cd` and caches persist too — that is the whole
performance story.

**`pipeGrace` (exec.go).** 150 ms. After a child exits we wait at most this long
for its output to flush, then close our pipe ends. A leaked background
grandchild therefore costs 150 ms, not 30 s. Do not "fix" this to wait for EOF;
that reintroduces the original bug.

**`Distill` (distill.go).** Emits a heading outline with absolute line numbers
plus a prose-preferring preview, under an 8.8 KB budget. The `--section` /
`--lines` / `--find` accessors are what make the compression useful — without
them the agent would just fetch the full page anyway.

### Adding a built-in

1. Write `func biYourThing(ctx, r *Runner, args []string, stdin *bytes.Buffer, out *bytes.Buffer) Result`.
2. Register it in the `builtins` map in `init()`.
3. Resolve every path through `r.fence()`, `r.CachedFile()` or `r.WriteFile()` —
   never `os.Open` a user-supplied path directly.
4. Add a test to `exec_test.go` using `testRunner(t)`.
5. If the command is read-only and a real external binary exists, pass a
   `SAMSH_NO_BUILTIN` case so users can opt out.

### Adding an MCP client to `install`

Append a `clientSpec` to `detectClients()` in `install.go` with the config path,
the top-level key that holds the server map (`mcpServers` for almost everyone,
`context_servers` for Zed, `mcp` for OpenCode), and let `Present` detection run.
No other change is needed — `installInto` handles backup, merge and JSONC
preservation generically.

## Commit style

```
exec: stop waiting for EOF on leaked pipes

The 30 s stall ... (what was wrong)
Fixing it by ... (what you did)
Test: TestOrphanPipeDoesNotHang (how it is guarded)
```

Prefix with the file or subsystem: `exec:`, `builtins:`, `fetch:`, `mcp:`,
`distill:`, `install:`, `docs:`.

## License

Contributions are accepted under the MIT license.
