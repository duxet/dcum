package ui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/config"
	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

func TestRefreshScansTheComposeFilesAgain(t *testing.T) {
	image, checker := testRegistry(t, "1.0.0", "1.0.1")
	dir := t.TempDir()
	path := filepath.Join(dir, "compose.yaml")
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(path, "services:\n  web:\n    image: "+image+":1.0.0\n")
	scanner := compose.NewScanner(nil)
	rescan := func() ([]compose.ContainerImage, []error, error) {
		images, err := scanner.Scan(dir)
		return images, scanner.Skipped(), err
	}
	images, _, err := rescan()
	if err != nil {
		t.Fatal(err)
	}

	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.images, r.rescan = images, rescan
	runApp(t, r)
	onUI(r, func() { r.startCheck(checker, false) })
	waitForCheck(t, r)

	// Outside dcum, web is updated, a service is added and a broken
	// compose file appears.
	write(path, "services:\n  api:\n    image: "+image+":1.0.0\n  web:\n    image: "+image+":1.0.1\n")
	write(filepath.Join(dir, "bad", "compose.yaml"), "services:\n  web:\n   image: [\n")
	onUI(r, func() { r.refresh(checker) })
	waitForCheck(t, r)

	var rows []string
	var shown string
	onUI(r, func() {
		for _, img := range r.images {
			rows = append(rows, img.ServiceName+" "+img.CurrentVersion+" -> "+img.NewVersion)
		}
		shown = screenText(t, r)
	})
	if want := "api 1.0.0 -> 1.0.1,web 1.0.1 -> "; strings.Join(rows, ",") != want {
		t.Errorf("got rows %q, want %q", strings.Join(rows, ","), want)
	}
	if !strings.Contains(shown, "1 file or folder couldn't be read") || !strings.Contains(shown, filepath.Join("bad", "compose.yaml")) {
		t.Errorf("the screen doesn't list the broken file:\n%s", shown)
	}

	// Saving uses what the files say now.
	onUI(r, func() {
		r.pages.InputHandler()(tcell.NewEventKey(tcell.KeyEnter, 0, tcell.ModNone), func(tview.Primitive) {})
		r.saveChanges()
		shown = screenText(t, r)
	})
	if !strings.Contains(shown, "Saved 1 update.") {
		t.Errorf("the screen doesn't show that the update was saved:\n%s", shown)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "services:\n  api:\n    image: " + image + ":1.0.1\n  web:\n    image: " + image + ":1.0.1\n"; string(data) != want {
		t.Errorf("compose file is\n%s\nwant\n%s", data, want)
	}
}

func TestRefreshWaitsForTheCheck(t *testing.T) {
	scans := 0
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.app.SetRoot(r.pages, true)
	r.rescan = func() ([]compose.ContainerImage, []error, error) {
		scans++
		return nil, nil, nil
	}
	r.isChecking = true

	r.refresh(nil)
	if shown := screenText(t, r); !strings.Contains(shown, "Wait for the update check to finish.") {
		t.Errorf("the screen doesn't say why nothing was refreshed:\n%s", shown)
	}
	if scans != 0 {
		t.Errorf("scanned %d times during a check, want none", scans)
	}
}

func TestRefreshScansInTheBackground(t *testing.T) {
	gate := make(chan struct{})
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.rescan = func() ([]compose.ContainerImage, []error, error) {
		<-gate
		return nil, nil, nil
	}
	runApp(t, r)

	// The UI keeps working while the files are scanned, and saving waits.
	var shown string
	onUI(r, func() {
		r.refresh(nil)
		shown = screenText(t, r)
	})
	if !strings.Contains(shown, "Scanning the compose files") {
		t.Errorf("the screen doesn't say that the files are scanned:\n%s", shown)
	}
	onUI(r, func() {
		r.saveChanges()
		shown = screenText(t, r)
	})
	if !strings.Contains(shown, "Wait for the update check to finish.") {
		t.Errorf("saving during the scan didn't say to wait:\n%s", shown)
	}

	close(gate)
	waitForCheck(t, r)
	onUI(r, func() { shown = screenText(t, r) })
	if !strings.Contains(shown, "Save Changes") {
		t.Errorf("the key help isn't back after the scan:\n%s", shown)
	}
}

func TestRefreshShowsScanErrors(t *testing.T) {
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.images = []compose.ContainerImage{{ServiceName: "web", ImageName: "nginx", CurrentVersion: "1.25.0"}}
	r.rescan = func() ([]compose.ContainerImage, []error, error) {
		return nil, nil, errors.New("permission denied")
	}
	runApp(t, r)

	onUI(r, func() { r.refresh(nil) })
	waitForCheck(t, r)
	var shown string
	var images int
	onUI(r, func() {
		shown = screenText(t, r)
		images = len(r.images)
	})
	if !strings.Contains(shown, "Couldn't scan the compose files") || !strings.Contains(shown, "permission denied") {
		t.Errorf("the screen doesn't show why the scan failed:\n%s", shown)
	}
	if images != 1 {
		t.Errorf("got %d images after a failed scan, want the 1 from before", images)
	}
}
