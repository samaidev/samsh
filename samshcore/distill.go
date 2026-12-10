package samshcore

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	scriptRe   = regexp.MustCompile(`(?is)<(script|style|noscript|svg|iframe|template)[^>]*>.*?</(script|style|noscript|svg|iframe|template)>`)
	commentRe  = regexp.MustCompile(`(?s)<!--.*?-->`)
	headRe     = regexp.MustCompile(`(?is)<head[^>]*>.*?</head>`)
	titleRe    = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	hRe        = regexp.MustCompile(`(?is)<h([1-6])[^>]*>(.*?)</h[1-6]>`)
	hLevelRe   [7]*regexp.Regexp // indexed by heading level 1..6
	tagRe      = regexp.MustCompile(`(?s)<[^>]+>`)
	wsRe       = regexp.MustCompile(`[ \t\x0b\f\r]+`)
	blankRe    = regexp.MustCompile(`\n{3,}`)
	linkRe     = regexp.MustCompile(`(?is)<a\s[^>]*href="([^"]+)"[^>]*>(.*?)</a>`)
	imgRe      = regexp.MustCompile(`(?is)<img\s[^>]*>`)
	altRe      = regexp.MustCompile(`(?is)alt="([^"]*)"`)
	liRe       = regexp.MustCompile(`(?is)<li[^>]*>`)
	brRe       = regexp.MustCompile(`(?is)<br\s*/?>`)
	blockRe    = regexp.MustCompile(`(?is)</?(p|div|section|article|header|footer|nav|main|aside|ul|ol|table|tr|blockquote|pre|form|figure)[^>]*>`)
	tdRe       = regexp.MustCompile(`(?is)</t[dh]\s*>`)
	trRe       = regexp.MustCompile(`(?is)</tr\s*>`)
	preRe      = regexp.MustCompile(`(?is)<pre[^>]*>(.*?)</pre>`)
	codeRe     = regexp.MustCompile(`(?is)<code[^>]*>(.*?)</code>`)
	strongRe   = regexp.MustCompile(`(?is)</?(strong|b)>`)
	emRe       = regexp.MustCompile(`(?is)</?(em|i)>`)
	entityRepl *strings.Replacer
)

func init() {
	// Go's regexp has no backreferences, so a generic `</h[1-6]>` closer would
	// let <h1>..</h2> span and swallow intermediate headings. Compile one
	// regex per level instead: the closer then always matches the opener.
	for lvl := 1; lvl <= 6; lvl++ {
		hLevelRe[lvl] = regexp.MustCompile(fmt.Sprintf(`(?is)<h%d[^>]*>(.*?)</h%d>`, lvl, lvl))
	}

	entityRepl = strings.NewReplacer(
		"&nbsp;", " ", "&amp;", "&", "&lt;", "<", "&gt;", ">",
		"&quot;", `"`, "&#39;", "'", "&apos;", "'", "&mdash;", "—",
		"&ndash;", "–", "&hellip;", "…", "&rsquo;", "'", "&lsquo;", "'",
		"&ldquo;", `"`, "&rdquo;", `"`, "&copy;", "©", "&middot;", "·",
	)
}

// HTMLToMarkdown converts an HTML page into compact, agent-friendly markdown
// and returns the page title. It is deliberately regex-based: zero deps, fast,
// and good enough for the structural map an agent actually consumes.
func HTMLToMarkdown(html string) (string, string) {
	title := ""
	if m := titleRe.FindStringSubmatch(html); len(m) == 2 {
		title = cleanText(m[1])
	}

	// Preserve <pre> blocks verbatim before stripping tags.
	var preBlocks []string
	html = preRe.ReplaceAllStringFunc(html, func(s string) string {
		inner := preRe.FindStringSubmatch(s)
		code := ""
		if len(inner) == 2 {
			code = inner[1]
		}
		code = tagRe.ReplaceAllString(code, "")
		code = entityRepl.Replace(code)
		preBlocks = append(preBlocks, "```\n"+strings.Trim(code, "\n")+"\n```")
		return fmt.Sprintf("\n\x00PRE%d\x00\n", len(preBlocks)-1)
	})

	html = commentRe.ReplaceAllString(html, "")
	html = scriptRe.ReplaceAllString(html, "")
	html = headRe.ReplaceAllString(html, "")

	// Headings become markdown headings. Process level by level so nested or
	// sibling headings never consume each other.
	for lvl := 1; lvl <= 6; lvl++ {
		re := hLevelRe[lvl]
		if re == nil {
			continue
		}
		html = re.ReplaceAllStringFunc(html, func(s string) string {
			m := re.FindStringSubmatch(s)
			if len(m) != 2 {
				return s
			}
			text := cleanText(m[1])
			if text == "" {
				return ""
			}
			return "\n\n" + strings.Repeat("#", lvl) + " " + text + "\n\n"
		})
	}

	html = liRe.ReplaceAllString(html, "\n- ")
	html = brRe.ReplaceAllString(html, "\n")
	html = tdRe.ReplaceAllString(html, " | ")
	html = trRe.ReplaceAllString(html, "\n")
	html = strongRe.ReplaceAllString(html, "**")
	html = emRe.ReplaceAllString(html, "_")

	// Inline links -> [text](href)
	html = linkRe.ReplaceAllStringFunc(html, func(s string) string {
		m := linkRe.FindStringSubmatch(s)
		if len(m) != 3 {
			return s
		}
		text := cleanText(m[2])
		href := strings.TrimSpace(m[1])
		if text == "" {
			return ""
		}
		if href == "" || strings.HasPrefix(href, "#") || strings.HasPrefix(href, "javascript:") {
			return text
		}
		if len(href) > 120 {
			href = href[:120] + "..."
		}
		if len(text) > 80 {
			text = text[:80] + "..."
		}
		return "[" + text + "](" + href + ")"
	})

	html = imgRe.ReplaceAllStringFunc(html, func(s string) string {
		if m := altRe.FindStringSubmatch(s); len(m) == 2 && m[1] != "" {
			return "[img: " + m[1] + "]"
		}
		return ""
	})

	html = blockRe.ReplaceAllString(html, "\n\n")
	html = tagRe.ReplaceAllString(html, "")
	html = entityRepl.Replace(html)

	var sb strings.Builder
	for _, line := range strings.Split(html, "\n") {
		l := wsRe.ReplaceAllString(line, " ")
		l = strings.TrimRight(l, " ")
		if strings.TrimSpace(l) == "" {
			sb.WriteString("\n")
			continue
		}
		sb.WriteString(l + "\n")
	}
	out := sb.String()

	// Restore code blocks.
	for i, block := range preBlocks {
		out = strings.ReplaceAll(out, fmt.Sprintf("\x00PRE%d\x00", i), block)
	}
	out = blankRe.ReplaceAllString(out, "\n\n")
	out = strings.TrimSpace(out)
	return title, out
}

// cleanText strips tags, collapses whitespace and decodes entities.
func cleanText(s string) string {
	s = tagRe.ReplaceAllString(s, " ")
	s = entityRepl.Replace(s)
	s = strings.Join(strings.Fields(s), " ")
	return s
}

const (
	// InlineBudget is the hard cap on distilled output. 8.8 KB sits under the
	// 10 KB inline cutoff most agents use before spilling to a temp file.
	InlineBudget = 8800
	// maxHeadings caps the structural map size.
	maxHeadings = 80
)

// Distill builds a compact structural map: a heading outline with line numbers
// plus a short head preview. An agent can then request exactly the section or
// line range it needs instead of ingesting the whole page.
func Distill(markdown, title, srcURL string) string {
	lines := strings.Split(markdown, "\n")

	type heading struct {
		level int
		text  string
		line  int
	}
	var heads []heading
	for i, l := range lines {
		if !strings.HasPrefix(l, "#") {
			continue
		}
		level := 0
		for level < len(l) && l[level] == '#' {
			level++
		}
		text := strings.TrimSpace(l[level:])
		if text == "" {
			continue
		}
		heads = append(heads, heading{level, text, i + 1})
		if len(heads) >= maxHeadings {
			break
		}
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s\n", title)
	fmt.Fprintf(&sb, "url: %s\n", srcURL)
	fmt.Fprintf(&sb, "size: %d lines, %d bytes | distilled\n\n", len(lines), len(markdown))

	if len(heads) > 0 {
		sb.WriteString("## Structure (fetch --section NAME | --lines A-B to read)\n")
		for _, h := range heads {
			indent := strings.Repeat("  ", maxInt(0, h.level-1))
			fmt.Fprintf(&sb, "%s- L%d %s\n", indent, h.line, truncate(h.text, 110))
		}
		sb.WriteString("\n")
	}

	// Head preview: prefer real prose so the agent gets article context instead
	// of the site's navigation bar, which dominates most pages' first kilobyte.
	sb.WriteString("## Preview\n")
	const previewLines = 14
	added := 0
	for _, wantProse := range []bool{true, false} {
		if added >= previewLines {
			break
		}
		for _, l := range lines {
			if added >= previewLines || sb.Len() > InlineBudget-400 {
				break
			}
			t := strings.TrimSpace(l)
			if t == "" || strings.HasPrefix(t, "#") || isNavNoise(t) {
				continue
			}
			if wantProse && !looksLikeProse(t) {
				continue
			}
			if len(t) > 320 {
				t = truncate(t, 320)
			}
			sb.WriteString(t + "\n")
			added++
		}
	}

	out := sb.String()
	if len(out) > InlineBudget {
		out = truncate(out, InlineBudget) + "\n... [truncated to inline budget]"
	}
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// isNavNoise reports whether a preview line looks like site navigation rather
// than article prose. Nav bars dominate the first kilobyte of most pages and
// are pure token waste for an agent.
func isNavNoise(t string) bool {
	// A line that is nothing but one markdown link is chrome.
	if strings.HasPrefix(t, "[") && strings.HasSuffix(t, ")") && strings.Count(t, "](") == 1 {
		return true
	}
	// Bare bullets and separators.
	if t == "-" || t == "*" || t == "" {
		return true
	}
	// Very short fragments without sentence punctuation are menu labels.
	if len(t) <= 30 && !strings.ContainsAny(t, ".,;:!?。，") && !strings.Contains(t, "](") {
		return true
	}
	// Explicitly navigation-ish vocabulary.
	lower := strings.ToLower(t)
	for _, w := range []string{"arrow_drop_down", "press enter to", "skip to main",
		"toggle navigation", "cookie", "accept all", "subscribe to our newsletter"} {
		if strings.Contains(lower, w) {
			return true
		}
	}
	return false
}

// looksLikeProse reports whether a line reads like article text rather than a
// navigation label: long enough to carry information and ending in punctuation.
func looksLikeProse(t string) bool {
	if len(t) < 60 {
		return false
	}
	for _, suffix := range []string{".", "!", "?", ":", ")", "\u3002", "\uff01", "\uff1f"} {
		if strings.HasSuffix(t, suffix) {
			return true
		}
	}
	return false
}
