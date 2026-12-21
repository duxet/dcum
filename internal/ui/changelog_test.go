package ui

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/config"
)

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
