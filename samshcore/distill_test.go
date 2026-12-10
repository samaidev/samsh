package samshcore

import (
	"strings"
	"testing"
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
