// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package pkgload

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

func TestCollectPackageNames(t *testing.T) {
	// Package b is shared by a and c, a diamond dependency. The walk
	// must visit b once and not repeat work.
	b := &packages.Package{PkgPath: "example.com/b", Name: "bpkg"}
	c := &packages.Package{PkgPath: "example.com/c", Name: "cpkg", Imports: map[string]*packages.Package{"b": b}}
	a := &packages.Package{
		PkgPath: "example.com/a",
		Name:    "apkg",
		Imports: map[string]*packages.Package{"b": b, "c": c},
	}

	names := CollectPackageNames([]*packages.Package{a})

	assert.Equal(t, map[string]string{
		"example.com/a": "apkg",
		"example.com/b": "bpkg",
		"example.com/c": "cpkg",
	}, names)
}

func TestCollectPackageNames_TestVariantImports(t *testing.T) {
	// The in-package test variant shares PkgPath with the base package but has
	// a distinct ID (e.g. "example.com/a [example.com/a.test]"). Imports used
	// only by _test.go files must still be collected into the name table.
	helper := &packages.Package{
		ID:      "example.com/helper",
		PkgPath: "example.com/helper",
		Name:    "helper",
	}
	basePkg := &packages.Package{
		ID:      "example.com/a",
		PkgPath: "example.com/a",
		Name:    "apkg",
	}
	testPkg := &packages.Package{
		ID:      "example.com/a [example.com/a.test]",
		PkgPath: "example.com/a",
		Name:    "apkg",
		Imports: map[string]*packages.Package{
			"example.com/helper": helper,
		},
	}

	names := CollectPackageNames([]*packages.Package{basePkg, testPkg})

	assert.Equal(t, map[string]string{
		"example.com/a":      "apkg",
		"example.com/helper": "helper",
	}, names)
}

func TestCollectPackageNames_SkipsEmptyName(t *testing.T) {
	pkg := &packages.Package{PkgPath: "example.com/broken", Name: ""}

	names := CollectPackageNames([]*packages.Package{pkg})

	assert.Empty(t, names)
}

func TestCollectPackageNames_EmptyInput(t *testing.T) {
	names := CollectPackageNames(nil)

	assert.Empty(t, names)
}

func TestLoadPackages(t *testing.T) {
	pkgs, err := LoadPackages(t.Context(), packages.NeedName, nil, false, "fmt")
	require.NoError(t, err)
	require.Len(t, pkgs, 1)
	assert.Equal(t, "fmt", pkgs[0].Name)
	assert.Equal(t, "fmt", pkgs[0].PkgPath)
}

func TestLoadPackagesWithChangeDirectoryFlag(t *testing.T) {
	tmpDir := t.TempDir()
	appDir := filepath.Join(tmpDir, "app")
	require.NoError(t, os.MkdirAll(appDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(appDir, "go.mod"),
		[]byte("module example.com/app\n\ngo 1.21\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(appDir, "main.go"),
		[]byte("package main\n\nfunc main() {}\n"),
		0o644,
	))
	t.Chdir(tmpDir)

	for _, buildFlags := range [][]string{{"-C", "app"}, {"-C=app"}, {"--C", "app"}, {"--C=app"}} {
		pkgs, err := LoadPackages(t.Context(), packages.NeedName|packages.NeedModule, buildFlags, false, ".")
		require.NoError(t, err)
		require.Len(t, pkgs, 1)
		require.NotNil(t, pkgs[0].Module)
		assert.Equal(t, "example.com/app", pkgs[0].Module.Path)
	}

	absFlags := [][]string{{"-C", appDir}, {"-C=" + appDir}, {"--C", appDir}, {"--C=" + appDir}}
	for _, buildFlags := range absFlags {
		pkgs, err := LoadPackages(t.Context(), packages.NeedName|packages.NeedModule, buildFlags, false, ".")
		require.NoError(t, err)
		require.Len(t, pkgs, 1)
		require.NotNil(t, pkgs[0].Module)
		assert.Equal(t, "example.com/app", pkgs[0].Module.Path)
	}
}

func TestLoadDirFromBuildFlags(t *testing.T) {
	base := t.TempDir()
	t.Chdir(base)
	wd, err := os.Getwd()
	require.NoError(t, err)
	appDir := filepath.Join(wd, "app")

	tests := []struct {
		name      string
		flags     []string
		wantDir   string
		wantFlags []string
		wantErr   string
	}{
		{
			name:      "separate -C relative",
			flags:     []string{"-C", "app", "-tags=foo"},
			wantDir:   appDir,
			wantFlags: []string{"-tags=foo"},
		},
		{
			name:      "joined -C= relative",
			flags:     []string{"-C=app", "-race"},
			wantDir:   appDir,
			wantFlags: []string{"-race"},
		},
		{
			name:      "separate --C absolute",
			flags:     []string{"--C", appDir, "-trimpath"},
			wantDir:   appDir,
			wantFlags: []string{"-trimpath"},
		},
		{
			name:      "joined --C= absolute",
			flags:     []string{"--C=" + appDir, "-mod=readonly"},
			wantDir:   appDir,
			wantFlags: []string{"-mod=readonly"},
		},
		{
			name:      "value of another flag resembling -C is preserved",
			flags:     []string{"-tags", "-C", "-ldflags", "-C=other"},
			wantDir:   "",
			wantFlags: []string{"-tags", "-C", "-ldflags", "-C=other"},
		},
		{
			name:      "double-dash flag value resembling -C is preserved",
			flags:     []string{"--tags", "-C", "-C", "app"},
			wantDir:   appDir,
			wantFlags: []string{"--tags", "-C"},
		},
		{
			name:      "terminator stops flag parsing",
			flags:     []string{"-race", "--", "-C", "app"},
			wantDir:   "",
			wantFlags: []string{"-race", "--", "-C", "app"},
		},
		{
			name:    "missing value for -C",
			flags:   []string{"-C"},
			wantErr: "missing value for -C",
		},
		{
			name:    "missing value for --C",
			flags:   []string{"--C"},
			wantErr: "missing value for --C",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotDir, gotFlags, parseErr := loadDirFromBuildFlags(tt.flags)
			if tt.wantErr != "" {
				require.ErrorContains(t, parseErr, tt.wantErr)
				return
			}
			require.NoError(t, parseErr)
			assert.Equal(t, tt.wantDir, gotDir)
			assert.Equal(t, tt.wantFlags, gotFlags)
		})
	}
}

func TestGOROOT(t *testing.T) {
	goroot, err := GOROOT(t.Context(), nil)
	require.NoError(t, err)

	pkgs, err := LoadPackages(t.Context(), packages.NeedFiles|packages.NeedModule, nil, false, "fmt")
	require.NoError(t, err)
	require.Len(t, pkgs, 1)
	require.Nil(t, pkgs[0].Module)
	require.NotEmpty(t, pkgs[0].GoFiles)
	assert.Equal(t, filepath.Join(goroot, "src", "fmt"), filepath.Dir(pkgs[0].GoFiles[0]))

	_, err = GOROOT(t.Context(), []string{"-C"})
	require.ErrorContains(t, err, "missing value for -C")

	_, err = GOROOT(t.Context(), []string{"-C", filepath.Join(t.TempDir(), "missing")})
	require.ErrorContains(t, err, "go env GOROOT")
}

func TestResolvePackageName(t *testing.T) {
	tests := []struct {
		importPath string
		expected   string
	}{
		{"fmt", "fmt"},
		{"encoding/json", "json"},
		{"net/http", "http"},
		{"context", "context"},
		{"io", "io"},
		{"strings", "strings"},
		{"sync", "sync"},
		{"time", "time"},
		{"github.com/dave/dst", "dst"},
		{"github.com/stretchr/testify/assert", "assert"},
	}

	for _, tt := range tests {
		t.Run(tt.importPath, func(t *testing.T) {
			result, err := ResolvePackageName(t.Context(), tt.importPath)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestResolvePackageNameFailure(t *testing.T) {
	// A package inside this module that does not exist: go list reports it
	// without a network lookup.
	const missing = "go.opentelemetry.io/otelc/tool/internal/pkgload/doesnotexist"

	name, err := ResolvePackageName(t.Context(), missing)
	require.Error(t, err)
	assert.Empty(t, name)
	assert.Contains(t, err.Error(), missing)
}

func TestResolvePackageNameBadBuildFlags(t *testing.T) {
	name, err := ResolvePackageName(t.Context(), "fmt", "-C", filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)
	assert.Empty(t, name)
	assert.Contains(t, err.Error(), "fmt")
}

func TestResolveExportFiles(t *testing.T) {
	ctx := t.Context()

	// Test with a standard library package
	archives, err := ResolveExportFiles(ctx, "fmt")
	require.NoError(t, err)

	// Should have fmt and its dependencies
	fmtArchive, exists := archives["fmt"]
	assert.True(t, exists, "fmt should be in the result")
	assert.NotEmpty(t, fmtArchive, "fmt archive path should not be empty")

	// fmt depends on other packages, so we should have more than one
	assert.Greater(t, len(archives), 1, "should have dependencies")

	t.Logf("Resolved %d packages for fmt", len(archives))
	t.Logf("fmt archive: %s", fmtArchive)
}

func TestResolveExportFiles_InvalidPackage(t *testing.T) {
	ctx := t.Context()

	// Test with a non-existent package
	_, err := ResolveExportFiles(ctx, "this/package/does/not/exist")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "loading package")
}

func TestResolveExportFiles_MultiplePackages(t *testing.T) {
	ctx := t.Context()

	// Test with net/http which has many dependencies
	archives, err := ResolveExportFiles(ctx, "net/http")
	require.NoError(t, err)

	// Should include net/http itself
	httpArchive, exists := archives["net/http"]
	assert.True(t, exists, "net/http should be in the result")
	assert.NotEmpty(t, httpArchive, "net/http archive path should not be empty")
	assert.FileExists(t, httpArchive, "net/http export file should exist")

	// Should include some of its dependencies
	assert.Contains(t, archives, "net")
	assert.Contains(t, archives, "fmt")
	assert.FileExists(t, archives["net"], "net export file should exist")
	assert.FileExists(t, archives["fmt"], "fmt export file should exist")

	t.Logf("Resolved %d packages for net/http", len(archives))
}

func TestResolveExportFiles_NoExportFile(t *testing.T) {
	ctx := t.Context()

	// Test with "unsafe" which has no export archive
	archives, err := ResolveExportFiles(ctx, "unsafe")
	require.Error(t, err, "unsafe package should not have an export archive")
	assert.Contains(t, err.Error(), "not found or has no export file")
	assert.Nil(t, archives)
}

func TestGetPackageDir(t *testing.T) {
	tmpDir := t.TempDir()

	tests := []struct {
		name    string
		goFiles []string
		dir     string
		want    string
	}{
		{
			name:    "package with single go file",
			goFiles: []string{filepath.Join("path_to_project", "main.go")},
		},
		{
			name:    "package with multiple go files",
			goFiles: []string{filepath.Join("path_to_project", "main.go"), filepath.Join("path_to_project", "util.go")},
		},
		{
			name:    "package with nested path",
			goFiles: []string{filepath.Join("path_to_project", "cmd", "server", "main.go")},
		},
		{
			name:    "package with absolute path",
			goFiles: []string{filepath.Join(tmpDir, "main.go")},
		},
		{
			name:    "package with no go files",
			goFiles: nil,
		},
		{
			name:    "package with empty go files slice",
			goFiles: []string{},
		},
		{
			name: "package with only test files",
			dir:  filepath.Join(tmpDir, "testonly"),
			want: filepath.Join(tmpDir, "testonly"),
		},
		{
			name:    "go files take precedence over dir",
			goFiles: []string{filepath.Join("path_to_project", "main.go")},
			dir:     tmpDir,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expected := tt.want
			if len(tt.goFiles) > 0 {
				expected = filepath.Dir(tt.goFiles[0])
			}

			pkg := &packages.Package{}
			pkg.GoFiles = tt.goFiles
			pkg.Dir = tt.dir
			result := PackageDir(pkg)
			if result != expected {
				t.Errorf("GetPackageDir() = %q, expected %q", result, expected)
			}
		})
	}
}

func TestResolveModuleDir(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(t *testing.T, root string) string
		expectedDir string
		expectError bool
	}{
		{
			name: "finds go.mod in current directory",
			setup: func(t *testing.T, root string) string {
				err := os.WriteFile(
					filepath.Join(root, "go.mod"),
					[]byte("module example.com/test\n"),
					0o644,
				)
				require.NoError(t, err)

				err = os.WriteFile(
					filepath.Join(root, "main.go"),
					[]byte("package main\n\nfunc main() {}\n"),
					0o644,
				)
				require.NoError(t, err)

				return root
			},
			expectedDir: ".",
		},
		{
			name: "finds go.mod in parent directory",
			setup: func(t *testing.T, root string) string {
				err := os.WriteFile(
					filepath.Join(root, "go.mod"),
					[]byte("module example.com/test\n"),
					0o644,
				)
				require.NoError(t, err)

				nested := filepath.Join(root, "a", "b", "c")
				err = os.MkdirAll(nested, 0o755)
				require.NoError(t, err)

				err = os.WriteFile(
					filepath.Join(nested, "main.go"),
					[]byte("package main\n\nfunc main() {}\n"),
					0o644,
				)
				require.NoError(t, err)

				return nested
			},
			expectedDir: ".",
		},
		{
			name: "returns error when no go.mod exists",
			setup: func(t *testing.T, root string) string {
				return root
			},
			expectError: true,
		},
		{
			name: "fails for directory without go files",
			setup: func(t *testing.T, root string) string {
				err := os.WriteFile(
					filepath.Join(root, "go.mod"),
					[]byte("module example.com/test\n"),
					0o644,
				)
				require.NoError(t, err)

				emptyDir := filepath.Join(root, "empty")
				err = os.MkdirAll(emptyDir, 0o755)
				require.NoError(t, err)

				return emptyDir
			},
			expectError: true,
		},
		{
			name: "finds module of build-tag-excluded package",
			setup: func(t *testing.T, root string) string {
				err := os.WriteFile(
					filepath.Join(root, "go.mod"),
					[]byte("module example.com/test\n"),
					0o644,
				)
				require.NoError(t, err)

				err = os.WriteFile(
					filepath.Join(root, "main.go"),
					[]byte("//go:build never\n\npackage main\n"),
					0o644,
				)
				require.NoError(t, err)

				return root
			},
			expectedDir: ".",
		},
		{
			name: "finds module of package marked go:build ignore",
			setup: func(t *testing.T, root string) string {
				err := os.WriteFile(
					filepath.Join(root, "go.mod"),
					[]byte("module example.com/test\n"),
					0o644,
				)
				require.NoError(t, err)

				gen := filepath.Join(root, "gen")
				err = os.MkdirAll(gen, 0o755)
				require.NoError(t, err)

				err = os.WriteFile(
					filepath.Join(gen, "gen.go"),
					[]byte("//go:build ignore\n\npackage main\n\nfunc main() {}\n"),
					0o644,
				)
				require.NoError(t, err)

				return gen
			},
			expectedDir: ".",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			workDir := tt.setup(t, tmpDir)

			t.Chdir(workDir)

			ctx := t.Context()
			mod, err := ResolveModule(ctx, workDir)

			if tt.expectError {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			require.Equal(t, "example.com/test", mod.Path)

			expectedDir := tmpDir
			if tt.expectedDir != "." {
				expectedDir = tt.expectedDir
			}

			require.Equal(t, expectedDir, mod.Dir)
			moduleDir, err := resolveModuleDir(ctx, workDir)
			require.NoError(t, err)
			require.Equal(t, expectedDir, moduleDir)
		})
	}
}

func TestModuleAndWorkspace(t *testing.T) {
	t.Run("resolves the module dir", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module m\n\ngo 1.25.0\n"), 0o644))
		dir, workspace, err := ModuleAndWorkspace(t.Context(), root)
		require.NoError(t, err)
		assert.FileExists(t, filepath.Join(dir, "go.mod"))
		assert.False(t, workspace)
	})
	t.Run("resolves from a subdirectory", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module m\n\ngo 1.25.0\n"), 0o644))
		sub := filepath.Join(root, "a", "b")
		require.NoError(t, os.MkdirAll(sub, 0o755))
		dir, workspace, err := ModuleAndWorkspace(t.Context(), sub)
		require.NoError(t, err)
		assert.FileExists(t, filepath.Join(dir, "go.mod"))
		assert.False(t, workspace)
	})
	t.Run("empty outside a module", func(t *testing.T) {
		dir, workspace, err := ModuleAndWorkspace(t.Context(), t.TempDir())
		require.NoError(t, err)
		assert.Empty(t, dir)
		assert.False(t, workspace)
	})
	t.Run("false outside a workspace", func(t *testing.T) {
		_, workspace, err := ModuleAndWorkspace(t.Context(), t.TempDir())
		require.NoError(t, err)
		assert.False(t, workspace)
	})
	t.Run("true inside a workspace", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "go.work"), []byte("go 1.25.0\n\nuse .\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module m\n\ngo 1.25.0\n"), 0o644))
		dir, workspace, err := ModuleAndWorkspace(t.Context(), root)
		require.NoError(t, err)
		assert.True(t, workspace)
		assert.FileExists(t, filepath.Join(dir, "go.mod"))
	})
	t.Run("true from a subdirectory of a workspace", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "go.work"), []byte("go 1.25.0\n\nuse .\n"), 0o644))
		sub := filepath.Join(root, "a", "b")
		require.NoError(t, os.MkdirAll(sub, 0o755))
		_, workspace, err := ModuleAndWorkspace(t.Context(), sub)
		require.NoError(t, err)
		assert.True(t, workspace)
	})
	t.Run("false when explicitly disabled", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "go.work"), []byte("go 1.25.0\n\nuse .\n"), 0o644))
		t.Setenv("GOWORK", "off")
		_, workspace, err := ModuleAndWorkspace(t.Context(), root)
		require.NoError(t, err)
		assert.False(t, workspace)
	})
}

func TestModuleAndWorkFile(t *testing.T) {
	t.Run("returns the go.work file of a workspace", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "go.work"), []byte("go 1.25.0\n\nuse .\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module m\n\ngo 1.25.0\n"), 0o644))
		sub := filepath.Join(root, "a")
		require.NoError(t, os.MkdirAll(sub, 0o755))
		dir, workFile, err := ModuleAndWorkFile(t.Context(), sub)
		require.NoError(t, err)
		assert.FileExists(t, filepath.Join(dir, "go.mod"))
		assert.Equal(t, "go.work", filepath.Base(workFile))
		assert.FileExists(t, workFile)
	})
	t.Run("empty outside a workspace", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module m\n\ngo 1.25.0\n"), 0o644))
		_, workFile, err := ModuleAndWorkFile(t.Context(), root)
		require.NoError(t, err)
		assert.Empty(t, workFile)
	})
	t.Run("empty when explicitly disabled", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "go.work"), []byte("go 1.25.0\n\nuse .\n"), 0o644))
		t.Setenv("GOWORK", "off")
		_, workFile, err := ModuleAndWorkFile(t.Context(), root)
		require.NoError(t, err)
		assert.Empty(t, workFile)
	})
	t.Run("fails when go env fails", func(t *testing.T) {
		fakeGoOnPath(t, "exit 1")
		_, _, err := ModuleAndWorkFile(t.Context(), t.TempDir())
		require.ErrorContains(t, err, "running go env GOMOD GOWORK")
	})
	t.Run("fails when go env prints one line", func(t *testing.T) {
		fakeGoOnPath(t, "printf '/m/go.mod'")
		_, _, err := ModuleAndWorkFile(t.Context(), t.TempDir())
		require.ErrorContains(t, err, "unexpected output from go env GOMOD GOWORK")
	})
}

// fakeGoOnPath makes a shell script with body the only go command on PATH.
func fakeGoOnPath(t *testing.T, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake go command is a shell script")
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go"), []byte("#!/bin/sh\n"+body+"\n"), 0o755))
	t.Setenv("PATH", dir)
}

func TestFindModuleDirs(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)

	require.NoError(t, os.WriteFile(
		filepath.Join(tmp, "go.mod"),
		[]byte("module example.com/test\n\ngo 1.25\n"),
		0o644,
	))

	mainFile := filepath.Join(tmp, "main.go")
	require.NoError(t, os.WriteFile(
		mainFile,
		[]byte("package main\n"),
		0o644,
	))

	// A file only a tagged build compiles, as in go build -tags tools tool.go.
	toolDir := filepath.Join(tmp, "tool")
	require.NoError(t, os.MkdirAll(toolDir, 0o755))
	toolFile := filepath.Join(toolDir, "tool.go")
	require.NoError(t, os.WriteFile(
		toolFile,
		[]byte("//go:build tools\n\npackage main\n\nfunc main() {}\n"),
		0o644,
	))

	tests := []struct {
		name    string
		pkgs    []*packages.Package
		want    []string
		wantErr bool
	}{
		{
			name: "collects module dirs in sorted order",
			pkgs: []*packages.Package{
				{
					PkgPath: "example.com/b",
					GoFiles: []string{"/tmp/modb/b.go"},
					Module: &packages.Module{
						Dir: "/tmp/modb",
					},
				},
				{
					PkgPath: "example.com/a",
					GoFiles: []string{"/tmp/moda/a.go"},
					Module: &packages.Module{
						Dir: "/tmp/moda",
					},
				},
			},
			want: []string{
				"/tmp/moda",
				"/tmp/modb",
			},
		},
		{
			name: "deduplicates module dirs across multiple packages",
			pkgs: []*packages.Package{
				{
					PkgPath: "example.com/a",
					GoFiles: []string{"/tmp/mod/a.go"},
					Module: &packages.Module{
						Dir: "/tmp/mod",
					},
				},
				{
					PkgPath: "example.com/b",
					GoFiles: []string{"/tmp/mod/b.go"},
					Module: &packages.Module{
						Dir: "/tmp/mod",
					},
				},
				{
					PkgPath: "example.com/c",
					GoFiles: []string{"/tmp/mod/c.go"},
					Module: &packages.Module{
						Dir: "/tmp/mod",
					},
				},
			},
			want: []string{
				"/tmp/mod",
			},
		},
		{
			name: "skips package without module",
			pkgs: []*packages.Package{
				{
					PkgPath: "example.com/a",
					GoFiles: []string{"/tmp/a.go"},
				},
			},
			want: []string{},
		},
		{
			name: "uses module dir of package without go files",
			pkgs: []*packages.Package{
				{
					PkgPath: "example.com/a",
					Module: &packages.Module{
						Dir: "/tmp/mod",
					},
				},
			},
			want: []string{
				"/tmp/mod",
			},
		},
		{
			name: "errors when command line package has no directory",
			pkgs: []*packages.Package{
				{
					PkgPath: CommandLineArgumentsPackage,
				},
			},
			wantErr: true,
		},
		{
			name: "resolves module dir for command line package with only test files",
			pkgs: []*packages.Package{
				{
					PkgPath: CommandLineArgumentsPackage,
					Dir:     tmp,
				},
			},
			want: []string{
				tmp,
			},
		},
		{
			name: "resolves module dir for command line package",
			pkgs: []*packages.Package{
				{
					PkgPath: CommandLineArgumentsPackage,
					GoFiles: []string{mainFile},
				},
			},
			want: []string{
				tmp,
			},
		},
		{
			name: "resolves module dir for command line file that needs a build tag",
			pkgs: []*packages.Package{
				{
					PkgPath: CommandLineArgumentsPackage,
					GoFiles: []string{toolFile},
				},
			},
			want: []string{
				tmp,
			},
		},
		{
			name: "errors when command line package is not inside a module",
			pkgs: []*packages.Package{
				{
					PkgPath: CommandLineArgumentsPackage,
					GoFiles: []string{"/tmp/a.go"},
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FindModuleDirs(t.Context(), tt.pkgs)

			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, got, "must return no partial result on error")
				return
			}

			require.NoError(t, err)
			assert.NotNil(t, got, "empty result must be non-nil")
			assert.Equal(t, tt.want, got)
			assert.True(t, slices.IsSorted(got), "output must be sorted")
		})
	}
}

// writeBatchFixture writes a module whose packages a and c both import b,
// the shared transitive dependency the batch resolver must walk once.
func writeBatchFixture(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"),
		[]byte("module example.com/batch\n\ngo 1.25.0\n"), 0o644))
	packages := map[string]string{
		"b": "package b\n\nfunc B() int { return 1 }\n",
		"a": "package a\n\nimport \"example.com/batch/b\"\n\nfunc A() int { return b.B() }\n",
		"c": "package c\n\nimport \"example.com/batch/b\"\n\nfunc C() int { return b.B() }\n",
	}
	for name, content := range packages {
		require.NoError(t, os.MkdirAll(filepath.Join(root, name), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, name, name+".go"), []byte(content), 0o644))
	}
	t.Chdir(root)
}

func TestResolveExportFilesBatch_EmptyInput(t *testing.T) {
	resolved, failed, err := ResolveExportFilesBatch(t.Context(), nil)

	require.NoError(t, err)
	assert.Empty(t, resolved)
	assert.Empty(t, failed)
}

func TestResolveExportFilesBatch_ResolvesRootsAndSharedDependencies(t *testing.T) {
	writeBatchFixture(t)

	resolved, failed, err := ResolveExportFilesBatch(t.Context(),
		[]string{"example.com/batch/a", "example.com/batch/c"})

	require.NoError(t, err)
	assert.Empty(t, failed)
	// Both roots and the shared dependency b must resolve to a real export
	// file; b is reachable only as a transitive dependency, so its presence
	// proves the walk covered both roots' closures in one batch.
	for _, path := range []string{"example.com/batch/a", "example.com/batch/b", "example.com/batch/c"} {
		require.Contains(t, resolved, path)
		assert.FileExists(t, resolved[path])
	}
}

func TestResolveExportFilesBatch_MixedSuccessAndFailure(t *testing.T) {
	writeBatchFixture(t)

	resolved, failed, err := ResolveExportFilesBatch(t.Context(),
		[]string{"example.com/batch/a", "example.invalid/nonexistent"})

	// One unresolvable root must not fail the batch: the resolvable root
	// still returns its archives, and the failure is reported per path.
	require.NoError(t, err)
	assert.Contains(t, resolved, "example.com/batch/a")
	assert.FileExists(t, resolved["example.com/batch/a"])
	assert.NotContains(t, resolved, "example.invalid/nonexistent")
	require.Contains(t, failed, "example.invalid/nonexistent")
	assert.Error(t, failed["example.invalid/nonexistent"])
}

func TestResolveExportFilesBatch_NoExportFile(t *testing.T) {
	// unsafe is a real package but has no export archive.
	resolved, failed, err := ResolveExportFilesBatch(t.Context(), []string{"unsafe"})

	require.NoError(t, err)
	assert.NotContains(t, resolved, "unsafe")
	require.Contains(t, failed, "unsafe")
	assert.Contains(t, failed["unsafe"].Error(), "no export file")
}

func TestResolveExportFilesBatch_LoadError(t *testing.T) {
	_, _, err := ResolveExportFilesBatch(t.Context(), []string{"fmt"}, "-otelc-not-a-go-flag")

	require.Error(t, err)
}

func TestResolveExportFilesBatch_PatternRoots(t *testing.T) {
	writeBatchFixture(t)

	// A pattern is not an import path: the packages it expands to are roots
	// that were not requested by path, so they resolve but never count as
	// failures of the pattern.
	resolved, failed, err := ResolveExportFilesBatch(t.Context(), []string{"./..."})

	require.NoError(t, err)
	assert.Empty(t, failed)
	for _, path := range []string{"example.com/batch/a", "example.com/batch/b", "example.com/batch/c"} {
		assert.Contains(t, resolved, path)
	}
}

func TestResolveExportFilesBatch_NoPackages(t *testing.T) {
	writeBatchFixture(t)
	require.NoError(t, os.MkdirAll("empty", 0o755))

	_, _, err := ResolveExportFilesBatch(t.Context(), []string{"./empty/..."})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no packages found")
}

func TestResolveExportClosures_PerRootClosures(t *testing.T) {
	writeBatchFixture(t)

	closures, failed, err := ResolveExportClosures(t.Context(),
		[]string{"example.com/batch/a", "example.com/batch/c", "example.invalid/nonexistent"})

	require.NoError(t, err)
	require.Contains(t, failed, "example.invalid/nonexistent")
	assert.NotContains(t, closures, "example.invalid/nonexistent")
	require.Contains(t, closures, "example.com/batch/a")
	require.Contains(t, closures, "example.com/batch/c")
	// Each root carries its own closure: a's closure holds a and b, not c.
	assert.Contains(t, closures["example.com/batch/a"], "example.com/batch/a")
	assert.Contains(t, closures["example.com/batch/a"], "example.com/batch/b")
	assert.NotContains(t, closures["example.com/batch/a"], "example.com/batch/c")
	assert.Contains(t, closures["example.com/batch/c"], "example.com/batch/c")
	assert.NotContains(t, closures["example.com/batch/c"], "example.com/batch/a")

	union, _, err := ResolveExportFilesBatch(t.Context(),
		[]string{"example.com/batch/a", "example.com/batch/c"})
	require.NoError(t, err)
	merged := map[string]string{}
	for _, root := range []string{"example.com/batch/a", "example.com/batch/c"} {
		maps.Copy(merged, closures[root])
	}
	assert.Equal(t, union, merged)
}

// TestResolveExportFilesBatch_KeepsDependenciesOfFailedRoot pins the union's
// behavior for a root that fails to load: the root is reported as failed,
// but its error-free dependencies still resolve. Per-root closures leave the
// failed root out entirely.
func TestResolveExportFilesBatch_KeepsDependenciesOfFailedRoot(t *testing.T) {
	writeBatchFixture(t)
	require.NoError(t, os.MkdirAll("broken", 0o755))
	broken := "package broken\n\n" +
		"import (\n\t\"example.com/batch/b\"\n\t_ \"example.com/batch/missing\"\n)\n\n" +
		"var _ = b.B\n"
	require.NoError(t, os.WriteFile(filepath.Join("broken", "broken.go"), []byte(broken), 0o644))

	resolved, failed, err := ResolveExportFilesBatch(t.Context(), []string{"example.com/batch/broken"})
	require.NoError(t, err)
	require.Contains(t, failed, "example.com/batch/broken")
	assert.NotContains(t, resolved, "example.com/batch/broken")
	require.Contains(t, resolved, "example.com/batch/b",
		"a failed root's error-free dependency must still resolve")
	assert.FileExists(t, resolved["example.com/batch/b"])

	closures, failedRoots, err := ResolveExportClosures(t.Context(), []string{"example.com/batch/broken"})
	require.NoError(t, err)
	assert.Contains(t, failedRoots, "example.com/batch/broken")
	assert.Empty(t, closures)
}

// TestIsDeterministicLoadFailure pins which failures repeat for the rest of
// the session, using the messages go list really reports. Compiler errors
// arrive as ListErrors too, so the kind alone must not decide.
func TestIsDeterministicLoadFailure(t *testing.T) {
	listErr := func(msg string) error { return packages.Error{Msg: msg, Kind: packages.ListError} }
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"missing module package", listErr("no required module provides package example.invalid/zzz; to add it:\n\tgo get example.invalid/zzz"), true},
		{"go mod updates needed", listErr("updates to go.mod needed; to update it:\n\tgo mod tidy"), true},
		{"not in std", listErr("package fmtx is not in std (/usr/local/go/src/fmtx)"), true},
		{"build constraints", listErr("package example.com/p/ex: build constraints exclude all Go files in /tmp/p/ex"), true},
		{"no export file", errors.New(`package "unsafe" has no export file`), true},
		{"compiler error", listErr("# example.com/p/broken\nbroken/b.go:3:12: undefined: x"), false},
		{"invalid compiler flag", listErr("# example.com/p\nflag provided but not defined: -otelc-review-invalid-flag"), false},
		{"other error", errors.New("signal: killed"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsDeterministicLoadFailure(tt.err))
		})
	}
}

func TestIsLoadFailure(t *testing.T) {
	listErr := func(msg string) error { return packages.Error{Msg: msg, Kind: packages.ListError} }
	assert.True(t, IsLoadFailure(listErr("updates to go.mod needed; to update it:\n\tgo mod tidy")))
	assert.True(t, IsLoadFailure(errors.New("no packages found for [example.com/a]")))
	assert.False(t, IsLoadFailure(listErr("# example.com/p/broken\nbroken/b.go:3:12: undefined: x")))
	assert.False(t, IsLoadFailure(errors.New("signal: killed")))
}

func TestResolveExportClosuresWithEnv(t *testing.T) {
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "off")
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(
		t,
		os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/custom\n\ngo 1.26\n"), 0o600),
	)
	require.NoError(
		t,
		os.WriteFile(filepath.Join(dir, "custom.go"), []byte("//go:build customtag\n\npackage custom\n"), 0o600),
	)
	closures, failed, err := ResolveExportClosuresWithEnv(t.Context(), []string{"example.com/custom"}, nil)
	require.NoError(t, err)
	assert.Empty(t, closures)
	assert.Contains(t, failed, "example.com/custom")
	env := append(os.Environ(), "GOFLAGS=-tags=customtag")
	closures, failed, err = ResolveExportClosuresWithEnv(t.Context(), []string{"example.com/custom"}, env)
	require.NoError(t, err)
	assert.Empty(t, failed)
	assert.FileExists(t, closures["example.com/custom"]["example.com/custom"])
	assert.Empty(t, os.Getenv("GOFLAGS"), "the caller environment must not change")
}

func TestOutsideModule(t *testing.T) {
	writeGoMod := func(t *testing.T, dir string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module m\n\ngo 1.25.0\n"), 0o644))
	}

	t.Run("true outside a module", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		got, outside := OutsideModule(t.Context(), nil)
		assert.True(t, outside)
		assert.Equal(t, dir, got)
	})
	t.Run("false inside a module", func(t *testing.T) {
		dir := t.TempDir()
		writeGoMod(t, dir)
		t.Chdir(dir)
		_, outside := OutsideModule(t.Context(), nil)
		assert.False(t, outside)
	})
	t.Run("false inside a workspace with no module", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "go.work"), []byte("go 1.25.0\n"), 0o644))
		t.Chdir(dir)
		_, outside := OutsideModule(t.Context(), nil)
		assert.False(t, outside)
	})
	t.Run("follows -C into a module", func(t *testing.T) {
		mod := t.TempDir()
		writeGoMod(t, mod)
		t.Chdir(t.TempDir())
		_, outside := OutsideModule(t.Context(), []string{"-C", mod})
		assert.False(t, outside)
	})
	t.Run("follows -C out of a module", func(t *testing.T) {
		mod := t.TempDir()
		writeGoMod(t, mod)
		t.Chdir(mod)
		dir := t.TempDir()
		got, outside := OutsideModule(t.Context(), []string{"-C=" + dir})
		assert.True(t, outside)
		assert.Equal(t, dir, got)
	})
	t.Run("false when -C has no value", func(t *testing.T) {
		t.Chdir(t.TempDir())
		_, outside := OutsideModule(t.Context(), []string{"-C"})
		assert.False(t, outside, "the caller keeps its own error")
	})
	t.Run("false when go env fails", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv("PATH", "")
		_, outside := OutsideModule(t.Context(), nil)
		assert.False(t, outside, "the caller keeps its own error")
	})
}
