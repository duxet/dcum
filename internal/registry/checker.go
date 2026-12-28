package registry

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"golang.org/x/sync/singleflight"
)

// lookupTimeout limits how long a registry may take to answer, so one that
// stops responding can't stall a check.
const lookupTimeout = 30 * time.Second

// maxListTimeouts limits how long listing all tags of an image may take, in
// lookup timeouts. Registries send the tags in pages, and an image can have
// over a hundred of them, so the whole list can take much longer than one.
const maxListTimeouts = 10

// cacheVersion is part of every cache key. Change it when the way candidates
// are chosen changes, so that results cached by older versions aren't used.
const cacheVersion = "5"

// Checker checks for updates in container registries.
type Checker struct {
	cacheMu   sync.Mutex
	cache     map[string]CachedCandidates
	cachePath string
	cacheTTL  time.Duration
	sf        singleflight.Group
	timeout   time.Duration
	listTags  func(context.Context, name.Repository) ([]string, error)
}

// dockerKeychain finds registry credentials like docker pull does, in the
// Docker config file and its credential helpers. If they can't be read, for
// example because a configured helper isn't installed, lookups go ahead
// anonymously, which works for public images.
type dockerKeychain struct{}

func (dockerKeychain) Resolve(target authn.Resource) (authn.Authenticator, error) {
	auth, err := authn.DefaultKeychain.Resolve(target)
	if err != nil {
		return authn.Anonymous, nil
	}
	return auth, nil
}

// listTags lists the tags of an image. Each page of them may take as long as
// timeout.
func listTags(ctx context.Context, repo name.Repository, timeout time.Duration) ([]string, error) {
	puller, err := remote.NewPuller(remote.WithAuthFromKeychain(dockerKeychain{}))
	if err != nil {
		return nil, err
	}
	// The first page comes with the lister, so Next returns it right away.
	firstCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	lister, err := puller.Lister(firstCtx, repo)
	if err != nil {
		return nil, err
	}
	var tags []string
	for lister.HasNext() {
		pageCtx, cancel := context.WithTimeout(ctx, timeout)
		page, err := lister.Next(pageCtx)
		cancel()
		if err != nil {
			return nil, err
		}
		tags = append(tags, page.Tags...)
	}
	return tags, nil
}

type CachedCandidates struct {
	Candidates UpdateCandidates
	Timestamp  time.Time
}

// NewChecker returns a checker that saves the update candidates it finds in
// the user's cache directory and reuses them for cacheTTL.
func NewChecker(cacheTTL time.Duration) *Checker {
	cachePath := ""
	if cacheDir, err := os.UserCacheDir(); err == nil {
		dcumCacheDir := filepath.Join(cacheDir, "dcum")
		if err := os.MkdirAll(dcumCacheDir, 0755); err == nil {
			cachePath = filepath.Join(dcumCacheDir, "registry_cache.json")
		}
	}
	return newChecker(cachePath, cacheTTL)
}

// newChecker returns a checker that caches candidates in cachePath, or only
// in memory if cachePath is empty.
func newChecker(cachePath string, cacheTTL time.Duration) *Checker {
	c := &Checker{
		cache:     make(map[string]CachedCandidates),
		cachePath: cachePath,
		cacheTTL:  cacheTTL,
		timeout:   lookupTimeout,
	}
	c.listTags = func(ctx context.Context, repo name.Repository) ([]string, error) {
		return listTags(ctx, repo, c.timeout)
	}
	c.loadCache()
	return c
}

// fresh reports whether a cache entry was stored less than cacheTTL ago.
func (c *Checker) fresh(entry CachedCandidates) bool {
	age := time.Since(entry.Timestamp)
	return age >= 0 && age < c.cacheTTL
}

func (c *Checker) loadCache() {
	if c.cachePath == "" {
		return
	}
	data, err := os.ReadFile(c.cachePath)
	if err != nil {
		return // Ignore error, start fresh
	}
	var loaded map[string]CachedCandidates
	if err := json.Unmarshal(data, &loaded); err == nil && loaded != nil {
		c.cache = loaded
	}
}

func (c *Checker) saveCache() {
	if c.cachePath == "" {
		return
	}
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	// Drop expired entries so that the file doesn't keep growing.
	for key, entry := range c.cache {
		if !c.fresh(entry) {
			delete(c.cache, key)
		}
	}
	data, err := json.MarshalIndent(c.cache, "", "  ")
	if err == nil {
		_ = os.WriteFile(c.cachePath, data, 0644)
	}
}

// UpdateCandidates holds potential version upgrades.
type UpdateCandidates struct {
	Patch string
	Minor string
	Major string
}

// ApplyTransform turns tag into the version it stands for with transformExpr,
// the value of a wud.tag.transform label, like "^(\d+)-ls\d+$ => $1". It
// returns tag itself if transformExpr is empty, invalid or doesn't match.
func ApplyTransform(tag string, transformExpr string) string {
	if transformExpr == "" {
		return tag
	}

	parts := strings.Split(transformExpr, "=>")
	if len(parts) != 2 {
		return tag
	}

	pattern := strings.TrimSpace(parts[0])
	replacement := strings.TrimSpace(parts[1])

	// Replace $$ with $
	replacement = strings.ReplaceAll(replacement, "$$", "$")

	re, err := regexp.Compile(pattern)
	if err != nil {
		return tag
	}

	if re.MatchString(tag) {
		return re.ReplaceAllString(tag, replacement)
	}
	return tag
}

var (
	versionTag = regexp.MustCompile(`^(\D*)(\d+(?:\.\d+)*)(.*)$`)
	digitRun   = regexp.MustCompile(`\d+`)
	// preRelease matches a masked tag suffix like -rc#, -beta.# or -alpha.
	preRelease = regexp.MustCompile(`(?i)^[-.]?(alpha|beta|rc|pre|preview)[-.]?#?$`)
)

// variant returns what a tag has around its version numbers, with digits
// masked: "v2.10.4" has prefix "v", and "7.2.4-alpine3.19" has suffix
// "-alpine#.#".
func variant(tag string) (prefix, suffix string) {
	m := versionTag.FindStringSubmatch(tag)
	if m == nil {
		return tag, ""
	}
	return m[1], digitRun.ReplaceAllString(m[3], "#")
}

// precision returns how many numbers the version in a tag has: 1 for "16",
// 2 for "1.21-alpine" and 3 for "v2.10.4".
func precision(tag string) int {
	m := versionTag.FindStringSubmatch(tag)
	if m == nil {
		return 0
	}
	return strings.Count(m[2], ".") + 1
}

// versionMapping is a tag and the version it stands for.
type versionMapping struct {
	Original  string
	Parsed    *semver.Version
	Precision int // how many version numbers the tag has
}

// sameNumbers reports whether a and b have the same first n version numbers.
func sameNumbers(a, b *semver.Version, n int) bool {
	return (n < 1 || a.Major() == b.Major()) &&
		(n < 2 || a.Minor() == b.Minor()) &&
		(n < 3 || a.Patch() == b.Patch())
}

// keepPrecision returns the tag to suggest for best, the newest version at
// one update level, so that an update doesn't change how precise a tag is:
// when the current tag has precision numbers, like 16, it's the tag with as
// many numbers that follows best, like 17 for 17.2. If the registry has no
// such tag, it's best itself, so that the update isn't missed. versions are
// sorted from oldest to newest.
func keepPrecision(versions []versionMapping, best versionMapping, precision int) versionMapping {
	if best.Precision <= precision {
		return best
	}
	for i := len(versions) - 1; i >= 0; i-- {
		v := versions[i]
		if v.Precision == precision && sameNumbers(v.Parsed, best.Parsed, precision) {
			return v
		}
	}
	return best
}

// sameVariant reports whether candidate is the same kind of tag as current,
// so that an update doesn't switch the image variant: 7.0.0-alpine only
// updates to other -alpine tags. A pre-release such as -rc1 may also update to
// the release.
func sameVariant(current, candidate string) bool {
	currentPrefix, currentSuffix := variant(current)
	candidatePrefix, candidateSuffix := variant(candidate)
	if currentPrefix != candidatePrefix {
		return false
	}
	return candidateSuffix == currentSuffix || (candidateSuffix == "" && preRelease.MatchString(currentSuffix))
}

// runs matches the numbers in a tag suffix, and what is between them.
var runs = regexp.MustCompile(`\d+|\D+`)

// compareVersions orders versions like semver does, except that it compares
// the numbers in a suffix as numbers: semver compares ls99 and ls100 as text,
// which puts ls99 last, although it's the older build.
func compareVersions(a, b *semver.Version) int {
	if a.Prerelease() == "" || b.Prerelease() == "" || !sameNumbers(a, b, 3) {
		return a.Compare(b)
	}
	aRuns, bRuns := runs.FindAllString(a.Prerelease(), -1), runs.FindAllString(b.Prerelease(), -1)
	return slices.CompareFunc(aRuns, bRuns, func(x, y string) int {
		if isDigit(x[0]) && isDigit(y[0]) {
			// Compared by length first, as they can be too long for an integer.
			x, y = strings.TrimLeft(x, "0"), strings.TrimLeft(y, "0")
			return cmp.Or(cmp.Compare(len(x), len(y)), strings.Compare(x, y))
		}
		return strings.Compare(x, y)
	})
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// sameNumbering reports whether candidate can be a version that follows
// current, rather than a date, a build number or a commit hash that happens
// to be all digits: alpine has tags like 20250108 next to 3 and 3.21. Such a
// tag starts with a number of at least 6 digits, where current's is much
// shorter. A number that just got one digit longer still counts.
func sameNumbering(current, candidate *semver.Version) bool {
	digits := func(v *semver.Version) int { return len(strconv.FormatUint(v.Major(), 10)) }
	return digits(candidate) < 6 || digits(candidate) <= digits(current)+1
}

// Renumbered reports whether an update from the tag current to the tag newer
// changes how the versions are numbered, usually to calendar versions, like
// from 0.118.5 to 2020.12.0. The higher number doesn't tell that it's newer:
// jellyfin has the tag 2021.12.16 of an old build next to 10.11.11.
func Renumbered(current, newer, transformExpr string) bool {
	from, err := semver.NewVersion(ApplyTransform(current, transformExpr))
	if err != nil {
		return false
	}
	to, err := semver.NewVersion(ApplyTransform(newer, transformExpr))
	return err == nil && renumbered(from, to)
}

func renumbered(from, to *semver.Version) bool {
	return from.Major() < 1000 && to.Major() >= 1000
}

// ErrNotVersion is returned for an image whose tag isn't a version number,
// such as latest, so there's no telling which tags are newer.
var ErrNotVersion = errors.New("its tag isn't a version number")

// GetUpdateCandidates returns the latest patch, minor, and major versions for
// a given image, or ErrNotVersion if its tag isn't a version.
func (c *Checker) GetUpdateCandidates(imageName, currentVersion string, includeRegex, excludeRegex, transformExpr string, forceRefresh bool) (UpdateCandidates, error) {
	cacheKey := cacheVersion + "|" + imageName + "|" + currentVersion + "|" + includeRegex + "|" + excludeRegex + "|" + transformExpr

	if !forceRefresh {
		c.cacheMu.Lock()
		if val, ok := c.cache[cacheKey]; ok && c.fresh(val) {
			c.cacheMu.Unlock()
			return val.Candidates, nil
		}
		c.cacheMu.Unlock()
	}

	val, err, _ := c.sf.Do(cacheKey, func() (interface{}, error) {
		if !forceRefresh {
			c.cacheMu.Lock()
			if val, ok := c.cache[cacheKey]; ok && c.fresh(val) {
				c.cacheMu.Unlock()
				return val.Candidates, nil
			}
			c.cacheMu.Unlock()
		}

		var candidates UpdateCandidates

		// Apply transform to current version if specified
		transformedCurrent := ApplyTransform(currentVersion, transformExpr)
		currentV, err := semver.NewVersion(transformedCurrent)
		if err != nil {
			return candidates, ErrNotVersion
		}

		repo, err := name.NewRepository(imageName)
		if err != nil {
			return candidates, fmt.Errorf("parsing repo name: %w", err)
		}

		// Fetch tags
		ctx, cancel := context.WithTimeout(context.Background(), maxListTimeouts*c.timeout)
		defer cancel()
		tags, err := c.listTags(ctx, repo)
		if err != nil {
			return candidates, fmt.Errorf("listing tags: %w", err)
		}

		var includeFilter *regexp.Regexp
		if includeRegex != "" {
			r, err := regexp.Compile(includeRegex)
			if err != nil {
				return candidates, fmt.Errorf("invalid include regex %s: %w", includeRegex, err)
			}
			includeFilter = r
		}

		var excludeFilter *regexp.Regexp
		if excludeRegex != "" {
			r, err := regexp.Compile(excludeRegex)
			if err != nil {
				return candidates, fmt.Errorf("invalid exclude regex %s: %w", excludeRegex, err)
			}
			excludeFilter = r
		}

		// Without an include regex, updates keep how many version numbers
		// the current tag has. A tag like 16 already follows every 16.x
		// release, so it only gets major updates, and 16.4 gets 16.5 or
		// 17.2, not 16.4.3.
		samePrecision := includeFilter == nil
		currentPrecision := precision(transformedCurrent)

		var parsedVersions []versionMapping
		for _, tag := range tags {
			if includeFilter != nil && !includeFilter.MatchString(tag) {
				continue
			}
			if excludeFilter != nil && excludeFilter.MatchString(tag) {
				continue
			}

			transformedTag := ApplyTransform(tag, transformExpr)
			v, err := semver.NewVersion(transformedTag)
			if err != nil {
				continue
			}

			// Without an include regex, only consider tags like the current
			// one, so that an update keeps the image variant, such as -alpine,
			// and doesn't turn a tag like 16.4 into one like 17 that follows
			// more releases.
			// Tags numbered in another way, such as dates, aren't updates either.
			tagPrecision := precision(transformedTag)
			if includeFilter == nil && (!sameVariant(transformedCurrent, transformedTag) || tagPrecision < currentPrecision || !sameNumbering(currentV, v)) {
				continue
			}
			parsedVersions = append(parsedVersions, versionMapping{
				Original:  tag,
				Parsed:    v,
				Precision: tagPrecision,
			})
		}

		slices.SortFunc(parsedVersions, func(a, b versionMapping) int {
			return compareVersions(a.Parsed, b.Parsed)
		})

		var bestPatch, bestMinor, bestMajor versionMapping
		hasPatch, hasMinor, hasMajor := false, false, false

		for _, v := range parsedVersions {
			if compareVersions(v.Parsed, currentV) <= 0 {
				continue
			}

			if v.Parsed.Major() == currentV.Major() && v.Parsed.Minor() == currentV.Minor() {
				if samePrecision && currentPrecision < 3 {
					continue
				}
				bestPatch = v
				hasPatch = true
			} else if v.Parsed.Major() == currentV.Major() && v.Parsed.Minor() > currentV.Minor() {
				if samePrecision && currentPrecision < 2 {
					continue
				}
				bestMinor = v
				hasMinor = true
			} else if v.Parsed.Major() > currentV.Major() {
				// Calendar versions come last, whether they're newer or not,
				// so they don't replace a version like the current one.
				if hasMajor && renumbered(currentV, v.Parsed) && !renumbered(currentV, bestMajor.Parsed) {
					continue
				}
				bestMajor = v
				hasMajor = true
			}
		}

		if samePrecision {
			bestMinor = keepPrecision(parsedVersions, bestMinor, currentPrecision)
			bestMajor = keepPrecision(parsedVersions, bestMajor, currentPrecision)
		}
		if hasPatch {
			candidates.Patch = bestPatch.Original
		}
		if hasMinor {
			candidates.Minor = bestMinor.Original
		}
		if hasMajor {
			candidates.Major = bestMajor.Original
		}

		c.cacheMu.Lock()
		c.cache[cacheKey] = CachedCandidates{
			Candidates: candidates,
			Timestamp:  time.Now(),
		}
		c.cacheMu.Unlock()

		c.saveCache()

		return candidates, nil
	})

	if err != nil {
		return UpdateCandidates{}, err
	}
	return val.(UpdateCandidates), nil
}
