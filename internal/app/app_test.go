package app

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
)

// isolate runs the test in a new directory, which it returns, without the
// user's configuration, cache and Docker credentials.
func isolate(t *testing.T) string {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)
	for _, name := range []string{"HOME", "XDG_CACHE_HOME", "DOCKER_CONFIG"} {
		t.Setenv(name, t.TempDir())
	}
	dir := t.TempDir()
	t.Chdir(dir)
	return dir
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// captureStdout sends what's printed until the test ends to the returned
// reader.
func captureStdout(t *testing.T) io.Reader {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	t.Cleanup(func() {
		os.Stdout = old
		w.Close()
		r.Close()
	})
	return r
}

func TestRunShowsConfigErrors(t *testing.T) {
	dir := isolate(t)
	writeFile(t, filepath.Join(dir, "dcum.yaml"), "autoselect_max: everything\n")

	err := Run(Options{Web: true, Listen: "127.0.0.1:0"})
	if err == nil || !strings.Contains(err.Error(), "failed to load config") || !strings.Contains(err.Error(), `"everything"`) {
		t.Errorf("got error %v, want one about autoselect_max", err)
	}
}

func TestRunFailsWhenTheAddressIsTaken(t *testing.T) {
	isolate(t)
	captureStdout(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	err = Run(Options{Web: true, Listen: ln.Addr().String()})
	if err == nil || !strings.Contains(err.Error(), ln.Addr().String()) {
		t.Errorf("got error %v, want one that names %s", err, ln.Addr())
	}
}

// TestRunWeb updates a compose file through the web UI, with a registry,
// from the scan to Ctrl+C.
func TestRunWeb(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("can't send Ctrl+C to itself")
	}
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
		case "/v2/team/app/tags/list":
			_, _ = io.WriteString(w, `{"name": "team/app", "tags": ["1.0.0", "1.0.1", "1.1.0"]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer registry.Close()
	image := strings.TrimPrefix(registry.URL, "http://") + "/team/app"

	dir := isolate(t)
	content := "services:\n  web:\n    image: " + image + ":1.0.0\n"
	writeFile(t, filepath.Join(dir, "dcum.yaml"), "exclude_patterns: ['old/**']\nautoselect_max: minor\n")
	writeFile(t, filepath.Join(dir, "stack", "compose.yaml"), content)
	writeFile(t, filepath.Join(dir, "old", "compose.yaml"), content)

	stdout := bufio.NewScanner(captureStdout(t))
	returned := make(chan error, 1)
	go func() { returned <- Run(Options{Web: true, Listen: "127.0.0.1:0"}) }()

	// dcum prints the address it listens on.
	var address string
	for address == "" && stdout.Scan() {
		if _, rest, ok := strings.Cut(stdout.Text(), "Web UI running at "); ok {
			address, _, _ = strings.Cut(rest, " ")
		}
	}
	if address == "" {
		t.Fatalf("dcum didn't print its address: %v", stdout.Err())
	}

	// Without keep-alive, no connection is left open for stopping to wait on.
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	type imageState struct{ File, Service, Current, Selected, Status string }
	var images []imageState
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := client.Get(address + "api/state")
		if err != nil {
			t.Fatal(err)
		}
		var state struct {
			Checking bool
			Images   []imageState
		}
		err = json.NewDecoder(resp.Body).Decode(&state)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if images = state.Images; !state.Checking {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the update check didn't finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The configuration excludes the compose file in old.
	if want := (imageState{filepath.Join("stack", "compose.yaml"), "web", "1.0.0", "1.0.1", "done"}); len(images) != 1 || images[0] != want {
		t.Fatalf("got images %+v, want only %+v", images, want)
	}

	resp, err := client.Post(address+"api/save", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("saving returned %s", resp.Status)
	}
	for name, want := range map[string]string{
		"stack": strings.Replace(content, ":1.0.0", ":1.0.1", 1),
		"old":   content,
	} {
		data, err := os.ReadFile(filepath.Join(dir, name, "compose.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != want {
			t.Errorf("%s/compose.yaml is\n%s\nwant\n%s", name, data, want)
		}
	}

	self, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if err := self.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-returned:
		if err != nil {
			t.Errorf("Run returned %v after Ctrl+C, want no error", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Ctrl+C didn't stop dcum")
	}
}
