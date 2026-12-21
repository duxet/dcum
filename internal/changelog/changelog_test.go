package changelog

import (
	"strings"
	"testing"

	"github.com/duxet/dcum/internal/compose"
)

func TestURL(t *testing.T) {
	const releases = "https://github.com/immich-app/immich/releases/tag/v${major}.${minor}.${patch}"
	tests := []struct {
		name            string
		current, chosen string
		labels          map[string]string
		want, wantErr   string
	}{
		{
			name:    "selected version",
			current: "v3.2.4", chosen: "v3.3.0",
			labels: map[string]string{"wud.link.template": releases},
			want:   "https://github.com/immich-app/immich/releases/tag/v3.3.0",
		},
		{
			name:    "current version when none is selected",
			current: "v3.2.4",
			labels:  map[string]string{"wud.link.template": releases},
			want:    "https://github.com/immich-app/immich/releases/tag/v3.2.4",
		},
		{
			name:    "wud.link.changelog before wud.link.template",
			current: "1.0.0",
			labels: map[string]string{
				"wud.link.template":  "https://example.com/docs/${major}",
				"wud.link.changelog": "https://example.com/changes/${original}",
			},
			want: "https://example.com/changes/1.0.0",
		},
		{
			name:    "numbers as the tag has them",
			current: "2024.01.5",
			labels:  map[string]string{"wud.link.changelog": "https://example.com/${major}.${minor}.${patch}"},
			want:    "https://example.com/2024.01.5",
		},
		{
			name:    "numbers the tag leaves out",
			current: "16",
			labels:  map[string]string{"wud.link.changelog": "https://example.com/${major}.${minor}.${patch}"},
			want:    "https://example.com/16.0.0",
		},
		{
			name:    "pre-release",
			current: "v1.2.3-rc1",
			labels:  map[string]string{"wud.link.changelog": "https://example.com/${original}?pre=${prerelease}"},
			want:    "https://example.com/v1.2.3-rc1?pre=rc1",
		},
		{
			name:    "transformed tag",
			current: "1.2.3-ls45",
			labels: map[string]string{
				"wud.tag.transform":  `^(\d+\.\d+\.\d+)-ls\d+$ => $1`,
				"wud.link.changelog": "https://example.com/${transformed}/${major}/${original}",
			},
			want: "https://example.com/1.2.3/1/1.2.3-ls45",
		},
		{
			name:    "address without variables for a tag that isn't a version",
			current: "latest",
			labels:  map[string]string{"wud.link.changelog": " https://example.com/CHANGELOG.md "},
			want:    "https://example.com/CHANGELOG.md",
		},
		{
			name:    "no label",
			current: "1.0.0",
			labels:  map[string]string{"wud.tag.include": `^\d+\.\d+\.\d+$`},
			wantErr: "it has no wud.link.changelog label",
		},
		{
			name:    "tag that isn't a version",
			current: "latest",
			labels:  map[string]string{"wud.link.template": releases},
			wantErr: "its wud.link.template label uses ${major}, but latest isn't a version",
		},
		{
			name:    "unknown variable",
			current: "1.0.0",
			labels:  map[string]string{"wud.link.changelog": "https://example.com/${ version }/${build}"},
			wantErr: "its wud.link.changelog label uses ${version}; dcum fills in",
		},
		{
			name:    "file",
			current: "1.0.0",
			labels:  map[string]string{"wud.link.changelog": "file:///etc/passwd"},
			wantErr: "its wud.link.changelog label gives file:///etc/passwd, which isn't a web address",
		},
		{
			name:    "option",
			current: "1.0.0",
			labels:  map[string]string{"wud.link.changelog": "--help"},
			wantErr: "which isn't a web address",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := URL(compose.ContainerImage{
				ServiceName:    "web",
				CurrentVersion: tc.current,
				NewVersion:     tc.chosen,
				Labels:         tc.labels,
			})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("got %q, %v; want an error with %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Errorf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
