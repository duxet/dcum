package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/viper"
)

// isolate keeps Load from reading config files in the user's home directory.
func isolate(t *testing.T) {
	t.Helper()
	viper.Reset()
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(viper.Reset)
}

func TestLoadAutoSelectMaxDefault(t *testing.T) {
	isolate(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.AutoSelectMax != "major" {
		t.Errorf("expected default %q, got %q", "major", cfg.AutoSelectMax)
	}
}

func TestLoadAutoSelectMaxFromEnv(t *testing.T) {
	isolate(t)
	t.Setenv("DCUM_AUTOSELECT_MAX", " Minor ")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.AutoSelectMax != "minor" {
		t.Errorf("expected %q, got %q", "minor", cfg.AutoSelectMax)
	}
}

func TestLoadAutoSelectMaxInvalid(t *testing.T) {
	isolate(t)
	t.Setenv("DCUM_AUTOSELECT_MAX", "minro")

	if _, err := Load(); err == nil {
		t.Fatal("expected error for invalid autoselect_max")
	}
}

func TestLoadCacheTTLDefault(t *testing.T) {
	isolate(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.CacheTTL != 6*time.Hour {
		t.Errorf("expected default %v, got %v", 6*time.Hour, cfg.CacheTTL)
	}
}

func TestLoadCacheTTLFromEnv(t *testing.T) {
	tests := []struct {
		env  string
		want time.Duration
	}{
		{env: "30m", want: 30 * time.Minute},
		{env: " 1h30m ", want: 90 * time.Minute},
		{env: "0", want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.env, func(t *testing.T) {
			isolate(t)
			t.Setenv("DCUM_CACHE_TTL", tt.env)

			cfg, err := Load()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.CacheTTL != tt.want {
				t.Errorf("expected %v, got %v", tt.want, cfg.CacheTTL)
			}
		})
	}
}

func TestLoadCacheTTLInvalid(t *testing.T) {
	for _, env := range []string{"soon", "3600", "-1h", "1d"} {
		t.Run(env, func(t *testing.T) {
			isolate(t)
			t.Setenv("DCUM_CACHE_TTL", env)

			if _, err := Load(); err == nil {
				t.Fatalf("expected error for cache_ttl %q", env)
			}
		})
	}
}

// YAML numbers are durations only with a unit, so cache_ttl: 3600 is an error
// instead of 3600 nanoseconds.
func TestLoadCacheTTLFromFile(t *testing.T) {
	tests := []struct {
		yaml    string
		want    time.Duration
		wantErr bool
	}{
		{yaml: "cache_ttl: 45m", want: 45 * time.Minute},
		{yaml: "cache_ttl: 0", want: 0},
		{yaml: "cache_ttl: 3600", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.yaml, func(t *testing.T) {
			isolate(t)
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "dcum.yaml"), []byte(tt.yaml+"\n"), 0644); err != nil {
				t.Fatal(err)
			}
			t.Chdir(dir)

			cfg, err := Load()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got cache_ttl %v", cfg.CacheTTL)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.CacheTTL != tt.want {
				t.Errorf("expected %v, got %v", tt.want, cfg.CacheTTL)
			}
		})
	}
}
