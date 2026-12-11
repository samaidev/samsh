package samshcore

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// TestPageCacheConcurrentAccess hammers the cache from many goroutines. The
// sandbox has no C compiler so -race is unavailable; this at least exercises
// the locking for deadlocks and for size-accounting drift, which a data race on
// c.size would eventually expose as a negative or over-budget total.
func TestPageCacheConcurrentAccess(t *testing.T) {
	const budget = 2 << 20
	c := newPageCache(budget)
	swapPageCache(t, c)

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 400; i++ {
				u := fmt.Sprintf("https://c.example/%d/%d", g, i%50)
				c.Put(u, testDoc(u, 1), 5*time.Millisecond)
				c.Get(u)
				if i%100 == 0 {
					c.SweepExpired()
					c.Bytes()
					c.Len()
				}
			}
		}(g)
	}
	wg.Wait()

	if got := c.Bytes(); got < 0 || got > budget {
		t.Errorf("size accounting drifted: %d bytes (budget %d)", got, budget)
	}

	// Cross-check the tracked size against a fresh sum of the live entries.
	c.mu.Lock()
	var sum int64
	for _, e := range c.entries {
		sum += e.size
	}
	tracked := c.size
	n := len(c.entries)
	c.mu.Unlock()

	if sum != tracked {
		t.Errorf("tracked size %d != actual sum %d over %d entries", tracked, sum, n)
	}
	t.Logf("after concurrent churn: %d entries, %d bytes, accounting consistent", n, tracked)
}
