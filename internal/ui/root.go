package ui

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/config"
	"github.com/duxet/dcum/internal/registry"
	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// CheckState represents the status of an update check.
type CheckState int

const (
	CheckStatePending CheckState = iota
	CheckStateChecking
	CheckStateDone
	CheckStateFailed
	CheckStateNotVersion // the tag isn't a version, so it can't be checked
)

// Root represents the UI application.
type Root struct {
	app              *tview.Application
	pages            *tview.Pages // the grid, and dialogs over it
	grid             *tview.Grid
	table            *tview.Table
	progressBar      *tview.TextView
	statusBar        *tview.TextView
	images           []compose.ContainerImage
	checkStatus      map[int]CheckState // Track status of each row
	checkErrors      map[int]string     // Why the check of a row failed
	config           *config.Config
	checker          *registry.Checker
	autoSelectMax    UpdateLevel // Default for services without the dcum.autoselect.max label
	filterUpdates    bool
	lookingUp        bool              // whether saving is looking up digests
	digests          map[string]string // the digests that saving looked up
	displayedIndices []int             // Maps table row to index in images slice
	isChecking       bool
	checkingMu       sync.Mutex
	statusMessages   int // counts status bar messages, so an old one doesn't clear a newer one

	// rescan, if set, scans the compose files again on refresh.
	rescan func() ([]compose.ContainerImage, []error, error)
}

// NewRoot creates a new UI application.
func NewRoot(cfg *config.Config) *Root {
	app := tview.NewApplication()
	table := tview.NewTable().
		SetBorders(true).
		SetSelectable(true, false). // Select rows, not columns
		SetFixed(1, 1)              // Fix header row

	progressBar := tview.NewTextView().
		SetDynamicColors(true).
		SetTextAlign(tview.AlignCenter)

	statusBar := tview.NewTextView().
		SetDynamicColors(true).
		SetTextAlign(tview.AlignCenter).
		SetText("Loading...")

	grid := tview.NewGrid().
		SetColumns(0).
		SetBorders(false)

	autoSelectMax, ok := ParseUpdateLevel(cfg.AutoSelectMax)
	if !ok {
		autoSelectMax = UpdateLevelMinor
	}

	r := &Root{
		app:              app,
		pages:            tview.NewPages().AddPage(mainPage, grid, true, true),
		grid:             grid,
		table:            table,
		progressBar:      progressBar,
		statusBar:        statusBar,
		checkStatus:      make(map[int]CheckState),
		checkErrors:      make(map[int]string),
		config:           cfg,
		autoSelectMax:    autoSelectMax,
		displayedIndices: []int{},
	}
	r.setLayout(false)
	return r
}

func (r *Root) setLayout(showProgress bool) {
	r.grid.Clear()
	if showProgress {
		r.grid.SetRows(0, 1, 1)
		r.grid.AddItem(r.table, 0, 0, 1, 1, 0, 0, true)
		r.grid.AddItem(r.progressBar, 1, 0, 1, 1, 0, 0, false)
		r.grid.AddItem(r.statusBar, 2, 0, 1, 1, 0, 0, false)
	} else {
		r.grid.SetRows(0, 1)
		r.grid.AddItem(r.table, 0, 0, 1, 1, 0, 0, true)
		r.grid.AddItem(r.statusBar, 1, 0, 1, 1, 0, 0, false)
	}
	if !r.dialogOpen() {
		r.app.SetFocus(r.table)
	}
}

func (r *Root) updateProgressBar(current, total int) {
	width := 30
	if _, _, screenWidth, _ := r.progressBar.GetInnerRect(); screenWidth > 0 {
		avail := screenWidth - 45
		if avail < 10 {
			avail = 10
		} else if avail > 30 {
			avail = 30
		}
		width = avail
	}
	r.progressBar.SetText(FormatProgressBar(current, total, width))
}

// Render displays the list of container images in the table.
// Render shows images and starts checking them for updates. skipped lists
// the files and folders that couldn't be read. Refreshing calls rescan, if it
// isn't nil, to scan the compose files again.
func (r *Root) Render(images []compose.ContainerImage, skipped []error, checker *registry.Checker, rescan func() ([]compose.ContainerImage, []error, error)) error {
	r.images = images
	r.rescan = rescan
	r.checkStatus = make(map[int]CheckState)
	r.checkErrors = make(map[int]string)
	r.checker = checker

	// Initialize displayedIndices with all images
	r.displayedIndices = make([]int, len(r.images))
	for i := range r.images {
		r.displayedIndices[i] = i
	}

	r.setLayout(false)
	r.refreshTable()
	r.updateStatusBar()

	r.table.SetSelectedFunc(func(row, column int) {
		r.selectRow(row)
	})

	r.app.SetRoot(r.pages, true).EnableMouse(true)
	r.showSkipped(skipped)

	// Add 'q' to quit, 's' to save, 'r' to refresh, 'c' to open the changelog
	r.app.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if r.dialogOpen() {
			return event // the dialog handles its keys
		}
		if event.Rune() == 'q' {
			r.app.Stop()
			return nil
		}
		if event.Rune() == 's' {
			r.saveChanges()
			return nil
		}
		if event.Rune() == 'r' {
			r.refresh(checker)
			return nil
		}
		if event.Rune() == 'u' {
			r.filterUpdates = !r.filterUpdates
			r.refreshTable()
			r.updateStatusBar()
			return nil
		}
		if event.Rune() == 'c' {
			r.openChangelog()
			return nil
		}
		return event
	})

	// Start async check
	r.startCheck(checker, false)

	return r.app.Run()
}

// ImageCheckKey uniquely identifies an image version check configuration.
type ImageCheckKey struct {
	ImageName      string
	CurrentVersion string
	IncludeRegex   string
	ExcludeRegex   string
	TransformExpr  string
}

// ImageGroup groups images sharing the same ImageCheckKey.
type ImageGroup struct {
	Key     ImageCheckKey
	Indices []int
}

// ExtractCheckKey extracts the ImageCheckKey from a ContainerImage.
func ExtractCheckKey(img compose.ContainerImage) ImageCheckKey {
	key := ImageCheckKey{
		ImageName:      img.ImageName,
		CurrentVersion: img.CurrentVersion,
	}
	if img.Labels != nil {
		if val, ok := img.Labels["wud.tag.include"]; ok {
			key.IncludeRegex = val
		}
		if val, ok := img.Labels["wud.tag.exclude"]; ok {
			key.ExcludeRegex = val
		}
		if val, ok := img.Labels["wud.tag.transform"]; ok {
			key.TransformExpr = val
		}
	}
	return key
}

// GroupImages groups identical image tags so they are checked only once.
func GroupImages(images []compose.ContainerImage) []ImageGroup {
	var groups []ImageGroup
	groupMap := make(map[ImageCheckKey]int)

	for i, img := range images {
		key := ExtractCheckKey(img)
		if idx, ok := groupMap[key]; ok {
			groups[idx].Indices = append(groups[idx].Indices, i)
		} else {
			groupMap[key] = len(groups)
			groups = append(groups, ImageGroup{
				Key:     key,
				Indices: []int{i},
			})
		}
	}
	return groups
}

// startCheck checks the images for updates in the background, unless a check
// is already running. It reads the images, so it runs on the UI goroutine, or
// before the app runs; marking the check as running here means Save sees it
// right away.
func (r *Root) startCheck(checker *registry.Checker, forceRefresh bool) {
	r.checkingMu.Lock()
	defer r.checkingMu.Unlock()
	if r.isChecking || len(r.images) == 0 {
		return
	}
	r.isChecking = true
	go r.checkUpdates(checker, GroupImages(r.images), len(r.images), forceRefresh, true)
}

// checkUpdates looks up the updates of the images in groups. With
// autoSelect, each checked image gets its default update selected.
func (r *Root) checkUpdates(checker *registry.Checker, groups []ImageGroup, totalImages int, forceRefresh, autoSelect bool) {
	defer func() {
		r.checkingMu.Lock()
		r.isChecking = false
		r.checkingMu.Unlock()
	}()

	// Initialize all as pending first and show progress bar
	r.app.QueueUpdateDraw(func() {
		for i := range r.images {
			if _, ok := r.checkStatus[i]; !ok || forceRefresh {
				r.checkStatus[i] = CheckStatePending
			}
		}
		r.updateProgressBar(0, totalImages)
		r.setLayout(true)
		r.refreshTable()
	})

	var wg sync.WaitGroup
	sem := make(chan struct{}, 5) // Limit concurrency to 5
	var completedCount int32

	for _, group := range groups {
		wg.Add(1)
		go func(g ImageGroup) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			// Mark all images in this group as checking
			r.app.QueueUpdateDraw(func() {
				for _, idx := range g.Indices {
					r.checkStatus[idx] = CheckStateChecking
				}
				r.refreshTable()
			})

			candidates, err := checker.GetUpdateCandidates(
				g.Key.ImageName,
				g.Key.CurrentVersion,
				g.Key.IncludeRegex,
				g.Key.ExcludeRegex,
				g.Key.TransformExpr,
				forceRefresh,
			)

			completed := atomic.AddInt32(&completedCount, int32(len(g.Indices)))

			// Update image data in main thread safe way
			r.app.QueueUpdateDraw(func() {
				for _, idx := range g.Indices {
					if errors.Is(err, registry.ErrNotVersion) {
						r.checkStatus[idx] = CheckStateNotVersion
						delete(r.checkErrors, idx)
						continue
					}
					if err != nil {
						r.checkStatus[idx] = CheckStateFailed
						r.checkErrors[idx] = err.Error()
						continue
					}
					r.checkStatus[idx] = CheckStateDone
					delete(r.checkErrors, idx)
					r.images[idx].UpdatePatch = candidates.Patch
					r.images[idx].UpdateMinor = candidates.Minor
					r.images[idx].UpdateMajor = candidates.Major

					if autoSelect {
						AutoSelect(r.images, idx, func(i int) bool { return r.checkStatus[i] == CheckStateDone }, r.autoSelectMax)
					}
				}
				r.updateProgressBar(int(completed), totalImages)
				r.refreshTable()
			})
		}(group)
	}
	wg.Wait()

	// Short delay so 100% completion is visibly acknowledged before hiding
	time.Sleep(300 * time.Millisecond)
	r.app.QueueUpdateDraw(func() {
		r.setLayout(false)
	})
}

// refresh scans the compose files again in the background, like Refresh in
// the web UI, then checks all images for updates, ignoring cached results.
// Saving and refreshing wait for both. It runs on the UI goroutine.
func (r *Root) refresh(checker *registry.Checker) {
	r.checkingMu.Lock()
	checking := r.isChecking
	if !checking && r.rescan != nil {
		r.isChecking = true // saving and refreshing wait for the scan, too
	}
	r.checkingMu.Unlock()
	switch {
	case checking:
		r.showStatus("[yellow]Wait for the update check to finish.[-]")
	case r.rescan == nil:
		r.startCheck(checker, true)
	default:
		r.statusMessages++ // shown until the scan ends
		r.statusBar.SetText("[yellow]Scanning the compose files…[-]")
		go func() {
			images, skipped, err := r.rescan()
			r.app.QueueUpdateDraw(func() { r.scanned(checker, images, skipped, err) })
		}()
	}
}

// scanned shows what refresh found and checks the images for updates. It
// runs on the UI goroutine.
func (r *Root) scanned(checker *registry.Checker, images []compose.ContainerImage, skipped []error, err error) {
	r.updateStatusBar()
	if err == nil {
		r.images = images
		r.checkStatus = make(map[int]CheckState)
		r.checkErrors = make(map[int]string)
		r.refreshTable()
		r.showSkipped(skipped)
	}
	if err != nil || len(r.images) == 0 {
		r.checkingMu.Lock()
		r.isChecking = false
		r.checkingMu.Unlock()
		if err != nil {
			r.showError("Couldn't scan the compose files", relativePaths(err.Error()))
		}
		return
	}
	// The check is already marked as running, since refresh started.
	go r.checkUpdates(checker, GroupImages(r.images), len(r.images), true, true)
}

func (r *Root) updateStatusBar() {
	r.statusBar.SetText(" [bold]q[::-] Quit | [bold]s[::-] Save Changes | [bold]r[::-] Refresh | [bold]u[::-] Toggle Updates Only | [bold]c[::-] Changelog | [bold]Enter[::-] Cycle Version | [bold]Up/Down[::-] Navigate")
}

// lookupDigests looks up the digests that saving images needs. Tests
// replace it.
var lookupDigests = compose.LookupDigests

// lookUpDigests looks up the digests that saving the selected images needs
// in the background, so that the UI keeps working, then saves them. It runs
// on the UI goroutine.
func (r *Root) lookUpDigests() {
	images := slices.Clone(r.images)
	r.lookingUp = true
	r.statusMessages++ // shown until the lookups end
	r.statusBar.SetText("[yellow]Looking up the digests of the new versions…[-]")
	go func() {
		digests, err := lookupDigests(images)
		r.app.QueueUpdateDraw(func() {
			r.lookingUp = false
			r.updateStatusBar()
			if err != nil {
				r.showError("Nothing was saved", relativePaths(err.Error()))
				return
			}
			// Save what's selected now. If that needs other digests, it
			// looks them up again.
			r.digests = digests
			r.saveChanges()
			r.digests = nil
		})
	}()
}

func (r *Root) saveChanges() {
	// Results of a running check would overwrite the rows saved now with
	// suggestions for their old versions.
	r.checkingMu.Lock()
	checking := r.isChecking
	r.checkingMu.Unlock()
	if checking {
		r.showStatus("[yellow]Wait for the update check to finish.[-]")
		return
	}
	if r.lookingUp {
		r.showStatus("[yellow]Wait for the digests to be looked up.[-]")
		return
	}

	saved := 0
	for _, img := range r.images {
		if img.NewVersion != "" {
			saved++
		}
	}
	if saved == 0 {
		r.showStatus("[yellow]No updates selected.[-]")
		return
	}
	// Images pinned to a digest are saved with the digests of their new
	// versions, which come from their registries.
	if !compose.HasDigests(r.images, r.digests) {
		r.lookUpDigests()
		return
	}
	scanner := compose.NewScanner([]string{}) // No exclusion needed for saving
	if err := scanner.UpdateImages(r.images, r.digests); err != nil {
		title := "Nothing was saved"
		if errors.Is(err, compose.ErrPartlySaved) {
			title = "Saving failed partway"
		}
		r.showError(title, relativePaths(err.Error()))
		return
	}
	if saved == 1 {
		r.showStatus("[green]Saved 1 update.[-]")
	} else {
		r.showStatus(fmt.Sprintf("[green]Saved %d updates.[-]", saved))
	}

	var savedRows []int
	for i, img := range r.images {
		if img.NewVersion != "" {
			r.images[i].CurrentVersion = img.NewVersion
			r.images[i].NewVersion = ""
			// The updates were those of the old version.
			r.images[i].UpdatePatch, r.images[i].UpdateMinor, r.images[i].UpdateMajor = "", "", ""
			savedRows = append(savedRows, i)
		}
	}
	r.recheck(savedRows)
	r.refreshTable()
}

// recheck looks up the updates that are left for the images at indices,
// like the web UI does after saving, unless a check is already running. It
// doesn't select any of them: saving again must not apply another round of
// upgrades. It runs on the UI goroutine.
func (r *Root) recheck(indices []int) {
	r.checkingMu.Lock()
	defer r.checkingMu.Unlock()
	if r.isChecking || r.checker == nil || len(indices) == 0 {
		return
	}
	var groups []ImageGroup
	for _, g := range GroupImages(r.images) {
		g.Indices = slices.DeleteFunc(g.Indices, func(i int) bool { return !slices.Contains(indices, i) })
		if len(g.Indices) > 0 {
			groups = append(groups, g)
		}
	}
	for _, i := range indices {
		r.checkStatus[i] = CheckStatePending
	}
	r.isChecking = true
	go r.checkUpdates(r.checker, groups, len(indices), false, false)
}

// selectRow cycles the selected version of a table row, or shows why
// checking it failed or why its updates can't be saved.
func (r *Root) selectRow(row int) {
	if row <= 0 || row > len(r.displayedIndices) {
		return
	}
	idx := r.displayedIndices[row-1]
	switch r.checkStatus[idx] {
	case CheckStateFailed:
		r.showError("Couldn't check "+r.images[idx].ServiceName, r.checkErrors[idx])
		return
	case CheckStateNotVersion:
		r.showError("Can't check "+r.images[idx].ServiceName, NotVersionMessage(r.images[idx]))
		return
	}
	if img := r.images[idx]; img.SaveError != "" && hasUpdates(img) {
		r.showError("Can't update "+img.ServiceName, relativePaths(saveErrorMessage(img)))
		return
	}
	r.cycleVersion(idx)
	r.refreshTable()
}

func hasUpdates(img compose.ContainerImage) bool {
	return img.UpdatePatch != "" || img.UpdateMinor != "" || img.UpdateMajor != ""
}

// canChange reports whether the version of an image can change on save:
// because it has updates, or because one that shares its version does.
func (r *Root) canChange(index int) bool {
	return hasUpdates(r.images[index]) || slices.ContainsFunc(SharedWith(r.images, index), func(i int) bool { return hasUpdates(r.images[i]) })
}

// saveErrorMessage lists the updates of an image that dcum can't save, for
// changing it by hand, and says why it can't.
func saveErrorMessage(img compose.ContainerImage) string {
	var updates []string
	for _, version := range []string{img.UpdatePatch, img.UpdateMinor, img.UpdateMajor} {
		if version != "" {
			updates = append(updates, version)
		}
	}
	return fmt.Sprintf("Newer versions of %s: %s\n\ndcum can't save them: %s.", img.ImageName, strings.Join(updates, ", "), img.SaveError)
}

// NotVersionMessage explains why an image with a tag like latest isn't
// checked for updates.
func NotVersionMessage(img compose.ContainerImage) string {
	// Tags can't contain colons, so this is a digest, like sha256:….
	if strings.Contains(img.CurrentVersion, ":") {
		return fmt.Sprintf("%s is pinned to a digest without a tag, so dcum can't tell which version it is. Put the version tag before the digest, like %s:1.2.3@sha256:…, so that dcum can check it.", img.ImageName, img.ImageName)
	}
	return fmt.Sprintf("%s isn't a version dcum understands, like 1.2.3, so dcum can't tell which tags of %s are newer. Use a version tag, or turn this one into a version with the wud.tag.transform label.", img.CurrentVersion, img.ImageName)
}

// showSkipped lists the compose files and folders that couldn't be read, if
// any.
func (r *Root) showSkipped(skipped []error) {
	if len(skipped) == 0 {
		return
	}
	lines := make([]string, len(skipped))
	for i, err := range skipped {
		lines[i] = relativePaths(err.Error())
	}
	title := "1 file or folder couldn't be read"
	if len(skipped) > 1 {
		title = fmt.Sprintf("%d files or folders couldn't be read", len(skipped))
	}
	r.showError(title, strings.Join(lines, "\n\n"))
}

// relativePaths shortens the paths in a message to be relative to the
// current directory, like the table shows them.
func relativePaths(message string) string {
	if wd, err := filepath.Abs("."); err == nil {
		return strings.ReplaceAll(message, wd+string(filepath.Separator), "")
	}
	return message
}

// mainPage is the name of the page with the table.
const mainPage = "main"

func (r *Root) dialogOpen() bool {
	name, _ := r.pages.GetFrontPage()
	return name != mainPage
}

// showStatus shows a message in the status bar for a few seconds, then the
// key help again.
func (r *Root) showStatus(message string) {
	r.statusMessages++
	shown := r.statusMessages
	r.statusBar.SetText(message)
	time.AfterFunc(5*time.Second, func() {
		r.app.QueueUpdateDraw(func() {
			if r.statusMessages == shown {
				r.updateStatusBar()
			}
		})
	})
}

// showError shows a message in a dialog over the table until Enter or Esc is
// pressed.
func (r *Root) showError(title, message string) {
	const width = 80
	lines := len(tview.WordWrap(message, width-6)) + 2
	text := tview.NewTextView().
		SetDynamicColors(true).
		SetText(tview.Escape(message) + "\n\n[gray]Press Enter to close.[-]")
	text.SetBorder(true).
		SetTitle(" "+title+" ").
		SetBorderPadding(1, 1, 2, 2)
	text.SetDoneFunc(func(tcell.Key) {
		r.pages.RemovePage("error")
		r.app.SetFocus(r.table)
	})
	// Before the table is first drawn, setting the focus doesn't take it
	// away from the table, which would then keep getting the keys.
	r.table.Blur()
	dialog := tview.NewFlex().
		AddItem(nil, 0, 1, false).
		AddItem(tview.NewFlex().SetDirection(tview.FlexRow).
			AddItem(nil, 0, 1, false).
			AddItem(text, min(lines+4, 24), 0, true).
			AddItem(nil, 0, 1, false), width, 0, true).
		AddItem(nil, 0, 1, false)
	r.pages.AddPage("error", dialog, true, true)
	r.app.SetFocus(text)
}

func (r *Root) cycleVersion(index int) {
	img := &r.images[index]

	// Cycle: Current (empty NewVersion) -> Patch -> Minor -> Major -> Current...
	// If any candidate is missing, skip it in the cycle.

	switch img.NewVersion {
	case "":
		// Currently no update selected. Try selecting Patch, then Minor, then Major.
		if img.UpdatePatch != "" {
			img.NewVersion = img.UpdatePatch
		} else if img.UpdateMinor != "" {
			img.NewVersion = img.UpdateMinor
		} else if img.UpdateMajor != "" {
			img.NewVersion = img.UpdateMajor
		}
	case img.UpdatePatch:
		// Currently Patch selected. Try Minor, then Major, then None.
		if img.UpdateMinor != "" {
			img.NewVersion = img.UpdateMinor
		} else if img.UpdateMajor != "" {
			img.NewVersion = img.UpdateMajor
		} else {
			img.NewVersion = "" // Reset
		}
	case img.UpdateMinor:
		// Currently Minor selected. Try Major, then None.
		if img.UpdateMajor != "" {
			img.NewVersion = img.UpdateMajor
		} else {
			img.NewVersion = "" // Reset
		}
	case img.UpdateMajor:
		// Currently Major selected. Go to None.
		img.NewVersion = ""
	default:
		// Selected through another image that shares its version, reset
		img.NewVersion = ""
	}
	SelectVersion(r.images, index, img.NewVersion)
}

func (r *Root) refreshTable() {
	r.table.Clear()

	// Define columns based on config
	headers := []string{"File", "Service", "Image", "Current v", "New v"}
	if r.config.UI.ShowContainer {
		headers = append(headers, "Container")
	}

	for i, header := range headers {
		cell := tview.NewTableCell(header).
			SetTextColor(tcell.ColorYellow).
			SetSelectable(false).
			SetAlign(tview.AlignCenter).
			SetExpansion(1)

		if header == "File" {
			cell.SetExpansion(2)
		}

		r.table.SetCell(0, i, cell)
	}

	// Update displayedIndices based on filter
	r.displayedIndices = []int{}
	for i := range r.images {
		if r.filterUpdates && !r.canChange(i) {
			continue
		}
		r.displayedIndices = append(r.displayedIndices, i)
	}

	// Populate rows
	for i, idx := range r.displayedIndices {
		img := r.images[idx]
		row := i + 1
		col := 0

		// Column 0: File
		relPath := img.FilePath
		if wd, err := filepath.Abs("."); err == nil {
			if rel, err := filepath.Rel(wd, img.FilePath); err == nil {
				relPath = rel
			}
		}
		r.table.SetCell(row, col, tview.NewTableCell(relPath).SetTextColor(tcell.ColorBlue))
		col++

		// Column 1: Service
		r.table.SetCell(row, col, tview.NewTableCell(img.ServiceName).SetTextColor(tcell.ColorWhite))
		col++

		// Column 2: Image
		r.table.SetCell(row, col, tview.NewTableCell(img.ImageName).SetTextColor(tcell.ColorGreen))
		col++

		// Column 3: Current v
		r.table.SetCell(row, col, tview.NewTableCell(truncateVersion(img.CurrentVersion)).SetTextColor(tcell.ColorBlue).SetAlign(tview.AlignCenter))
		col++

		// Column 4: New v
		newVerText := img.NewVersion
		newVerColor := tcell.ColorGray

		// Add indicators
		state, ok := r.checkStatus[idx]
		if !ok || state == CheckStatePending {
			newVerText = "waiting..."
			newVerColor = tcell.ColorGray
		} else if state == CheckStateChecking {
			newVerText = "checking..."
			newVerColor = tcell.ColorYellow
		} else if state == CheckStateFailed {
			newVerText = "check failed"
			newVerColor = tcell.ColorRed
		} else if state == CheckStateNotVersion {
			newVerText = "not a version"
			newVerColor = tcell.ColorGray
		} else {
			// CheckStateDone
			if newVerText == "" {
				newVerText = "-"
				// Hint that updates exist but none is selected (e.g. a major
				// update above the level that's selected automatically)
				if hasUpdates(img) {
					if img.SaveError != "" {
						newVerText = "can't save"
					}
					newVerText += " ↑"
				}
			} else {
				isMaj := newVerText == img.UpdateMajor
				isMin := newVerText == img.UpdateMinor
				isPat := newVerText == img.UpdatePatch

				newVerText = truncateVersion(newVerText)

				if isMaj {
					newVerText += " (Maj)"
					newVerColor = tcell.ColorRed
					if img.UpdateMinor != "" || img.UpdatePatch != "" {
						newVerText += " ↓"
					}
				} else if isMin {
					newVerText += " (Min)"
					newVerColor = tcell.ColorYellow
					if img.UpdateMajor != "" {
						newVerText += " ↑"
					}
					if img.UpdatePatch != "" {
						newVerText += " ↓"
					}
				} else if isPat {
					newVerText += " (Pat)"
					newVerColor = tcell.ColorGreen
					if img.UpdateMajor != "" || img.UpdateMinor != "" {
						newVerText += " ↑"
					}
				} else {
					// Selected through another image that shares its version.
					newVerText += " (shared)"
					newVerColor = tcell.ColorWhite
				}
			}
		}
		r.table.SetCell(row, col, tview.NewTableCell(newVerText).SetTextColor(newVerColor).SetAlign(tview.AlignCenter))
		col++

		// Optional Column: Container
		if r.config.UI.ShowContainer {
			r.table.SetCell(row, col, tview.NewTableCell(img.ContainerName).SetTextColor(tcell.ColorWhite))
			col++
		}
	}
}

func truncateVersion(v string) string {
	if strings.HasPrefix(v, "sha256:") {
		if len(v) > 7+8 {
			return v[:15]
		}
		return v
	}
	// If it's a 64 character hex string
	if len(v) == 64 {
		isHex := true
		for _, c := range v {
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				isHex = false
				break
			}
		}
		if isHex {
			return v[:8]
		}
	}
	return v
}
