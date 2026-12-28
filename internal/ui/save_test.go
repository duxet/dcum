package ui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	if shown := screenText(t, r); !strings.Contains(shown, "Can't check tools") || !strings.Contains(shown, "latest isn't a version dcum understands") {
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

	if shown := screenText(t, r); !strings.Contains(shown, "1 file or folder couldn't be read") || !strings.Contains(shown, "bad/docker-compose.yml") {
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

func TestSaveChecksTheSavedServicesAgain(t *testing.T) {
	image, checker := testRegistry(t, "1.0.0", "1.0.1", "1.1.0", "2.0.0")
	dir := t.TempDir()
	t.Chdir(dir) // so that the table shows a short path
	path := filepath.Join(dir, "compose.yaml")
	content := "services:\n  api:\n    image: " + image + ":1.0.0\n  web:\n    image: " + image + ":1.0.0\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	images, err := compose.NewScanner(nil).Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.images, r.checker = images, checker
	runApp(t, r)
	onUI(r, func() { r.startCheck(checker, false) })
	waitForCheck(t, r)

	// Save the patch update of web only.
	onUI(r, func() {
		r.images[0].NewVersion = ""
		r.saveChanges()
	})
	waitForCheck(t, r)

	var rows []string
	var shown string
	onUI(r, func() {
		for i, img := range r.images {
			rows = append(rows, fmt.Sprintf("%s %s->%q %s/%s/%s state %d", img.ServiceName, img.CurrentVersion, img.NewVersion, img.UpdatePatch, img.UpdateMinor, img.UpdateMajor, r.checkStatus[i]))
		}
		shown = screenText(t, r)
	})
	want := []string{
		fmt.Sprintf("api 1.0.0->\"\" 1.0.1/1.1.0/2.0.0 state %d", CheckStateDone),
		// web's other updates are still listed, but none is selected.
		fmt.Sprintf("web 1.0.1->\"\" /1.1.0/2.0.0 state %d", CheckStateDone),
	}
	if !slices.Equal(rows, want) {
		t.Errorf("got rows\n%s\nwant\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
	if !strings.Contains(shown, "Saved 1 update.") || !strings.Contains(shown, "- ↑") {
		t.Errorf("the screen doesn't show the save and the updates that are left:\n%s", shown)
	}

	// So saving again saves nothing.
	onUI(r, func() {
		r.saveChanges()
		shown = screenText(t, r)
	})
	if !strings.Contains(shown, "No updates selected.") {
		t.Errorf("saving again didn't say that nothing is selected:\n%s", shown)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "services:\n  api:\n    image: " + image + ":1.0.0\n  web:\n    image: " + image + ":1.0.1\n"; string(data) != want {
		t.Errorf("compose file is\n%s\nwant\n%s", data, want)
	}
}

func TestNotVersionMessage(t *testing.T) {
	for _, tc := range []struct {
		version, want, dontWant string
	}{
		{"latest", "latest isn't a version dcum understands", "digest"},
		{"1.2.3.4", "1.2.3.4 isn't a version dcum understands", "digest"},
		// An image pinned only to a digest needs its tag, not a transform.
		{"sha256:0123", "redis is pinned to a digest without a tag", "wud.tag.transform"},
	} {
		got := NotVersionMessage(compose.ContainerImage{ImageName: "redis", CurrentVersion: tc.version})
		if !strings.Contains(got, tc.want) || strings.Contains(got, tc.dontWant) {
			t.Errorf("%s: got %q, want it to say %q and not %q", tc.version, got, tc.want, tc.dontWant)
		}
	}
}

func TestUnsavableUpdatesAreExplained(t *testing.T) {
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.app.SetRoot(r.pages, true)
	r.images = []compose.ContainerImage{
		{ServiceName: "tools", ImageName: "alpine", CurrentVersion: "3.19.0", UpdatePatch: "3.19.1", UpdateMinor: "3.21.0", SaveError: "its version comes from ${TAG}, which dcum can't change"},
		{ServiceName: "db", ImageName: "postgres", CurrentVersion: "17.2", SaveError: "its image isn't set in this file"},
	}
	r.checkStatus = map[int]CheckState{0: CheckStateDone, 1: CheckStateDone}
	r.refreshTable()
	if shown := screenText(t, r); strings.Count(shown, "can't save ↑") != 1 {
		t.Errorf("only the service with updates should show that they can't be saved:\n%s", shown)
	}

	r.selectRow(2)
	if r.dialogOpen() {
		t.Error("Enter opened a dialog for a service without updates")
	}
	r.selectRow(1)
	if r.images[0].NewVersion != "" {
		t.Errorf("Enter selected %s, which can't be saved", r.images[0].NewVersion)
	}
	shown := screenText(t, r)
	for _, want := range []string{"Can't update tools", "3.19.1, 3.21.0", "dcum can't save them: its version comes from ${TAG}"} {
		if !strings.Contains(shown, want) {
			t.Errorf("the dialog doesn't show %q:\n%s", want, shown)
		}
	}
}

func TestSharedVersionsAreSelectedAndSavedTogether(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir) // the table shows paths relative to it
	envPath := filepath.Join(dir, ".env")
	for path, content := range map[string]string{
		filepath.Join(dir, "compose.yaml"): "services:\n  ml:\n    image: team/ml:${APP}\n  server:\n    image: team/server:${APP}\n  web:\n    image: nginx:1.25.0\n",
		envPath:                            "APP=1.0.0\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	images, err := compose.NewScanner(nil).Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.app.SetRoot(r.pages, true)
	r.images = images
	r.images[1].UpdatePatch = "1.0.1" // only server has an update
	r.checkStatus = map[int]CheckState{0: CheckStateDone, 1: CheckStateDone, 2: CheckStateDone}
	// The filter keeps ml, because it can change, too. Selecting doesn't move
	// the rows.
	r.filterUpdates = true
	r.refreshTable()
	if want := []int{0, 1}; !slices.Equal(r.displayedIndices, want) {
		t.Fatalf("got rows %v, want those of ml and server", r.displayedIndices)
	}

	// Selecting it for server shows that ml changes, too.
	r.selectRow(2)
	if shown := screenText(t, r); !strings.Contains(shown, "1.0.1 (shared)") || !strings.Contains(shown, "1.0.1 (Pat)") {
		t.Errorf("the table doesn't show that both services change:\n%s", shown)
	}
	// Enter on ml deselects both.
	r.selectRow(1)
	if r.images[0].NewVersion != "" || r.images[1].NewVersion != "" {
		t.Errorf("got selections %q and %q, want none", r.images[0].NewVersion, r.images[1].NewVersion)
	}

	r.selectRow(2)
	r.saveChanges()
	if data, _ := os.ReadFile(envPath); string(data) != "APP=1.0.1\n" {
		t.Errorf(".env is %q after saving", data)
	}
	for _, img := range r.images[:2] {
		if img.CurrentVersion != "1.0.1" || img.NewVersion != "" {
			t.Errorf("%s: got version %s and selection %q after saving, want 1.0.1 and none", img.ServiceName, img.CurrentVersion, img.NewVersion)
		}
	}
}
