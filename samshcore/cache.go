package samshcore

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// FSCache is a byte-bounded, time-invalidated cache for file contents and
// directory walk results. Entries survive across MCP calls inside one process,
// so a repeated search of a large repo costs milliseconds instead of seconds.
type FSCache struct {
	mu      sync.Mutex
	maxSize int64
	size    int64
	entries map[string]*cacheEntry
	hits    int64
	misses  int64
}

type cacheEntry struct {
	val     any
	size    int64
	expires time.Time
}

// NewFSCache builds a cache capped at maxSize bytes (0 = unbounded entry count).
func NewFSCache(maxSize int64) *FSCache {
	return &FSCache{maxSize: maxSize, entries: make(map[string]*cacheEntry)}
}

func (c *FSCache) get(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		c.misses++
		return nil, false
	}
	if time.Now().After(e.expires) {
		delete(c.entries, key)
		c.size -= e.size
		c.misses++
		return nil, false
	}
	c.hits++
	return e.val, true
}

func (c *FSCache) put(key string, val any, size int64, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.entries[key]; ok {
		c.size -= old.size
		delete(c.entries, key)
	}
	if c.maxSize > 0 && size > c.maxSize {
		return
	}
	for c.maxSize > 0 && c.size+size > c.maxSize && len(c.entries) > 0 {
		var oldestKey string
		var oldest time.Time
		first := true
		for k, e := range c.entries {
			if first || e.expires.Before(oldest) {
				oldestKey, oldest, first = k, e.expires, false
			}
		}
		c.size -= c.entries[oldestKey].size
		delete(c.entries, oldestKey)
	}
	c.entries[key] = &cacheEntry{val: val, size: size, expires: time.Now().Add(ttl)}
	c.size += size
}

// Stats reports entry count, byte usage and hit/miss counters.
func (c *FSCache) Stats() (entries int, bytes int64, hits, misses int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries), c.size, c.hits, c.misses
}

const fsCacheTTL = 10 * time.Second

// cacheStore is the process-wide cache shared by all built-ins.
var cacheStore = NewFSCache(64 << 20)

// CachedTree returns the file list under dir, memoised for fsCacheTTL seconds.
// Paths are returned relative to the runner cwd, slash separated and sorted.
func (r *Runner) CachedTree(dir string) ([]string, error) {
	abs, err := r.fence(dir)
	if err != nil {
		return nil, err
	}
	key := "tree:" + abs + "|" + r.Cwd()
	if v, ok := cacheStore.get(key); ok {
		return v.([]string), nil
	}
	var files []string
	err = filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != abs && shouldSkipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, e := filepath.Rel(r.Cwd(), p)
		if e != nil {
			rel = p
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	cacheStore.put(key, files, int64(len(strings.Join(files, "\n"))), fsCacheTTL)
	return files, nil
}

// CachedFile returns file contents memoised by (path, size, mtime), so an
// unchanged file is never read twice from disk.
func (r *Runner) CachedFile(name string) ([]byte, error) {
	abs, err := r.fence(name)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%s: is a directory", name)
	}
	key := fmt.Sprintf("file:%s|%d|%d", abs, info.Size(), info.ModTime().UnixNano())
	if v, ok := cacheStore.get(key); ok {
		return v.([]byte), nil
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	cacheStore.put(key, data, int64(len(data)), fsCacheTTL)
	return data, nil
}

// skipDirs are never walked: VCS metadata, dependency blobs, build output.
var skipDirNames = map[string]bool{
	".git": true, ".hg": true, ".svn": true, "node_modules": true,
	"target": true, "dist": true, "build": true, "vendor": true,
	".venv": true, "__pycache__": true, ".idea": true, ".next": true,
}

func shouldSkipDir(name string) bool { return skipDirNames[name] }

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// sha16 is a short stable fingerprint used for cache keys.
func sha16(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])[:16]
}

// CacheStoreForTest exposes the filesystem cache for embedders and tests that
// need to inspect or reset it. Not part of the stable API.
func CacheStoreForTest() *FSCache { return cacheStore }

// SetCacheStoreForTest replaces the filesystem cache. Tests only.
func SetCacheStoreForTest(c *FSCache) { cacheStore = c }
