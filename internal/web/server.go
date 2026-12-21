// Package web serves the update table in a browser, as an alternative to the
// terminal UI.
package web

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/duxet/dcum/internal/breaking"
	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/config"
	"github.com/duxet/dcum/internal/registry"
	"github.com/duxet/dcum/internal/ui"
)

//go:embed static
var static embed.FS

// UpdateChecker looks up newer tags of an image. *registry.Checker implements it.
type UpdateChecker interface {
	GetUpdateCandidates(imageName, currentVersion, includeRegex, excludeRegex, transformExpr string, forceRefresh bool) (registry.UpdateCandidates, error)
}

// Check status of an image, as reported to the browser.
const (
	statusPending  = "pending"
	statusChecking = "checking"
	statusDone     = "done"
	statusFailed   = "failed"
	// The tag isn't a version, like latest, so the image can't be checked.
	statusNotVersion = "not-version"
)

// maxConcurrentChecks limits parallel registry requests, like the terminal UI.
const maxConcurrentChecks = 5

// Server holds the scanned images and the selected updates. Browsers receive
// the state as a stream of server-sent events and change it through a small
// JSON API.
type Server struct {
	root          string
	checker       UpdateChecker
	autoSelectMax ui.UpdateLevel
	showContainer bool
	cacheTTL      time.Duration
	password      string
	rescan        func() ([]compose.ContainerImage, []error, error)
	breakingMode  string            // breaking_changes.mode, if checks are enabled
	breaking      *breaking.Tracker // nil if checks are disabled

	mu        sync.Mutex
	images    []compose.ContainerImage
	skipped   []string     // compose files that couldn't be read, and why
	checks    []imageCheck // indexed like images
	checking  bool
	saving    bool      // whether a save is looking up digests
	checkedAt time.Time // when the last check of all images started
	done      int       // images checked in the current or last check
	total     int       // images in the current or last check
	watchers  map[chan struct{}]struct{}
}

type imageCheck struct {
	status string
	err    string // why the check failed, or why the image can't be checked
}

// Options are what a Server serves.
type Options struct {
	// Root is the directory that was scanned. Paths are shown relative to it.
	Root string
	// Images are the images found in the compose files.
	Images []compose.ContainerImage
	// Skipped has an error for each compose file that couldn't be read.
	Skipped []error
	// Rescan, if set, scans the compose files again on Refresh and returns
	// what Images and Skipped would be.
	Rescan func() ([]compose.ContainerImage, []error, error)
	// Checker looks up updates.
	Checker UpdateChecker
	// Breaking, if set, checks the selected updates for breaking changes,
	// when breaking_changes.mode isn't disabled.
	Breaking breaking.Checker
}

// breakingDelay is how long a changed selection waits before it's checked
// automatically, so that clicking through versions checks only the last one.
const breakingDelay = 1500 * time.Millisecond

// NewServer returns a server for the images in opts.
func NewServer(cfg *config.Config, opts Options) *Server {
	autoSelectMax, ok := ui.ParseUpdateLevel(cfg.AutoSelectMax)
	if !ok {
		autoSelectMax = ui.UpdateLevelMajor
	}
	s := &Server{
		root:          opts.Root,
		checker:       opts.Checker,
		autoSelectMax: autoSelectMax,
		showContainer: cfg.UI.ShowContainer,
		cacheTTL:      cfg.CacheTTL,
		password:      cfg.Web.Password,
		rescan:        opts.Rescan,
		watchers:      make(map[chan struct{}]struct{}),
	}
	if mode := cfg.BreakingChanges.Mode; opts.Breaking != nil && mode != "" && mode != config.BreakingChangesDisabled {
		s.breakingMode = mode
		s.breaking = breaking.NewTracker(opts.Breaking, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.notify()
		})
	}
	s.setImages(opts.Images, opts.Skipped)
	return s
}

// setImages replaces the images and the unreadable compose files with those
// of a scan, all to be checked. The caller must hold s.mu, unless s is new.
func (s *Server) setImages(images []compose.ContainerImage, skipped []error) {
	s.images = slices.Clone(images)
	s.checks = make([]imageCheck, len(images))
	for i := range s.checks {
		s.checks[i].status = statusPending
	}
	s.skipped = make([]string, len(skipped))
	for i, err := range skipped {
		s.skipped[i] = s.relativePaths(err.Error())
	}
}

// ListenAndServe listens on addr and serves the UI until ctx is canceled.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	fmt.Printf("Web UI running at %s (press Ctrl+C to stop)\n", displayURL(ln.Addr()))
	if !isLoopback(ln.Addr()) && s.password == "" {
		fmt.Fprintln(os.Stderr, "Warning: anyone who can reach the web UI can change your compose files. Set DCUM_WEB_PASSWORD to require a password.")
	}
	return s.Serve(ctx, ln)
}

// Serve starts checking for updates and serves the UI on ln until ctx is
// canceled.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	s.mu.Lock()
	s.checkedAt = time.Now()
	s.startCheck(false, true)
	s.mu.Unlock()

	handler := s.Handler()
	if isLoopback(ln.Addr()) {
		handler = localhostOnly(handler)
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// Request contexts end with ctx, which closes the event streams so
		// that Shutdown doesn't wait for them.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// Handler returns the handler for the UI and its API.
func (s *Server) Handler() http.Handler {
	files, err := fs.Sub(static, "static")
	if err != nil {
		panic(err) // the directory is embedded at build time
	}
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(files))
	mux.HandleFunc("GET /api/state", s.handleState)
	mux.HandleFunc("GET /api/events", s.handleEvents)
	mux.HandleFunc("POST /api/check", s.handleCheck)
	mux.HandleFunc("PUT /api/images/{id}", s.handleSelect)
	mux.HandleFunc("POST /api/images/{id}/breaking", s.handleBreaking)
	mux.HandleFunc("POST /api/save", s.handleSave)
	handler := http.NewCrossOriginProtection().Handler(mux)
	if s.password != "" {
		handler = requirePassword(s.password, handler)
	}
	return noFraming(handler)
}

// resetCheck clears the update candidates and the selection of image i and
// queues it for the next check. The caller must hold s.mu.
func (s *Server) resetCheck(i int) {
	img := &s.images[i]
	img.NewVersion, img.UpdatePatch, img.UpdateMinor, img.UpdateMajor = "", "", "", ""
	s.checks[i] = imageCheck{status: statusPending}
}

// startCheck looks up updates of the pending images in the background. With
// autoSelect, each checked image gets its default update selected, like on
// startup. The caller must hold s.mu, and no check may be running.
func (s *Server) startCheck(force, autoSelect bool) {
	var groups []ui.ImageGroup
	total := 0
	for _, g := range ui.GroupImages(s.images) {
		g.Indices = slices.DeleteFunc(g.Indices, func(i int) bool { return s.checks[i].status != statusPending })
		if len(g.Indices) > 0 {
			groups = append(groups, g)
			total += len(g.Indices)
		}
	}
	if len(groups) == 0 {
		return
	}
	s.checking = true
	s.done, s.total = 0, total
	s.notify()

	go func() {
		var wg sync.WaitGroup
		sem := make(chan struct{}, maxConcurrentChecks)
		for _, g := range groups {
			wg.Go(func() {
				sem <- struct{}{}
				defer func() { <-sem }()
				s.checkGroup(g, force, autoSelect)
			})
		}
		wg.Wait()

		s.mu.Lock()
		defer s.mu.Unlock()
		s.checking = false
		s.notify()
	}()
}

// checkGroup looks up updates once for images that share the same image,
// version and tag labels.
func (s *Server) checkGroup(g ui.ImageGroup, force, autoSelect bool) {
	s.mu.Lock()
	for _, i := range g.Indices {
		s.checks[i].status = statusChecking
	}
	s.notify()
	s.mu.Unlock()

	k := g.Key
	candidates, err := s.checker.GetUpdateCandidates(k.ImageName, k.CurrentVersion, k.IncludeRegex, k.ExcludeRegex, k.TransformExpr, force)

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, i := range g.Indices {
		if errors.Is(err, registry.ErrNotVersion) {
			s.checks[i] = imageCheck{status: statusNotVersion, err: ui.NotVersionMessage(s.images[i])}
			continue
		}
		if err != nil {
			s.checks[i] = imageCheck{status: statusFailed, err: err.Error()}
			continue
		}
		img := &s.images[i]
		img.UpdatePatch, img.UpdateMinor, img.UpdateMajor = candidates.Patch, candidates.Minor, candidates.Major
		if autoSelect {
			img.NewVersion = ui.DefaultVersion(candidates, ui.AutoSelectMax(img.Labels, s.autoSelectMax))
			if s.breakingMode == config.BreakingChangesAuto {
				s.breaking.Start(*img)
			}
		}
		s.checks[i] = imageCheck{status: statusDone}
	}
	s.done += len(g.Indices)
	s.notify()
}

// notify wakes up the event streams. The caller must hold s.mu.
func (s *Server) notify() {
	for ch := range s.watchers {
		select {
		case ch <- struct{}{}:
		default: // a wake-up is already pending
		}
	}
}

// state is what the browser renders.
type state struct {
	Root          string   `json:"root"`
	ShowContainer bool     `json:"showContainer"`
	Skipped       []string `json:"skipped"`
	Checking      bool     `json:"checking"`
	CheckedAgo    int      `json:"checkedAgo"` // seconds since the last check of all images started
	Stale         bool     `json:"stale"`      // whether that's longer than results are cached
	Done          int      `json:"done"`
	Total         int      `json:"total"`
	// BreakingMode is breaking_changes.mode, or empty if checks are disabled.
	BreakingMode string       `json:"breakingMode,omitempty"`
	Images       []imageState `json:"images"`
}

type imageState struct {
	ID        int          `json:"id"`
	File      string       `json:"file"`
	Service   string       `json:"service"`
	Container string       `json:"container,omitempty"`
	Image     string       `json:"image"`
	Current   string       `json:"current"`
	Selected  string       `json:"selected"`
	Updates   updatesState `json:"updates"`
	Status    string       `json:"status"`
	Error     string       `json:"error,omitempty"`
	EnvVar    string       `json:"envVar,omitempty"`
	EnvFile   string       `json:"envFile,omitempty"`
	Digest    string       `json:"digest,omitempty"`
	// Breaking is the breaking-change check of the selected update, if checks
	// are enabled and an update is selected.
	Breaking *breakingState `json:"breaking,omitempty"`
}

// Status of a breaking-change check, as reported to the browser.
var breakingStatuses = map[breaking.Status]string{
	breaking.StatusNotChecked: "not-checked",
	breaking.StatusChecking:   "checking",
	breaking.StatusDone:       "done",
	breaking.StatusFailed:     "failed",
}

type breakingState struct {
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	*breaking.Report
}

type updatesState struct {
	Patch string `json:"patch,omitempty"`
	Minor string `json:"minor,omitempty"`
	Major string `json:"major,omitempty"`
}

func (s *Server) snapshot() state {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Results less than a minute old are never stale, so that opening the
	// page right after a check doesn't check again.
	age := time.Since(s.checkedAt)
	st := state{
		Root:          s.root,
		ShowContainer: s.showContainer,
		Skipped:       slices.Clone(s.skipped),
		Checking:      s.checking,
		CheckedAgo:    int(age.Seconds()),
		Stale:         !s.checking && age > max(s.cacheTTL, time.Minute),
		Done:          s.done,
		Total:         s.total,
		Images:        make([]imageState, len(s.images)),
	}
	for i, img := range s.images {
		st.Images[i] = imageState{
			ID:        i,
			File:      s.relPath(img.FilePath),
			Service:   img.ServiceName,
			Container: img.ContainerName,
			Image:     img.ImageName,
			Current:   img.CurrentVersion,
			Selected:  img.NewVersion,
			Updates:   updatesState{Patch: img.UpdatePatch, Minor: img.UpdateMinor, Major: img.UpdateMajor},
			Status:    s.checks[i].status,
			Error:     s.checks[i].err,
			EnvVar:    img.EnvVarName,
			Digest:    img.Digest,
		}
		if img.EnvFilePath != "" {
			st.Images[i].EnvFile = s.relPath(img.EnvFilePath)
		}
		if s.breaking != nil && img.NewVersion != "" {
			result := s.breaking.Result(img)
			b := &breakingState{Status: breakingStatuses[result.Status], Error: s.relativePaths(result.Err)}
			if result.Status == breaking.StatusDone {
				b.Report = &result.Report
			}
			st.Images[i].Breaking = b
		}
	}
	st.BreakingMode = s.breakingMode
	return st
}

// relativePaths shortens the paths in a message to be relative to the
// scanned directory, like the table shows them.
func (s *Server) relativePaths(message string) string {
	return strings.ReplaceAll(message, s.root+string(filepath.Separator), "")
}

func (s *Server) relPath(path string) string {
	if rel, err := filepath.Rel(s.root, path); err == nil {
		return rel
	}
	return path
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.snapshot())
}

// handleEvents streams the state, sending it again after every change.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	wake := make(chan struct{}, 1)
	s.mu.Lock()
	s.watchers[wake] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.watchers, wake)
		s.mu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	rc := http.NewResponseController(w)
	for {
		data, err := json.Marshal(s.snapshot())
		if err != nil {
			return
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return
		}
		if err := rc.Flush(); err != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-wake:
		}
	}
}

// handleCheck scans the compose files again and checks all images,
// bypassing the cache.
func (s *Server) handleCheck(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.checking {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, "already checking for updates")
		return
	}
	if s.saving {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, "wait for the save to finish")
		return
	}
	// Hold off other refreshes and saves while scanning, without the lock.
	s.checking = true
	s.done, s.total = 0, len(s.images)
	s.notify()
	s.mu.Unlock()

	var images []compose.ContainerImage
	var skipped []error
	var err error
	if s.rescan != nil {
		images, skipped, err = s.rescan()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.checking = false
	if err != nil {
		s.notify()
		writeError(w, http.StatusInternalServerError, "scanning compose files: "+s.relativePaths(err.Error()))
		return
	}
	if s.rescan != nil {
		s.setImages(images, skipped)
		if s.breaking != nil {
			s.breaking.Reset()
		}
	}
	for i := range s.images {
		s.resetCheck(i)
	}
	s.checkedAt = time.Now()
	s.startCheck(true, true)
	if !s.checking {
		s.notify() // nothing to check
	}
	w.WriteHeader(http.StatusAccepted)
}

// handleSelect sets the version an image is updated to on save. An empty
// version keeps the current one.
func (s *Server) handleSelect(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Selected string `json:"selected"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	id, err := strconv.Atoi(r.PathValue("id"))

	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil || id < 0 || id >= len(s.images) {
		writeError(w, http.StatusNotFound, "no such image")
		return
	}
	if s.saving {
		writeError(w, http.StatusConflict, "wait for the save to finish")
		return
	}
	if s.checks[id].status != statusDone {
		writeError(w, http.StatusConflict, "updates of this image aren't known yet")
		return
	}
	img := &s.images[id]
	switch req.Selected {
	case "", img.UpdatePatch, img.UpdateMinor, img.UpdateMajor:
	default:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("%s is not an available update of %s", req.Selected, img.ServiceName))
		return
	}
	img.NewVersion = req.Selected
	if s.breakingMode == config.BreakingChangesAuto {
		s.breaking.Schedule(*img, breakingDelay)
	}
	s.notify()
	w.WriteHeader(http.StatusNoContent)
}

// handleBreaking checks the selected update of an image for breaking
// changes, again if the last check failed.
func (s *Server) handleBreaking(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.breaking == nil {
		writeError(w, http.StatusNotFound, "checking for breaking changes is off; set breaking_changes.mode in dcum.yaml to turn it on")
		return
	}
	if err != nil || id < 0 || id >= len(s.images) {
		writeError(w, http.StatusNotFound, "no such image")
		return
	}
	img := s.images[id]
	if img.NewVersion == "" {
		writeError(w, http.StatusConflict, "select an update first")
		return
	}
	if s.breaking.Result(img).Status == breaking.StatusFailed {
		s.breaking.Forget(img)
	}
	s.breaking.Start(img)
	s.notify()
	w.WriteHeader(http.StatusAccepted)
}

// lookupDigests looks up the digests that saving images needs. Tests
// replace it.
var lookupDigests = compose.LookupDigests

// handleSave writes the selected versions to the compose and .env files.
func (s *Server) handleSave(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	images, code, msg := s.startSave()
	s.mu.Unlock()
	if code != 0 {
		writeError(w, code, msg)
		return
	}
	// Images pinned to a digest are saved with the digests of their new
	// versions, which come from their registries. Look them up without the
	// lock, so that the UI keeps working meanwhile.
	digests, err := lookupDigests(images)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.saving = false
	if err == nil {
		err = compose.NewScanner(nil).UpdateImages(s.images, digests)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, s.relativePaths(err.Error()))
		return
	}
	// Look up the updates that are left, but don't select them: saving again
	// must not apply another round of upgrades.
	var saved []int
	for i, img := range s.images {
		if img.NewVersion != "" {
			saved = append(saved, i)
		}
	}
	for _, i := range saved {
		s.images[i].CurrentVersion = s.images[i].NewVersion
		s.resetCheck(i)
	}
	s.startCheck(false, false)
	writeJSON(w, http.StatusOK, map[string]int{"saved": len(saved)})
}

// startSave marks the server as saving and returns a copy of the images to
// save, or the status code and message that say why it can't save. Until
// the save ends, selecting, refreshing and saving wait, so the images don't
// change. The caller must hold s.mu.
func (s *Server) startSave() (images []compose.ContainerImage, code int, msg string) {
	switch {
	case s.checking:
		return nil, http.StatusConflict, "wait for the update check to finish"
	case s.saving:
		return nil, http.StatusConflict, "wait for the save to finish"
	case !slices.ContainsFunc(s.images, func(img compose.ContainerImage) bool { return img.NewVersion != "" }):
		return nil, http.StatusBadRequest, "no updates selected"
	}
	s.saving = true
	return slices.Clone(s.images), 0, ""
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// requirePassword asks for the password with HTTP basic authentication,
// which browsers show as a login prompt. Any user name is accepted.
func requirePassword(password string, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(password))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, given, ok := r.BasicAuth()
		got := sha256.Sum256([]byte(given))
		if !ok || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="dcum", charset="UTF-8"`)
			http.Error(w, "password required", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// noFraming stops other sites from embedding the UI in a frame, where they
// could trick a click on Save.
func noFraming(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

// localhostOnly rejects requests for any host name but localhost. Used when
// listening on a loopback address, it stops web pages from reaching the API
// through DNS rebinding.
func localhostOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.Trim(host, "[]")
		if ip := net.ParseIP(host); !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
			http.Error(w, "dcum only accepts requests for localhost", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopback(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp.IP.IsLoopback()
}

// displayURL returns the URL to open for a listener address.
func displayURL(addr net.Addr) string {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		return "http://" + addr.String() + "/"
	}
	host := tcp.IP.String()
	if tcp.IP.IsUnspecified() {
		host = "localhost"
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(tcp.Port)) + "/"
}
