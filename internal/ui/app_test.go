package ui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/duxet/dcum/internal/registry"
	"github.com/gdamore/tcell/v2"
)

// runApp runs the application of r on a simulated screen until the test
// ends. Use onUI to look at or change r while it runs.
func runApp(t *testing.T, r *Root) {
	t.Helper()
	r.app.SetScreen(tcell.NewSimulationScreen("UTF-8"))
	r.app.SetRoot(r.pages, true)
	done := make(chan error, 1)
	go func() { done <- r.app.Run() }()
	t.Cleanup(func() {
		r.app.Stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

// onUI runs f on the application's goroutine and waits until it's done.
func onUI(r *Root, f func()) {
	done := make(chan struct{})
	r.app.QueueUpdateDraw(func() {
		defer close(done)
		f()
	})
	<-done
}

// waitForCheck waits until the update check of r has finished and its
// results are in.
func waitForCheck(t *testing.T, r *Root) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		r.checkingMu.Lock()
		checking := r.isChecking
		r.checkingMu.Unlock()
		if !checking {
			onUI(r, func() {}) // the check queues its results before it ends
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the update check didn't finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// testRegistry serves the given tags of team/app and returns the image's
// name, and a checker that caches nothing and uses no Docker credentials.
func testRegistry(t *testing.T, tags ...string) (string, *registry.Checker) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
		case "/v2/team/app/tags/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "team/app", "tags": tags})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	return strings.TrimPrefix(srv.URL, "http://") + "/team/app", registry.NewChecker(0)
}
