package web

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/config"
	"github.com/duxet/dcum/internal/registry"
)

// fakeChecker returns canned update candidates keyed by "image:version" and
// fails for images it doesn't know.
type fakeChecker struct {
	results map[string]registry.UpdateCandidates
	gate    chan struct{} // if set, lookups wait until it's closed

	mu    sync.Mutex
	calls []string
}

func (f *fakeChecker) GetUpdateCandidates(imageName, currentVersion, _, _, _ string, force bool) (registry.UpdateCandidates, error) {
	if f.gate != nil {
		<-f.gate
	}
	key := imageName + ":" + currentVersion
	f.mu.Lock()
	if force {
		f.calls = append(f.calls, key+" (forced)")
	} else {
		f.calls = append(f.calls, key)
	}
	f.mu.Unlock()
	c, ok := f.results[key]
	if !ok {
		return registry.UpdateCandidates{}, fmt.Errorf("no tags for %s", key)
	}
	return c, nil
}

func (f *fakeChecker) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

var defaultConfig = &config.Config{AutoSelectMax: "major"}

// newServer returns a server whose first update check has finished.
func newServer(t *testing.T, cfg *config.Config, root string, images []compose.ContainerImage, checker UpdateChecker) (*Server, *httptest.Server) {
	t.Helper()
	s := NewServer(cfg, Options{Root: root, Images: images, Checker: checker})
	s.mu.Lock()
	s.startCheck(false, true)
	s.mu.Unlock()
	waitIdle(t, s)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts
}

func waitIdle(t *testing.T, s *Server) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		checking := s.checking
		s.mu.Unlock()
		if !checking {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("update check did not finish")
		}
		time.Sleep(time.Millisecond)
	}
}

func do(t *testing.T, ts *httptest.Server, method, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, strings.TrimSpace(string(data))
}

func findImage(t *testing.T, st state, service string) imageState {
	t.Helper()
	for _, img := range st.Images {
		if img.Service == service {
			return img
		}
	}
	t.Fatalf("service %s not found", service)
	return imageState{}
}

func TestStateKeepsScanOrderAndUsesRelativePaths(t *testing.T) {
	root := filepath.FromSlash("/stacks")
	fileA := filepath.Join(root, "a", "compose.yml")
	fileB := filepath.Join(root, "b", "compose.yml")
	images := []compose.ContainerImage{
		{ServiceName: "app", ImageName: "traefik", CurrentVersion: "v2.10.4", FilePath: fileB,
			EnvVarName: "TRAEFIK_VERSION", EnvFilePath: filepath.Join(root, "b", ".env")},
		{ServiceName: "web", ImageName: "nginx", CurrentVersion: "1.25.0", FilePath: fileB},
		{ServiceName: "db", ImageName: "postgres", CurrentVersion: "16.4", FilePath: fileA, Digest: "sha256:0123"},
	}
	st := NewServer(defaultConfig, Options{Root: root, Images: images, Checker: &fakeChecker{}}).snapshot()

	// The scanner decides the order; the server keeps it.
	var got []string
	for i, img := range st.Images {
		if img.ID != i || img.Status != statusPending {
			t.Errorf("image %d has ID %d and status %q, want %d and %q", i, img.ID, img.Status, i, statusPending)
		}
		got = append(got, filepath.ToSlash(img.File)+" "+img.Service)
	}
	want := []string{"b/compose.yml app", "b/compose.yml web", "a/compose.yml db"}
	if !slices.Equal(got, want) {
		t.Errorf("got rows %q, want %q", got, want)
	}
	if app := st.Images[0]; app.EnvVar != "TRAEFIK_VERSION" || filepath.ToSlash(app.EnvFile) != "b/.env" {
		t.Errorf("got env var %q in %q, want TRAEFIK_VERSION in b/.env", app.EnvVar, app.EnvFile)
	}
	if db := st.Images[2]; db.Digest != "sha256:0123" || st.Images[1].Digest != "" {
		t.Errorf("got digests %q and %q, want sha256:0123 for db only", db.Digest, st.Images[1].Digest)
	}
}

func TestCheckSelectsDefaultUpdates(t *testing.T) {
	checker := &fakeChecker{results: map[string]registry.UpdateCandidates{
		"nginx:1.25.0":  {Patch: "1.25.5", Minor: "1.27.4"},
		"redis:7.0.0":   {Minor: "7.4.1"},
		"postgres:16.4": {Major: "17.2"},
	}}
	images := []compose.ContainerImage{
		{ServiceName: "web", ImageName: "nginx", CurrentVersion: "1.25.0"},
		{ServiceName: "proxy", ImageName: "nginx", CurrentVersion: "1.25.0"},
		{ServiceName: "cache", ImageName: "redis", CurrentVersion: "7.0.0"},
		{ServiceName: "db", ImageName: "postgres", CurrentVersion: "16.4",
			Labels: map[string]string{"dcum.autoselect.max": "major"}},
		{ServiceName: "broken", ImageName: "example/missing", CurrentVersion: "1.0.0"},
	}
	// autoselect_max applies to services without the label.
	s, _ := newServer(t, &config.Config{AutoSelectMax: "patch"}, "/", images, checker)
	st := s.snapshot()

	for service, want := range map[string]string{"web": "1.25.5", "proxy": "1.25.5", "cache": "", "db": "17.2"} {
		if img := findImage(t, st, service); img.Status != statusDone || img.Selected != want {
			t.Errorf("%s: got status %q and selection %q, want %q and %q", service, img.Status, img.Selected, statusDone, want)
		}
	}
	if broken := findImage(t, st, "broken"); broken.Status != statusFailed || broken.Error != "no tags for example/missing:1.0.0" {
		t.Errorf("broken: got status %q and error %q, want the lookup error", broken.Status, broken.Error)
	}
	if st.Checking || st.Done != 5 || st.Total != 5 {
		t.Errorf("got checking %v with %d of %d done, want 5 of 5 done", st.Checking, st.Done, st.Total)
	}
	if calls := checker.Calls(); len(calls) != 4 {
		t.Errorf("got lookups %q, want one per distinct image", calls)
	}
}

func TestSelect(t *testing.T) {
	checker := &fakeChecker{results: map[string]registry.UpdateCandidates{
		"nginx:1.25.0": {Patch: "1.25.5", Minor: "1.27.4"},
	}}
	images := []compose.ContainerImage{
		{ServiceName: "web", ImageName: "nginx", CurrentVersion: "1.25.0"},
		{ServiceName: "worker", ImageName: "example/missing", CurrentVersion: "1.0.0"},
	}
	s, ts := newServer(t, defaultConfig, "/", images, checker)

	steps := []struct {
		name, path, body string
		wantCode         int
		wantSelected     string
	}{
		{"minor update", "/api/images/0", `{"selected":"1.27.4"}`, http.StatusNoContent, "1.27.4"},
		{"keep current version", "/api/images/0", `{"selected":""}`, http.StatusNoContent, ""},
		{"patch update", "/api/images/0", `{"selected":"1.25.5"}`, http.StatusNoContent, "1.25.5"},
		{"unavailable version", "/api/images/0", `{"selected":"2.0.0"}`, http.StatusBadRequest, "1.25.5"},
		{"invalid body", "/api/images/0", `selected=1.27.4`, http.StatusBadRequest, "1.25.5"},
		{"unknown image", "/api/images/2", `{"selected":""}`, http.StatusNotFound, "1.25.5"},
		{"invalid id", "/api/images/web", `{"selected":""}`, http.StatusNotFound, "1.25.5"},
		{"failed check", "/api/images/1", `{"selected":""}`, http.StatusConflict, "1.25.5"},
	}
	for _, step := range steps {
		if code, body := do(t, ts, http.MethodPut, step.path, step.body); code != step.wantCode {
			t.Errorf("%s: got %d %s, want %d", step.name, code, body, step.wantCode)
		}
		if got := s.snapshot().Images[0].Selected; got != step.wantSelected {
			t.Errorf("%s: got selection %q, want %q", step.name, got, step.wantSelected)
		}
	}
}

func TestSaveWritesFilesAndChecksAgain(t *testing.T) {
	dir := t.TempDir()
	composePath := filepath.Join(dir, "docker-compose.yml")
	content := "services:\n  web:\n    image: nginx:1.25.0\n  cache:\n    image: redis:7.0.0\n"
	if err := os.WriteFile(composePath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	images, err := compose.NewScanner(nil).Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	checker := &fakeChecker{results: map[string]registry.UpdateCandidates{
		"nginx:1.25.0": {Patch: "1.25.5", Minor: "1.27.4"},
		"nginx:1.25.5": {Minor: "1.27.4"},
		"redis:7.0.0":  {Patch: "7.0.15"},
	}}
	s, ts := newServer(t, defaultConfig, dir, images, checker)

	cache := findImage(t, s.snapshot(), "cache")
	if code, body := do(t, ts, http.MethodPut, fmt.Sprintf("/api/images/%d", cache.ID), `{"selected":""}`); code != http.StatusNoContent {
		t.Fatalf("deselecting cache: got %d %s", code, body)
	}
	if code, body := do(t, ts, http.MethodPost, "/api/save", ""); code != http.StatusOK || body != `{"saved":1}` {
		t.Fatalf("save: got %d %s, want 200 {\"saved\":1}", code, body)
	}
	data, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Replace(content, "nginx:1.25.0", "nginx:1.25.5", 1); string(data) != want {
		t.Errorf("compose file:\n%s\nwant:\n%s", data, want)
	}

	// The saved image is checked again, but its remaining update is not
	// selected, so saving twice doesn't upgrade twice.
	waitIdle(t, s)
	st := s.snapshot()
	if web := findImage(t, st, "web"); web.Current != "1.25.5" || web.Selected != "" || web.Updates.Minor != "1.27.4" || web.Status != statusDone {
		t.Errorf("web after save: %+v, want current 1.25.5 with minor update 1.27.4 not selected", web)
	}
	if cache := findImage(t, st, "cache"); cache.Current != "7.0.0" || cache.Selected != "" || cache.Updates.Patch != "7.0.15" {
		t.Errorf("cache after save: %+v, want it unchanged", cache)
	}
	if code, body := do(t, ts, http.MethodPost, "/api/save", ""); code != http.StatusBadRequest {
		t.Errorf("second save: got %d %s, want 400 because nothing is selected", code, body)
	}
}

func TestRefreshAndConflictsWhileChecking(t *testing.T) {
	gate := make(chan struct{})
	checker := &fakeChecker{gate: gate, results: map[string]registry.UpdateCandidates{
		"nginx:1.25.0": {Patch: "1.25.5"},
	}}
	images := []compose.ContainerImage{{ServiceName: "web", ImageName: "nginx", CurrentVersion: "1.25.0"}}
	s := NewServer(defaultConfig, Options{Root: "/", Images: images, Checker: checker})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	s.mu.Lock()
	s.startCheck(false, true)
	s.mu.Unlock()

	for _, req := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/check", ""},
		{http.MethodPost, "/api/save", ""},
		{http.MethodPut, "/api/images/0", `{"selected":"1.25.5"}`},
	} {
		if code, body := do(t, ts, req.method, req.path, req.body); code != http.StatusConflict {
			t.Errorf("%s %s while checking: got %d %s, want 409", req.method, req.path, code, body)
		}
	}
	close(gate)
	waitIdle(t, s)

	// Refreshing bypasses the cache and selects the default update again.
	if code, body := do(t, ts, http.MethodPut, "/api/images/0", `{"selected":""}`); code != http.StatusNoContent {
		t.Fatalf("deselecting: got %d %s", code, body)
	}
	if code, body := do(t, ts, http.MethodPost, "/api/check", ""); code != http.StatusAccepted {
		t.Fatalf("refresh: got %d %s, want 202", code, body)
	}
	waitIdle(t, s)
	if got := s.snapshot().Images[0].Selected; got != "1.25.5" {
		t.Errorf("got selection %q after refresh, want 1.25.5", got)
	}
	if calls, want := checker.Calls(), []string{"nginx:1.25.0", "nginx:1.25.0 (forced)"}; !slices.Equal(calls, want) {
		t.Errorf("got lookups %q, want %q", calls, want)
	}
}

func TestEventsStreamState(t *testing.T) {
	checker := &fakeChecker{results: map[string]registry.UpdateCandidates{"nginx:1.25.0": {Patch: "1.25.5"}}}
	images := []compose.ContainerImage{{ServiceName: "web", ImageName: "nginx", CurrentVersion: "1.25.0"}}
	_, ts := newServer(t, defaultConfig, "/", images, checker)

	// Cleanups run in reverse, so the stream closes before the server.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("got content type %q, want text/event-stream", ct)
	}
	events := bufio.NewReader(resp.Body)
	readEvent := func() state {
		t.Helper()
		for {
			line, err := events.ReadString('\n')
			if err != nil {
				t.Fatalf("reading event: %v", err)
			}
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				var st state
				if err := json.Unmarshal([]byte(data), &st); err != nil {
					t.Fatalf("decoding event %q: %v", data, err)
				}
				return st
			}
		}
	}

	if st := readEvent(); st.Images[0].Selected != "1.25.5" {
		t.Errorf("first event has selection %q, want 1.25.5", st.Images[0].Selected)
	}
	if code, body := do(t, ts, http.MethodPut, "/api/images/0", `{"selected":""}`); code != http.StatusNoContent {
		t.Fatalf("deselecting: got %d %s", code, body)
	}
	if st := readEvent(); st.Images[0].Selected != "" {
		t.Errorf("event after deselecting has selection %q, want none", st.Images[0].Selected)
	}
}

func TestServesUIAndRejectsCrossOriginRequests(t *testing.T) {
	_, ts := newServer(t, defaultConfig, "/", nil, &fakeChecker{})

	resp, err := ts.Client().Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(page), `<script src="app.js"`) {
		t.Errorf("GET / returned %d without the app script", resp.StatusCode)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("got Content-Security-Policy %q, want frame-ancestors 'none'", csp)
	}

	for _, tc := range []struct {
		header, value string
		want          int
	}{
		{"Sec-Fetch-Site", "same-origin", http.StatusAccepted},
		{"Sec-Fetch-Site", "cross-site", http.StatusForbidden},
		{"Origin", "https://evil.example", http.StatusForbidden},
	} {
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/check", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(tc.header, tc.value)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("POST with %s: %s returned %d, want %d", tc.header, tc.value, resp.StatusCode, tc.want)
		}
	}
}

func TestServeAcceptsOnlyLocalhostAndStops(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() {
		served <- NewServer(defaultConfig, Options{Root: "/", Images: nil, Checker: &fakeChecker{}}).Serve(ctx, ln)
	}()

	url := "http://" + ln.Addr().String()
	for host, want := range map[string]int{
		"localhost:8080":    http.StatusOK,
		"127.0.0.1":         http.StatusOK,
		"[::1]:8080":        http.StatusOK,
		"evil.example":      http.StatusForbidden,
		"evil.example:8080": http.StatusForbidden,
	} {
		req, err := http.NewRequest(http.MethodGet, url+"/api/state", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("Host %s: got %d, want %d", host, resp.StatusCode, want)
		}
	}

	// An open event stream must not keep the server from stopping.
	resp, err := http.Get(url + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	cancel()
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("Serve returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after the context was canceled")
	}
}

func TestDisplayURL(t *testing.T) {
	for addr, want := range map[string]string{
		"127.0.0.1:8080": "http://127.0.0.1:8080/",
		"0.0.0.0:9000":   "http://localhost:9000/",
		"[::]:8080":      "http://localhost:8080/",
		"[::1]:8080":     "http://[::1]:8080/",
	} {
		tcp, err := net.ResolveTCPAddr("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		if got := displayURL(tcp); got != want {
			t.Errorf("displayURL(%s) = %s, want %s", addr, got, want)
		}
	}
}

func TestSaveErrorShowsRelativePaths(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte("services:\n  tools:\n    image: alpine:${ALPINE_TAG:-3.19.0}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	images, err := compose.NewScanner(nil).Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	checker := &fakeChecker{results: map[string]registry.UpdateCandidates{"alpine:3.19.0": {Patch: "3.19.1"}}}
	_, ts := newServer(t, defaultConfig, dir, images, checker)

	code, body := do(t, ts, http.MethodPost, "/api/save", "")
	if code != http.StatusInternalServerError || !strings.Contains(body, "can't update tools in docker-compose.yml:") {
		t.Errorf("got %d %s, want an error naming docker-compose.yml relative to the scanned directory", code, body)
	}
}

func TestStateListsSkippedFiles(t *testing.T) {
	root := filepath.FromSlash("/stacks")
	skipped := []error{fmt.Errorf("%s: yaml: line 3: did not find expected key", filepath.Join(root, "bad", "compose.yml"))}
	st := NewServer(defaultConfig, Options{Root: root, Skipped: skipped, Checker: &fakeChecker{}}).snapshot()

	want := []string{filepath.Join("bad", "compose.yml") + ": yaml: line 3: did not find expected key"}
	if !slices.Equal(st.Skipped, want) {
		t.Errorf("got skipped %q, want %q", st.Skipped, want)
	}
	if data, _ := json.Marshal(NewServer(defaultConfig, Options{Root: root, Checker: &fakeChecker{}}).snapshot()); !strings.Contains(string(data), `"skipped":[]`) {
		t.Errorf("state without skipped files should have an empty list: %s", data)
	}
}

func TestRefreshRescansComposeFiles(t *testing.T) {
	root := filepath.FromSlash("/stacks")
	web := compose.ContainerImage{ServiceName: "web", ImageName: "nginx", CurrentVersion: "1.25.0", FilePath: filepath.Join(root, "compose.yml")}
	cache := compose.ContainerImage{ServiceName: "cache", ImageName: "redis", CurrentVersion: "7.0.0", FilePath: filepath.Join(root, "compose.yml")}
	checker := &fakeChecker{results: map[string]registry.UpdateCandidates{
		"nginx:1.25.0": {Patch: "1.25.5"},
		"redis:7.0.0":  {Patch: "7.0.15"},
	}}
	rescan := func() ([]compose.ContainerImage, []error, error) {
		return []compose.ContainerImage{cache, web}, []error{fmt.Errorf("%s: yaml: bad", filepath.Join(root, "bad", "compose.yml"))}, nil
	}
	s := NewServer(defaultConfig, Options{Root: root, Images: []compose.ContainerImage{web}, Rescan: rescan, Checker: checker})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	if code, body := do(t, ts, http.MethodPost, "/api/check", ""); code != http.StatusAccepted {
		t.Fatalf("refresh: got %d %s, want 202", code, body)
	}
	waitIdle(t, s)
	st := s.snapshot()
	if len(st.Images) != 2 || st.Images[0].Service != "cache" || st.Images[0].Selected != "7.0.15" || st.Images[1].Selected != "1.25.5" {
		t.Errorf("after refresh: %+v, want cache and web, both checked", st.Images)
	}
	if want := []string{filepath.Join("bad", "compose.yml") + ": yaml: bad"}; !slices.Equal(st.Skipped, want) {
		t.Errorf("got skipped %q, want %q", st.Skipped, want)
	}
}

func TestRefreshKeepsImagesWhenTheScanFails(t *testing.T) {
	checker := &fakeChecker{results: map[string]registry.UpdateCandidates{"nginx:1.25.0": {Patch: "1.25.5"}}}
	images := []compose.ContainerImage{{ServiceName: "web", ImageName: "nginx", CurrentVersion: "1.25.0"}}
	rescan := func() ([]compose.ContainerImage, []error, error) { return nil, nil, errors.New("permission denied") }
	s := NewServer(defaultConfig, Options{Root: "/", Images: images, Rescan: rescan, Checker: checker})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	if code, body := do(t, ts, http.MethodPost, "/api/check", ""); code != http.StatusInternalServerError || !strings.Contains(body, "permission denied") {
		t.Errorf("refresh: got %d %s, want 500 with the scan error", code, body)
	}
	if st := s.snapshot(); st.Checking || len(st.Images) != 1 {
		t.Errorf("after a failed scan: checking %v, %d images; want the old image and no check running", st.Checking, len(st.Images))
	}
}

func TestStateReportsStaleResults(t *testing.T) {
	for _, tc := range []struct {
		ttl, age time.Duration
		checking bool
		want     bool
	}{
		{time.Hour, 2 * time.Hour, false, true},
		{time.Hour, 30 * time.Minute, false, false},
		{0, 30 * time.Second, false, false}, // never stale within a minute
		{0, 2 * time.Minute, false, true},
		{time.Hour, 2 * time.Hour, true, false}, // a check is already running
	} {
		s := NewServer(&config.Config{AutoSelectMax: "major", CacheTTL: tc.ttl}, Options{Root: "/", Checker: &fakeChecker{}})
		s.checkedAt = time.Now().Add(-tc.age)
		s.checking = tc.checking
		if st := s.snapshot(); st.Stale != tc.want || st.CheckedAgo != int(tc.age.Seconds()) {
			t.Errorf("cache_ttl %v, checked %v ago, checking %v: got stale %v and checkedAgo %d, want %v and %d",
				tc.ttl, tc.age, tc.checking, st.Stale, st.CheckedAgo, tc.want, int(tc.age.Seconds()))
		}
	}
}

func TestPasswordIsRequired(t *testing.T) {
	cfg := &config.Config{AutoSelectMax: "major"}
	cfg.Web.Password = "s3cret"
	ts := httptest.NewServer(NewServer(cfg, Options{Root: "/", Checker: &fakeChecker{}}).Handler())
	defer ts.Close()

	for _, tc := range []struct {
		name, path     string
		user, password string
		auth           bool
		want           int
	}{
		{"no password", "/", "", "", false, http.StatusUnauthorized},
		{"wrong password", "/api/state", "dcum", "guess", true, http.StatusUnauthorized},
		{"right password, any user name", "/", "anyone", "s3cret", true, http.StatusOK},
		{"API with the right password", "/api/state", "", "s3cret", true, http.StatusOK},
	} {
		req, err := http.NewRequest(http.MethodGet, ts.URL+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.auth {
			req.SetBasicAuth(tc.user, tc.password)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, resp.StatusCode, tc.want)
		}
		if tc.want == http.StatusUnauthorized && !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Basic ") {
			t.Errorf("%s: no login prompt (WWW-Authenticate %q)", tc.name, resp.Header.Get("WWW-Authenticate"))
		}
		if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Errorf("%s: the response can be framed", tc.name)
		}
	}
}

// notVersionChecker answers like fakeChecker, but reports that latest isn't
// a version, like registry.Checker does.
type notVersionChecker struct {
	*fakeChecker
}

func (c notVersionChecker) GetUpdateCandidates(imageName, currentVersion, include, exclude, transform string, force bool) (registry.UpdateCandidates, error) {
	if currentVersion == "latest" {
		return registry.UpdateCandidates{}, registry.ErrNotVersion
	}
	return c.fakeChecker.GetUpdateCandidates(imageName, currentVersion, include, exclude, transform, force)
}

func TestCheckMarksTagsThatArentVersions(t *testing.T) {
	checker := notVersionChecker{&fakeChecker{results: map[string]registry.UpdateCandidates{
		"nginx:1.25.0": {Patch: "1.25.5"},
	}}}
	images := []compose.ContainerImage{
		{ServiceName: "web", ImageName: "nginx", CurrentVersion: "1.25.0"},
		{ServiceName: "tools", ImageName: "alpine", CurrentVersion: "latest"},
	}
	s, ts := newServer(t, defaultConfig, "/", images, checker)

	// The error explains why, for the page to show.
	if tools := findImage(t, s.snapshot(), "tools"); tools.Status != statusNotVersion || !strings.Contains(tools.Error, "latest isn't a version") || tools.Selected != "" {
		t.Errorf("tools: got status %q, error %q and selection %q, want %q with an explanation and no selection", tools.Status, tools.Error, tools.Selected, statusNotVersion)
	}
	if web := findImage(t, s.snapshot(), "web"); web.Status != statusDone || web.Selected != "1.25.5" {
		t.Errorf("web: got status %q and selection %q, want the patch update", web.Status, web.Selected)
	}
	if code, _ := do(t, ts, http.MethodPut, "/api/images/1", `{"selected":"edge"}`); code == http.StatusNoContent {
		t.Error("selected a version for an image that can't be checked")
	}
}

func TestStateDescribesImages(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"compose.yaml": "services:\n  app:\n    image: team/app:${APP_VERSION}\n    container_name: my-app\n  web:\n    image: nginx:1.25.0\n",
		".env":         "APP_VERSION=1.2.0\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	images, err := compose.NewScanner(nil).Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{AutoSelectMax: "major"}
	cfg.UI.ShowContainer = true
	checker := &fakeChecker{results: map[string]registry.UpdateCandidates{
		"team/app:1.2.0": {Patch: "1.2.1", Major: "2.0.0"},
		"nginx:1.25.0":   {},
	}}
	_, ts := newServer(t, cfg, dir, images, checker)

	code, body := do(t, ts, http.MethodGet, "/api/state", "")
	if code != http.StatusOK {
		t.Fatalf("got %d %s", code, body)
	}
	// The page reads these names, so check the JSON itself.
	var st struct {
		ShowContainer bool             `json:"showContainer"`
		Images        []map[string]any `json:"images"`
	}
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	if !st.ShowContainer {
		t.Error("the state doesn't say to show container names")
	}
	want := []map[string]any{
		{
			"id": 0.0, "file": "compose.yaml", "service": "app", "container": "my-app",
			"image": "team/app", "current": "1.2.0", "selected": "1.2.1", "status": "done",
			"updates": map[string]any{"patch": "1.2.1", "major": "2.0.0"},
			"envVar":  "APP_VERSION", "envFile": ".env",
		},
		{
			"id": 1.0, "file": "compose.yaml", "service": "web",
			"image": "nginx", "current": "1.25.0", "selected": "", "status": "done",
			"updates": map[string]any{},
		},
	}
	if !reflect.DeepEqual(st.Images, want) {
		t.Errorf("got images\n%v\nwant\n%v", st.Images, want)
	}
}

func TestSaveUpdatesEnvFiles(t *testing.T) {
	dir := t.TempDir()
	composeFile := "services:\n  app:\n    image: team/app:${APP_VERSION}\n  worker:\n    image: team/app:${APP_VERSION}\n"
	composePath, envPath := filepath.Join(dir, "compose.yaml"), filepath.Join(dir, ".env")
	if err := os.WriteFile(composePath, []byte(composeFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envPath, []byte("APP_VERSION=1.2.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	images, err := compose.NewScanner(nil).Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	checker := &fakeChecker{results: map[string]registry.UpdateCandidates{
		"team/app:1.2.0": {Patch: "1.2.1", Minor: "1.3.0"},
		"team/app:1.3.0": {},
	}}
	s, ts := newServer(t, defaultConfig, dir, images, checker)

	// app and worker share the variable, so they can't get different versions.
	if code, body := do(t, ts, http.MethodPut, "/api/images/0", `{"selected":"1.3.0"}`); code != http.StatusNoContent {
		t.Fatalf("selecting: got %d %s", code, body)
	}
	if code, body := do(t, ts, http.MethodPost, "/api/save", ""); code != http.StatusInternalServerError || !strings.Contains(body, "they share APP_VERSION") {
		t.Errorf("saving different versions: got %d %s, want 500 with the shared variable", code, body)
	}
	if st := s.snapshot(); st.Images[0].Selected != "1.3.0" || st.Images[1].Selected != "1.2.1" {
		t.Errorf("a failed save changed the selection to %q and %q", st.Images[0].Selected, st.Images[1].Selected)
	}

	if code, body := do(t, ts, http.MethodPut, "/api/images/1", `{"selected":"1.3.0"}`); code != http.StatusNoContent {
		t.Fatalf("selecting: got %d %s", code, body)
	}
	if code, body := do(t, ts, http.MethodPost, "/api/save", ""); code != http.StatusOK || body != `{"saved":2}` {
		t.Errorf("saving: got %d %s, want 200 {\"saved\":2}", code, body)
	}
	for path, want := range map[string]string{composePath: composeFile, envPath: "APP_VERSION=1.3.0\n"} {
		if data, err := os.ReadFile(path); err != nil || string(data) != want {
			t.Errorf("%s is\n%s(error %v), want\n%s", filepath.Base(path), data, err, want)
		}
	}
	waitIdle(t, s)
}

func TestRejectsBadRequests(t *testing.T) {
	checker := &fakeChecker{results: map[string]registry.UpdateCandidates{"nginx:1.25.0": {Patch: "1.25.5"}}}
	images := []compose.ContainerImage{{ServiceName: "web", ImageName: "nginx", CurrentVersion: "1.25.0"}}
	s, ts := newServer(t, defaultConfig, "/", images, checker)

	for _, tc := range []struct {
		name, method, path, body string
		want                     int
	}{
		// Following a link must not change anything.
		{"saving with GET", http.MethodGet, "/api/save", "", http.StatusNotFound},
		{"refreshing with GET", http.MethodGet, "/api/check", "", http.StatusNotFound},
		{"unknown page", http.MethodGet, "/missing", "", http.StatusNotFound},
		{"negative id", http.MethodPut, "/api/images/-1", `{"selected":""}`, http.StatusNotFound},
		{"empty body", http.MethodPut, "/api/images/0", "", http.StatusBadRequest},
		{"huge body", http.MethodPut, "/api/images/0", `{"selected":"` + strings.Repeat("1", 5000) + `"}`, http.StatusBadRequest},
	} {
		if code, body := do(t, ts, tc.method, tc.path, tc.body); code != tc.want {
			t.Errorf("%s: got %d %s, want %d", tc.name, code, body, tc.want)
		}
	}
	if got := s.snapshot().Images[0].Selected; got != "1.25.5" {
		t.Errorf("got selection %q after bad requests, want 1.25.5 as before", got)
	}
	if calls := checker.Calls(); len(calls) != 1 {
		t.Errorf("got lookups %q, want only the first check", calls)
	}
}

func TestListenAndServeFailsWhenTheAddressIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	checker := &fakeChecker{}
	images := []compose.ContainerImage{{ServiceName: "web", ImageName: "nginx", CurrentVersion: "1.25.0"}}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = NewServer(defaultConfig, Options{Root: "/", Images: images, Checker: checker}).ListenAndServe(ctx, ln.Addr().String())
	if err == nil || !strings.Contains(err.Error(), ln.Addr().String()) {
		t.Errorf("got error %v, want one that names %s", err, ln.Addr())
	}
	if calls := checker.Calls(); len(calls) != 0 {
		t.Errorf("looked up %q without serving the UI", calls)
	}
}
