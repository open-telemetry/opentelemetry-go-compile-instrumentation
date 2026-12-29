// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"context"
	"errors"
	goversion "go/version"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	modzip "golang.org/x/mod/zip"

	"go.opentelemetry.io/otelc/tool/util"
)

func TestParseGoMod(t *testing.T) {
	tests := []struct {
		name        string
		content     string
		expectError bool
		validate    func(*testing.T, *modfile.File)
	}{
		{
			name: "valid go.mod",
			content: `module example.com/test

go 1.21

require (
	github.com/stretchr/testify v1.8.4
)
`,
			expectError: false,
			validate: func(t *testing.T, mf *modfile.File) {
				assert.Equal(t, "example.com/test", mf.Module.Mod.Path)
				assert.Len(t, mf.Require, 1)
				assert.Equal(t, "github.com/stretchr/testify", mf.Require[0].Mod.Path)
			},
		},
		{
			name: "minimal go.mod",
			content: `module example.com/minimal

go 1.21
`,
			expectError: false,
			validate: func(t *testing.T, mf *modfile.File) {
				assert.Equal(t, "example.com/minimal", mf.Module.Mod.Path)
				assert.Empty(t, mf.Require)
			},
		},
		{
			name: "go.mod with replace",
			content: `module example.com/test

go 1.21

require (
	github.com/example/lib v1.0.0
)

replace github.com/example/lib => ../local/lib
`,
			expectError: false,
			validate: func(t *testing.T, mf *modfile.File) {
				assert.Len(t, mf.Replace, 1)
				assert.Equal(t, "github.com/example/lib", mf.Replace[0].Old.Path)
				assert.Equal(t, "../local/lib", mf.Replace[0].New.Path)
			},
		},
		{
			name: "invalid syntax",
			content: `module example.com/test
go 1.21
require (
	github.com/stretchr/testify
)
`,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := t.TempDir()
			gomodPath := filepath.Join(tempDir, "go.mod")
			err := os.WriteFile(gomodPath, []byte(tt.content), 0o644)
			require.NoError(t, err)

			mf, err := parseGoMod(gomodPath)
			if tt.expectError {
				assert.Error(t, err)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, mf)
			if tt.validate != nil {
				tt.validate(t, mf)
			}
		})
	}
}

func TestParseGoMod_MissingFile(t *testing.T) {
	_, err := parseGoMod("/nonexistent/go.mod")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read go.mod file")
}

// TestWriteGoMod_SymlinkedGoMod checks that a go.mod that is a symbolic link
// stays one. The link is how some repositories share one go.mod between
// directories.
func TestWriteGoMod_SymlinkedGoMod(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "shared.mod")
	require.NoError(t, os.WriteFile(target, []byte("module example.com/old\n"), 0o644))
	link := filepath.Join(dir, "go.mod")
	if err := os.Symlink("shared.mod", link); err != nil {
		t.Skipf("symlinks are not available: %v", err)
	}

	mf := &modfile.File{}
	require.NoError(t, mf.AddModuleStmt("example.com/new"))
	require.NoError(t, writeGoMod(link, mf))

	info, err := os.Lstat(link)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSymlink, "go.mod must stay a symbolic link")
	content, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Contains(t, string(content), "module example.com/new")
}

func TestWriteGoMod(t *testing.T) {
	tempDir := t.TempDir()
	gomodPath := filepath.Join(tempDir, "go.mod")

	// Create a modfile
	mf := &modfile.File{}
	require.NoError(t, mf.AddModuleStmt("example.com/test"))
	require.NoError(t, mf.AddGoStmt("1.21"))
	err := mf.AddRequire("github.com/stretchr/testify", "v1.8.4")
	require.NoError(t, err)

	// Write it
	err = writeGoMod(gomodPath, mf)
	require.NoError(t, err)

	// Read it back and verify
	content, err := os.ReadFile(gomodPath)
	require.NoError(t, err)
	assert.Contains(t, string(content), "module example.com/test")
	assert.Contains(t, string(content), "go 1.21")
	assert.Contains(t, string(content), "github.com/stretchr/testify")
}

func TestRunModTidy(t *testing.T) {
	// Create a temporary directory with a valid go.mod
	tempDir := t.TempDir()
	gomodPath := filepath.Join(tempDir, "go.mod")
	gomodContent := `module example.com/test

go 1.21
`
	err := os.WriteFile(gomodPath, []byte(gomodContent), 0o644)
	require.NoError(t, err)

	// Change to temp directory
	t.Chdir(tempDir)

	err = runModTidy(t.Context(), tempDir)
	// This might fail if go is not available or if the environment is weird,
	// but we're mainly testing that the function doesn't crash
	// In a real environment, this should succeed
	if err != nil {
		t.Logf("go mod tidy failed (may be expected in test environment): %v", err)
	}
}

func TestSyncDeps_HappyPath(t *testing.T) {
	tempDir := t.TempDir()

	goModContent := `module example.com/test

go 1.21
`
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "go.mod"), []byte(goModContent), 0o644))

	err := syncDeps(t.Context(), tempDir)
	require.NoError(t, err)
}

// writeProxyModule adds mod with goMod and files to the file module proxy in
// proxyDir.
func writeProxyModule(t *testing.T, proxyDir string, mod module.Version, goMod string, files map[string]string) {
	t.Helper()
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "go.mod"), []byte(goMod), 0o644))
	for name, content := range files {
		file := filepath.Join(src, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
		require.NoError(t, os.WriteFile(file, []byte(content), 0o644))
	}
	escaped, err := module.EscapePath(mod.Path)
	require.NoError(t, err)
	dir := filepath.Join(proxyDir, filepath.FromSlash(escaped), "@v")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	list, err := os.OpenFile(filepath.Join(dir, "list"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = list.WriteString(mod.Version + "\n")
	require.NoError(t, err)
	require.NoError(t, list.Close())
	require.NoError(t, os.WriteFile(filepath.Join(dir, mod.Version+".info"),
		[]byte(`{"Version":"`+mod.Version+`","Time":"2023-01-01T00:00:00Z"}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, mod.Version+".mod"), []byte(goMod), 0o644))
	zipFile, err := os.Create(filepath.Join(dir, mod.Version+".zip"))
	require.NoError(t, err)
	defer zipFile.Close()
	require.NoError(t, modzip.CreateFromDir(zipFile, mod, src))
}

// goModFile returns a go.mod for path with the go line goVersion and a require
// for each "<path> <version>" in requires.
func goModFile(path, goVersion string, requires ...string) string {
	var content strings.Builder
	content.WriteString("module " + path + "\n\ngo " + goVersion + "\n")
	for _, req := range requires {
		content.WriteString("\nrequire " + req + "\n")
	}
	return content.String()
}

// goModRequiring returns a go.mod for path that requires each of requires at
// v1.0.0.
func goModRequiring(path string, requires ...string) string {
	versioned := make([]string, len(requires))
	for i, req := range requires {
		versioned[i] = req + " v1.0.0"
	}
	return goModFile(path, "1.21", versioned...)
}

// useFileProxy makes the go command download modules only from the file
// module proxy in proxyDir, into a new module cache.
func useFileProxy(t *testing.T, proxyDir string) {
	t.Helper()
	proxyPath := filepath.ToSlash(proxyDir)
	if !strings.HasPrefix(proxyPath, "/") {
		proxyPath = "/" + proxyPath
	}
	t.Setenv("GOPROXY", (&url.URL{Scheme: "file", Path: proxyPath}).String())
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOFLAGS", "-modcacherw")
	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOWORK", "off")
}

// writeApp writes an app with goMod and mainGo to a new directory, adds the
// instrumentation module example.com/inst v1.0.0 to it as setup does, and
// returns the directory.
func writeApp(t *testing.T, goMod, mainGo string) string {
	t.Helper()
	appDir := t.TempDir()
	for name, content := range map[string]string{
		"go.mod":          goMod,
		"main.go":         mainGo,
		toolFileCanonical: "//go:build tools\n\npackage main\n\nimport _ \"example.com/inst\"\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(appDir, name), []byte(content), 0o644))
	}
	require.NoError(t, ensureInstrumentationRequires(filepath.Join(appDir, goModFileName),
		map[string]bool{"example.com/inst": true}, map[string]string{"example.com/inst": "v1.0.0"}))
	return appDir
}

// requiredVersions returns the version go.mod in appDir requires for each
// module.
func requiredVersions(t *testing.T, appDir string) map[string]string {
	t.Helper()
	mf, err := parseGoMod(filepath.Join(appDir, "go.mod"))
	require.NoError(t, err)
	required := make(map[string]string, len(mf.Require))
	for _, req := range mf.Require {
		required[req.Mod.Path] = req.Mod.Version
	}
	return required
}

// proxyModule is a module version in a file module proxy.
type proxyModule struct {
	path, version, goMod string
	files                map[string]string
}

// splitModules returns, with go lines goVersion: example.com/mono, an old
// module that holds the package example.com/mono/rpc; example.com/mono/rpc,
// the module the package moved into, at v1.0.0 and v1.1.0; example.com/old,
// which requires the old module; and example.com/inst, which imports the
// package and requires the new module.
func splitModules(goVersion string) []proxyModule {
	return []proxyModule{
		{
			"example.com/mono", "v1.0.0", goModFile("example.com/mono", goVersion),
			map[string]string{"rpc/rpc.go": "package rpc\n"},
		},
		{
			"example.com/mono/rpc", "v1.0.0", goModFile("example.com/mono/rpc", goVersion),
			map[string]string{"rpc.go": "package rpc\n"},
		},
		{
			"example.com/mono/rpc", "v1.1.0", goModFile("example.com/mono/rpc", goVersion),
			map[string]string{"rpc.go": "package rpc\n"},
		},
		{
			"example.com/old", "v1.0.0", goModFile("example.com/old", goVersion, "example.com/mono v1.0.0"),
			map[string]string{"old.go": "package old\n"},
		},
		{
			"example.com/inst", "v1.0.0", goModFile("example.com/inst", goVersion, "example.com/mono/rpc v1.0.0"),
			map[string]string{"inst.go": "package inst\n\nimport _ \"example.com/mono/rpc\"\n"},
		},
	}
}

// An instrumentation module imports a package that has moved from an old
// module into a module of its own, like googleapis/rpc out of
// google.golang.org/genproto. go mod tidy reports an ambiguous import when
// another dependency of the app still requires the old module.
func TestSyncDeps_PackageInSplitModule(t *testing.T) {
	const (
		importOld       = "package main\n\nimport _ \"example.com/old\"\n\nfunc main() {}\n"
		importOldAndRPC = "package main\n\nimport (\n\t_ \"example.com/mono/rpc\"\n\t_ \"example.com/old\"\n)\n\nfunc main() {}\n"
		importP1AndP2   = "package inst\n\nimport (\n\t_ \"example.com/a/b/c/p2\"\n\t_ \"example.com/a/b/p1\"\n)\n"
		notRequired     = ""
	)
	for _, tt := range []struct {
		name    string
		modules []proxyModule
		// goMod and mainGo are the app's files.
		goMod, mainGo string
		// wantReqs maps modules to the version go.mod must require, or ""
		// when it must not require them.
		wantReqs map[string]string
		// wantErr says setup must fail. go.mod must then be as it was
		// before go mod tidy.
		wantErr bool
	}{
		{
			name:    "old module only in the module graph",
			modules: splitModules("1.21"),
			goMod:   goModRequiring("example.com/app", "example.com/old"),
			mainGo:  importOld,
			// The version the module graph selects, not the latest.
			wantReqs: map[string]string{"example.com/inst": "v1.0.0", "example.com/mono/rpc": "v1.0.0"},
		},
		{
			name:    "app requires the old module",
			modules: splitModules("1.21"),
			goMod:   goModRequiring("example.com/app", "example.com/old", "example.com/mono"),
			mainGo:  importOldAndRPC,
			// The packages keep resolving to the old module the app requires.
			wantReqs: map[string]string{"example.com/mono": "v1.0.0", "example.com/mono/rpc": notRequired},
		},
		{
			name:    "app requires both modules",
			modules: splitModules("1.21"),
			goMod:   goModRequiring("example.com/app", "example.com/old", "example.com/mono", "example.com/mono/rpc"),
			mainGo:  importOldAndRPC,
			// Already ambiguous without the instrumentation.
			wantErr: true,
		},
		{
			name: "app requires an older version of the new module",
			modules: []proxyModule{
				{
					"example.com/mono", "v1.0.0", goModFile("example.com/mono", "1.21"),
					map[string]string{"rpc/rpc.go": "package rpc\n", "rpc/sub/sub.go": "package sub\n"},
				},
				{
					"example.com/mono/rpc", "v1.0.0", goModFile("example.com/mono/rpc", "1.21"),
					map[string]string{"rpc.go": "package rpc\n"},
				},
				// v1.1.0 adds a package the old module also holds.
				{
					"example.com/mono/rpc", "v1.1.0", goModFile("example.com/mono/rpc", "1.21"),
					map[string]string{"rpc.go": "package rpc\n", "sub/sub.go": "package sub\n"},
				},
				{
					"example.com/old", "v1.0.0", goModRequiring("example.com/old", "example.com/mono"),
					map[string]string{"old.go": "package old\n"},
				},
				{
					"example.com/mid", "v1.0.0", goModFile("example.com/mid", "1.21", "example.com/mono/rpc v1.1.0"),
					map[string]string{"mid.go": "package mid\n\nimport _ \"example.com/mono/rpc/sub\"\n"},
				},
				{
					"example.com/inst", "v1.0.0", goModRequiring("example.com/inst", "example.com/mid"),
					map[string]string{"inst.go": "package inst\n\nimport _ \"example.com/mid\"\n"},
				},
			},
			goMod:    goModRequiring("example.com/app", "example.com/mono/rpc", "example.com/old"),
			mainGo:   importOldAndRPC,
			wantReqs: map[string]string{"example.com/mono/rpc": "v1.1.0"},
		},
		{
			name: "packages split over three nested modules",
			modules: []proxyModule{
				{
					"example.com/a", "v1.0.0", goModFile("example.com/a", "1.21"),
					map[string]string{"b/p1/p1.go": "package p1\n", "b/c/p2/p2.go": "package p2\n"},
				},
				{
					"example.com/a/b", "v1.1.0", goModFile("example.com/a/b", "1.21"),
					map[string]string{"p1/p1.go": "package p1\n"},
				},
				{
					"example.com/a/b/c", "v1.0.0", goModFile("example.com/a/b/c", "1.21"),
					map[string]string{"p2/p2.go": "package p2\n"},
				},
				{
					"example.com/old", "v1.0.0", goModRequiring("example.com/old", "example.com/a"),
					map[string]string{"old.go": "package old\n"},
				},
				{
					"example.com/inst", "v1.0.0",
					goModFile("example.com/inst", "1.21", "example.com/a/b v1.1.0", "example.com/a/b/c v1.0.0"),
					map[string]string{"inst.go": importP1AndP2},
				},
			},
			goMod:    goModRequiring("example.com/app", "example.com/old"),
			mainGo:   importOld,
			wantReqs: map[string]string{"example.com/a/b": "v1.1.0", "example.com/a/b/c": "v1.0.0"},
		},
		{
			name: "middle of three nested modules still holds a package of the innermost",
			modules: []proxyModule{
				{
					"example.com/a", "v1.0.0", goModFile("example.com/a", "1.21"),
					map[string]string{"b/p1/p1.go": "package p1\n", "b/c/p2/p2.go": "package p2\n"},
				},
				{
					"example.com/a/b", "v1.0.0", goModFile("example.com/a/b", "1.21"),
					map[string]string{"p1/p1.go": "package p1\n", "c/p2/p2.go": "package p2\n"},
				},
				{
					"example.com/a/b/c", "v1.0.0", goModFile("example.com/a/b/c", "1.21"),
					map[string]string{"p2/p2.go": "package p2\n"},
				},
				{
					"example.com/old", "v1.0.0", goModRequiring("example.com/old", "example.com/a"),
					map[string]string{"old.go": "package old\n"},
				},
				{
					"example.com/inst", "v1.0.0",
					goModRequiring("example.com/inst", "example.com/a/b", "example.com/a/b/c"),
					map[string]string{"inst.go": importP1AndP2},
				},
			},
			goMod:  goModRequiring("example.com/app", "example.com/old"),
			mainGo: importOld,
			// Requiring only the middle module would make tidy take p2 from
			// it, and requiring both leaves p2 in two of the app's modules.
			wantErr: true,
		},
		{
			name: "package of a new module imports a package of another",
			modules: []proxyModule{
				{
					"example.com/mono1", "v1.0.0", goModFile("example.com/mono1", "1.21"),
					map[string]string{"a/a.go": "package a\n"},
				},
				{
					"example.com/mono1/a", "v1.0.0", goModRequiring("example.com/mono1/a", "example.com/mono2/b"),
					map[string]string{"a.go": "package a\n\nimport _ \"example.com/mono2/b\"\n"},
				},
				{
					"example.com/mono2", "v1.0.0", goModFile("example.com/mono2", "1.21"),
					map[string]string{"b/b.go": "package b\n"},
				},
				{
					"example.com/mono2/b", "v1.0.0", goModFile("example.com/mono2/b", "1.21"),
					map[string]string{"b.go": "package b\n"},
				},
				{
					"example.com/old", "v1.0.0", goModRequiring("example.com/old", "example.com/mono1", "example.com/mono2"),
					map[string]string{"old.go": "package old\n"},
				},
				{
					"example.com/inst", "v1.0.0", goModRequiring("example.com/inst", "example.com/mono1/a"),
					map[string]string{"inst.go": "package inst\n\nimport _ \"example.com/mono1/a\"\n"},
				},
			},
			goMod:    goModRequiring("example.com/app", "example.com/old"),
			mainGo:   importOld,
			wantReqs: map[string]string{"example.com/mono1/a": "v1.0.0", "example.com/mono2/b": "v1.0.0"},
		},
		{
			// go mod tidy -compat=1.16 reports that Go 1.16 would find the
			// package in both modules. The app requires the old module, so
			// requiring the new one would make the import ambiguous.
			name:    "go 1.17 app requires the old module",
			modules: splitModules("1.17"),
			goMod:   goModFile("example.com/app", "1.17", "example.com/mono v1.0.0", "example.com/old v1.0.0"),
			mainGo:  importOldAndRPC,
			wantErr: true,
		},
		{
			// Without graph pruning, a requirement does not change where
			// go mod tidy finds the package.
			name:    "go 1.16 modules",
			modules: splitModules("1.16"),
			goMod:   goModFile("example.com/app", "1.16", "example.com/old v1.0.0"),
			mainGo:  importOld,
			wantErr: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proxyDir := t.TempDir()
			for _, mod := range tt.modules {
				version := module.Version{Path: mod.path, Version: mod.version}
				writeProxyModule(t, proxyDir, version, mod.goMod, mod.files)
			}
			useFileProxy(t, proxyDir)
			appDir := writeApp(t, tt.goMod, tt.mainGo)
			before, readErr := os.ReadFile(filepath.Join(appDir, "go.mod"))
			require.NoError(t, readErr)

			err := syncDeps(t.Context(), appDir)
			if tt.wantErr {
				// The error of go mod tidy, once, as on main.
				require.ErrorContains(t, err, "failed to run command")
				assert.Equal(t, 1, strings.Count(err.Error(), "running go mod tidy in"), err.Error())
				var joined interface{ Unwrap() []error }
				assert.NotErrorAs(t, err, &joined, "error must not be a joined error")
				after, afterErr := os.ReadFile(filepath.Join(appDir, "go.mod"))
				require.NoError(t, afterErr)
				assert.Equal(t, string(before), string(after), "go.mod must be as it was")
				return
			}
			require.NoError(t, err)
			required := requiredVersions(t, appDir)
			for path, version := range tt.wantReqs {
				assert.Equal(t, version, required[path], path)
			}
		})
	}
}

// A go mod tidy that fails without an ambiguous import returns its error, and
// go.mod is left as it was.
func TestRunModTidy_OtherFailure(t *testing.T) {
	useFileProxy(t, t.TempDir())
	const goMod = "module example.com/app\n\ngo 1.21\n"
	const mainGo = "package main\n\nimport _ \"example.com/missing\"\n\nfunc main() {}\n"

	t.Run("go.mod is not written", func(t *testing.T) {
		dir := t.TempDir()
		goModPath := filepath.Join(dir, "go.mod")
		require.NoError(t, os.WriteFile(goModPath, []byte(goMod), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainGo), 0o644))
		past := time.Now().Add(-time.Hour).Truncate(time.Second)
		require.NoError(t, os.Chtimes(goModPath, past, past))

		err := runModTidy(t.Context(), dir)
		require.ErrorContains(t, err, "failed to run command")
		info, statErr := os.Stat(goModPath)
		require.NoError(t, statErr)
		assert.Equal(t, past, info.ModTime())
	})

	t.Run("no go.mod", func(t *testing.T) {
		err := runModTidy(t.Context(), t.TempDir())
		require.ErrorContains(t, err, "failed to run command")
		assert.NotContains(t, err.Error(), "reading")
	})
}

// ambiguousBlock is an ambiguous import error that requireInnerModules acts on.
const ambiguousBlock = "go: example.com/app imports\n" +
	"\texample.com/mono/rpc: ambiguous import: found package example.com/mono/rpc in multiple modules:\n" +
	"\texample.com/mono v1.0.0 (/mod/mono/rpc)\n" +
	"\texample.com/mono/rpc v1.1.0 (/mod/rpc)\n"

// useFakeGo puts first on PATH a go command that creates a file named ran,
// removes go.mod if removeGoMod is set, prints ambiguousBlock to stderr, waits
// about 3 seconds if wait is set, and fails.
func useFakeGo(t *testing.T, removeGoMod, wait bool) {
	t.Helper()
	binDir := t.TempDir()
	name, script := "go", fakeGoShell(removeGoMod, wait)
	if util.IsWindows() {
		name, script = "go.bat", fakeGoBatch(removeGoMod, wait)
	}
	require.NoError(t, os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// fakeGoShell is the useFakeGo command as a shell script.
func fakeGoShell(removeGoMod, wait bool) string {
	script := "#!/bin/sh\n: > ran\n"
	if removeGoMod {
		script += "rm -f go.mod\n"
	}
	script += "printf '%s' '" + ambiguousBlock + "' >&2\n"
	if wait {
		script += "sleep 3\n"
	}
	return script + "exit 1\n"
}

// fakeGoBatch is the useFakeGo command as a Windows batch file.
func fakeGoBatch(removeGoMod, wait bool) string {
	var script strings.Builder
	script.WriteString("@echo off\r\ntype nul > ran\r\n")
	if removeGoMod {
		script.WriteString("del go.mod\r\n")
	}
	for line := range strings.Lines(ambiguousBlock) {
		// The redirection goes first: echo would keep a space before it.
		script.WriteString(">&2 echo " + strings.TrimSuffix(line, "\n") + "\r\n")
	}
	if wait {
		script.WriteString("ping -n 4 127.0.0.1 >nul\r\n")
	}
	script.WriteString("exit /b 1\r\n")
	return script.String()
}

func TestRunModTidy_SecondRunSucceeds(t *testing.T) {
	// The go command fails the first time, as on a network error, and succeeds
	// when runModTidy runs it again to read its errors.
	binDir := t.TempDir()
	name, script := "go", "#!/bin/sh\nif [ -e ran ]; then exit 0; fi\n: > ran\necho 'go: network error' >&2\nexit 1\n"
	if util.IsWindows() {
		name, script = "go.bat", "@echo off\r\nif exist ran exit /b 0\r\ntype nul > ran\r\n>&2 echo go: network error\r\nexit /b 1\r\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	appDir := t.TempDir()
	goMod := goModRequiring("example.com/app", "example.com/old")
	require.NoError(t, os.WriteFile(filepath.Join(appDir, "go.mod"), []byte(goMod), 0o644))

	require.NoError(t, runModTidy(t.Context(), appDir))
	after, err := os.ReadFile(filepath.Join(appDir, "go.mod"))
	require.NoError(t, err)
	assert.Equal(t, goMod, string(after))
}

func TestRunModTidy_GoModErrors(t *testing.T) {
	t.Run("go.mod removed by tidy", func(t *testing.T) {
		useFakeGo(t, true, false)
		appDir := t.TempDir()
		goMod := goModRequiring("example.com/app", "example.com/old")
		require.NoError(t, os.WriteFile(filepath.Join(appDir, "go.mod"), []byte(goMod), 0o644))

		err := runModTidy(t.Context(), appDir)
		require.ErrorContains(t, err, "failed to run command")
		require.ErrorContains(t, err, "reading ")
		assert.NoFileExists(t, filepath.Join(appDir, "go.mod"), "go.mod is not written back")
	})

	t.Run("invalid go.mod", func(t *testing.T) {
		useFakeGo(t, false, false)
		appDir := t.TempDir()
		const goMod = "require (\n"
		require.NoError(t, os.WriteFile(filepath.Join(appDir, "go.mod"), []byte(goMod), 0o644))

		err := runModTidy(t.Context(), appDir)
		require.ErrorContains(t, err, "failed to run command")
		require.ErrorContains(t, err, "requiring inner modules")
		after, readErr := os.ReadFile(filepath.Join(appDir, "go.mod"))
		require.NoError(t, readErr)
		assert.Equal(t, goMod, string(after))
	})
}

func TestRestoreGoMod(t *testing.T) {
	tidyErr := errors.New("tidy failed")

	required := []string{"example.com/mono/rpc@v1.1.0"}

	t.Run("nothing to restore", func(t *testing.T) {
		var out bytes.Buffer
		goModFile := filepath.Join(t.TempDir(), "go.mod")
		require.ErrorIs(t, restoreGoMod(&out, goModFile, nil, nil, tidyErr), tidyErr)
		assert.NoFileExists(t, goModFile)
		assert.Empty(t, out.String())
	})

	t.Run("restores the original", func(t *testing.T) {
		var out bytes.Buffer
		goModFile := filepath.Join(t.TempDir(), "go.mod")
		require.NoError(t, os.WriteFile(goModFile, []byte("edited\n"), 0o644))
		require.ErrorIs(t, restoreGoMod(&out, goModFile, []byte("original\n"), required, tidyErr), tidyErr)
		after, err := os.ReadFile(goModFile)
		require.NoError(t, err)
		assert.Equal(t, "original\n", string(after))
		assert.Equal(t,
			"go mod tidy still fails after requiring example.com/mono/rpc@v1.1.0; go.mod is restored\n",
			out.String())
	})

	t.Run("write fails", func(t *testing.T) {
		var out bytes.Buffer
		goModFile := filepath.Join(t.TempDir(), "missing", "go.mod")
		err := restoreGoMod(&out, goModFile, []byte("original\n"), required, tidyErr)
		require.ErrorContains(t, err, "restoring "+goModFile)
		require.ErrorContains(t, err, "tidy failed")
		assert.Empty(t, out.String(), "go.mod is not reported as restored")
	})
}

func TestRunModTidy_Canceled(t *testing.T) {
	useFakeGo(t, false, true)

	appDir := t.TempDir()
	// On Windows the fake go command's wait outlives the canceled command and
	// keeps appDir open, and t.TempDir cannot remove it until the wait ends.
	t.Cleanup(func() {
		deadline := time.Now().Add(15 * time.Second)
		for os.RemoveAll(appDir) != nil && time.Now().Before(deadline) {
			time.Sleep(200 * time.Millisecond)
		}
	})
	goMod := goModRequiring("example.com/app", "example.com/old")
	require.NoError(t, os.WriteFile(filepath.Join(appDir, "go.mod"), []byte(goMod), 0o644))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	require.Error(t, runModTidy(ctx, appDir))
	assert.FileExists(t, filepath.Join(appDir, "ran"), "the fake go command ran")
	after, err := os.ReadFile(filepath.Join(appDir, "go.mod"))
	require.NoError(t, err)
	assert.Equal(t, goMod, string(after))
}

func TestInnerAmbiguousModules(t *testing.T) {
	const rpcError = "go: example.com/gpapp imports\n" +
		"\tgo.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc imports\n" +
		"\tgoogle.golang.org/genproto/googleapis/rpc/status: ambiguous import: " +
		"found package google.golang.org/genproto/googleapis/rpc/status in multiple modules:\n" +
		"\tgoogle.golang.org/genproto v0.0.0-20220519153652-3a47de7e79bd " +
		"(D:\\go\\pkg\\mod\\google.golang.org\\genproto@v0.0.0-20220519153652-3a47de7e79bd\\googleapis\\rpc\\status)\n" +
		"\tgoogle.golang.org/genproto/googleapis/rpc v0.0.0-20260928230214-8a89bd6388cc " +
		"(/go/pkg/mod/google.golang.org/genproto/googleapis/rpc@v0.0.0-20260928230214-8a89bd6388cc/status)\n"
	const apiError = "go: example.com/gpapp imports\n" +
		"\tgoogle.golang.org/genproto/googleapis/api/httpbody: ambiguous import: " +
		"found package google.golang.org/genproto/googleapis/api/httpbody in multiple modules:\n" +
		"\tgoogle.golang.org/genproto/googleapis/api v0.0.0-20260928230214-8a89bd6388cc (/mod/api/httpbody)\n" +
		"\tgoogle.golang.org/genproto v0.0.0-20220519153652-3a47de7e79bd (/mod/genproto/googleapis/api/httpbody)\n"
	const genprotoVersion = "v0.0.0-20260928230214-8a89bd6388cc"
	const replacedError = "go: example.com/app imports\n" +
		"\texample.com/mono/rpc: ambiguous import: found package example.com/mono/rpc in multiple modules:\n" +
		"\texample.com/mono v1.0.0 (/mod/mono/rpc)\n" +
		"\texample.com/mono/rpc (/local/rpc)\n"

	const directoriesError = "go: example.com/app imports\n" +
		"\texample.com/pkg: ambiguous import: found package example.com/pkg in multiple directories:\n" +
		"\t/src/app v1.0.0 (main)/pkg\n" +
		"\t/src/app-vendor v2.0.0 (vendor)/pkg\n"

	for _, tt := range []struct {
		name, output string
		want         map[string]innerModule
	}{
		{
			name:   "package in multiple directories",
			output: directoriesError,
			want:   map[string]innerModule{},
		},
		{
			name:   "inner module of each package",
			output: rpcError + apiError + "go: other error\n",
			want: map[string]innerModule{
				"google.golang.org/genproto/googleapis/rpc": {genprotoVersion, []string{"google.golang.org/genproto"}},
				"google.golang.org/genproto/googleapis/api": {genprotoVersion, []string{"google.golang.org/genproto"}},
			},
		},
		{
			name:   "CRLF line endings",
			output: strings.ReplaceAll(rpcError, "\n", "\r\n"),
			want: map[string]innerModule{
				"google.golang.org/genproto/googleapis/rpc": {genprotoVersion, []string{"google.golang.org/genproto"}},
			},
		},
		{
			name:   "module without a version",
			output: replacedError,
			want:   map[string]innerModule{},
		},
		{
			name:   "only one module listed",
			output: strings.Join(strings.SplitAfter(rpcError, "\n")[:4], ""),
			want:   map[string]innerModule{},
		},
		{
			name: "go 1.16 compatibility check",
			output: "go: example.com/app imports\n" +
				"\texample.com/mono/rpc loaded from example.com/mono@v1.0.0,\n" +
				"\tbut go 1.16 would fail to locate it:\n" +
				"\tambiguous import: found package example.com/mono/rpc in multiple modules:\n" +
				"\texample.com/mono v1.0.0 (/mod/mono/rpc)\n" +
				"\texample.com/mono/rpc v1.0.0 (/mod/rpc)\n",
			want: map[string]innerModule{},
		},
		{
			name:   "no ambiguous import",
			output: "go: example.com/app imports\n\texample.com/missing: cannot find module providing package\n",
			want:   map[string]innerModule{},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, innerAmbiguousModules(tt.output))
		})
	}
}

func TestRequireInnerModules(t *testing.T) {
	const output = "\texample.com/mono/rpc: ambiguous import: found package example.com/mono/rpc in multiple modules:\n" +
		"\texample.com/mono v1.0.0 (/mod/mono/rpc)\n" +
		"\texample.com/mono/rpc v1.1.0 (/mod/rpc)\n"
	for _, tt := range []struct {
		name, goMod, output string
		// added are the modules earlier calls required.
		added     []string
		wantAdded []string
		wantErr   bool
	}{
		{
			name:      "adds the inner module",
			goMod:     goModRequiring("example.com/app", "example.com/old"),
			output:    output,
			wantAdded: []string{"example.com/mono/rpc@v1.1.0"},
		},
		{
			name:      "inner module required at an older version",
			goMod:     goModRequiring("example.com/app", "example.com/mono/rpc"),
			output:    output,
			wantAdded: []string{"example.com/mono/rpc@v1.1.0"},
		},
		{
			name:   "inner module already required",
			goMod:  goModFile("example.com/app", "1.21", "example.com/mono/rpc v1.1.0"),
			output: output,
		},
		{
			name:   "outer module required",
			goMod:  goModRequiring("example.com/app", "example.com/mono"),
			output: output,
		},
		{
			name:      "outer module required by an earlier call",
			goMod:     goModRequiring("example.com/app", "example.com/mono"),
			output:    output,
			added:     []string{"example.com/mono"},
			wantAdded: []string{"example.com/mono/rpc@v1.1.0"},
		},
		{
			name:   "no ambiguous import",
			goMod:  goModRequiring("example.com/app"),
			output: "go: something else failed\n",
		},
		{
			name:    "invalid go.mod",
			goMod:   "require (\n",
			output:  output,
			wantErr: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			goModPath := filepath.Join(t.TempDir(), "go.mod")
			require.NoError(t, os.WriteFile(goModPath, []byte(tt.goMod), 0o644))
			addedModules := make(map[string]bool)
			for _, path := range tt.added {
				addedModules[path] = true
			}
			added, err := requireInnerModules(goModPath, tt.output, addedModules)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantAdded, added)
			for _, want := range tt.wantAdded {
				path, _, _ := strings.Cut(want, "@")
				// A raised requirement stays the app's own.
				wasRequired := strings.Contains(tt.goMod, "require "+path+" ")
				assert.Equal(t, !wasRequired, addedModules[path], "%s recorded as required by otelc", path)
			}
			mf, err := parseGoMod(goModPath)
			require.NoError(t, err)
			for _, want := range tt.wantAdded {
				path, version, _ := strings.Cut(want, "@")
				// A new requirement is indirect; a raised one keeps its comment.
				wasRequired := strings.Contains(tt.goMod, "require "+path+" ")
				assert.True(t, slices.ContainsFunc(mf.Require, func(req *modfile.Require) bool {
					return req.Mod.Path == path && req.Mod.Version == version && req.Indirect != wasRequired
				}), "go.mod requires %s", want)
			}
		})
	}
}

func warnCapture(ctx context.Context) (context.Context, *bytes.Buffer) {
	var buf bytes.Buffer
	handler := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})
	return util.ContextWithLogger(ctx, slog.New(handler)), &buf
}

func TestSnapshotVersion(t *testing.T) {
	content := `module example.com/app

go 1.22.0

require (
	go.opentelemetry.io/otel v1.38.0
	github.com/example/lib v0.9.0
)

require (
	github.com/indirect/dep v0.5.0 // indirect
)
`
	mf, err := modfile.Parse("go.mod", []byte(content), nil)
	require.NoError(t, err)

	snap := snapshotVersion(mf)

	assert.Equal(t, "1.22.0", snap.goVersion)
	assert.Equal(t, "v1.38.0", snap.deps["go.opentelemetry.io/otel"])
	assert.Equal(t, "v0.9.0", snap.deps["github.com/example/lib"])

	// indirect deps must not leak into the snapshot
	_, tracked := snap.deps["github.com/indirect/dep"]
	assert.False(t, tracked)
}

func TestSnapshotVersion_MinimalGoMod(t *testing.T) {
	content := `module example.com/tiny

go 1.21
`
	mf, err := modfile.Parse("go.mod", []byte(content), nil)
	require.NoError(t, err)

	snap := snapshotVersion(mf)
	assert.Equal(t, "1.21", snap.goVersion)
	assert.Empty(t, snap.deps)
}

func TestWarnVersion_GoVersionRaised(t *testing.T) {
	tests := []struct {
		name      string
		goVersion string
	}{
		{
			name:      "patch version",
			goVersion: "1.22.0",
		},
		{
			name:      "language version",
			goVersion: "1.21",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tempDir := t.TempDir()
			gomodPath := filepath.Join(tempDir, "go.mod")
			afterContent := `module example.com/app

go 1.25.0

require (
	go.opentelemetry.io/otel v1.38.0
)
`
			require.NoError(t, os.WriteFile(gomodPath, []byte(afterContent), 0o644))

			ctx, buf := warnCapture(t.Context())
			before := versionSnapshot{
				goVersion: test.goVersion,
				deps: map[string]string{
					"go.opentelemetry.io/otel": "v1.38.0",
				},
			}

			readStdout := captureStdout(t)
			readStderr := captureStderr(t)
			require.NoError(t, warnVersion(ctx, gomodPath, before))

			// Stdout belongs to the build, for example go test -json events.
			assert.Empty(t, readStdout())
			assert.Equal(t, "Bumped go version ("+test.goVersion+" -> 1.25.0)\n", readStderr())

			logged := buf.String()
			assert.Contains(t, logged, "bumped go version")
			assert.Contains(t, logged, "old="+test.goVersion)
			assert.Contains(t, logged, "new=1.25.0")
		})
	}
}

func TestWarnVersion_DepVersionRaised(t *testing.T) {
	tempDir := t.TempDir()
	gomodPath := filepath.Join(tempDir, "go.mod")
	afterContent := `module example.com/app

go 1.22.0

require (
	go.opentelemetry.io/otel v1.43.0
)
`
	require.NoError(t, os.WriteFile(gomodPath, []byte(afterContent), 0o644))

	ctx, buf := warnCapture(t.Context())
	before := versionSnapshot{
		goVersion: "1.22.0",
		deps: map[string]string{
			"go.opentelemetry.io/otel": "v1.38.0",
		},
	}

	readStdout := captureStdout(t)
	readStderr := captureStderr(t)
	require.NoError(t, warnVersion(ctx, gomodPath, before))

	assert.Empty(t, readStdout())
	assert.Equal(t, "Bumped dependency go.opentelemetry.io/otel (v1.38.0 -> v1.43.0)\n", readStderr())

	logged := buf.String()
	assert.Contains(t, logged, "bumped dependency")
	assert.Contains(t, logged, "module=go.opentelemetry.io/otel")
	assert.Contains(t, logged, "old=v1.38.0")
	assert.Contains(t, logged, "new=v1.43.0")
}

func TestWarnVersion_NoChange(t *testing.T) {
	tempDir := t.TempDir()
	gomodPath := filepath.Join(tempDir, "go.mod")
	content := `module example.com/app

go 1.22.0

require (
	go.opentelemetry.io/otel v1.38.0
)
`
	require.NoError(t, os.WriteFile(gomodPath, []byte(content), 0o644))

	ctx, buf := warnCapture(t.Context())
	before := versionSnapshot{
		goVersion: "1.22.0",
		deps: map[string]string{
			"go.opentelemetry.io/otel": "v1.38.0",
		},
	}

	require.NoError(t, warnVersion(ctx, gomodPath, before))

	assert.Empty(t, buf.String())
}

func TestWarnVersion_MissingFile(t *testing.T) {
	before := versionSnapshot{goVersion: "1.22.0", deps: map[string]string{}}
	err := warnVersion(t.Context(), "/nonexistent/go.mod", before)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unable to check for version bumps")
}

func TestWarnVersion_EmptyGoVersion(t *testing.T) {
	tempDir := t.TempDir()
	gomodPath := filepath.Join(tempDir, "go.mod")
	afterContent := `module example.com/app

go 1.25.0
`
	require.NoError(t, os.WriteFile(gomodPath, []byte(afterContent), 0o644))

	ctx, buf := warnCapture(t.Context())
	before := versionSnapshot{
		goVersion: "",
		deps:      map[string]string{},
	}

	require.NoError(t, warnVersion(ctx, gomodPath, before))

	assert.Empty(t, buf.String())
}

func TestSyncDeps_ModTidyFails(t *testing.T) {
	// A go.mod with an invalid go toolchain/version causes runModTidy to fail in syncDeps.
	goMod := `module example.com/test

go 999.0.0
`
	tempDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "go.mod"), []byte(goMod), 0o644))
	err := syncDeps(t.Context(), tempDir)
	require.Error(t, err)
}

func TestContextWithModfile(t *testing.T) {
	t.Chdir(t.TempDir())
	dir, err := os.Getwd()
	require.NoError(t, err)
	alt := filepath.Join(dir, "alt.mod")

	tests := []struct {
		name       string
		subcommand string
		goflags    string
		args       []string
		want       string
	}{
		{name: "unset"},
		{name: "flag", args: []string{"-modfile=alt.mod"}, want: alt},
		{name: "separate value", args: []string{"--modfile", "alt.mod"}, want: alt},
		{name: "absolute path", args: []string{"-modfile=" + alt}, want: alt},
		{name: "empty flag resets flag", args: []string{"-modfile=alt.mod", "-modfile="}},
		{name: "GOFLAGS", goflags: "alt.mod", want: alt},
		{
			name:    "GOFLAGS with -C",
			goflags: "alt.mod",
			args:    []string{"-C", "sub", "."},
			want:    filepath.Join(dir, "sub", "alt.mod"),
		},
		{
			name: "joined -C= with relative -modfile",
			args: []string{"-C=sub", "-modfile=alt.mod", "."},
			want: filepath.Join(dir, "sub", "alt.mod"),
		},
		{
			name: "double-dash --C with relative -modfile",
			args: []string{"--C", "sub", "-modfile", "alt.mod", "."},
			want: filepath.Join(dir, "sub", "alt.mod"),
		},
		{
			name: "double-dash --C= with relative -modfile",
			args: []string{"--C=sub", "-modfile=alt.mod", "."},
			want: filepath.Join(dir, "sub", "alt.mod"),
		},
		{
			name:       "test flag value resembling -C is ignored",
			subcommand: subcmdTest,
			args:       []string{"-modfile=alt.mod", "-run", "-C", "."},
			want:       alt,
		},
		{
			name:       "test binary args after delimiter resembling -C are ignored",
			subcommand: subcmdTest,
			args:       []string{"-C", "sub", "-modfile=alt.mod", ".", "--", "-C", "other"},
			want:       filepath.Join(dir, "sub", "alt.mod"),
		},
		{
			name:       "run program args resembling -C are ignored",
			subcommand: subcmdRun,
			args:       []string{"-modfile=alt.mod", ".", "-C", "other"},
			want:       alt,
		},
		{name: "flag overrides GOFLAGS", goflags: "other.mod", args: []string{"-modfile=alt.mod"}, want: alt},
		{name: "empty flag resets GOFLAGS", goflags: "alt.mod", args: []string{"-modfile="}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subcommand := tt.subcommand
			if subcommand == "" {
				subcommand = subcmdBuild
			}
			ctx := ContextWithGoflagsModfile(t.Context(), tt.goflags)
			ctx, ctxErr := contextWithModfile(ctx, subcommand, WithGoflagsModfile(ctx, tt.args))
			require.NoError(t, ctxErr)
			assert.Equal(t, "-modfile="+tt.want, modfileFlag(ctx, true))
			assert.Equal(t, "-modfile=", modfileFlag(ctx, false))

			want := tt.want
			if want == "" {
				want = filepath.Join(dir, goModFileName)
			}
			assert.Equal(t, want, modFilePath(ctx, dir))
		})
	}
}

func TestPreserveGodebugDefaults(t *testing.T) {
	tests := []struct {
		name            string
		beforeGoVersion string
		afterGoMod      string
		wantDefault     string
		wantSpecific    map[string]string
		wantUnchanged   bool
	}{
		{
			name:            "adds default when bumped from 1.21 to 1.26.0",
			beforeGoVersion: "1.21",
			afterGoMod:      "module example.com/app\n\ngo 1.26.0\n",
			wantDefault:     "go1.21",
		},
		{
			name:            "preserves patch version when bumped from 1.21.5 to 1.26.0",
			beforeGoVersion: "1.21.5",
			afterGoMod:      "module example.com/app\n\ngo 1.26.0\n",
			wantDefault:     "go1.21.5",
		},
		{
			name:            "keeps existing specific godebug entries while adding default",
			beforeGoVersion: "1.21",
			afterGoMod:      "module example.com/app\n\ngo 1.26.0\n\ngodebug httpmuxgo121=0\n",
			wantDefault:     "go1.21",
			wantSpecific:    map[string]string{"httpmuxgo121": "0"},
		},
		{
			name:            "does not overwrite existing godebug default",
			beforeGoVersion: "1.21",
			afterGoMod:      "module example.com/app\n\ngo 1.26.0\n\ngodebug default=go1.20\n",
			wantDefault:     "go1.20",
			wantUnchanged:   true,
		},
		{
			name:            "skips when bumped below go 1.23",
			beforeGoVersion: "1.21",
			afterGoMod:      "module example.com/app\n\ngo 1.22.0\n",
			wantUnchanged:   true,
		},
		{
			name:            "skips when go version was not raised",
			beforeGoVersion: "1.26.0",
			afterGoMod:      "module example.com/app\n\ngo 1.26.0\n",
			wantUnchanged:   true,
		},
		{
			name:            "skips when beforeGoVersion is empty",
			beforeGoVersion: "",
			afterGoMod:      "module example.com/app\n\ngo 1.26.0\n",
			wantUnchanged:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gomodPath := filepath.Join(t.TempDir(), "go.mod")
			require.NoError(t, os.WriteFile(gomodPath, []byte(tt.afterGoMod), 0o600))
			readStderr := captureStderr(t)

			require.NoError(t, preserveGodebugDefaults(t.Context(), gomodPath, tt.beforeGoVersion))

			raw, err := os.ReadFile(gomodPath)
			require.NoError(t, err)
			if tt.wantUnchanged {
				assert.Equal(t, tt.afterGoMod, string(raw))
				assert.Empty(t, readStderr())
				return
			}
			wantNotice := "Preserved GODEBUG defaults (godebug default=" + tt.wantDefault + ")\n"
			assert.Equal(t, wantNotice, readStderr())
			// Second run must be idempotent and emit no extra notice.
			require.NoError(t, preserveGodebugDefaults(t.Context(), gomodPath, tt.beforeGoVersion))
			rawAgain, err := os.ReadFile(gomodPath)
			require.NoError(t, err)
			assert.Equal(t, string(raw), string(rawAgain))
			assert.Equal(t, wantNotice, readStderr())

			mf, err := parseGoMod(gomodPath)
			require.NoError(t, err)
			godebugs := make(map[string]string, len(mf.Godebug))
			for _, gd := range mf.Godebug {
				godebugs[gd.Key] = gd.Value
			}
			assert.Equal(t, tt.wantDefault, godebugs["default"])
			for k, v := range tt.wantSpecific {
				assert.Equal(t, v, godebugs[k])
			}
		})
	}
}

func TestSyncDeps_PreservesGodebugDefaults(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv("GOTOOLCHAIN", "local")

	depDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(depDir, "go.mod"),
		[]byte("module example.com/dep\n\ngo 1.26.0\n"),
		0o600,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(depDir, "dep.go"),
		[]byte("package dep\n"),
		0o600,
	))

	tests := []struct {
		name          string
		goDirective   string
		wantGoVersion string
		wantDefault   string
		wantBumped    string
	}{
		{
			name:          "bumps go 1.21 to 1.26.0 and preserves go1.21 defaults",
			goDirective:   "\ngo 1.21\n",
			wantGoVersion: "1.26.0",
			wantDefault:   "go1.21",
			wantBumped:    "Bumped go version (1.21 -> 1.26.0)",
		},
		{
			// When go.mod omits the go directive, go mod tidy stamps the local toolchain version.
			name:        "missing go directive defaults to go1.16",
			goDirective: "",
			wantDefault: "go1.16",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			appDir := t.TempDir()
			goMod := "module example.com/app\n" + tt.goDirective +
				"\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => " + depDir + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(appDir, "go.mod"), []byte(goMod), 0o600))
			require.NoError(t, os.WriteFile(
				filepath.Join(appDir, "main.go"),
				[]byte("package main\n\nimport _ \"example.com/dep\"\n\nfunc main() {}\n"),
				0o600,
			))

			readStderr := captureStderr(t)
			require.NoError(t, syncDeps(t.Context(), appDir))

			stderr := readStderr()
			assert.Contains(t, stderr, "Preserved GODEBUG defaults (godebug default="+tt.wantDefault+")")
			if tt.wantBumped != "" {
				assert.Contains(t, stderr, tt.wantBumped)
			}

			mf, err := parseGoMod(filepath.Join(appDir, "go.mod"))
			require.NoError(t, err)
			require.NotNil(t, mf.Go)
			if tt.wantGoVersion != "" {
				assert.Equal(t, tt.wantGoVersion, mf.Go.Version)
			} else {
				assert.GreaterOrEqual(t, goversion.Compare("go"+mf.Go.Version, "go1.26.0"), 0)
			}
			godebugs := make(map[string]string, len(mf.Godebug))
			for _, gd := range mf.Godebug {
				godebugs[gd.Key] = gd.Value
			}
			assert.Equal(t, tt.wantDefault, godebugs["default"])
		})
	}
}

func TestPreserveGodebugDefaults_MatchesPlainGoBuild(t *testing.T) {
	dir := t.TempDir()
	mainGo := `package main

import (
	"fmt"
	"runtime/debug"
)

func main() {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		panic("no build info")
	}
	for _, s := range bi.Settings {
		if s.Key == "DefaultGODEBUG" {
			fmt.Print(s.Value)
		}
	}
}
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainGo), 0o600))
	gomodPath := filepath.Join(dir, "go.mod")

	run := func(name string, flags ...string) string {
		bin := filepath.Join(dir, name)
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
		args := append([]string{"go", "build"}, flags...)
		args = append(args, "-o", bin, ".")
		require.NoError(t, util.RunCmdInDir(t.Context(), dir, args...))
		cmd := exec.CommandContext(t.Context(), bin)
		cmd.Dir = dir
		out, err := cmd.Output()
		require.NoError(t, err)
		return string(out)
	}

	require.NoError(t, os.WriteFile(gomodPath, []byte("module example.com/godebugcheck\n\ngo 1.21\n"), 0o600))
	plain := run("plain")
	assert.Contains(t, plain, "httpmuxgo121=1")

	// Simulate go mod tidy bumping go 1.21 -> 1.26.0, then preserve GODEBUG defaults.
	require.NoError(t, os.WriteFile(gomodPath, []byte("module example.com/godebugcheck\n\ngo 1.26.0\n"), 0o600))
	require.NoError(t, preserveGodebugDefaults(t.Context(), gomodPath, "1.21"))
	bumped := run("bumped", "-mod=readonly")
	assert.Equal(t, plain, bumped)
}
