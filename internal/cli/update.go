package cli

import (
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/duxet/dcum/internal/compose"
	"github.com/duxet/dcum/internal/registry"
)

// validTag matches what a registry accepts as a tag.
var validTag = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

type updateResult struct {
	Root      string   `json:"root"`
	Updated   []change `json:"updated"`
	Unchanged []change `json:"unchanged"` // services that already had the version
}

type change struct {
	File    string `json:"file"`
	Service string `json:"service"`
	Image   string `json:"image"`
	From    string `json:"from"`
	To      string `json:"to"`
	EnvVar  string `json:"envVar,omitempty"`
	EnvFile string `json:"envFile,omitempty"`
}

// target is a service to update, as given in an argument.
type target struct {
	file    string // empty for the service in any file
	service string
	version string
}

// parseTarget parses [FILE:]SERVICE=VERSION. Neither service names nor
// versions have colons or equals signs in them, but paths can.
func parseTarget(arg string) (target, error) {
	i := strings.LastIndexByte(arg, '=')
	if i < 0 {
		return target{}, fmt.Errorf("%q isn't SERVICE=VERSION", arg)
	}
	t := target{service: arg[:i], version: arg[i+1:]}
	if i := strings.LastIndexByte(t.service, ':'); i >= 0 {
		t.file, t.service = t.service[:i], t.service[i+1:]
		if t.file == "" {
			return target{}, fmt.Errorf("%q has no file before the colon", arg)
		}
	}
	if t.service == "" {
		return target{}, fmt.Errorf("%q has no service", arg)
	}
	if !validTag.MatchString(t.version) {
		return target{}, fmt.Errorf("%q isn't a version that %s can have", t.version, t.service)
	}
	return t, nil
}

// update changes the versions of services in their compose or .env files. If
// any of them can't be updated, it changes nothing.
func (e *env) update(args []string) error {
	flags := flag.NewFlagSet("update", flag.ContinueOnError)
	asJSON := flags.Bool("json", false, "print the result as JSON")
	rest, err := e.parseFlags(flags, args)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		return usageError{errors.New("update needs the services to update, like db=16.4")}
	}
	targets := make([]target, len(rest))
	for i, arg := range rest {
		if targets[i], err = parseTarget(arg); err != nil {
			return usageError{err}
		}
	}

	images, skipped, err := e.scan()
	if err != nil {
		return err
	}
	for _, reason := range skipped {
		fmt.Fprintf(e.stderr, "Skipping %s\n", reason)
	}
	if err := e.selectVersions(images, targets); err != nil {
		return err
	}

	result := updateResult{Root: e.root, Updated: []change{}, Unchanged: []change{}}
	for i := range images {
		img := &images[i]
		if img.NewVersion == "" {
			continue
		}
		c := change{
			File:    e.relPath(img.FilePath),
			Service: img.ServiceName,
			Image:   img.ImageName,
			From:    img.CurrentVersion,
			To:      img.NewVersion,
			EnvVar:  img.EnvVarName,
			EnvFile: e.relPath(img.EnvFilePath),
		}
		if c.From == c.To {
			img.NewVersion = ""
			result.Unchanged = append(result.Unchanged, c)
		} else {
			result.Updated = append(result.Updated, c)
		}
	}

	digests, err := e.lookUpVersions(images)
	if err != nil {
		return err
	}
	if err := compose.NewScanner(nil).UpdateImages(images, digests); err != nil {
		return err
	}

	if *asJSON {
		return e.printJSON(result)
	}
	for _, c := range result.Updated {
		where := c.File
		if c.EnvFile != "" {
			where = c.EnvFile
		}
		fmt.Fprintf(e.stdout, "Updated %s from %s to %s in %s\n", c.Service, c.From, c.To, where)
	}
	for _, c := range result.Unchanged {
		fmt.Fprintf(e.stdout, "%s in %s is already %s\n", c.Service, c.File, c.To)
	}
	return nil
}

// selectVersions sets the NewVersion of the images that targets name, and of
// those that change with them because they share a variable.
func (e *env) selectVersions(images []compose.ContainerImage, targets []target) error {
	var errs []error
	for _, t := range targets {
		i, err := e.find(images, t)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		img := &images[i]
		// Tags can't contain colons, so this is a digest, like sha256:….
		if strings.Contains(img.CurrentVersion, ":") {
			errs = append(errs, fmt.Errorf("can't update %s: its image is pinned to a digest without a tag; put the version tag before the digest, like %s:1.2.3@sha256:…", img.ServiceName, img.ImageName))
			continue
		}
		if img.NewVersion != "" && img.NewVersion != t.version {
			errs = append(errs, fmt.Errorf("can't update %s to both %s and %s", img.ServiceName, img.NewVersion, t.version))
			continue
		}
		img.NewVersion = t.version
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	type variable struct{ file, name string }
	setBy := make(map[variable]compose.ContainerImage)
	for _, img := range images {
		if img.NewVersion == "" || img.EnvVarName == "" {
			continue
		}
		v := variable{img.EnvFilePath, img.EnvVarName}
		if other, ok := setBy[v]; ok && other.NewVersion != img.NewVersion {
			errs = append(errs, fmt.Errorf("can't update %s to %s and %s to %s: they share %s in %s", other.ServiceName, other.NewVersion, img.ServiceName, img.NewVersion, v.name, v.file))
			continue
		}
		setBy[v] = img
	}
	for i := range images {
		if img := &images[i]; img.NewVersion == "" && img.EnvVarName != "" {
			img.NewVersion = setBy[variable{img.EnvFilePath, img.EnvVarName}].NewVersion
		}
	}
	return errors.Join(errs...)
}

// find returns the index of the image of the service that t names.
func (e *env) find(images []compose.ContainerImage, t target) (int, error) {
	path := t.file
	if path != "" && !filepath.IsAbs(path) {
		path = filepath.Join(e.root, path)
	}
	var found []int
	for i, img := range images {
		if img.ServiceName == t.service && (path == "" || img.FilePath == filepath.Clean(path)) {
			found = append(found, i)
		}
	}
	switch {
	case len(found) == 1:
		return found[0], nil
	case len(found) > 1:
		names := make([]string, len(found))
		for i, j := range found {
			names[i] = fmt.Sprintf("%s:%s=%s", e.relPath(images[j].FilePath), t.service, t.version)
		}
		return 0, fmt.Errorf("several compose files have a service %s; say which one to update: %s", t.service, strings.Join(names, " or "))
	case t.file != "":
		return 0, fmt.Errorf("there's no service %s with an image in %s", t.service, t.file)
	}
	return 0, fmt.Errorf("there's no service %s with an image in the compose files", t.service)
}

// lookUpVersions checks that the registries have the selected versions, so
// that a typo doesn't end up in a compose file, and returns their digests,
// which saving the images that are pinned to one needs.
func (e *env) lookUpVersions(images []compose.ContainerImage) (map[string]string, error) {
	var refs []string
	byRef := make(map[string]compose.ContainerImage)
	for _, img := range images {
		if img.NewVersion == "" {
			continue
		}
		ref := img.ImageName + ":" + img.NewVersion
		if _, ok := byRef[ref]; !ok {
			refs = append(refs, ref)
			byRef[ref] = img
		}
	}

	found := make([]string, len(refs))
	errs := make([]error, len(refs))
	sem := make(chan struct{}, maxConcurrentLookups)
	var wg sync.WaitGroup
	for i, ref := range refs {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			img := byRef[ref]
			digest, err := e.digest(img.ImageName, img.NewVersion)
			switch {
			case registry.IsNotFound(err):
				errs[i] = fmt.Errorf("can't update %s: the registry has no %s", img.ServiceName, ref)
			case err != nil:
				errs[i] = fmt.Errorf("can't update %s: looking up %s: %w", img.ServiceName, ref, err)
			}
			found[i] = digest
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	digests := make(map[string]string, len(refs))
	for i, ref := range refs {
		digests[ref] = found[i]
	}
	return digests, nil
}
