//go:build integration

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package test

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
)

const buildPlanPrefixHeader = "// Copyright The OpenTelemetry Authors\n// SPDX-License-Identifier: Apache-2.0\n\n"

func writeBuildPlanPrefixModule(t *testing.T, dir, modulePath, libPath, extraGoMod string) {
	t.Helper()
	pkgDir, err := filepath.Abs(filepath.Join("..", "..", "pkg"))
	require.NoError(t, err)
	writeTestFile(t, dir, "go.mod", fmt.Sprintf(`module %s

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
%s`, modulePath, filepath.ToSlash(pkgDir), extraGoMod))
	writeTestFile(t, dir, filepath.Join("hooks", "hooks.go"), buildPlanPrefixHeader+`package hooks

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func Before(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("greeting hook ran")
}
`)
	writeTestFile(t, dir, "rules.yml", fmt.Sprintf(`hook_greeting:
  target: %s
  where:
    func: Greeting
  do:
    - inject_hooks:
        before: Before
        path: %s/hooks
`, libPath, modulePath))
}

func writeBuildPlanPrefixMain(t *testing.T, dir, libPath string) {
	t.Helper()
	writeTestFile(t, dir, "main.go", fmt.Sprintf(buildPlanPrefixHeader+`package main

import (
	"fmt"

	lib "%s"
)

func main() { fmt.Println(lib.Greeting()) }
`, libPath))
}

func writeBuildPlanPrefixLib(t *testing.T, dir string) {
	t.Helper()
	writeTestFile(t, dir, "lib.go", buildPlanPrefixHeader+`package lib

func Greeting() string { return "hello" }
`)
}

func writeBuildPlanPrefixService(t *testing.T, root string) string {
	t.Helper()
	svcDir := filepath.Join(root, "svc")
	writeBuildPlanPrefixModule(t, svcDir, "example.com/svc", "example.com/svc/apiutil", "")
	writeBuildPlanPrefixMain(t, filepath.Join(svcDir, "api"), "example.com/svc/apiutil")
	writeBuildPlanPrefixLib(t, filepath.Join(svcDir, "apiutil"))
	return svcDir
}

func writeBuildPlanPrefixSibling(t *testing.T, root, extraGoMod string) string {
	t.Helper()
	appDir := filepath.Join(root, "app")
	writeBuildPlanPrefixModule(t, appDir, "example.com/app", "example.com/lib", extraGoMod)
	writeBuildPlanPrefixMain(t, appDir, "example.com/lib")
	libDir := filepath.Join(root, "app-lib")
	writeTestFile(t, libDir, "go.mod", "module example.com/lib\n\ngo 1.25.0\n")
	writeBuildPlanPrefixLib(t, libDir)
	return appDir
}

func requireBuildPlanPrefixHook(t *testing.T, moduleDir, buildDir, target string, extraEnv ...string) {
	t.Helper()
	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)
	env := append(preparedBuildBaseEnvironment(), "OTELC_RULES="+filepath.Join(moduleDir, "rules.yml"))
	env = append(env, extraEnv...)
	binary := appBinary(t.TempDir())
	runOtelcCommand(t, buildDir, env, otelcPath, "go", "build", "-o", binary, target)
	output := runOtelcCommand(t, buildDir, env, binary)
	assert.Contains(t, output, "hello")
	assert.Contains(t, output, "greeting hook ran", "built %s from %s", target, buildDir)
}

func TestBuildPlanPrefixSingleModule(t *testing.T) {
	t.Parallel()
	svcDir := writeBuildPlanPrefixService(t, t.TempDir())
	requireBuildPlanPrefixHook(t, svcDir, filepath.Join(svcDir, "api"), ".", "GOWORK=off")
}

func TestBuildPlanPrefixReplacedSibling(t *testing.T) {
	t.Parallel()
	appDir := writeBuildPlanPrefixSibling(t, t.TempDir(), `
require example.com/lib v0.0.0

replace example.com/lib => ../app-lib
`)
	requireBuildPlanPrefixHook(t, appDir, appDir, ".", "GOWORK=off")
}

func TestBuildPlanPrefixWorkspaceSibling(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	appDir := writeBuildPlanPrefixSibling(t, root, "")
	writeTestFile(t, root, "go.work", "go 1.25.0\n\nuse (\n\t./app\n\t./app-lib\n)\n")
	requireBuildPlanPrefixHook(t, appDir, appDir, ".")
}

func TestBuildPlanPrefixSharedCache(t *testing.T) {
	t.Parallel()
	svcDir := writeBuildPlanPrefixService(t, t.TempDir())
	env := []string{"GOWORK=off", "GOCACHE=" + t.TempDir()}
	requireBuildPlanPrefixHook(t, svcDir, filepath.Join(svcDir, "api"), ".", env...)
	requireBuildPlanPrefixHook(t, svcDir, svcDir, "./api", env...)
}
