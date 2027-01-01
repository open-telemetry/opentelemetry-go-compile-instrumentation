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

// TestGenericFuncBlankTypeParams verifies end-to-end that hooking generic
// functions with blank type parameters (such as func First[T any, _ comparable]
// and func IgnoreAll[_, _ any]) compiles cleanly and fires before/after hooks.
func TestGenericFuncBlankTypeParams(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", fmt.Sprintf(`module example.com/otelc-generic-blank

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, filepath.ToSlash(filepath.Join(repoRoot, "pkg"))))

	writeTestFile(t, moduleDir, filepath.Join("gen", "gen.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package gen

func First[T any, _ comparable](x T) T {
	return x
}

func IgnoreAll[_, _ any](v int) int {
	return v + 1
}
`)

	writeTestFile(t, moduleDir, filepath.Join("hooks", "hooks.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hooks

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func BeforeFirst(ctx hook.HookContext, x any) {
	_ = ctx
	fmt.Printf("before First x=%v\n", x)
}

func AfterFirst(ctx hook.HookContext, ret any) {
	_ = ctx
	fmt.Printf("after First ret=%v\n", ret)
}

func BeforeIgnoreAll(ctx hook.HookContext, v int) {
	_ = ctx
	fmt.Printf("before IgnoreAll v=%d\n", v)
}

func AfterIgnoreAll(ctx hook.HookContext, ret int) {
	_ = ctx
	fmt.Printf("after IgnoreAll ret=%d\n", ret)
}
`)

	writeTestFile(t, moduleDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"example.com/otelc-generic-blank/gen"
)

func main() {
	fmt.Println("first:", gen.First[string, int]("hello"))
	fmt.Println("ignore:", gen.IgnoreAll[int, string](41))
}
`)

	writeTestFile(t, moduleDir, "rules.yml", `hook_first:
  target: example.com/otelc-generic-blank/gen
  where:
    func: First
  do:
    - inject_hooks:
        before: BeforeFirst
        after: AfterFirst
        path: example.com/otelc-generic-blank/hooks

hook_ignore_all:
  target: example.com/otelc-generic-blank/gen
  where:
    func: IgnoreAll
  do:
    - inject_hooks:
        before: BeforeIgnoreAll
        after: AfterIgnoreAll
        path: example.com/otelc-generic-blank/hooks
`)

	env := append(os.Environ(), "OTELC_RULES=rules.yml")
	bin := filepath.Join(t.TempDir(), "app")
	if util.IsWindows() {
		bin += ".exe"
	}
	runOtelcCommand(t, moduleDir, env, otelcPath, "go", "build", "-o", bin, ".")

	out, err := exec.CommandContext(t.Context(), bin).CombinedOutput()
	require.NoError(t, err, "running %s:\n%s", bin, out)
	text := string(out)
	require.Contains(t, text, "before First x=hello")
	require.Contains(t, text, "after First ret=hello")
	require.Contains(t, text, "first: hello")
	require.Contains(t, text, "before IgnoreAll v=41")
	require.Contains(t, text, "after IgnoreAll ret=42")
	require.Contains(t, text, "ignore: 42")
}
