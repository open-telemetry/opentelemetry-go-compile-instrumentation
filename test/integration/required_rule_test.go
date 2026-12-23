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

	"go.opentelemetry.io/otelc/tool/util"
)

// TestRequiredMainRule checks that a required rule on main is enforced under
// go build but not on the test runner that go test compiles as main.
func TestRequiredMainRule(t *testing.T) {
	t.Parallel()

	name := "otelc"
	if util.IsWindows() {
		name += ".exe"
	}
	otelcPath, err := filepath.Abs(filepath.Join("..", "..", name))
	require.NoError(t, err)

	const header = "// Copyright The OpenTelemetry Authors\n// SPDX-License-Identifier: Apache-2.0\n\n"
	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/required\n\ngo 1.26.0\n")
	writeTestFile(t, dir, "main.go", header+"package main\n\nfunc main() {}\n")
	writeTestFile(t, dir, "main_test.go",
		header+"package main\n\nimport \"testing\"\n\nfunc TestMainFunc(t *testing.T) { main() }\n")
	writeTestFile(t, dir, "lib/lib.go", header+"package lib\n\nfunc F() {}\n")
	writeTestFile(t, dir, "lib/lib_test.go",
		header+"package lib\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) { F() }\n")
	for file, funcName := range map[string]string{"found.yml": "main", "missing.yml": "renamed"} {
		writeTestFile(t, dir, file, `main_rule:
  target: main
  required: true
  where:
    func: `+funcName+`
  do:
    - inject_code:
        raw: "_ = 0"
`)
	}

	found := append(os.Environ(), "OTELC_RULES=found.yml")
	runOtelcCommand(t, dir, found, otelcPath, "go", "build", "-o", os.DevNull, ".")
	runOtelcCommand(t, dir, found, otelcPath, "go", "test", "./...")

	// The test runner is the only main package in this build, and no package
	// declares the function, so this passes only if the runner is excluded.
	missing := append(os.Environ(), "OTELC_RULES=missing.yml")
	runOtelcCommand(t, dir, missing, otelcPath, "go", "test", "./lib")

	cmd := exec.CommandContext(t.Context(), otelcPath, "go", "build", "-o", os.DevNull, ".")
	cmd.Dir = dir
	cmd.Env = missing
	output, err := cmd.CombinedOutput()
	require.Error(t, err, "a required rule that matches nothing must fail the build")
	require.Contains(t, string(output),
		"required rules matched nothing in their target package: main_rule (target main)")
}
