package compose

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServiceSetupRedactsSecrets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "compose.yaml")
	content := `x-common: &common
  restart: unless-stopped
services:
  db:
    <<: *common
    image: postgres:${PG_VERSION:-16}
    environment:
      POSTGRES_USER: app
      POSTGRES_PASSWORD: hunter2
      POSTGRES_HOST_AUTH_METHOD: md5
      APP_DB_PASSWORD: ${DB_PASSWORD}
      DATABASE_URL: postgres://app:hunter2@db:5432/app
    volumes:
      - pgdata:/var/lib/postgresql/data
  cache:
    image: redis:7.2
    command: redis-server --requirepass hunter3 --maxmemory 100mb
    labels:
      - traefik.http.middlewares.auth.basicauth.users=admin:$$apr1$$xyz
      - traefik.enable=true
  worker:
    image: app/worker:1.0
    command: ["worker", "--api-token", "hunter4", "--concurrency", "4"]
    environment:
      - SECRET_KEY=hunter5
      - LOG_LEVEL=debug
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	for service, want := range map[string][]string{
		"db": {
			"restart: unless-stopped", // from the merged anchor
			"image: postgres:${PG_VERSION:-16}",
			"POSTGRES_USER: app",
			"POSTGRES_PASSWORD: <redacted>",
			"POSTGRES_HOST_AUTH_METHOD: md5",
			"APP_DB_PASSWORD: ${DB_PASSWORD}",
			"DATABASE_URL: postgres://<redacted>@db:5432/app",
			"pgdata:/var/lib/postgresql/data",
		},
		"cache": {
			"command: redis-server --requirepass <redacted> --maxmemory 100mb",
			"traefik.http.middlewares.auth.basicauth.users=<redacted>",
			"traefik.enable=true",
		},
		"worker": {
			"- --api-token\n        - <redacted>",
			"- --concurrency\n        - \"4\"",
			"SECRET_KEY=<redacted>",
			"LOG_LEVEL=debug",
		},
	} {
		t.Run(service, func(t *testing.T) {
			setup, err := ServiceSetup(path, service)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range want {
				if !strings.Contains(setup, s) {
					t.Errorf("expected %q in:\n%s", s, setup)
				}
			}
			for _, secret := range []string{"hunter", "apr1"} {
				if strings.Contains(setup, secret) {
					t.Errorf("secret %q left in:\n%s", secret, setup)
				}
			}
		})
	}

	if _, err := ServiceSetup(path, "missing"); err == nil {
		t.Error("expected an error for a service that isn't in the file")
	}
}
