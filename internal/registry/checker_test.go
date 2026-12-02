package registry

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
)

// fakeTags makes c list the given tags instead of asking a registry, and
// returns the number of times it listed them.
func fakeTags(c *Checker, tags ...string) *int {
	lookups := 0
	c.listTags = func(context.Context, name.Repository) ([]string, error) {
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

func TestSameVariant(t *testing.T) {
	for _, tc := range []struct {
		current, candidate string
		want               bool
	}{
		{"7.0.0-alpine", "7.0.15-alpine", true},
		{"7.0.0-alpine", "7.0.15", false},
		{"7.0.0", "7.0.15-alpine", false},
		{"7.2.4-alpine3.19", "7.2.5-alpine3.20", true},
		{"7.2.4-alpine3.19", "7.2.5-alpine", false},
		{"20.11.1-bookworm-slim", "20.12.0-bookworm-slim", true},
		{"v2.10.4", "v2.10.7", true},
		{"v2.10.4", "2.10.7", false},
		{"16.4", "17", true},
		{"4.0.0-ls123", "4.0.1-ls124", true},
		{"v3.0.0-rc1", "v3.0.0-rc2", true},
		{"v3.0.0-rc1", "v3.0.0", true},
		{"2.0.0-beta.2", "2.0.0", true},
		{"v3.0.0", "v3.1.0-rc1", false},
	} {
		if got := sameVariant(tc.current, tc.candidate); got != tc.want {
			t.Errorf("sameVariant(%q, %q) = %v, want %v", tc.current, tc.candidate, got, tc.want)
		}
	}
}

func TestGetUpdateCandidatesKeepsVariant(t *testing.T) {
	tags := []string{"7.0.0-alpine", "7.0.15-alpine", "7.0.15", "7.4.1-alpine", "7.4.1", "7.4.1-alpine3.20", "8.0.0-alpine", "8.0.0", "8.2.0-rc1-alpine"}
	for _, tc := range []struct {
		name, current, include string
		want                   UpdateCandidates
	}{
		{"alpine stays alpine", "7.0.0-alpine", "", UpdateCandidates{Patch: "7.0.15-alpine", Minor: "7.4.1-alpine", Major: "8.0.0-alpine"}},
		{"no suffix stays without", "7.0.0", "", UpdateCandidates{Patch: "7.0.15", Minor: "7.4.1", Major: "8.0.0"}},
		{"include label decides", "7.0.0-alpine", `-alpine3\.\d+$`, UpdateCandidates{Minor: "7.4.1-alpine3.20"}},
	} {
		c := newChecker("", time.Hour)
		fakeTags(c, tags...)
		got, err := c.GetUpdateCandidates("redis", tc.current, tc.include, "", "", false)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// permutations returns tags in every possible order.
func permutations(tags []string) [][]string {
	if len(tags) <= 1 {
		return [][]string{tags}
	}
	var orders [][]string
	for i, tag := range tags {
		for _, rest := range permutations(slices.Concat(tags[:i], tags[i+1:])) {
			orders = append(orders, append([]string{tag}, rest...))
		}
	}
	return orders
}

// Tags of the same version, such as 8.12 and 8.12.0, must give the same
// suggestion in whatever order the registry lists them: the tag written most
// like the current one.
func TestGetUpdateCandidatesPrefersTagsLikeCurrent(t *testing.T) {
	redis := []string{"7.4", "7.4.0", "8.12", "8.12.0"}
	redisAlpine := []string{"7.4-alpine", "7.4.0-alpine", "8.12-alpine", "8.12.0-alpine"}
	for _, tc := range []struct {
		name, current, include, transform string
		tags                              []string
		want                              UpdateCandidates
	}{
		{"pinned stays pinned", "7.0.0", "", "", redis, UpdateCandidates{Minor: "7.4.0", Major: "8.12.0"}},
		{"floating stays floating", "7.2", "", "", redis, UpdateCandidates{Minor: "7.4", Major: "8.12"}},
		{"pinned alpine", "7.0.0-alpine", "", "", redisAlpine, UpdateCandidates{Minor: "7.4.0-alpine", Major: "8.12.0-alpine"}},
		{"floating alpine", "7.2-alpine", "", "", redisAlpine, UpdateCandidates{Minor: "7.4-alpine", Major: "8.12-alpine"}},
		{"major only", "7", "", "", []string{"8", "8.0", "8.0.0"}, UpdateCandidates{Major: "8"}},
		{"major and minor", "7.0", "", "", []string{"8", "8.0", "8.0.0"}, UpdateCandidates{Major: "8.0"}},
		{"otherwise the longer tag", "7", "", "", []string{"8.12", "8.12.0"}, UpdateCandidates{Major: "8.12.0"}},
		{"keeps the v prefix", "v1.0.0", `^v?\d+\.\d+\.\d+$`, "", []string{"1.2.3", "v1.2.3"}, UpdateCandidates{Minor: "v1.2.3"}},
		{"keeps no prefix", "1.0.0", `^v?\d+\.\d+\.\d+$`, "", []string{"1.2.3", "v1.2.3"}, UpdateCandidates{Minor: "1.2.3"}},
		{"builds of one version", "4.0.0-ls120", "", `^(\d+\.\d+\.\d+)-ls\d+$ => $1`, []string{"4.0.1-ls99", "4.0.1-ls100", "4.0.1-ls101"}, UpdateCandidates{Patch: "4.0.1-ls101"}},
	} {
		for _, tags := range permutations(tc.tags) {
			// A new checker for every order, so that nothing is cached.
			c := newChecker("", time.Hour)
			fakeTags(c, tags...)
			got, err := c.GetUpdateCandidates("redis", tc.current, tc.include, "", tc.transform, false)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if got != tc.want {
				t.Errorf("%s: tags listed as %v: got %+v, want %+v", tc.name, tags, got, tc.want)
				break
			}
		}
	}
}

// fakeRegistry serves the tags of team/app and returns that image's name.
// With a user, it requires those basic auth credentials. With hang, it
// doesn't answer the tag list.
func fakeRegistry(t *testing.T, user, password string, hang bool) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); user != "" && (!ok || u != user || p != password) {
			w.Header().Set("WWW-Authenticate", `Basic realm="dcum test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/":
		case "/v2/team/app/tags/list":
			if hang {
				select {
				case <-r.Context().Done():
				case <-time.After(10 * time.Second):
				}
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "team/app", "tags": []string{"1.0.0", "1.0.1", "1.1.0"}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://") + "/team/app"
}

// dockerConfig makes credential lookups read a Docker config file with the
// given content.
func dockerConfig(t *testing.T, content string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", dir)
}

func TestListTagsUsesDockerCredentials(t *testing.T) {
	image := fakeRegistry(t, "me", "secret", false)
	registry, _, _ := strings.Cut(image, "/")
	auth := base64.StdEncoding.EncodeToString([]byte("me:secret"))
	dockerConfig(t, fmt.Sprintf(`{"auths": {%q: {"auth": %q}}}`, registry, auth))

	got, err := newChecker("", time.Hour).GetUpdateCandidates(image, "1.0.0", "", "", "", false)
	if err != nil {
		t.Fatalf("lookup with credentials: %v", err)
	}
	if want := (UpdateCandidates{Patch: "1.0.1", Minor: "1.1.0"}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}

	dockerConfig(t, `{}`)
	if _, err := newChecker("", time.Hour).GetUpdateCandidates(image, "1.0.0", "", "", "", false); err == nil {
		t.Error("lookup without credentials succeeded, want the registry to refuse it")
	}
}

func TestListTagsWithBrokenCredentialHelper(t *testing.T) {
	image := fakeRegistry(t, "", "", false)
	dockerConfig(t, `{"credsStore": "dcum-test-missing-helper"}`)

	if _, err := newChecker("", time.Hour).GetUpdateCandidates(image, "1.0.0", "", "", "", false); err != nil {
		t.Errorf("a public image failed because the credential helper is missing: %v", err)
	}
}

func TestListTagsTimesOut(t *testing.T) {
	image := fakeRegistry(t, "", "", true)
	dockerConfig(t, `{}`)
	c := newChecker("", time.Hour)
	c.timeout = 100 * time.Millisecond

	done := make(chan error, 1)
	go func() {
		_, err := c.GetUpdateCandidates(image, "1.0.0", "", "", "", false)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("lookup of a hung registry succeeded, want a timeout error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("lookup of a hung registry didn't time out")
	}
}
