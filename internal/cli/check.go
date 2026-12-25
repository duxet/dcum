package cli

import (
	"errors"
	"flag"
	"fmt"
	"sync"
	"text/tabwriter"

	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/registry"
	"github.com/duxet/dcum/internal/ui"
)

// Status of a service, as check reports it.
const (
	statusUpdate   = "update-available"
	statusUpToDate = "up-to-date"
	// The tag isn't a version, like latest, so the image can't be checked.
	statusNotVersion = "not-version"
	statusFailed     = "failed"
)

type checkResult struct {
	Root     string         `json:"root"`
	Services []serviceState `json:"services"`
	Skipped  []string       `json:"skipped"` // compose files that couldn't be read, and why
}

type serviceState struct {
	File      string  `json:"file"`
	Service   string  `json:"service"`
	Container string  `json:"container,omitempty"`
	Image     string  `json:"image"`
	Current   string  `json:"current"`
	Digest    string  `json:"digest,omitempty"`
	EnvVar    string  `json:"envVar,omitempty"`
	EnvFile   string  `json:"envFile,omitempty"`
	Status    string  `json:"status"`
	Error     string  `json:"error,omitempty"` // why the status is failed or not-version
	Updates   updates `json:"updates"`
	Suggested string  `json:"suggested,omitempty"` // what the UIs would select
	Changelog string  `json:"changelog,omitempty"` // of the suggested version, or else the current one
}

type updates struct {
	Patch string `json:"patch,omitempty"`
	Minor string `json:"minor,omitempty"`
	Major string `json:"major,omitempty"`
}

// check lists the services and their available updates.
func (e *env) check(args []string) error {
	flags := flag.NewFlagSet("check", flag.ContinueOnError)
	asJSON := flags.Bool("json", false, "print the result as JSON")
	refresh := flags.Bool("refresh", false, "check the registries even if cached results are recent")
	rest, err := e.parseFlags(flags, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usageError{fmt.Errorf("check takes no arguments, but got %q", rest[0])}
	}

	images, skipped, err := e.scan()
	if err != nil {
		return err
	}
	result := checkResult{Root: e.root, Services: e.checkImages(images, *refresh), Skipped: skipped}
	if *asJSON {
		err = e.printJSON(result)
	} else {
		err = e.printTable(result)
	}
	if err != nil {
		return err
	}

	// The result is incomplete, so don't let a script take it for a success.
	failed := 0
	for _, s := range result.Services {
		if s.Status == statusFailed {
			failed++
		}
	}
	var errs []error
	if failed > 0 {
		errs = append(errs, fmt.Errorf("%d of %d services couldn't be checked", failed, len(result.Services)))
	}
	for _, reason := range skipped {
		errs = append(errs, fmt.Errorf("skipped %s", reason))
	}
	return errors.Join(errs...)
}

// checkImages looks up the updates of images, once for those that share the
// same image, version and tag labels.
func (e *env) checkImages(images []compose.ContainerImage, refresh bool) []serviceState {
	services := make([]serviceState, len(images))
	sem := make(chan struct{}, maxConcurrentLookups)
	var wg sync.WaitGroup
	for _, g := range ui.GroupImages(images) {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			k := g.Key
			candidates, err := e.checker.GetUpdateCandidates(k.ImageName, k.CurrentVersion, k.IncludeRegex, k.ExcludeRegex, k.TransformExpr, refresh)
			for _, i := range g.Indices {
				services[i] = e.serviceState(images[i], candidates, err)
			}
		})
	}
	wg.Wait()
	return services
}

func (e *env) serviceState(img compose.ContainerImage, candidates registry.UpdateCandidates, err error) serviceState {
	s := serviceState{
		File:      e.relPath(img.FilePath),
		Service:   img.ServiceName,
		Container: img.ContainerName,
		Image:     img.ImageName,
		Current:   img.CurrentVersion,
		Digest:    img.Digest,
		EnvVar:    img.EnvVarName,
		EnvFile:   e.relPath(img.EnvFilePath),
	}
	switch {
	case errors.Is(err, registry.ErrNotVersion):
		s.Status, s.Error = statusNotVersion, ui.NotVersionMessage(img)
	case err != nil:
		s.Status, s.Error = statusFailed, err.Error()
	case candidates == registry.UpdateCandidates{}:
		s.Status = statusUpToDate
	default:
		s.Status = statusUpdate
		s.Updates = updates(candidates)
		autoSelectMax, _ := ui.ParseUpdateLevel(e.cfg.AutoSelectMax) // checked when the config was loaded
		s.Suggested = ui.DefaultVersion(candidates, ui.AutoSelectMax(img.Labels, autoSelectMax))
	}
	img.NewVersion = s.Suggested
	if link, err := ui.ChangelogURL(img); err == nil {
		s.Changelog = link
	}
	return s
}

func (e *env) printTable(result checkResult) error {
	if len(result.Services) == 0 {
		_, err := fmt.Fprintln(e.stdout, "No docker-compose files found or no images found in them.")
		return err
	}
	w := tabwriter.NewWriter(e.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "FILE\tSERVICE\tIMAGE\tCURRENT\tPATCH\tMINOR\tMAJOR\tSTATUS")
	for _, s := range result.Services {
		status := s.Status
		if status == statusFailed {
			status += ": " + s.Error
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.File, s.Service, s.Image, s.Current,
			orDash(s.Updates.Patch), orDash(s.Updates.Minor), orDash(s.Updates.Major), status)
	}
	return w.Flush()
}

func orDash(version string) string {
	if version == "" {
		return "-"
	}
	return version
}
