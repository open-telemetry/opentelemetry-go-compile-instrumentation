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

func TestHookContextInterfaceSlots(t *testing.T) {
	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", fmt.Sprintf(`module example.com/otelc-interface-slots

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, filepath.ToSlash(filepath.Join(repoRoot, "pkg"))))
	writeTestFile(t, moduleDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import "fmt"

func Echo(v any) interface{} {
	fmt.Println("target got", v)
	return v
}

func Clear(v any) any { return v }

func main() {
	fmt.Println("caller got", Echo(1))
	fmt.Println("caller got", Clear(1))
}
`)
	writeTestFile(t, moduleDir, filepath.Join("hooks", "hooks.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hooks

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func BeforeEcho(ctx hook.HookContext, v any) {
	fmt.Println("param", ctx.GetParam(0))
	ctx.SetParam(0, 2)
}

func AfterEcho(ctx hook.HookContext, ret any) {
	fmt.Println("return value", ctx.GetReturnVal(0))
	ctx.SetReturnVal(0, 3)
}

func AfterClear(ctx hook.HookContext, ret any) {
	ctx.SetReturnVal(0, nil)
}
`)
	writeTestFile(t, moduleDir, "rules.yml", `hook_echo:
  target: main
  where:
    func: Echo
  do:
    - inject_hooks:
        before: BeforeEcho
        after: AfterEcho
        path: example.com/otelc-interface-slots/hooks
hook_clear:
  target: main
  where:
    func: Clear
  do:
    - inject_hooks:
        after: AfterClear
        path: example.com/otelc-interface-slots/hooks
`)

	env := append(os.Environ(), "OTELC_RULES=rules.yml")
	output := runOtelcCommand(t, moduleDir, env, otelcPath, "go", "run", ".")
	require.Contains(t, output, "param 1\ntarget got 2\nreturn value 2\ncaller got 3\ncaller got <nil>\n")
}
