// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
	"go.opentelemetry.io/otelc/tool/util"
)

// TestGcflagsBuildLinks builds an instrumented application with -gcflags.
// otelc adds an import to main that main did not have, and toolexec resolves
// it with a nested `go list -export`. When that build compiles the import with
// other compiler flags than the outer build, the link fails with "fingerprint
// mismatch". The nested build must apply a patterned value such as the
// debugger's all=-N -l, and must not apply an unpatterned value, from the
// command line or from GOFLAGS: that one is meant for the build's own targets.
func TestGcflagsBuildLinks(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	moduleDir := copyTestApp(t, "gcflags")

	tests := []struct {
		name    string
		args    []string
		goflags string
		// recorded is how `go version -m` reports the flag in the binary.
		recorded string
	}{
		{name: "debugger", args: []string{"-gcflags=all=-N -l"}, recorded: `-gcflags="all=-N -l"`},
		{name: "unpatterned_cli", args: []string{"-gcflags=-N -l"}, recorded: `-gcflags="-N -l"`},
		{name: "unpatterned_goflags", goflags: "-gcflags=-l", recorded: "-gcflags=-l"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := append(os.Environ(), "GOFLAGS="+tt.goflags)
			binary := filepath.Join(moduleDir, tt.name)
			if util.IsWindows() {
				binary += ".exe"
			}
			args := append([]string{"go", "build", "-o", binary}, tt.args...)
			runOtelcCommand(t, moduleDir, env, otelcPath, append(args, ".")...)

			symbols := goOutput(t, moduleDir, "tool", "nm", binary)
			require.Contains(t, symbols, "go.opentelemetry.io/otelc/test/apps/gcflags/hooks.Before", "hook was not linked")
			buildInfo := goOutput(t, moduleDir, "version", "-m", binary)
			require.Contains(t, buildInfo, tt.recorded, "the binary was not built with the requested flags")

			run := exec.CommandContext(t.Context(), binary)
			run.Dir = moduleDir
			out, runErr := run.CombinedOutput()
			require.NoError(t, runErr, string(out))
			require.Contains(t, string(out), "hook called")
			require.Contains(t, string(out), "target called")
		})
	}
}
