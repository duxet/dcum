package breaking

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/duxet/dcum/internal/registry"
)

func TestGithubRepo(t *testing.T) {
	for url, want := range map[string]string{
		"https://github.com/traefik/traefik":          "traefik/traefik",
		"https://github.com/traefik/traefik.git":      "traefik/traefik",
		"https://github.com/grafana/grafana/releases": "grafana/grafana",
		"git@github.com:linuxserver/docker-plex.git":  "linuxserver/docker-plex",
		"https://www.postgresql.org/docs/release/":    "",
		"": "",
		"https://github.com/home-assistant/core/tree/dev": "home-assistant/core",
	} {
		owner, repo, ok := githubRepo(url)
		got := ""
		if ok {
			got = owner + "/" + repo
		}
		if got != want {
			t.Errorf("githubRepo(%q) = %q, want %q", url, got, want)
		}
	}
}

func TestReleasesBetween(t *testing.T) {
	releases := []githubRelease{
		{TagName: "v3.1.0"},
		{TagName: "v3.0.1"},
		{TagName: "v3.0.0"},
		{TagName: "v3.0.0-rc1", Prerelease: true},
		{TagName: "v3.0.0-beta1"}, // not marked as a pre-release
		{TagName: "v2.11.2"},
		{TagName: "v2.10.7"}, // a patch released after the minor above
		{TagName: "v2.11.0"},
		{TagName: "v2.10.5"},
		{TagName: "v2.10.4"},
		{TagName: "v4.0.0", Draft: true},
		{TagName: "chart-2.11.1"},
		{TagName: "v2.11.0"}, // listed twice
	}
	tags := func(rs []Release) []string {
		var out []string
		for _, r := range rs {
			out = append(out, r.Tag)
		}
		return out
	}

	for _, tc := range []struct {
		from, to string
		want     []string
	}{
		{"v2.10.4", "v2.10.7", []string{"v2.10.5", "v2.10.7"}},
		{"v2.10.4", "v3.0.1", []string{"v2.10.5", "v2.10.7", "v2.11.0", "v2.11.2", "v3.0.0", "v3.0.1"}},
		// Tags without the v of the releases.
		{"2.11.2", "3.0.0", []string{"v3.0.0"}},
		// 2.10 follows every 2.10.x release, and 3.0 every 3.0.x release.
		{"2.10", "3.0", []string{"v2.11.0", "v2.11.2", "v3.0.0", "v3.0.1"}},
		// 2 follows every 2.x release.
		{"2", "3", []string{"v3.0.0", "v3.0.1", "v3.1.0"}},
		// An image variant doesn't matter.
		{"2.11.2-alpine", "3.0.0-alpine", []string{"v3.0.0"}},
		{"latest", "3.0.0", nil},
	} {
		got := tags(releasesBetween(releases, tc.from, tc.to))
		if !slices.Equal(got, tc.want) {
			t.Errorf("releasesBetween(%s, %s) = %q, want %q", tc.from, tc.to, got, tc.want)
		}
	}
}

// fakeGitHub serves releases like the GitHub API does, 100 a page.
func fakeGitHub(t *testing.T, repo string, releases []githubRelease) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/"+repo+"/releases" {
			http.NotFound(w, r)
			return
		}
		page := 1
		if p := r.URL.Query().Get("page"); p != "" {
			page = int(p[0] - '0')
		}
		start := min((page-1)*100, len(releases))
		end := min(start+100, len(releases))
		_ = json.NewEncoder(w).Encode(releases[start:end])
	}))
	t.Cleanup(srv.Close)
	old := githubAPI
	githubAPI = srv.URL
	t.Cleanup(func() { githubAPI = old })
}

func fakeLabels(t *testing.T, labels map[string]string, err error) *[]string {
	t.Helper()
	var looked []string
	old := imageLabels
	imageLabels = func(image, tag string) (map[string]string, error) {
		looked = append(looked, image+":"+tag)
		return labels, err
	}
	t.Cleanup(func() { imageLabels = old })
	return &looked
}

func TestFindNotesFromSourceLabel(t *testing.T) {
	fakeGitHub(t, "traefik/traefik", []githubRelease{
		{TagName: "v3.0.0", HTMLURL: "https://github.com/traefik/traefik/releases/tag/v3.0.0", Body: "Removed the v2 syntax."},
		{TagName: "v2.11.0", HTMLURL: "https://github.com/traefik/traefik/releases/tag/v2.11.0", Body: "Deprecated the v2 syntax."},
	})
	looked := fakeLabels(t, map[string]string{registry.SourceLabel: "https://github.com/traefik/traefik"}, nil)

	notes := FindNotes(context.Background(), Request{Image: "traefik", From: "v2.10.4", To: "v3.0.0"})
	if notes.Source != "https://github.com/traefik/traefik" {
		t.Errorf("expected the source label, got %q", notes.Source)
	}
	if !slices.Equal(*looked, []string{"traefik:v3.0.0"}) {
		t.Errorf("expected the labels of the new version to be looked up, got %q", *looked)
	}
	if len(notes.Releases) != 2 || notes.Releases[0].Tag != "v2.11.0" || notes.Releases[1].Body != "Removed the v2 syntax." {
		t.Errorf("expected both releases, oldest first, got %+v", notes.Releases)
	}
}

func TestFindNotesFromChangelogOnGitHub(t *testing.T) {
	fakeGitHub(t, "immich-app/immich", []githubRelease{{TagName: "v1.120.0", Body: "Renamed a variable."}})
	looked := fakeLabels(t, map[string]string{registry.SourceLabel: "https://github.com/other/packaging"}, nil)

	link := "https://github.com/immich-app/immich/releases/tag/v1.120.0"
	notes := FindNotes(context.Background(), Request{Image: "immich", From: "v1.110.0", To: "v1.120.0", Changelog: link})
	if notes.Changelog != link || notes.Source != "https://github.com/immich-app/immich" || len(notes.Releases) != 1 {
		t.Errorf("expected the releases of the changelog's repository, got %+v", notes)
	}
	if len(*looked) != 0 {
		t.Errorf("expected the link to be used without looking up the image, got %q", *looked)
	}
}

func TestFindNotesFromChangelogElsewhere(t *testing.T) {
	// A page elsewhere doesn't hide the releases that the image leads to.
	fakeGitHub(t, "traefik/traefik", []githubRelease{{TagName: "v3.0.0", Body: "Removed the v2 syntax."}})
	fakeLabels(t, map[string]string{registry.SourceLabel: "https://github.com/traefik/traefik"}, nil)
	link := "https://doc.traefik.io/traefik/migrate/v3/"
	notes := FindNotes(context.Background(), Request{Image: "traefik", From: "v2.11.0", To: "v3.0.0", Changelog: link})
	if notes.Changelog != link || notes.Source != "https://github.com/traefik/traefik" || len(notes.Releases) != 1 {
		t.Errorf("expected the link and the releases, got %+v", notes)
	}

	fakeLabels(t, nil, errors.New("no such image"))
	link = "https://www.postgresql.org/docs/release/"
	notes = FindNotes(context.Background(), Request{Image: "postgres", From: "16.4", To: "17.2", Changelog: link})
	if notes.Changelog != link || notes.Source != "" || len(notes.Releases) != 0 || notes.Problem != "" {
		t.Errorf("expected only the link, got %+v", notes)
	}
}

func TestFindNotesLimitsLength(t *testing.T) {
	var releases []githubRelease
	for i := 250; i > 0; i-- {
		tag := "v1." + itoa(i) + ".0"
		releases = append(releases, githubRelease{TagName: tag, HTMLURL: "https://example.com/" + tag, Body: strings.Repeat("x", 30_000)})
	}
	fakeGitHub(t, "o/r", releases)
	fakeLabels(t, nil, nil)

	notes := FindNotes(context.Background(), Request{Image: "o/r", From: "v1.0.0", To: "v1.250.0", Changelog: "https://github.com/o/r"})
	if len(notes.Releases)+len(notes.Omitted) != 250 {
		t.Fatalf("expected all 250 releases from 3 pages, got %d and %d omitted", len(notes.Releases), len(notes.Omitted))
	}
	length := 0
	for _, r := range notes.Releases {
		length += len(r.Body)
	}
	if length > maxNotesLength || len(notes.Releases[0].Body) > maxReleaseLength+200 {
		t.Errorf("expected the notes to be cut to %d, got %d", maxNotesLength, length)
	}
	if notes.Releases[0].Tag != "v1.1.0" || notes.Omitted[len(notes.Omitted)-1].Tag != "v1.250.0" || notes.Omitted[0].Body != "" {
		t.Errorf("expected the oldest releases in full and the newest omitted, got %s first and %s last omitted", notes.Releases[0].Tag, notes.Omitted[len(notes.Omitted)-1].Tag)
	}
}

func TestFindNotesWhenGitHubFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "rate limited", http.StatusForbidden)
	}))
	defer srv.Close()
	old := githubAPI
	githubAPI = srv.URL
	defer func() { githubAPI = old }()
	fakeLabels(t, map[string]string{registry.SourceLabel: "https://github.com/o/r"}, nil)

	notes := FindNotes(context.Background(), Request{Image: "o/r", From: "1.0.0", To: "2.0.0"})
	if notes.Source != "https://github.com/o/r" || !strings.Contains(notes.Problem, "GITHUB_TOKEN") {
		t.Errorf("expected the source and a problem that suggests GITHUB_TOKEN, got %+v", notes)
	}
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}
