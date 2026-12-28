package registry

import (
	"cmp"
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
	"testing"
	"time"

	"github.com/Masterminds/semver/v3"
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

func TestCompareVersions(t *testing.T) {
	// Each list goes from the oldest version to the newest.
	for _, versions := range [][]string{
		{"1.2.3-ls9", "1.2.3-ls99", "1.2.3-ls100", "1.2.4-ls1"},
		{"16.4.0-debian-12-r9", "16.4.0-debian-12-r14", "16.4.0-debian-13-r0"},
		{"1.30.8-r2-ls389", "1.30.8-r10-ls5"},
		{"7.2.4-alpine", "7.2.4-alpine3.9", "7.2.4-alpine3.19", "7.2.4-alpine4"},
		{"2.0.0-alpha.1", "2.0.0-beta.2", "2.0.0-beta.11", "2.0.0-rc.1", "2.0.0"},
		{"1.0.0-build99999999999999999999", "1.0.0-build100000000000000000000"},
	} {
		for i, a := range versions {
			for j, b := range versions {
				got := compareVersions(semver.MustParse(a), semver.MustParse(b))
				if want := cmp.Compare(i, j); got != want {
					t.Errorf("compareVersions(%s, %s) = %d, want %d", a, b, got, want)
				}
			}
		}
	}
}

func TestGetUpdateCandidatesComparesBuildNumbers(t *testing.T) {
	for _, tc := range []struct {
		current string
		tags    []string
		want    UpdateCandidates
	}{
		// An older build is never an update.
		{"v1.33.2-ls135", []string{"v1.33.2-ls99", "v1.33.2-ls134", "v1.33.2-ls135"}, UpdateCandidates{}},
		{"1.2.3-ls99", []string{"1.2.3-ls98", "1.2.3-ls99", "1.2.3-ls100", "1.2.3-ls101"}, UpdateCandidates{Patch: "1.2.3-ls101"}},
		{"1.2.3-ls99", []string{"1.3.0-ls9", "1.3.0-ls10", "1.3.0-ls11"}, UpdateCandidates{Minor: "1.3.0-ls11"}},
		{"16.4.0-debian-12-r14", []string{"16.4.0-debian-12-r9", "16.4.0-debian-12-r14"}, UpdateCandidates{}},
	} {
		c := newChecker("", time.Hour)
		fakeTags(c, tc.tags...)
		got, err := c.GetUpdateCandidates("team/app", tc.current, "", "", "", false)
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("%s with tags %v: got %+v, want %+v", tc.current, tc.tags, got, tc.want)
		}
	}
}

func TestGetUpdateCandidatesIgnoresOtherNumbering(t *testing.T) {
	alpine := []string{"3", "3.20", "3.21", "20240329", "20250108"}
	for _, tc := range []struct {
		name, current, include string
		tags                   []string
		want                   UpdateCandidates
	}{
		{"dates next to versions", "3", "", alpine, UpdateCandidates{}},
		{"dates don't hide a new major version", "3", "", append([]string{"4"}, alpine...), UpdateCandidates{Major: "4"}},
		{"dates follow dates", "20240329", "", alpine, UpdateCandidates{Major: "20250108"}},
		{"commit hash of digits", "2.1.0", "", []string{"2.1.0", "4815162.0.0"}, UpdateCandidates{}},
		{"calendar versions", "0.118.5", "", []string{"0.118.5", "2024.12.1"}, UpdateCandidates{Major: "2024.12.1"}},
		{"calendar versions don't hide a new major version", "10.11.11", "", []string{"10.11.11", "11.0.0", "11.1.0", "2021.11.2", "2021.12.16"}, UpdateCandidates{Major: "11.1.0"}},
		{"build numbers that got longer", "99998", "", []string{"99998", "100001"}, UpdateCandidates{Major: "100001"}},
		{"include label decides", "3", `^\d{8}$`, alpine, UpdateCandidates{Major: "20250108"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newChecker("", time.Hour)
			fakeTags(c, tc.tags...)
			got, err := c.GetUpdateCandidates("alpine", tc.current, tc.include, "", "", false)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestRenumbered(t *testing.T) {
	for _, tc := range []struct {
		current, newer, transform string
		want                      bool
	}{
		{"10.11.11", "2021.12.16", "", true},
		{"v3", "v20250108", "", true},
		{"10.11.11", "11.0.0", "", false},
		{"2024.12.1", "2025.1.0", "", false},
		{"1.2.3", "", "", false},
		{"latest", "2021.12.16", "", false},
		{"build-1.2", "build-2024.1", `^build-(.+)$ => $1`, true},
	} {
		if got := Renumbered(tc.current, tc.newer, tc.transform); got != tc.want {
			t.Errorf("Renumbered(%q, %q, %q) = %v, want %v", tc.current, tc.newer, tc.transform, got, tc.want)
		}
	}
}

// An image can have so many tags that listing them takes longer than the
// registry may take to answer once.
func TestListTagsAllowsManyPages(t *testing.T) {
	const pages, timeout = 5, 400 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			return
		}
		page := 1
		if last := r.URL.Query().Get("last"); last != "" {
			_, _ = fmt.Sscan(last, &page)
			page++
		}
		time.Sleep(timeout / 4)
		if page < pages {
			w.Header().Set("Link", fmt.Sprintf(`<%s?last=%d>; rel="next"`, r.URL.Path, page))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "team/app", "tags": []string{fmt.Sprintf("1.0.%d", page)}})
	}))
	defer srv.Close()
	dockerConfig(t, `{}`)
	c := newChecker("", time.Hour)
	c.timeout = timeout

	got, err := c.GetUpdateCandidates(strings.TrimPrefix(srv.URL, "http://")+"/team/app", "1.0.1", "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if want := (UpdateCandidates{Patch: "1.0.5"}); got != want {
		t.Errorf("got %+v, want %+v from the last page", got, want)
	}
}
