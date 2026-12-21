package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/viper"
)

// Config holds the application configuration.
type Config struct {
	// ExcludePatterns is a list of glob patterns for files/directories to exclude from scanning
	ExcludePatterns []string `mapstructure:"exclude_patterns"`

	// AutoSelectMax is the highest update level (patch, minor or major) that is
	// selected automatically for all services. The dcum.autoselect.max label
	// overrides it per service.
	AutoSelectMax string `mapstructure:"autoselect_max"`

	// CacheTTL is how long update candidates found in the registries are
	// reused before they are looked up again. Set from cache_ttl.
	CacheTTL time.Duration `mapstructure:"-"`

	// UI configuration
	UI struct {
		ShowContainer bool `mapstructure:"show_container"`
	} `mapstructure:"ui"`

	// Web UI configuration
	Web struct {
		// Password, if set, is required to use the web UI.
		Password string `mapstructure:"password"`
	} `mapstructure:"web"`

	// BreakingChanges configures asking a language model whether updates
	// break the services they're for.
	BreakingChanges struct {
		// Mode is disabled, manual (checked when asked) or auto (each
		// selected update is checked).
		Mode string `mapstructure:"mode"`
		// Provider is anthropic (the Claude API) or openai (any API
		// compatible with OpenAI's Chat Completions).
		Provider string `mapstructure:"provider"`
		// Model is the model that reads the release notes.
		Model string `mapstructure:"model"`
		// BaseURL is where the provider's API is, if not at its usual
		// address, like http://localhost:11434/v1 for Ollama.
		BaseURL string `mapstructure:"base_url"`
		// APIKey is the key of the provider's API, if it isn't found
		// elsewhere, like in ANTHROPIC_API_KEY or OPENAI_API_KEY.
		APIKey string `mapstructure:"api_key"`
	} `mapstructure:"breaking_changes"`
}

// Breaking-change check modes.
const (
	BreakingChangesDisabled = "disabled"
	BreakingChangesManual   = "manual"
	BreakingChangesAuto     = "auto"
)

// Providers of the models that check updates for breaking changes.
const (
	ProviderAnthropic = "anthropic"
	ProviderOpenAI    = "openai"
)

// DefaultBreakingChangesModel is the Claude model used unless
// breaking_changes.model names another. Other providers have no default.
const DefaultBreakingChangesModel = "claude-opus-5-5"

// Load loads the configuration from file and environment variables.
func Load() (*Config, error) {
	viper.SetConfigType("yaml")

	// Set defaults
	viper.SetDefault("exclude_patterns", []string{
		"**/node_modules/**",
		"**/.git/**",
		"**/vendor/**",
	})
	viper.SetDefault("autoselect_max", "major")
	viper.SetDefault("cache_ttl", "1h")
	viper.SetDefault("ui.show_container", false)
	viper.SetDefault("web.password", "")
	viper.SetDefault("breaking_changes.mode", BreakingChangesDisabled)
	viper.SetDefault("breaking_changes.provider", ProviderAnthropic)
	viper.SetDefault("breaking_changes.model", "")
	viper.SetDefault("breaking_changes.base_url", "")
	viper.SetDefault("breaking_changes.api_key", "")

	// Allow environment variables with DCUM_ prefix
	// Nested keys use underscores: ui.show_container is DCUM_UI_SHOW_CONTAINER.
	viper.SetEnvPrefix("DCUM")
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	viper.AutomaticEnv()

	// Read the config file; without one, the defaults apply.
	if path := findConfigFile(); path != "" {
		viper.SetConfigFile(path)
		if err := viper.ReadInConfig(); err != nil {
			return nil, fmt.Errorf("error reading config file %s: %w", path, err)
		}
	}

	var cfg Config
	if err := viper.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("error unmarshaling config: %w", err)
	}

	cfg.AutoSelectMax = strings.ToLower(strings.TrimSpace(cfg.AutoSelectMax))
	switch cfg.AutoSelectMax {
	case "patch", "minor", "major":
	default:
		return nil, fmt.Errorf("invalid autoselect_max %q: must be patch, minor or major", cfg.AutoSelectMax)
	}

	cfg.BreakingChanges.Mode = strings.ToLower(strings.TrimSpace(cfg.BreakingChanges.Mode))
	switch cfg.BreakingChanges.Mode {
	case BreakingChangesDisabled, BreakingChangesManual, BreakingChangesAuto:
	default:
		return nil, fmt.Errorf("invalid breaking_changes.mode %q: must be disabled, manual or auto", cfg.BreakingChanges.Mode)
	}
	cfg.BreakingChanges.Provider = strings.ToLower(strings.TrimSpace(cfg.BreakingChanges.Provider))
	cfg.BreakingChanges.Model = strings.TrimSpace(cfg.BreakingChanges.Model)
	cfg.BreakingChanges.BaseURL = strings.TrimSpace(cfg.BreakingChanges.BaseURL)
	cfg.BreakingChanges.APIKey = strings.TrimSpace(cfg.BreakingChanges.APIKey)
	switch cfg.BreakingChanges.Provider {
	case ProviderAnthropic, "":
		cfg.BreakingChanges.Provider = ProviderAnthropic
		if cfg.BreakingChanges.Model == "" {
			cfg.BreakingChanges.Model = DefaultBreakingChangesModel
		}
	case ProviderOpenAI:
		if cfg.BreakingChanges.Model == "" && cfg.BreakingChanges.Mode != BreakingChangesDisabled {
			return nil, fmt.Errorf("breaking_changes.model must name a model with provider %s", ProviderOpenAI)
		}
	default:
		return nil, fmt.Errorf("invalid breaking_changes.provider %q: must be anthropic or openai", cfg.BreakingChanges.Provider)
	}
	if u := cfg.BreakingChanges.BaseURL; u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return nil, fmt.Errorf("invalid breaking_changes.base_url %q: must start with http:// or https://", u)
	}

	// Parsed here rather than by Unmarshal, which would read a bare number
	// like 3600 as nanoseconds.
	cacheTTL := strings.TrimSpace(viper.GetString("cache_ttl"))
	var err error
	cfg.CacheTTL, err = time.ParseDuration(cacheTTL)
	if err != nil || cfg.CacheTTL < 0 {
		return nil, fmt.Errorf("invalid cache_ttl %q: must be a duration like 30m or 12h, or 0", cacheTTL)
	}

	return &cfg, nil
}

// findConfigFile returns the first dcum.yaml (or dcum.yml) in these
// directories, or "" if there is none:
//  1. the current directory
//  2. ~/.config/dcum
//  3. the home directory
//  4. /etc/dcum
//
// Viper's own search isn't used: with a config type set, it also accepts a
// file named just "dcum", such as the dcum binary in the directory it's run
// from, and then fails to parse it as YAML.
func findConfigFile() string {
	dirs := []string{"."}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".config", "dcum"), home)
	}
	dirs = append(dirs, "/etc/dcum")

	for _, dir := range dirs {
		for _, name := range []string{"dcum.yaml", "dcum.yml"} {
			path := filepath.Join(dir, name)
			if info, err := os.Stat(path); err == nil && !info.IsDir() {
				return path
			}
		}
	}
	return ""
}
