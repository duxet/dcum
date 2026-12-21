package app

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/duxet/dcum/internal/breaking"
	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/config"
	"github.com/duxet/dcum/internal/registry"
	"github.com/duxet/dcum/internal/ui"
	"github.com/duxet/dcum/internal/web"
)

// Options controls how the application runs.
type Options struct {
	// Web serves the web UI on Listen instead of starting the terminal UI.
	Web    bool
	Listen string
}

// Run initializes and starts the application.
func Run(opts Options) error {
	// Load configuration
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	scanner := compose.NewScanner(cfg.ExcludePatterns)
	checker := registry.NewChecker(cfg.CacheTTL)
	var analyzer breaking.Checker
	if bc := cfg.BreakingChanges; bc.Mode != config.BreakingChangesDisabled {
		a, err := breaking.NewAnalyzer(breaking.Options{Provider: bc.Provider, Model: bc.Model, BaseURL: bc.BaseURL, APIKey: bc.APIKey})
		if err != nil {
			return fmt.Errorf("checking for breaking changes: %w", err)
		}
		analyzer = a
	}

	// Start scanning from current directory
	wd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to get working directory: %w", err)
	}

	fmt.Println("Scanning for docker-compose files...")
	images, err := scanner.Scan(wd)
	if err != nil {
		return fmt.Errorf("scan failed: %w", err)
	}
	skipped := scanner.Skipped()
	for _, err := range skipped {
		fmt.Fprintf(os.Stderr, "Skipping %v\n", err)
	}

	if len(images) == 0 {
		fmt.Println("No docker-compose files found or no images found in them.")
	}

	// Refreshing scans the compose files again.
	rescan := func() ([]compose.ContainerImage, []error, error) {
		images, err := scanner.Scan(wd)
		return images, scanner.Skipped(), err
	}

	if opts.Web {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		server := web.NewServer(cfg, web.Options{Root: wd, Images: images, Skipped: skipped, Rescan: rescan, Checker: checker, Breaking: analyzer})
		return server.ListenAndServe(ctx, opts.Listen)
	}

	appUI := ui.NewRoot(cfg)
	appUI.EnableBreakingChecks(analyzer)

	// Start UI rendering immediately with found images
	// We pass the checker to UI so it can run checks asynchronously
	return appUI.Render(images, skipped, checker, rescan)
}
