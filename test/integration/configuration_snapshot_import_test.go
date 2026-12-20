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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
	"go.opentelemetry.io/otelc/tool/util"
)

const configurationSnapshotDefault = `{"version":1,"values":{"go.configuration.enabled":true}}`

func TestConfigurationSnapshotDoesNotAddHookDependency(t *testing.T) {
	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", `module example.com/no-hook-dependency

go 1.26.0
`)
	writeTestFile(t, moduleDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

func main() {
	println("application-ran")
}
`)
	writeSnapshotSelectionFiles(t, moduleDir, "main", "main", "raw-rule-ran")

	workDir := filepath.Join(t.TempDir(), "work")
	env := snapshotRegressionEnv(t, moduleDir, workDir)
	goModBefore, err := os.ReadFile(filepath.Join(moduleDir, "go.mod"))
	require.NoError(t, err)
	otelcPath := snapshotRegressionOtelcPath(t)
	binary := filepath.Join(moduleDir, "app")
	if util.IsWindows() {
		binary += ".exe"
	}

	runOtelcCommand(t, moduleDir, env, otelcPath, "go", "build", "-o", binary, ".")

	goModAfter, err := os.ReadFile(filepath.Join(moduleDir, "go.mod"))
	require.NoError(t, err)
	assert.Equal(t, goModBefore, goModAfter, "snapshot embedding must not add an application dependency")
	assert.NoFileExists(t, filepath.Join(moduleDir, "go.sum"))
	assert.NoFileExists(t, filepath.Join(moduleDir, "otelc.runtime.go"))
	snapshot, err := os.ReadFile(filepath.Join(workDir, util.BuildTempDir, "application_configuration.json"))
	require.NoError(t, err)
	assert.JSONEq(t, configurationSnapshotDefault, string(snapshot),
		"selected metadata defaults must still produce a snapshot without an application file")

	cmd := exec.CommandContext(t.Context(), binary)
	cmd.Dir = moduleDir
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "running the instrumented application failed:\n%s", output)
	assert.Contains(t, string(output), "raw-rule-ran")
	assert.Contains(t, string(output), "application-ran")
}

func TestConfigurationSnapshotHookPackageTargetDoesNotImportItself(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	moduleDir := t.TempDir()
	require.NoError(t, os.CopyFS(moduleDir, os.DirFS(filepath.Join(repoRoot, "pkg"))))
	writeSnapshotSelectionFiles(
		t,
		moduleDir,
		"go.opentelemetry.io/otelc/pkg/hook",
		"ConfigurationSnapshot",
		"snapshot-target-rule-ran",
	)
	targetTest := fmt.Sprintf(`// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hook

import "testing"

func TestConfigurationSnapshotTarget(t *testing.T) {
	if got := ConfigurationSnapshot(); got != %q {
		t.Fatalf("ConfigurationSnapshot() = %%q, want %%q", got, %q)
	}
}
`, configurationSnapshotDefault, configurationSnapshotDefault)
	writeTestFile(t, moduleDir, filepath.Join("hook", "configuration_snapshot_target_test.go"), targetTest)

	workDir := filepath.Join(t.TempDir(), "work")
	env := snapshotRegressionEnv(t, moduleDir, workDir)
	otelcPath := snapshotRegressionOtelcPath(t)

	runOtelcCommand(t, moduleDir, env, otelcPath, "go", "build", "./hook")
	assert.NoFileExists(t, filepath.Join(moduleDir, "hook", "otelc.runtime.go"))

	output := runOtelcCommand(
		t, moduleDir, env, otelcPath,
		"go", "test", "-count=1", "-v", "-run", "^TestConfigurationSnapshotTarget$", "./hook",
	)
	assert.Contains(t, output, "snapshot-target-rule-ran")
	assert.Contains(t, output, "PASS")
}

func writeSnapshotSelectionFiles(t *testing.T, moduleDir, target, function, marker string) {
	t.Helper()
	writeTestFile(t, moduleDir, "metadata.yaml", `configurations:
  - name: go.configuration.enabled
    type: boolean
    default: "true"
`)
	rules := fmt.Sprintf(`configuration_snapshot_target:
  target: %s
  where:
    func: %s
  do:
    - inject_code:
        raw: println(%q)
`, target, function, marker)
	writeTestFile(t, moduleDir, "rules.yaml", rules)
}

func snapshotRegressionEnv(t *testing.T, moduleDir, workDir string) []string {
	t.Helper()
	rulesPath, err := filepath.Abs(filepath.Join(moduleDir, "rules.yaml"))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(workDir, 0o755))
	return append(os.Environ(),
		"GOWORK=off",
		"GOCACHE="+filepath.Join(t.TempDir(), "gocache"),
		util.EnvOtelcWorkDir+"="+workDir,
		"OTELC_RULES="+rulesPath,
	)
}

func snapshotRegressionOtelcPath(t *testing.T) string {
	t.Helper()
	path, err := testutil.OtelcPath()
	require.NoError(t, err)
	path, err = filepath.Abs(path)
	require.NoError(t, err)
	return path
}
