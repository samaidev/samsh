// Package main — samsh entrypoint.
//
// samsh is a fast native command runner, a smart web distiller and an MCP
// server in one standalone binary. It has three faces:
//
//	samsh run "cmd"          one-shot command execution (pipe friendly)
//	samsh fetch <url>        distill a web page into a compact structural map
//	samsh mcp [--unrestricted] MCP server over stdio (run / run_batch / session / fetch)
//	samsh install [--dry-run] configure detected AI agents, add hooks + rules
//	samsh uninstall          remove everything install added
//	samsh doctor             print environment + self benchmark
//	samsh builtins           list built-in commands
//
// Everything lives in one static binary with zero third-party dependencies.
package main

import (
	"fmt"
	"github.com/samaidev/samsh/samshcore"
	"os"
	"runtime"
)

// version 默认取 samshcore.BuildVersion（单一事实源），发布构建仍可用
// -ldflags "-X main.version=..." 覆盖。此前这里硬编码 0.3.1，而 BuildVersion
// 已到 0.3.4，导致手工构建/上传的发布件自报 0.3.1（v0.3.4 六个二进制实测如此）。
var version = samshcore.BuildVersion

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]

	switch cmd {
	case "run":
		os.Exit(cmdRun(args))
	case "fetch":
		os.Exit(cmdFetch(args))
	case "mcp":
		os.Exit(cmdMCP(args))
	case "builtins":
		samshcore.PrintBuiltins()
	case "doctor":
		os.Exit(cmdDoctor(args))
	case "install":
		os.Exit(cmdInstall(args))
	case "uninstall":
		os.Exit(cmdUninstall(args))
	case "version", "--version", "-v":
		fmt.Printf("samsh %s %s/%s (%s)\n", version, runtime.GOOS, runtime.GOARCH, runtime.Version())
	case "help", "--help", "-h":
		usage()
	default:
		// Unknown verb -> treat the whole arg list as a command, like `sh -c`.
		os.Exit(cmdRun(os.Args[1:]))
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `samsh — fast native command runner + smart web distiller + MCP server

USAGE
  samsh run [--raw] [--max-chars N] [-q] "command..."   run a command string
  samsh run -- <argv...>                              run an argv directly
  samsh fetch [--raw] [--max-chars N] <url>            distill a web page
  samsh mcp [--unrestricted]                          MCP server on stdio
  samsh builtins                                      list built-in commands
  samsh doctor                                        environment + benchmark
  samsh install [--dry-run] [--only a,b]              wire up AI agents
  samsh uninstall                                     remove agent wiring
  samsh version                                       print version

ENVIRONMENT
  SAMSH_NO_BUILTIN        comma list of built-ins to bypass (rg,jq,... or 1/*)
  SAMSH_ROOT              filesystem fence for built-in file operations
  SAMSH_QUIET             when 1, suppress the stderr timing footnote
  SAMSH_TIMEOUT_MS        per-command timeout for external commands (default 30000)
  SAMSH_FETCH_TTL         web cache ttl in seconds (default 3600)
  SAMSH_SSRF_ALLOW_CIDRS  extra CIDRs allowed for fetch (comma separated)
  SAMSH_UNRESTRICTED      1 disables the root fence in MCP mode (desktop use)
`)
}
