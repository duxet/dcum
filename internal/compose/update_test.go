package compose

import (
	"errors"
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

func TestScanSetsSaveError(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("a", 64)
	_, images := scan(t, map[string]string{
		"docker-compose.yml": `include: [included.yml]
services:
  plain:
    image: nginx:1.25.0
  pinned:
    image: nginx:1.25.0` + digest + `
  env:
    image: nginx:${NGINX}
  env-pinned:
    image: nginx:${NGINX}` + digest + `
  default:
    image: nginx:${UNSET:-1.25.0}
  partial:
    image: nginx:${NGINX}-alpine
  indirect:
    image: nginx:${INDIRECT}
  whole:
    image: ${IMAGE}
  extended:
    extends: {file: base.yml, service: base}
`,
		"included.yml": "services:\n  included:\n    image: nginx:1.25.0\n",
		"base.yml":     "services:\n  base:\n    image: nginx:1.25.0\n",
		".env":         "NGINX=1.25.0\nINDIRECT=${NGINX}\nIMAGE=nginx:1.25.0\n",
	})
	want := map[string]string{
		"plain":      "",
		"pinned":     "",
		"env":        "",
		"env-pinned": "its image is pinned to a digest, but its version comes from NGINX, and dcum can't change both",
		"default":    "its version comes from ${UNSET:-1.25.0}; set UNSET in the .env file next to it so that dcum can change it",
		"partial":    "its version comes from ${NGINX}-alpine, which dcum can't change",
		// Refreshing doesn't help, so it isn't suggested.
		"indirect": "INDIRECT is ${NGINX} in the file, but the image uses 1.25.0",
		"whole":    "its image comes from ${IMAGE}, which dcum can't change",
		"included": "its image isn't set in this file",
		"extended": "its image isn't set in this file",
	}
	if len(images) != len(want) {
		t.Errorf("got %d images, want %d", len(images), len(want))
	}
	for _, img := range images {
		if img.SaveError != want[img.ServiceName] {
			t.Errorf("%s: got %q, want %q", img.ServiceName, img.SaveError, want[img.ServiceName])
		}
	}
}

func TestReadOnlyFilesCantBeSaved(t *testing.T) {
	content := "services:\n  app:\n    image: myorg/app:1.2.0\n  other:\n    image: myorg/other:${OTHER}\n"
	env := "OTHER=1.2.0\n"
	dir, images := scan(t, map[string]string{"docker-compose.yml": content, ".env": env})
	envPath := filepath.Join(dir, ".env")
	if err := os.Chmod(envPath, 0444); err != nil {
		t.Fatal(err)
	}
	if f, err := os.OpenFile(envPath, os.O_RDWR, 0); err == nil {
		f.Close()
		t.Skip("this user can write read-only files")
	}

	// The file became read-only after the scan: the compose file, which
	// comes first, isn't written either.
	selectVersions(t, images, map[string]string{"app": "1.3.0", "other": "1.3.0"})
	err := NewScanner(nil).UpdateImages(images, nil)
	if want := "can't write " + envPath + ": permission denied"; err == nil || err.Error() != want {
		t.Errorf("got error %v, want %s", err, want)
	}
	assertFile(t, filepath.Join(dir, "docker-compose.yml"), content)
	assertFile(t, envPath, env)

	// The next scan finds that it can't be saved.
	images, err = NewScanner(nil).Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, img := range images {
		if unsavable := img.SaveError != ""; unsavable != (img.ServiceName == "other") {
			t.Errorf("%s: got SaveError %q", img.ServiceName, img.SaveError)
		}
	}
}

func TestUpdateImagesPutsFilesBackWhenWritingFails(t *testing.T) {
	content := "services:\n  app:\n    image: myorg/app:1.2.0\n  other:\n    image: myorg/other:${OTHER}\n"
	env := "OTHER=1.2.0\n"
	diskFull := errors.New("no space left on device")

	for _, tc := range []struct {
		name        string
		restoreFail bool
	}{
		{"restored", false},
		{"restoring fails, too", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, images := scan(t, map[string]string{"docker-compose.yml": content, ".env": env})
			composePath, envPath := filepath.Join(dir, "docker-compose.yml"), filepath.Join(dir, ".env")
			selectVersions(t, images, map[string]string{"app": "1.3.0", "other": "1.3.0"})

			failed := false
			writeFile = func(path string, data []byte, perm os.FileMode) error {
				if path == envPath && !failed {
					failed = true
					_ = os.WriteFile(path, data[:3], perm) // a full disk leaves part of the file
					return &os.PathError{Op: "write", Path: path, Err: diskFull}
				}
				if failed && tc.restoreFail && path == composePath {
					return &os.PathError{Op: "write", Path: path, Err: diskFull}
				}
				return os.WriteFile(path, data, perm)
			}
			t.Cleanup(func() { writeFile = os.WriteFile })

			err := NewScanner(nil).UpdateImages(images, nil)
			if !errors.Is(err, diskFull) || errors.Is(err, ErrPartlySaved) != tc.restoreFail {
				t.Errorf("got error %v, want one about the disk, ErrPartlySaved: %v", err, tc.restoreFail)
			}
			assertFile(t, envPath, env)
			if !tc.restoreFail {
				assertFile(t, composePath, content)
			} else if !strings.Contains(err.Error(), "can't put "+composePath+" back") {
				t.Errorf("error %v doesn't name the file that stays changed", err)
			}
		})
	}
}

func TestScanSetsVersionSource(t *testing.T) {
	_, images := scan(t, map[string]string{
		"docker-compose.yml": `x-app: &app
  image: myorg/app:1.2.0
services:
  api:
    <<: *app
  worker:
    <<: *app
  other:
    image: myorg/app:1.2.0
  server:
    image: myorg/server:${VERSION}
  ml:
    image: myorg/ml:${VERSION}
  cli:
    image: myorg/cli:${CLI_VERSION}
  gpu:
    image: myorg/ml:${VERSION}-cuda
`,
		".env": "VERSION=1.2.0\nCLI_VERSION=1.2.0\n",
	})
	sources := make(map[string][]string) // VersionSource -> services
	for _, img := range images {
		sources[img.VersionSource] = append(sources[img.VersionSource], img.ServiceName)
		if (img.VersionSource == "") != (img.SaveError != "") {
			t.Errorf("%s: got source %q with SaveError %q, want exactly one", img.ServiceName, img.VersionSource, img.SaveError)
		}
	}
	var got []string
	for _, services := range sources {
		got = append(got, strings.Join(services, " "))
	}
	slices.Sort(got)
	if want := []string{"api worker", "cli", "gpu", "ml server", "other"}; !slices.Equal(got, want) {
		t.Errorf("got services %q by source, want %q", got, want)
	}
}
