package breaking

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/duxet/dcum/internal/compose"
)

// countingChecker records the updates it checks, and fails those to fail.
type countingChecker struct {
	mu      sync.Mutex
	checked []string
	fail    string // the version whose checks fail
	release chan struct{}
}

func (c *countingChecker) Check(ctx context.Context, req Request) (Report, error) {
	if c.release != nil {
		<-c.release
	}
	c.mu.Lock()
	c.checked = append(c.checked, req.To)
	c.mu.Unlock()
	if req.To == c.fail {
		return Report{}, errors.New("no credentials")
	}
	return Report{Risk: RiskReview, Summary: "checked " + req.To}, nil
}

func (c *countingChecker) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.checked)
}

// waitFor waits for a change and returns the result of img.
func waitFor(t *testing.T, tr *Tracker, changes chan struct{}, img compose.ContainerImage) Result {
	t.Helper()
	select {
	case <-changes:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a change")
	}
	return tr.Result(img)
}

func TestTrackerStart(t *testing.T) {
	checker := &countingChecker{fail: "3.0", release: make(chan struct{})}
	changes := make(chan struct{}, 10)
	tr := NewTracker(checker, func() { changes <- struct{}{} })
	img := compose.ContainerImage{FilePath: "/srv/compose.yaml", ServiceName: "db", ImageName: "postgres", CurrentVersion: "1.0", NewVersion: "2.0"}

	if tr.Start(compose.ContainerImage{ServiceName: "db", CurrentVersion: "1.0"}) {
		t.Error("expected no check without a selected update")
	}
	if !tr.Start(img) {
		t.Fatal("expected the check to start")
	}
	if tr.Result(img).Status != StatusChecking || tr.Start(img) {
		t.Error("expected the update to be checking, and not to be checked twice")
	}
	close(checker.release)
	if r := waitFor(t, tr, changes, img); r.Status != StatusDone || r.Report.Summary != "checked 2.0" {
		t.Errorf("expected the report, got %+v", r)
	}
	if tr.Start(img) {
		t.Error("expected a checked update not to be checked again")
	}

	failing := img
	failing.NewVersion = "3.0"
	tr.Start(failing)
	if r := waitFor(t, tr, changes, failing); r.Status != StatusFailed || r.Err != "no credentials" {
		t.Errorf("expected the failure, got %+v", r)
	}
	if tr.Result(img).Status != StatusDone {
		t.Error("expected the result of the other version to stay")
	}
	tr.Forget(failing)
	if tr.Result(failing).Status != StatusNotChecked || !tr.Start(failing) {
		t.Error("expected a forgotten update to be checked again")
	}
	waitFor(t, tr, changes, failing)
}

func TestTrackerSchedule(t *testing.T) {
	checker := &countingChecker{}
	changes := make(chan struct{}, 10)
	tr := NewTracker(checker, func() { changes <- struct{}{} })
	img := compose.ContainerImage{FilePath: "/srv/compose.yaml", ServiceName: "db", CurrentVersion: "1.0"}

	// Cycling through the versions only checks the last one.
	for _, v := range []string{"1.1", "1.5", "2.0"} {
		img.NewVersion = v
		tr.Schedule(img, 50*time.Millisecond)
	}
	waitFor(t, tr, changes, img) // the check started
	if r := waitFor(t, tr, changes, img); r.Status != StatusDone {
		t.Errorf("expected 2.0 to be checked, got %+v", r)
	}
	if checker.count() != 1 || checker.checked[0] != "2.0" {
		t.Errorf("expected only 2.0 to be checked, got %q", checker.checked)
	}

	// Going back to keeping the current version cancels a scheduled check.
	img.NewVersion = "1.5"
	tr.Schedule(img, 50*time.Millisecond)
	img.NewVersion = ""
	tr.Schedule(img, 50*time.Millisecond)
	time.Sleep(150 * time.Millisecond)
	if checker.count() != 1 {
		t.Errorf("expected no more checks, got %q", checker.checked)
	}
}

func TestTrackerReset(t *testing.T) {
	checker := &countingChecker{release: make(chan struct{}, 10)}
	changes := make(chan struct{}, 10)
	tr := NewTracker(checker, func() { changes <- struct{}{} })
	done := compose.ContainerImage{FilePath: "/srv/compose.yaml", ServiceName: "db", CurrentVersion: "1.0", NewVersion: "2.0"}
	running, scheduled := done, done
	running.ServiceName, scheduled.ServiceName = "web", "cache"

	tr.Start(done)
	checker.release <- struct{}{}
	waitFor(t, tr, changes, done)
	tr.Start(running)
	tr.Schedule(scheduled, 50*time.Millisecond)

	tr.Reset()
	if got := tr.Result(done).Status; got != StatusNotChecked {
		t.Errorf("expected the finished check to be dropped, got status %d", got)
	}
	if got := tr.Result(running).Status; got != StatusChecking {
		t.Errorf("expected the running check to go on, got status %d", got)
	}
	time.Sleep(150 * time.Millisecond)
	if got := tr.Result(scheduled).Status; got != StatusNotChecked {
		t.Errorf("expected the scheduled check to be canceled, got status %d", got)
	}
	checker.release <- struct{}{}
	if r := waitFor(t, tr, changes, running); r.Status != StatusDone {
		t.Errorf("expected the running check to end, got %+v", r)
	}
}
