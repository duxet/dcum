package ui

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/duxet/dcum/internal/breaking"
	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/config"
	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// fakeBreaking reports a breaking change in every update, and fails once
// for each version in fail.
type fakeBreaking struct {
	mu      sync.Mutex
	checked []string
	fail    map[string]bool
}

func (f *fakeBreaking) Check(ctx context.Context, req breaking.Request) (breaking.Report, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checked = append(f.checked, req.Service+" "+req.To)
	if f.fail[req.To] {
		delete(f.fail, req.To)
		return breaking.Report{}, errors.New("no Anthropic credentials found")
	}
	return breaking.Report{
		Risk:    breaking.RiskBreaking,
		Summary: "The data directory needs pg_upgrade.",
		Findings: []breaking.Finding{{
			Change: "17.0 changed the data format.",
			Impact: "db keeps its data in the pgdata volume.",
			Action: "Dump the database before upgrading.",
			Source: "https://www.postgresql.org/docs/17/release-17.html",
		}},
		Model: "claude-opus-5-5", InputTokens: 12000, OutputTokens: 900,
	}, nil
}

func (f *fakeBreaking) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.checked)
}

func breakingRoot(t *testing.T, mode string, fb *fakeBreaking) *Root {
	t.Helper()
	cfg := &config.Config{AutoSelectMax: "major"}
	cfg.BreakingChanges.Mode = mode
	r := NewRoot(cfg)
	r.EnableBreakingChecks(fb)
	r.images = []compose.ContainerImage{
		{ServiceName: "db", ImageName: "postgres", CurrentVersion: "16.4", UpdateMajor: "17.2", NewVersion: "17.2", FilePath: "/srv/compose.yaml"},
		{ServiceName: "web", ImageName: "nginx", CurrentVersion: "1.25.0", UpdatePatch: "1.25.5", FilePath: "/srv/compose.yaml"},
	}
	r.checkStatus = map[int]CheckState{0: CheckStateDone, 1: CheckStateDone}
	runApp(t, r)
	onUI(r, func() {
		r.refreshTable()
		r.updateStatusBar()
	})
	return r
}

// shownWhen waits until the screen shows want, and returns it.
func shownWhen(t *testing.T, r *Root, want string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var shown string
		onUI(r, func() { shown = screenText(t, r) })
		if strings.Contains(shown, want) {
			return shown
		}
		if time.Now().After(deadline) {
			t.Fatalf("the screen doesn't show %q:\n%s", want, shown)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func pressB(r *Root, row int) {
	onUI(r, func() {
		r.table.Select(row, 0)
		r.handleKey(tcell.NewEventKey(tcell.KeyRune, 'b', tcell.ModNone))
	})
}

func closeDialog(r *Root) {
	onUI(r, func() {
		r.pages.InputHandler()(tcell.NewEventKey(tcell.KeyEnter, 0, tcell.ModNone), func(tview.Primitive) {})
	})
}

func TestBreakingChangesManual(t *testing.T) {
	fb := &fakeBreaking{fail: map[string]bool{"17.2": true}}
	r := breakingRoot(t, config.BreakingChangesManual, fb)

	shown := shownWhen(t, r, "b to check")
	if header := strings.Split(shown, "\n")[1]; !strings.Contains(header, "Changes") || !strings.Contains(shown, "b Breaking Changes") {
		t.Errorf("expected the column, the hint and the key:\n%s", shown)
	}

	// The first check fails and says why, and b checks again.
	pressB(r, 1)
	shownWhen(t, r, "check failed")
	pressB(r, 1)
	shownWhen(t, r, "no Anthropic credentials found")
	closeDialog(r)
	shownWhen(t, r, "b to check")
	pressB(r, 1)
	shown = shownWhen(t, r, "✗ breaking (1)")

	pressB(r, 1)
	shown = shownWhen(t, r, "db 16.4 → 17.2")
	for _, want := range []string{"✗ Breaking. The data directory needs pg_upgrade.", "Affects: db keeps its data", "To do: Dump the database", "claude-opus-5-5"} {
		if !strings.Contains(shown, want) {
			t.Errorf("the report doesn't show %q:\n%s", want, shown)
		}
	}
	closeDialog(r)

	// web has no update selected.
	pressB(r, 2)
	shownWhen(t, r, "Select an update with Enter first.")
	if fb.count() != 2 {
		t.Errorf("expected 2 checks, got %q", fb.checked)
	}
}

func TestBreakingChangesAuto(t *testing.T) {
	fb := &fakeBreaking{}
	r := breakingRoot(t, config.BreakingChangesAuto, fb)

	// Selecting an update checks it after a moment.
	onUI(r, func() { r.selectRow(2) })
	shownWhen(t, r, "✗ breaking (1)")
	if fb.count() != 1 || fb.checked[0] != "web 1.25.5" {
		t.Errorf("expected web 1.25.5 to be checked, got %q", fb.checked)
	}
}

func TestBreakingChangesDisabled(t *testing.T) {
	r := breakingRoot(t, config.BreakingChangesDisabled, &fakeBreaking{})
	shown := shownWhen(t, r, "Service")
	if header := strings.Split(shown, "\n")[1]; strings.Contains(header, "Changes") || strings.Contains(shown, "Breaking") {
		t.Errorf("expected no breaking-change column or key:\n%s", shown)
	}
	pressB(r, 1)
	shownWhen(t, r, "Checking for breaking changes is off.")
}

func TestHandleKeyOpensTheChangelog(t *testing.T) {
	opened := fakeBrowser(t, nil)
	r := changelogApp(t)
	onUI(r, func() { r.handleKey(tcell.NewEventKey(tcell.KeyRune, 'c', tcell.ModNone)) })
	select {
	case link := <-opened:
		if link != "https://example.com/web/1.0.1" {
			t.Errorf("opened %q, want the changelog of web 1.0.1", link)
		}
	case <-time.After(5 * time.Second):
		t.Error("c didn't open the changelog")
	}
}

func TestBreakingChecksAgainAfterRefresh(t *testing.T) {
	image, checker := testRegistry(t, "1.0.0", "1.0.1")
	cfg := &config.Config{AutoSelectMax: "major"}
	cfg.BreakingChanges.Mode = config.BreakingChangesManual
	r := NewRoot(cfg)
	r.EnableBreakingChecks(&fakeBreaking{})
	r.rescan = func() ([]compose.ContainerImage, []error, error) {
		return []compose.ContainerImage{{ServiceName: "web", ImageName: image, CurrentVersion: "1.0.0", FilePath: "/srv/compose.yaml"}}, nil, nil
	}
	r.images, _, _ = r.rescan()
	runApp(t, r)
	onUI(r, func() { r.startCheck(checker, false) })
	waitForCheck(t, r)
	pressB(r, 1)
	shownWhen(t, r, "✗ breaking (1)")

	// The definition may have changed, so the old report isn't shown.
	onUI(r, func() { r.refresh(checker) })
	waitForCheck(t, r)
	if shown := shownWhen(t, r, "b to check"); strings.Contains(shown, "✗ breaking") {
		t.Errorf("the screen still shows the old report:\n%s", shown)
	}
}
