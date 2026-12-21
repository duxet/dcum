package breaking

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/duxet/dcum/internal/registry"
)

// Limits on how much of the release notes is sent to the model. Releases
// past maxNotesLength are listed by name and link, so that the model can
// read them itself if it needs to.
const (
	maxReleaseLength = 20_000
	maxNotesLength   = 300_000
	maxReleasePages  = 3 // of 100 releases each
)

// githubAPI is the GitHub API that releases are fetched from. Tests replace
// it, and imageLabels.
var (
	githubAPI   = "https://api.github.com"
	imageLabels = registry.Labels
	httpClient  = &http.Client{Timeout: 30 * time.Second}
)

// Release is a GitHub release.
type Release struct {
	Tag  string
	Name string
	URL  string
	Body string
}

// Notes are the release notes found for an update.
type Notes struct {
	// Changelog is the link to the changelog that the service's labels
	// give, if any.
	Changelog string
	// Source is the project's repository, from Changelog if that's on
	// GitHub, or else from the source label of the image, if it has one.
	Source string
	// Releases are the GitHub releases after the current version, up to and
	// including the new one, oldest first.
	Releases []Release
	// Omitted are releases left out because the notes got too long. Their
	// bodies are empty.
	Omitted []Release
	// Problem says why release notes couldn't be fetched from Source, if they
	// couldn't.
	Problem string
}

// FindNotes looks up the release notes between the versions of req: in the
// GitHub releases of the repository that the service's changelog link or the
// source label of the image names. When there are none, Notes has only the
// Changelog and the Source, if any, so that the model can look for them.
func FindNotes(ctx context.Context, req Request) Notes {
	notes := Notes{Changelog: req.Changelog}
	owner, repo, ok := githubRepo(req.Changelog)
	if ok {
		notes.Source = "https://github.com/" + owner + "/" + repo
	} else {
		// A changelog elsewhere, like a page of the project's website,
		// doesn't say where the releases are, but the image may.
		if labels, err := imageLabels(req.Image, req.To); err == nil {
			notes.Source = strings.TrimSpace(labels[registry.SourceLabel])
		}
		if owner, repo, ok = githubRepo(notes.Source); !ok {
			return notes
		}
	}
	releases, err := fetchReleases(ctx, owner, repo)
	if err != nil {
		notes.Problem = err.Error()
		return notes
	}
	transform := req.Labels["wud.tag.transform"]
	between := releasesBetween(releases, registry.ApplyTransform(req.From, transform), registry.ApplyTransform(req.To, transform))
	length := 0
	for _, r := range between {
		if len(r.Body) > maxReleaseLength {
			r.Body = r.Body[:maxReleaseLength] + "\n\n[The rest of these notes was left out. Read them at the link above.]"
		}
		if length+len(r.Body) > maxNotesLength {
			r.Body = ""
			notes.Omitted = append(notes.Omitted, r)
			continue
		}
		length += len(r.Body)
		notes.Releases = append(notes.Releases, r)
	}
	return notes
}

var githubURL = regexp.MustCompile(`github\.com[/:]([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)`)

// githubRepo returns the owner and name of the GitHub repository a URL is
// in, like traefik and traefik for https://github.com/traefik/traefik.git.
func githubRepo(url string) (owner, repo string, ok bool) {
	m := githubURL.FindStringSubmatch(url)
	if m == nil {
		return "", "", false
	}
	return m[1], strings.TrimSuffix(m[2], ".git"), true
}

type githubRelease struct {
	TagName    string `json:"tag_name"`
	Name       string `json:"name"`
	HTMLURL    string `json:"html_url"`
	Body       string `json:"body"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
}

// fetchReleases returns the newest releases of a GitHub repository. With
// GITHUB_TOKEN set, it uses the token, which GitHub allows more requests.
func fetchReleases(ctx context.Context, owner, repo string) ([]githubRelease, error) {
	var all []githubRelease
	for page := 1; page <= maxReleasePages; page++ {
		url := fmt.Sprintf("%s/repos/%s/%s/releases?per_page=100&page=%d", githubAPI, owner, repo, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "dcum")
		if token := os.Getenv("GITHUB_TOKEN"); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("fetching the releases of %s/%s: %w", owner, repo, err)
		}
		var releases []githubRelease
		if resp.StatusCode == http.StatusOK {
			err = json.NewDecoder(resp.Body).Decode(&releases)
		} else {
			err = fmt.Errorf("fetching the releases of %s/%s: GitHub answered %s", owner, repo, resp.Status)
			if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
				err = fmt.Errorf("%w; set GITHUB_TOKEN to allow more requests", err)
			}
		}
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		all = append(all, releases...)
		if len(releases) < 100 {
			break
		}
	}
	return all, nil
}

// version is the numbers of a version in a tag, like 2, 10 and 4 in
// v2.10.4, and what's before and after them.
type version struct {
	prefix  string
	numbers []int
	suffix  string
}

var versionTag = regexp.MustCompile(`^(\D*)(\d+(?:\.\d+)*)(.*)$`)

func parseVersion(tag string) (version, bool) {
	m := versionTag.FindStringSubmatch(tag)
	if m == nil {
		return version{}, false
	}
	v := version{prefix: strings.ToLower(m[1]), suffix: m[3]}
	for _, s := range strings.Split(m[2], ".") {
		n, err := strconv.Atoi(s)
		if err != nil {
			return version{}, false
		}
		v.numbers = append(v.numbers, n)
	}
	return v, true
}

// compareNumbers compares the first n numbers of a and b, padding the
// shorter with zeros.
func compareNumbers(a, b []int, n int) int {
	for i := range n {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if c := cmp.Compare(x, y); c != 0 {
			return c
		}
	}
	return 0
}

// releasesBetween returns the releases after version from, up to and
// including version to, oldest first. The versions are compared as precisely
// as each tag is: from 16 to 17, which follow the newest 16.x and 17.x
// releases, are the 17.x releases. Drafts, pre-releases, and releases whose
// tags have more than a version and an optional v, or the prefix of from,
// like chart-1.2.0 in a repository that has other releases, are left out.
func releasesBetween(releases []githubRelease, from, to string) []Release {
	fromV, ok := parseVersion(from)
	if !ok {
		return nil
	}
	toV, ok := parseVersion(to)
	if !ok {
		return nil
	}
	type found struct {
		version
		Release
	}
	var between []found
	seen := map[string]bool{}
	for _, r := range releases {
		if r.Draft || r.Prerelease || seen[r.TagName] {
			continue
		}
		v, ok := parseVersion(r.TagName)
		if !ok || v.suffix != "" || (v.prefix != "" && v.prefix != "v" && v.prefix != fromV.prefix) {
			continue
		}
		if compareNumbers(v.numbers, fromV.numbers, len(fromV.numbers)) <= 0 || compareNumbers(v.numbers, toV.numbers, len(toV.numbers)) > 0 {
			continue
		}
		seen[r.TagName] = true
		between = append(between, found{v, Release{Tag: r.TagName, Name: r.Name, URL: r.HTMLURL, Body: strings.TrimSpace(r.Body)}})
	}
	slices.SortStableFunc(between, func(a, b found) int {
		return compareNumbers(a.numbers, b.numbers, max(len(a.numbers), len(b.numbers)))
	})
	out := make([]Release, len(between))
	for i, f := range between {
		out[i] = f.Release
	}
	return out
}
