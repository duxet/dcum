package registry

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
)

func TestApplyTransform(t *testing.T) {
	testCases := []struct {
		name          string
		tag           string
		transformExpr string
		expected      string
	}{
		{
			name:          "Plex format",
			tag:           "1.43.2.10687-563d026ea",
			transformExpr: `^(\d+\.\d+\.\d+)\.\d+-[a-f0-9]+$$ => $$1`,
			expected:      "1.43.2",
		},
		{
			name:          "No match",
			tag:           "1.43.2",
			transformExpr: `^(\d+\.\d+\.\d+)\.\d+-[a-f0-9]+$$ => $$1`,
			expected:      "1.43.2",
		},
		{
			name:          "Empty transform expression",
			tag:           "1.43.2.10687-563d026ea",
			transformExpr: "",
			expected:      "1.43.2.10687-563d026ea",
		},
		{
			name:          "Invalid expression format",
			tag:           "1.43.2.10687-563d026ea",
			transformExpr: "invalid-expression",
			expected:      "1.43.2.10687-563d026ea",
		},
		{
			name:          "Alpine suffix strip",
			tag:           "3.15.0-alpine",
			transformExpr: `^(\d+\.\d+\.\d+)-alpine$$ => $$1`,
			expected:      "3.15.0",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			output := applyTransform(tc.tag, tc.transformExpr)
			if output != tc.expected {
				t.Errorf("Expected %q, got %q", tc.expected, output)
			}
		})
	}
}

// fakeRegistry serves tags without network access and counts the lookups.
type fakeRegistry struct {
	tags  []string
	calls atomic.Int32
}

func (f *fakeRegistry) listTags(name.Repository) ([]string, error) {
	f.calls.Add(1)
	return f.tags, nil
}

// newTestChecker returns a Checker that lists tags from reg and has no cache
// file, so it never reads or writes the user's cache.
func newTestChecker(ttl time.Duration, reg *fakeRegistry) *Checker {
	return &Checker{
		cache:    make(map[string]CachedCandidates),
		cacheTTL: ttl,
		listTags: reg.listTags,
	}
}

const (
	testImage   = "nginx"
	testVersion = "1.0.0"
	// testKey is the cache key GetUpdateCandidates uses for testImage at
	// testVersion without tag labels.
	testKey = testImage + "|" + testVersion + "|||"
)

var (
	// oldCandidates is what an earlier lookup found and cached.
	oldCandidates = UpdateCandidates{Patch: "1.0.1"}
	// registryTags is what the registry lists now, giving newCandidates.
	registryTags  = []string{"1.0.0", "1.0.1", "1.0.2", "1.1.0", "2.0.0"}
	newCandidates = UpdateCandidates{Patch: "1.0.2", Minor: "1.1.0", Major: "2.0.0"}
)

func TestGetUpdateCandidatesCacheExpiry(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name         string
		ttl          time.Duration
		cachedAt     time.Time
		forceRefresh bool
		wantFetch    bool
	}{
		{name: "fresh entry is served from cache", ttl: time.Hour, cachedAt: now.Add(-time.Minute)},
		{name: "expired entry is fetched again", ttl: time.Hour, cachedAt: now.Add(-2 * time.Hour), wantFetch: true},
		{name: "entry without timestamp is fetched again", ttl: time.Hour, cachedAt: time.Time{}, wantFetch: true},
		{name: "entry from the future is fetched again", ttl: time.Hour, cachedAt: now.Add(24 * time.Hour), wantFetch: true},
		{name: "zero TTL always fetches", ttl: 0, cachedAt: now, wantFetch: true},
		{name: "force refresh ignores a fresh entry", ttl: time.Hour, cachedAt: now.Add(-time.Minute), forceRefresh: true, wantFetch: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := &fakeRegistry{tags: registryTags}
			c := newTestChecker(tt.ttl, reg)
			c.cache[testKey] = CachedCandidates{Candidates: oldCandidates, Timestamp: tt.cachedAt}

			before := time.Now()
			got, err := c.GetUpdateCandidates(testImage, testVersion, "", "", "", tt.forceRefresh)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			want, wantCalls := oldCandidates, int32(0)
			if tt.wantFetch {
				want, wantCalls = newCandidates, 1
			}
			if got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
			if calls := reg.calls.Load(); calls != wantCalls {
				t.Errorf("registry queried %d times, want %d", calls, wantCalls)
			}

			if tt.wantFetch {
				entry := c.cache[testKey]
				if entry.Candidates != newCandidates || entry.Timestamp.Before(before) {
					t.Errorf("cache entry not refreshed: %+v", entry)
				}
			}
		})
	}
}

// On startup, an expired entry from an earlier run's cache file is fetched
// again and saved, while a fresh one is still served from the file.
func TestGetUpdateCandidatesRefreshesExpiredEntryFromCacheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry_cache.json")
	const freshKey = "redis|7.0.0|||"
	freshCandidates := UpdateCandidates{Patch: "7.0.1"}
	earlierRun := &Checker{cachePath: path, cache: map[string]CachedCandidates{
		testKey:  {Candidates: oldCandidates, Timestamp: time.Now().Add(-48 * time.Hour)},
		freshKey: {Candidates: freshCandidates, Timestamp: time.Now().Add(-time.Minute)},
	}}
	earlierRun.saveCache()

	reg := &fakeRegistry{tags: registryTags}
	start := func() *Checker {
		c := newTestChecker(6*time.Hour, reg)
		c.cachePath = path
		c.loadCache()
		return c
	}
	lookup := func(c *Checker, image, version string, want UpdateCandidates, wantCalls int32) {
		t.Helper()
		got, err := c.GetUpdateCandidates(image, version, "", "", "", false)
		if err != nil {
			t.Fatalf("%s:%s: unexpected error: %v", image, version, err)
		}
		if got != want {
			t.Errorf("%s:%s: got %+v, want %+v", image, version, got, want)
		}
		if calls := reg.calls.Load(); calls != wantCalls {
			t.Errorf("%s:%s: registry queried %d times in total, want %d", image, version, calls, wantCalls)
		}
	}

	c := start()
	lookup(c, "redis", "7.0.0", freshCandidates, 0)
	lookup(c, testImage, testVersion, newCandidates, 1)
	lookup(c, testImage, testVersion, newCandidates, 1) // served from the refreshed entry

	lookup(start(), testImage, testVersion, newCandidates, 1) // the refreshed entry was saved
}

// Concurrent lookups of an expired entry query the registry only once.
func TestGetUpdateCandidatesConcurrentRefresh(t *testing.T) {
	c := newTestChecker(time.Hour, &fakeRegistry{})
	c.cache[testKey] = CachedCandidates{Candidates: oldCandidates, Timestamp: time.Now().Add(-2 * time.Hour)}

	release := make(chan struct{})
	var calls atomic.Int32
	c.listTags = func(name.Repository) ([]string, error) {
		calls.Add(1)
		<-release // keep the lookup in flight so the other calls overlap it
		return registryTags, nil
	}

	const n = 10
	var wg sync.WaitGroup
	results := make([]UpdateCandidates, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = c.GetUpdateCandidates(testImage, testVersion, "", "", "", false)
		}()
	}
	close(release)
	wg.Wait()

	for i := range n {
		if errs[i] != nil || results[i] != newCandidates {
			t.Errorf("call %d: got %+v, %v; want %+v", i, results[i], errs[i], newCandidates)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("registry queried %d times, want 1", got)
	}
}
