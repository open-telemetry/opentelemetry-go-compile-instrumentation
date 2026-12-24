// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
	"go.opentelemetry.io/otelc/tool/util"
)

func TestChangeDirectoryFlag(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}

	t.Run("go build flag forms", func(t *testing.T) {
		t.Parallel()

		for _, tt := range []struct {
			name        string
			relativeDir bool
			relativeOut bool
			cArgs       func(dir string) []string
		}{
			{
				name:  "separate -C absolute",
				cArgs: func(dir string) []string { return []string{"-C", dir} },
			},
			{
				name:  "joined -C= absolute",
				cArgs: func(dir string) []string { return []string{"-C=" + dir} },
			},
			{
				name:        "separate --C relative with relative -o",
				relativeDir: true,
				relativeOut: true,
				cArgs:       func(dir string) []string { return []string{"--C", dir} },
			},
			{
				name:        "joined --C= relative",
				relativeDir: true,
				cArgs:       func(dir string) []string { return []string{"--C=" + dir} },
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				parentDir := t.TempDir()
				appDir := filepath.Join(parentDir, "submod")
				writeChdirTestModule(t, appDir)

				runDir := t.TempDir()
				cTarget := appDir
				if tt.relativeDir {
					runDir = parentDir
					cTarget = "submod"
				}

				binPath := filepath.Join(t.TempDir(), "app"+ext)
				outArg := binPath
				if tt.relativeOut {
					outArg = "./out" + ext
					binPath = filepath.Join(appDir, "out"+ext)
				}

				env := append(preparedBuildBaseEnvironment(), "GOWORK=off")
				args := append([]string{"go", "build"}, tt.cArgs(cTarget)...)
				args = append(args, "-o", outArg, ".")
				runOtelcCommand(t, runDir, env, otelcPath, args...)

				require.FileExists(t, binPath)
				assert.NoFileExists(t, filepath.Join(appDir, util.OtelcRuntimeFile))

				out, runErr := exec.CommandContext(t.Context(), binPath).CombinedOutput()
				require.NoError(t, runErr, "running built binary failed:\n%s", out)
				assert.Contains(t, string(out), "chdir-hooked")
				assert.Contains(t, string(out), "hello")
			})
		}
	})

	t.Run("go test with -C", func(t *testing.T) {
		t.Parallel()

		for _, tt := range []struct {
			name        string
			relativeDir bool
			cArgs       func(dir string) []string
		}{
			{
				name:  "separate -C absolute",
				cArgs: func(dir string) []string { return []string{"-C", dir} },
			},
			{
				name:        "joined -C= relative",
				relativeDir: true,
				cArgs:       func(dir string) []string { return []string{"-C=" + dir} },
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				parentDir := t.TempDir()
				appDir := filepath.Join(parentDir, "submod")
				writeChdirTestModule(t, appDir)

				runDir := t.TempDir()
				cTarget := appDir
				if tt.relativeDir {
					runDir = parentDir
					cTarget = "submod"
				}

				env := append(preparedBuildBaseEnvironment(), "GOWORK=off")
				args := append([]string{"go", "test"}, tt.cArgs(cTarget)...)
				args = append(args, "-count=1", "-v", "./...")
				output := runOtelcCommand(t, runDir, env, otelcPath, args...)

				assert.Contains(t, output, "chdir-hooked")
				assert.Contains(t, output, "PASS")
				assert.NoFileExists(t, filepath.Join(appDir, util.OtelcRuntimeFile))
			})
		}
	})

	t.Run("go run with -C", func(t *testing.T) {
		t.Parallel()

		parentDir := t.TempDir()
		appDir := filepath.Join(parentDir, "submod")
		writeChdirTestModule(t, appDir)

		env := append(preparedBuildBaseEnvironment(), "GOWORK=off")
		output := runOtelcCommand(t, parentDir, env, otelcPath, "go", "run", "-C", "submod", ".")

		assert.Contains(t, output, "chdir-hooked")
		assert.Contains(t, output, "hello")
		assert.NoFileExists(t, filepath.Join(appDir, util.OtelcRuntimeFile))
	})

	t.Run("go run with -C, relative -modfile, and program args", func(t *testing.T) {
		t.Parallel()

		parentDir := t.TempDir()
		appDir := filepath.Join(parentDir, "submod")
		writeChdirTestModule(t, appDir)

		goMod, readErr := os.ReadFile(filepath.Join(appDir, "go.mod"))
		require.NoError(t, readErr)
		altModPath := filepath.Join(appDir, "alt.mod")
		require.NoError(t, os.WriteFile(altModPath, goMod, 0o644))

		env := append(preparedBuildBaseEnvironment(), "GOWORK=off")
		output := runOtelcCommand(
			t, parentDir, env, otelcPath,
			"go", "run", "-C", "submod", "-modfile=alt.mod", ".", "-C", "other",
		)

		assert.Contains(t, output, "chdir-hooked")
		assert.Contains(t, output, "hello")
		assert.Contains(t, output, `args=["-C" "other"]`)
		assert.NoFileExists(t, filepath.Join(appDir, util.OtelcRuntimeFile))

		altModAfter, readErr := os.ReadFile(altModPath)
		require.NoError(t, readErr)
		assert.Equal(t, string(goMod), string(altModAfter), "alt.mod must be restored after build")
	})

	t.Run("go install with -C", func(t *testing.T) {
		t.Parallel()

		parentDir := t.TempDir()
		appDir := filepath.Join(parentDir, "submod")
		writeChdirTestModule(t, appDir)

		goBin := t.TempDir()
		env := append(preparedBuildBaseEnvironment(), "GOWORK=off", "GOBIN="+goBin)
		runOtelcCommand(t, parentDir, env, otelcPath, "go", "install", "-C", "submod", ".")

		installed := filepath.Join(goBin, "otelc-chdir-app"+ext)
		require.FileExists(t, installed)

		out, runErr := exec.CommandContext(t.Context(), installed).CombinedOutput()
		require.NoError(t, runErr, "running installed binary failed:\n%s", out)
		assert.Contains(t, string(out), "chdir-hooked")
		assert.Contains(t, string(out), "hello")
		assert.NoFileExists(t, filepath.Join(appDir, util.OtelcRuntimeFile))
	})

	t.Run("otelc setup with -C", func(t *testing.T) {
		t.Parallel()

		parentDir := t.TempDir()
		appDir := filepath.Join(parentDir, "submod")
		writeChdirTestModule(t, appDir)

		baseEnv := append(preparedBuildBaseEnvironment(), "GOWORK=off", util.EnvOtelcWorkDir+"="+parentDir)
		t.Cleanup(func() {
			cmd := exec.Command(otelcPath, "cleanup")
			cmd.Dir = parentDir
			cmd.Env = baseEnv
			if out, cleanErr := cmd.CombinedOutput(); cleanErr != nil {
				t.Errorf("otelc cleanup failed: %v\n%s", cleanErr, out)
			}
		})
		runOtelcCommand(t, parentDir, baseEnv, otelcPath, "setup", "-C", "submod", ".")

		binPath := filepath.Join(t.TempDir(), "setup-app"+ext)
		goFlags := strconv.Quote("-toolexec=" + otelcPath + " toolexec")
		buildCmd := exec.CommandContext(t.Context(), "go", "build", "-C", "submod", "-o", binPath, ".")
		buildCmd.Dir = parentDir
		buildCmd.Env = slices.Concat(baseEnv, []string{"GOFLAGS=" + goFlags})
		buildOut, buildErr := buildCmd.CombinedOutput()
		require.NoError(t, buildErr, "go build -C after otelc setup -C failed:\n%s", buildOut)

		out, runErr := exec.CommandContext(t.Context(), binPath).CombinedOutput()
		require.NoError(t, runErr, "running setup-built binary failed:\n%s", out)
		assert.Contains(t, string(out), "chdir-hooked")
		assert.Contains(t, string(out), "hello")
	})
}

func writeChdirTestModule(t *testing.T, moduleDir string) {
	t.Helper()
	writeTestFile(t, moduleDir, "go.mod", `module example.com/otelc-chdir-app

go 1.25.0

require example.com/otelc-chdir-app/hooks v0.0.0-00010101000000-000000000000

replace example.com/otelc-chdir-app/hooks => ./hooks
`)
	writeTestFile(t, moduleDir, "otel.instrumentation.go", `//go:build tools

package tools

import _ "example.com/otelc-chdir-app/hooks"
`)
	writeTestFile(t, moduleDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"

	"example.com/otelc-chdir-app/greet"
)

func main() {
	fmt.Println(greet.Greet())
	if len(os.Args) > 1 {
		fmt.Printf("args=%q\n", os.Args[1:])
	}
}
`)
	writeTestFile(t, moduleDir, filepath.Join("greet", "greet.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package greet

var HookHit bool

func Greet() string { return "hello" }
`)
	writeTestFile(t, moduleDir, filepath.Join("greet", "greet_test.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package greet

import "testing"

func TestGreetInstrumented(t *testing.T) {
	if got := Greet(); got != "hello" {
		t.Fatalf("Greet() = %q, want %q", got, "hello")
	}
	if !HookHit {
		t.Fatal("expected instrumentation hook to run during go test -C")
	}
}
`)
	writeTestFile(
		t,
		moduleDir,
		filepath.Join("hooks", "go.mod"),
		"module example.com/otelc-chdir-app/hooks\n\ngo 1.25.0\n",
	)
	writeTestFile(t, moduleDir, filepath.Join("hooks", "hooks.go"), "package hooks\n")
	writeTestFile(t, moduleDir, filepath.Join("hooks", "otelc.yaml"), `version: "v1.0.0"

hook_greet:
  target: example.com/otelc-chdir-app/greet
  where:
    func: Greet
  do:
    - inject_code:
        raw: |
          HookHit = true
          println("chdir-hooked")
`)

	goModBefore, err := os.ReadFile(filepath.Join(moduleDir, "go.mod"))
	require.NoError(t, err)
	t.Cleanup(func() {
		goModAfter, readErr := os.ReadFile(filepath.Join(moduleDir, "go.mod"))
		require.NoError(t, readErr)
		assert.Equal(t, string(goModBefore), string(goModAfter), "go.mod must be restored after build")
	})
}
