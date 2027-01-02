//go:build integration

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
	"go.opentelemetry.io/otelc/tool/util"
)

// TestHookPanicPrintsStackTrace verifies that recovered panics in before and
// after hooks print a stack trace across main, library, and stdlib target
// packages (issue #2032).
func TestHookPanicPrintsStackTrace(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", fmt.Sprintf(`module example.com/otelc-panic-stack

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, filepath.ToSlash(filepath.Join(repoRoot, "pkg"))))

	writeTestFile(t, moduleDir, filepath.Join("dep", "dep.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package dep

func Work() string {
	return "dep-ok"
}
`)

	writeTestFile(t, moduleDir, filepath.Join("hooks", "hooks.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hooks

import (
	"go.opentelemetry.io/otelc/pkg/hook"
)

func BeforeMain(ctx hook.HookContext) {
	_ = ctx
	panic("main-hook-boom")
}

func AfterDep(ctx hook.HookContext, _ string) {
	_ = ctx
	panic("dep-hook-boom")
}

func BeforeNewRequest(ctx hook.HookContext, method, rawURL string, body any) {
	_ = ctx
	_ = method
	_ = rawURL
	_ = body
	panic("stdlib-hook-boom")
}
`)

	writeTestFile(t, moduleDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/http"

	"example.com/otelc-panic-stack/dep"
)

func LocalWork() string {
	return "main-ok"
}

func main() {
	fmt.Println("local:", LocalWork())
	fmt.Println("dep:", dep.Work())
	req, err := http.NewRequest(http.MethodGet, "http://example.com", nil)
	if err != nil {
		panic(err)
	}
	fmt.Println("http:", req.Method)
}
`)

	writeTestFile(t, moduleDir, "rules.yml", `hook_main:
  target: main
  where:
    func: LocalWork
  do:
    - inject_hooks:
        before: BeforeMain
        path: example.com/otelc-panic-stack/hooks

hook_dep:
  target: example.com/otelc-panic-stack/dep
  where:
    func: Work
  do:
    - inject_hooks:
        after: AfterDep
        path: example.com/otelc-panic-stack/hooks

hook_http:
  target: net/http
  where:
    func: NewRequest
  do:
    - inject_hooks:
        before: BeforeNewRequest
        path: example.com/otelc-panic-stack/hooks
`)

	env := append(os.Environ(), "OTELC_RULES=rules.yml")
	bin := filepath.Join(t.TempDir(), "app")
	if util.IsWindows() {
		bin += ".exe"
	}
	runOtelcCommand(t, moduleDir, env, otelcPath, "go", "build", "-o", bin, ".")

	rawOut, err := exec.CommandContext(t.Context(), bin).CombinedOutput()
	require.NoError(t, err, "running %s:\n%s", bin, rawOut)
	out := string(rawOut)

	// Target functions must still complete after recovered hook panics.
	require.Contains(t, out, "local: main-ok")
	require.Contains(t, out, "dep: dep-ok")
	require.Contains(t, out, "http: GET")

	// Each recovered hook panic must print its message and a real stack trace.
	for _, want := range []string{
		"failed to exec Before hook BeforeMain",
		"main-hook-boom",
		"example.com/otelc-panic-stack/hooks.BeforeMain(",
		"failed to exec After hook AfterDep",
		"dep-hook-boom",
		"example.com/otelc-panic-stack/hooks.AfterDep(",
		"failed to exec Before hook BeforeNewRequest",
		"stdlib-hook-boom",
		"example.com/otelc-panic-stack/hooks.BeforeNewRequest(",
		"runtime/debug.Stack()",
	} {
		require.Contains(t, out, want)
	}
}
