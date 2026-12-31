// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
	"go.opentelemetry.io/otelc/tool/util"
)

func buildWithOtelc(t *testing.T, moduleDir string, otelcFlags, buildFlags []string) string {
	t.Helper()
	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)
	binary := filepath.Join(moduleDir, "app")
	if util.IsWindows() {
		binary += ".exe"
	}
	args := append(append(otelcFlags, "go", "build", "-o", binary), buildFlags...)
	runOtelcCommand(t, moduleDir, os.Environ(), otelcPath, append(args, ".")...)
	return binary
}

func runBinary(t *testing.T, binary string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), binary, args...).CombinedOutput()
	require.NoError(t, err, string(out))
	return string(out)
}

func TestTypedHookContextSemantics(t *testing.T) {
	t.Parallel()

	moduleDir := copyTestApp(t, "typedcontext")
	output := runBinary(t, buildWithOtelc(t, moduleDir, nil, nil))
	for _, want := range []string{
		"PanicAfterSetParam: 42",
		"ReassignParam: 70",
		"SetResult: 99 <nil>",
		"SkipSetResult: 5",
		"Recurse: 30",
		"HelperInlined: 11",
		"HelperNoinline: 12",
		"PanicTarget after hook ran",
		"PanicTarget recovered: target panic",
		"AfterOnlyName: main.AfterOnlyName",
		"GenericAfterOnlyName: main.GenericAfterOnlyName",
		"GenericAfterOnlyMethodName: main.AfterOnlyMethodName",
		"Concurrent: true",
		"RetsReady: before=0/<nil> after=1/13",
		"PanicAfterSetResult: 88",
		"ClearError: 5 <nil>",
		"VariadicSum: 31",
		"MethodRecv: 105",
	} {
		require.Contains(t, output, want)
	}
}

func TestTypedHookContextRace(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(goOutput(t, ".", "env", "CGO_ENABLED")) != "1" {
		t.Skip("the race detector needs cgo")
	}

	moduleDir := copyTestApp(t, "typedcontext")
	output := runBinary(t, buildWithOtelc(t, moduleDir, nil, []string{"-race"}))
	require.Contains(t, output, "Concurrent: true")
	require.NotContains(t, output, "DATA RACE")
}

func TestHookContextAllocations(t *testing.T) {
	t.Parallel()

	moduleDir := copyTestModule(t, filepath.Join("..", "bench", "hookcontext"))
	binary := buildWithOtelc(t, moduleDir, []string{"--rules", "rules.yaml"}, nil)
	require.Contains(t, runBinary(t, binary, "-check-allocs"), "allocations within budget")
}
