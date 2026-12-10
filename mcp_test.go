package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHTMLToMarkdown(t *testing.T) {
	html := `<html><head><title>Doc Title</title><style>b{}</style></head>
<body><script>var x=1;</script>
<h1>Main Heading</h1>
<p>Hello <strong>world</strong> and <a href="https://example.com">a link</a>.</p>
<h2>Sub Section</h2>
<ul><li>one</li><li>two</li></ul>
<pre>code line</pre>
</body></html>`

	title, md := HTMLToMarkdown(html)
	if title != "Doc Title" {
		t.Errorf("title = %q", title)
	}
	if strings.Contains(md, "var x") || strings.Contains(md, "b{}") {
		t.Errorf("script/style leaked into markdown: %q", md)
	}
	if !strings.Contains(md, "# Main Heading") {
		t.Errorf("h1 not converted: %q", md)
	}
	if !strings.Contains(md, "## Sub Section") {
		t.Errorf("h2 not converted: %q", md)
	}
	if !strings.Contains(md, "**world**") {
		t.Errorf("strong not converted: %q", md)
	}
	if !strings.Contains(md, "[a link](https://example.com)") {
		t.Errorf("link not converted: %q", md)
	}
	if !strings.Contains(md, "- one") {
		t.Errorf("list item not converted: %q", md)
	}
	if !strings.Contains(md, "code line") {
		t.Errorf("pre block lost: %q", md)
	}
}

func TestDistillBudget(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 400; i++ {
		sb.WriteString("## Section number ")
		sb.WriteString(itoa(i))
		sb.WriteString("\n")
		sb.WriteString(strings.Repeat("body text ", 40))
		sb.WriteString("\n\n")
	}
	out := Distill(sb.String(), "Big Page", "https://example.com")
	if len(out) > InlineBudget+200 {
		t.Errorf("distilled output exceeds inline budget: %d bytes", len(out))
	}
	if !strings.Contains(out, "## Structure") {
		t.Errorf("missing structure section: %q", out[:200])
	}
	if !strings.Contains(out, "url: https://example.com") {
		t.Error("missing url line")
	}
}

func TestDistillSmallDocNotTruncated(t *testing.T) {
	md := "# Title\n\nSome short body text here.\n\n## Part\n\nMore text.\n"
	out := Distill(md, "T", "https://e.com")
	if !strings.Contains(out, "Some short body text here.") {
		t.Errorf("preview missing body: %q", out)
	}
	if !strings.Contains(out, "Part") {
		t.Errorf("structure missing heading: %q", out)
	}
}

func TestDocumentSectionAndLines(t *testing.T) {
	doc := &Document{
		Markdown: "# A\nalpha\n## B\nbeta line\n## C\ngamma\n",
	}
	got, err := doc.Section("B")
	if err != nil {
		t.Fatalf("Section: %v", err)
	}
	if !strings.Contains(got, "beta line") {
		t.Errorf("section B = %q", got)
	}
	if strings.Contains(got, "gamma") {
		t.Errorf("section B leaked into C: %q", got)
	}
	lines, err := doc.Lines(1, 2)
	if err != nil {
		t.Fatalf("Lines: %v", err)
	}
	if lines != "# A\nalpha" {
		t.Errorf("Lines(1,2) = %q", lines)
	}
	if _, err := doc.Lines(1, 999); err != nil {
		t.Errorf("Lines should clamp end: %v", err)
	}
}

func TestDocumentFind(t *testing.T) {
	doc := &Document{Markdown: "alpha beta\nbeta only\ngamma\n"}
	got, err := doc.Find("alpha beta")
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if !strings.Contains(got, "alpha beta") || strings.Contains(got, "gamma") {
		t.Errorf("Find = %q", got)
	}
	if _, err := doc.Find("nonexistent"); err == nil {
		t.Error("expected error for no match")
	}
}

func TestSSRFBlocksMetadata(t *testing.T) {
	u, err := ValidateURL("http://169.254.169.254/latest/meta-data/")
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if err := checkURL(u, LoopbackOnly); err == nil {
		t.Error("cloud metadata endpoint must be blocked")
	}
}

func TestSSRFBlocksPrivate(t *testing.T) {
	u, _ := ValidateURL("http://192.168.1.1/")
	if err := checkURL(u, LoopbackOnly); err == nil {
		t.Error("private RFC1918 range must be blocked")
	}
}

func TestSSRFAllowsLoopbackOnly(t *testing.T) {
	u, _ := ValidateURL("http://127.0.0.1:8080/")
	if err := checkURL(u, LoopbackOnly); err != nil {
		t.Errorf("loopback should be allowed in LoopbackOnly: %v", err)
	}
	if err := checkURL(u, Strict); err == nil {
		t.Error("loopback must be blocked in Strict mode")
	}
}

func TestValidateURLRejectsSchemes(t *testing.T) {
	for _, bad := range []string{"file:///etc/passwd", "ftp://x/y", "javascript:alert(1)"} {
		if _, err := ValidateURL(bad); err == nil {
			t.Errorf("scheme %q should be rejected", bad)
		}
	}
}

// ---------------------------------------------------------------- MCP

func TestMCPInitialize(t *testing.T) {
	srv := newMCPServer()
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
	srv := newMCPServer()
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
	srv := newMCPServer()
	srv.runner = testRunner(t)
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
	srv := newMCPServer()
	srv.runner = testRunner(t)
	text, isErr := srv.callTool("run", map[string]any{})
	if !isErr || !strings.Contains(text, "command") {
		t.Errorf("expected missing-param error, got %q", text)
	}
}

func TestMCPRunBatch(t *testing.T) {
	srv := newMCPServer()
	srv.runner = testRunner(t)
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
	srv := newMCPServer()
	_, resp := srv.handle([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if resp != nil {
		t.Errorf("notification must not produce a response, got %+v", resp)
	}
}

func TestMCPUnknownMethod(t *testing.T) {
	srv := newMCPServer()
	_, resp := srv.handle([]byte(`{"jsonrpc":"2.0","id":9,"method":"bogus/method"}`))
	r := resp.(rpcResponse)
	if r.Error == nil || r.Error.Code != codeMethodNotFound {
		t.Errorf("expected method-not-found, got %+v", r.Error)
	}
}

func TestMCPSessionInfo(t *testing.T) {
	srv := newMCPServer()
	srv.runner = testRunner(t)
	text, _ := srv.callTool("session", map[string]any{"action": "info"})
	if !strings.Contains(text, "pwd:") || !strings.Contains(text, "builtins:") {
		t.Errorf("session info = %q", text)
	}
}

func TestMCPSessionCD(t *testing.T) {
	srv := newMCPServer()
	srv.runner = testRunner(t)
	text, isErr := srv.callTool("session", map[string]any{"action": "cd", "path": "sub"})
	if isErr {
		t.Fatalf("cd failed: %s", text)
	}
	if !strings.HasSuffix(srv.runner.Cwd(), "sub") {
		t.Errorf("cwd = %q", srv.runner.Cwd())
	}
}

func TestRunnerPersistsAcrossCalls(t *testing.T) {
	srv := newMCPServer()
	srv.runner = testRunner(t)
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
	srv := newMCPServer()
	before := srv.runner.Timeout

	out := srv.runBatch([]string{"echo a", "echo b", "echo c", "echo d"}, 5*time.Second)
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
	srv := newMCPServer()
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
