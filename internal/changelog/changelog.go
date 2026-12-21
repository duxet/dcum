// Package changelog finds the changelog of a service from its labels.
package changelog

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/registry"
)

// labels are the labels that give the address of a service's
// changelog, in the What's Up Docker format, in order of precedence.
// wud.link.template is WUD's link to the page of a version.
var labels = []string{"wud.link.changelog", "wud.link.template"}

var (
	// placeholder matches a variable in a link, like ${major}.
	placeholder = regexp.MustCompile(`\$\{([^}]*)\}`)
	// versionNumbers matches the numbers of a version as its tag has them,
	// so that the minor version of 2024.01.5 stays 01.
	versionNumbers = regexp.MustCompile(`^v?(\d+)(?:\.(\d+))?(?:\.(\d+))?`)
	// versionVariables are the variables that only a version has.
	versionVariables = []string{"major", "minor", "patch", "prerelease"}
)

// URL returns the address of the changelog of img, from its
// wud.link.changelog or wud.link.template label, with the version selected
// for it filled in, or its current version if none is. The error says why
// there's no address.
func URL(img compose.ContainerImage) (string, error) {
	var label, link string
	for _, label = range labels {
		if link = strings.TrimSpace(img.Labels[label]); link != "" {
			break
		}
	}
	if link == "" {
		return "", errors.New("it has no wud.link.changelog label; add one with the address of its changelog, like wud.link.changelog=https://github.com/owner/app/releases/tag/v$${major}.$${minor}.$${patch}, then refresh")
	}

	tag := img.NewVersion
	if tag == "" {
		tag = img.CurrentVersion
	}
	transformed := registry.ApplyTransform(tag, img.Labels["wud.tag.transform"])
	values := map[string]string{"original": tag, "raw": tag, "transformed": transformed}
	if v, err := semver.NewVersion(transformed); err == nil {
		if m := versionNumbers.FindStringSubmatch(transformed); m != nil {
			values["major"], values["minor"], values["patch"] = m[1], orZero(m[2]), orZero(m[3])
			values["prerelease"] = v.Prerelease()
		}
	}

	var unknown string
	link = placeholder.ReplaceAllStringFunc(link, func(p string) string {
		name := strings.TrimSpace(p[2 : len(p)-1])
		value, ok := values[name]
		if !ok && unknown == "" {
			unknown = name
		}
		return value
	})
	switch {
	case unknown != "" && slices.Contains(versionVariables, unknown):
		return "", fmt.Errorf("its %s label uses ${%s}, but %s isn't a version", label, unknown, tag)
	case unknown != "":
		return "", fmt.Errorf("its %s label uses ${%s}; dcum fills in ${major}, ${minor}, ${patch}, ${prerelease}, ${original} and ${transformed}", label, unknown)
	}
	// Only open web pages, never a file or a program a label names.
	if u, err := url.Parse(link); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("its %s label gives %s, which isn't a web address", label, link)
	}
	return link, nil
}

// orZero returns n, or 0 for a version number the tag leaves out, like the
// patch version of 1.21.
func orZero(n string) string {
	if n == "" {
		return "0"
	}
	return n
}
