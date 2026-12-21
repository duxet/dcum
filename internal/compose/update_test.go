package compose

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// scan writes files to a new directory and scans it. It returns the
// directory and the images found.
func scan(t *testing.T, files map[string]string) (string, []ContainerImage) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	images, err := NewScanner(nil).Scan(dir)
	if err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	return dir, images
}

func selectVersions(t *testing.T, images []ContainerImage, versions map[string]string) {
	t.Helper()
	for service, version := range versions {
		i := slices.IndexFunc(images, func(img ContainerImage) bool { return img.ServiceName == service })
		if i < 0 {
			t.Fatalf("service %s wasn't scanned", service)
		}
		images[i].NewVersion = version
	}
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want {
		t.Errorf("%s is\n%s\nwant\n%s", filepath.Base(path), data, want)
	}
}

func TestUpdateImagesChangesOnlySelectedServices(t *testing.T) {
	content := `services:
  alpine-redis:
    image: redis:7.0.0-alpine
  redis:
    image: redis:7.0.0 # pinned
  bitnami:
    image: bitnami/redis:7.0.0
  web:
    image: nginx:1.25.0
  web2:
    image: nginx:1.25.0
  single:
    image: 'caddy:2.7.0'
  double:
    image: "postgres:16.4"
  flow: {image: alpine:3.19.0, restart: always}
`
	want := `services:
  alpine-redis:
    image: redis:7.0.0-alpine
  redis:
    image: redis:7.0.15 # pinned
  bitnami:
    image: bitnami/redis:7.0.0
  web:
    image: nginx:1.25.5
  web2:
    image: nginx:1.25.0
  single:
    image: 'caddy:2.8.4'
  double:
    image: "postgres:16.6"
  flow: {image: alpine:3.20.3, restart: always}
`
	dir, images := scan(t, map[string]string{"docker-compose.yml": content})
	selectVersions(t, images, map[string]string{"redis": "7.0.15", "web": "1.25.5", "single": "2.8.4", "double": "16.6", "flow": "3.20.3"})

	if err := NewScanner(nil).UpdateImages(images, nil); err != nil {
		t.Fatalf("UpdateImages failed: %v", err)
	}
	assertFile(t, filepath.Join(dir, "docker-compose.yml"), want)
}

func TestUpdateImagesThroughAnchors(t *testing.T) {
	content := `x-app: &app
  image: myorg/app:1.2.0
  restart: always
x-db-image: &db-image postgres:16.4
services:
  api:
    <<: *app
    command: api
  worker:
    <<: *app
    command: worker
  db:
    image: *db-image
`
	dir, images := scan(t, map[string]string{"docker-compose.yml": content})
	selectVersions(t, images, map[string]string{"api": "1.3.0", "worker": "1.3.0", "db": "16.6"})
	if err := NewScanner(nil).UpdateImages(images, nil); err != nil {
		t.Fatalf("UpdateImages failed: %v", err)
	}
	want := strings.NewReplacer("app:1.2.0", "app:1.3.0", "postgres:16.4", "postgres:16.6").Replace(content)
	assertFile(t, filepath.Join(dir, "docker-compose.yml"), want)

	// Services that share an image can't get different versions.
	dir, images = scan(t, map[string]string{"docker-compose.yml": content})
	selectVersions(t, images, map[string]string{"api": "1.3.0", "worker": "2.0.0"})
	err := NewScanner(nil).UpdateImages(images, nil)
	if err == nil || !strings.Contains(err.Error(), "they share one image") {
		t.Errorf("got error %v, want one about the shared image", err)
	}
	assertFile(t, filepath.Join(dir, "docker-compose.yml"), content)
}

func TestUpdateImagesRefusesWhatItCantChange(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		select_ map[string]string
		change  func(dir string) // run after scanning
		wantErr string
	}{
		{
			name:    "version from a variable without a .env entry",
			files:   map[string]string{"docker-compose.yml": "services:\n  tools:\n    image: alpine:${ALPINE_TAG:-3.19.0}\n"},
			select_: map[string]string{"tools": "3.19.1"},
			wantErr: "set ALPINE_TAG in the .env file",
		},
		{
			name: "variable with more in the tag",
			files: map[string]string{
				"docker-compose.yml": "services:\n  cache:\n    image: redis:${REDIS_VERSION}-alpine\n",
				".env":               "REDIS_VERSION=7.0.0\n",
			},
			select_: map[string]string{"cache": "7.0.15-alpine"},
			wantErr: "comes from ${REDIS_VERSION}-alpine, which dcum can't change",
		},
		{
			name: "image set in another file",
			files: map[string]string{
				"docker-compose.yml": "services:\n  web:\n    extends:\n      file: base.yml\n      service: web\n",
				"base.yml":           "services:\n  web:\n    image: nginx:1.25.0\n",
			},
			select_: map[string]string{"web": "1.25.5"},
			wantErr: "its image isn't set in this file",
		},
		{
			name:    "block scalar",
			files:   map[string]string{"docker-compose.yml": "services:\n  web:\n    image: >-\n      nginx:1.25.0\n"},
			select_: map[string]string{"web": "1.25.5"},
			wantErr: "can't edit how its image nginx:1.25.0 is written",
		},
		{
			name:    "file changed since the scan",
			files:   map[string]string{"docker-compose.yml": "services:\n  web:\n    image: nginx:1.25.0\n"},
			select_: map[string]string{"web": "1.25.5"},
			change: func(dir string) {
				_ = os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte("services:\n  web:\n    image: nginx:1.26.0\n"), 0644)
			},
			wantErr: "now sets its image to nginx:1.26.0, not version 1.25.0",
		},
		{
			name:    "service removed since the scan",
			files:   map[string]string{"docker-compose.yml": "services:\n  web:\n    image: nginx:1.25.0\n"},
			select_: map[string]string{"web": "1.25.5"},
			change: func(dir string) {
				_ = os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte("services:\n  proxy:\n    image: nginx:1.25.0\n"), 0644)
			},
			wantErr: "its image isn't set in this file",
		},
		{
			name:    "file broken since the scan",
			files:   map[string]string{"docker-compose.yml": "services:\n  web:\n    image: nginx:1.25.0\n"},
			select_: map[string]string{"web": "1.25.5"},
			change: func(dir string) {
				_ = os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte("services:\n  web:\n    image: [nginx:1.25.0\n"), 0644)
			},
			wantErr: "docker-compose.yml: yaml:",
		},
		{
			name: "variable removed from .env since the scan",
			files: map[string]string{
				"docker-compose.yml": "services:\n  app:\n    image: myorg/app:${APP_VERSION}\n",
				".env":               "APP_VERSION=1.2.0\n",
			},
			select_: map[string]string{"app": "1.3.0"},
			change: func(dir string) {
				_ = os.WriteFile(filepath.Join(dir, ".env"), []byte("# APP_VERSION=1.2.0\n"), 0644)
			},
			wantErr: "APP_VERSION isn't set in the file",
		},
		{
			name:    "whole image from a variable",
			files:   map[string]string{"docker-compose.yml": "services:\n  web:\n    image: ${WEB_IMAGE:-nginx:1.25.0}\n"},
			select_: map[string]string{"web": "1.25.5"},
			wantErr: "can't update web",
		},
		{
			name: "no file is written when one service fails",
			files: map[string]string{
				"docker-compose.yml": "services:\n  app:\n    image: myorg/app:${APP_VERSION}\n  tools:\n    image: alpine:${ALPINE_TAG:-3.19.0}\n",
				".env":               "APP_VERSION=1.2.0\n",
			},
			select_: map[string]string{"app": "1.3.0", "tools": "3.19.1"},
			wantErr: "can't update tools",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir, images := scan(t, tc.files)
			selectVersions(t, images, tc.select_)
			if tc.change != nil {
				tc.change(dir)
			}
			before := make(map[string]string)
			for name := range tc.files {
				data, _ := os.ReadFile(filepath.Join(dir, name))
				before[name] = string(data)
			}

			err := NewScanner(nil).UpdateImages(images, nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got error %v, want one containing %q", err, tc.wantErr)
			}
			for name, content := range before {
				assertFile(t, filepath.Join(dir, name), content)
			}
		})
	}
}

func TestUpdateImagesEnvFile(t *testing.T) {
	compose := "services:\n  app:\n    image: myorg/app:${APP_VERSION}\n  worker:\n    image: myorg/app:${APP_VERSION:-latest}\n  other:\n    image: myorg/other:${OTHER_VERSION}\n"
	env := "# versions\nexport APP_VERSION=\"1.2.0\" # pinned\nOTHER_VERSION=1.2.0\n"

	dir, images := scan(t, map[string]string{"docker-compose.yml": compose, ".env": env})
	selectVersions(t, images, map[string]string{"app": "1.3.0", "worker": "1.3.0"})
	if err := NewScanner(nil).UpdateImages(images, nil); err != nil {
		t.Fatalf("UpdateImages failed: %v", err)
	}
	assertFile(t, filepath.Join(dir, ".env"), "# versions\nexport APP_VERSION=\"1.3.0\" # pinned\nOTHER_VERSION=1.2.0\n")
	assertFile(t, filepath.Join(dir, "docker-compose.yml"), compose)

	for _, tc := range []struct {
		name    string
		select_ map[string]string
		current string // overrides the scanned version of app
		wantErr string
	}{
		{"shared variable, different versions", map[string]string{"app": "1.3.0", "worker": "2.0.0"}, "", "they share APP_VERSION"},
		{"value differs from the scan", map[string]string{"app": "1.3.0"}, "1.1.0", "APP_VERSION is 1.2.0 in the file, but the image uses 1.1.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, images := scan(t, map[string]string{"docker-compose.yml": compose, ".env": env})
			selectVersions(t, images, tc.select_)
			if tc.current != "" {
				images[slices.IndexFunc(images, func(img ContainerImage) bool { return img.ServiceName == "app" })].CurrentVersion = tc.current
			}
			err := NewScanner(nil).UpdateImages(images, nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got error %v, want one containing %q", err, tc.wantErr)
			}
			assertFile(t, filepath.Join(dir, ".env"), env)
		})
	}
}

func TestUpdateImagesKeepsHowFilesAreWritten(t *testing.T) {
	for _, tc := range []struct {
		name        string
		files, want map[string]string
	}{
		{
			name:  "Windows line endings",
			files: map[string]string{"compose.yaml": "services:\r\n  web:\r\n    image: 'nginx:1.25.0'\r\n    restart: always\r\n"},
			want:  map[string]string{"compose.yaml": "services:\r\n  web:\r\n    image: 'nginx:1.25.5'\r\n    restart: always\r\n"},
		},
		{
			name:  "byte order mark",
			files: map[string]string{"compose.yaml": "\ufeffservices:\n  web:\n    image: nginx:1.25.0\n"},
			want:  map[string]string{"compose.yaml": "\ufeffservices:\n  web:\n    image: nginx:1.25.5\n"},
		},
		{
			name:  "no newline at the end",
			files: map[string]string{"compose.yaml": "services:\n  web:\n    image: nginx:1.25.0"},
			want:  map[string]string{"compose.yaml": "services:\n  web:\n    image: nginx:1.25.5"},
		},
		{
			name:  "characters of several bytes before the image",
			files: map[string]string{"compose.yaml": "# zażółć 🐳\nservices:\n  web: {hostname: \"żółw-🐢\", image: \"nginx:1.25.0\"} # ł\n"},
			want:  map[string]string{"compose.yaml": "# zażółć 🐳\nservices:\n  web: {hostname: \"żółw-🐢\", image: \"nginx:1.25.5\"} # ł\n"},
		},
		{
			name:  "image merged from a list of anchors",
			files: map[string]string{"compose.yaml": "x-a: &a\n  restart: always\nx-b: &b\n  image: nginx:1.25.0\nservices:\n  web:\n    <<: [*a, *b]\n"},
			want:  map[string]string{"compose.yaml": "x-a: &a\n  restart: always\nx-b: &b\n  image: nginx:1.25.5\nservices:\n  web:\n    <<: [*a, *b]\n"},
		},
		{
			name:  "service's own image over a merged one",
			files: map[string]string{"compose.yaml": "x-b: &b\n  image: nginx:1.25.0\nservices:\n  web:\n    <<: *b\n    image: caddy:2.7.0\n"},
			want:  map[string]string{"compose.yaml": "x-b: &b\n  image: nginx:1.25.0\nservices:\n  web:\n    <<: *b\n    image: caddy:1.25.5\n"},
		},
		{
			name:  "registry from a variable",
			files: map[string]string{"compose.yaml": "services:\n  web:\n    image: ${REGISTRY:-localhost:5000}/nginx:1.25.0\n"},
			want:  map[string]string{"compose.yaml": "services:\n  web:\n    image: ${REGISTRY:-localhost:5000}/nginx:1.25.5\n"},
		},
		{
			name: ".env with Windows line endings",
			files: map[string]string{
				"compose.yaml": "services:\n  web:\n    image: nginx:$WEB_VERSION\n",
				".env":         "WEB_VERSION=1.25.0\r\nOTHER=1.25.0\r\n",
			},
			want: map[string]string{".env": "WEB_VERSION=1.25.5\r\nOTHER=1.25.0\r\n"},
		},
		{
			// Only the last definition counts, and similar names don't.
			name: ".env that sets the variable twice",
			files: map[string]string{
				"compose.yaml": "services:\n  web:\n    image: nginx:${WEB_VERSION}\n",
				".env":         "WEB_VERSION=1.24.0\nWEB_VERSION = '1.25.0'  # current\nMY_WEB_VERSION=1.25.0\nWEB_VERSION_OLD=1.25.0\n# WEB_VERSION=1.25.0\n",
			},
			want: map[string]string{".env": "WEB_VERSION=1.24.0\nWEB_VERSION = '1.25.5'  # current\nMY_WEB_VERSION=1.25.0\nWEB_VERSION_OLD=1.25.0\n# WEB_VERSION=1.25.0\n"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, images := scan(t, tc.files)
			selectVersions(t, images, map[string]string{"web": "1.25.5"})
			if err := NewScanner(nil).UpdateImages(images, nil); err != nil {
				t.Fatalf("UpdateImages failed: %v", err)
			}
			for name, content := range tc.files {
				if want, ok := tc.want[name]; ok {
					content = want
				}
				assertFile(t, filepath.Join(dir, name), content)
			}
		})
	}
}

func TestUpdateImagesKeepsFilePermissions(t *testing.T) {
	dir, images := scan(t, map[string]string{
		"compose.yaml": "services:\n  web:\n    image: nginx:${WEB_VERSION}\n",
		".env":         "WEB_VERSION=1.25.0\nDB_PASSWORD=secret\n",
	})
	path := filepath.Join(dir, ".env")
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	selectVersions(t, images, map[string]string{"web": "1.25.5"})
	if err := NewScanner(nil).UpdateImages(images, nil); err != nil {
		t.Fatalf("UpdateImages failed: %v", err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode() != before.Mode() {
		t.Errorf(".env has mode %v after saving, want %v", after.Mode(), before.Mode())
	}
	assertFile(t, path, "WEB_VERSION=1.25.5\nDB_PASSWORD=secret\n")
}

func TestUpdateImagesInSeveralFiles(t *testing.T) {
	content := "services:\n  web:\n    image: nginx:1.25.0\n"
	dirA, imagesA := scan(t, map[string]string{"compose.yaml": content})
	dirB, imagesB := scan(t, map[string]string{"compose.yaml": content})
	images := append(imagesA, imagesB...)
	images[0].NewVersion, images[1].NewVersion = "1.25.5", "1.27.4"

	// If one of the files is gone, the other isn't written either.
	pathA, pathB := filepath.Join(dirA, "compose.yaml"), filepath.Join(dirB, "compose.yaml")
	if err := os.Remove(pathB); err != nil {
		t.Fatal(err)
	}
	if err := NewScanner(nil).UpdateImages(images, nil); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("got error %v, want one about the missing file", err)
	}
	assertFile(t, pathA, content)

	if err := os.WriteFile(pathB, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	if err := NewScanner(nil).UpdateImages(images, nil); err != nil {
		t.Fatalf("UpdateImages failed: %v", err)
	}
	assertFile(t, pathA, "services:\n  web:\n    image: nginx:1.25.5\n")
	assertFile(t, pathB, "services:\n  web:\n    image: nginx:1.27.4\n")
}
