// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"go.opentelemetry.io/otelc/tool/util"
)

func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	plan := os.Getenv("GO_HELPER_BUILD_PLAN")
	if plan != "" {
		fmt.Fprintln(os.Stderr, plan)
	}
	if stdout := os.Getenv("GO_HELPER_STDOUT"); stdout != "" {
		fmt.Fprintln(os.Stdout, stdout)
	}
	if os.Getenv("GO_HELPER_BUILD_FAILS") == "1" {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestParseCdDir(t *testing.T) {
	tests := []struct {
		name        string
		line        string
		expectedDir string
		expectedOk  bool
	}{
		{
			name:        "valid cd command",
			line:        "cd /home/user/project",
			expectedDir: "/home/user/project",
			expectedOk:  true,
		},
		{
			name:        "cd command with spaces",
			line:        "cd /tmp/test project with spaces",
			expectedDir: "/tmp/test project with spaces",
			expectedOk:  true,
		},
		{
			name:        "cd command with hash in path",
			line:        "cd /home/user/project # build comment",
			expectedDir: "/home/user/project # build comment",
			expectedOk:  true,
		},
		{
			name:        "uppercase CD command",
			line:        "CD /home/user/project",
			expectedDir: "/home/user/project",
			expectedOk:  true,
		},
		{
			name:        "cd with Windows path containing spaces",
			line:        "cd C:\\Users\\test user\\project",
			expectedDir: "C:\\Users\\test user\\project",
			expectedOk:  true,
		},
		{
			name:        "cd with trailing whitespace",
			line:        "cd /home/user/project  \r",
			expectedDir: "/home/user/project",
			expectedOk:  true,
		},
		{
			name:       "cd without directory",
			line:       "cd",
			expectedOk: false,
		},
		{
			name:       "cd with empty directory",
			line:       "cd   ",
			expectedOk: false,
		},
		{
			name:       "command beginning with cd",
			line:       "cdrom /home/user/project",
			expectedOk: false,
		},
		{
			name:        "not a cd command",
			line:        "compile -o output.a main.go",
			expectedDir: "",
			expectedOk:  false,
		},
		{
			name:        "empty line",
			line:        "",
			expectedDir: "",
			expectedOk:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, ok := parseCdDir(tt.line)
			assert.Equal(t, tt.expectedOk, ok)
			assert.Equal(t, tt.expectedDir, dir)
		})
	}
}

func TestResolveCgoFile(t *testing.T) {
	tests := []struct {
		name       string
		cgoFile    string
		createFile string
		wantErr    bool
	}{
		{
			name:       "valid cgo file with source dir",
			cgoFile:    "$WORK/b001/main.cgo1.go",
			createFile: "main.go",
			wantErr:    false,
		},
		{
			name:       "valid cgo file in subdirectory",
			cgoFile:    "/tmp/work/subpkg/handler.cgo1.go",
			createFile: "handler.go",
			wantErr:    false,
		},
		{
			name:    "not a cgo file",
			cgoFile: "main.go",
			wantErr: true,
		},
		{
			name:    "cgo file but original does not exist in source dir",
			cgoFile: "missing.cgo1.go",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			if tt.createFile != "" {
				err := os.WriteFile(filepath.Join(tmpDir, tt.createFile), []byte("package main"), 0o644)
				require.NoError(t, err)
			}

			goFile, err := resolveCgoFile(tt.cgoFile, tmpDir)

			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			require.NoError(t, err)
			expectedPath, err1 := filepath.EvalSymlinks(filepath.Join(tmpDir, tt.createFile))
			require.NoError(t, err1)
			gotPath, err2 := filepath.EvalSymlinks(goFile)
			require.NoError(t, err2)
			assert.Equal(t, expectedPath, gotPath)
		})
	}
}

func TestResolveCgoFile_EmptyParams(t *testing.T) {
	tmpDir := t.TempDir()

	t.Run("empty sourceDir returns error", func(t *testing.T) {
		_, err := resolveCgoFile("server.cgo1.go", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot be empty")
	})

	t.Run("empty cgoFile returns error", func(t *testing.T) {
		_, err := resolveCgoFile("", tmpDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot be empty")
	})
}

func TestFindCommands(t *testing.T) {
	tests := []struct {
		name             string
		buildPlanContent string
		expectedCommands []string
	}{
		{
			name:             "empty build plan",
			buildPlanContent: "",
			expectedCommands: nil,
		},
		{
			name:             "single compile command",
			buildPlanContent: `/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/out.a -p main -buildid abc main.go`,
			expectedCommands: []string{
				"/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/out.a -p main -buildid abc main.go",
			},
		},
		{
			name: "multiple compile commands",
			buildPlanContent: `
/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/pkg1.a -p pkg1 -buildid abc1 pkg1.go
/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/pkg2.a -p pkg2 -buildid abc2 pkg2.go
/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/main.a -p main -buildid abc3 main.go
`,
			expectedCommands: []string{
				"/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/pkg1.a -p pkg1 -buildid abc1 pkg1.go",
				"/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/pkg2.a -p pkg2 -buildid abc2 pkg2.go",
				"/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/main.a -p main -buildid abc3 main.go",
			},
		},
		{
			name: "cd and cgo commands included",
			buildPlanContent: `
cd /home/user/project/pkg/cgopkg
/usr/local/go/pkg/tool/darwin_arm64/cgo -objdir /tmp/go-build123/b001 -importpath github.com/example/cgopkg
/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/go-build123/b001/out.a -p github.com/example/cgopkg -buildid xyz file.cgo1.go
`,
			expectedCommands: []string{
				"cd /home/user/project/pkg/cgopkg",
				"/usr/local/go/pkg/tool/darwin_arm64/cgo -objdir /tmp/go-build123/b001 -importpath github.com/example/cgopkg",
				"/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/go-build123/b001/out.a -p github.com/example/cgopkg -buildid xyz file.cgo1.go",
			},
		},
		{
			name: "cd path with spaces included",
			buildPlanContent: `
cd /tmp/test project with spaces
/usr/local/go/pkg/tool/darwin_arm64/cgo -objdir /tmp/go-build123/b001 -importpath github.com/example/cgopkg
/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/go-build123/b001/out.a -p github.com/example/cgopkg -buildid xyz file.cgo1.go
`,
			expectedCommands: []string{
				"cd /tmp/test project with spaces",
				"/usr/local/go/pkg/tool/darwin_arm64/cgo -objdir /tmp/go-build123/b001 -importpath github.com/example/cgopkg",
				"/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/go-build123/b001/out.a -p github.com/example/cgopkg -buildid xyz file.cgo1.go",
			},
		},
		{
			name: "malformed cd commands ignored",
			buildPlanContent: `
cd
` + "cd   \n" + `
cdrom
cdrom /project/src
`,
			expectedCommands: nil,
		},
		{
			name: "multiple cgo packages",
			buildPlanContent: `
cd /project/pkg/cgo1
/usr/local/go/pkg/tool/darwin_arm64/cgo -objdir /tmp/build/b001 -importpath pkg/cgo1
cd /project/pkg/cgo2
/usr/local/go/pkg/tool/darwin_arm64/cgo -objdir /tmp/build/b002 -importpath pkg/cgo2
/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/build/b001/out.a -p pkg/cgo1 -buildid a file.go
/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/build/b002/out.a -p pkg/cgo2 -buildid b file.go
`,
			expectedCommands: []string{
				"cd /project/pkg/cgo1",
				"/usr/local/go/pkg/tool/darwin_arm64/cgo -objdir /tmp/build/b001 -importpath pkg/cgo1",
				"cd /project/pkg/cgo2",
				"/usr/local/go/pkg/tool/darwin_arm64/cgo -objdir /tmp/build/b002 -importpath pkg/cgo2",
				"/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/build/b001/out.a -p pkg/cgo1 -buildid a file.go",
				"/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/build/b002/out.a -p pkg/cgo2 -buildid b file.go",
			},
		},
		{
			name: "keeps pgo compile commands",
			buildPlanContent: `
/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/out.a -p main -buildid abc -pgoprofile=/tmp/pgo.preprofile main.go
/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/out2.a -p main -buildid def main.go
`,
			expectedCommands: []string{
				"/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/out.a -p main -buildid abc -pgoprofile=/tmp/pgo.preprofile main.go",
				"/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/out2.a -p main -buildid def main.go",
			},
		},
		{
			name: "cgo dynimport should be ignored",
			buildPlanContent: `
cd /project/pkg/cgo
/usr/local/go/pkg/tool/darwin_arm64/cgo -dynimport /tmp/build/_cgo_.o -objdir /tmp/build/b001 -importpath pkg/cgo
/usr/local/go/pkg/tool/darwin_arm64/cgo -objdir /tmp/build/b001 -importpath pkg/cgo
`,
			expectedCommands: []string{
				"cd /project/pkg/cgo",
				"/usr/local/go/pkg/tool/darwin_arm64/cgo -objdir /tmp/build/b001 -importpath pkg/cgo",
			},
		},
		{
			name: "filters non-relevant lines",
			buildPlanContent: `
# comment line
mkdir -p /tmp/build
cd /project/src
echo "Building..."
/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/out.a -p main -buildid xyz main.go
/usr/local/go/pkg/tool/darwin_arm64/link -o /tmp/output -importcfg /tmp/importcfg
`,
			expectedCommands: []string{
				"cd /project/src",
				"/usr/local/go/pkg/tool/darwin_arm64/compile.exe -o /tmp/out.a -p main -buildid xyz main.go",
			},
		},
		{
			name: "windows style paths",
			buildPlanContent: `
cd C:/Users/test/project/pkg
C:/Go/pkg/tool/windows_amd64/cgo.exe -objdir C:/tmp/build/b001 -importpath pkg/cgo
C:/Go/pkg/tool/windows_amd64/compile.exe -o C:/tmp/out.a -p main -buildid abc main.go
`,
			expectedCommands: []string{
				"cd C:/Users/test/project/pkg",
				"C:/Go/pkg/tool/windows_amd64/cgo.exe -objdir C:/tmp/build/b001 -importpath pkg/cgo",
				"C:/Go/pkg/tool/windows_amd64/compile.exe -o C:/tmp/out.a -p main -buildid abc main.go",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpFile, err := os.CreateTemp(t.TempDir(), "build-plan-*.log")
			require.NoError(t, err)
			defer tmpFile.Close()

			_, err = tmpFile.WriteString(tt.buildPlanContent)
			require.NoError(t, err)

			commands, err := findCommands(tmpFile)
			require.NoError(t, err)
			assert.Equal(t, tt.expectedCommands, commands)
		})
	}
}

func TestFindDepsResolvesCgoSourceFromSpacedDirectory(t *testing.T) {
	oldExec := execCommandContext
	t.Cleanup(func() {
		execCommandContext = oldExec
	})

	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	sourceDir := filepath.Join(workDir, "source with spaces")
	require.NoError(t, os.MkdirAll(sourceDir, 0o755))
	sourceFile := filepath.Join(sourceDir, "sample.go")
	require.NoError(t, os.WriteFile(sourceFile, []byte("package sample\n"), 0o644))

	objDir := filepath.Join(workDir, "go-build", "b001")
	generatedFile := filepath.Join(objDir, "sample.cgo1.go")
	buildPlan := fmt.Sprintf(`
cd %s
.../cgo -objdir "%s" -importpath example.com/sample
.../compile -o "%s" -p example.com/sample -buildid test "%s"
`,
		filepath.ToSlash(sourceDir),
		filepath.ToSlash(objDir),
		filepath.ToSlash(filepath.Join(objDir, "_pkg_.a")),
		filepath.ToSlash(generatedFile),
	)

	exe, err := os.Executable()
	require.NoError(t, err)
	execCommandContext = func(
		ctx context.Context,
		name string,
		args ...string,
	) *exec.Cmd {
		assert.Equal(t, "go", name)
		assert.Equal(t, []string{"build", "-a", "-x", "-n", "-o", os.DevNull, "./..."}, args)

		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHelperProcess$")
		cmd.Env = append(os.Environ(),
			"GO_WANT_HELPER_PROCESS=1",
			"GO_HELPER_BUILD_PLAN="+buildPlan,
		)
		return cmd
	}

	deps, err := findDeps(t.Context(), subcmdBuild, []string{"./..."}, true)
	require.NoError(t, err)
	require.Len(t, deps, 1)
	assert.Equal(t, "example.com/sample", deps[0].ImportPath)
	require.Len(t, deps[0].Sources, 1)

	expectedSource, err := filepath.EvalSymlinks(sourceFile)
	require.NoError(t, err)
	actualSource, err := filepath.EvalSymlinks(deps[0].Sources[0])
	require.NoError(t, err)
	assert.Equal(t, expectedSource, actualSource)
	assert.Equal(t, "sample.cgo1.go", deps[0].CgoFiles[deps[0].Sources[0]])
}

// TestFindDepsResolvesSourcesAgainstCdDir covers go build -C: the build plan
// prints sources relative to the -C directory, not to otelc's own.
func TestFindDepsResolvesSourcesAgainstCdDir(t *testing.T) {
	oldExec := execCommandContext
	t.Cleanup(func() {
		execCommandContext = oldExec
	})

	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	appDir := filepath.Join(workDir, "app")
	sourceFile := filepath.Join(appDir, "cmd", "main.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(sourceFile), 0o755))
	require.NoError(t, os.WriteFile(sourceFile, []byte("package main\n"), 0o644))

	buildPlan := fmt.Sprintf(`
cd %s
.../compile -o /w/b001/_pkg_.a -p main -buildid x ./cmd/main.go
`, filepath.ToSlash(appDir))

	exe, err := os.Executable()
	require.NoError(t, err)
	execCommandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHelperProcess$")
		cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "GO_HELPER_BUILD_PLAN="+buildPlan)
		return cmd
	}

	deps, err := findDeps(t.Context(), subcmdBuild, []string{"-C", appDir, "./cmd"}, true)
	require.NoError(t, err)
	require.Len(t, deps, 1)
	assert.Equal(t, []string{sourceFile}, deps[0].Sources)
}

// TestFindDepsMergesIdenticalCompiles covers builds where only some main
// packages have a default.pgo: every shared package is then compiled once
// with and once without -pgoprofile, from the same sources.
func TestFindDepsMergesIdenticalCompiles(t *testing.T) {
	oldExec := execCommandContext
	t.Cleanup(func() {
		execCommandContext = oldExec
	})

	dir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, dir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	write := func(rel string) string {
		path := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("package p\n"), 0o644))
		return filepath.ToSlash(path)
	}
	lib := write("lib/lib.go")
	libTest := write("lib/lib_test.go")
	mainA := write("cmd/a/main.go")
	mainB := write("cmd/b/main.go")

	buildPlan := fmt.Sprintf(`
.../compile -o /w/b002/_pkg_.a -p example.com/lib -buildid a -pgoprofile=/w/b099/pgo.preprofile %[1]s
.../compile -o /w/b003/_pkg_.a -p example.com/lib -buildid b %[1]s
.../compile -o /w/b004/_pkg_.a -p example.com/lib -buildid c %[1]s %[2]s
.../compile -o /w/b005/_pkg_.a -p main -buildid d -pgoprofile=/w/b099/pgo.preprofile %[3]s
.../compile -o /w/b006/_pkg_.a -p main -buildid e %[4]s
`, lib, libTest, mainA, mainB)

	exe, err := os.Executable()
	require.NoError(t, err)
	execCommandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHelperProcess$")
		cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "GO_HELPER_BUILD_PLAN="+buildPlan)
		return cmd
	}

	deps, err := findDeps(t.Context(), subcmdBuild, []string{"./..."}, true)
	require.NoError(t, err)

	got := make([]string, 0, len(deps))
	for _, dep := range deps {
		got = append(got, fmt.Sprintf("%s:%d", dep.ImportPath, len(dep.Sources)))
	}
	// The two compiles of lib with the same sources merge; the test variant
	// (extra _test.go) and the two different main packages stay separate.
	assert.Equal(t, []string{"example.com/lib:1", "example.com/lib:2", "main:1", "main:1"}, got)
}

func TestListBuildPlan(t *testing.T) {
	oldExec := execCommandContext
	defer func() {
		execCommandContext = oldExec
	}()

	tests := []struct {
		name          string
		subcommand    string // defaults to "build" when empty
		buildPlan     string
		stdout        string // what the dry run writes to its stdout
		args          []string
		expected      []string
		wantErr       bool
		buildFails    bool
		keepOutput    bool
		expectedGoCmd []string
	}{
		{
			name: "filters compile and cgo commands",
			buildPlan: `
cd /project/pkg
.../cgo -objdir /tmp/b001 -importpath pkg/cgo
.../compile -o /tmp/out.a -buildid abc -p main main.go
echo ignored
`,
			args: []string{"./..."},
			expected: []string{
				"cd /project/pkg",
				".../cgo -objdir /tmp/b001 -importpath pkg/cgo",
				".../compile -o /tmp/out.a -buildid abc -p main main.go",
			},
			expectedGoCmd: []string{
				"build", "-a", "-x", "-n", "-o", os.DevNull, "./...",
			},
		},
		{
			name: "passes additional build args",
			buildPlan: `
.../compile -o /tmp/out.a -buildid abc -p main main.go
`,
			args: []string{"-tags=integration", "./cmd"},
			expected: []string{
				".../compile -o /tmp/out.a -buildid abc -p main main.go",
			},
			expectedGoCmd: []string{
				"build", "-a", "-x", "-n", "-o", os.DevNull,
				"-tags=integration",
				"./cmd",
			},
		},
		{
			name: "keeps change directory first",
			buildPlan: `
.../compile -o /tmp/out.a -buildid abc -p main main.go
`,
			args: []string{"-C", "app", "."},
			expected: []string{
				".../compile -o /tmp/out.a -buildid abc -p main main.go",
			},
			expectedGoCmd: []string{
				"build", "-C", "app", "-a", "-x", "-n", "-o", os.DevNull, ".",
			},
		},
		{
			name: "returns build failure",
			buildPlan: `
go: module example.com missing
`,
			args:       []string{"./bad"},
			buildFails: true,
			wantErr:    true,
			expectedGoCmd: []string{
				"build", "-a", "-x", "-n", "-o", os.DevNull, "./bad",
			},
		},
		{
			// go test reports a test setup failure on stdout, so the error
			// must carry it.
			name:       "returns stdout of a failed build",
			subcommand: "test",
			buildPlan: `
no required module provides package example.com/missing
`,
			stdout:        "FAIL\texample.com/bad [setup failed]",
			args:          []string{"./bad"},
			buildFails:    true,
			wantErr:       true,
			expectedGoCmd: []string{"test", "-a", "-x", "-n", "./bad"},
		},
		{
			// go test writes "[no test files]" to stdout for a package without
			// tests. The real run writes it again, so the dry run must not.
			name:       "keeps the dry run's stdout out of the output",
			subcommand: "test",
			buildPlan: `
.../compile -o /tmp/out.a -buildid abc -p main main.go
`,
			stdout: "?   \texample.com/cmd\t[no test files]",
			args:   []string{"./..."},
			expected: []string{
				".../compile -o /tmp/out.a -buildid abc -p main main.go",
			},
			expectedGoCmd: []string{"test", "-a", "-x", "-n", "./..."},
		},
		{
			name: "empty build plan",
			buildPlan: `
echo nothing useful
`,
			args: []string{"./..."},
			expectedGoCmd: []string{
				"build", "-a", "-x", "-n", "-o", os.DevNull, "./...",
			},
		},
		{
			name: "ignores malformed compile lines",
			buildPlan: `
.../compile foo
.../cgo blah
`,
			args:          []string{"./..."},
			expected:      nil,
			expectedGoCmd: []string{"build", "-a", "-x", "-n", "-o", os.DevNull, "./..."},
		},
		{
			// -json makes `go test` write the plan to stdout as JSON events
			// instead of to stderr as shell commands, which leaves the plan
			// empty. The dry run must disable it.
			name:       "disables JSON output in a go test plan",
			subcommand: "test",
			buildPlan: `
.../compile -o /tmp/out.a -buildid abc -p main main.go
`,
			args: []string{"-json", "-count=1", "./..."},
			expected: []string{
				".../compile -o /tmp/out.a -buildid abc -p main main.go",
			},
			expectedGoCmd: []string{"test", "-a", "-x", "-n", "-json=false", "-count=1", "./..."},
		},
		{
			// `go build -json` reports build output as JSON events too.
			name: "disables JSON output in a go build plan",
			buildPlan: `
.../compile -o /tmp/out.a -buildid abc -p main main.go
`,
			args: []string{"-json", "./cmd"},
			expected: []string{
				".../compile -o /tmp/out.a -buildid abc -p main main.go",
			},
			expectedGoCmd: []string{"build", "-a", "-x", "-n", "-o", os.DevNull, "-json=false", "./cmd"},
		},
		{
			name: "keeps bare go build when discardOutput is false",
			buildPlan: `
.../compile -o /tmp/out.a -buildid abc -p main main.go
`,
			args:       []string{"./mainpkg"},
			keepOutput: true,
			expected: []string{
				".../compile -o /tmp/out.a -buildid abc -p main main.go",
			},
			expectedGoCmd: []string{"build", "-a", "-x", "-n", "./mainpkg"},
		},
		{
			name: "keeps explicit -o flag",
			buildPlan: `
.../compile -o /tmp/out.a -buildid abc -p main main.go
`,
			args: []string{"-o", "custom", "./app"},
			expected: []string{
				".../compile -o /tmp/out.a -buildid abc -p main main.go",
			},
			expectedGoCmd: []string{"build", "-a", "-x", "-n", "-o", "custom", "./app"},
		},
		{
			name: "keeps explicit -o= flag",
			buildPlan: `
.../compile -o /tmp/out.a -buildid abc -p main main.go
`,
			args: []string{"-o=custom", "./app"},
			expected: []string{
				".../compile -o /tmp/out.a -buildid abc -p main main.go",
			},
			expectedGoCmd: []string{"build", "-a", "-x", "-n", "-o=custom", "./app"},
		},
		{
			name: "ignores -o after -- terminator",
			buildPlan: `
.../compile -o /tmp/out.a -buildid abc -p main main.go
`,
			args: []string{"--", "-o"},
			expected: []string{
				".../compile -o /tmp/out.a -buildid abc -p main main.go",
			},
			expectedGoCmd: []string{"build", "-a", "-x", "-n", "-o", os.DevNull, "--", "-o"},
		},
		{
			// The test subcommand must list a `go test` plan, which surfaces the
			// test-augmented, external test, and test-main compiles that is_test
			// gates on. A `go build` plan would never contain them.
			name:       "test subcommand lists a go test plan",
			subcommand: "test",
			buildPlan: `
.../compile -o /tmp/out.a -buildid abc -p main main.go
`,
			args: []string{"./..."},
			expected: []string{
				".../compile -o /tmp/out.a -buildid abc -p main main.go",
			},
			expectedGoCmd: []string{"test", "-a", "-x", "-n", "./..."},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := t.TempDir()
			err := os.Mkdir(filepath.Join(tempDir, util.BuildTempDir), 0o755)
			require.NoError(t, err)

			t.Setenv(util.EnvOtelcWorkDir, tempDir)

			exe, err := os.Executable()
			require.NoError(t, err)

			execCommandContext = func(
				ctx context.Context,
				name string,
				args ...string,
			) *exec.Cmd {
				assert.Equal(t, "go", name)
				assert.Equal(t, tt.expectedGoCmd, args)

				cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHelperProcess$")
				cmd.Env = append(os.Environ(),
					"GO_WANT_HELPER_PROCESS=1",
					"GO_HELPER_BUILD_PLAN="+tt.buildPlan,
					"GO_HELPER_STDOUT="+tt.stdout,
				)
				if tt.buildFails {
					cmd.Env = append(cmd.Env, "GO_HELPER_BUILD_FAILS=1")
				}
				return cmd
			}

			subcommand := tt.subcommand
			if subcommand == "" {
				subcommand = "build"
			}
			readStdout := captureStdout(t)
			buildPlan, err := listBuildPlan(t.Context(), subcommand, tt.args, !tt.keepOutput)
			assert.Empty(t, readStdout())
			if tt.wantErr {
				require.Error(t, err)
				if tt.buildPlan != "" {
					assert.Contains(t, err.Error(), strings.TrimSpace(tt.buildPlan))
				}
				assert.Contains(t, err.Error(), tt.stdout)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expected, buildPlan)
			}
		})
	}
}

func TestDisableJSONOutput(t *testing.T) {
	tests := []struct {
		name       string
		subcommand string
		args       []string
		expected   []string
	}{
		{
			name:       "no flags",
			subcommand: subcmdBuild,
			args:       []string{"./..."},
			expected:   []string{"./..."},
		},
		{
			name:       "nil args",
			subcommand: subcmdBuild,
			args:       nil,
			expected:   []string{},
		},
		{
			name:       "disables -json",
			subcommand: subcmdBuild,
			args:       []string{"-json", "./..."},
			expected:   []string{"-json=false", "./..."},
		},
		{
			name:       "disables --json",
			subcommand: subcmdBuild,
			args:       []string{"--json", "./..."},
			expected:   []string{"-json=false", "./..."},
		},
		{
			name:       "disables -json=true",
			subcommand: subcmdBuild,
			args:       []string{"-json=true", "./..."},
			expected:   []string{"-json=false", "./..."},
		},
		{
			// An explicitly disabled flag keeps its position too.
			name:       "keeps -json=false",
			subcommand: subcmdBuild,
			args:       []string{"-json=false", "./..."},
			expected:   []string{"-json=false", "./..."},
		},
		{
			name:       "keeps other flags",
			subcommand: subcmdBuild,
			args:       []string{"-tags=integration", "-json", "-race", "./cmd"},
			expected:   []string{"-tags=integration", "-json=false", "-race", "./cmd"},
		},
		{
			name:       "keeps a separated flag value that follows -json",
			subcommand: subcmdTest,
			args:       []string{"-json", "-run", "TestX", "./..."},
			expected:   []string{"-json=false", "-run", "TestX", "./..."},
		},
		{
			name:       "keeps a separated -test.run flag value that follows -json",
			subcommand: subcmdTest,
			args:       []string{"-json", "-test.run", "TestX", "./..."},
			expected:   []string{"-json=false", "-test.run", "TestX", "./..."},
		},
		{
			name:       "keeps joined -test.run flag value",
			subcommand: subcmdTest,
			args:       []string{"-json", "-test.run=TestX", "./..."},
			expected:   []string{"-json=false", "-test.run=TestX", "./..."},
		},
		{
			name:       "keeps separated --test.run flag value",
			subcommand: subcmdTest,
			args:       []string{"-json", "--test.run", "TestX", "./..."},
			expected:   []string{"-json=false", "--test.run", "TestX", "./..."},
		},
		{
			name:       "keeps -json when it is the value of -test.run",
			subcommand: subcmdTest,
			args:       []string{"-test.run", "-json", "./..."},
			expected:   []string{"-test.run", "-json", "./..."},
		},
		{
			// `-o -json` names an output file called "-json"; it is a value,
			// not a flag.
			name:       "keeps -json as the value of another flag",
			subcommand: subcmdBuild,
			args:       []string{"-o", "-json", "./cmd"},
			expected:   []string{"-o", "-json", "./cmd"},
		},
		{
			// Everything after -args belongs to the test binary.
			name:       "keeps -json after -args",
			subcommand: subcmdTest,
			args:       []string{"./...", "-args", "-json", "-v"},
			expected:   []string{"./...", "-args", "-json", "-v"},
		},
		{
			name:       "disables -json before -args and keeps it after",
			subcommand: subcmdTest,
			args:       []string{"-json", "./...", "-args", "-json"},
			expected:   []string{"-json=false", "./...", "-args", "-json"},
		},
		{
			name:       "tolerates a trailing value flag with no value",
			subcommand: subcmdTest,
			args:       []string{"-json", "./...", "-run"},
			expected:   []string{"-json=false", "./...", "-run"},
		},
		{
			name:       "tolerates a trailing -test.run flag with no value",
			subcommand: subcmdTest,
			args:       []string{"-json", "./...", "-test.run"},
			expected:   []string{"-json=false", "./...", "-test.run"},
		},
		{
			// go test ./pkg -- -test.run TestName input.go
			// The output should preserve the delimiter and every trailing argument exactly and in order.
			name:       "go test exact preservation after delimiter --",
			subcommand: subcmdTest,
			args:       []string{"./pkg", "--", "-test.run", "TestName", "input.go"},
			expected:   []string{"./pkg", "--", "-test.run", "TestName", "input.go"},
		},
		{
			name:       "go test disables -json before -- and preserves after --",
			subcommand: subcmdTest,
			args:       []string{"-json", "./pkg", "--", "-json", "input.go"},
			expected:   []string{"-json=false", "./pkg", "--", "-json", "input.go"},
		},
		{
			name:       "go test disables -json before --args and preserves after --args",
			subcommand: subcmdTest,
			args:       []string{"-json", "./pkg", "--args", "-json", "input.go"},
			expected:   []string{"-json=false", "./pkg", "--args", "-json", "input.go"},
		},
		{
			name:       "go test preserves empty delimiter --",
			subcommand: subcmdTest,
			args:       []string{"-json", "./pkg", "--"},
			expected:   []string{"-json=false", "./pkg", "--"},
		},
		{
			name:       "go test preserves repeated delimiter -- --",
			subcommand: subcmdTest,
			args:       []string{"-json", "./pkg", "--", "--", "-json"},
			expected:   []string{"-json=false", "./pkg", "--", "--", "-json"},
		},
		{
			name:       "go build -- closes flag parsing and preserves positional -json",
			subcommand: subcmdBuild,
			args:       []string{"-json", "./pkg", "--", "-json", "main.go"},
			expected:   []string{"-json=false", "./pkg", "--", "-json", "main.go"},
		},
		{
			name:       "go test preserves -json after positional test-argv boundary",
			subcommand: subcmdTest,
			args:       []string{"-json", "./pkg", "-custom=x", "positional", "-json"},
			expected:   []string{"-json=false", "./pkg", "-custom=x", "positional", "-json"},
		},
		{
			name:       "go test preserves full tail untouched after positional test-argv boundary",
			subcommand: subcmdTest,
			args: []string{
				"-json",
				"./pkg",
				"-custom=x",
				"positional",
				"-race",
				"-mod=vendor",
				"-tags=x",
				"./other",
			},
			expected: []string{
				"-json=false",
				"./pkg",
				"-custom=x",
				"positional",
				"-race",
				"-mod=vendor",
				"-tags=x",
				"./other",
			},
		},
		{
			name:       "go test preserves -json in the positional tail",
			subcommand: subcmdTest,
			args:       []string{"-json", "./pkg", "-run", "TestX", "math", "-json"},
			expected:   []string{"-json=false", "./pkg", "-run", "TestX", "math", "-json"},
		},
		{
			name:       "JSON flag ends the package list",
			subcommand: subcmdTest,
			args:       []string{"./pkg", "-json", "./missing", "-json"},
			expected:   []string{"./pkg", "-json=false", "./missing", "-json"},
		},
		{
			name:       "JSON flag separates an unknown flag from its positional tail",
			subcommand: subcmdTest,
			args:       []string{"./pkg", "-custom", "-json", "positional", "-race"},
			expected:   []string{"./pkg", "-custom", "-json=false", "positional", "-race"},
		},
		{
			name:       "disables every JSON flag",
			subcommand: subcmdTest,
			args:       []string{"-json", "./pkg", "--json=true", "./missing"},
			expected:   []string{"-json=false", "./pkg", "-json=false", "./missing"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, disableJSONOutput(tt.subcommand, tt.args))
		})
	}
}

func TestFlagName(t *testing.T) {
	tests := []struct {
		arg      string
		expected string
	}{
		{arg: "-json", expected: "-json"},
		{arg: "--json", expected: "-json"},
		{arg: "-json=false", expected: "-json"},
		{arg: "--tags=integration", expected: "-tags"},
		{arg: "./...", expected: "./..."},
		{arg: "-", expected: "-"},
		{arg: "--", expected: "-"},
	}

	for _, tt := range tests {
		t.Run(tt.arg, func(t *testing.T) {
			assert.Equal(t, tt.expected, flagName(tt.arg))
		})
	}
}

func TestFindModVersion(t *testing.T) {
	tests := []struct {
		name string
		path string
		want string
	}{
		{
			name: "module cache path",
			path: "/go/pkg/mod/github.com/foo/bar@v1.2.3/pkg/foo.go",
			want: "v1.2.3",
		},
		{
			name: "module cache path with pre-release",
			path: "/go/pkg/mod/github.com/foo/bar@v1.2.3-rc.1/pkg/foo.go",
			want: "v1.2.3-rc.1",
		},
		{
			name: "module cache path with incompatible suffix",
			path: "/go/pkg/mod/github.com/evanphx/json-patch@v5.9.11+incompatible/pkg/foo.go",
			want: "v5.9.11+incompatible",
		},
		{
			name: "module cache path with incompatible suffix and custom host",
			path: "/go/pkg/mod/gotest.tools@v2.2.0+incompatible/pkg/foo.go",
			want: "v2.2.0+incompatible",
		},
		{
			name: "module cache path with escaped uppercase prerelease",
			path: "/go/pkg/mod/github.com/foo/bar@v1.2.0-!r!c1/pkg/foo.go",
			want: "v1.2.0-RC1",
		},
		{
			name: "module cache path with escaped mixed-case prerelease",
			path: "/go/pkg/mod/github.com/foo/bar@v2.0.0-!beta.1/pkg/foo.go",
			want: "v2.0.0-Beta.1",
		},
		{
			name: "module cache path with invalid escape falls back to raw",
			path: "/go/pkg/mod/github.com/foo/bar@v1.2.0-!/pkg/foo.go",
			want: "v1.2.0-!",
		},
		{
			name: "windows-style module cache path",
			// Use /-separated form so this exercises the same path shape
			// filepath.ToSlash produces on Windows, without depending on GOOS
			// (filepath.ToSlash is a no-op when the host separator is already /).
			path: "C:/go/pkg/mod/github.com/foo/bar@v9.0.0/client.go",
			want: "v9.0.0",
		},
		{
			name: "local path has no version",
			path: "/home/user/projects/bar/pkg/foo.go",
			want: "",
		},
		{
			name: "vendor path has no version",
			path: "/tmp/myapp/vendor/github.com/foo/bar/pkg/foo.go",
			want: "",
		},
		{
			name: "empty path",
			path: "",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, findModVersion(tt.path))
		})
	}
}

func TestFindGoSources_RecordsTestBuild(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "lib.go")
	libTest := filepath.Join(dir, "lib_test.go")
	require.NoError(t, os.WriteFile(lib, []byte("package lib\n"), 0o644))
	require.NoError(t, os.WriteFile(libTest, []byte("package lib\n"), 0o644))

	for _, tc := range []struct {
		args   []string
		isTest bool
	}{
		{[]string{"-p", "example.com/lib", lib}, false},
		{[]string{"-p", "example.com/lib", lib, libTest}, true},
		// The test main is generated later, so the file is not there yet.
		{[]string{"-p", "main", "$WORK/b001/_testmain.go"}, true},
	} {
		dep, err := findGoSources(t.Context(), tc.args, "", map[string]string{})
		require.NoError(t, err)
		assert.Equal(t, tc.isTest, dep.IsTest, "args %v", tc.args)
	}
}

func TestFindGoSources(t *testing.T) {
	dir := t.TempDir()
	srcA := filepath.Join(dir, "a.go")
	srcB := filepath.Join(dir, "b.go")
	require.NoError(t, os.WriteFile(srcA, []byte("package p\n"), 0o644))
	require.NoError(t, os.WriteFile(srcB, []byte("package p\n"), 0o644))

	args := []string{"-p", "example.com/p", srcA, srcB}
	dep, err := findGoSources(t.Context(), args, "", map[string]string{})
	require.NoError(t, err)
	require.NotNil(t, dep)

	assert.Equal(t, "example.com/p", dep.ImportPath)
	require.Len(t, dep.Sources, 2)
	for _, s := range dep.Sources {
		assert.True(t, filepath.IsAbs(s), "source path must be absolute: %s", s)
	}
}

func TestFindGoSourcesDetectsTestBuild(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	testSrc := filepath.Join(dir, "main_test.go")
	require.NoError(t, os.WriteFile(src, []byte("package main\n"), 0o644))
	require.NoError(t, os.WriteFile(testSrc, []byte("package main\n"), 0o644))

	tests := []struct {
		name        string
		args        []string
		wantIsTest  bool
		wantSources int
	}{
		{"normal build", []string{"-p", "main", src}, false, 1},
		{"package augmented with tests", []string{"-p", "example.com/app", src, testSrc}, true, 2},
		{
			"generated test main not on disk yet",
			[]string{"-p", "main", filepath.Join(dir, "b001", "_testmain.go")},
			true,
			0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dep, err := findGoSources(t.Context(), tt.args, "", map[string]string{})
			require.NoError(t, err)
			assert.Equal(t, tt.wantIsTest, dep.IsTest)
			assert.Len(t, dep.Sources, tt.wantSources)
		})
	}
}

func TestListBuildPlan_JSONPreservesPackageBoundary(t *testing.T) {
	setupTestModule(t, []string{"a"})
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	dir, err := os.Getwd()
	require.NoError(t, err)
	t.Setenv(util.EnvOtelcWorkDir, dir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join("a", "main.go"), []byte("package a\n"), 0o644))
	for _, flag := range []string{"-json", "--json", "-json=true", "-json=false"} {
		t.Run(flag, func(t *testing.T) {
			// ./missing is a test-binary argument. Loading it as a package would fail.
			plan, planErr := listBuildPlan(t.Context(), subcmdTest, []string{"./a", flag, "./missing"}, false)
			require.NoError(t, planErr)
			assert.Contains(t, strings.Join(plan, "\n"), "-p testmodule/a ")
		})
	}
}

func TestListBuildPlan_KeepsTestOutputOffStdout(t *testing.T) {
	setupTestModule(t, []string{"a"})
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	dir, err := os.Getwd()
	require.NoError(t, err)
	t.Setenv(util.EnvOtelcWorkDir, dir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join("a", "main.go"), []byte("package a\n"), 0o644))

	// Package a has no tests, so the go test dry run writes
	// "?   testmodule/a [no test files]" to its stdout.
	readStdout := captureStdout(t)
	plan, err := listBuildPlan(t.Context(), subcmdTest, []string{"./a"}, false)
	require.NoError(t, err)
	assert.Contains(t, strings.Join(plan, "\n"), "-p testmodule/a ")
	assert.Empty(t, readStdout())
}

func TestListBuildPlan_PreservesGoExitCodeAndOutput(t *testing.T) {
	setupTestModule(t, []string{"a"})
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	dir, err := os.Getwd()
	require.NoError(t, err)
	t.Setenv(util.EnvOtelcWorkDir, dir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join("a", "main.go"), []byte("package a\n"), 0o644))

	_, planErr := listBuildPlan(t.Context(), subcmdTest, []string{"-count=abc", "./a"}, false)
	var bpErr *buildPlanExitError
	require.ErrorAs(t, planErr, &bpErr)
	assert.Equal(t, 2, bpErr.code)
	assert.Contains(t, bpErr.output, "invalid value \"abc\" for flag -count")
	var execExitErr *exec.ExitError
	require.ErrorAs(t, planErr, &execExitErr)

	readStderr := captureStderr(t)
	cmd := &cli.Command{Name: "go", SkipFlagParsing: true, Action: GoBuild}
	goErr := cmd.Run(t.Context(), []string{"go", "test", "-count=abc", "./a"})
	var codeErr *ExitCodeError
	require.ErrorAs(t, goErr, &codeErr)
	assert.Equal(t, 2, codeErr.Code)
	assert.Contains(t, readStderr(), "invalid value \"abc\" for flag -count")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, cancelErr := listBuildPlan(ctx, subcmdTest, []string{"./a"}, false)
	require.ErrorContains(t, cancelErr, "failed to run build plan")
	assert.NotErrorAs(t, cancelErr, &bpErr)
}

// captureStdout points os.Stdout at a file for the rest of the test and returns
// a function that reads what was written to it.
func captureStdout(t *testing.T) func() string {
	t.Helper()
	return captureOutput(t, &os.Stdout)
}

// captureStderr is captureStdout for os.Stderr.
func captureStderr(t *testing.T) func() string {
	t.Helper()
	return captureOutput(t, &os.Stderr)
}

func captureOutput(t *testing.T, out **os.File) func() string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "output")
	require.NoError(t, err)
	old := *out
	*out = f
	t.Cleanup(func() {
		*out = old
		_ = f.Close()
	})
	return func() string {
		data, readErr := os.ReadFile(f.Name())
		require.NoError(t, readErr)
		return string(data)
	}
}

func TestFindDeps_VendoredModuleVersion(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "-mod=vendor")

	root := t.TempDir()
	depDir := filepath.Join(root, "dep")
	appDir := filepath.Join(root, "app")
	require.NoError(t, os.MkdirAll(depDir, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(appDir, util.BuildTempDir), 0o755))
	t.Setenv(util.EnvOtelcWorkDir, appDir)

	require.NoError(
		t,
		os.WriteFile(filepath.Join(depDir, "go.mod"), []byte("module example.com/dep\n\ngo 1.25.0\n"), 0o644),
	)
	require.NoError(t, os.WriteFile(filepath.Join(depDir, "dep.go"), []byte("package dep\n\nfunc Hello() {}\n"), 0o644))

	require.NoError(t, os.WriteFile(
		filepath.Join(appDir, "go.mod"),
		[]byte(
			"module example.com/app\n\ngo 1.25.0\n\nrequire example.com/dep v1.2.3\n\nreplace example.com/dep v1.2.3 => ../dep\n",
		),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(appDir, "main.go"),
		[]byte("package main\n\nimport \"example.com/dep\"\n\nfunc main() { dep.Hello() }\n"),
		0o644,
	))

	cmd := exec.CommandContext(t.Context(), "go", "mod", "vendor")
	cmd.Dir = appDir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	deps, err := findDeps(t.Context(), subcmdBuild, []string{"-C", appDir, "."}, true)
	require.NoError(t, err)

	var found *Dependency
	for _, dep := range deps {
		if dep.ImportPath == "example.com/dep" {
			found = dep
			break
		}
	}
	require.NotNil(t, found)
	assert.Equal(t, "v1.2.3", found.Version)
}

func TestIsCoverCommand(t *testing.T) {
	tests := []struct {
		name string
		line string
		want bool
	}{
		{
			name: "unix cover tool",
			line: "/usr/local/go/pkg/tool/darwin_arm64/cover -pkgcfg ./pkgcfg.txt -mode set " +
				"-var goCover_1_ -outfilelist ./coveroutfiles.txt /src/lib/lib.go",
			want: true,
		},
		{
			name: "windows cover tool",
			line: "C:/Go/pkg/tool/windows_amd64/cover.exe -pkgcfg ./pkgcfg.txt -mode set " +
				"-var goCover_1_ -outfilelist ./coveroutfiles.txt C:/src/lib/lib.go",
			want: true,
		},
		{
			name: "testmain cover",
			line: "/usr/local/go/pkg/tool/linux_amd64/cover -pkgcfg ./pkgcfg.txt -mode testmain " +
				"-var goCover_2_ -outfilelist ./coveroutfiles.txt ./_testmain.go",
			want: true,
		},
		{name: "cover without outfilelist", line: "/go/pkg/tool/linux_amd64/cover -mode set -o x.go x.go"},
		{name: "go tool cover report", line: "go tool cover -func=c.out"},
		{name: "similar tool name", line: "/go/pkg/tool/linux_amd64/covers -outfilelist ./list.txt x.go"},
		{name: "compile", line: "/go/pkg/tool/linux_amd64/compile -o /w/b001/_pkg_.a -p main -outfilelist x main.go"},
		{name: "empty", line: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isCoverCommand(util.SplitCompileCmds(tt.line)))
		})
	}
}

func TestCoverSourceDir(t *testing.T) {
	root := filepath.ToSlash(t.TempDir())
	objDir := root + "/work/b001/"
	lib := root + "/src/lib"
	other := root + "/src/other"
	flags := []string{
		"cover", "-pkgcfg", "./pkgcfg.txt", "-mode", "set", "-var", "goCover_1_",
		"-outfilelist", "./coveroutfiles.txt",
	}
	withInputs := func(inputs ...string) []string {
		return append(append([]string{}, flags...), inputs...)
	}
	tests := []struct {
		name    string
		args    []string
		wantDir string
		wantOK  bool
	}{
		{
			name:    "inputs in one source dir",
			args:    withInputs(lib+"/extra.go", lib+"/lib.go"),
			wantDir: lib,
			wantOK:  true,
		},
		{
			name:    "objdir inputs are ignored",
			args:    withInputs("./otelc.runtime.go", objDir+"covervars.go", lib+"/lib.go"),
			wantDir: lib,
			wantOK:  true,
		},
		{name: "testmain input only", args: withInputs("./_testmain.go")},
		{name: "inputs in two dirs", args: withInputs(lib+"/lib.go", other+"/other.go")},
		{name: "no inputs", args: withInputs()},
		{
			name: "unknown flag",
			args: []string{"cover", "-unknown", "-outfilelist", "./coveroutfiles.txt", lib + "/lib.go"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, ok := coverSourceDir(tt.args, objDir)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantDir, dir)
		})
	}
}

func TestResolveGeneratedFile(t *testing.T) {
	sourceDir := t.TempDir()
	for _, name := range []string{"lib.go", "cg.go", "report.cover.go"} {
		require.NoError(t, os.WriteFile(filepath.Join(sourceDir, name), []byte("package lib"), 0o644))
	}
	tests := []struct {
		name    string
		file    string
		want    string
		wantErr string
	}{
		{name: "cover file", file: "$WORK/b001/lib.cover.go", want: "lib.go"},
		{name: "cover then cgo file", file: "$WORK/b001/cg.cover.cgo1.go", want: "cg.go"},
		{name: "cgo file", file: "$WORK/b001/cg.cgo1.go", want: "cg.go"},
		{name: "source named like a cover file", file: "$WORK/b001/report.cover.cover.go", want: "report.cover.go"},
		{name: "missing cover source", file: "$WORK/b001/missing.cover.go", wantErr: "does not exist"},
		{name: "missing cover then cgo source", file: "$WORK/b001/missing.cover.cgo1.go", wantErr: "does not exist"},
		{name: "cover variables file", file: "$WORK/b001/covervars.go", wantErr: "not a CGO"},
		{name: "testmain cover file", file: "$WORK/b001/_testmain.cover.go", wantErr: "does not exist"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveGeneratedFile(tt.file, sourceDir)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(sourceDir, tt.want), got)
		})
	}

	t.Run("empty source dir", func(t *testing.T) {
		_, err := resolveGeneratedFile("$WORK/b001/lib.cover.go", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot be empty")
	})
}

func TestFindCommandsKeepsCoverCommands(t *testing.T) {
	buildPlan := `
mkdir -p $WORK/b140/
echo '{"OutConfig":"$WORK/b140/coveragecfg","PkgPath":"example.com/lib"}' > $WORK/b140/pkgcfg.txt # internal
cat >$WORK/b140/coveroutfiles.txt << 'EOF' # internal
$WORK/b140/covervars.go
$WORK/b140/lib.cover.go
EOF
cd $WORK/b140/
/go/pkg/tool/linux_amd64/cover -pkgcfg ./pkgcfg.txt -mode set -var goCover_1_ -outfilelist ./coveroutfiles.txt /src/lib/lib.go
cd /src
/go/pkg/tool/linux_amd64/compile -o $WORK/b140/_pkg_.a -p example.com/lib -buildid a $WORK/b140/covervars.go $WORK/b140/lib.cover.go
cd $WORK/b001/
/go/pkg/tool/linux_amd64/cover -pkgcfg ./pkgcfg.txt -mode testmain -var goCover_2_ -outfilelist ./coveroutfiles.txt ./_testmain.go
go tool cover -func=c.out
`
	tmpFile, err := os.CreateTemp(t.TempDir(), "build-plan-*.log")
	require.NoError(t, err)
	defer tmpFile.Close()
	_, err = tmpFile.WriteString(buildPlan)
	require.NoError(t, err)

	commands, err := findCommands(tmpFile)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"cd $WORK/b140/",
		"/go/pkg/tool/linux_amd64/cover -pkgcfg ./pkgcfg.txt -mode set -var goCover_1_ " +
			"-outfilelist ./coveroutfiles.txt /src/lib/lib.go",
		"cd /src",
		"/go/pkg/tool/linux_amd64/compile -o $WORK/b140/_pkg_.a -p example.com/lib -buildid a " +
			"$WORK/b140/covervars.go $WORK/b140/lib.cover.go",
		"cd $WORK/b001/",
		"/go/pkg/tool/linux_amd64/cover -pkgcfg ./pkgcfg.txt -mode testmain -var goCover_2_ " +
			"-outfilelist ./coveroutfiles.txt ./_testmain.go",
	}, commands)
}

func TestFindDepsResolvesCoverSources(t *testing.T) {
	oldExec := execCommandContext
	t.Cleanup(func() {
		execCommandContext = oldExec
	})

	root := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, root)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	write := func(rel string) string {
		path := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("package p\n"), 0o644))
		return filepath.ToSlash(path)
	}
	libSrc := write("src/lib/lib.go")
	extraSrc := write("src/lib/extra.go")
	libTest := write("src/lib/lib_test.go")
	runtimeSrc := write("src/lib/otelc.runtime.go")
	cgoSrc := write("src/cg/cg.go")
	plainSrc := write("src/cg/plain.go")
	firstSrc := write("src/a/kept.go")
	write("src/b/kept.go")
	write("src/b/two.go")
	srcDir := filepath.ToSlash(filepath.Join(root, "src"))

	const cover = "/go/pkg/tool/linux_amd64/cover -pkgcfg ./pkgcfg.txt -mode set -var goCover_1_ " +
		"-outfilelist ./coveroutfiles.txt "
	buildPlan := fmt.Sprintf(`
cd $WORK/b140/
%[1]s%[2]s/lib/extra.go %[2]s/lib/lib.go %[2]s/lib/otelc.runtime.go
cd %[2]s
/go/pkg/tool/linux_amd64/compile -o $WORK/b140/_pkg_.a -p example.com/lib -buildid a $WORK/b140/covervars.go `+
		`$WORK/b140/extra.cover.go $WORK/b140/lib.cover.go $WORK/b140/otelc.runtime.cover.go ./lib/lib_test.go
cd $WORK/b143/
%[1]s%[2]s/cg/plain.go %[2]s/cg/cg.go
cd %[2]s/cg
/go/pkg/tool/linux_amd64/cgo -objdir $WORK/b143/ -importpath example.com/cg -- -I $WORK/b143/ ./$WORK/b143/cg.cover.go
cd %[2]s
/go/pkg/tool/linux_amd64/compile -o $WORK/b143/_pkg_.a -p example.com/cg -buildid b $WORK/b143/covervars.go `+
		`$WORK/b143/plain.cover.go $WORK/b143/_cgo_gotypes.go $WORK/b143/cg.cover.cgo1.go $WORK/b143/_cgo_import.go
cd $WORK/b001/
/go/pkg/tool/linux_amd64/cover -pkgcfg ./pkgcfg.txt -mode testmain -var goCover_2_ `+
		`-outfilelist ./coveroutfiles.txt ./_testmain.go
/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p main -buildid c $WORK/b001/covervars.go `+
		`$WORK/b001/_testmain.cover.go
cd $WORK/b150/
%[1]s%[2]s/b/two.go %[2]s/a/kept.go
/go/pkg/tool/linux_amd64/compile -o $WORK/b150/_pkg_.a -p example.com/split -buildid d `+
		`$WORK/b150/two.cover.go $WORK/b150/kept.cover.go
cd %[2]s/a
/go/pkg/tool/linux_amd64/cgo -objdir $WORK/b160/ -importpath example.com/first -- -I $WORK/b160/ kept.go
cd $WORK/b160/
%[1]s%[2]s/b/kept.go
/go/pkg/tool/linux_amd64/compile -o $WORK/b160/_pkg_.a -p example.com/first -buildid e $WORK/b160/kept.cover.go
cd $WORK/b170/
%[1]s%[2]s/lib/missing.go
/go/pkg/tool/linux_amd64/compile -o $WORK/b170/_pkg_.a -p example.com/missing -buildid f `+
		`$WORK/b170/missing.cover.go
`, cover, srcDir)

	exe, err := os.Executable()
	require.NoError(t, err)
	execCommandContext = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		assert.Equal(t, []string{"test", "-a", "-x", "-n", "-cover", "./..."}, args)
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHelperProcess$")
		cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "GO_HELPER_BUILD_PLAN="+buildPlan)
		return cmd
	}

	deps, err := findDeps(t.Context(), subcmdTest, []string{"-cover", "./..."}, true)
	require.NoError(t, err)
	byPath := make(map[string]*Dependency, len(deps))
	for _, dep := range deps {
		byPath[dep.ImportPath] = dep
	}
	require.Len(t, byPath, 6)

	native := func(paths ...string) []string {
		out := make([]string, 0, len(paths))
		for _, p := range paths {
			out = append(out, filepath.FromSlash(p))
		}
		return out
	}

	lib := byPath["example.com/lib"]
	assert.Equal(t, native(extraSrc, libSrc, runtimeSrc, libTest), lib.Sources)
	assert.Equal(t, map[string]string{
		filepath.FromSlash(extraSrc):   "extra.cover.go",
		filepath.FromSlash(libSrc):     "lib.cover.go",
		filepath.FromSlash(runtimeSrc): "otelc.runtime.cover.go",
	}, lib.CgoFiles)

	cg := byPath["example.com/cg"]
	assert.Equal(t, native(plainSrc, cgoSrc), cg.Sources)
	assert.Equal(t, map[string]string{
		filepath.FromSlash(plainSrc): "plain.cover.go",
		filepath.FromSlash(cgoSrc):   "cg.cover.cgo1.go",
	}, cg.CgoFiles)

	assert.Empty(t, byPath["main"].Sources)
	assert.Empty(t, byPath["example.com/split"].Sources)
	assert.Empty(t, byPath["example.com/missing"].Sources)

	first := byPath["example.com/first"]
	assert.Equal(t, native(firstSrc), first.Sources)
	assert.Equal(t, map[string]string{filepath.FromSlash(firstSrc): "kept.cover.go"}, first.CgoFiles)
}

func TestResolveGeneratedFileFallsBackToCgoSourceNamedLikeCoverFile(t *testing.T) {
	sourceDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(sourceDir, "foo.cover.go"), []byte("package lib"), 0o644))

	got, err := resolveGeneratedFile("$WORK/b001/foo.cover.cgo1.go", sourceDir)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(sourceDir, "foo.cover.go"), got)
}

func TestDepKeySortsGeneratedFiles(t *testing.T) {
	dep := &Dependency{
		ImportPath: "example.com/lib",
		Sources:    []string{"/src/c.go", "/src/a.go", "/src/b.go"},
		CgoFiles: map[string]string{
			"/src/c.go": "c.cover.go",
			"/src/a.go": "a.cover.go",
			"/src/b.go": "b.cover.cgo1.go",
		},
	}
	want := "example.com/lib\x00/src/c.go\x00/src/a.go\x00/src/b.go" +
		"\x00\x01/src/a.go\x00a.cover.go\x00\x01/src/b.go\x00b.cover.cgo1.go\x00\x01/src/c.go\x00c.cover.go"
	for range 20 {
		assert.Equal(t, want, depKey(dep))
	}
	assert.Equal(t, "example.com/lib\x00/src/a.go",
		depKey(&Dependency{ImportPath: "example.com/lib", Sources: []string{"/src/a.go"}}))
}

func TestFindDepsKeepsCoveredCompileApart(t *testing.T) {
	oldExec := execCommandContext
	t.Cleanup(func() {
		execCommandContext = oldExec
	})

	root := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, root)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	write := func(rel string) string {
		path := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("package p\n"), 0o644))
		return filepath.ToSlash(path)
	}
	aSrc := write("src/a/a.go")
	cgSrc := write("src/cg/cg.go")
	srcDir := filepath.ToSlash(filepath.Join(root, "src"))

	buildPlan := fmt.Sprintf(`
cd %[1]s
/go/pkg/tool/linux_amd64/compile -o $WORK/b002/_pkg_.a -p example.com/a -buildid a ./a/a.go
cd $WORK/b001/
/go/pkg/tool/linux_amd64/cover -pkgcfg ./pkgcfg.txt -mode set -var goCover_1_ -outfilelist ./coveroutfiles.txt %[1]s/a/a.go
cd %[1]s
/go/pkg/tool/linux_amd64/compile -o $WORK/b001/_pkg_.a -p example.com/a -buildid b $WORK/b001/covervars.go $WORK/b001/a.cover.go
/go/pkg/tool/linux_amd64/compile -o $WORK/b003/_pkg_.a -p example.com/a -buildid c $WORK/b001/covervars.go $WORK/b001/a.cover.go
/go/pkg/tool/linux_amd64/compile -o $WORK/b004/_pkg_.a -p example.com/a -buildid d ./a/a.go
cd %[1]s/cg
/go/pkg/tool/linux_amd64/cgo -objdir $WORK/b010/ -importpath example.com/cg -- -I $WORK/b010/ cg.go
cd %[1]s
/go/pkg/tool/linux_amd64/compile -o $WORK/b010/_pkg_.a -p example.com/cg -buildid e $WORK/b010/cg.cgo1.go
/go/pkg/tool/linux_amd64/compile -o $WORK/b011/_pkg_.a -p example.com/cg -buildid f $WORK/b010/cg.cgo1.go
`, srcDir)

	exe, err := os.Executable()
	require.NoError(t, err)
	execCommandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHelperProcess$")
		cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "GO_HELPER_BUILD_PLAN="+buildPlan)
		return cmd
	}

	deps, err := findDeps(t.Context(), subcmdTest, []string{"-cover", "./a", "./b"}, true)
	require.NoError(t, err)
	require.Len(t, deps, 3)

	a := filepath.FromSlash(aSrc)
	assert.Equal(t, "example.com/a", deps[0].ImportPath)
	assert.Equal(t, []string{a}, deps[0].Sources)
	assert.Empty(t, deps[0].CgoFiles)
	assert.Equal(t, "example.com/a", deps[1].ImportPath)
	assert.Equal(t, []string{a}, deps[1].Sources)
	assert.Equal(t, map[string]string{a: "a.cover.go"}, deps[1].CgoFiles)
	assert.Equal(t, "example.com/cg", deps[2].ImportPath)
	assert.Equal(t, map[string]string{filepath.FromSlash(cgSrc): "cg.cgo1.go"}, deps[2].CgoFiles)
}

func TestFindDepsMapsCgoFilesNamedLikeCoverOutput(t *testing.T) {
	const cover = "/go/pkg/tool/linux_amd64/cover -pkgcfg ./pkgcfg.txt -mode set -var goCover_1_ " +
		"-outfilelist ./coveroutfiles.txt "
	const cgo = "/go/pkg/tool/linux_amd64/cgo -objdir $WORK/b140/ -importpath example.com/lib -- -I $WORK/b140/ "
	const compile = "/go/pkg/tool/linux_amd64/compile -o $WORK/b140/_pkg_.a -p example.com/lib -buildid a " +
		"$WORK/b140/_cgo_gotypes.go "
	tests := []struct {
		name    string
		sources []string
		flags   []string
		plan    string
		want    map[string]string
	}{
		{
			name:    "plain build",
			sources: []string{"foo.go", "foo.cover.go"},
			plan: `
cd %[1]s/lib
` + cgo + `./foo.cover.go ./foo.go
cd %[1]s
` + compile + `$WORK/b140/foo.cover.cgo1.go $WORK/b140/foo.cgo1.go $WORK/b140/_cgo_import.go
`,
			want: map[string]string{"foo.cover.go": "foo.cover.cgo1.go", "foo.go": "foo.cgo1.go"},
		},
		{
			name:    "cover build",
			sources: []string{"foo.go", "foo.cover.go"},
			flags:   []string{"-cover"},
			plan: `
cd $WORK/b140/
` + cover + `%[1]s/lib/foo.cover.go %[1]s/lib/foo.go
cd %[1]s/lib
` + cgo + `./$WORK/b140/foo.cover.cover.go ./$WORK/b140/foo.cover.go
cd %[1]s
` + compile + `$WORK/b140/foo.cover.cover.cgo1.go $WORK/b140/foo.cover.cgo1.go $WORK/b140/_cgo_import.go
`,
			want: map[string]string{"foo.cover.go": "foo.cover.cover.cgo1.go", "foo.go": "foo.cover.cgo1.go"},
		},
		{
			name:    "plain build without foo.go",
			sources: []string{"foo.cover.go"},
			plan: `
cd %[1]s/lib
` + cgo + `./foo.cover.go
cd %[1]s
` + compile + `$WORK/b140/foo.cover.cgo1.go $WORK/b140/_cgo_import.go
`,
			want: map[string]string{"foo.cover.go": "foo.cover.cgo1.go"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldExec := execCommandContext
			t.Cleanup(func() {
				execCommandContext = oldExec
			})
			root := t.TempDir()
			t.Setenv(util.EnvOtelcWorkDir, root)
			require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
			libDir := filepath.Join(root, "src", "lib")
			require.NoError(t, os.MkdirAll(libDir, 0o755))
			for _, name := range tt.sources {
				require.NoError(t, os.WriteFile(filepath.Join(libDir, name), []byte("package lib\n"), 0o644))
			}
			buildPlan := fmt.Sprintf(tt.plan, filepath.ToSlash(filepath.Join(root, "src")))

			exe, err := os.Executable()
			require.NoError(t, err)
			execCommandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
				cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHelperProcess$")
				cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "GO_HELPER_BUILD_PLAN="+buildPlan)
				return cmd
			}

			deps, err := findDeps(t.Context(), subcmdTest, append(tt.flags, "./lib"), true)
			require.NoError(t, err)
			require.Len(t, deps, 1)
			want := make(map[string]string, len(tt.want))
			for source, generated := range tt.want {
				want[filepath.Join(libDir, source)] = generated
			}
			assert.Equal(t, want, deps[0].CgoFiles)
			assert.ElementsMatch(t, slices.Collect(maps.Keys(want)), deps[0].Sources)
		})
	}
}

func TestFindDeps_MainPackageMatchingDirAndLibrary(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv("GOTOOLCHAIN", "local")

	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "app"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "lib"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, util.BuildTempDir), 0o755))
	t.Setenv(util.EnvOtelcWorkDir, root)

	require.NoError(t, os.WriteFile(
		filepath.Join(root, "go.mod"),
		[]byte("module example.com/repro\n\ngo 1.25.0\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "app", "main.go"),
		[]byte("package main\n\nfunc main() {}\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "lib", "lib.go"),
		[]byte("package lib\n\nfunc Hello() {}\n"),
		0o644,
	))

	appDeps, err := findDeps(t.Context(), subcmdBuild, []string{"-C", root, "./app"}, true)
	require.NoError(t, err)
	assert.NotEmpty(t, appDeps)

	libDeps, err := findDeps(t.Context(), subcmdBuild, []string{"-C", root, "./lib"}, true)
	require.NoError(t, err)
	var foundLib *Dependency
	for _, dep := range libDeps {
		if dep.ImportPath == "example.com/repro/lib" {
			foundLib = dep
			break
		}
	}
	require.NotNil(t, foundLib)
}

func TestFindDepsResolvesShortenedSources(t *testing.T) {
	const compile = "/go/pkg/tool/linux_amd64/compile -o $WORK/b002/_pkg_.a -p example.com/svc/lib -buildid a "
	tests := []struct {
		name      string
		files     []string
		plan      string
		want      []string
		wantCgoOf map[string]string
	}{
		{
			name:  "sibling directories",
			files: []string{"apiutil/lib.go", "api-lib/lib.go", "api.v2/lib.go", "api/sub/lib.go"},
			plan: `
cd %[1]s/api
` + compile + `.util/lib.go .-lib/lib.go ..v2/lib.go ./sub/lib.go
`,
			want: []string{"apiutil/lib.go", "api-lib/lib.go", "api.v2/lib.go", "api/sub/lib.go"},
		},
		{
			name:  "hidden directory with the shortened name",
			files: []string{"apiutil/lib.go", "api/.util/lib.go"},
			plan: `
cd %[1]s/api
` + compile + `.util/lib.go
`,
			want: []string{"apiutil/lib.go"},
		},
		{
			name:  "cgo package keeps its plain files",
			files: []string{"apicgo/c.go", "apicgo/plain.go"},
			plan: `
cd %[1]s/apicgo
/go/pkg/tool/linux_amd64/cgo -objdir $WORK/b002/ -importpath example.com/svc/lib -- -I $WORK/b002/ ./c.go
cd %[1]s/api
` + compile + `.cgo/plain.go $WORK/b002/_cgo_gotypes.go $WORK/b002/c.cgo1.go $WORK/b002/_cgo_import.go
`,
			want:      []string{"apicgo/plain.go", "apicgo/c.go"},
			wantCgoOf: map[string]string{"apicgo/c.go": "c.cgo1.go"},
		},
		{
			name:  "rebuilt file is missing",
			files: []string{"api/.util/lib.go"},
			plan: `
cd %[1]s/api
` + compile + `.util/lib.go .util/missing.go
`,
			want: []string{"api/.util/lib.go"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldExec := execCommandContext
			t.Cleanup(func() {
				execCommandContext = oldExec
			})
			root := t.TempDir()
			t.Setenv(util.EnvOtelcWorkDir, root)
			require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
			svcDir := filepath.Join(root, "svc")
			for _, name := range tt.files {
				path := filepath.Join(svcDir, name)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte("package lib\n"), 0o644))
			}
			buildPlan := fmt.Sprintf(tt.plan, filepath.ToSlash(svcDir))

			exe, err := os.Executable()
			require.NoError(t, err)
			execCommandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
				cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHelperProcess$")
				cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "GO_HELPER_BUILD_PLAN="+buildPlan)
				return cmd
			}

			deps, err := findDeps(t.Context(), subcmdBuild, []string{"."}, true)
			require.NoError(t, err)
			require.Len(t, deps, 1)
			want := make([]string, 0, len(tt.want))
			for _, name := range tt.want {
				want = append(want, filepath.Join(svcDir, name))
			}
			assert.Equal(t, want, deps[0].Sources)
			wantCgo := make(map[string]string, len(tt.wantCgoOf))
			for name, generated := range tt.wantCgoOf {
				wantCgo[filepath.Join(svcDir, name)] = generated
			}
			assert.Equal(t, wantCgo, deps[0].CgoFiles)
		})
	}
}

func TestExpandPlanPath(t *testing.T) {
	abs := filepath.ToSlash(filepath.Join(t.TempDir(), "x.go"))
	tests := []struct {
		name string
		dir  string
		path string
		want string
	}{
		{"file in the directory", "/svc/api", "./x.go", "/svc/api/x.go"},
		{"file in a subdirectory", "/svc/api", "./sub/x.go", "/svc/api/sub/x.go"},
		{"file in a hidden directory", "/svc/api", "./.util/x.go", "/svc/api/.util/x.go"},
		{"name continues with a letter", "/svc/api", ".util/x.go", "/svc/apiutil/x.go"},
		{"name continues with a dash", "/svc/app", ".-lib/x.go", "/svc/app-lib/x.go"},
		{"name continues with a dot", "/svc/api", "..v2/x.go", "/svc/api.v2/x.go"},
		{"name ends with a dot", "/svc/api", "../x.go", "/svc/api./x.go"},
		{"windows file in the directory", "C:/svc/api", "./x.go", "C:/svc/api/x.go"},
		{"windows sibling directory", "C:/svc/api", ".util/x.go", "C:/svc/apiutil/x.go"},
		{"windows drive root", "C:/", "./util/x.go", "C:/util/x.go"},
		{"generated file", "/svc/api", "$WORK/b001/x.cgo1.go", "/svc/api/$WORK/b001/x.cgo1.go"},
		{"no leading dot", "/svc/api", "sub/x.go", "/svc/api/sub/x.go"},
		{"absolute path", "/svc/api", abs, abs},
		{"no directory", "", ".util/x.go", ".util/x.go"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, filepath.ToSlash(expandPlanPath(tt.dir, tt.path)))
		})
	}
}

func TestParsePackageBanner(t *testing.T) {
	const apiPath = "example.com/app/cmd/api"
	tests := []struct {
		name     string
		previous string
		line     string
		want     string
		wantOK   bool
	}{
		{"package", "#", "# " + apiPath, apiPath, true},
		{"test variant", "#", "# " + apiPath + " [" + apiPath + ".test]", apiPath, true},
		{"test main", "#", "# " + apiPath + ".test", apiPath + ".test", true},
		{"file arguments", "#", "# command-line-arguments", "command-line-arguments", true},
		{"import config comment", "cat >$WORK/b001/importcfg << 'EOF' # internal", "# import config", "", false},
		{"banner border", "# " + apiPath, "#", "", false},
		{"command", "#", "cd /src", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parsePackageBanner(tt.previous, tt.line)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFindDepsRecordsMainImportPath(t *testing.T) {
	oldExec := execCommandContext
	t.Cleanup(func() {
		execCommandContext = oldExec
	})

	root := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, root)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	for _, rel := range []string{"api/main.go", "cgo/main.go", "cover/main.go", "lib/lib.go", "file/main.go"} {
		path := filepath.Join(root, "src", rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("package p\n"), 0o644))
	}

	const banner = "\n#\n# %s\n#\n\n"
	const importcfg = "cat >$WORK/b001/importcfg << 'EOF' # internal\n# import config\nEOF\n"
	src := filepath.ToSlash(filepath.Join(root, "src"))
	buildPlan := ".../compile -o /w/b000/_pkg_.a -p main -buildid x " + src + "/file/main.go\n" +
		fmt.Sprintf(banner, "example.com/app/lib") + importcfg +
		"cd " + src + "\n.../compile -o /w/b001/_pkg_.a -p example.com/app/lib -buildid x ./lib/lib.go\n" +
		fmt.Sprintf(banner, "example.com/app/api") + importcfg +
		"cd " + src + "\n.../compile -o /w/b002/_pkg_.a -p main -buildid x ./api/main.go\n" +
		fmt.Sprintf(banner, "example.com/app/cgo") + importcfg +
		"cd " + src + "/cgo\n.../cgo -objdir $WORK/b003/ -importpath example.com/app/cgo -- -I $WORK/b003/ main.go\n" +
		"cd " + src + "\n.../compile -o $WORK/b003/_pkg_.a -p main -buildid x $WORK/b003/main.cgo1.go\n" +
		fmt.Sprintf(banner, "example.com/app/cover") + importcfg +
		"cd $WORK/b004/\n.../cover -pkgcfg ./pkgcfg.txt -mode set -var goCover_1_ -outfilelist ./coveroutfiles.txt " +
		src + "/cover/main.go\n" +
		"cd " + src + "\n.../compile -o $WORK/b004/_pkg_.a -p main -buildid x $WORK/b004/main.cover.go\n" +
		fmt.Sprintf(banner, "example.com/app/lib.test") + importcfg +
		".../compile -o $WORK/b005/_pkg_.a -p main -buildid x $WORK/b005/_testmain.go\n"

	exe, err := os.Executable()
	require.NoError(t, err)
	execCommandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHelperProcess$")
		cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "GO_HELPER_BUILD_PLAN="+buildPlan)
		return cmd
	}

	deps, err := findDeps(t.Context(), subcmdTest, []string{"./..."}, true)
	require.NoError(t, err)

	got := make([]string, 0, len(deps))
	for _, dep := range deps {
		got = append(got, fmt.Sprintf("%s %q sources=%d", dep.ImportPath, dep.MainImportPath, len(dep.Sources)))
	}
	assert.Equal(t, []string{
		`main "" sources=1`,
		`example.com/app/lib "" sources=1`,
		`main "example.com/app/api" sources=1`,
		`main "example.com/app/cgo" sources=1`,
		`main "example.com/app/cover" sources=1`,
		`main "" sources=0`,
	}, got)
}
