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

// screenText draws r on a simulated screen and returns what it shows.
func screenText(t *testing.T, r *Root) string {
	t.Helper()
	screen := tcell.NewSimulationScreen("UTF-8")
	if err := screen.Init(); err != nil {
		t.Fatal(err)
	}
	defer screen.Fini()
	screen.SetSize(120, 30)
	r.pages.SetRect(0, 0, 120, 30)
	r.pages.Draw(screen)
	screen.Show()

	cells, width, _ := screen.GetContents()
	var shown strings.Builder
	for i, cell := range cells {
		if i > 0 && i%width == 0 {
			shown.WriteByte('\n')
		}
		if len(cell.Runes) == 0 {
			shown.WriteByte(' ')
		} else {
			shown.WriteString(string(cell.Runes))
		}
	}
	return shown.String()
}

func TestSaveChangesShowsTheResult(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "docker-compose.yml")
	content := "services:\n  web:\n    image: nginx:1.25.0\n  tools:\n    image: alpine:${ALPINE_TAG:-3.19.0}\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	images, err := compose.NewScanner(nil).Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.app.SetRoot(r.pages, true) // as Render does, so that focus moves like in the app
	r.images = images
	selectVersion := func(service, version string) {
		for i := range r.images {
			if r.images[i].ServiceName == service {
				r.images[i].NewVersion = version
			}
		}
	}
	fileContent := func() string {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	// tools can't be updated, so nothing is saved and a dialog says why.
	selectVersion("web", "1.25.5")
	selectVersion("tools", "3.19.1")
	screenText(t, r) // the app draws the table before any key is pressed
	r.saveChanges()
	if shown := screenText(t, r); !strings.Contains(shown, "Nothing was saved") || !strings.Contains(shown, "ALPINE_TAG") {
		t.Errorf("the screen doesn't show why saving failed:\n%s", shown)
	}
	if fileContent() != content {
		t.Errorf("a failed save changed the file:\n%s", fileContent())
	}

	r.pages.InputHandler()(tcell.NewEventKey(tcell.KeyEnter, 0, tcell.ModNone), func(tview.Primitive) {})
	if r.dialogOpen() {
		t.Fatal("Enter didn't close the dialog")
	}

	// Without tools, web is saved and the status bar says so.
	selectVersion("tools", "")
	r.saveChanges()
	if shown := screenText(t, r); !strings.Contains(shown, "Saved 1 update.") {
		t.Errorf("the screen doesn't show that the update was saved:\n%s", shown)
	}
	if want := strings.Replace(content, "nginx:1.25.0", "nginx:1.25.5", 1); fileContent() != want {
		t.Errorf("compose file is\n%s\nwant\n%s", fileContent(), want)
	}
}

func TestFailedCheckShowsTheError(t *testing.T) {
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.app.SetRoot(r.pages, true)
	r.images = []compose.ContainerImage{{ServiceName: "web", ImageName: "nginx", CurrentVersion: "1.25.0"}}
	r.checkStatus[0] = CheckStateFailed
	r.checkErrors[0] = "listing tags: UNAUTHORIZED: authentication required"
	r.refreshTable()
	if shown := screenText(t, r); !strings.Contains(shown, "check failed") {
		t.Errorf("the table doesn't show that the check failed:\n%s", shown)
	}

	r.selectRow(1)
	if shown := screenText(t, r); !strings.Contains(shown, "Couldn't check web") || !strings.Contains(shown, "authentication required") {
		t.Errorf("Enter on a failed row doesn't show why:\n%s", shown)
	}
}

func TestNonVersionTagIsExplained(t *testing.T) {
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.app.SetRoot(r.pages, true)
	r.images = []compose.ContainerImage{{ServiceName: "tools", ImageName: "alpine", CurrentVersion: "latest"}}
	r.checkStatus[0] = CheckStateNotVersion
	r.refreshTable()
	if shown := screenText(t, r); !strings.Contains(shown, "not a version") || strings.Contains(shown, "check failed") {
		t.Errorf("the table doesn't show that the tag isn't a version:\n%s", shown)
	}

	r.selectRow(1)
	if shown := screenText(t, r); !strings.Contains(shown, "Can't check tools") || !strings.Contains(shown, "latest isn't a version number") {
		t.Errorf("Enter on the row doesn't explain why it isn't checked:\n%s", shown)
	}
	if r.images[0].NewVersion != "" {
		t.Errorf("Enter selected version %q", r.images[0].NewVersion)
	}
}

func TestSkippedFilesAreShownAtStart(t *testing.T) {
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.app.SetRoot(r.pages, true)
	r.showSkipped([]error{errors.New("bad/docker-compose.yml: yaml: line 1: did not find expected key")})

	if shown := screenText(t, r); !strings.Contains(shown, "1 compose file couldn't be read") || !strings.Contains(shown, "bad/docker-compose.yml") {
		t.Errorf("the screen doesn't list the skipped file:\n%s", shown)
	}
	r.pages.InputHandler()(tcell.NewEventKey(tcell.KeyEnter, 0, tcell.ModNone), func(tview.Primitive) {})
	if r.dialogOpen() {
		t.Error("Enter didn't close the dialog shown before the table was drawn")
	}
}

func TestSaveWaitsForTheCheck(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "docker-compose.yml")
	content := "services:\n  web:\n    image: nginx:1.25.0\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	images, err := compose.NewScanner(nil).Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.app.SetRoot(r.pages, true)
	r.images = images
	r.images[0].NewVersion = "1.25.5"
	r.isChecking = true

	r.saveChanges()
	if shown := screenText(t, r); !strings.Contains(shown, "Wait for the update check to finish.") {
		t.Errorf("the screen doesn't say why nothing was saved:\n%s", shown)
	}
	if data, _ := os.ReadFile(path); string(data) != content {
		t.Errorf("saving during a check changed the file:\n%s", data)
	}
}
