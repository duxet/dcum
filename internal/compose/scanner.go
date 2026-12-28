package compose

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/loader"
	"gopkg.in/yaml.v3"
)

// ContainerImage represents a container image found in a compose file.
type ContainerImage struct {
	ServiceName    string
	ContainerName  string
	ImageName      string
	CurrentVersion string
	NewVersion     string
	UpdatePatch    string
	UpdateMinor    string
	UpdateMajor    string
	Labels         map[string]string
	FilePath       string
	EnvVarName     string // Name of the environment variable (e.g. GRAYLOG_VERSION) if the version is defined in a .env file
	EnvFilePath    string // Path to the .env file containing the version definition
	Digest         string // Digest the image is pinned to after its tag, like sha256:… in redis:7.2.4@sha256:…
	SaveError      string // Why dcum can't save another version of the image, or "" if it can
	VersionSource  string // Where saving changes the version, or "" if it can't; images with the same one always have the same version
}

// Scanner scans directories for docker-compose files.
type Scanner struct {
	excludePatterns []string
	skipped         []error
}

func NewScanner(excludePatterns []string) *Scanner {
	return &Scanner{
		excludePatterns: excludePatterns,
	}
}

// Skipped returns an error for each compose file or directory that the last
// Scan couldn't read. Each error starts with its path.
func (s *Scanner) Skipped() []error {
	return s.skipped
}

// Scan walks the directory tree and finds all docker-compose files and their
// images. It leaves out what it can't read, which Skipped returns, and fails
// only if it can't read rootDir itself.
func (s *Scanner) Scan(rootDir string) ([]ContainerImage, error) {
	var images []ContainerImage
	s.skipped = nil

	err := filepath.Walk(rootDir, func(path string, info os.FileInfo, err error) error {
		if err != nil && path == rootDir {
			return err
		}
		isDir := info != nil && info.IsDir() // there's no info if reading it failed

		// Get relative path for pattern matching
		relPath, relErr := filepath.Rel(rootDir, path)
		if relErr != nil {
			relPath = path
		}

		// Check if path matches any exclusion pattern
		if s.shouldExclude(relPath, isDir) {
			if isDir {
				return filepath.SkipDir
			}
			return nil
		}

		if isDir && strings.HasPrefix(info.Name(), ".") && info.Name() != "." {
			return filepath.SkipDir // Skip hidden directories like .git
		}

		// Keep scanning when something can't be read, such as the data
		// directory of a database, which often belongs to another user.
		// Files can also be deleted during the scan; that's fine.
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				s.skipped = append(s.skipped, fmt.Errorf("%s: %w", path, withoutPath(err)))
			}
			if isDir {
				return filepath.SkipDir
			}
			return nil
		}
		if isDir {
			return nil
		}

		if isComposeFile(info.Name()) {
			imgs, err := parseComposeFile(path)
			if err != nil {
				// Keep scanning the other files.
				s.skipped = append(s.skipped, fmt.Errorf("%s: %w", path, err))
				return nil
			}
			images = append(images, imgs...)
		}
		return nil
	})

	return images, err
}

// withoutPath returns the cause of a failed file operation, without the path
// that its error starts with, for messages that name the file themselves.
func withoutPath(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}

// shouldExclude reports whether a path relative to the scanned directory
// matches an exclusion pattern. Patterns are globs in which ** matches any
// number of directories: **/node_modules/** excludes every node_modules
// directory, and build/** only the one at the top. Invalid patterns match
// nothing.
func (s *Scanner) shouldExclude(path string, isDir bool) bool {
	path = filepath.ToSlash(path)
	for _, pattern := range s.excludePatterns {
		if ok, _ := doublestar.Match(pattern, path); ok {
			return true
		}
		// A pattern ending in a slash, like **/build/, names directories.
		if ok, _ := doublestar.Match(pattern, path+"/"); ok && isDir {
			return true
		}
	}
	return false
}

func isComposeFile(filename string) bool {
	return filename == "docker-compose.yml" || filename == "docker-compose.yaml" ||
		filename == "compose.yml" || filename == "compose.yaml"
}

var varRegex = regexp.MustCompile(`\$\{([a-zA-Z_][a-zA-Z0-9_]*)(?:[^}]*)?\}|\$([a-zA-Z_][a-zA-Z0-9_]*)`)

// tagVariable returns the variable an image tag consists of, such as VERSION
// for ${VERSION:-latest}. Setting the variable can't update a tag with more
// in it, such as ${VERSION}-alpine.
func tagVariable(tag string) (string, bool) {
	m := varRegex.FindStringSubmatch(tag)
	if m == nil || m[0] != tag {
		return "", false
	}
	return m[1] + m[2], true
}

func hasEnvVar(envFilePath string, varName string) bool {
	content, err := os.ReadFile(envFilePath)
	if err != nil {
		return false
	}
	pattern := fmt.Sprintf(`(?m)^(\s*(?:export\s+)?%s\s*=)`, regexp.QuoteMeta(varName))
	matched, _ := regexp.Match(pattern, content)
	return matched
}

func splitImageAndTag(imageStr string) (name string, tag string) {
	braceDepth := 0
	lastAt := -1
	lastColon := -1
	lastSlash := -1

	runes := []rune(imageStr)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		if c == '{' {
			braceDepth++
		} else if c == '}' {
			braceDepth--
		} else if braceDepth == 0 {
			if c == '@' {
				lastAt = i
			} else if c == ':' {
				lastColon = i
			} else if c == '/' {
				lastSlash = i
			}
		}
	}

	if lastAt > lastSlash {
		return string(runes[:lastAt]), string(runes[lastAt+1:])
	}
	if lastColon > lastSlash {
		return string(runes[:lastColon]), string(runes[lastColon+1:])
	}
	return imageStr, ""
}

// splitImage splits an image into its name, tag and digest: redis, 7.2.4 and
// sha256:… for redis:7.2.4@sha256:…. An image pinned only to a digest, like
// redis@sha256:…, has no tag; its digest is returned as the tag instead, so
// that it shows as the version.
func splitImage(image string) (name, tag, digest string) {
	name, tag = splitImageAndTag(image)
	if name != image && image[len(name)] == '@' {
		if n, t := splitImageAndTag(name); t != "" {
			return n, t, tag
		}
	}
	return name, tag, ""
}

func extractRawImagesFromYAML(path string) map[string]string {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc struct {
		Services map[string]struct {
			Image string `yaml:"image"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil
	}
	res := make(map[string]string)
	for name, svc := range doc.Services {
		if svc.Image != "" {
			res[name] = svc.Image
		}
	}
	return res
}

// allProfiles loads the services of every profile. Without it, services with
// a profiles: list are left out unless COMPOSE_PROFILES names one of them.
var allProfiles = cli.WithProfiles([]string{"*"})

func parseComposeFile(path string) ([]ContainerImage, error) {
	// 1. Load project WITH interpolation (correctly loading .env)
	opts, err := cli.NewProjectOptions([]string{path},
		cli.WithEnvFiles(),
		cli.WithDotEnv,
		cli.WithOsEnv,
		cli.WithConsistency(false),
		allProfiles,
		cli.WithLoadOptions(func(o *loader.Options) {
			o.SkipValidation = true
			o.SkipConsistencyCheck = true
		}),
	)
	if err != nil {
		return nil, err
	}

	project, err := cli.ProjectFromOptions(context.Background(), opts)
	if err != nil {
		// If loading failed (e.g. missing extends file), retry with SkipExtends
		optsRetry, errRetry := cli.NewProjectOptions([]string{path},
			cli.WithEnvFiles(),
			cli.WithDotEnv,
			cli.WithOsEnv,
			cli.WithConsistency(false),
			allProfiles,
			cli.WithLoadOptions(func(o *loader.Options) {
				o.SkipValidation = true
				o.SkipConsistencyCheck = true
				o.SkipExtends = true
			}),
		)
		if errRetry == nil {
			project, err = cli.ProjectFromOptions(context.Background(), optsRetry)
		}
		if err != nil {
			return nil, err
		}
	}

	// 2. Load project WITHOUT interpolation to find environment variable definitions in image tags
	rawImages := extractRawImagesFromYAML(path)
	if rawImages == nil {
		rawImages = make(map[string]string)
	}

	optsNoInt, err := cli.NewProjectOptions([]string{path},
		cli.WithInterpolation(false),
		cli.WithConsistency(false),
		allProfiles,
		cli.WithLoadOptions(func(o *loader.Options) {
			o.SkipValidation = true
			o.SkipConsistencyCheck = true
			o.SkipExtends = true
		}),
	)
	if err == nil {
		if projectNoInt, err := cli.ProjectFromOptions(context.Background(), optsNoInt); err == nil {
			for _, service := range projectNoInt.Services {
				if service.Image != "" {
					rawImages[service.Name] = service.Image
				}
			}
		}
	}

	var images []ContainerImage
	// Services is a map, so sort them to list them in the same order every time.
	for _, serviceName := range slices.Sorted(maps.Keys(project.Services)) {
		service := project.Services[serviceName]
		imageName := service.Image
		if imageName == "" {
			continue
		}

		name, version, digest := splitImage(imageName)
		if version == "" {
			version = "latest"
		}

		// Check if the version is defined via environment variable in the original file
		var envVarName, envFilePath string
		if rawImage, found := rawImages[service.Name]; found && rawImage != "" {
			_, rawTag, _ := splitImage(rawImage)
			if rawTag != "" {
				if vName, ok := tagVariable(rawTag); ok {
					dotEnvPath := filepath.Join(filepath.Dir(path), ".env")
					if hasEnvVar(dotEnvPath, vName) {
						envVarName = vName
						envFilePath = dotEnvPath
					} else {
						// Also check env files referenced in service.EnvFiles
						for _, envFile := range service.EnvFiles {
							targetPath := envFile.Path
							if !filepath.IsAbs(targetPath) {
								targetPath = filepath.Join(filepath.Dir(path), targetPath)
							}
							if hasEnvVar(targetPath, vName) {
								envVarName = vName
								envFilePath = targetPath
								break
							}
						}
					}
				}
			}
		}

		images = append(images, ContainerImage{
			ServiceName:    service.Name,
			ContainerName:  service.ContainerName,
			ImageName:      name,
			CurrentVersion: version,
			Labels:         service.Labels,
			FilePath:       path,
			EnvVarName:     envVarName,
			EnvFilePath:    envFilePath,
			Digest:         digest,
		})
	}
	setSaveInfo(path, images)

	return images, nil
}
