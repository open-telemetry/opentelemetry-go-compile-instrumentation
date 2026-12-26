// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/util"
)

func TestInstrumentedDir(t *testing.T) {
	tests := []struct {
		name        string
		workDir     string
		compileArgs []string
		want        string
	}{
		{
			name:        "directory of -o without -linkobj",
			workDir:     filepath.Join("work", "b002"),
			compileArgs: []string{"compile", "-o", filepath.Join("work", "b002", "_pkg_.a")},
			want:        filepath.Join("work", "b002"),
		},
		{
			name:    "directory of -linkobj on Go 1.28",
			workDir: filepath.Join("work", "export"),
			compileArgs: []string{
				"compile",
				"-o", filepath.Join("work", "export", "b002.a"),
				"-linkobj", filepath.Join("work", "b002", "_go_.o"),
			},
			want: filepath.Join("work", "b002"),
		},
		{
			name:    "directory of -linkobj with equals sign",
			workDir: filepath.Join("work", "export"),
			compileArgs: []string{
				"compile",
				"-o", filepath.Join("work", "export", "b002.a"),
				"-linkobj=" + filepath.Join("work", "b002", "_go_.o"),
			},
			want: filepath.Join("work", "b002"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ip := &instrumentPhase{workDir: tt.workDir, compileArgs: tt.compileArgs}
			assert.Equal(t, tt.want, ip.instrumentedDir())
		})
	}
}

func TestGeneratedFilesUseInstrumentedDir(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	exportDir := t.TempDir()
	pkgDir := t.TempDir()
	ip := &instrumentPhase{
		logger:  slog.Default(),
		workDir: exportDir,
		compileArgs: []string{
			"compile",
			"-o", filepath.Join(exportDir, "b002.a"),
			"-linkobj", filepath.Join(pkgDir, "_go_.o"),
		},
	}
	require.NoError(t, ip.writeGlobals("util"))
	assert.FileExists(t, filepath.Join(pkgDir, otelcGlobalsFile))
	assert.NoFileExists(t, filepath.Join(exportDir, otelcGlobalsFile))
	assert.Contains(t, ip.compileArgs, filepath.Join(pkgDir, otelcGlobalsFile))
}

func TestWriteInstrumentedUsesInstrumentedDir(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	exportDir := t.TempDir()
	pkgDir := t.TempDir()
	oldFile := filepath.Join(t.TempDir(), "util.go")
	require.NoError(t, os.WriteFile(oldFile, []byte("package util\n\nfunc Name() string { return \"a\" }\n"), 0o644))
	root, err := ast.NewAstParser().ParseSource("package util\n\nfunc Name() string { return \"a\" }\n")
	require.NoError(t, err)
	ip := &instrumentPhase{
		logger:  slog.Default(),
		workDir: exportDir,
		compileArgs: []string{
			"compile",
			"-o", filepath.Join(exportDir, "b002.a"),
			"-linkobj", filepath.Join(pkgDir, "_go_.o"),
			oldFile,
		},
	}
	require.NoError(t, ip.writeInstrumented(root, oldFile, nil))
	assert.FileExists(t, filepath.Join(pkgDir, "util.go"))
	assert.NoFileExists(t, filepath.Join(exportDir, "util.go"))
	assert.Contains(t, ip.compileArgs, filepath.Join(pkgDir, "util.go"))
}

func TestAddedFilePathUsesInstrumentedDir(t *testing.T) {
	exportDir := t.TempDir()
	pkgDir := t.TempDir()
	ip := &instrumentPhase{
		workDir: exportDir,
		compileArgs: []string{
			"compile",
			"-o", filepath.Join(exportDir, "b002.a"),
			"-linkobj", filepath.Join(pkgDir, "_go_.o"),
		},
	}
	added := filepath.Join(pkgDir, "otelc.hook.go")
	assert.Equal(t, added, ip.addedFilePath(filepath.Join("src", "hook.go")))
	ip.compileArgs = append(ip.compileArgs, added)
	assert.Equal(t, filepath.Join(pkgDir, "otelc.hook.1.go"), ip.addedFilePath(filepath.Join("src", "hook.go")))
}
