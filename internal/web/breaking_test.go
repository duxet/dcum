package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/duxet/dcum/internal/breaking"
	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/config"
	"github.com/duxet/dcum/internal/registry"
)

// fakeBreaking reports breaking changes for every update, except to
// versions in fail, whose checks fail.
type fakeBreaking struct {
	mu      sync.Mutex
	checked []string
	fail    map[string]bool
}

func (f *fakeBreaking) Check(ctx context.Context, req breaking.Request) (breaking.Report, error) {
	f.mu.Lock()
	f.checked = append(f.checked, req.Service+" "+req.From+" -> "+req.To)
	fail := f.fail[req.To]
	f.mu.Unlock()
	if fail {
		return breaking.Report{}, errors.New("no Anthropic credentials found")
	}
	return breaking.Report{Risk: breaking.RiskBreaking, Summary: "It breaks.", Findings: []breaking.Finding{{Change: "Removed X."}}, Model: "claude-opus-5-5"}, nil
}

func (f *fakeBreaking) Checked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.checked...)
}

// newBreakingServer returns a server that checks breaking changes in mode,
// whose first update check has finished.
func newBreakingServer(t *testing.T, mode string, fb *fakeBreaking) (*Server, *httptest.Server) {
	t.Helper()
	cfg := &config.Config{AutoSelectMax: "major"}
	cfg.BreakingChanges.Mode = mode
	checker := &fakeChecker{results: map[string]registry.UpdateCandidates{
		"nginx:1.25.0":    {Patch: "1.25.5", Major: "2.0.0"},
		"postgres:16.4":   {Major: "17.2"},
		"redis:7.2.4":     {},
		"busybox:1.36.0":  {Patch: "1.36.1"},
		"traefik:v2.10.4": {Minor: "v2.11.0"},
	}}
	images := []compose.ContainerImage{
		{ServiceName: "web", ImageName: "nginx", CurrentVersion: "1.25.0", FilePath: "/srv/compose.yaml"},
		{ServiceName: "db", ImageName: "postgres", CurrentVersion: "16.4", FilePath: "/srv/compose.yaml",
			Labels: map[string]string{"dcum.autoselect.max": "minor"}},
	}
	s := NewServer(cfg, Options{Root: "/srv", Images: images, Checker: checker, Breaking: fb})
	s.mu.Lock()
	s.startCheck(false, true)
	s.mu.Unlock()
	waitIdle(t, s)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts
}

// waitForBreaking waits until the breaking-change check of service has the
// given status.
func waitForBreaking(t *testing.T, s *Server, service, status string) imageState {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		img := findImage(t, s.snapshot(), service)
		if img.Breaking != nil && img.Breaking.Status == status {
			return img
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: breaking-change check didn't get to %s, got %+v", service, status, img.Breaking)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestBreakingManual(t *testing.T) {
	fb := &fakeBreaking{fail: map[string]bool{"2.0.0": true}}
	s, ts := newBreakingServer(t, config.BreakingChangesManual, fb)

	st := s.snapshot()
	if st.BreakingMode != "manual" {
		t.Errorf("got mode %q, want manual", st.BreakingMode)
	}
	if web := findImage(t, st, "web"); web.Breaking == nil || web.Breaking.Status != "not-checked" {
		t.Errorf("web: got %+v, want a selected update that isn't checked", web.Breaking)
	}
	if db := findImage(t, st, "db"); db.Breaking != nil {
		t.Errorf("db: got %+v, want no check without a selected update", db.Breaking)
	}
	if code, body := do(t, ts, http.MethodPost, "/api/images/1/breaking", ""); code != http.StatusConflict {
		t.Errorf("checking db without a selection: got %d %s, want 409", code, body)
	}

	if code, body := do(t, ts, http.MethodPost, "/api/images/0/breaking", ""); code != http.StatusAccepted {
		t.Fatalf("checking web: got %d %s, want 202", code, body)
	}
	web := waitForBreaking(t, s, "web", "done")
	if web.Breaking.Report == nil || web.Breaking.Risk != breaking.RiskBreaking || web.Breaking.Summary != "It breaks." {
		t.Errorf("web: got %+v, want the report", web.Breaking)
	}

	// Another version has its own check, which fails, then runs again.
	if code, _ := do(t, ts, http.MethodPut, "/api/images/0", `{"selected":"2.0.0"}`); code != http.StatusNoContent {
		t.Fatalf("selecting 2.0.0: got %d", code)
	}
	if findImage(t, s.snapshot(), "web").Breaking.Status != "not-checked" {
		t.Error("expected a new selection not to be checked in manual mode")
	}
	do(t, ts, http.MethodPost, "/api/images/0/breaking", "")
	failed := waitForBreaking(t, s, "web", "failed")
	if !strings.Contains(failed.Breaking.Error, "credentials") {
		t.Errorf("got error %q, want the checker's", failed.Breaking.Error)
	}
	do(t, ts, http.MethodPost, "/api/images/0/breaking", "")
	waitForBreaking(t, s, "web", "failed")
	if got := fb.Checked(); len(got) != 3 || got[0] != "web 1.25.0 -> 1.25.5" || got[2] != "web 1.25.0 -> 2.0.0" {
		t.Errorf("got checks %q, want 1.25.5 once and 2.0.0 twice", got)
	}

	// Going back to a checked version shows its report without checking again.
	do(t, ts, http.MethodPut, "/api/images/0", `{"selected":"1.25.5"}`)
	if findImage(t, s.snapshot(), "web").Breaking.Status != "done" || len(fb.Checked()) != 3 {
		t.Error("expected the report of 1.25.5 again, without a new check")
	}
}

func TestBreakingAuto(t *testing.T) {
	fb := &fakeBreaking{}
	s, ts := newBreakingServer(t, config.BreakingChangesAuto, fb)

	// The selected update is checked without asking.
	waitForBreaking(t, s, "web", "done")

	// So is a new selection, after a moment.
	if code, _ := do(t, ts, http.MethodPut, "/api/images/1", `{"selected":"17.2"}`); code != http.StatusNoContent {
		t.Fatal("selecting 17.2 failed")
	}
	waitForBreaking(t, s, "db", "done")
	if got := fb.Checked(); len(got) != 2 || got[1] != "db 16.4 -> 17.2" {
		t.Errorf("got checks %q, want web and then db", got)
	}
}

func TestBreakingDisabled(t *testing.T) {
	s, ts := newBreakingServer(t, config.BreakingChangesDisabled, &fakeBreaking{})
	st := s.snapshot()
	if st.BreakingMode != "" || findImage(t, st, "web").Breaking != nil {
		t.Errorf("got mode %q and check %+v, want neither", st.BreakingMode, findImage(t, st, "web").Breaking)
	}
	if code, body := do(t, ts, http.MethodPost, "/api/images/0/breaking", ""); code != http.StatusNotFound || !strings.Contains(body, "breaking_changes.mode") {
		t.Errorf("got %d %s, want 404 that says how to turn checks on", code, body)
	}
}

func TestBreakingChecksAgainAfterRefresh(t *testing.T) {
	fb := &fakeBreaking{}
	s, ts := newBreakingServer(t, config.BreakingChangesManual, fb)
	s.rescan = func() ([]compose.ContainerImage, []error, error) {
		return []compose.ContainerImage{{ServiceName: "web", ImageName: "nginx", CurrentVersion: "1.25.0", FilePath: "/srv/compose.yaml",
			Labels: map[string]string{"wud.link.changelog": "https://nginx.org/en/CHANGES"}}}, nil, nil
	}
	do(t, ts, http.MethodPost, "/api/images/0/breaking", "")
	waitForBreaking(t, s, "web", "done")

	// The definition may have changed, so the old report isn't shown.
	do(t, ts, http.MethodPost, "/api/check", "")
	waitIdle(t, s)
	waitForBreaking(t, s, "web", "not-checked")
	do(t, ts, http.MethodPost, "/api/images/0/breaking", "")
	waitForBreaking(t, s, "web", "done")
	if got := fb.Checked(); len(got) != 2 {
		t.Errorf("got checks %q, want web checked again", got)
	}
}
