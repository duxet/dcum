package compose

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	oldDigest   = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	newDigest   = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	otherDigest = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
)

// fakeDigests makes saving look up digests with lookup instead of asking a
// registry, and returns the image:tag of each lookup.
func fakeDigests(t *testing.T, lookup func(image, tag string) (string, error)) *[]string {
	t.Helper()
	var lookups []string
	old := lookupDigest
	lookupDigest = func(image, tag string) (string, error) {
		lookups = append(lookups, image+":"+tag)
		return lookup(image, tag)
	}
	t.Cleanup(func() { lookupDigest = old })
	return &lookups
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
	if err := NewScanner(nil).UpdateImages(images); err != nil {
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
	if want := []string{"redis:7.2.5"}; strings.Join(*lookups, ",") != strings.Join(want, ",") {
		t.Errorf("looked up %v, want %v", *lookups, want)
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
	if err := NewScanner(nil).UpdateImages(images); err != nil {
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
			wantErr: "the file now sets its image to redis:7.2.4@" + newDigest + "; restart dcum",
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
			fakeDigests(t, lookup)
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

			err := NewScanner(nil).UpdateImages(images)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got error %v, want one containing %q", err, tc.wantErr)
			}
			// Nothing is saved, not even the other services.
			for name, content := range before {
				assertFile(t, filepath.Join(dir, name), content)
			}
		})
	}
}
