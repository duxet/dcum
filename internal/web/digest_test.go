package web

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/registry"
)

const (
	oldDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	newDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// fakeLookups makes saving look up digests with lookup instead of asking a
// registry.
func fakeLookups(t *testing.T, lookup func([]compose.ContainerImage) (map[string]string, error)) {
	t.Helper()
	old := lookupDigests
	lookupDigests = lookup
	t.Cleanup(func() { lookupDigests = old })
}

func TestSaveDoesNotBlockWhileLookingUpDigests(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{})
	fakeLookups(t, func(images []compose.ContainerImage) (map[string]string, error) {
		close(started)
		<-gate
		return map[string]string{"redis:7.2.5": newDigest}, nil
	})
	dir := t.TempDir()
	composePath := filepath.Join(dir, "compose.yaml")
	if err := os.WriteFile(composePath, []byte("services:\n  cache:\n    image: redis:7.2.4@"+oldDigest+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	images, err := compose.NewScanner(nil).Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	checker := &fakeChecker{results: map[string]registry.UpdateCandidates{
		"redis:7.2.4": {Patch: "7.2.5"},
		"redis:7.2.5": {},
	}}
	s, ts := newServer(t, defaultConfig, dir, images, checker)

	type result struct {
		code int
		body string
	}
	saved := make(chan result, 1)
	go func() {
		resp, err := http.Post(ts.URL+"/api/save", "", nil)
		if err != nil {
			saved <- result{body: err.Error()}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		saved <- result{resp.StatusCode, strings.TrimSpace(string(body))}
	}()
	<-started

	// While the digests are looked up, the state is served, and whatever
	// would change the images waits.
	client := &http.Client{Timeout: 5 * time.Second}
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodGet, "/api/state", "", http.StatusOK},
		{http.MethodPut, "/api/images/0", `{"selected":""}`, http.StatusConflict},
		{http.MethodPost, "/api/check", "", http.StatusConflict},
		{http.MethodPost, "/api/save", "", http.StatusConflict},
	} {
		req, err := http.NewRequest(tc.method, ts.URL+tc.path, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s while saving: %v", tc.method, tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s %s while saving: got %d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
	}

	close(gate)
	if got := <-saved; got.code != http.StatusOK || got.body != `{"saved":1}` {
		t.Fatalf("save: got %d %s, want 200 {\"saved\":1}", got.code, got.body)
	}
	data, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatal(err)
	}
	if want := "services:\n  cache:\n    image: redis:7.2.5@" + newDigest + "\n"; string(data) != want {
		t.Errorf("compose file is\n%s\nwant\n%s", data, want)
	}
	waitIdle(t, s)
	if cache := findImage(t, s.snapshot(), "cache"); cache.Current != "7.2.5" || cache.Digest != newDigest {
		t.Errorf("cache after save: %+v, want version 7.2.5 pinned to %s", cache, newDigest)
	}
}

func TestSaveShowsFailedDigestLookups(t *testing.T) {
	fakeLookups(t, func([]compose.ContainerImage) (map[string]string, error) {
		return nil, os.ErrDeadlineExceeded
	})
	dir := t.TempDir()
	composePath := filepath.Join(dir, "compose.yaml")
	content := "services:\n  cache:\n    image: redis:7.2.4@" + oldDigest + "\n"
	if err := os.WriteFile(composePath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	images, err := compose.NewScanner(nil).Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	checker := &fakeChecker{results: map[string]registry.UpdateCandidates{"redis:7.2.4": {Patch: "7.2.5"}}}
	_, ts := newServer(t, defaultConfig, dir, images, checker)

	if code, body := do(t, ts, http.MethodPost, "/api/save", ""); code != http.StatusInternalServerError || !strings.Contains(body, os.ErrDeadlineExceeded.Error()) {
		t.Errorf("save: got %d %s, want 500 with the lookup's error", code, body)
	}
	if data, _ := os.ReadFile(composePath); string(data) != content {
		t.Errorf("a failed save changed the compose file:\n%s", data)
	}
	// Saving works again once the registry answers.
	fakeLookups(t, func([]compose.ContainerImage) (map[string]string, error) {
		return map[string]string{"redis:7.2.5": newDigest}, nil
	})
	if code, body := do(t, ts, http.MethodPost, "/api/save", ""); code != http.StatusOK {
		t.Errorf("saving again: got %d %s, want 200", code, body)
	}
}
