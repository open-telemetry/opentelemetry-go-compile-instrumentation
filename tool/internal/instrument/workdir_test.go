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

func TestCompileWorkDir(t *testing.T) {
	tests := []struct {
		name        string
		compileArgs []string
		want        string
	}{
		{
			name:        "directory of -o without -linkobj",
			compileArgs: []string{"compile", "-o", filepath.Join("work", "b002", "_pkg_.a")},
			want:        filepath.Join("work", "b002"),
		},
		{
			name: "directory of -linkobj on Go 1.28",
			compileArgs: []string{
				"compile",
				"-o", filepath.Join("work", "export", "b002.a"),
				"-linkobj", filepath.Join("work", "b002", "_go_.o"),
			},
			want: filepath.Join("work", "b002"),
		},
		{
			name: "directory of -linkobj with equals sign",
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
			assert.Equal(t, tt.want, compileWorkDir(tt.compileArgs))
		})
	}
}

func TestAddedFilePathUsesWorkDir(t *testing.T) {
	workDir := t.TempDir()
	ip := &instrumentPhase{
		workDir: workDir,
		compileArgs: []string{
			"compile",
			"-o", filepath.Join(t.TempDir(), "b002.a"),
			"-linkobj", filepath.Join(workDir, "_go_.o"),
		},
	}
	added := filepath.Join(workDir, "otelc.hook.go")
	assert.Equal(t, added, ip.addedFilePath(filepath.Join("src", "hook.go")))
	ip.compileArgs = append(ip.compileArgs, added)
	assert.Equal(t, filepath.Join(workDir, "otelc.hook.1.go"), ip.addedFilePath(filepath.Join("src", "hook.go")))
}

func TestGeneratedFilesWriteToWorkDir(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	workDir := t.TempDir()
	otherDir := t.TempDir()
	ip := &instrumentPhase{
		logger:  slog.Default(),
		workDir: workDir,
		compileArgs: []string{
			"compile",
			"-o", filepath.Join(otherDir, "b002.a"),
			"-linkobj", filepath.Join(workDir, "_go_.o"),
		},
	}
	require.NoError(t, ip.writeGlobals("util"))
	assert.FileExists(t, filepath.Join(workDir, otelcGlobalsFile))
	assert.NoFileExists(t, filepath.Join(otherDir, otelcGlobalsFile))
	assert.Contains(t, ip.compileArgs, filepath.Join(workDir, otelcGlobalsFile))
}

func TestWriteInstrumentedWritesToWorkDir(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	workDir := t.TempDir()
	otherDir := t.TempDir()
	oldFile := filepath.Join(t.TempDir(), "util.go")
	require.NoError(t, os.WriteFile(oldFile, []byte("package util\n\nfunc Name() string { return \"a\" }\n"), 0o644))
	root, err := ast.NewAstParser().ParseSource("package util\n\nfunc Name() string { return \"a\" }\n")
	require.NoError(t, err)
	ip := &instrumentPhase{
		logger:  slog.Default(),
		workDir: workDir,
		compileArgs: []string{
			"compile",
			"-o", filepath.Join(otherDir, "b002.a"),
			"-linkobj", filepath.Join(workDir, "_go_.o"),
			oldFile,
		},
	}
	require.NoError(t, ip.writeInstrumented(root, oldFile, nil))
	assert.FileExists(t, filepath.Join(workDir, "util.go"))
	assert.NoFileExists(t, filepath.Join(otherDir, "util.go"))
	assert.Contains(t, ip.compileArgs, filepath.Join(workDir, "util.go"))
}
