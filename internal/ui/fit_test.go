package ui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/config"
	"github.com/rivo/tview"
)

// longNamesRoot returns a Root that shows a selected update and, from a
// compose file in a subdirectory, an image with a long name whose check
// failed.
func longNamesRoot(t *testing.T, showContainer bool) *Root {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{AutoSelectMax: "major"}
	cfg.UI.ShowContainer = showContainer
	r := NewRoot(cfg)
	r.app.SetRoot(r.pages, true)
	r.images = []compose.ContainerImage{
		{FilePath: filepath.Join(wd, "docker-compose.yml"), ServiceName: "web", ContainerName: "web-1", ImageName: "nginx", CurrentVersion: "1.25.0", UpdatePatch: "1.25.5", NewVersion: "1.25.5"},
		{FilePath: filepath.Join(wd, "examples", "missing-image", "docker-compose.yml"), ServiceName: "missing", ContainerName: "dcum-example-missing-1", ImageName: "ghcr.io/dcum-example/does-not-exist", CurrentVersion: "1.0.0"},
	}
	r.checkStatus[0] = CheckStateDone
	r.checkStatus[1] = CheckStateFailed
	r.checkErrors[1] = "MANIFEST_UNKNOWN: manifest unknown"
	r.refreshTable()
	return r
}

func TestTableFitsEightyColumns(t *testing.T) {
	for _, showContainer := range []bool{false, true} {
		name := "without Container"
		if showContainer {
			name = "with Container"
		}
		t.Run(name, func(t *testing.T) {
			shown := screenTextSized(t, longNamesRoot(t, showContainer), 80, 24)
			// The New v column, and what's left of the long path and image name.
			for _, want := range []string{"New v", "1.25.5 (Pat)", "check failed", "missing-image" + string(filepath.Separator), "does-not-exist"} {
				if !strings.Contains(shown, want) {
					t.Errorf("the screen doesn't show %q:\n%s", want, shown)
				}
			}
			if top, _, _ := strings.Cut(shown, "\n"); !strings.HasSuffix(strings.TrimRight(top, " "), "┐") {
				t.Errorf("the table is cut off on the right:\n%s", shown)
			}
		})
	}
}

func TestTableFitsAgainWhenResized(t *testing.T) {
	r := longNamesRoot(t, false)
	path := filepath.Join("examples", "missing-image", "docker-compose.yml")
	image := "ghcr.io/dcum-example/does-not-exist"
	for _, width := range []int{140, 80, 140} {
		shown := screenTextSized(t, r, width, 24)
		if full := strings.Contains(shown, path) && strings.Contains(shown, image); full != (width == 140) {
			t.Errorf("at %d columns, the full path and image name are shown: %v, want %v:\n%s", width, full, !full, shown)
		}
		if !strings.Contains(shown, "check failed") {
			t.Errorf("at %d columns, the screen doesn't show the failed check:\n%s", width, shown)
		}
	}
}

func TestPathVariants(t *testing.T) {
	p := filepath.FromSlash
	tests := []struct {
		path string
		want []string
	}{
		{"docker-compose.yml", []string{"docker-compose.yml"}},
		{p("web/compose.yaml"), []string{p("web/compose.yaml"), p("web/")}},
		{p("stacks/media/jellyfin/compose.yaml"), []string{
			p("stacks/media/jellyfin/compose.yaml"),
			p("stacks/media/jellyfin/"),
			p("…/media/jellyfin/"),
			p("…/jellyfin/"),
			p("jellyfin/"),
		}},
	}
	for _, tt := range tests {
		if got := pathVariants(tt.path); !slices.Equal(got, tt.want) {
			t.Errorf("pathVariants(%q) = %q, want %q", tt.path, got, tt.want)
		}
	}
}

func TestImageVariants(t *testing.T) {
	tests := []struct {
		image string
		want  []string
	}{
		{"nginx", []string{"nginx"}},
		{"ghcr.io/dcum-example/does-not-exist", []string{
			"ghcr.io/dcum-example/does-not-exist",
			"…/dcum-example/does-not-exist",
			"…/does-not-exist",
			"does-not-exist",
		}},
	}
	for _, tt := range tests {
		if got := imageVariants(tt.image); !slices.Equal(got, tt.want) {
			t.Errorf("imageVariants(%q) = %q, want %q", tt.image, got, tt.want)
		}
	}
}

func TestTextWidthMatchesTview(t *testing.T) {
	var ascii strings.Builder
	for c := byte(' '); c <= '~'; c++ {
		ascii.WriteByte(c)
	}
	texts := []string{
		"", ascii.String(), strings.ReplaceAll(ascii.String(), "[", ""),
		"1.25.5 (Pat) ↑", "…/does-not-exist", "…", "[red]web", "[old]/docker-compose.yml", "café", "a\tb",
	}
	for _, text := range texts {
		if got, want := textWidth(text), tview.TaggedStringWidth(text); got != want {
			t.Errorf("textWidth(%q) = %d, tview says %d", text, got, want)
		}
	}
}
