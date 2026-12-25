package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/duxet/dcum/internal/config"
	"github.com/duxet/dcum/internal/registry"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

const (
	oldDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	newDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// fakeRegistry returns canned update candidates and digests, keyed by
// "image:version".
type fakeRegistry struct {
	candidates map[string]registry.UpdateCandidates
	digests    map[string]string

	mu    sync.Mutex
	calls []string
}

func (f *fakeRegistry) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeRegistry) GetUpdateCandidates(imageName, currentVersion, _, _, _ string, force bool) (registry.UpdateCandidates, error) {
	key := imageName + ":" + currentVersion
	f.record(fmt.Sprintf("%s force=%v", key, force))
	if currentVersion == "latest" {
		return registry.UpdateCandidates{}, registry.ErrNotVersion
	}
	c, ok := f.candidates[key]
	if !ok {
		return registry.UpdateCandidates{}, errors.New("registry is down")
	}
	return c, nil
}

func (f *fakeRegistry) digest(imageName, tag string) (string, error) {
	key := imageName + ":" + tag
	f.record(key)
	if tag == "0.0.0" {
		return "", errors.New("registry is down")
	}
	if d, ok := f.digests[key]; ok {
		return d, nil
	}
	return "", &transport.Error{StatusCode: http.StatusNotFound}
}

// runIn runs a command on files, by path, and returns the directory they're
// in, the exit status and the output.
func runIn(t *testing.T, reg *fakeRegistry, files map[string]string, args ...string) (root string, status int, stdout, stderr string) {
	t.Helper()
	root = t.TempDir()
	for path, content := range files {
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var out, errOut bytes.Buffer
	e := &env{
		root:    root,
		cfg:     &config.Config{AutoSelectMax: "major"},
		checker: reg,
		digest:  reg.digest,
		stdout:  &out,
		stderr:  &errOut,
	}
	status = e.run(args)
	return root, status, out.String(), errOut.String()
}

func readFile(t *testing.T, path ...string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(path...))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

const checkCompose = `services:
  db:
    image: postgres:14.2
    container_name: my-postgres
    labels:
      - 'dcum.autoselect.max=patch'
  proxy:
    image: traefik:latest
  web:
    image: nginx:1.21.6
    labels:
      - 'wud.link.changelog=https://example.com/?a=1&v=$${original}'
  web2:
    image: nginx:1.21.6
  cache:
    image: redis:8.0.0
`

func checkRegistry() *fakeRegistry {
	return &fakeRegistry{candidates: map[string]registry.UpdateCandidates{
		"postgres:14.2": {Minor: "14.25", Major: "19.0"},
		"nginx:1.21.6":  {Patch: "1.21.7", Minor: "1.31.0"},
		"redis:8.0.0":   {},
	}}
}

func TestCheckJSON(t *testing.T) {
	reg := checkRegistry()
	root, status, stdout, stderr := runIn(t, reg, map[string]string{"app/compose.yml": checkCompose}, "check", "--json")
	if status != exitOK || stderr != "" {
		t.Fatalf("status = %d, stderr = %q", status, stderr)
	}
	var got checkResult
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("stdout isn't JSON: %v\n%s", err, stdout)
	}
	if got.Root != root {
		t.Errorf("root = %q, want %q", got.Root, root)
	}
	file := filepath.Join("app", "compose.yml")
	want := []serviceState{
		{File: file, Service: "cache", Image: "redis", Current: "8.0.0", Status: statusUpToDate},
		// The label only allows patch updates to be selected.
		{File: file, Service: "db", Container: "my-postgres", Image: "postgres", Current: "14.2", Status: statusUpdate, Updates: updates{Minor: "14.25", Major: "19.0"}},
		{File: file, Service: "proxy", Image: "traefik", Current: "latest", Status: statusNotVersion},
		{File: file, Service: "web", Image: "nginx", Current: "1.21.6", Status: statusUpdate, Updates: updates{Patch: "1.21.7", Minor: "1.31.0"}, Suggested: "1.21.7", Changelog: "https://example.com/?a=1&v=1.21.7"},
		{File: file, Service: "web2", Image: "nginx", Current: "1.21.6", Status: statusUpdate, Updates: updates{Patch: "1.21.7", Minor: "1.31.0"}, Suggested: "1.21.7"},
	}
	for i := range got.Services {
		if s := &got.Services[i]; s.Status == statusNotVersion {
			if s.Error == "" {
				t.Errorf("%s has no error", s.Service)
			}
			s.Error = ""
		}
	}
	if !slices.Equal(got.Services, want) {
		t.Errorf("services:\n got %+v\nwant %+v", got.Services, want)
	}
	if !strings.Contains(stdout, `"skipped": []`) {
		t.Errorf("skipped isn't an empty list:\n%s", stdout)
	}
	if !strings.Contains(stdout, "?a=1&v=") {
		t.Errorf("links are escaped:\n%s", stdout)
	}
	// web and web2 share a lookup.
	if len(reg.calls) != 4 || !slices.Contains(reg.calls, "nginx:1.21.6 force=false") {
		t.Errorf("lookups = %v", reg.calls)
	}
}

func TestCheckRefresh(t *testing.T) {
	reg := checkRegistry()
	_, status, _, stderr := runIn(t, reg, map[string]string{"compose.yml": checkCompose}, "check", "--refresh")
	if status != exitOK {
		t.Fatalf("status = %d, stderr = %q", status, stderr)
	}
	for _, call := range reg.calls {
		if !strings.HasSuffix(call, "force=true") {
			t.Errorf("lookup %s used the cache", call)
		}
	}
}

func TestCheckTable(t *testing.T) {
	_, status, stdout, stderr := runIn(t, checkRegistry(), map[string]string{"compose.yml": checkCompose}, "check")
	if status != exitOK || stderr != "" {
		t.Fatalf("status = %d, stderr = %q", status, stderr)
	}
	var rows [][]string
	for line := range strings.Lines(stdout) {
		rows = append(rows, strings.Fields(line))
	}
	want := []string{"compose.yml", "db", "postgres", "14.2", "-", "14.25", "19.0", "update-available"}
	if len(rows) != 6 || !slices.Equal(rows[2], want) {
		t.Errorf("table:\n%s", stdout)
	}
}

func TestCheckNothingFound(t *testing.T) {
	_, status, stdout, _ := runIn(t, &fakeRegistry{}, nil, "check", "--json")
	if status != exitOK || !strings.Contains(stdout, `"services": []`) {
		t.Errorf("status = %d, stdout:\n%s", status, stdout)
	}
}

// An incomplete result is still printed, but doesn't count as a success.
func TestCheckIncomplete(t *testing.T) {
	_, status, stdout, stderr := runIn(t, checkRegistry(), map[string]string{
		"compose.yml":     "services:\n  web:\n    image: nginx:1.21.6\n  gone:\n    image: gone:1.0.0\n",
		"bad/compose.yml": "services: [\n",
	}, "check", "--json")
	if status != exitError {
		t.Errorf("status = %d, want %d", status, exitError)
	}
	var got checkResult
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("stdout isn't JSON: %v\n%s", err, stdout)
	}
	if len(got.Services) != 2 || got.Services[0].Status != statusFailed || got.Services[0].Error != "registry is down" || got.Services[1].Status != statusUpdate {
		t.Errorf("services = %+v", got.Services)
	}
	badFile := filepath.Join("bad", "compose.yml")
	if len(got.Skipped) != 1 || !strings.HasPrefix(got.Skipped[0], badFile+": ") {
		t.Errorf("skipped = %q", got.Skipped)
	}
	for _, want := range []string{"1 of 2 services couldn't be checked", "skipped " + badFile} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr doesn't say %q:\n%s", want, stderr)
		}
	}
}

func updateRegistry() *fakeRegistry {
	return &fakeRegistry{digests: map[string]string{
		"postgres:14.25":    newDigest,
		"postgres:16.4":     newDigest,
		"nginx:1.31.0":      newDigest,
		"redis:7.4.0":       newDigest,
		"example/server:v2": newDigest,
		"example/worker:v2": newDigest,
	}}
}

func TestUpdate(t *testing.T) {
	const content = "services:\n  db:\n    image: postgres:14.2 # keep\n  web:\n    image: 'nginx:1.21.6'\n  cache:\n    image: redis:7.2.4@" + oldDigest + "\n"
	reg := updateRegistry()
	// Flags work after the services too.
	root, status, stdout, stderr := runIn(t, reg, map[string]string{"compose.yml": content}, "update", "db=14.25", "cache=7.4.0", "--json")
	if status != exitOK || stderr != "" {
		t.Fatalf("status = %d, stderr = %q", status, stderr)
	}
	want := "services:\n  db:\n    image: postgres:14.25 # keep\n  web:\n    image: 'nginx:1.21.6'\n  cache:\n    image: redis:7.4.0@" + newDigest + "\n"
	if got := readFile(t, root, "compose.yml"); got != want {
		t.Errorf("compose.yml:\n%s\nwant:\n%s", got, want)
	}
	var got updateResult
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("stdout isn't JSON: %v\n%s", err, stdout)
	}
	wantUpdated := []change{
		{File: "compose.yml", Service: "cache", Image: "redis", From: "7.2.4", To: "7.4.0"},
		{File: "compose.yml", Service: "db", Image: "postgres", From: "14.2", To: "14.25"},
	}
	if !slices.Equal(got.Updated, wantUpdated) || len(got.Unchanged) != 0 {
		t.Errorf("result = %+v", got)
	}
}

func TestUpdateToCurrentVersion(t *testing.T) {
	const content = "services:\n  db:\n    image: postgres:14.2\n"
	reg := updateRegistry()
	root, status, stdout, stderr := runIn(t, reg, map[string]string{"compose.yml": content}, "update", "db=14.2")
	if status != exitOK || stdout != "db in compose.yml is already 14.2\n" {
		t.Errorf("status = %d, stdout = %q, stderr = %q", status, stdout, stderr)
	}
	if got := readFile(t, root, "compose.yml"); got != content {
		t.Errorf("compose.yml changed:\n%s", got)
	}
	if len(reg.calls) != 0 {
		t.Errorf("lookups = %v", reg.calls)
	}
}

// Services that share a variable change together, so both are looked up and
// reported.
func TestUpdateSharedVariable(t *testing.T) {
	files := map[string]string{
		"compose.yml": "services:\n  server:\n    image: example/server:${TAG}\n  worker:\n    image: example/worker:${TAG}\n",
		".env":        "TAG=v1\n",
	}
	reg := updateRegistry()
	root, status, stdout, stderr := runIn(t, reg, files, "update", "server=v2")
	if status != exitOK {
		t.Fatalf("status = %d, stderr = %q", status, stderr)
	}
	if want := "Updated server from v1 to v2 in .env\nUpdated worker from v1 to v2 in .env\n"; stdout != want {
		t.Errorf("stdout = %q, want %q", stdout, want)
	}
	if got := readFile(t, root, ".env"); got != "TAG=v2\n" {
		t.Errorf(".env = %q", got)
	}
	if len(reg.calls) != 2 {
		t.Errorf("lookups = %v", reg.calls)
	}

	root, status, _, stderr = runIn(t, updateRegistry(), files, "update", "server=v2", "worker=v1")
	if want := "can't update server to v2 and worker to v1: they share TAG in .env"; status != exitError || !strings.Contains(stderr, want) {
		t.Errorf("status = %d, stderr = %q, want %q", status, stderr, want)
	}
	if got := readFile(t, root, ".env"); got != "TAG=v1\n" {
		t.Errorf(".env = %q", got)
	}
}

func TestUpdateServiceInSeveralFiles(t *testing.T) {
	const content = "services:\n  db:\n    image: postgres:14.2\n"
	files := map[string]string{"a/compose.yml": content, "b/compose.yml": content}
	a, b := filepath.Join("a", "compose.yml"), filepath.Join("b", "compose.yml")

	_, status, _, stderr := runIn(t, updateRegistry(), files, "update", "db=16.4")
	if want := a + ":db=16.4 or " + b + ":db=16.4"; status != exitError || !strings.Contains(stderr, want) {
		t.Errorf("status = %d, stderr = %q, want %q", status, stderr, want)
	}

	root, status, _, stderr := runIn(t, updateRegistry(), files, "update", "./b/compose.yml:db=16.4")
	if status != exitOK {
		t.Fatalf("status = %d, stderr = %q", status, stderr)
	}
	if got := readFile(t, root, a); got != content {
		t.Errorf("%s changed:\n%s", a, got)
	}
	if got, want := readFile(t, root, b), strings.Replace(content, "14.2", "16.4", 1); got != want {
		t.Errorf("%s:\n%s", b, got)
	}
}

// If one service can't be updated, none are.
func TestUpdateErrors(t *testing.T) {
	const content = `services:
  db:
    image: postgres:14.2
  web:
    image: nginx:1.21.6
  untagged:
    image: nginx
  pinned:
    image: redis@` + oldDigest + `
`
	tests := []struct {
		name    string
		args    []string
		status  int
		wantErr string
	}{
		{"unknown tag", []string{"web=9.9.9"}, exitError, "can't update web: the registry has no nginx:9.9.9"},
		{"registry down", []string{"web=0.0.0"}, exitError, "can't update web: looking up nginx:0.0.0: registry is down"},
		{"unknown service", []string{"nope=1.0"}, exitError, "there's no service nope with an image in the compose files"},
		{"unknown file", []string{"x.yml:web=1.31.0"}, exitError, "there's no service web with an image in x.yml"},
		{"two versions", []string{"web=1.31.0", "web=1.30.0"}, exitError, "can't update web to both 1.31.0 and 1.30.0"},
		{"only a digest", []string{"pinned=7.4.0"}, exitError, "can't update pinned: its image is pinned to a digest without a tag"},
		{"no tag", []string{"untagged=1.31.0"}, exitError, "the file sets its image to nginx, without a tag"},
		{"no services", nil, exitUsage, "update needs the services to update"},
		{"no version", []string{"web"}, exitUsage, `"web" isn't SERVICE=VERSION`},
		{"empty version", []string{"web="}, exitUsage, `"" isn't a version that web can have`},
		{"not a tag", []string{"web=1.0 # x"}, exitUsage, `"1.0 # x" isn't a version that web can have`},
		{"unknown flag", []string{"web=1.31.0", "--nope"}, exitUsage, "flag provided but not defined: -nope"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := []string{"update"}
			if tt.status == exitError {
				args = append(args, "db=14.25")
			}
			root, status, stdout, stderr := runIn(t, updateRegistry(), map[string]string{"compose.yml": content}, append(args, tt.args...)...)
			if status != tt.status || !strings.Contains(stderr, tt.wantErr) {
				t.Errorf("status = %d, want %d; stderr = %q, want %q", status, tt.status, stderr, tt.wantErr)
			}
			if stdout != "" {
				t.Errorf("stdout = %q", stdout)
			}
			if got := readFile(t, root, "compose.yml"); got != content {
				t.Errorf("compose.yml changed:\n%s", got)
			}
		})
	}
}

func TestUsage(t *testing.T) {
	if _, status, _, stderr := runIn(t, &fakeRegistry{}, nil, "chekc"); status != exitUsage || !strings.Contains(stderr, `unknown command "chekc"`) {
		t.Errorf("status = %d, stderr = %q", status, stderr)
	}
	if _, status, _, stderr := runIn(t, &fakeRegistry{}, nil, "check", "db"); status != exitUsage || !strings.Contains(stderr, `check takes no arguments, but got "db"`) {
		t.Errorf("status = %d, stderr = %q", status, stderr)
	}
	if _, status, stdout, stderr := runIn(t, &fakeRegistry{}, nil, "update", "--help"); status != exitOK || stderr != "" || !strings.Contains(stdout, "SERVICE=VERSION") {
		t.Errorf("status = %d, stdout = %q, stderr = %q", status, stdout, stderr)
	}
}
