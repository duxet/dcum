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
}

// Load loads the configuration from file and environment variables.
func Load() (*Config, error) {
	viper.SetConfigName("dcum")
	viper.SetConfigType("yaml")

	// Look for config in these locations (in order):
	// 1. Current directory
	viper.AddConfigPath(".")

	// 2. Home directory
	home, err := os.UserHomeDir()
	if err == nil {
		viper.AddConfigPath(filepath.Join(home, ".config", "dcum"))
		viper.AddConfigPath(home)
	}

	// 3. System-wide config
	viper.AddConfigPath("/etc/dcum")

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

	// Allow environment variables with DCUM_ prefix
	// Nested keys use underscores: ui.show_container is DCUM_UI_SHOW_CONTAINER.
	viper.SetEnvPrefix("DCUM")
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	viper.AutomaticEnv()

	// Read config file (it's OK if it doesn't exist)
	if err := viper.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			return nil, fmt.Errorf("error reading config file: %w", err)
		}
		// Config file not found; use defaults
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

	// Parsed here rather than by Unmarshal, which would read a bare number
	// like 3600 as nanoseconds.
	cacheTTL := strings.TrimSpace(viper.GetString("cache_ttl"))
	cfg.CacheTTL, err = time.ParseDuration(cacheTTL)
	if err != nil || cfg.CacheTTL < 0 {
		return nil, fmt.Errorf("invalid cache_ttl %q: must be a duration like 30m or 12h, or 0", cacheTTL)
	}

	return &cfg, nil
}
