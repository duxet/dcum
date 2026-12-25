package compose

import (
	"errors"
	"fmt"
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

// UpdateImages writes the selected version (NewVersion) of each image to its
// compose file, or to the .env file its version comes from. Images pinned to
// a digest get the digest of their new version from digests, as
// LookupDigests returns them; once saved, their Digest is that digest. It
// changes only the selected services. If any of them can't be updated, it
// writes nothing and returns an error that says why.
func (s *Scanner) UpdateImages(images []ContainerImage, digests map[string]string) error {
	paths, updated, err := newContents(images, digests)
	if err != nil {
		return err
	}
	for _, path := range paths {
		if err := os.WriteFile(path, []byte(updated[path]), 0644); err != nil {
			return fmt.Errorf("writing file %s: %w", path, err)
		}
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
		path, env := img.FilePath, false
		if img.EnvVarName != "" && img.EnvFilePath != "" {
			path, env = img.EnvFilePath, true
		}
		if env && img.Digest != "" {
			errs = append(errs, fmt.Errorf("can't update %s: its image is pinned to a digest, but its version comes from %s, and dcum can't change both", img.ServiceName, img.EnvVarName))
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

// updateComposeFile changes the image version of the selected services in a
// compose file and leaves the rest of it as it is. digests has the new digest
// of the images that are pinned to one, keyed by image:version.
func updateComposeFile(path, content string, images []ContainerImage, digests map[string]string) (string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		return "", fmt.Errorf("parsing %s: %w", path, err)
	}
	var services *yaml.Node
	if len(doc.Content) > 0 {
		services = mappingValue(doc.Content[0], "services")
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
	if tag == "" {
		return imageEdit{}, fmt.Errorf("the file sets its image to %s, without a tag; add one, like %s:latest, so that dcum can change it", node.Value, node.Value)
	}
	if tag != img.CurrentVersion {
		if variable, ok := tagVariable(tag); ok {
			return imageEdit{}, fmt.Errorf("its version comes from %s; set %s in the .env file next to it so that dcum can change it", tag, variable)
		}
		if strings.Contains(tag, "$") {
			return imageEdit{}, fmt.Errorf("its version comes from %s, which dcum can't change", tag)
		}
		return imageEdit{}, fmt.Errorf("the file now sets its image to %s, not version %s; refresh to scan it again", node.Value, img.CurrentVersion)
	}
	if digest != img.Digest {
		if strings.Contains(digest, "$") {
			return imageEdit{}, fmt.Errorf("its digest comes from %s, which dcum can't change", digest)
		}
		return imageEdit{}, fmt.Errorf("the file now sets its image to %s; refresh to scan it again", node.Value)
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
		return "", fmt.Errorf("%s is %s in the file, but the image uses %s; refresh to scan it again", name, parts[3], from)
	}
	lines[last] = parts[1] + parts[2] + to + parts[4] + parts[5]
	return strings.Join(lines, "\n"), nil
}
