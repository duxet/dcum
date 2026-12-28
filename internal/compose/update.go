package compose

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/duxet/dcum/internal/registry"
	"gopkg.in/yaml.v3"
)

// lookupDigest returns the digest that a tag of an image points to. Tests
// replace it.
var lookupDigest = registry.Digest

// maxDigestLookups limits how many digests LookupDigests looks up at once.
const maxDigestLookups = 5

// placeholderDigest stands in for digests that haven't been looked up yet,
// to check whether images can be saved.
const placeholderDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

// ErrPartlySaved is returned when saving failed after some files were
// written, and they couldn't be put back as they were.
var ErrPartlySaved = errors.New("some files were changed")

// writeFile writes a file. Tests replace it.
var writeFile = os.WriteFile

// UpdateImages writes the selected version (NewVersion) of each image to its
// compose file, or to the .env file its version comes from. Images pinned to
// a digest get the digest of their new version from digests, as
// LookupDigests returns them; once saved, their Digest is that digest. It
// changes only the selected services. If any of them can't be updated, it
// leaves all files as they were and returns an error that says why. The error
// is ErrPartlySaved if that wasn't possible.
func (s *Scanner) UpdateImages(images []ContainerImage, digests map[string]string) error {
	paths, updated, err := newContents(images, digests)
	if err != nil {
		return err
	}
	if err := writeFiles(paths, updated); err != nil {
		return err
	}
	// Keep the images in step with their files, so that they can be saved
	// again.
	for i, img := range images {
		if ref, ok := digestRef(img); ok {
			images[i].Digest = digests[ref]
		}
	}
	return nil
}

// writeFiles writes the updated content of the files at paths. It first
// checks that it can write all of them. If writing one still fails, for
// example because the disk is full, it puts back the ones it changed. It
// writes the files in place, rather than replacing them, to keep their owner
// and permissions, and symbolic links to them.
func writeFiles(paths []string, updated map[string]string) error {
	originals := make([][]byte, len(paths))
	var errs []error
	for i, path := range paths {
		var err error
		if originals[i], err = readWritable(path); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	for i, path := range paths {
		err := writeFile(path, []byte(updated[path]), 0644)
		if err == nil {
			continue
		}
		err = fmt.Errorf("can't write %s: %w", path, withoutPath(err))
		// The file itself can be written partly.
		for j := range i + 1 {
			if restoreErr := restoreFile(paths[j], originals[j]); restoreErr != nil {
				errs = append(errs, fmt.Errorf("can't put %s back as it was: %w", paths[j], withoutPath(restoreErr)))
			}
		}
		if len(errs) > 0 {
			return fmt.Errorf("%w\n%w: %w", err, ErrPartlySaved, errors.Join(errs...))
		}
		return err
	}
	return nil
}

// readWritable returns the content of a file, or an error if it can't be
// written.
func readWritable(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("can't write %s: %w", path, withoutPath(err))
	}
	defer f.Close()
	return io.ReadAll(f)
}

// restoreFile writes the original content of a file, unless it still has it.
func restoreFile(path string, original []byte) error {
	if content, err := os.ReadFile(path); err == nil && bytes.Equal(content, original) {
		return nil
	}
	return writeFile(path, original, 0644)
}

// LookupDigests looks up the digests that saving images needs, in their
// registries: those of the new versions of the selected images that are
// pinned to a digest, keyed by image:version. It first checks that the
// images can be saved, so that a save that would be refused doesn't wait on
// registries, then looks up a few digests at a time. Lookups can take as
// long as their timeout, so a UI shouldn't wait for them.
func LookupDigests(images []ContainerImage) (map[string]string, error) {
	var refs []string
	byRef := make(map[string]ContainerImage) // an image that needs each digest
	placeholders := make(map[string]string)
	for _, img := range images {
		ref, ok := digestRef(img)
		if !ok {
			continue
		}
		if _, ok := byRef[ref]; !ok {
			refs = append(refs, ref)
			byRef[ref] = img
			placeholders[ref] = placeholderDigest
		}
	}
	if len(refs) == 0 {
		return nil, nil
	}
	if _, _, err := newContents(images, placeholders); err != nil {
		return nil, err
	}

	digests := make([]string, len(refs))
	errs := make([]error, len(refs))
	sem := make(chan struct{}, maxDigestLookups)
	var wg sync.WaitGroup
	for i, ref := range refs {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			img := byRef[ref]
			digest, err := lookupDigest(img.ImageName, img.NewVersion)
			if err != nil {
				errs[i] = fmt.Errorf("can't update %s: looking up the digest of %s: %w", img.ServiceName, ref, err)
				return
			}
			digests[i] = digest
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	found := make(map[string]string, len(refs))
	for i, ref := range refs {
		found[ref] = digests[i]
	}
	return found, nil
}

// HasDigests reports whether digests has every digest that saving images
// needs, so that saving them doesn't need LookupDigests first.
func HasDigests(images []ContainerImage, digests map[string]string) bool {
	for _, img := range images {
		if ref, ok := digestRef(img); ok {
			if _, found := digests[ref]; !found {
				return false
			}
		}
	}
	return true
}

// digestRef returns the image:version whose digest saving img needs, if
// it's selected and pinned to a digest.
func digestRef(img ContainerImage) (string, bool) {
	if img.NewVersion == "" || img.Digest == "" {
		return "", false
	}
	return img.ImageName + ":" + img.NewVersion, true
}

// newContents works out what each file that images are saved to will
// contain, without writing them. paths lists the files in the order to write
// them.
func newContents(images []ContainerImage, digests map[string]string) (paths []string, updated map[string]string, err error) {
	type file struct {
		env    bool
		images []ContainerImage
	}
	files := make(map[string]*file)
	var errs []error
	for _, img := range images {
		if img.NewVersion == "" {
			continue
		}
		path, env := img.FilePath, versionInEnvFile(img)
		if env {
			path = img.EnvFilePath
		}
		if env && img.Digest != "" {
			errs = append(errs, fmt.Errorf("can't update %s: %w", img.ServiceName, errPinnedVariable(img)))
			continue
		}
		f, ok := files[path]
		if !ok {
			f = &file{env: env}
			files[path] = f
			paths = append(paths, path)
		}
		f.images = append(f.images, img)
	}

	updated = make(map[string]string, len(paths))
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if files[path].env {
			updated[path], err = updateEnvFile(path, string(content), files[path].images)
		} else {
			updated[path], err = updateComposeFile(path, string(content), files[path].images, digests)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return nil, nil, errors.Join(errs...)
	}
	return paths, updated, nil
}

// versionInEnvFile reports whether the version of img comes from a variable
// in a .env file, so that saving changes that file.
func versionInEnvFile(img ContainerImage) bool {
	return img.EnvVarName != "" && img.EnvFilePath != ""
}

func errPinnedVariable(img ContainerImage) error {
	return fmt.Errorf("its image is pinned to a digest, but its version comes from %s, and dcum can't change both", img.EnvVarName)
}

// outdatedError says how a file differs from what was scanned.
type outdatedError string

func (e outdatedError) Error() string { return string(e) + "; refresh to scan it again" }

// setSaveInfo sets SaveError and VersionSource of the images that were just
// scanned in the compose file at path, so that a UI doesn't select updates
// that saving would refuse.
func setSaveInfo(path string, images []ContainerImage) {
	var services *yaml.Node
	content, err := os.ReadFile(path)
	if err == nil {
		services, err = parseServices(path, string(content))
	}
	for i, img := range images {
		imgErr := err
		if imgErr == nil {
			images[i].VersionSource, imgErr = checkSave(string(content), services, img)
		}
		var outdated outdatedError
		if errors.As(imgErr, &outdated) {
			// Scanning it again wouldn't help.
			images[i].SaveError = string(outdated)
		} else if imgErr != nil {
			images[i].SaveError = imgErr.Error()
		}
	}
}

// checkSave returns where the version of img is written, or an error that
// says why another version can't be saved. Services can share a variable in a
// .env file, or an image through a YAML anchor. content and services are those
// of the compose file.
func checkSave(content string, services *yaml.Node, img ContainerImage) (source string, err error) {
	img.NewVersion = "0" // which version it is doesn't matter
	if !versionInEnvFile(img) {
		edit, err := imageEditFor(content, services, img, placeholderDigest)
		if err != nil {
			return "", err
		}
		if _, err := readWritable(img.FilePath); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s:%d", img.FilePath, edit.offset), nil
	}
	if img.Digest != "" {
		return "", errPinnedVariable(img)
	}
	env, err := readWritable(img.EnvFilePath)
	if err != nil {
		return "", err
	}
	if _, err := setEnvVar(string(env), img.EnvVarName, img.CurrentVersion, img.NewVersion); err != nil {
		return "", err
	}
	return img.EnvFilePath + ":" + img.EnvVarName, nil
}

// parseServices returns the services of a compose file, or nil if it has
// none.
func parseServices(path, content string) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	if len(doc.Content) == 0 {
		return nil, nil
	}
	return mappingValue(doc.Content[0], "services"), nil
}

// updateComposeFile changes the image version of the selected services in a
// compose file and leaves the rest of it as it is. digests has the new digest
// of the images that are pinned to one, keyed by image:version.
func updateComposeFile(path, content string, images []ContainerImage, digests map[string]string) (string, error) {
	services, err := parseServices(path, content)
	if err != nil {
		return "", err
	}

	edits := make(map[int]imageEdit) // by offset
	var errs []error
	for _, img := range images {
		edit, err := imageEditFor(content, services, img, digests[img.ImageName+":"+img.NewVersion])
		if err != nil {
			errs = append(errs, fmt.Errorf("can't update %s in %s: %w", img.ServiceName, path, err))
			continue
		}
		// Services can share an image through a YAML anchor.
		if other, ok := edits[edit.offset]; ok && other.new != edit.new {
			errs = append(errs, fmt.Errorf("can't update %s and %s in %s to different versions: they share one image", other.service, img.ServiceName, path))
			continue
		}
		edits[edit.offset] = edit
	}
	if len(errs) > 0 {
		return "", errors.Join(errs...)
	}

	// Apply the edits from the end of the file, so that offsets stay valid.
	for _, offset := range slices.Backward(slices.Sorted(maps.Keys(edits))) {
		edit := edits[offset]
		content = content[:offset] + edit.new + content[offset+len(edit.old):]
	}
	return content, nil
}

// imageEdit replaces how an image is written in a compose file.
type imageEdit struct {
	service  string
	offset   int    // where the value starts, in bytes
	old, new string // the value as written, quotes included
}

// imageEditFor returns the edit that changes the image of img's service to
// img.NewVersion and, if it's pinned to a digest, to newDigest.
func imageEditFor(content string, services *yaml.Node, img ContainerImage, newDigest string) (imageEdit, error) {
	node := mappingValue(mappingValue(services, img.ServiceName), "image")
	if node == nil || node.Kind != yaml.ScalarNode {
		return imageEdit{}, errors.New("its image isn't set in this file")
	}
	name, tag, digest := splitImage(node.Value)
	if tag != img.CurrentVersion {
		if variable, ok := tagVariable(tag); ok {
			return imageEdit{}, fmt.Errorf("its version comes from %s; set %s in the .env file next to it so that dcum can change it", tag, variable)
		}
		if strings.Contains(tag, "$") {
			return imageEdit{}, fmt.Errorf("its version comes from %s, which dcum can't change", tag)
		}
		if tag == "" && strings.Contains(name, "$") {
			return imageEdit{}, fmt.Errorf("its image comes from %s, which dcum can't change", name)
		}
		return imageEdit{}, outdatedError(fmt.Sprintf("the file now sets its image to %s, not version %s", node.Value, img.CurrentVersion))
	}
	if digest != img.Digest {
		if strings.Contains(digest, "$") {
			return imageEdit{}, fmt.Errorf("its digest comes from %s, which dcum can't change", digest)
		}
		return imageEdit{}, outdatedError("the file now sets its image to " + node.Value)
	}
	// Keep the name as written and the separator, ':' or '@'.
	value := node.Value[:len(name)+1] + img.NewVersion
	if digest != "" {
		if newDigest == "" {
			return imageEdit{}, errors.New("dcum didn't look up the digest of its new version")
		}
		value += "@" + newDigest
	}

	before, ok := rawScalar(node.Style, node.Value)
	after, _ := rawScalar(node.Style, value)
	offset, found := offsetOf(content, node.Line, node.Column)
	if found && node.Anchor != "" && strings.HasPrefix(content[offset:], "&"+node.Anchor) {
		// The position is that of the anchor, which comes before the value.
		rest := content[offset+1+len(node.Anchor):]
		offset = len(content) - len(strings.TrimLeft(rest, " \t\r\n"))
	}
	if !ok || !found || !strings.HasPrefix(content[offset:], before) {
		return imageEdit{}, fmt.Errorf("dcum can't edit how its image %s is written", node.Value)
	}
	return imageEdit{service: img.ServiceName, offset: offset, old: before, new: after}, nil
}

// mappingValue returns the value of key in a YAML mapping, following aliases
// and merge keys (<<), or nil.
func mappingValue(mapping *yaml.Node, key string) *yaml.Node {
	mapping = resolveAlias(mapping)
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	pairs := mapping.Content
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i].Tag != "!!merge" && pairs[i].Value == key {
			return resolveAlias(pairs[i+1])
		}
	}
	// Keys of the mapping itself take precedence over merged ones.
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i].Tag != "!!merge" {
			continue
		}
		merged := resolveAlias(pairs[i+1])
		sources := []*yaml.Node{merged}
		if merged != nil && merged.Kind == yaml.SequenceNode {
			sources = merged.Content
		}
		for _, source := range sources {
			if value := mappingValue(source, key); value != nil {
				return value
			}
		}
	}
	return nil
}

func resolveAlias(node *yaml.Node) *yaml.Node {
	for node != nil && node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	return node
}

// rawScalar returns how a YAML scalar with value is written in the given
// style, or false for styles that aren't edited in place, such as block
// scalars.
func rawScalar(style yaml.Style, value string) (string, bool) {
	switch style {
	case 0:
		return value, true
	case yaml.SingleQuotedStyle:
		return "'" + strings.ReplaceAll(value, "'", "''") + "'", true
	case yaml.DoubleQuotedStyle:
		if strings.ContainsAny(value, `"\`) {
			return "", false
		}
		return `"` + value + `"`, true
	}
	return "", false
}

// offsetOf converts a 1-based line and column, counted in characters as
// yaml.v3 reports them, to a byte offset in content.
func offsetOf(content string, line, column int) (int, bool) {
	offset := 0
	for range line - 1 {
		next := strings.IndexByte(content[offset:], '\n')
		if next < 0 {
			return 0, false
		}
		offset += next + 1
	}
	for range column - 1 {
		if offset >= len(content) || content[offset] == '\n' {
			return 0, false
		}
		_, size := utf8.DecodeRuneInString(content[offset:])
		offset += size
	}
	return offset, true
}

// updateEnvFile sets the variables that the selected images' versions come
// from in a .env file.
func updateEnvFile(path, content string, images []ContainerImage) (string, error) {
	setBy := make(map[string]ContainerImage) // variable -> image
	var errs []error
	for _, img := range images {
		if other, ok := setBy[img.EnvVarName]; ok {
			if other.NewVersion != img.NewVersion {
				errs = append(errs, fmt.Errorf("can't update %s and %s in %s to different versions: they share %s", other.ServiceName, img.ServiceName, path, img.EnvVarName))
			}
			continue
		}
		setBy[img.EnvVarName] = img
		var err error
		if content, err = setEnvVar(content, img.EnvVarName, img.CurrentVersion, img.NewVersion); err != nil {
			errs = append(errs, fmt.Errorf("can't update %s in %s: %w", img.ServiceName, path, err))
		}
	}
	if len(errs) > 0 {
		return "", errors.Join(errs...)
	}
	return content, nil
}

// setEnvVar changes variable name in .env content from one value to
// another, keeping its quotes and comment. Only the last definition of the
// variable counts, so that's the one it changes.
func setEnvVar(content, name, from, to string) (string, error) {
	re := regexp.MustCompile(`^(\s*(?:export\s+)?` + regexp.QuoteMeta(name) + `\s*=\s*)(['"]?)(.*?)(['"]?)(\s*(?:#.*)?)$`)
	lines := strings.Split(content, "\n")
	last, parts := -1, []string(nil)
	for i, line := range lines {
		if m := re.FindStringSubmatch(line); m != nil && m[2] == m[4] {
			last, parts = i, m
		}
	}
	switch {
	case last < 0:
		return "", fmt.Errorf("%s isn't set in the file", name)
	case parts[3] != from:
		return "", outdatedError(fmt.Sprintf("%s is %s in the file, but the image uses %s", name, parts[3], from))
	}
	lines[last] = parts[1] + parts[2] + to + parts[4] + parts[5]
	return strings.Join(lines, "\n"), nil
}
