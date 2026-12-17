//go:build integration

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
)

func TestBeforeHookReplacesCall(t *testing.T) {
	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", fmt.Sprintf(`module example.com/otelc-replace-call

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, filepath.ToSlash(filepath.Join(repoRoot, "pkg"))))
	writeTestFile(t, moduleDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import "fmt"

func WithAfter() (int, error) { return 42, nil }

func BeforeOnly() (n int, err error) { return 42, nil }

func InHelper() int { return 42 }

func Generic[T any](v T) (T, int) { return v, 42 }

func AnyResult() any { return 42 }

func main() {
	fmt.Println(WithAfter())
	fmt.Println(BeforeOnly())
	fmt.Println(InHelper())
	fmt.Println(Generic("v"))
	fmt.Println(AnyResult())
}
`)
	writeTestFile(t, moduleDir, filepath.Join("hooks", "hooks.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hooks

import (
	"errors"
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func Before(ctx hook.HookContext) {
	ctx.SetSkipCall(true)
	ctx.SetReturnVal(0, 7)
	ctx.SetReturnVal(1, errors.New("replaced"))
}

func After(ctx hook.HookContext, n int, err error) { fmt.Println("after hook got", n, err) }

func BeforeInHelper(ctx hook.HookContext) { replace(ctx) }

func replace(ctx hook.HookContext) {
	ctx.SetSkipCall(true)
	ctx.SetReturnVal(0, 7)
}

func BeforeAny(ctx hook.HookContext) {
	ctx.SetSkipCall(true)
	ctx.SetReturnVal(0, "replaced any")
}

func BeforeGeneric(ctx hook.HookContext, v any) {
	ctx.SetSkipCall(true)
	ctx.SetReturnVal(1, 7)
}
`)
	writeTestFile(t, moduleDir, "rules.yml", `with_after:
  target: main
  where:
    func: WithAfter
  do:
    - inject_hooks:
        before: Before
        after: After
        path: example.com/otelc-replace-call/hooks
before_only:
  target: main
  where:
    func: BeforeOnly
  do:
    - inject_hooks:
        before: Before
        path: example.com/otelc-replace-call/hooks
in_helper:
  target: main
  where:
    func: InHelper
  do:
    - inject_hooks:
        before: BeforeInHelper
        path: example.com/otelc-replace-call/hooks
generic:
  target: main
  where:
    func: Generic
  do:
    - inject_hooks:
        before: BeforeGeneric
        path: example.com/otelc-replace-call/hooks
any_result:
  target: main
  where:
    func: AnyResult
  do:
    - inject_hooks:
        before: BeforeAny
        path: example.com/otelc-replace-call/hooks
`)

	env := append(os.Environ(), "OTELC_RULES=rules.yml")
	output := runOtelcCommand(t, moduleDir, env, otelcPath, "go", "run", ".")
	require.Contains(t, output, "after hook got 7 replaced\n7 replaced\n7 replaced\n7\n 7\nreplaced any\n")
}
