// Package cli has the commands that check for updates and apply them without
// a UI, for scripts and coding agents.
package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/config"
	"github.com/duxet/dcum/internal/registry"
)

// Exit statuses of the commands.
const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
)

// maxConcurrentLookups limits parallel registry requests, like the UIs.
const maxConcurrentLookups = 5

// Usage describes the commands, for the usage message of dcum itself.
const Usage = `  dcum check [--json] [--refresh]
        list the services and their available updates
  dcum update [--json] [FILE:]SERVICE=VERSION...
        change the versions of services in their compose or .env files
`

// UpdateChecker looks up newer tags of an image. *registry.Checker implements it.
type UpdateChecker interface {
	GetUpdateCandidates(imageName, currentVersion, includeRegex, excludeRegex, transformExpr string, forceRefresh bool) (registry.UpdateCandidates, error)
}

// env is what a command runs with. Tests replace what reaches registries.
type env struct {
	root    string // the directory to scan
	cfg     *config.Config
	checker UpdateChecker
	digest  func(imageName, tag string) (string, error)
	stdout  io.Writer
	stderr  io.Writer
}

// Run runs a command, such as check --json, on the compose files in the
// current directory and returns its exit status. Results go to stdout, and
// errors and warnings to stderr, so that stdout can be parsed.
func Run(args []string, stdout, stderr io.Writer) int {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "Error: failed to load config: %v\n", err)
		return exitError
	}
	root, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "Error: failed to get working directory: %v\n", err)
		return exitError
	}
	e := &env{
		root:    root,
		cfg:     cfg,
		checker: registry.NewChecker(cfg.CacheTTL),
		digest:  registry.Digest,
		stdout:  stdout,
		stderr:  stderr,
	}
	return e.run(args)
}

// usageError is a mistake in how a command was called.
type usageError struct{ error }

func (e *env) run(args []string) int {
	var err error
	switch name, args := args[0], args[1:]; name {
	case "check":
		err = e.check(args)
	case "update":
		err = e.update(args)
	default:
		err = usageError{fmt.Errorf("unknown command %q\n\nCommands:\n%s", name, strings.TrimSuffix(Usage, "\n"))}
	}

	var usage usageError
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return exitOK
	case errors.As(err, &usage):
		fmt.Fprintf(e.stderr, "Error: %v\n", err)
		return exitUsage
	default:
		fmt.Fprintf(e.stderr, "Error: %s\n", e.relativePaths(err.Error()))
		return exitError
	}
}

// parseFlags parses args and returns the ones that aren't flags. Unlike
// flags.Parse, it accepts flags after them too, as in update db=16.4 --json.
func (e *env) parseFlags(flags *flag.FlagSet, args []string) ([]string, error) {
	flags.SetOutput(io.Discard) // the error is reported by run
	flags.Usage = func() {}
	var rest []string
	for {
		if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
			fmt.Fprintf(e.stdout, "Usage:\n%s\nFlags:\n", Usage)
			flags.SetOutput(e.stdout)
			flags.PrintDefaults()
			return nil, err
		} else if err != nil {
			return nil, usageError{err}
		}
		if flags.NArg() == 0 {
			return rest, nil
		}
		rest = append(rest, flags.Arg(0))
		args = flags.Args()[1:]
	}
}

// scan finds the images in the compose files. skipped says which compose
// files couldn't be read, and why.
func (e *env) scan() (images []compose.ContainerImage, skipped []string, err error) {
	scanner := compose.NewScanner(e.cfg.ExcludePatterns)
	images, err = scanner.Scan(e.root)
	if err != nil {
		return nil, nil, fmt.Errorf("scan failed: %w", err)
	}
	skipped = []string{} // an empty list in JSON, not null
	for _, err := range scanner.Skipped() {
		skipped = append(skipped, e.relativePaths(err.Error()))
	}
	return images, skipped, nil
}

func (e *env) printJSON(v any) error {
	enc := json.NewEncoder(e.stdout)
	enc.SetEscapeHTML(false) // keep & in links readable
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// relativePaths shortens the paths in a message to be relative to the
// scanned directory.
func (e *env) relativePaths(message string) string {
	return strings.ReplaceAll(message, e.root+string(filepath.Separator), "")
}

func (e *env) relPath(path string) string {
	if path == "" {
		return ""
	}
	if rel, err := filepath.Rel(e.root, path); err == nil {
		return rel
	}
	return path
}
