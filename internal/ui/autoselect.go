package ui

import (
	"strings"

	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/registry"
)

// AutoSelectMaxLabel limits the highest update level that is selected
// automatically after an update check. Higher levels stay available and can
// still be picked manually by cycling versions.
const AutoSelectMaxLabel = "dcum.autoselect.max"

// UpdateLevel orders update kinds from least to most disruptive.
type UpdateLevel int

const (
	UpdateLevelNone UpdateLevel = iota
	UpdateLevelPatch
	UpdateLevelMinor
	UpdateLevelMajor
)

// ParseUpdateLevel parses "patch", "minor" or "major" (case-insensitive).
func ParseUpdateLevel(s string) (UpdateLevel, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "patch":
		return UpdateLevelPatch, true
	case "minor":
		return UpdateLevelMinor, true
	case "major":
		return UpdateLevelMajor, true
	default:
		return UpdateLevelNone, false
	}
}

// AutoSelectMax returns the highest update level that may be selected
// automatically for a service with the given labels. Without the label the
// fallback (from the configuration file) applies. An unrecognized label value
// disables automatic selection, so a typo never results in an unexpected
// major bump.
func AutoSelectMax(labels map[string]string, fallback UpdateLevel) UpdateLevel {
	val, ok := labels[AutoSelectMaxLabel]
	if !ok {
		return fallback
	}
	level, _ := ParseUpdateLevel(val)
	return level
}

// AutoSelect selects the default update of images[index], if it has one, after
// a check found its updates. Images that share their version with others, see
// SharedWith, get a version only if it's the default update of all of them,
// because another one might not exist for some; so it waits until the last of
// them is checked. checked reports whether the updates of an image are known.
// fallback applies to services without the label.
func AutoSelect(images []compose.ContainerImage, index int, checked func(int) bool, fallback UpdateLevel) {
	version := autoVersion(images[index], fallback)
	for _, i := range SharedWith(images, index) {
		if images[i].NewVersion != "" {
			return // the user selected one during the check
		}
		if !checked(i) || autoVersion(images[i], fallback) != version {
			version = ""
		}
	}
	if version != "" {
		SelectVersion(images, index, version)
	}
}

// autoVersion returns the version to select automatically for img, or an
// empty string for none. It leaves out what can't be saved, because that would
// keep all other updates from being saved, too, and versions that are
// numbered in another way, because they can be older.
func autoVersion(img compose.ContainerImage, fallback UpdateLevel) string {
	if img.SaveError != "" {
		return ""
	}
	candidates := registry.UpdateCandidates{Patch: img.UpdatePatch, Minor: img.UpdateMinor, Major: img.UpdateMajor}
	version := DefaultVersion(candidates, AutoSelectMax(img.Labels, fallback))
	if registry.Renumbered(img.CurrentVersion, version, img.Labels["wud.tag.transform"]) {
		return ""
	}
	return version
}

// SelectVersion selects the version that images[index] is updated to on save,
// or none if version is empty. It selects it for the images that share their
// version with it, too, because saving changes them as well.
func SelectVersion(images []compose.ContainerImage, index int, version string) {
	images[index].NewVersion = version
	for _, i := range SharedWith(images, index) {
		images[i].NewVersion = version
	}
}

// SharedWith returns the indices of the other images whose version is written
// in the same place as that of images[index], such as a variable in a .env
// file that several services use.
func SharedWith(images []compose.ContainerImage, index int) []int {
	source := images[index].VersionSource
	if source == "" {
		return nil
	}
	var shared []int
	for i, img := range images {
		if i != index && img.VersionSource == source {
			shared = append(shared, i)
		}
	}
	return shared
}

// DefaultVersion picks the version to select automatically, preferring
// Patch > Minor > Major and skipping levels above maxLevel. It returns an
// empty string when no candidate is allowed.
func DefaultVersion(candidates registry.UpdateCandidates, maxLevel UpdateLevel) string {
	switch {
	case candidates.Patch != "" && maxLevel >= UpdateLevelPatch:
		return candidates.Patch
	case candidates.Minor != "" && maxLevel >= UpdateLevelMinor:
		return candidates.Minor
	case candidates.Major != "" && maxLevel >= UpdateLevelMajor:
		return candidates.Major
	}
	return ""
}
