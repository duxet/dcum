package ui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/config"
	"github.com/duxet/dcum/internal/registry"
	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// renderApp starts the terminal UI with Render, like dcum does, on a
// simulated screen, and waits for its first check to finish. The returned
// channel gets what Render returns.
func renderApp(t *testing.T, r *Root, images []compose.ContainerImage, skipped []error, checker *registry.Checker, rescan func() ([]compose.ContainerImage, []error, error)) <-chan error {
	t.Helper()
	r.app.SetScreen(tcell.NewSimulationScreen("UTF-8"))
	returned := make(chan error, 1)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		returned <- r.Render(images, skipped, checker, rescan)
	}()
	t.Cleanup(func() {
		r.app.Stop()
		<-ended
	})
	onUI(r, func() {}) // the check has started once the application runs
	waitForCheck(t, r)
	return returned
}

// press handles a key like the running application of r does, and returns
// what the screen shows then.
func press(t *testing.T, r *Root, key tcell.Key, char rune) string {
	t.Helper()
	handled := make(chan string, 1)
	go onUI(r, func() {
		if event := r.app.GetInputCapture()(tcell.NewEventKey(key, char, tcell.ModNone)); event != nil {
			r.pages.InputHandler()(event, func(p tview.Primitive) { r.app.SetFocus(p) })
		}
		handled <- screenText(t, r)
	})
	select {
	case shown := <-handled:
		return shown
	case <-time.After(5 * time.Second):
		t.Fatalf("the application didn't handle %s; did it quit?", tcell.NewEventKey(key, char, tcell.ModNone).Name())
		return ""
	}
}

func TestKeys(t *testing.T) {
	image, checker := testRegistry(t, "1.0.0", "1.0.1", "1.1.0", "2.0.0")
	opened := fakeBrowser(t, nil)
	dir := t.TempDir()
	t.Chdir(dir) // so that the table shows a short path
	path := filepath.Join(dir, "compose.yaml")
	content := "services:\n  api:\n    image: " + image + ":2.0.0\n  web:\n    image: " + image + ":1.0.0\n    labels:\n      wud.link.changelog: https://example.com/$${original}\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	scans := 0
	rescan := func() ([]compose.ContainerImage, []error, error) {
		scans++
		images, err := compose.NewScanner(nil).Scan(dir)
		return images, nil, err
	}
	images, _, err := rescan()
	if err != nil {
		t.Fatal(err)
	}
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	returned := renderApp(t, r, images, nil, checker, rescan)

	// The first check selects the patch update of web.
	var shown string
	onUI(r, func() { shown = screenText(t, r) })
	if !strings.Contains(shown, "1.0.1 (Pat) ↑") || !strings.Contains(shown, "api") {
		t.Fatalf("the screen doesn't show both services and the update of web:\n%s", shown)
	}

	// u shows only services with updates, which leaves web in the first row.
	if shown := press(t, r, tcell.KeyRune, 'u'); strings.Contains(shown, "api") || !strings.Contains(shown, "web") {
		t.Errorf("u didn't hide api, which has no updates:\n%s", shown)
	}
	// Enter selects the next update, and c opens the changelog of it.
	onUI(r, func() { r.table.Select(1, 0) })
	if shown := press(t, r, tcell.KeyEnter, 0); !strings.Contains(shown, "1.1.0 (Min) ↑ ↓") {
		t.Errorf("Enter didn't select the minor update:\n%s", shown)
	}
	shown = press(t, r, tcell.KeyRune, 'c')
	select {
	case link := <-opened:
		if link != "https://example.com/1.1.0" {
			t.Errorf("c opened %q, want the changelog of 1.1.0", link)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("c didn't open the changelog:\n%s", shown)
	}
	if shown := press(t, r, tcell.KeyRune, 'u'); !strings.Contains(shown, "api") {
		t.Errorf("pressing u again didn't show api:\n%s", shown)
	}

	// s saves the selected update.
	if shown := press(t, r, tcell.KeyRune, 's'); !strings.Contains(shown, "Saved 1 update.") {
		t.Errorf("s didn't save the update:\n%s", shown)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Replace(content, image+":1.0.0", image+":1.1.0", 1); string(data) != want {
		t.Errorf("compose file is\n%s\nwant\n%s", data, want)
	}
	waitForCheck(t, r)

	// r scans the files again.
	scans = 0
	press(t, r, tcell.KeyRune, 'r')
	waitForCheck(t, r)
	if scans != 1 {
		t.Errorf("r scanned the files %d times, want once", scans)
	}

	// q quits.
	press(t, r, tcell.KeyRune, 'q')
	select {
	case err := <-returned:
		if err != nil {
			t.Errorf("Render returned %v after q, want no error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("q didn't quit")
	}
}

func TestKeysWhileADialogIsOpen(t *testing.T) {
	_, checker := testRegistry(t)
	scans := 0
	rescan := func() ([]compose.ContainerImage, []error, error) {
		scans++
		return nil, nil, nil
	}
	skipped := []error{errors.New("a/compose.yaml: empty compose file"), errors.New("b/compose.yaml: empty compose file")}
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	returned := renderApp(t, r, nil, skipped, checker, rescan)

	// The dialog gets the keys, so none of them quits, scans or filters.
	for _, char := range "qrusc" {
		if shown := press(t, r, tcell.KeyRune, char); !strings.Contains(shown, "2 compose files couldn't be read") || !strings.Contains(shown, "b/compose.yaml") {
			t.Fatalf("the dialog isn't shown after %c:\n%s", char, shown)
		}
	}
	select {
	case err := <-returned:
		t.Fatalf("q quit with an open dialog (error %v)", err)
	default:
	}
	var filtered bool
	onUI(r, func() { filtered = r.filterUpdates })
	if scans != 0 || filtered {
		t.Errorf("keys reached the table under the dialog: scanned %d times, filter %v", scans, filtered)
	}

	// Once it's closed, they work.
	if shown := press(t, r, tcell.KeyEscape, 0); strings.Contains(shown, "couldn't be read") {
		t.Errorf("Esc didn't close the dialog:\n%s", shown)
	}
	press(t, r, tcell.KeyRune, 'q')
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("q didn't quit after closing the dialog")
	}
}

func TestSaveCountsUpdates(t *testing.T) {
	dir := t.TempDir()
	content := "services:\n"
	for i := range 3 {
		content += fmt.Sprintf("  web%d:\n    image: nginx:1.25.0\n", i)
	}
	path := filepath.Join(dir, "compose.yaml")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	images, err := compose.NewScanner(nil).Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.images = images
	r.images[0].NewVersion, r.images[2].NewVersion = "1.25.5", "1.27.4"
	r.saveChanges()
	if shown := screenText(t, r); !strings.Contains(shown, "Saved 2 updates.") {
		t.Errorf("the screen doesn't say that two updates were saved:\n%s", shown)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "services:\n  web0:\n    image: nginx:1.25.5\n  web1:\n    image: nginx:1.25.0\n  web2:\n    image: nginx:1.27.4\n"; string(data) != want {
		t.Errorf("compose file is\n%s\nwant\n%s", data, want)
	}
}
