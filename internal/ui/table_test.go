package ui

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/config"
	"github.com/gdamore/tcell/v2"
)

// newVersionColumn is the column of the table with the selected versions.
const newVersionColumn = 4

func TestCycleVersion(t *testing.T) {
	for _, tc := range []struct {
		name                string
		patch, minor, major string
		selected            string   // before the first cycle
		want                []string // after each cycle
	}{
		{"all levels", "1.0.1", "1.1.0", "2.0.0", "", []string{"1.0.1", "1.1.0", "2.0.0", "", "1.0.1"}},
		{"no patch", "", "1.1.0", "2.0.0", "", []string{"1.1.0", "2.0.0", "", "1.1.0"}},
		{"no minor", "1.0.1", "", "2.0.0", "", []string{"1.0.1", "2.0.0", ""}},
		{"no major", "1.0.1", "1.1.0", "", "", []string{"1.0.1", "1.1.0", ""}},
		{"only patch", "1.0.1", "", "", "", []string{"1.0.1", "", "1.0.1"}},
		{"only minor", "", "1.1.0", "", "", []string{"1.1.0", "", "1.1.0"}},
		{"only major", "", "", "2.0.0", "", []string{"2.0.0", "", "2.0.0"}},
		{"no updates", "", "", "", "", []string{"", ""}},
		{"selected automatically", "1.0.1", "1.1.0", "2.0.0", "1.1.0", []string{"2.0.0", ""}},
		{"no longer available", "1.0.1", "1.1.0", "2.0.0", "1.0.9", []string{"", "1.0.1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRoot(&config.Config{AutoSelectMax: "major"})
			r.images = []compose.ContainerImage{{
				CurrentVersion: "1.0.0", NewVersion: tc.selected,
				UpdatePatch: tc.patch, UpdateMinor: tc.minor, UpdateMajor: tc.major,
			}}
			var got []string
			for range tc.want {
				r.cycleVersion(0)
				got = append(got, r.images[0].NewVersion)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTruncateVersion(t *testing.T) {
	hex := strings.Repeat("0123456789abcdef", 4)
	for _, tc := range []struct{ version, want string }{
		{"1.25.0", "1.25.0"},
		{"", ""},
		{"sha256:" + hex, "sha256:01234567"},
		{"sha256:01234567", "sha256:01234567"},
		{"sha256:0123", "sha256:0123"},
		{hex, "01234567"},
		{strings.ToUpper(hex), "01234567"},
		// Long tags that aren't digests stay as they are.
		{hex[:63], hex[:63]},
		{hex[:63] + "g", hex[:63] + "g"},
	} {
		if got := truncateVersion(tc.version); got != tc.want {
			t.Errorf("truncateVersion(%q) = %q, want %q", tc.version, got, tc.want)
		}
	}
}

func TestTableShowsNewVersions(t *testing.T) {
	img := func(selected, patch, minor, major string) compose.ContainerImage {
		return compose.ContainerImage{
			ServiceName: "web", ImageName: "nginx", CurrentVersion: "1.0.0", NewVersion: selected,
			UpdatePatch: patch, UpdateMinor: minor, UpdateMajor: major,
		}
	}
	// ↑ says that there are higher updates than the selected one, and ↓ that
	// there are lower ones.
	for _, tc := range []struct {
		name  string
		state CheckState
		image compose.ContainerImage
		want  string
		color tcell.Color
	}{
		{"not checked yet", CheckStatePending, img("", "", "", ""), "waiting...", tcell.ColorGray},
		{"being checked", CheckStateChecking, img("", "", "", ""), "checking...", tcell.ColorYellow},
		{"no updates", CheckStateDone, img("", "", "", ""), "-", tcell.ColorGray},
		{"updates, none selected", CheckStateDone, img("", "", "", "2.0.0"), "- ↑", tcell.ColorGray},
		{"only patch", CheckStateDone, img("1.0.1", "1.0.1", "", ""), "1.0.1 (Pat)", tcell.ColorGreen},
		{"patch of several", CheckStateDone, img("1.0.1", "1.0.1", "1.1.0", ""), "1.0.1 (Pat) ↑", tcell.ColorGreen},
		{"only minor", CheckStateDone, img("1.1.0", "", "1.1.0", ""), "1.1.0 (Min)", tcell.ColorYellow},
		{"minor of all", CheckStateDone, img("1.1.0", "1.0.1", "1.1.0", "2.0.0"), "1.1.0 (Min) ↑ ↓", tcell.ColorYellow},
		{"minor and patch", CheckStateDone, img("1.1.0", "1.0.1", "1.1.0", ""), "1.1.0 (Min) ↓", tcell.ColorYellow},
		{"only major", CheckStateDone, img("2.0.0", "", "", "2.0.0"), "2.0.0 (Maj)", tcell.ColorRed},
		{"major of several", CheckStateDone, img("2.0.0", "1.0.1", "", "2.0.0"), "2.0.0 (Maj) ↓", tcell.ColorRed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRoot(&config.Config{AutoSelectMax: "major"})
			r.images = []compose.ContainerImage{tc.image}
			r.checkStatus[0] = tc.state
			r.refreshTable()

			cell := r.table.GetCell(1, newVersionColumn)
			if cell.Text != tc.want {
				t.Errorf("got %q, want %q", cell.Text, tc.want)
			}
			if color, _, _ := cell.Style.Decompose(); color != tc.color {
				t.Errorf("got color %v, want %v", color, tc.color)
			}
		})
	}
}

func TestTableShowsContainersIfConfigured(t *testing.T) {
	cfg := &config.Config{AutoSelectMax: "major"}
	images := []compose.ContainerImage{{ServiceName: "web", ContainerName: "my-nginx", ImageName: "nginx", CurrentVersion: "1.25.0"}}

	r := NewRoot(cfg)
	r.images = images
	r.refreshTable()
	if shown := screenText(t, r); strings.Contains(shown, "Container") || strings.Contains(shown, "my-nginx") {
		t.Errorf("the table shows container names, which are off:\n%s", shown)
	}

	cfg.UI.ShowContainer = true
	r = NewRoot(cfg)
	r.images = images
	r.refreshTable()
	if shown := screenText(t, r); !strings.Contains(shown, "Container") || !strings.Contains(shown, "my-nginx") {
		t.Errorf("the table doesn't show container names:\n%s", shown)
	}
}

func TestSelectingARowOfTheFilteredTable(t *testing.T) {
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.images = []compose.ContainerImage{
		{ServiceName: "api", CurrentVersion: "1.0.0"},
		{ServiceName: "db", CurrentVersion: "16.4", UpdateMajor: "17.2"},
		{ServiceName: "tools", CurrentVersion: "3.19.0"},
		{ServiceName: "web", CurrentVersion: "1.25.0", UpdatePatch: "1.25.5"},
	}
	for i := range r.images {
		r.checkStatus[i] = CheckStateDone
	}
	r.filterUpdates = true
	r.refreshTable()

	// Only db and web have updates, so web is in the second row.
	if rows := r.table.GetRowCount(); rows != 3 {
		t.Fatalf("got %d rows, want the header, db and web", rows)
	}
	r.selectRow(2)
	// The header and rows that don't exist select nothing.
	r.selectRow(0)
	r.selectRow(3)

	var got []string
	for _, img := range r.images {
		got = append(got, img.ServiceName+"="+img.NewVersion)
	}
	if want := []string{"api=", "db=", "tools=", "web=1.25.5"}; !slices.Equal(got, want) {
		t.Errorf("got selected versions %q, want %q", got, want)
	}
	if text := r.table.GetCell(2, newVersionColumn).Text; text != "1.25.5 (Pat)" {
		t.Errorf("the row of web shows %q, want 1.25.5 (Pat)", text)
	}
}

func TestPathsAreRelativeToTheWorkingDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	wd, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	inside, outside := filepath.Join("stack", "compose.yaml"), filepath.Join(filepath.Dir(wd), "other", "compose.yaml")
	message := "can't read " + filepath.Join(wd, inside) + " and " + outside
	if got, want := relativePaths(message), "can't read "+inside+" and "+outside; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.images = []compose.ContainerImage{{ServiceName: "web", FilePath: filepath.Join(wd, inside)}}
	r.refreshTable()
	if got := r.table.GetCell(1, 0).Text; got != inside {
		t.Errorf("the table shows %q, want %q", got, inside)
	}
}
