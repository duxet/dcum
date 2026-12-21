package ui

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/config"
)

func TestChangelogURL(t *testing.T) {
	const releases = "https://github.com/immich-app/immich/releases/tag/v${major}.${minor}.${patch}"
	tests := []struct {
		name            string
		current, chosen string
		labels          map[string]string
		want, wantErr   string
	}{
		{
			name:    "selected version",
			current: "v3.2.4", chosen: "v3.3.0",
			labels: map[string]string{"wud.link.template": releases},
			want:   "https://github.com/immich-app/immich/releases/tag/v3.3.0",
		},
		{
			name:    "current version when none is selected",
			current: "v3.2.4",
			labels:  map[string]string{"wud.link.template": releases},
			want:    "https://github.com/immich-app/immich/releases/tag/v3.2.4",
		},
		{
			name:    "wud.link.changelog before wud.link.template",
			current: "1.0.0",
			labels: map[string]string{
				"wud.link.template":  "https://example.com/docs/${major}",
				"wud.link.changelog": "https://example.com/changes/${original}",
			},
			want: "https://example.com/changes/1.0.0",
		},
		{
			name:    "numbers as the tag has them",
			current: "2024.01.5",
			labels:  map[string]string{"wud.link.changelog": "https://example.com/${major}.${minor}.${patch}"},
			want:    "https://example.com/2024.01.5",
		},
		{
			name:    "numbers the tag leaves out",
			current: "16",
			labels:  map[string]string{"wud.link.changelog": "https://example.com/${major}.${minor}.${patch}"},
			want:    "https://example.com/16.0.0",
		},
		{
			name:    "pre-release",
			current: "v1.2.3-rc1",
			labels:  map[string]string{"wud.link.changelog": "https://example.com/${original}?pre=${prerelease}"},
			want:    "https://example.com/v1.2.3-rc1?pre=rc1",
		},
		{
			name:    "transformed tag",
			current: "1.2.3-ls45",
			labels: map[string]string{
				"wud.tag.transform":  `^(\d+\.\d+\.\d+)-ls\d+$ => $1`,
				"wud.link.changelog": "https://example.com/${transformed}/${major}/${original}",
			},
			want: "https://example.com/1.2.3/1/1.2.3-ls45",
		},
		{
			name:    "address without variables for a tag that isn't a version",
			current: "latest",
			labels:  map[string]string{"wud.link.changelog": " https://example.com/CHANGELOG.md "},
			want:    "https://example.com/CHANGELOG.md",
		},
		{
			name:    "no label",
			current: "1.0.0",
			labels:  map[string]string{"wud.tag.include": `^\d+\.\d+\.\d+$`},
			wantErr: "it has no wud.link.changelog label",
		},
		{
			name:    "tag that isn't a version",
			current: "latest",
			labels:  map[string]string{"wud.link.template": releases},
			wantErr: "its wud.link.template label uses ${major}, but latest isn't a version",
		},
		{
			name:    "unknown variable",
			current: "1.0.0",
			labels:  map[string]string{"wud.link.changelog": "https://example.com/${ version }/${build}"},
			wantErr: "its wud.link.changelog label uses ${version}; dcum fills in",
		},
		{
			name:    "file",
			current: "1.0.0",
			labels:  map[string]string{"wud.link.changelog": "file:///etc/passwd"},
			wantErr: "its wud.link.changelog label gives file:///etc/passwd, which isn't a web address",
		},
		{
			name:    "option",
			current: "1.0.0",
			labels:  map[string]string{"wud.link.changelog": "--help"},
			wantErr: "which isn't a web address",
		},
		{
			name:    "address without a host",
			current: "1.0.0",
			labels:  map[string]string{"wud.link.changelog": "https:///changes"},
			wantErr: "which isn't a web address",
		},
		{
			name:    "empty wud.link.changelog",
			current: "1.0.0",
			labels: map[string]string{
				"wud.link.changelog": "  ",
				"wud.link.template":  "https://example.com/${raw}",
			},
			want: "https://example.com/1.0.0",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ChangelogURL(compose.ContainerImage{
				ServiceName:    "web",
				CurrentVersion: tc.current,
				NewVersion:     tc.chosen,
				Labels:         tc.labels,
			})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("got %q, %v; want an error with %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Errorf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// fakeBrowser makes opening a changelog send its address to the returned
// channel and return err, instead of starting a browser.
func fakeBrowser(t *testing.T, err error) <-chan string {
	t.Helper()
	opened := make(chan string, 1)
	old := openBrowser
	openBrowser = func(link string) error {
		opened <- link
		return err
	}
	t.Cleanup(func() { openBrowser = old })
	return opened
}

// changelogApp runs the terminal UI on two services, api and web, the
// second with a changelog link and an update to 1.0.1 selected, with web
// selected in the table.
func changelogApp(t *testing.T) *Root {
	t.Helper()
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.images = []compose.ContainerImage{
		{ServiceName: "api", ImageName: "team/api", CurrentVersion: "2.0.0"},
		{
			ServiceName: "web", ImageName: "team/web", CurrentVersion: "1.0.0",
			UpdatePatch: "1.0.1", NewVersion: "1.0.1",
			Labels: map[string]string{"wud.link.changelog": "https://example.com/web/${major}.${minor}.${patch}"},
		},
	}
	runApp(t, r)
	onUI(r, func() {
		r.displayedIndices = []int{0, 1}
		r.refreshTable()
		r.table.Select(2, 0)
	})
	return r
}

// waitForScreen waits until the screen shows want, and returns what it
// shows.
func waitForScreen(t *testing.T, r *Root, want string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var shown string
		onUI(r, func() { shown = screenText(t, r) })
		if strings.Contains(shown, want) {
			return shown
		}
		if time.Now().After(deadline) {
			t.Fatalf("the screen doesn't show %q:\n%s", want, shown)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestChangelogOpensTheSelectedVersion(t *testing.T) {
	opened := fakeBrowser(t, nil)
	r := changelogApp(t)

	var shown string
	onUI(r, func() {
		r.openChangelog()
		shown = screenText(t, r)
	})
	if link := <-opened; link != "https://example.com/web/1.0.1" {
		t.Errorf("opened %q, want the changelog of web 1.0.1", link)
	}
	if !strings.Contains(shown, "Opening the changelog of web…") {
		t.Errorf("the screen doesn't say that the changelog is opening:\n%s", shown)
	}
}

func TestChangelogShowsTheAddressWithoutABrowser(t *testing.T) {
	opened := fakeBrowser(t, errNoDisplay)
	r := changelogApp(t)

	onUI(r, func() { r.openChangelog() })
	<-opened
	shown := waitForScreen(t, r, "Couldn't open a browser")
	if !strings.Contains(shown, "there's no display to show a browser on") || !strings.Contains(shown, "https://example.com/web/1.0.1") {
		t.Errorf("the screen doesn't show why no browser opened, and the address:\n%s", shown)
	}
}

func TestChangelogSaysHowToAddALink(t *testing.T) {
	opened := fakeBrowser(t, errors.New("opened a browser"))
	r := changelogApp(t)

	var shown string
	onUI(r, func() {
		r.table.Select(1, 0) // api, which has no changelog link
		r.openChangelog()
		shown = screenText(t, r)
	})
	if !strings.Contains(shown, "Can't open the changelog of api") || !strings.Contains(shown, "wud.link.changelog") {
		t.Errorf("the screen doesn't say how to add a changelog link:\n%s", shown)
	}
	select {
	case link := <-opened:
		t.Errorf("opened %q for a service without a changelog link", link)
	default:
	}
}

func TestOpenInBrowser(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses a fake xdg-open")
	}
	// A fake xdg-open writes down the address and fails for some.
	dir := t.TempDir()
	log := filepath.Join(dir, "opened")
	script := "#!/bin/sh\necho \"$1\" >> '" + log + "'\ncase \"$1\" in */fail) exit 3;; esac\n"
	if err := os.WriteFile(filepath.Join(dir, "xdg-open"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	// Over SSH there's no display, so nothing is started.
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	if err := openInBrowser("https://example.com/ssh"); !errors.Is(err, errNoDisplay) {
		t.Errorf("without a display: got error %v, want %v", err, errNoDisplay)
	}

	t.Setenv("DISPLAY", ":0")
	if err := openInBrowser("https://example.com/x11"); err != nil {
		t.Errorf("with DISPLAY: got error %v", err)
	}
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "wayland-0")
	if err := openInBrowser("https://example.com/wayland?a=1&b=$(id)"); err != nil {
		t.Errorf("with WAYLAND_DISPLAY: got error %v", err)
	}
	if err := openInBrowser("https://example.com/fail"); err == nil || !strings.Contains(err.Error(), "xdg-open failed") {
		t.Errorf("got error %v, want one that says that xdg-open failed", err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if want := "https://example.com/x11\nhttps://example.com/wayland?a=1&b=$(id)\nhttps://example.com/fail\n"; string(data) != want {
		t.Errorf("opened\n%swant\n%s", data, want)
	}

	t.Setenv("PATH", t.TempDir())
	if err := openInBrowser("https://example.com"); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("without xdg-open: got error %v, want %v", err, exec.ErrNotFound)
	}
}
