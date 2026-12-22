// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const coverHookedLibSource = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package lib

func Add(a, b int) int { return a + b }

func Sub(a, b int) int {
	if a > b {
		return a - b
	}
	return b - a
}
`

const coverHookedLibTest = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package lib

import "testing"

func sum() int { return Add(1, 2) }

func TestAdd(t *testing.T) {
	if sum() != 3 {
		t.Fatal("Add(1, 2) != 3")
	}
}
`

const coverHooksSource = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hooks

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func BeforeAdd(ctx hook.HookContext, a, b int) {
	_, _, _ = ctx, a, b
	fmt.Println("hook ran")
}

func BeforeSum(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("hook ran")
}
`

func writeCoverHookModule(t *testing.T, funcName, hookName string) string {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", fmt.Sprintf(`module example.com/otelc-cover-hooks

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, filepath.ToSlash(filepath.Join(repoRoot, "pkg"))))
	writeTestFile(t, moduleDir, filepath.Join("lib", "lib.go"), coverHookedLibSource)
	writeTestFile(t, moduleDir, filepath.Join("lib", "lib_test.go"), coverHookedLibTest)
	writeTestFile(t, moduleDir, filepath.Join("hooks", "hooks.go"), coverHooksSource)
	writeTestFile(t, moduleDir, "rules.yml", fmt.Sprintf(`hook_%[1]s:
  target: example.com/otelc-cover-hooks/lib
  where:
    func: %[1]s
  do:
    - inject_hooks:
        before: %[2]s
        path: example.com/otelc-cover-hooks/hooks
`, funcName, hookName))
	goOutput(t, moduleDir, "mod", "tidy")
	return moduleDir
}

func TestCoverTestAppliesHooks(t *testing.T) {
	t.Parallel()
	otelcPath := coverOtelcPath(t)
	moduleDir := writeCoverHookModule(t, "Add", "BeforeAdd")

	plainOutput := goOutput(t, moduleDir, "test", "-count=1", "-v", "-coverprofile=plain.out", "./lib")
	require.NotContains(t, plainOutput, "hook ran")

	env := append(os.Environ(), "OTELC_RULES=rules.yml")
	otelcOutput := runOtelcCommand(t, moduleDir, env, otelcPath,
		"go", "test", "-count=1", "-v", "-coverprofile=otelc.out", "./lib")

	require.Contains(t, otelcOutput, "hook ran")
	require.NotContains(t, otelcOutput, "no instrumentation will be applied")
	require.Equal(t, "25.0", requireMatch(t, coverPercent, plainOutput))
	require.Equal(t, requireMatch(t, coverPercent, plainOutput), requireMatch(t, coverPercent, otelcOutput))
	require.Equal(t,
		requireReadableProfile(t, moduleDir, "plain.out"),
		requireReadableProfile(t, moduleDir, "otelc.out"))
}

func TestCoverTestAppliesHooksToTestFunction(t *testing.T) {
	t.Parallel()
	otelcPath := coverOtelcPath(t)
	moduleDir := writeCoverHookModule(t, "sum", "BeforeSum")

	env := append(os.Environ(), "OTELC_RULES=rules.yml")
	output := runOtelcCommand(t, moduleDir, env, otelcPath,
		"go", "test", "-count=1", "-v", "-cover", "./lib")

	require.Contains(t, output, "hook ran")
	require.Contains(t, output, "--- PASS: TestAdd")
	require.Equal(t, "25.0", requireMatch(t, coverPercent, output))
}

func sourceDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestBuildLeavesSourceNamedLikeGeneratedFileUntouched(t *testing.T) {
	t.Parallel()
	otelcPath := coverOtelcPath(t)
	for _, name := range []string{"foo.cover.go", "foo.cgo1.go"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			moduleDir := writeCoverHookModule(t, "Add", "BeforeAdd")
			libDir := filepath.Join(moduleDir, "lib")
			require.NoError(t, os.Rename(filepath.Join(libDir, "lib.go"), filepath.Join(libDir, name)))
			before := sourceDirNames(t, libDir)

			env := append(os.Environ(), "OTELC_RULES=rules.yml")
			output := runOtelcCommand(t, moduleDir, env, otelcPath, "go", "test", "-count=1", "-v", "./lib")

			require.Contains(t, output, "hook ran")
			require.Equal(t, before, sourceDirNames(t, libDir))
			goOutput(t, moduleDir, "build", "./...")
			goOutput(t, moduleDir, "vet", "./lib")
		})
	}
}

const coverPkgAllHTTPApp = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
)

func main() {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.Header.Get("Traceparent") != "")
	}))
	defer s.Close()
	r, err := http.Get(s.URL)
	if err != nil {
		panic(err)
	}
	defer r.Body.Close()
	var traced bool
	if _, err := fmt.Fscan(r.Body, &traced); err != nil {
		panic(err)
	}
	fmt.Println("status", r.StatusCode, "traced", traced)
}
`

func TestCoverPkgAllBuildAppliesHTTPHooks(t *testing.T) {
	t.Parallel()
	otelcPath := coverOtelcPath(t)
	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", coverLibModule)
	writeTestFile(t, moduleDir, "main.go", coverPkgAllHTTPApp)

	app := filepath.Join(moduleDir, "app")
	if runtime.GOOS == "windows" {
		app += ".exe"
	}
	runOtelcCommand(t, moduleDir, os.Environ(), otelcPath,
		"go", "build", "-cover", "-coverpkg=all", "-o", app, ".")

	coverDir := filepath.Join(moduleDir, "cov")
	require.NoError(t, os.Mkdir(coverDir, 0o755))
	cmd := exec.CommandContext(t.Context(), app)
	cmd.Env = append(os.Environ(), "GOCOVERDIR="+coverDir)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), "status 200 traced true")
	require.True(t, slices.ContainsFunc(sourceDirNames(t, coverDir), func(name string) bool {
		return strings.HasPrefix(name, "covcounters.")
	}))
}
