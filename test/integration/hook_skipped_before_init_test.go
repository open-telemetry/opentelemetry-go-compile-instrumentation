//go:build integration

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package test

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
)

// TestHookSkippedBeforeInit covers the default gate and the per-rule opt-in
// (#1599). A hook called from init() is gated by default; only a rule that
// explicitly opts in runs before initialization finishes.
func TestHookSkippedBeforeInit(t *testing.T) {
	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	allowFalse, allowTrue := false, true
	for _, tt := range []struct {
		name           string
		allowPreInit   *bool
		mixedRules     bool
		wantHookCalls  int
		wantAfterCalls int
		wantOrdinary   int
		wantWarnings   int
	}{
		{name: "omitted defaults to gated", wantHookCalls: 1, wantAfterCalls: 1, wantWarnings: 1},
		{name: "explicit false stays gated", allowPreInit: &allowFalse, wantHookCalls: 1, wantAfterCalls: 1, wantWarnings: 1},
		{name: "true allows init-time call", allowPreInit: &allowTrue, wantHookCalls: 2, wantAfterCalls: 2},
		{
			name: "opt-in does not enable a second rule", allowPreInit: &allowTrue, mixedRules: true,
			wantHookCalls: 2, wantAfterCalls: 2, wantOrdinary: 1, wantWarnings: 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			moduleDir := t.TempDir()
			writeTestFile(t, moduleDir, "go.mod", fmt.Sprintf(`module example.com/otelc-initdone

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, strconv.Quote(filepath.ToSlash(filepath.Join(repoRoot, "pkg")))))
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

func After(ctx hook.HookContext, _ int) {
	_ = ctx
	fmt.Println("target after hook ran")
}

func Ordinary(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("ordinary hook ran")
}
`)
			allowPreInit := ""
			if tt.allowPreInit != nil {
				allowPreInit = fmt.Sprintf("        allow_pre_init: %t\n", *tt.allowPreInit)
			}
			mixedRule := ""
			if tt.mixedRules {
				mixedRule = "    - inject_hooks:\n        before: Ordinary\n        path: example.com/otelc-initdone/hooks\n"
			}
			writeTestFile(t, moduleDir, "rules.yml", fmt.Sprintf(`hook_target:
  target: main
  func: Target
  do:
    - inject_hooks:
        before: Before
        after: After
        path: example.com/otelc-initdone/hooks
%s%s`, allowPreInit, mixedRule))

			env := append(os.Environ(), "OTELC_RULES=rules.yml")
			output := runOtelcCommand(t, moduleDir, env, otelcPath, "go", "run", ".")

			require.Equal(t, tt.wantHookCalls, strings.Count(output, "target hook ran"), output)
			require.Equal(t, tt.wantAfterCalls, strings.Count(output, "target after hook ran"), output)
			require.Equal(t, tt.wantOrdinary, strings.Count(output, "ordinary hook ran"), output)
			require.Equal(t, tt.wantWarnings,
				strings.Count(output, "otelc: skipping hook call(s) before package initialization finished"), output)
		})
	}
}
