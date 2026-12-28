package ui

import (
	"testing"

	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/registry"
)

func TestAutoSelectMax(t *testing.T) {
	testCases := []struct {
		name     string
		labels   map[string]string
		fallback UpdateLevel
		expected UpdateLevel
	}{
		{name: "Nil labels use fallback", labels: nil, fallback: UpdateLevelMajor, expected: UpdateLevelMajor},
		{name: "Missing label uses fallback", labels: map[string]string{"wud.tag.include": "^15\\."}, fallback: UpdateLevelMinor, expected: UpdateLevelMinor},
		{name: "Patch", labels: map[string]string{AutoSelectMaxLabel: "patch"}, fallback: UpdateLevelMajor, expected: UpdateLevelPatch},
		{name: "Minor", labels: map[string]string{AutoSelectMaxLabel: "minor"}, fallback: UpdateLevelMajor, expected: UpdateLevelMinor},
		{name: "Label raises fallback", labels: map[string]string{AutoSelectMaxLabel: "major"}, fallback: UpdateLevelMinor, expected: UpdateLevelMajor},
		{name: "Case and whitespace", labels: map[string]string{AutoSelectMaxLabel: " Minor "}, fallback: UpdateLevelMajor, expected: UpdateLevelMinor},
		{name: "Unknown value", labels: map[string]string{AutoSelectMaxLabel: "minro"}, fallback: UpdateLevelMajor, expected: UpdateLevelNone},
		{name: "Empty value", labels: map[string]string{AutoSelectMaxLabel: ""}, fallback: UpdateLevelMajor, expected: UpdateLevelNone},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := AutoSelectMax(tc.labels, tc.fallback); got != tc.expected {
				t.Errorf("expected %d, got %d", tc.expected, got)
			}
		})
	}
}

func TestDefaultVersion(t *testing.T) {
	all := registry.UpdateCandidates{Patch: "16.4", Minor: "16.6", Major: "17.2"}
	majorOnly := registry.UpdateCandidates{Major: "17.2"}
	minorAndMajor := registry.UpdateCandidates{Minor: "16.6", Major: "17.2"}

	testCases := []struct {
		name       string
		candidates registry.UpdateCandidates
		maxLevel   UpdateLevel
		expected   string
	}{
		{name: "No candidates", candidates: registry.UpdateCandidates{}, maxLevel: UpdateLevelMajor, expected: ""},
		{name: "Prefers patch", candidates: all, maxLevel: UpdateLevelMajor, expected: "16.4"},
		{name: "Falls back to minor", candidates: minorAndMajor, maxLevel: UpdateLevelMajor, expected: "16.6"},
		{name: "Falls back to major", candidates: majorOnly, maxLevel: UpdateLevelMajor, expected: "17.2"},
		{name: "Minor cap skips major", candidates: majorOnly, maxLevel: UpdateLevelMinor, expected: ""},
		{name: "Minor cap allows minor", candidates: minorAndMajor, maxLevel: UpdateLevelMinor, expected: "16.6"},
		{name: "Patch cap allows patch", candidates: all, maxLevel: UpdateLevelPatch, expected: "16.4"},
		{name: "Patch cap skips minor", candidates: minorAndMajor, maxLevel: UpdateLevelPatch, expected: ""},
		{name: "None selects nothing", candidates: all, maxLevel: UpdateLevelNone, expected: ""},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DefaultVersion(tc.candidates, tc.maxLevel); got != tc.expected {
				t.Errorf("expected %q, got %q", tc.expected, got)
			}
		})
	}
}

func TestAutoSelect(t *testing.T) {
	app := func(patch, minor, major string) compose.ContainerImage {
		return compose.ContainerImage{ImageName: "team/app", CurrentVersion: "1.0.0", UpdatePatch: patch, UpdateMinor: minor, UpdateMajor: major}
	}
	with := func(img compose.ContainerImage, change func(*compose.ContainerImage)) compose.ContainerImage {
		change(&img)
		return img
	}
	shared := func(img compose.ContainerImage) compose.ContainerImage {
		img.VersionSource = "/stacks/.env:APP_VERSION"
		return img
	}
	const unchecked = "unchecked" // CurrentVersion of images whose check isn't done

	for _, tc := range []struct {
		name     string
		images   []compose.ContainerImage // checked in this order
		expected []string
	}{
		{"lowest update", []compose.ContainerImage{app("", "1.1.0", "2.0.0")}, []string{"1.1.0"}},
		{"label overrides fallback", []compose.ContainerImage{
			with(app("", "1.1.0", ""), func(img *compose.ContainerImage) { img.Labels = map[string]string{AutoSelectMaxLabel: "patch"} }),
		}, []string{""}},
		{"can't be saved", []compose.ContainerImage{
			with(app("1.0.1", "", ""), func(img *compose.ContainerImage) { img.SaveError = "its image isn't set in this file" }),
		}, []string{""}},
		{"calendar version", []compose.ContainerImage{app("", "", "2021.12.16")}, []string{""}},
		{"calendar version after a lower update", []compose.ContainerImage{app("1.0.1", "", "2021.12.16")}, []string{"1.0.1"}},
		{"independent images", []compose.ContainerImage{app("1.0.1", "", ""), app("1.0.2", "", "")}, []string{"1.0.1", "1.0.2"}},
		{"shared, same update", []compose.ContainerImage{shared(app("1.0.1", "", "")), shared(app("1.0.1", "", ""))}, []string{"1.0.1", "1.0.1"}},
		{"shared, different updates", []compose.ContainerImage{shared(app("1.0.1", "", "")), shared(app("1.0.2", "", ""))}, []string{"", ""}},
		{"shared, one without updates", []compose.ContainerImage{shared(app("1.0.1", "", "")), shared(app("", "", ""))}, []string{"", ""}},
		{"shared, one unchecked", []compose.ContainerImage{
			shared(app("1.0.1", "", "")),
			with(shared(app("1.0.1", "", "")), func(img *compose.ContainerImage) { img.CurrentVersion = unchecked }),
		}, []string{"", ""}},
		{"shared, selected during the check", []compose.ContainerImage{
			with(shared(app("1.0.1", "1.1.0", "")), func(img *compose.ContainerImage) { img.NewVersion = "1.1.0" }),
			with(shared(app("1.0.1", "1.1.0", "")), func(img *compose.ContainerImage) { img.NewVersion = "1.1.0" }),
		}, []string{"1.1.0", "1.1.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := 0
			checked := func(i int) bool { return i <= done && tc.images[i].CurrentVersion != unchecked }
			for i := range tc.images {
				done = i
				if checked(i) {
					AutoSelect(tc.images, i, checked, UpdateLevelMajor)
				}
			}
			for i, img := range tc.images {
				if img.NewVersion != tc.expected[i] {
					t.Errorf("image %d: expected %q, got %q", i, tc.expected[i], img.NewVersion)
				}
			}
		})
	}
}
