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

func TestLoadBreakingChanges(t *testing.T) {
	isolate(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.BreakingChanges.Mode != BreakingChangesDisabled || cfg.BreakingChanges.Provider != ProviderAnthropic || cfg.BreakingChanges.Model != DefaultBreakingChangesModel {
		t.Errorf("expected checks disabled with %s by default, got mode %q and model %q", DefaultBreakingChangesModel, cfg.BreakingChanges.Mode, cfg.BreakingChanges.Model)
	}

	isolate(t)
	dir := t.TempDir()
	t.Chdir(dir)
	writeFile(t, filepath.Join(dir, "dcum.yaml"), "breaking_changes:\n  mode: Auto\n  model: claude-sonnet-5-5\n")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.BreakingChanges.Mode != BreakingChangesAuto || cfg.BreakingChanges.Model != "claude-sonnet-5-5" {
		t.Errorf("expected auto with claude-sonnet-5-5, got mode %q and model %q", cfg.BreakingChanges.Mode, cfg.BreakingChanges.Model)
	}

	isolate(t)
	t.Setenv("DCUM_BREAKING_CHANGES_MODE", "manual")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.BreakingChanges.Mode != BreakingChangesManual {
		t.Errorf("expected manual from DCUM_BREAKING_CHANGES_MODE, got %q", cfg.BreakingChanges.Mode)
	}

	isolate(t)
	t.Setenv("DCUM_BREAKING_CHANGES_MODE", "always")
	if _, err := Load(); err == nil {
		t.Error("expected an error for an invalid breaking_changes.mode")
	}
}

func TestLoadBreakingChangesProviders(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	t.Chdir(dir)
	writeFile(t, filepath.Join(dir, "dcum.yaml"), "breaking_changes:\n  mode: manual\n  provider: OpenAI\n  model: qwen3\n  base_url: http://localhost:11434/v1\n")
	t.Setenv("DCUM_BREAKING_CHANGES_API_KEY", "sk-test")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bc := cfg.BreakingChanges
	if bc.Provider != ProviderOpenAI || bc.Model != "qwen3" || bc.BaseURL != "http://localhost:11434/v1" || bc.APIKey != "sk-test" {
		t.Errorf("unexpected settings: %+v", bc)
	}

	for name, file := range map[string]string{
		"no model":         "breaking_changes:\n  mode: auto\n  provider: openai\n",
		"unknown provider": "breaking_changes:\n  mode: auto\n  provider: gemini\n  model: x\n",
		"bad base URL":     "breaking_changes:\n  mode: auto\n  provider: openai\n  model: x\n  base_url: localhost:11434\n",
	} {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			dir := t.TempDir()
			t.Chdir(dir)
			writeFile(t, filepath.Join(dir, "dcum.yaml"), file)
			if _, err := Load(); err == nil {
				t.Error("expected an error")
			}
		})
	}

	// Without checks, a provider without a model isn't an error.
	isolate(t)
	dir = t.TempDir()
	t.Chdir(dir)
	writeFile(t, filepath.Join(dir, "dcum.yaml"), "breaking_changes:\n  provider: openai\n")
	if _, err := Load(); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}
