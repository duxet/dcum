package breaking

import (
	"encoding/json"
	"os"
	"sync"
	"time"
)

// cacheTTL is how long reports are kept. The release notes of two versions
// rarely change, but they can be published after the release, so reports
// don't last forever.
const cacheTTL = 30 * 24 * time.Hour

type cacheEntry struct {
	Report    Report
	Timestamp time.Time
}

// cache keeps reports in memory and in a file, if it has a path.
type cache struct {
	mu      sync.Mutex
	path    string
	entries map[string]cacheEntry
}

func newCache(path string) *cache {
	c := &cache{path: path, entries: map[string]cacheEntry{}}
	if path == "" {
		return c
	}
	if data, err := os.ReadFile(path); err == nil {
		var loaded map[string]cacheEntry
		if json.Unmarshal(data, &loaded) == nil && loaded != nil {
			c.entries = loaded
		}
	}
	return c
}

func fresh(e cacheEntry) bool {
	age := time.Since(e.Timestamp)
	return age >= 0 && age < cacheTTL
}

func (c *cache) get(key string) (Report, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || !fresh(e) {
		return Report{}, false
	}
	return e.Report, true
}

func (c *cache) put(key string, r Report) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = cacheEntry{Report: r, Timestamp: time.Now()}
	if c.path == "" {
		return
	}
	for k, e := range c.entries {
		if !fresh(e) {
			delete(c.entries, k)
		}
	}
	if data, err := json.MarshalIndent(c.entries, "", "  "); err == nil {
		_ = os.WriteFile(c.path, data, 0o644)
	}
}
