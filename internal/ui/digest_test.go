package ui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/config"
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

// pinnedApp runs the terminal UI on a compose file with an image pinned to a
// digest, with its patch update selected, and returns the file's path.
func pinnedApp(t *testing.T) (*Root, string) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir) // so that messages show a short path
	path := filepath.Join(dir, "compose.yaml")
	if err := os.WriteFile(path, []byte("services:\n  cache:\n    image: redis:7.2.4@"+oldDigest+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	images, err := compose.NewScanner(nil).Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	images[0].UpdatePatch, images[0].NewVersion = "7.2.5", "7.2.5"
	r := NewRoot(&config.Config{AutoSelectMax: "major"})
	r.images = images
	runApp(t, r)
	return r, path
}

// waitForLookups waits until saving has stopped looking up digests.
func waitForLookups(t *testing.T, r *Root) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var lookingUp bool
		onUI(r, func() { lookingUp = r.lookingUp })
		if !lookingUp {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the digest lookups didn't end")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSaveLooksUpDigestsInTheBackground(t *testing.T) {
	gate := make(chan struct{})
	fakeLookups(t, func(images []compose.ContainerImage) (map[string]string, error) {
		<-gate
		return map[string]string{"redis:7.2.5": newDigest}, nil
	})
	r, path := pinnedApp(t)

	// The UI keeps working while the digests are looked up: onUI returns,
	// and the screen says what's going on.
	var shown string
	onUI(r, func() {
		r.saveChanges()
		shown = screenText(t, r)
	})
	if !strings.Contains(shown, "Looking up the digests of the new versions") {
		t.Errorf("the screen doesn't say that digests are looked up:\n%s", shown)
	}
	onUI(r, func() {
		r.saveChanges()
		shown = screenText(t, r)
	})
	if !strings.Contains(shown, "Wait for the digests to be looked up.") {
		t.Errorf("saving again during the lookups didn't say to wait:\n%s", shown)
	}
	if data, _ := os.ReadFile(path); strings.Contains(string(data), "7.2.5") {
		t.Errorf("saved before the digests were looked up:\n%s", data)
	}

	close(gate)
	waitForLookups(t, r)
	var digest, current string
	onUI(r, func() {
		shown = screenText(t, r)
		digest, current = r.images[0].Digest, r.images[0].CurrentVersion
	})
	if !strings.Contains(shown, "Saved 1 update.") {
		t.Errorf("the screen doesn't show that the update was saved:\n%s", shown)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "services:\n  cache:\n    image: redis:7.2.5@" + newDigest + "\n"; string(data) != want {
		t.Errorf("compose file is\n%s\nwant\n%s", data, want)
	}
	if digest != newDigest || current != "7.2.5" {
		t.Errorf("cache is %s@%s after saving, want 7.2.5@%s", current, digest, newDigest)
	}
}

func TestSaveShowsFailedDigestLookups(t *testing.T) {
	fakeLookups(t, func([]compose.ContainerImage) (map[string]string, error) {
		return nil, errors.New("can't update cache: looking up the digest of redis:7.2.5: registry is down")
	})
	r, path := pinnedApp(t)

	onUI(r, func() { r.saveChanges() })
	waitForLookups(t, r)
	var shown string
	onUI(r, func() { shown = screenText(t, r) })
	if !strings.Contains(shown, "Nothing was saved") || !strings.Contains(shown, "registry is down") {
		t.Errorf("the screen doesn't show why nothing was saved:\n%s", shown)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "redis:7.2.4@"+oldDigest) {
		t.Errorf("a failed save changed the compose file:\n%s", data)
	}
}
