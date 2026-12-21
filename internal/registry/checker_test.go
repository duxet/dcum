package registry

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
			name:          "Invalid pattern",
			tag:           "1.43.2",
			transformExpr: "^(1 => $1",
			expected:      "1.43.2",
		},
		{
			name:          "Two arrows",
			tag:           "1.43.2",
			transformExpr: "^1 => 2 => 3",
			expected:      "1.43.2",
		},
		{
			name:          "No spaces around the arrow",
			tag:           "release-1.43.2",
			transformExpr: `^release-(.+)$=>$1`,
			expected:      "1.43.2",
		},
		{
			name:          "Reordered groups",
			tag:           "2-alpine-1.43",
			transformExpr: `^(\d+)-alpine-(\d+\.\d+)$ => $2.$1`,
			expected:      "1.43.2",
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
			output := ApplyTransform(tc.tag, tc.transformExpr)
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

func TestPrecision(t *testing.T) {
	for tag, want := range map[string]int{
		"16":           1,
		"16.4":         2,
		"v2.10.4":      3,
		"7.0-alpine":   2,
		"4.0.0-ls123":  3,
		"v3.0.0-rc1":   3,
		"7.2.4-alpine": 3,
		"1.2.3.4":      4,
		"latest":       0,
	} {
		if got := precision(tag); got != want {
			t.Errorf("precision(%q) = %d, want %d", tag, got, want)
		}
	}
}

func TestGetUpdateCandidatesKeepsPrecision(t *testing.T) {
	postgres := []string{"16", "16.4", "16.5", "16.5.1", "17", "17.2", "18-alpine"}
	nginx := []string{"1.21", "1.21.0", "1.21.6", "1.27", "1.27.3"}
	for _, tc := range []struct {
		current, include string
		tags             []string
		want             UpdateCandidates
	}{
		{"16", "", postgres, UpdateCandidates{Major: "17"}},
		{"16.4", "", postgres, UpdateCandidates{Minor: "16.5", Major: "17.2"}},
		{"1.21", "", nginx, UpdateCandidates{Minor: "1.27"}},
		{"1.21.0", "", nginx, UpdateCandidates{Patch: "1.21.6", Minor: "1.27.3"}},
		// Without a tag as precise as the current one for a newer release,
		// the more precise tag is suggested, so the update isn't missed.
		{"1.2", "", []string{"1.2", "1.2.5", "1.3.0", "1.4.2", "2.0.0"}, UpdateCandidates{Minor: "1.4.2", Major: "2.0.0"}},
		{"16", "", []string{"16", "16.1", "16.2", "17.0", "17.1"}, UpdateCandidates{Major: "17.1"}},
		{"16", "", []string{"16", "17", "17.2", "18.0", "18.1"}, UpdateCandidates{Major: "18.1"}},
		{"v2.10", "", []string{"v2.10", "v2.10.7", "v2.11.0", "v2.12", "v3.1.2"}, UpdateCandidates{Minor: "v2.12", Major: "v3.1.2"}},
		// A less precise tag would follow releases the current one doesn't.
		{"16.4", "", []string{"16.4", "17"}, UpdateCandidates{}},
		// An include regex decides which tags count.
		{"16", `^\d+\.\d+$`, postgres, UpdateCandidates{Minor: "16.5", Major: "17.2"}},
	} {
		c := newChecker("", time.Hour)
		fakeTags(c, tc.tags...)
		got, err := c.GetUpdateCandidates("library/image", tc.current, tc.include, "", "", false)
		if err != nil {
			t.Fatalf("%s: %v", tc.current, err)
		}
		if got != tc.want {
			t.Errorf("%s (include %q): got %+v, want %+v", tc.current, tc.include, got, tc.want)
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

func TestGetUpdateCandidatesNotVersion(t *testing.T) {
	c := newChecker("", time.Hour)
	lookups := fakeTags(c, "1.0.0", "edge")
	for _, current := range []string{"latest", "edge", "sha256:0123"} {
		if got, err := c.GetUpdateCandidates("alpine", current, "", "", "", false); !errors.Is(err, ErrNotVersion) {
			t.Errorf("%s: got %+v and error %v, want ErrNotVersion", current, got, err)
		}
	}
	if *lookups != 0 {
		t.Errorf("listed tags %d times, want none", *lookups)
	}
	// A transform can turn a tag into a version.
	if _, err := c.GetUpdateCandidates("alpine", "edge", "", "", "^edge$ => 0.0.0", false); err != nil {
		t.Errorf("with a transform: got error %v, want none", err)
	}
}

func TestGetUpdateCandidatesPicksTheNewest(t *testing.T) {
	const strip = `^(\d+\.\d+\.\d+)-r\d+$ => $1`
	for _, tc := range []struct {
		name                                 string
		current, include, exclude, transform string
		tags                                 []string
		want                                 UpdateCandidates
	}{
		{
			name:    "versions compare as numbers, in any order",
			current: "1.0.9",
			tags:    []string{"1.0.10", "10.0.0", "1.0.2", "1.10.0", "9.0.0", "1.9.0"},
			want:    UpdateCandidates{Patch: "1.0.10", Minor: "1.10.0", Major: "10.0.0"},
		},
		{
			name:    "no older versions",
			current: "2.1.1",
			tags:    []string{"2.1.1", "2.1.0", "2.0.9", "1.9.9"},
		},
		{
			name:    "no tags",
			current: "1.0.0",
		},
		{
			name:    "tags that aren't versions are ignored",
			current: "1.0.0",
			tags:    []string{"latest", "edge", "3f2a1b0", "20240101", "sha256-0123.sig", "1.0.1"},
			want:    UpdateCandidates{Patch: "1.0.1"},
		},
		{
			name:    "no pre-releases for a release",
			current: "1.0.0",
			tags:    []string{"1.0.1", "1.1.0-beta1", "2.0.0-rc1"},
			want:    UpdateCandidates{Patch: "1.0.1"},
		},
		{
			name:    "a pre-release updates to its release",
			current: "v3.0.0-rc1",
			tags:    []string{"v3.0.0-beta1", "v3.0.0-rc1", "v3.0.0-rc2", "v3.0.0"},
			want:    UpdateCandidates{Patch: "v3.0.0"},
		},
		{
			name:    "dates",
			current: "2024.01.5",
			tags:    []string{"2024.01.6", "2024.02.0", "2025.01.0", "2023.12.9"},
			want:    UpdateCandidates{Patch: "2024.01.6", Minor: "2024.02.0", Major: "2025.01.0"},
		},
		{
			name:    "excluded tags",
			current: "1.0.0", exclude: `^2\.|^1\.0\.2$`,
			tags: []string{"1.0.1", "1.0.2", "2.0.0", "3.0.0"},
			want: UpdateCandidates{Patch: "1.0.1", Major: "3.0.0"},
		},
		{
			name:    "exclude wins over include",
			current: "1.0.0", include: `^\d+\.\d+\.\d+$`, exclude: `^1\.1\.`,
			tags: []string{"1.0.1", "1.1.0", "1.2.0-alpine"},
			want: UpdateCandidates{Patch: "1.0.1"},
		},
		{
			// The compose file needs the tag, not the version it stands for.
			name:    "transformed tags are suggested as they are",
			current: "4.0.0-r7", transform: strip,
			tags: []string{"4.0.0-r7", "4.0.0-r8", "4.0.1-r1", "4.1.0-r2", "5.0.0-r3"},
			want: UpdateCandidates{Patch: "4.0.1-r1", Minor: "4.1.0-r2", Major: "5.0.0-r3"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newChecker("", time.Hour)
			fakeTags(c, tc.tags...)
			got, err := c.GetUpdateCandidates("team/app", tc.current, tc.include, tc.exclude, tc.transform, false)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestGetUpdateCandidatesErrors(t *testing.T) {
	for _, tc := range []struct {
		name, image, include, exclude string
		listErr                       error
		wantErr                       string
	}{
		{"invalid image name", "Team/App", "", "", nil, "parsing repo name"},
		{"invalid include label", "team/app", "[", "", nil, "invalid include regex ["},
		{"invalid exclude label", "team/app", "", "(", nil, "invalid exclude regex ("},
		{"registry error", "team/app", "", "", errors.New("registry is down"), "listing tags: registry is down"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newChecker("", time.Hour)
			c.listTags = func(context.Context, name.Repository) ([]string, error) {
				return []string{"1.0.0", "1.0.1"}, tc.listErr
			}
			got, err := c.GetUpdateCandidates(tc.image, "1.0.0", tc.include, tc.exclude, "", false)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("got %+v and error %v, want an error with %q", got, err, tc.wantErr)
			}
			if errors.Is(err, ErrNotVersion) {
				t.Errorf("error %v says that the tag isn't a version", err)
			}
		})
	}
}

func TestFailedLookupsAreNotCached(t *testing.T) {
	c := newChecker("", time.Hour)
	c.listTags = func(context.Context, name.Repository) ([]string, error) {
		return nil, errors.New("registry is down")
	}
	if _, err := c.GetUpdateCandidates("nginx", "1.0.0", "", "", "", false); err == nil {
		t.Fatal("the lookup succeeded, want the registry's error")
	}

	// The next check asks the registry again.
	fakeTags(c, "1.0.0", "1.0.1")
	got, err := c.GetUpdateCandidates("nginx", "1.0.0", "", "", "", false)
	if want := (UpdateCandidates{Patch: "1.0.1"}); err != nil || got != want {
		t.Errorf("after a failed lookup: got %+v and error %v, want %+v", got, err, want)
	}
}

func TestCacheKeepsLabelsApart(t *testing.T) {
	c := newChecker("", time.Hour)
	lookups := fakeTags(c, "1.0.0", "1.0.1", "1.1.0", "2.0.0")
	for _, tc := range []struct {
		image, current, include, exclude, transform string
		want                                        UpdateCandidates
	}{
		{"app", "1.0.0", "", "", "", UpdateCandidates{Patch: "1.0.1", Minor: "1.1.0", Major: "2.0.0"}},
		{"app", "1.0.1", "", "", "", UpdateCandidates{Minor: "1.1.0", Major: "2.0.0"}},
		{"app", "1.0.0", `^1\.`, "", "", UpdateCandidates{Patch: "1.0.1", Minor: "1.1.0"}},
		{"app", "1.0.0", "", `^1\.`, "", UpdateCandidates{Major: "2.0.0"}},
		{"app", "1.0.0", "", "", `^2\.0\.0$ => 1.0.2`, UpdateCandidates{Patch: "2.0.0", Minor: "1.1.0"}},
	} {
		got, err := c.GetUpdateCandidates(tc.image, tc.current, tc.include, tc.exclude, tc.transform, false)
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("%+v: got %+v", tc, got)
		}
	}
	if *lookups != 5 {
		t.Errorf("listed tags %d times, want 5: one for each image, version and labels", *lookups)
	}
}

func TestSameLookupsAtOnceShareOneRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newChecker("", 0) // so that only sharing can save requests
		gate := make(chan struct{})
		var requests atomic.Int32
		c.listTags = func(context.Context, name.Repository) ([]string, error) {
			requests.Add(1)
			<-gate
			return []string{"1.0.0", "1.0.1"}, nil
		}

		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				got, err := c.GetUpdateCandidates("nginx", "1.0.0", "", "", "", false)
				if err != nil || got.Patch != "1.0.1" {
					t.Errorf("got %+v and error %v, want patch update 1.0.1", got, err)
				}
			})
		}
		synctest.Wait() // until all of them wait for the registry
		close(gate)
		wg.Wait()
		if got := requests.Load(); got != 1 {
			t.Errorf("sent %d requests, want 1", got)
		}
	})
}

func TestNewCheckerCachesInTheUserCacheDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("LocalAppData", filepath.Join(home, "cache"))

	c := NewChecker(time.Hour)
	fakeTags(c, "1.0.0", "1.0.1")
	want, err := c.GetUpdateCandidates("nginx", "1.0.0", "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "dcum", "registry_cache.json")); err != nil {
		t.Errorf("no cache file: %v", err)
	}

	// The next start of dcum uses it.
	next := NewChecker(time.Hour)
	lookups := fakeTags(next)
	got, err := next.GetUpdateCandidates("nginx", "1.0.0", "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if got != want || *lookups != 0 {
		t.Errorf("got %+v after %d lookups, want %+v from the cache", got, *lookups, want)
	}
}
