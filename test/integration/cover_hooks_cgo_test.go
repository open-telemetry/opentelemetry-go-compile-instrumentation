// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration && cgo

package test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const coverHookedCgoSource = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package lib

/*
static int base(void) { return 0; }
*/
import "C"

func Add(a, b int) int { return int(C.base()) + a + b }
`

func TestCoverTestAppliesHooksInCgoPackage(t *testing.T) {
	t.Parallel()
	otelcPath := coverOtelcPath(t)
	moduleDir := writeCoverHookModule(t, "Add", "BeforeAdd")
	require.NoError(t, os.Remove(filepath.Join(moduleDir, "lib", "lib.go")))
	writeTestFile(t, moduleDir, filepath.Join("lib", "cgo.go"), coverHookedCgoSource)

	plainOutput := goOutput(t, moduleDir, "test", "-count=1", "-v", "-cover", "./lib")
	env := append(os.Environ(), "OTELC_RULES=rules.yml")
	otelcOutput := runOtelcCommand(t, moduleDir, env, otelcPath,
		"go", "test", "-count=1", "-v", "-cover", "./lib")

	require.NotContains(t, plainOutput, "hook ran")
	require.Contains(t, otelcOutput, "hook ran")
	require.Equal(t, requireMatch(t, coverPercent, plainOutput), requireMatch(t, coverPercent, otelcOutput))
}

func TestBuildAppliesHooksToCgoSourceNamedLikeCoverFile(t *testing.T) {
	t.Parallel()
	otelcPath := coverOtelcPath(t)
	moduleDir := writeCoverHookModule(t, "Add", "BeforeAdd")
	require.NoError(t, os.Remove(filepath.Join(moduleDir, "lib", "lib.go")))
	writeTestFile(t, moduleDir, filepath.Join("lib", "foo.cover.go"), coverHookedCgoSource)

	env := append(os.Environ(), "OTELC_RULES=rules.yml")
	output := runOtelcCommand(t, moduleDir, env, otelcPath, "go", "test", "-count=1", "-v", "./lib")

	require.Contains(t, output, "hook ran")
	require.Contains(t, output, "--- PASS: TestAdd")
	require.NotContains(t, output, "no instrumentation will be applied")
}

const coverHookedCgoMulSource = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package lib

/*
static int one(void) { return 1; }
*/
import "C"

func Mul(a, b int) int { return int(C.one()) * a * b }
`

const coverHookedCgoMulTest = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package lib

import "testing"

func TestMul(t *testing.T) {
	if Mul(2, 3) != 6 {
		t.Fatal("Mul(2, 3) != 6")
	}
}
`

const coverMulHookSource = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hooks

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func BeforeMul(ctx hook.HookContext, a, b int) {
	_, _, _ = ctx, a, b
	fmt.Println("mul hook ran")
}
`

const coverMulRule = `hook_Mul:
  target: example.com/otelc-cover-hooks/lib
  where:
    func: Mul
  do:
    - inject_hooks:
        before: BeforeMul
        path: example.com/otelc-cover-hooks/hooks
`

func TestAppliesHooksToCgoSourcesNamedFooAndFooCover(t *testing.T) {
	t.Parallel()
	otelcPath := coverOtelcPath(t)
	for _, flags := range [][]string{nil, {"-cover"}} {
		t.Run(strings.Join(append([]string{"build"}, flags...), " "), func(t *testing.T) {
			t.Parallel()
			moduleDir := writeCoverHookModule(t, "Add", "BeforeAdd")
			require.NoError(t, os.Remove(filepath.Join(moduleDir, "lib", "lib.go")))
			writeTestFile(t, moduleDir, filepath.Join("lib", "foo.go"), coverHookedCgoSource)
			writeTestFile(t, moduleDir, filepath.Join("lib", "foo.cover.go"), coverHookedCgoMulSource)
			writeTestFile(t, moduleDir, filepath.Join("lib", "mul_test.go"), coverHookedCgoMulTest)
			writeTestFile(t, moduleDir, filepath.Join("hooks", "mul.go"), coverMulHookSource)
			rules, err := os.ReadFile(filepath.Join(moduleDir, "rules.yml"))
			require.NoError(t, err)
			writeTestFile(t, moduleDir, "rules.yml", string(rules)+coverMulRule)

			env := append(os.Environ(), "OTELC_RULES=rules.yml")
			args := append([]string{"go", "test", "-count=1", "-v"}, append(flags, "./lib")...)
			output := runOtelcCommand(t, moduleDir, env, otelcPath, args...)

			require.Contains(t, output, "mul hook ran")
			require.Equal(t, 2, strings.Count(output, "hook ran"), output)
			require.Contains(t, output, "--- PASS: TestAdd")
			require.Contains(t, output, "--- PASS: TestMul")
		})
	}
}
