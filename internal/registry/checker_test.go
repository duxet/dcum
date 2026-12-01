package registry

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
)

// fakeTags makes c list the given tags instead of asking a registry, and
// returns the number of times it listed them.
func fakeTags(c *Checker, tags ...string) *int {
	lookups := 0
	c.listTags = func(name.Repository) ([]string, error) {
		lookups++
		return tags, nil
	}
	return &lookups
}

// ageCache makes every cache entry of c older by d.
func ageCache(c *Checker, d time.Duration) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	for key, entry := range c.cache {
		entry.Timestamp = entry.Timestamp.Add(-d)
		c.cache[key] = entry
	}
}

func TestGetUpdateCandidatesCachesForTTL(t *testing.T) {
	c := newChecker("", time.Hour)
	lookups := fakeTags(c, "1.25.0", "1.25.5", "1.27.4")
	want := UpdateCandidates{Patch: "1.25.5", Minor: "1.27.4"}

	steps := []struct {
		name        string
		age         time.Duration // added to the cache's age before the call
		force       bool
		wantLookups int
	}{
		{"first call", 0, false, 1},
		{"fresh cache", 59 * time.Minute, false, 1},
		{"expired cache", 2 * time.Minute, false, 2},
		{"forced refresh", 0, true, 3},
	}
	for _, step := range steps {
		ageCache(c, step.age)
		got, err := c.GetUpdateCandidates("nginx", "1.25.0", "", "", "", step.force)
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got != want || *lookups != step.wantLookups {
			t.Errorf("%s: got %+v after %d lookups, want %+v after %d", step.name, got, *lookups, want, step.wantLookups)
		}
	}
}

func TestGetUpdateCandidatesWithZeroTTL(t *testing.T) {
	c := newChecker("", 0)
	lookups := fakeTags(c, "1.0.0", "1.0.1")
	for range 2 {
		if _, err := c.GetUpdateCandidates("nginx", "1.0.0", "", "", "", false); err != nil {
			t.Fatal(err)
		}
	}
	if *lookups != 2 {
		t.Errorf("got %d lookups, want 2: a zero TTL disables the cache", *lookups)
	}
}

func TestCacheFileKeepsOnlyFreshEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry_cache.json")
	lookup := func(checker *Checker, image string) {
		t.Helper()
		if _, err := checker.GetUpdateCandidates(image, "1.0.0", "", "", "", false); err != nil {
			t.Fatal(err)
		}
	}
	c := newChecker(path, time.Hour)
	fakeTags(c, "1.0.0", "1.0.1")
	lookup(c, "old")
	ageCache(c, 2*time.Hour)
	lookup(c, "new") // saving the cache drops the expired entry

	reloaded := newChecker(path, time.Hour)
	lookups := fakeTags(reloaded)
	if len(reloaded.cache) != 1 {
		t.Fatalf("cache file has %d entries, want only the fresh one", len(reloaded.cache))
	}
	lookup(reloaded, "new")
	if *lookups != 0 {
		t.Error("a fresh entry from the cache file was looked up again")
	}
}

func TestBrokenCacheFileIsIgnored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry_cache.json")
	for _, content := range []string{"null", "not json"} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		c := newChecker(path, time.Hour)
		fakeTags(c, "1.0.0", "1.0.1")
		if _, err := c.GetUpdateCandidates("nginx", "1.0.0", "", "", "", false); err != nil {
			t.Errorf("cache file %q: %v", content, err)
		}
	}
}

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
