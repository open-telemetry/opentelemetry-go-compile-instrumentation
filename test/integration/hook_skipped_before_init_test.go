//go:build integration

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
)

// TestHookSkippedBeforeInit covers the global init-done gate (#1599): a hook
// called from another package's init(), before every package's init
// functions (including main's) have finished, must not run, so it cannot
// observe state its own package has not set up yet. The same target called
// again from main(), after initialization has finished, must run normally,
// and the first skip must print exactly one bounded warning.
func TestHookSkippedBeforeInit(t *testing.T) {
	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", fmt.Sprintf(`module example.com/otelc-initdone

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, filepath.ToSlash(filepath.Join(repoRoot, "pkg"))))
	writeTestFile(t, moduleDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

func Target() int { return 42 }

func main() { Target() }
`)
	writeTestFile(t, moduleDir, "other.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

func init() { Target() }
`)
	writeTestFile(t, moduleDir, filepath.Join("hooks", "hooks.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hooks

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func Before(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("target hook ran")
}
`)
	writeTestFile(t, moduleDir, "rules.yml", `hook_target:
  target: main
  func: Target
  do:
    - inject_hooks:
        before: Before
        path: example.com/otelc-initdone/hooks
`)

	env := append(os.Environ(), "OTELC_RULES=rules.yml")
	output := runOtelcCommand(t, moduleDir, env, otelcPath, "go", "run", ".")

	require.Equal(
		t, 1, strings.Count(output, "target hook ran"), output,
		"the hook must run for the main() call only, not the init() call before it",
	)
	require.Equal(
		t, 1, strings.Count(output, "otelc: skipping hook call(s) before package initialization finished"), output,
		"the init()-time skip must print exactly one bounded warning",
	)
}
