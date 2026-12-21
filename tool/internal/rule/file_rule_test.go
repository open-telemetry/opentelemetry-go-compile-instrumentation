// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestNewInstFileRule(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr bool
		check   func(*testing.T, *InstFileRule)
	}{
		{
			name: "valid rule",
			yaml: `
file: my_file.go
target: example.com/pkg
path: github.com/example/pkg
`,
			check: func(t *testing.T, r *InstFileRule) {
				assert.Equal(t, "my_file.go", r.File)
				assert.Equal(t, "example.com/pkg", r.Target.String())
				assert.Equal(t, "github.com/example/pkg", r.Path)
			},
		},
		{
			name: "valid nested rule",
			yaml: `
file: sub/nested/my_file.go
target: example.com/pkg
path: github.com/example/pkg
`,
			check: func(t *testing.T, r *InstFileRule) {
				assert.Equal(t, "sub/nested/my_file.go", r.File)
				assert.Equal(t, "example.com/pkg", r.Target.String())
				assert.Equal(t, "github.com/example/pkg", r.Path)
			},
		},
		{
			name:    "missing file field",
			yaml:    "target: example.com/pkg\npath: github.com/example/pkg",
			wantErr: true,
		},
		{
			name:    "missing path field",
			yaml:    "target: example.com/pkg\nfile: my_file.go",
			wantErr: true,
		},
		{
			name:    "dot file rejected",
			yaml:    "target: example.com/pkg\npath: github.com/example/pkg\nfile: .",
			wantErr: true,
		},
		{
			name:    "posix absolute path rejected",
			yaml:    "target: example.com/pkg\npath: github.com/example/pkg\nfile: /etc/passwd",
			wantErr: true,
		},
		{
			name:    "windows absolute path with backslash rejected",
			yaml:    "target: example.com/pkg\npath: github.com/example/pkg\nfile: C:\\secret.go",
			wantErr: true,
		},
		{
			name:    "windows absolute path with forward slash rejected",
			yaml:    "target: example.com/pkg\npath: github.com/example/pkg\nfile: C:/secret.go",
			wantErr: true,
		},
		{
			name:    "windows drive-relative path rejected",
			yaml:    "target: example.com/pkg\npath: github.com/example/pkg\nfile: C:secret.go",
			wantErr: true,
		},
		{
			name:    "windows rooted path rejected",
			yaml:    "target: example.com/pkg\npath: github.com/example/pkg\nfile: \\secret.go",
			wantErr: true,
		},
		{
			name:    "unc path rejected",
			yaml:    "target: example.com/pkg\npath: github.com/example/pkg\nfile: \\\\server\\share\\secret.go",
			wantErr: true,
		},
		{
			name:    "parent traversal rejected",
			yaml:    "target: example.com/pkg\npath: github.com/example/pkg\nfile: ../secret.go",
			wantErr: true,
		},
		{
			name:    "multi-level parent traversal rejected",
			yaml:    "target: example.com/pkg\npath: github.com/example/pkg\nfile: ../../secret.go",
			wantErr: true,
		},
		{
			name:    "nested parent traversal rejected",
			yaml:    "target: example.com/pkg\npath: github.com/example/pkg\nfile: sub/../../secret.go",
			wantErr: true,
		},
		{
			name:    "backslash parent traversal rejected",
			yaml:    "target: example.com/pkg\npath: github.com/example/pkg\nfile: ..\\secret.go",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fields map[string]any
			_ = yaml.Unmarshal([]byte(tt.yaml), &fields)
			data, _ := yaml.Marshal(fields)

			r, err := NewInstFileRule(data, tt.name)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, r)
			if tt.check != nil {
				tt.check(t, r)
			}
		})
	}
}

func TestFileRuleInternalLinks(t *testing.T) {
	const source = "file: runtime_gls.go\npath: <internal>\n"
	_, invalidErr := NewInstFileRule([]byte(source+"links: [example.com/hooks]"), "internal")
	require.ErrorContains(t, invalidErr, "links cannot be set for path <internal>")

	for _, links := range []string{"", "links: []"} {
		r, err := NewInstFileRule([]byte(source+links), "internal")
		require.NoError(t, err)
		assert.Empty(t, r.LinkPaths())
	}
}

func TestFileRuleLinkPaths(t *testing.T) {
	const source = "file: bridge.go\npath: example.com/source\n"
	for _, tc := range []struct {
		yaml string
		want []string
	}{
		{"", []string{"example.com/source"}},
		{"links: []", []string{}},
		{"links: [example.com/a, example.com/b]", []string{"example.com/a", "example.com/b"}},
	} {
		r, err := NewInstFileRule([]byte(source+tc.yaml), "bridge")
		require.NoError(t, err)
		assert.Equal(t, tc.want, r.LinkPaths())
		assert.Equal(t, "example.com/source", r.Path)

		// The stored rule must distinguish omitted links from an explicit empty list.
		data, err := json.Marshal(r)
		require.NoError(t, err)
		if tc.yaml == "" {
			assert.NotContains(t, string(data), `"links"`)
		}
		var stored InstFileRule
		require.NoError(t, json.Unmarshal(data, &stored))
		assert.Equal(t, tc.want, stored.LinkPaths())
	}
	for _, path := range []string{"", " ", "../hooks", "example.com/bad path"} {
		_, err := NewInstFileRule([]byte(source+"links: ['"+path+"']"), "bridge")
		require.ErrorContains(t, err, "invalid add_file link")
	}
}
