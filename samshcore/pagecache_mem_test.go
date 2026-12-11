package samshcore

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// swapPageCache isolates a test from the process-wide cache.
func swapPageCache(t *testing.T, c *PageCache) {
	t.Helper()
	old := pageCache
	pageCache = c
	t.Cleanup(func() { pageCache = old })
}

func testDoc(url string, kb int) *Document {
	body := strings.Repeat("x", kb*1024)
	return &Document{URL: url, Markdown: body, Distilled: body}
}

// TestPageCacheStaysBounded is the regression guard for the unbounded growth a
// resident MCP server used to exhibit: every distinct URL fetched stayed
// reachable for the whole TTL, so the heap grew with total traffic rather than
// with the working set.
func TestPageCacheStaysBounded(t *testing.T) {
	const budget = 1 << 20 // 1MB
	c := newPageCache(budget)
	swapPageCache(t, c)

	// ~2KB per page, 20k pages => ~80MB if nothing were evicted.
	for i := 0; i < 20000; i++ {
		u := fmt.Sprintf("https://example.com/p/%d", i)
		c.Put(u, testDoc(u, 1), time.Hour)
	}

	if got := c.Bytes(); got > budget {
		t.Errorf("retained bytes = %d, must not exceed budget %d", got, budget)
	}
	if n := c.Len(); n == 0 || n >= 20000 {
		t.Errorf("entries = %d, want a bounded non-empty working set", n)
	}
	t.Logf("20000 pages inserted: retained %d entries / %d bytes (budget %d)",
		c.Len(), c.Bytes(), budget)
}

// TestPageCacheEvictsLeastRecentlyUsed checks that eviction keeps the pages a
// caller is actually revisiting, not merely the ones inserted last.
func TestPageCacheEvictsLeastRecentlyUsed(t *testing.T) {
	c := newPageCache(3 * 2048) // room for ~3 small pages
	swapPageCache(t, c)

	keep := "https://keep.example/"
	c.Put(keep, testDoc(keep, 1), time.Hour)

	for i := 0; i < 50; i++ {
		// Touch the keeper between insertions so it stays recently used.
		if _, ok := c.Get(keep); !ok {
			t.Fatalf("keeper evicted at iteration %d despite being reused", i)
		}
		u := fmt.Sprintf("https://churn.example/%d", i)
		c.Put(u, testDoc(u, 1), time.Hour)
	}

	if _, ok := c.Get(keep); !ok {
		t.Error("the repeatedly-read page must survive churn")
	}
}

// TestPageCacheSweepsExpiredWithoutGet proves expiry frees memory even for keys
// nobody ever looks up again -- the case that leaked before.
func TestPageCacheSweepsExpiredWithoutGet(t *testing.T) {
	c := newPageCache(64 << 20)
	swapPageCache(t, c)

	for i := 0; i < 500; i++ {
		u := fmt.Sprintf("https://shortlived.example/%d", i)
		c.Put(u, testDoc(u, 1), time.Millisecond)
	}
	if c.Len() != 500 {
		t.Fatalf("setup: want 500 entries, got %d", c.Len())
	}
	time.Sleep(10 * time.Millisecond)

	// No Get on any of them: an explicit sweep must still reclaim everything.
	if n := c.SweepExpired(); n != 500 {
		t.Errorf("SweepExpired removed %d, want 500", n)
	}
	if c.Len() != 0 || c.Bytes() != 0 {
		t.Errorf("after sweep: %d entries / %d bytes, want 0/0", c.Len(), c.Bytes())
	}
}

// TestPageCachePutTriggersSweep verifies the opportunistic sweep so a busy
// resident process does not depend on anyone calling SweepExpired.
func TestPageCachePutTriggersSweep(t *testing.T) {
	c := newPageCache(64 << 20)
	swapPageCache(t, c)

	for i := 0; i < 100; i++ {
		u := fmt.Sprintf("https://old.example/%d", i)
		c.Put(u, testDoc(u, 1), time.Millisecond)
	}
	time.Sleep(10 * time.Millisecond)

	// Backdate the sweep clock so the next Put is allowed to sweep.
	c.mu.Lock()
	c.lastSweep = time.Now().Add(-2 * pageSweepInterval)
	c.mu.Unlock()

	c.Put("https://new.example/", testDoc("https://new.example/", 1), time.Hour)

	if n := c.Len(); n != 1 {
		t.Errorf("after a sweeping Put: %d entries, want only the fresh one", n)
	}
}

// TestPageCacheOversizedPageNotCached ensures one huge page cannot flush the
// entire working set and then be dropped itself.
func TestPageCacheOversizedPageNotCached(t *testing.T) {
	c := newPageCache(1 << 20)
	swapPageCache(t, c)

	small := "https://small.example/"
	c.Put(small, testDoc(small, 1), time.Hour)

	huge := "https://huge.example/"
	c.Put(huge, testDoc(huge, 4096), time.Hour) // 8MB > 1MB budget

	if _, ok := c.Get(huge); ok {
		t.Error("a page larger than the budget must not be cached")
	}
	if _, ok := c.Get(small); !ok {
		t.Error("an oversized insert must not evict the existing working set")
	}
}

// TestClearCachesKeepsBudget guards against a reset silently disabling the cap.
func TestClearCachesKeepsBudget(t *testing.T) {
	swapPageCache(t, newPageCache(maxPageCacheBytes))
	ClearCaches()

	pageCache.mu.Lock()
	budget := pageCache.maxSize
	pageCache.mu.Unlock()

	if budget != maxPageCacheBytes {
		t.Errorf("after ClearCaches maxSize = %d, want %d", budget, maxPageCacheBytes)
	}
}
