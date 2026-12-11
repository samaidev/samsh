package samshcore

import (
	"fmt"
	"testing"
	"time"
)

// TestPageCacheLRUIsClockIndependent reproduces the Windows CI failure: with a
// ~15.6ms clock granularity a whole burst of Get/Put calls can share one
// timestamp, so ordering recency by time.Now() made eviction pick an arbitrary
// victim -- including the page that had just been read. Recency is now a
// monotonic counter, so this must hold regardless of how coarse the clock is.
//
// The test does not sleep between operations, which is exactly the condition
// that broke the wall-clock version.
func TestPageCacheLRUIsClockIndependent(t *testing.T) {
	c := newPageCache(3 * 2048)
	swapPageCache(t, c)

	keep := "https://keep.example/"
	c.Put(keep, testDoc(keep, 1), time.Hour)

	for i := 0; i < 200; i++ {
		if _, ok := c.Get(keep); !ok {
			t.Fatalf("keeper evicted at iteration %d despite being read every round", i)
		}
		u := fmt.Sprintf("https://churn.example/%d", i)
		c.Put(u, testDoc(u, 1), time.Hour)
	}

	if _, ok := c.Get(keep); !ok {
		t.Fatal("the page read on every iteration must survive")
	}
}

// TestPageCacheEvictsInInsertOrderWhenUntouched pins the tie-breaking rule: with
// no reads at all, the oldest insertion goes first.
func TestPageCacheEvictsInInsertOrderWhenUntouched(t *testing.T) {
	c := newPageCache(2 * 2048) // room for two 1KB-ish pages
	swapPageCache(t, c)

	first := "https://first.example/"
	second := "https://second.example/"
	third := "https://third.example/"

	c.Put(first, testDoc(first, 1), time.Hour)
	c.Put(second, testDoc(second, 1), time.Hour)
	c.Put(third, testDoc(third, 1), time.Hour)

	if _, ok := c.Get(first); ok {
		t.Error("the oldest untouched entry should have been evicted")
	}
	if _, ok := c.Get(third); !ok {
		t.Error("the newest entry must be retained")
	}
}
