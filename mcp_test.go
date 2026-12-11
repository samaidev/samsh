package main

import (
	"context"
	"os"
	"path/filepath"

	"encoding/json"
	"github.com/samaidev/samsh/samshcore"
	"strings"
	"sync"
	"testing"
	"time"
)

// testRunnerMCP builds a fenced Runner for MCP-layer tests.
func testRunnerMCP(t *testing.T) *samshcore.Runner {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{
		"a.go": "package x\n\nfunc Hello() {}\n",
		"b.py": "def foo():\n    pass\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	return samshcore.NewRunner(samshcore.Options{Root: dir, Timeout: 10 * time.Second})
}

// A desktop embedder needs absolute paths outside the fence. --unrestricted
// (and SAMSH_UNRESTRICTED=1) must turn the fence off; the default stays fenced.
func TestMCPUnrestrictedRunner(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "x.txt")
	if err := os.WriteFile(target, []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	free := newMCPServerWith(samshcore.NewRunner(samshcore.Options{Root: root, Unrestricted: true}))
	text, isErr := free.callTool("run", map[string]any{"command": "cat " + target})
	if isErr || !strings.Contains(text, "outside") {
		t.Fatalf("unrestricted runner refused an absolute path: %q", text)
	}

	fenced := newMCPServerWith(samshcore.NewRunner(samshcore.Options{Root: root}))
	text, _ = fenced.callTool("run", map[string]any{"command": "cat " + target})
	if strings.Contains(text, "outside") {
		t.Fatalf("fenced runner read outside its root: %q", text)
	}

	if r := newMCPRunner([]string{"--unrestricted"}); !r.Unrestricted {
		t.Fatal("--unrestricted did not reach the runner")
	}
	t.Setenv("SAMSH_UNRESTRICTED", "1")
	if r := newMCPRunner(nil); !r.Unrestricted {
		t.Fatal("SAMSH_UNRESTRICTED=1 did not reach the runner")
	}
}

func TestMCPInitialize(t *testing.T) {
	srv := newMCPServerWith(testRunnerMCP(t))
	req := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	_, resp := srv.handle(req)
	r, ok := resp.(rpcResponse)
	if !ok {
		t.Fatalf("expected rpcResponse, got %T", resp)
	}
	m, _ := r.Result.(map[string]any)
	info, _ := m["serverInfo"].(map[string]any)
	if info["name"] != "samsh" {
		t.Errorf("serverInfo.name = %v", info["name"])
	}
}

func TestMCPToolsListIsFlat(t *testing.T) {
	srv := newMCPServerWith(testRunnerMCP(t))
	_, resp := srv.handle([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	r := resp.(rpcResponse)
	m := r.Result.(map[string]any)
	tools := m["tools"].([]map[string]any)
	if len(tools) != 4 {
		t.Errorf("expected exactly 4 tools, got %d", len(tools))
	}
	blob, _ := json.Marshal(tools)
	for _, banned := range []string{"anyOf", "oneOf", "allOf"} {
		if strings.Contains(string(blob), banned) {
			t.Errorf("tool schema must not contain %s", banned)
		}
	}
}

func TestMCPRunTool(t *testing.T) {
	srv := newMCPServerWith(testRunnerMCP(t))
	params := map[string]any{"name": "run", "arguments": map[string]any{"command": "echo mcp"}}
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": params})
	_, resp := srv.handle(raw)
	r := resp.(rpcResponse)
	if r.Error != nil {
		t.Fatalf("rpc error: %+v", r.Error)
	}
	res := r.Result.(map[string]any)
	content := res["content"].([]map[string]any)
	if !strings.Contains(content[0]["text"].(string), "mcp") {
		t.Errorf("run output = %v", content[0]["text"])
	}
}

func TestMCPRunMissingParam(t *testing.T) {
	srv := newMCPServerWith(testRunnerMCP(t))
	text, isErr := srv.callTool("run", map[string]any{})
	if !isErr || !strings.Contains(text, "command") {
		t.Errorf("expected missing-param error, got %q", text)
	}
}

func TestMCPRunBatch(t *testing.T) {
	srv := newMCPServerWith(testRunnerMCP(t))
	text, isErr := srv.callTool("run_batch", map[string]any{
		"commands": []interface{}{"echo one", "echo two", "pwd"},
	})
	if isErr {
		t.Fatalf("batch failed: %s", text)
	}
	for _, want := range []string{"one", "two", "batch: 3 commands"} {
		if !strings.Contains(text, want) {
			t.Errorf("batch output missing %q:\n%s", want, text)
		}
	}
}

func TestMCPNotificationHasNoResponse(t *testing.T) {
	srv := newMCPServerWith(testRunnerMCP(t))
	_, resp := srv.handle([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if resp != nil {
		t.Errorf("notification must not produce a response, got %+v", resp)
	}
}

func TestMCPUnknownMethod(t *testing.T) {
	srv := newMCPServerWith(testRunnerMCP(t))
	_, resp := srv.handle([]byte(`{"jsonrpc":"2.0","id":9,"method":"bogus/method"}`))
	r := resp.(rpcResponse)
	if r.Error == nil || r.Error.Code != codeMethodNotFound {
		t.Errorf("expected method-not-found, got %+v", r.Error)
	}
}

func TestMCPSessionInfo(t *testing.T) {
	r := testRunnerMCP(t)
	srv := newMCPServerWith(r)
	text, _ := srv.callTool("session", map[string]any{"action": "info"})
	if !strings.Contains(text, "pwd:") || !strings.Contains(text, "builtins:") {
		t.Errorf("session info = %q", text)
	}
}

func TestMCPSessionCD(t *testing.T) {
	r := testRunnerMCP(t)
	srv := newMCPServerWith(r)
	text, isErr := srv.callTool("session", map[string]any{"action": "cd", "path": "sub"})
	if isErr {
		t.Fatalf("cd failed: %s", text)
	}
	if !strings.HasSuffix(srv.runner.Cwd(), "sub") {
		t.Errorf("cwd = %q", srv.runner.Cwd())
	}
}

func TestRunnerPersistsAcrossCalls(t *testing.T) {
	r := testRunnerMCP(t)
	srv := newMCPServerWith(r)
	srv.runner.Run(context.Background(), "cd sub")
	text, _ := srv.callTool("run", map[string]any{"command": "pwd"})
	if !strings.HasSuffix(strings.TrimSpace(text), "sub") {
		t.Errorf("cwd did not persist across tool calls: %q", text)
	}
}

// TestRunBatchDoesNotMutateSharedTimeout guards the data race CI's -race run
// caught: runWithTimeout used to assign s.runner.Timeout on every call, so
// parallel run_batch goroutines raced on it. The fix passes the timeout as a
// parameter. This test asserts the observable contract.
func TestRunBatchDoesNotMutateSharedTimeout(t *testing.T) {
	srv := newMCPServerWith(testRunnerMCP(t))
	before := srv.runner.Timeout

	out := srv.runBatch([]string{"echo a", "echo b", "echo c", "echo d"}, 5*time.Second, "")
	if out == "" {
		t.Fatal("runBatch returned nothing")
	}
	if srv.runner.Timeout != before {
		t.Fatalf("runBatch mutated the shared default timeout: %s -> %s", before, srv.runner.Timeout)
	}
	for _, want := range []string{"a", "b", "c", "d"} {
		if !strings.Contains(out, want) {
			t.Errorf("batch output missing %q: %s", want, out)
		}
	}
}

// TestConcurrentRunCalls stresses the runner from many goroutines so -race has
// something to bite on. Under the old shared-mutable-Timeout design this fails.
func TestConcurrentRunCalls(t *testing.T) {
	srv := newMCPServerWith(testRunnerMCP(t))
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res := srv.runWithTimeout("echo ok", time.Duration(1000+i)*time.Millisecond)
			if res.ExitCode != 0 {
				t.Errorf("goroutine %d: exit %d", i, res.ExitCode)
			}
		}(i)
	}
	wg.Wait()
}
