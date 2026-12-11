package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"github.com/samaidev/samsh/samshcore"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------- JSON-RPC wire

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternalError  = -32603
)

// mcpServer holds the long-lived state shared by every tool call: a single
// samshcore.Runner (so cwd and caches persist between calls) and a single samshcore.Fetcher.
type mcpServer struct {
	runner  *samshcore.Runner
	fetcher *samshcore.Fetcher
	version string
	mu      sync.Mutex
	started time.Time
	calls   int
}

func newMCPServer() *mcpServer {
	return &mcpServer{
		runner:  samshcore.NewRunner(samshcore.Options{}),
		fetcher: samshcore.NewFetcher(samshcore.LoopbackOnly),
		version: version,
		started: time.Now(),
	}
}

// newMCPServerWith builds a server around an existing runner. The MCP layer
// owns no execution state of its own, so handing it a preconfigured runner is
// how tests (and embedders) pin the fence, cwd and timeout.
func newMCPServerWith(r *samshcore.Runner) *mcpServer {
	return &mcpServer{
		runner:  r,
		fetcher: samshcore.NewFetcher(samshcore.LoopbackOnly),
		version: version,
		started: time.Now(),
	}
}

// newMCPRunner builds the long-lived Runner used by the stdio server.
//
// --unrestricted (or SAMSH_UNRESTRICTED=1) disables the root fence. A desktop
// application whose operator is the user needs this: absolute paths outside
// the workspace are normal there, while the fence is right for a multi-tenant
// server. The fence stays on by default.
func newMCPRunner(args []string) *samshcore.Runner {
	unrestricted, _ := samshcore.HasFlag(args, "unrestricted")
	if samshcore.EnvOr("SAMSH_UNRESTRICTED", "") == "1" {
		unrestricted = true
	}
	// SAMSH_ROOT relocates the fence; the working directory must follow it,
	// otherwise every relative path resolves against the launch directory and
	// lands outside the fence (so built-ins refuse to touch it).
	return samshcore.NewRunner(samshcore.Options{
		Root:         samshcore.EnvOr("SAMSH_ROOT", ""),
		Unrestricted: unrestricted,
	})
}

// cmdMCP runs the stdio MCP loop. MCP frames are newline-delimited JSON.
func cmdMCP(args []string) int {
	srv := newMCPServerWith(newMCPRunner(args))
	in := bufio.NewReaderSize(os.Stdin, 1<<20)
	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()

	enc := json.NewEncoder(out)
	for {
		line, err := in.ReadBytes('\n')
		if len(line) > 0 {
			resp, notify := srv.handle(line)
			if notify != nil {
				enc.Encode(notify)
				out.Flush()
			}
			if resp != nil {
				if e := enc.Encode(resp); e != nil {
					return 1
				}
				if e := out.Flush(); e != nil {
					return 1
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				return 0
			}
			return 1
		}
	}
}

// handle processes one JSON-RPC frame. It returns an optional notification to
// emit first and an optional response (nil for notifications).
func (s *mcpServer) handle(raw []byte) (any, any) {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, rpcResponse{JSONRPC: "2.0", Error: &rpcError{
			Code: codeParseError, Message: "parse error: " + err.Error()}}
	}

	// Notifications (no id) never get a response.
	isNotification := len(req.ID) == 0

	switch req.Method {
	case "initialize":
		res := map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{
				"name":    "samsh",
				"version": s.version,
			},
			"instructions": "samsh is a fast native command runner and web distiller. " +
				"Prefer run_batch for independent commands: one call, all results, no extra round-trips. " +
				"Use fetch to read web pages; it returns a compact structural map you can address with section/lines/find.",
		}
		return nil, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: res}

	case "notifications/initialized", "initialized":
		return nil, nil

	case "tools/list":
		return nil, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
			"tools": toolDefs(),
		}}

	case "tools/call":
		var p struct {
			Name      string                 `json:"name"`
			Arguments map[string]interface{} `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{
				Code: codeInvalidParams, Message: "invalid params: " + err.Error()}}
		}
		text, isErr := s.callTool(p.Name, p.Arguments)
		result := map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
		}
		if isErr {
			result["isError"] = true
		}
		return nil, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result}

	case "ping":
		return nil, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}

	case "shutdown":
		if isNotification {
			return nil, nil
		}
		return nil, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: nil}
	}

	if isNotification {
		return nil, nil
	}
	return nil, rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{
		Code:    codeMethodNotFound,
		Message: "method not found: " + req.Method,
	}}
}

// ---------------------------------------------------------------- tool schemas
//
// Exactly four flat tools. No anyOf / oneOf anywhere: some clients (and their
// tool-schema compilers) choke on union types and inflate every prompt.

func toolDefs() []map[string]any {
	obj := func(props map[string]any, required ...string) map[string]any {
		s := map[string]any{"type": "object", "properties": props}
		if len(required) > 0 {
			s["required"] = required
		}
		return s
	}
	str := func(desc string) map[string]any {
		return map[string]any{"type": "string", "description": desc}
	}
	num := func(desc string) map[string]any {
		return map[string]any{"type": "integer", "description": desc}
	}

	return []map[string]any{
		{
			"name": "run",
			"description": "Execute one shell command string and return its stdout, stderr and exit code. " +
				"Same process across calls, so there is no shell startup cost. " +
				"Supports pipes (|), redirects (> >>), quoting and a persistent cd. " +
				rulesText(),
			"inputSchema": obj(map[string]any{
				"command":    str("The command line to run."),
				"timeout_ms": num("Optional per-call timeout in milliseconds (default 30000)."),
				"shell": str("Optional interpreter override: auto (default), bash, sh, cmd or powershell. " +
					"cmd/powershell are honoured for every command, bash/sh only for lines that need a real shell."),
			}, "command"),
			"annotations": map[string]any{
				"_meta": map[string]any{"anthropic/alwaysLoad": true},
			},
		},
		{
			"name": "run_batch",
			"description": "Execute several independent commands in parallel and return all results together. " +
				"Use this instead of N separate run calls: it removes N-1 model round-trips and the repeated prompt replay that dominates cost.",
			"inputSchema": obj(map[string]any{
				"commands": map[string]any{
					"type":        "array",
					"description": "Command lines to run concurrently.",
					"items":       map[string]any{"type": "string"},
				},
				"timeout_ms": num("Optional per-command timeout in milliseconds (default 30000)."),
				"shell":      str("Optional interpreter override for every command in the batch: auto, bash, sh, cmd, powershell."),
			}, "commands"),
			"annotations": map[string]any{
				"_meta": map[string]any{"anthropic/alwaysLoad": true},
			},
		},
		{
			"name":        "session",
			"description": "Inspect or change the samsh session: pwd, root fence, cwd, cache statistics and recent calls.",
			"inputSchema": obj(map[string]any{
				"action": str("One of: info, cd, root, reset, cache_clear, cache_sweep."),
				"path":   str("Target path for action=cd or action=root."),
			}, "action"),
			"annotations": map[string]any{
				"_meta": map[string]any{"anthropic/alwaysLoad": true},
			},
		},
		{
			"name": "fetch",
			"description": "Fetch a web page and return a compact structural map (heading outline with line numbers) " +
				"instead of the full page. Then request only the part you need with section, lines or find.",
			"inputSchema": obj(map[string]any{
				"url":     str("http(s) URL to fetch."),
				"section": str("Optional: heading text to extract as a markdown section."),
				"lines":   str("Optional: inclusive line range 'A-B' into the markdown."),
				"find":    str("Optional: space separated terms; returns matching lines."),
				"raw":     map[string]any{"type": "boolean", "description": "Return the full markdown instead of the structural map."},
			}, "url"),
			"annotations": map[string]any{
				"_meta": map[string]any{"anthropic/alwaysLoad": true},
			},
		},
	}
}

// ---------------------------------------------------------------- tool calls

func (s *mcpServer) callTool(name string, a map[string]interface{}) (string, bool) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()

	timeout := s.runner.Timeout
	if v, ok := a["timeout_ms"]; ok {
		if n, ok := toInt(v); ok && n > 0 {
			timeout = time.Duration(n) * time.Millisecond
		}
	}

	shell, shellErr := samshcore.NormalizeShell(stringArg(a, "shell"))
	if shellErr != nil {
		return "error: " + shellErr.Error(), true
	}

	switch name {
	case "run":
		cmd, _ := a["command"].(string)
		if strings.TrimSpace(cmd) == "" {
			return "error: missing required parameter \"command\"", true
		}
		return formatRun(s.runAs(cmd, timeout, shell)), false

	case "run_batch":
		raw, ok := a["commands"].([]interface{})
		if !ok || len(raw) == 0 {
			return "error: missing required parameter \"commands\" (non-empty array of strings)", true
		}
		var cmds []string
		for _, r := range raw {
			if s, ok := r.(string); ok && strings.TrimSpace(s) != "" {
				cmds = append(cmds, s)
			}
		}
		if len(cmds) == 0 {
			return "error: \"commands\" contained no usable strings", true
		}
		return s.runBatch(cmds, timeout, shell), false

	case "session":
		return s.sessionTool(a), false

	case "fetch":
		u, _ := a["url"].(string)
		if u == "" {
			return "error: missing required parameter \"url\"", true
		}
		return s.fetchTool(u, a), false
	}
	return fmt.Sprintf("error: unknown tool %q", name), true
}

// runWithTimeout executes cmd with an explicit per-call timeout.
//
// It must NOT write s.runner.Timeout: runBatch calls this from several
// goroutines at once, and mutating shared state there is a data race (caught
// by CI's -race run). The timeout travels as a parameter instead, and the
// samshcore.Runner's stored default is left untouched.
func (s *mcpServer) runWithTimeout(cmd string, timeout time.Duration) samshcore.Result {
	return s.runAs(cmd, timeout, "")
}

// runAs is runWithTimeout with a per-call interpreter override.
//
// Runner is copied by value instead of mutated: runBatch fans out into several
// goroutines and a shared field write would be a data race. Runner holds no
// locks or channels -- only plain fields -- so a value copy is safe.
func (s *mcpServer) runAs(cmd string, timeout time.Duration, shell string) samshcore.Result {
	ctx, cancel := context.WithTimeout(context.Background(), timeout+5*time.Second)
	defer cancel()
	r := *s.runner
	r.Shell = shell
	return r.RunWithTimeout(ctx, cmd, timeout)
}

type batchItem struct {
	Cmd    string  `json:"command"`
	Index  int     `json:"index"`
	Code   int     `json:"exit_code"`
	Millis float64 `json:"duration_ms"`
	Stdout string  `json:"stdout"`
	Stderr string  `json:"stderr,omitempty"`
	Err    string  `json:"error,omitempty"`
}

// runBatch executes commands concurrently on the shared runner. Cwd-changing
// commands are run sequentially first so a `cd` is visible to its siblings.
func (s *mcpServer) runBatch(cmds []string, timeout time.Duration, shell string) string {
	results := make([]batchItem, len(cmds))

	var cdCmds, others []int
	for i, c := range cmds {
		if _, ok := samshcore.StripCD(strings.TrimSpace(c)); ok {
			cdCmds = append(cdCmds, i)
		} else {
			others = append(others, i)
		}
	}
	for _, i := range cdCmds {
		res := s.runAs(cmds[i], timeout, shell)
		results[i] = batchItem{
			Cmd: cmds[i], Index: i, Code: res.ExitCode, Millis: res.Millis,
			Stdout: res.Stdout, Stderr: res.Stderr, Err: res.Err,
		}
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, i := range others {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res := s.runAs(cmds[i], timeout, shell)
			mu.Lock()
			results[i] = batchItem{
				Cmd: cmds[i], Index: i, Code: res.ExitCode, Millis: res.Millis,
				Stdout: res.Stdout, Stderr: res.Stderr, Err: res.Err,
			}
			mu.Unlock()
		}(i)
	}
	wg.Wait()

	var sb strings.Builder
	total := 0.0
	for _, r := range results {
		total += r.Millis
	}
	fmt.Fprintf(&sb, "batch: %d commands in %.1f ms\n", len(results), total)
	for _, r := range results {
		fmt.Fprintf(&sb, "\n=== [%d] $ %s\n", r.Index, r.Cmd)
		if r.Stdout != "" {
			sb.WriteString(r.Stdout)
			if !strings.HasSuffix(r.Stdout, "\n") {
				sb.WriteByte('\n')
			}
		}
		if r.Stderr != "" {
			sb.WriteString("stderr: " + r.Stderr)
			if !strings.HasSuffix(r.Stderr, "\n") {
				sb.WriteByte('\n')
			}
		}
		if r.Err != "" {
			fmt.Fprintf(&sb, "error: %s\n", r.Err)
		}
		if r.Code != 0 {
			fmt.Fprintf(&sb, "exit: %d\n", r.Code)
		}
	}
	out := sb.String()
	return truncateToolOutput(out)
}

func (s *mcpServer) sessionTool(a map[string]interface{}) string {
	action, _ := a["action"].(string)
	path, _ := a["path"].(string)

	switch action {
	case "info", "":
		entries, bytes, hits, misses := samshcore.CacheStoreForTest().Stats()
		pages := samshcore.PageCacheForTest().Len()
		var sb strings.Builder
		fmt.Fprintf(&sb, "samsh %s\n", s.version)
		fmt.Fprintf(&sb, "pwd:    %s\n", s.runner.Cwd())
		fmt.Fprintf(&sb, "root:   %s (filesystem fence)\n", s.runner.Root)
		fmt.Fprintf(&sb, "timeout: %s\n", s.runner.Timeout)
		fmt.Fprintf(&sb, "builtins: %d\n", samshcore.BuiltinCount())
		fmt.Fprintf(&sb, "fs cache: %d entries, %d bytes, %d hits / %d misses\n", entries, bytes, hits, misses)
		pc := samshcore.PageCacheForTest()
		fmt.Fprintf(&sb, "page cache: %d pages, %d / %d bytes (LRU-bounded)\n",
			pages, pc.Bytes(), samshcore.PageCacheBudget())
		fmt.Fprintf(&sb, "calls:  %d since %s\n", s.calls, s.started.Format(time.RFC3339))
		return sb.String()

	case "cd":
		res := s.runner.DoCD(path)
		if res.ExitCode != 0 {
			return "error: " + strings.TrimSpace(res.Stderr+res.Err)
		}
		return "cwd: " + s.runner.Cwd()

	case "root":
		if path == "" {
			return "root: " + s.runner.Root
		}
		abs, err := pathsAbs(path)
		if err != nil {
			return "error: " + err.Error()
		}
		s.runner.Root = abs
		s.runner.CwdPath = abs
		return "root fence set to " + abs

	case "reset":
		s.runner.CwdPath = s.runner.Root
		samshcore.ClearCaches()
		return "session reset: cwd=" + s.runner.Cwd()

	case "cache_clear":
		samshcore.ClearCaches()
		return "caches cleared"

	case "cache_sweep":
		// Drop only expired pages, keeping the still-warm working set. Useful
		// for a resident server idling between bursts of fetches.
		n := samshcore.PageCacheForTest().SweepExpired()
		return fmt.Sprintf("swept %d expired pages; %d pages / %d bytes retained",
			n, samshcore.PageCacheForTest().Len(), samshcore.PageCacheForTest().Bytes())
	}
	return "error: unknown action " + action + " (use info, cd, root, reset, cache_clear, cache_sweep)"
}

func (s *mcpServer) fetchTool(u string, a map[string]interface{}) string {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	doc, err := s.fetcher.Fetch(ctx, u)
	if err != nil {
		return "error: " + err.Error()
	}

	raw, _ := a["raw"].(bool)
	section, _ := a["section"].(string)
	linesRange, _ := a["lines"].(string)
	find, _ := a["find"].(string)

	var body string
	switch {
	case find != "":
		if out, err := doc.Find(find); err == nil {
			body = out
		} else {
			return "error: " + err.Error()
		}
	case linesRange != "":
		from, to, ok := parseLineRange(linesRange)
		if !ok {
			return "error: \"lines\" must look like 120-160"
		}
		if out, err := doc.Lines(from, to); err == nil {
			body = out
		} else {
			return "error: " + err.Error()
		}
	case section != "":
		if out, err := doc.Section(section); err == nil {
			body = out
		} else {
			return "error: " + err.Error()
		}
	case raw:
		body = doc.Markdown
	default:
		body = doc.Distilled
	}
	if len(body) > 200000 {
		body = body[:200000] + "\n... [truncated]"
	}
	fmt.Fprintf(&fmtNoop{}, "")
	return body
}

// fmtNoop keeps fmt imported for future formatting hooks.
type fmtNoop struct{}

func (fmtNoop) Write(p []byte) (int, error) { return len(p), nil }

func parseLineRange(s string) (int, int, bool) {
	fromS, toS, ok := strings.Cut(strings.TrimSpace(s), "-")
	if !ok {
		return 0, 0, false
	}
	from, e1 := samshcore.AtoiSafe(fromS)
	to, e2 := samshcore.AtoiSafe(toS)
	if e1 != nil || e2 != nil || from < 1 || to < from {
		return 0, 0, false
	}
	return from, to, true
}

func toInt(v interface{}) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case string:
		i, err := samshcore.AtoiSafe(n)
		return i, err == nil
	}
	return 0, false
}

// formatRun renders a single command result for the model.
const maxToolOutput = 60000

func formatRun(res samshcore.Result) string {
	var sb strings.Builder
	if res.Stdout != "" {
		sb.WriteString(res.Stdout)
	}
	if res.Stderr != "" {
		if sb.Len() > 0 && !strings.HasSuffix(sb.String(), "\n") {
			sb.WriteByte('\n')
		}
		sb.WriteString("stderr: " + res.Stderr)
	}
	if res.Err != "" {
		fmt.Fprintf(&sb, "\nerror: %s", res.Err)
	}
	if res.ExitCode != 0 {
		fmt.Fprintf(&sb, "\nexit: %d", res.ExitCode)
	}
	if sb.Len() == 0 {
		return fmt.Sprintf("(no output, exit %d, %.2f ms)", res.ExitCode, res.Millis)
	}
	return truncateToolOutput(sb.String())
}

func truncateToolOutput(s string) string {
	if len(s) <= maxToolOutput {
		return s
	}
	head := s[:maxToolOutput]
	return head + fmt.Sprintf("\n... [truncated %d bytes; narrow the command instead of dumping everything]", len(s)-maxToolOutput)
}

// bufsort keeps sort deterministic in diagnostics.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// stringArg reads a string argument, tolerating clients that send null.
func stringArg(a map[string]interface{}, key string) string {
	if v, ok := a[key]; ok {
		if sv, ok := v.(string); ok {
			return sv
		}
	}
	return ""
}

// rulesText is appended to the run tool description: the deterministic rules
// an agent otherwise learns by failing once.
func rulesText() string {
	return " " + strings.ReplaceAll(samshcore.ShellHint(), "\n", " ")
}
