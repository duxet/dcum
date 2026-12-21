package compose

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	oldDigest   = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	newDigest   = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	otherDigest = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
)

// lookupLog records the image:tag of each digest lookup.
type lookupLog struct {
	mu      sync.Mutex
	lookups []string
}

func (l *lookupLog) get() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Sorted(slices.Values(l.lookups))
}

// fakeDigests makes LookupDigests look up digests with lookup instead of
// asking a registry, and records the lookups.
func fakeDigests(t *testing.T, lookup func(image, tag string) (string, error)) *lookupLog {
	t.Helper()
	log := &lookupLog{}
	old := lookupDigest
	lookupDigest = func(image, tag string) (string, error) {
		log.mu.Lock()
		log.lookups = append(log.lookups, image+":"+tag)
		log.mu.Unlock()
		return lookup(image, tag)
	}
	t.Cleanup(func() { lookupDigest = old })
	return log
}

// save looks up the digests that saving images needs, then saves them, like
// the UIs do.
func save(images []ContainerImage) error {
	digests, err := LookupDigests(images)
	if err != nil {
		return err
	}
	return NewScanner(nil).UpdateImages(images, digests)
}

func TestSplitImage(t *testing.T) {
	for _, tc := range []struct {
		image, name, tag, digest string
	}{
		{"redis", "redis", "", ""},
		{"redis:7.2.4", "redis", "7.2.4", ""},
		{"redis:7.2.4@" + oldDigest, "redis", "7.2.4", oldDigest},
		{"redis@" + oldDigest, "redis", oldDigest, ""},
		{"localhost:5000/team/app:1.0@" + oldDigest, "localhost:5000/team/app", "1.0", oldDigest},
		{"localhost:5000/team/app@" + oldDigest, "localhost:5000/team/app", oldDigest, ""},
		{"redis:${REDIS_VERSION}@" + oldDigest, "redis", "${REDIS_VERSION}", oldDigest},
		// Neither a registry's port nor a variable's default is a tag.
		{"localhost:5000/team/app", "localhost:5000/team/app", "", ""},
		{"${IMAGE:-team/app:1.0}", "${IMAGE:-team/app:1.0}", "", ""},
		{"${REGISTRY:-localhost:5000}/team/app:1.0", "${REGISTRY:-localhost:5000}/team/app", "1.0", ""},
		{"redis:${REDIS_VERSION:-7.2.4}", "redis", "${REDIS_VERSION:-7.2.4}", ""},
	} {
		name, tag, digest := splitImage(tc.image)
		if name != tc.name || tag != tc.tag || digest != tc.digest {
			t.Errorf("splitImage(%q) = %q, %q, %q, want %q, %q, %q", tc.image, name, tag, digest, tc.name, tc.tag, tc.digest)
		}
	}
}

func TestScanDigestPinnedImage(t *testing.T) {
	_, images := scan(t, map[string]string{
		"compose.yaml": "services:\n  cache:\n    image: redis:7.2.4@" + oldDigest + "\n  db:\n    image: postgres@" + oldDigest + "\n",
	})
	if len(images) != 2 {
		t.Fatalf("got %d images, want 2", len(images))
	}
	cache, db := images[0], images[1]
	if cache.ImageName != "redis" || cache.CurrentVersion != "7.2.4" || cache.Digest != oldDigest {
		t.Errorf("got cache %s %s %s, want redis 7.2.4 %s", cache.ImageName, cache.CurrentVersion, cache.Digest, oldDigest)
	}
	// Without a tag, the digest shows as the version, like before.
	if db.ImageName != "postgres" || db.CurrentVersion != oldDigest || db.Digest != "" {
		t.Errorf("got db %s %s %q, want postgres %s and no digest", db.ImageName, db.CurrentVersion, db.Digest, oldDigest)
	}
}

func TestUpdateImagesDigestPinned(t *testing.T) {
	lookups := fakeDigests(t, func(image, tag string) (string, error) { return newDigest, nil })
	content := `services:
  cache:
    image: redis:7.2.4@` + oldDigest + `
  replica:
    image: "redis:7.2.4@` + oldDigest + `"
  web:
    image: nginx:1.25.0
`
	dir, images := scan(t, map[string]string{"compose.yaml": content})
	selectVersions(t, images, map[string]string{"cache": "7.2.5", "replica": "7.2.5", "web": "1.25.3"})
	if err := save(images); err != nil {
		t.Fatal(err)
	}
	assertFile(t, filepath.Join(dir, "compose.yaml"), `services:
  cache:
    image: redis:7.2.5@`+newDigest+`
  replica:
    image: "redis:7.2.5@`+newDigest+`"
  web:
    image: nginx:1.25.3
`)
	// Services with the same image and version share one lookup.
	if got, want := lookups.get(), []string{"redis:7.2.5"}; !slices.Equal(got, want) {
		t.Errorf("looked up %v, want %v", got, want)
	}

	// The saved images are pinned to the new digest, so that they can be
	// saved again, as the UIs do after looking up the updates that are left.
	for i := range images {
		if images[i].ServiceName != "web" && images[i].Digest != newDigest {
			t.Errorf("%s: got digest %s after saving, want %s", images[i].ServiceName, images[i].Digest, newDigest)
		}
		images[i].CurrentVersion, images[i].NewVersion = images[i].NewVersion, ""
	}
	fakeDigests(t, func(image, tag string) (string, error) { return otherDigest, nil })
	selectVersions(t, images, map[string]string{"cache": "7.2.6"})
	if err := save(images); err != nil {
		t.Fatalf("saving again: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "compose.yaml")); !strings.Contains(string(data), "image: redis:7.2.6@"+otherDigest+"\n") {
		t.Errorf("saving again didn't update cache:\n%s", data)
	}
}

func TestUpdateImagesDigestPinnedRefusals(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		select_ map[string]string
		lookup  func(image, tag string) (string, error)
		change  func(dir string) // run after scanning
		wantErr string
	}{
		{
			name:    "lookup fails",
			files:   map[string]string{"compose.yaml": "services:\n  cache:\n    image: redis:7.2.4@" + oldDigest + "\n  web:\n    image: nginx:1.25.0\n"},
			select_: map[string]string{"cache": "7.2.5", "web": "1.25.3"},
			lookup:  func(string, string) (string, error) { return "", errors.New("registry is down") },
			wantErr: "can't update cache: looking up the digest of redis:7.2.5: registry is down",
		},
		{
			name: "version from a variable",
			files: map[string]string{
				"compose.yaml": "services:\n  cache:\n    image: redis:${REDIS_VERSION}@" + oldDigest + "\n",
				".env":         "REDIS_VERSION=7.2.4\n",
			},
			wantErr: "its version comes from REDIS_VERSION, and dcum can't change both",
		},
		{
			name:  "digest changed since the scan",
			files: map[string]string{"compose.yaml": "services:\n  cache:\n    image: redis:7.2.4@" + oldDigest + "\n"},
			change: func(dir string) {
				path := filepath.Join(dir, "compose.yaml")
				if err := os.WriteFile(path, []byte("services:\n  cache:\n    image: redis:7.2.4@"+newDigest+"\n"), 0644); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "the file now sets its image to redis:7.2.4@" + newDigest + "; refresh to scan it again",
		},
		{
			name: "digest from a variable",
			files: map[string]string{
				"compose.yaml": "services:\n  cache:\n    image: redis:7.2.4@${REDIS_DIGEST}\n",
				".env":         "REDIS_DIGEST=" + oldDigest + "\n",
			},
			wantErr: "its digest comes from ${REDIS_DIGEST}, which dcum can't change",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lookup := tc.lookup
			if lookup == nil {
				lookup = func(string, string) (string, error) { return newDigest, nil }
			}
			lookups := fakeDigests(t, lookup)
			dir, images := scan(t, tc.files)
			if tc.change != nil {
				tc.change(dir)
			}
			before := map[string]string{}
			for name := range tc.files {
				data, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				before[name] = string(data)
			}
			versions := tc.select_
			if versions == nil {
				versions = map[string]string{"cache": "7.2.5"}
			}
			selectVersions(t, images, versions)

			err := save(images)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got error %v, want one containing %q", err, tc.wantErr)
			}
			// A save that's refused anyway doesn't wait on registries.
			if got := lookups.get(); tc.lookup == nil && len(got) > 0 {
				t.Errorf("looked up %v before refusing to save", got)
			}
			// Nothing is saved, not even the other services.
			for name, content := range before {
				assertFile(t, filepath.Join(dir, name), content)
			}
		})
	}
}

func TestLookupDigestsRunsLookupsAtOnce(t *testing.T) {
	// Each lookup waits until all three have started, which only works if
	// they run at the same time.
	var started sync.WaitGroup
	started.Add(3)
	fakeDigests(t, func(image, tag string) (string, error) {
		started.Done()
		started.Wait()
		return "sha256:" + strings.Repeat(tag[len(tag)-1:], 64), nil
	})
	var compose strings.Builder
	compose.WriteString("services:\n")
	for _, name := range []string{"a", "b", "c"} {
		compose.WriteString("  " + name + ":\n    image: team/" + name + ":1.0.0@" + oldDigest + "\n")
	}
	_, images := scan(t, map[string]string{"compose.yaml": compose.String()})
	selectVersions(t, images, map[string]string{"a": "1.0.1", "b": "1.0.2", "c": "1.0.3"})

	done := make(chan struct{})
	var digests map[string]string
	var err error
	go func() {
		defer close(done)
		digests, err = LookupDigests(images)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the lookups ran one after another")
	}
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"team/a:1.0.1": "sha256:" + strings.Repeat("1", 64),
		"team/b:1.0.2": "sha256:" + strings.Repeat("2", 64),
		"team/c:1.0.3": "sha256:" + strings.Repeat("3", 64),
	}
	if len(digests) != len(want) {
		t.Fatalf("got digests %v, want %v", digests, want)
	}
	for ref, digest := range want {
		if digests[ref] != digest {
			t.Errorf("got digest %s for %s, want %s", digests[ref], ref, digest)
		}
	}
	if !HasDigests(images, digests) {
		t.Error("HasDigests is false for the digests LookupDigests returned")
	}
}

func TestLookupDigestsOnlyForPinnedImages(t *testing.T) {
	lookups := fakeDigests(t, func(string, string) (string, error) { return newDigest, nil })
	_, images := scan(t, map[string]string{"compose.yaml": "services:\n  cache:\n    image: redis:7.2.4@" + oldDigest + "\n  web:\n    image: nginx:1.25.0\n"})
	selectVersions(t, images, map[string]string{"web": "1.25.3"})
	// Saving web needs no digest, so it needs no lookup.
	if digests, err := LookupDigests(images); err != nil || digests != nil {
		t.Errorf("got %v, %v, want no digests", digests, err)
	}
	if got := lookups.get(); len(got) > 0 {
		t.Errorf("looked up %v, want nothing", got)
	}
	if !HasDigests(images, nil) {
		t.Error("HasDigests is false, but saving web needs no digest")
	}
	// Saving cache does.
	selectVersions(t, images, map[string]string{"cache": "7.2.5"})
	if HasDigests(images, nil) {
		t.Error("HasDigests is true without the digest of redis:7.2.5")
	}
	if HasDigests(images, map[string]string{"redis:7.2.4": newDigest}) {
		t.Error("HasDigests is true with the digest of another version")
	}
	if err := NewScanner(nil).UpdateImages(images, nil); err == nil || !strings.Contains(err.Error(), "didn't look up the digest") {
		t.Errorf("saving without the digest: got %v, want an error", err)
	}
}
