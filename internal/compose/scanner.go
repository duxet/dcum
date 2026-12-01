package compose

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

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
}

// Scanner scans directories for docker-compose files.
type Scanner struct {
	excludePatterns []string
}

func NewScanner(excludePatterns []string) *Scanner {
	return &Scanner{
		excludePatterns: excludePatterns,
	}
}

// Scan walks the directory tree and finds all docker-compose files and their images.
func (s *Scanner) Scan(rootDir string) ([]ContainerImage, error) {
	var images []ContainerImage

	err := filepath.Walk(rootDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		// Get relative path for pattern matching
		relPath, err := filepath.Rel(rootDir, path)
		if err != nil {
			relPath = path
		}

		// Check if path matches any exclusion pattern
		if s.shouldExclude(relPath, info.IsDir()) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if info.IsDir() {
			if strings.HasPrefix(info.Name(), ".") && info.Name() != "." {
				return filepath.SkipDir // Skip hidden directories like .git
			}
			return nil
		}

		if isComposeFile(info.Name()) {
			imgs, err := parseComposeFile(path)
			if err != nil {
				// We log scanning errors but continue scanning other files
				// In a real app we might want to collect these errors
				fmt.Fprintf(os.Stderr, "Error parsing %s: %v\n", path, err)
				return nil
			}
			images = append(images, imgs...)
		}
		return nil
	})

	return images, err
}

// shouldExclude checks if a path matches any exclusion pattern.
func (s *Scanner) shouldExclude(path string, isDir bool) bool {
	for _, pattern := range s.excludePatterns {
		// For directories, also check with trailing slash
		if isDir {
			matched, err := filepath.Match(pattern, path+"/")
			if err == nil && matched {
				return true
			}
		}

		matched, err := filepath.Match(pattern, path)
		if err == nil && matched {
			return true
		}

		// Also check if any parent directory matches
		// This handles patterns like "**/node_modules/**"
		parts := strings.Split(pattern, "/")
		pathParts := strings.Split(filepath.ToSlash(path), "/")

		// Simple glob matching for ** patterns
		if len(parts) > 0 {
			for i := range pathParts {
				subPath := strings.Join(pathParts[:i+1], "/")
				matched, err := filepath.Match(pattern, subPath)
				if err == nil && matched {
					return true
				}

				// Handle ** wildcard by checking if pattern contains the path segment
				for _, part := range parts {
					if part != "**" && part != "*" {
						for _, pathPart := range pathParts {
							if matched, _ := filepath.Match(part, pathPart); matched {
								// Check if this is part of a ** pattern
								if strings.Contains(pattern, "**") && strings.Contains(pattern, part) {
									return true
								}
							}
						}
					}
				}
			}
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

func parseComposeFile(path string) ([]ContainerImage, error) {
	// 1. Load project WITH interpolation (correctly loading .env)
	opts, err := cli.NewProjectOptions([]string{path},
		cli.WithEnvFiles(),
		cli.WithDotEnv,
		cli.WithOsEnv,
		cli.WithConsistency(false),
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

		name, version := splitImageAndTag(imageName)
		if version == "" {
			version = "latest"
		}

		// Check if the version is defined via environment variable in the original file
		var envVarName, envFilePath string
		if rawImage, found := rawImages[service.Name]; found && rawImage != "" {
			_, rawTag := splitImageAndTag(rawImage)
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
		})
	}

	return images, nil
}
