package ui

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"

	"github.com/duxet/dcum/internal/changelog"
)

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
	link, err := changelog.URL(img)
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
