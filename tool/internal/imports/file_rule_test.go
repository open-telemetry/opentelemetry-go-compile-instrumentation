// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package imports

import (
	"go/build"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

func TestReadFileRuleSource(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	source := []byte("package hooks\nimport \"fmt\"\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hooks.go"), source, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "outside.go"), source, 0o600))
	require.NoError(t, os.Symlink("hooks.go", filepath.Join(dir, "contained.go")))
	require.NoError(t, os.Symlink(filepath.Join(outside, "outside.go"), filepath.Join(dir, "absolute.go")))
	relative, err := filepath.Rel(dir, filepath.Join(outside, "outside.go"))
	require.NoError(t, err)
	require.NoError(t, os.Symlink(relative, filepath.Join(dir, "escaping.go")))
	for _, file := range []string{"hooks.go", "contained.go"} {
		t.Run(file, func(t *testing.T) {
			path, data, readErr := ReadFileRuleSource(&rule.InstFileRule{ResolvedPath: dir, File: file})
			require.NoError(t, readErr)
			assert.Equal(t, filepath.Join(dir, file), path)
			assert.Equal(t, source, data)
		})
	}
	for _, file := range []string{"absolute.go", "escaping.go", relative, filepath.Join(outside, "outside.go"), "C:outside.go", "missing.go", ""} {
		t.Run("rejects/"+file, func(t *testing.T) {
			fr := &rule.InstFileRule{ResolvedPath: dir, File: file}
			_, _, readErr := ReadFileRuleSource(fr)
			require.Error(t, readErr)
			bctx := build.Default
			paths, scanErr := FileRuleImports(&bctx, fr)
			require.Error(t, scanErr)
			assert.Empty(t, paths)
		})
	}
	_, _, err = ReadFileRuleSource(&rule.InstFileRule{File: "hooks.go"})
	require.ErrorContains(t, err, "resolved path")
	_, data, err := ReadFileRuleSource(&rule.InstFileRule{Path: util.InternalPath, File: "runtime_gls.go"})
	require.NoError(t, err)
	assert.Contains(t, string(data), "package runtime")
}

func TestFileRuleImports(t *testing.T) {
	dir := t.TempDir()
	bctx := build.Default
	for _, tt := range []struct {
		name, source string
		tags         []string
		want         []string
		wantError    bool
	}{
		{name: "imports", source: "package hooks\nimport (\"fmt\"; _ `net/http`)\n", want: []string{"fmt", "net/http"}},
		{name: "excluded", source: "//go:build customtag\n\npackage hooks\nimport \"fmt\"\n"},
		{name: "included", source: "//go:build customtag\n\npackage hooks\nimport \"fmt\"\n", tags: []string{"customtag"}, want: []string{"fmt"}},
		{name: "ignore", source: "//go:build ignore\n\npackage hooks\nimport \"fmt\"\n", want: []string{"fmt"}},
		{name: "bad constraint", source: "//go:build (\n\npackage hooks\n", wantError: true},
		{name: "bad syntax", source: "not go", wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "hooks.go"), []byte(tt.source), 0o600))
			bctx.BuildTags = tt.tags
			paths, err := FileRuleImports(&bctx, &rule.InstFileRule{ResolvedPath: dir, File: "hooks.go"})
			if tt.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.want, paths)
		})
	}
}
