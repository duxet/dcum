package compose

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Redacted replaces the values that ServiceSetup leaves out.
const Redacted = "<redacted>"

// secretName matches the names of settings whose values are likely secrets,
// like POSTGRES_PASSWORD, API_TOKEN or a basicauth.users label.
var secretName = regexp.MustCompile(`(?i)pass|pwd|secret|token|key|credential|private|salt|signature|cookie|dsn|license|basicauth|digestauth`)

// secretFlag matches a command-line flag whose value is likely a secret,
// like --requirepass, and its value, given with = or a space.
var secretFlag = regexp.MustCompile(`(?i)(--?[a-z0-9_.-]*(?:pass|secret|token|key)[a-z0-9_.-]*)(=|\s+)(\S+)`)

// secretFlagName matches a flag like the one in secretFlag on its own, as an
// item of a command list, where its value is the next item.
var secretFlagName = regexp.MustCompile(`(?i)^--?[a-z0-9_.-]*(?:pass|secret|token|key)[a-z0-9_.-]*$`)

// urlUserinfo matches the user and password in a URL, like
// postgres://user:password@db/app.
var urlUserinfo = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/\s@]+@`)

// ServiceSetup returns the definition of a service as its compose file has
// it, as YAML: variables like ${VERSION} aren't replaced, and files it
// extends or includes aren't read. Values that look like secrets are
// replaced with Redacted: those of variables, labels and other settings
// whose names look like secrets, of flags like --password, and the users
// and passwords in URLs. Values that refer to a variable, like
// ${DB_PASSWORD}, are kept, since they show which variable is used.
func ServiceSetup(path, service string) (string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var doc struct {
		Services map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return "", fmt.Errorf("parsing %s: %w", path, err)
	}
	definition, ok := doc.Services[service]
	if !ok {
		return "", fmt.Errorf("%s has no service %s", path, service)
	}
	out, err := yaml.Marshal(map[string]any{service: redact(definition)})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// redact returns v with the values that look like secrets replaced.
func redact(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, value := range v {
			if secretName.MatchString(key) && isScalar(value) && !isReference(value) {
				out[key] = Redacted
				continue
			}
			out[key] = redact(value)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				out[i] = redact(item)
				continue
			}
			// An item like --requirepass is followed by its value.
			if i > 0 {
				if prev, ok := v[i-1].(string); ok && secretFlagName.MatchString(prev) && !isReference(s) {
					out[i] = Redacted
					continue
				}
			}
			// An item like POSTGRES_PASSWORD=secret, in a list of variables
			// or labels.
			if name, value, found := strings.Cut(s, "="); found && !strings.HasPrefix(name, "-") && secretName.MatchString(name) && !isReference(value) {
				out[i] = name + "=" + Redacted
				continue
			}
			out[i] = redactString(s)
		}
		return out
	case string:
		return redactString(v)
	default:
		return v
	}
}

// redactString replaces the secrets in the flags and URLs of s.
func redactString(s string) string {
	s = secretFlag.ReplaceAllStringFunc(s, func(m string) string {
		parts := secretFlag.FindStringSubmatch(m)
		if isReference(parts[3]) {
			return m
		}
		return parts[1] + parts[2] + Redacted
	})
	return urlUserinfo.ReplaceAllString(s, "${1}"+Redacted+"@")
}

func isScalar(v any) bool {
	switch v.(type) {
	case map[string]any, []any:
		return false
	}
	return true
}

// isReference reports whether v is only a reference to a variable, like
// ${DB_PASSWORD} or $DB_PASSWORD, which is no secret itself.
func isReference(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	m := varRegex.FindString(s)
	return m != "" && m == strings.TrimSpace(s)
}
