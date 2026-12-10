# Security Policy

## Reporting a vulnerability

Open a private security advisory on GitHub, or email the maintainer listed in
`go.mod`. Please do not file a public issue for a live vulnerability. Expect an
acknowledgement within a few days.

## Threat model

samsh runs commands **the user asked for**, inside **the user's own account**.
It is not a sandbox and does not try to be one. The security properties it does
claim are the following.

### 1. Filesystem fence (`SAMSH_ROOT` / `--root`)

Every **built-in** filesystem operation — `cat`, `ls`, `head`, `tail`, `grep`,
`fd`, `outline`, `count`, `slice`, redirects (`>` `>>`), `rm`, `cp`, `mv`,
`mkdir`, `touch`, `stat`, `realpath`, `cd` — is resolved and checked against the
fence root before touching the filesystem.

- Relative paths resolve against the logical cwd, which is itself constrained to
  the fence.
- Escapes via `..` are rejected.
- Symlinks are resolved eagerly; if the real target is outside the fence the
  operation is refused.
- `rm` refuses to remove the fence root itself.

**What the fence does not cover.** External binaries (`git`, `cargo`, `node`,
`python`, `powershell`, …) run as ordinary child processes under your user
token with no path restriction. If an agent can invoke an external binary, that
binary can read anything you can read. The fence is a guardrail against
*accidental* whole-disk operations by built-ins, not a containment boundary.

**For untrusted code**, use a VM, container, or OS-level sandbox. Do not rely on
`SAMSH_ROOT` for that.

### 2. SSRF protection in `fetch`

`fetch` resolves the hostname and validates every resulting IP before dialling.

Blocked in all modes:

| Range / target | Reason |
|---|---|
| `169.254.169.254` and all link-local | Cloud metadata (AWS/GCP/Azure IMDS) |
| RFC1918 (`10/8`, `172.16/12`, `192.168/16`) | Private LAN |
| `100.64.0.0/10` | Carrier-grade NAT |
| `0.0.0.0`, multicast, non-global unicast | Not a legitimate fetch target |
| Any DNS failure | **Fail closed** — no fallback to a raw dial |

Two policies:

- **LoopbackOnly** (default for user-initiated `samsh fetch`): loopback
  (`127.0.0.0/8`, `::1`) is permitted so you can inspect local dev servers and
  dashboards.
- **Strict**: loopback is blocked too. Applied automatically to **every
  cross-origin redirect** and to **all fetches triggered by search results**, so
  an attacker-controlled redirect cannot pivot to your localhost.

Operators who need an intranet host must opt in explicitly with
`SAMSH_SSRF_ALLOW_CIDRS=10.1.0.0/16`. That list is checked first and bypasses the
private-range block.

Scheme allow-list: only `http` and `https`. `file://`, `gopher://`, `ftp://`,
`data:` and every other scheme are rejected before any network call. Bodies are
capped at 8 MB and redirects at 5 hops.

### 3. Install / uninstall safety

`samsh install` writes into AI agent config files. To avoid destroying user data:

- The existing config is parsed first. If it is not valid JSON (after JSONC
  comment stripping), samsh **refuses to write** rather than clobbering it.
- A `*.samsh.bak` backup is written before the first modification and never
  overwritten on subsequent runs.
- Every key other than the `samsh` entry is preserved verbatim.
- Leading JSONC `//` comment lines are stripped for parsing and re-attached.
- `--dry-run` reports what would change and writes nothing.
- `samsh uninstall` removes only the `samsh` entry and leaves backups in place.

### 4. Output handling

- Command output is passed through as bytes; samsh does not eval or re-parse it.
- The tool-output cap (60 KB for MCP, configurable for CLI) truncates with an
  explicit marker rather than silently dropping data.
- The interactive timing footnote goes to **stderr**, and only when stderr is a
  character device, so redirects and pipelines are never corrupted.

### 5. Privacy

No telemetry, no analytics, no outbound calls except the `fetch` you requested.
Caches are in-memory and process-scoped; nothing is written to a cache
directory. Killing the process discards everything.

## Known limitations

- The fence does not confine external binaries (see above).
- `fetch` validates the hostname's resolved IPs at request time, but DNS
  rebinding between validation and connect is not fully mitigated. This matters
  only if you point `fetch` at a hostile DNS-controlled hostname, which is
  outside the normal agent workflow.
- Proxy configuration is honoured (`HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY`,
  and the WinINET system proxy). When a proxy is used, samsh validates the
  target URL's host but the proxy performs the actual connection, so the
  proxy operator sees the traffic.
