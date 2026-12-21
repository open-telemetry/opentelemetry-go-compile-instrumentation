// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
	dep, err := findGoSources(context.Background(), args, "", map[string]string{})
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
			dep, err := findGoSources(context.Background(), tt.args, "", map[string]string{})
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
