package samshcore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// SSRFPolicy controls which hosts fetch may reach.
type SSRFPolicy int

const (
	// LoopbackOnly is the default for user-initiated fetch: the local machine
	// is allowed (dev servers, dashboards) but cloud metadata endpoints and
	// private LAN ranges are not.
	LoopbackOnly SSRFPolicy = iota
	// Strict blocks loopback too; used for every cross-origin redirect and for
	// any fetch triggered by a search result.
	Strict
)

const (
	maxFetchBytes = 8 << 20   // hard cap on downloaded body
	defaultTTL    = time.Hour // warm cache lifetime for a page
	maxRedirects  = 5
)

// PageCache stores distilled pages so repeated lookups are millisecond-cheap.
type PageCache struct {
	mu      sync.Mutex
	entries map[string]*pageEntry
}

type pageEntry struct {
	doc     *Document
	expires time.Time
}

var pageCache = &PageCache{entries: make(map[string]*pageEntry)}

func (c *PageCache) Get(key string) (*Document, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || time.Now().After(e.expires) {
		delete(c.entries, key)
		return nil, false
	}
	return e.doc, true
}

func (c *PageCache) Put(key string, doc *Document, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = &pageEntry{doc: doc, expires: time.Now().Add(ttl)}
}

// Document is a fetched page in both raw and distilled form.
type Document struct {
	URL        string
	Title      string
	RawBytes   int
	Markdown   string
	Distilled  string
	FetchedAt  time.Time
	StatusCode int
}

// Fetcher performs SSRF-guarded HTTP requests.
type Fetcher struct {
	Client *http.Client
	Policy SSRFPolicy
}

// NewFetcher builds a fetcher honouring HTTP(S)_PROXY / NO_PROXY.
func NewFetcher(policy SSRFPolicy) *Fetcher {
	dial := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dial.DialContext,
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
	}
	return &Fetcher{
		Policy: policy,
		Client: &http.Client{
			Transport: tr,
			Timeout:   45 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= maxRedirects {
					return errors.New("too many redirects")
				}
				// A cross-origin hop always escalates to Strict.
				if len(via) > 0 && !sameOrigin(via[0].URL, req.URL) {
					if err := checkURL(req.URL, Strict); err != nil {
						return err
					}
					return nil
				}
				return checkURL(req.URL, policy)
			},
		},
	}
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

// ValidateURL rejects non-http(s) schemes and disallowed targets.
func ValidateURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported scheme %q (only http/https)", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("url has no host")
	}
	return u, nil
}

// allowCIDRs holds extra CIDRs the operator opted into (intranet hosts).
var allowCIDRsOnce sync.Once
var allowCIDRs []*net.IPNet

func extraAllowedNets() []*net.IPNet {
	allowCIDRsOnce.Do(func() {
		for _, c := range strings.Split(envOr("SAMSH_SSRF_ALLOW_CIDRS", ""), ",") {
			c = strings.TrimSpace(c)
			if c == "" {
				continue
			}
			if _, n, err := net.ParseCIDR(c); err == nil {
				allowCIDRs = append(allowCIDRs, n)
			}
		}
	})
	return allowCIDRs
}

// checkURL enforces the SSRF policy on a resolved host.
func checkURL(u *url.URL, policy SSRFPolicy) error {
	host := u.Hostname()
	ips, err := net.LookupIP(host)
	if err != nil {
		return fmt.Errorf("dns lookup for %q failed (fail-closed): %w", host, err)
	}
	for _, ip := range ips {
		if err := checkIP(ip, policy); err != nil {
			return fmt.Errorf("blocked %q (%s): %w", host, ip, err)
		}
	}
	return nil
}

func checkIP(ip net.IP, policy SSRFPolicy) error {
	for _, n := range extraAllowedNets() {
		if n.Contains(ip) {
			return nil
		}
	}
	if ip.IsLoopback() {
		if policy == Strict {
			return errors.New("loopback target not allowed in strict mode")
		}
		return nil
	}
	if ip.IsUnspecified() {
		return errors.New("unspecified address")
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return errors.New("link-local address")
	}
	if ip.IsPrivate() {
		return errors.New("private address range")
	}
	if ip.IsMulticast() {
		return errors.New("multicast address")
	}
	// Cloud metadata endpoint (AWS/GCP/Azure IMDS).
	if ip.Equal(net.ParseIP("169.254.169.254")) {
		return errors.New("cloud metadata endpoint")
	}
	// CGNAT 100.64.0.0/10.
	if v4 := ip.To4(); v4 != nil && v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
		return errors.New("carrier-grade NAT range")
	}
	// Reserved / documentation ranges.
	if ip.IsGlobalUnicast() {
		return nil
	}
	return errors.New("non-global unicast address")
}

// Fetch downloads and distils a page, using the warm cache when possible.
func (f *Fetcher) Fetch(ctx context.Context, rawURL string) (*Document, error) {
	u, err := ValidateURL(rawURL)
	if err != nil {
		return nil, err
	}
	key := u.String()
	if doc, ok := pageCache.Get(key); ok {
		return doc, nil
	}
	if err := checkURL(u, f.Policy); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, key, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent",
		"Mozilla/5.0 (compatible; samsh/"+BuildVersion+"; +https://github.com/samaidev/samsh)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/json;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en,zh;q=0.8")

	resp, err := f.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchBytes))
	if err != nil {
		return nil, err
	}

	doc := &Document{
		URL:        key,
		RawBytes:   len(body),
		FetchedAt:  time.Now(),
		StatusCode: resp.StatusCode,
	}

	ctype := resp.Header.Get("Content-Type")
	if strings.Contains(ctype, "json") || strings.HasPrefix(strings.TrimSpace(string(body)), "{") {
		doc.Title = u.Host + u.Path
		doc.Markdown = "```json\n" + trimTo(string(body), 200000) + "\n```"
	} else {
		title, md := HTMLToMarkdown(string(body))
		doc.Title = title
		if doc.Title == "" {
			doc.Title = u.Host + u.Path
		}
		doc.Markdown = md
	}
	doc.Distilled = Distill(doc.Markdown, doc.Title, key)

	ttl := defaultTTL
	if v := envOr("SAMSH_FETCH_TTL", ""); v != "" {
		if secs, err := atoiSafe(v); err == nil && secs > 0 {
			ttl = time.Duration(secs) * time.Second
		}
	}
	pageCache.Put(key, doc, ttl)
	return doc, nil
}

func trimTo(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "\n... [truncated]"
}

// Section extracts a section of the distilled document by heading match.
func (d *Document) Section(name string) (string, error) {
	if name == "" {
		return d.Markdown, nil
	}
	lines := strings.Split(d.Markdown, "\n")
	lower := strings.ToLower(name)
	inSection := false
	var sb strings.Builder
	for _, l := range lines {
		if strings.HasPrefix(l, "#") {
			heading := strings.ToLower(strings.TrimSpace(strings.TrimLeft(l, "#")))
			if !inSection && strings.Contains(heading, lower) {
				inSection = true
				sb.WriteString(strings.TrimRight(l, " ") + "\n")
				continue
			}
			if inSection {
				break
			}
		}
		if inSection {
			sb.WriteString(l + "\n")
		}
	}
	if sb.Len() == 0 {
		return "", fmt.Errorf("section %q not found", name)
	}
	return sb.String(), nil
}

// Lines returns an inclusive 1-based line range of the markdown.
func (d *Document) Lines(from, to int) (string, error) {
	lines := strings.Split(d.Markdown, "\n")
	if from < 1 {
		from = 1
	}
	if to > len(lines) {
		to = len(lines)
	}
	if from > len(lines) || from > to {
		return "", fmt.Errorf("line range %d-%d out of bounds (document has %d lines)", from, to, len(lines))
	}
	return strings.Join(lines[from-1:to], "\n"), nil
}

// Find returns lines containing every whitespace-separated term.
func (d *Document) Find(query string) (string, error) {
	terms := strings.Fields(strings.ToLower(query))
	if len(terms) == 0 {
		return "", errors.New("empty query")
	}
	var sb strings.Builder
	hits := 0
	for i, l := range strings.Split(d.Markdown, "\n") {
		lower := strings.ToLower(l)
		all := true
		for _, t := range terms {
			if !strings.Contains(lower, t) {
				all = false
				break
			}
		}
		if all {
			fmt.Fprintf(&sb, "%d: %s\n", i+1, l)
			hits++
			if hits >= 60 {
				break
			}
		}
	}
	if sb.Len() == 0 {
		return "", fmt.Errorf("no match for %q", query)
	}
	return sb.String(), nil
}

// PageCacheForTest exposes the warm web page cache. Tests and embedders only.
func PageCacheForTest() *PageCache { return pageCache }

// Len reports how many pages are currently cached.
func (c *PageCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
