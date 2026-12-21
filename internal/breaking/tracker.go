package breaking

import (
	"context"
	"sync"
	"time"

	"github.com/duxet/dcum/internal/compose"
)

// Status is how far the check of an update got.
type Status int

const (
	StatusNotChecked Status = iota
	StatusChecking
	StatusDone
	StatusFailed
)

// Result is the state of the check of an update.
type Result struct {
	Status Status
	Report Report // when Status is StatusDone
	Err    string // why it failed, when Status is StatusFailed
}

// Key identifies an update of a service.
type Key struct {
	File, Service, From, To string
}

// KeyFor returns the key of the selected update of img.
func KeyFor(img compose.ContainerImage) Key {
	return Key{File: img.FilePath, Service: img.ServiceName, From: img.CurrentVersion, To: img.NewVersion}
}

// Checker checks an update. *Analyzer implements it.
type Checker interface {
	Check(ctx context.Context, req Request) (Report, error)
}

// Limits of the checks a tracker runs.
const (
	maxConcurrentChecks = 2
	checkTimeout        = 10 * time.Minute
)

// Tracker runs checks in the background and keeps their results, so that a
// UI can show them. Its methods are safe to call from any goroutine, with
// the UI's own locks held: it calls onChange only from its own goroutines,
// without holding a lock.
type Tracker struct {
	checker  Checker
	onChange func()
	sem      chan struct{}

	mu      sync.Mutex
	results map[Key]Result
	pending map[[2]string]*time.Timer // checks Schedule waits to start, by file and service
}

// NewTracker returns a tracker that checks updates with checker and calls
// onChange when a check ends, or when a scheduled check starts.
func NewTracker(checker Checker, onChange func()) *Tracker {
	return &Tracker{
		checker:  checker,
		onChange: onChange,
		sem:      make(chan struct{}, maxConcurrentChecks),
		results:  map[Key]Result{},
		pending:  map[[2]string]*time.Timer{},
	}
}

// Result returns the state of the check of the selected update of img.
func (t *Tracker) Result(img compose.ContainerImage) Result {
	if img.NewVersion == "" {
		return Result{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.results[KeyFor(img)]
}

// Start checks the selected update of img in the background, unless none is
// selected, or it's being checked or was checked. It reports whether it
// started a check. Start itself doesn't call onChange: the caller shows the
// check started.
func (t *Tracker) Start(img compose.ContainerImage) bool {
	if img.NewVersion == "" {
		return false
	}
	key := KeyFor(img)
	t.mu.Lock()
	if r := t.results[key]; r.Status == StatusChecking || r.Status == StatusDone {
		t.mu.Unlock()
		return false
	}
	t.results[key] = Result{Status: StatusChecking}
	t.mu.Unlock()

	go func() {
		t.sem <- struct{}{}
		defer func() { <-t.sem }()
		ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
		defer cancel()
		report, err := t.checker.Check(ctx, RequestFor(img))

		t.mu.Lock()
		if err != nil {
			t.results[key] = Result{Status: StatusFailed, Err: err.Error()}
		} else {
			t.results[key] = Result{Status: StatusDone, Report: report}
		}
		t.mu.Unlock()
		t.onChange()
	}()
	return true
}

// Schedule starts checking the selected update of img after delay, unless
// Schedule is called for the same service again before then, as it is when
// the selected version is changed several times in a row.
func (t *Tracker) Schedule(img compose.ContainerImage, delay time.Duration) {
	service := [2]string{img.FilePath, img.ServiceName}
	t.mu.Lock()
	defer t.mu.Unlock()
	if timer, ok := t.pending[service]; ok {
		timer.Stop()
		delete(t.pending, service)
	}
	if img.NewVersion == "" {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		t.mu.Lock()
		if t.pending[service] != timer {
			t.mu.Unlock()
			return // rescheduled meanwhile
		}
		delete(t.pending, service)
		t.mu.Unlock()
		if t.Start(img) {
			t.onChange()
		}
	})
	t.pending[service] = timer
}

// Forget drops the result of the check of the selected update of img, so
// that Start checks it again.
func (t *Tracker) Forget(img compose.ContainerImage) {
	t.mu.Lock()
	defer t.mu.Unlock()
	key := KeyFor(img)
	if t.results[key].Status != StatusChecking {
		delete(t.results, key)
	}
}

// Reset drops the results of the checks that ended, and the checks that
// Schedule waits to start. Call it when the compose files were read again:
// a service's definition may have changed, and checking one that didn't is
// free, because its report is cached. Checks that are running go on.
func (t *Tracker) Reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, r := range t.results {
		if r.Status != StatusChecking {
			delete(t.results, key)
		}
	}
	for service, timer := range t.pending {
		timer.Stop()
		delete(t.pending, service)
	}
}
