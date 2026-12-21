package ui

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/registry"
)

// changelogLabels are the labels that give the address of a service's
// changelog, in the What's Up Docker format, in order of precedence.
// wud.link.template is WUD's link to the page of a version.
var changelogLabels = []string{"wud.link.changelog", "wud.link.template"}

var (
	// placeholder matches a variable in a link, like ${major}.
	placeholder = regexp.MustCompile(`\$\{([^}]*)\}`)
	// versionNumbers matches the numbers of a version as its tag has them,
	// so that the minor version of 2024.01.5 stays 01.
	versionNumbers = regexp.MustCompile(`^v?(\d+)(?:\.(\d+))?(?:\.(\d+))?`)
	// versionVariables are the variables that only a version has.
	versionVariables = []string{"major", "minor", "patch", "prerelease"}
)

// ChangelogURL returns the address of the changelog of img, from its
// wud.link.changelog or wud.link.template label, with the version selected
// for it filled in, or its current version if none is. The error says why
// there's no address.
func ChangelogURL(img compose.ContainerImage) (string, error) {
	var label, link string
	for _, label = range changelogLabels {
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

// openBrowser opens link in the user's browser. It returns once the program
// that opens it ends. Tests replace it.
var openBrowser = openInBrowser

// errNoDisplay is returned on a computer without a display to show a
// browser on, as over SSH.
var errNoDisplay = errors.New("there's no display to show a browser on")

func openInBrowser(link string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", link)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", link)
	default:
		// Without a display, xdg-open would start a browser in the terminal,
		// over dcum.
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return errNoDisplay
		}
		cmd = exec.Command("xdg-open", link)
	}
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return fmt.Errorf("%s failed: %w", cmd.Args[0], err)
	}
	return err
}

// openChangelog opens the changelog of the service in the selected row in
// the browser, for the version selected for it. If no browser opens, it shows
// the address instead. It runs on the UI goroutine.
func (r *Root) openChangelog() {
	row, _ := r.table.GetSelection()
	if row <= 0 || row > len(r.displayedIndices) {
		return
	}
	img := r.images[r.displayedIndices[row-1]]
	link, err := ChangelogURL(img)
	if err != nil {
		r.showError("Can't open the changelog of "+img.ServiceName, err.Error())
		return
	}
	r.showStatus("[green]Opening the changelog of " + img.ServiceName + "…[-]")
	go func() {
		if err := openBrowser(link); err != nil {
			r.app.QueueUpdateDraw(func() {
				r.showError("Couldn't open a browser", fmt.Sprintf("%v; open the changelog of %s yourself:\n\n%s", err, img.ServiceName, link))
			})
		}
	}()
}
