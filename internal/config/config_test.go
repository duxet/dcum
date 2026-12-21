package config

import (
	"os"
	"path/filepath"
	"slices"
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

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadIgnoresBinaryInWorkingDirectory(t *testing.T) {
	isolate(t)
	// Running ./dcum from the directory it was built in.
	dir := t.TempDir()
	t.Chdir(dir)
	writeFile(t, filepath.Join(dir, "dcum"), "\x7fELF\x02\x01\x01\x00\xff\xfe")
	writeFile(t, filepath.Join(os.Getenv("HOME"), ".config", "dcum", "dcum.yaml"),
		"exclude_patterns:\n  - \"**/_unused/**\"\n")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(cfg.ExcludePatterns, []string{"**/_unused/**"}) {
		t.Errorf("expected the patterns from ~/.config/dcum/dcum.yaml, got %q", cfg.ExcludePatterns)
	}
}

func TestLoadPrefersWorkingDirectoryConfig(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	t.Chdir(dir)
	writeFile(t, filepath.Join(dir, "dcum.yml"), "autoselect_max: patch\n")
	writeFile(t, filepath.Join(os.Getenv("HOME"), ".config", "dcum", "dcum.yaml"), "autoselect_max: minor\n")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.AutoSelectMax != "patch" {
		t.Errorf("expected %q from ./dcum.yml, got %q", "patch", cfg.AutoSelectMax)
	}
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

func TestLoadCacheTTL(t *testing.T) {
	for _, tc := range []struct {
		env  string // DCUM_CACHE_TTL; empty values are ignored
		want time.Duration
	}{
		{"", time.Hour},
		{" 12h ", 12 * time.Hour},
		{"90m", 90 * time.Minute},
		{"0", 0},
	} {
		t.Run(tc.env, func(t *testing.T) {
			isolate(t)
			t.Setenv("DCUM_CACHE_TTL", tc.env)

			cfg, err := Load()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.CacheTTL != tc.want {
				t.Errorf("expected %v, got %v", tc.want, cfg.CacheTTL)
			}
		})
	}
}

func TestLoadCacheTTLInvalid(t *testing.T) {
	// A number without a unit is rejected rather than read as nanoseconds.
	for _, env := range []string{"3600", "-5m", "soon"} {
		t.Run(env, func(t *testing.T) {
			isolate(t)
			t.Setenv("DCUM_CACHE_TTL", env)

			if _, err := Load(); err == nil {
				t.Errorf("expected error for cache_ttl %q", env)
			}
		})
	}
}

func TestLoadNestedSettingFromEnv(t *testing.T) {
	isolate(t)
	t.Setenv("DCUM_UI_SHOW_CONTAINER", "true")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.UI.ShowContainer {
		t.Error("expected DCUM_UI_SHOW_CONTAINER=true to set ui.show_container")
	}
}

func TestLoadWebPasswordFromEnv(t *testing.T) {
	isolate(t)
	t.Setenv("DCUM_WEB_PASSWORD", "s3cret")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Web.Password != "s3cret" {
		t.Errorf("expected the password from DCUM_WEB_PASSWORD, got %q", cfg.Web.Password)
	}
}

func TestLoadDefaults(t *testing.T) {
	isolate(t)
	t.Chdir(t.TempDir())

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := []string{"**/node_modules/**", "**/.git/**", "**/vendor/**"}; !slices.Equal(cfg.ExcludePatterns, want) {
		t.Errorf("expected default exclude patterns %q, got %q", want, cfg.ExcludePatterns)
	}
	if cfg.UI.ShowContainer {
		t.Error("expected the container column to be off by default")
	}
	if cfg.Web.Password != "" {
		t.Errorf("expected no default password, got %q", cfg.Web.Password)
	}
}

func TestLoadAllSettingsFromFile(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	t.Chdir(dir)
	writeFile(t, filepath.Join(dir, "dcum.yaml"), `exclude_patterns:
  - "**/old/**"
  - "backup/**"
autoselect_max: Minor
cache_ttl: 90m
ui:
  show_container: true
web:
  password: s3cret
`)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The patterns replace the default ones.
	if want := []string{"**/old/**", "backup/**"}; !slices.Equal(cfg.ExcludePatterns, want) {
		t.Errorf("expected exclude patterns %q, got %q", want, cfg.ExcludePatterns)
	}
	if cfg.AutoSelectMax != "minor" || cfg.CacheTTL != 90*time.Minute || !cfg.UI.ShowContainer || cfg.Web.Password != "s3cret" {
		t.Errorf("expected the settings from dcum.yaml, got %+v", cfg)
	}
}

func TestLoadPrefersEnvOverFile(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	t.Chdir(dir)
	writeFile(t, filepath.Join(dir, "dcum.yaml"), "autoselect_max: patch\ncache_ttl: 2h\nweb:\n  password: from-file\n")
	t.Setenv("DCUM_AUTOSELECT_MAX", "minor")
	t.Setenv("DCUM_WEB_PASSWORD", "from-env")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.AutoSelectMax != "minor" || cfg.Web.Password != "from-env" {
		t.Errorf("expected autoselect_max and the password from the environment, got %q and %q", cfg.AutoSelectMax, cfg.Web.Password)
	}
	if cfg.CacheTTL != 2*time.Hour {
		t.Errorf("expected cache_ttl 2h from the file, got %v", cfg.CacheTTL)
	}
}

func TestLoadExampleConfig(t *testing.T) {
	example, err := os.ReadFile(filepath.Join("..", "..", "dcum.yaml.example"))
	if err != nil {
		t.Fatal(err)
	}
	isolate(t)
	dir := t.TempDir()
	t.Chdir(dir)
	writeFile(t, filepath.Join(dir, "dcum.yaml"), string(example))

	cfg, err := Load()
	if err != nil {
		t.Fatalf("dcum.yaml.example doesn't load: %v", err)
	}
	if !slices.Contains(cfg.ExcludePatterns, "**/.venv/**") {
		t.Errorf("expected the example's exclude patterns, got %q", cfg.ExcludePatterns)
	}
}

func TestLoadBrokenFile(t *testing.T) {
	for name, content := range map[string]string{
		"not YAML":   "exclude_patterns: [\n",
		"wrong type": "ui:\n  show_container: sometimes\n",
	} {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			dir := t.TempDir()
			t.Chdir(dir)
			writeFile(t, filepath.Join(dir, "dcum.yaml"), content)

			if cfg, err := Load(); err == nil {
				t.Errorf("expected an error, got %+v", cfg)
			}
		})
	}
}

func TestFindConfigFileOrder(t *testing.T) {
	isolate(t)
	dir, home := t.TempDir(), os.Getenv("HOME")
	t.Chdir(dir)

	// Each file takes precedence over the ones before it.
	for _, tc := range []struct{ path, want string }{
		{filepath.Join(home, "dcum.yml"), filepath.Join(home, "dcum.yml")},
		{filepath.Join(home, "dcum.yaml"), filepath.Join(home, "dcum.yaml")},
		{filepath.Join(home, ".config", "dcum", "dcum.yaml"), filepath.Join(home, ".config", "dcum", "dcum.yaml")},
		{filepath.Join(dir, "dcum.yml"), "dcum.yml"},
		{filepath.Join(dir, "dcum.yaml"), "dcum.yaml"},
	} {
		writeFile(t, tc.path, "")
		if got := findConfigFile(); got != tc.want {
			t.Errorf("after adding %s: expected %q, got %q", tc.path, tc.want, got)
		}
	}
}

func TestFindConfigFileIgnoresDirectories(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.Mkdir(filepath.Join(dir, "dcum.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(os.Getenv("HOME"), "dcum.yaml")
	writeFile(t, want, "")

	if got := findConfigFile(); got != want {
		t.Errorf("expected %q, got %q", want, got)
	}
}
