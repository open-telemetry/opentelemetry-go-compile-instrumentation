//go:build integration

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
)

func TestWarmCacheTwoTargetsShareArchives(t *testing.T) {
	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)
	appDir := t.TempDir()
	writeTestFile(t, appDir, "go.mod", "module example.com/twotargets\n\ngo 1.26\n")
	const header = "// Copyright The OpenTelemetry Authors\n// SPDX-License-Identifier: Apache-2.0\n\n"
	writeTestFile(t, appDir, "shared/shared.go", header+`package shared

import "net/http"

func Work() string { return http.MethodGet }
`)
	for _, target := range []string{"first", "second"} {
		writeTestFile(t, appDir, "cmd/"+target+"/main.go", header+`package main

import (
    "fmt"
    "example.com/twotargets/shared"
)

func main() { fmt.Println("`+target+`: " + shared.Work()) }
`)
	}
	// The main-package matches differ, while both targets load the same rules.
	writeTestFile(t, appDir, "rules.yml", `target_marker:
  target: main
  where:
    func: main
  do:
    - inject_code:
        raw: 'println("instrumented target")'
shared_marker:
  target: example.com/twotargets/shared
  where:
    func: Work
  do:
    - inject_code:
        raw: 'println("instrumented shared")'
`)
	env := append(preparedBuildBaseEnvironment(),
		"GOWORK=off", "GOCACHE="+t.TempDir(), "OTELC_RULES=rules.yml", "OTELC_STATS=1")
	var firstMatched []byte
	for i, target := range []string{"first", "second"} {
		binary := filepath.Join(t.TempDir(), "app")
		if runtime.GOOS == "windows" {
			binary += ".exe"
		}
		runOtelcCommand(t, appDir, env, otelcPath, "go", "build", "-o", binary, "./cmd/"+target)
		cmd := exec.CommandContext(t.Context(), binary)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		assert.Contains(t, string(out), "instrumented target")
		assert.Contains(t, string(out), "instrumented shared")
		assert.Contains(t, string(out), target+": GET")
		matched, err := os.ReadFile(filepath.Join(appDir, ".otelc-build", "matched.json"))
		require.NoError(t, err)
		log := statsLog(t, appDir)
		for _, pkg := range []string{"runtime", "net/http", "example.com/twotargets/shared"} {
			if i == 0 {
				assertStatsCompiledPackage(t, log, pkg)
			} else {
				assertStatsCacheHitPackage(t, log, pkg)
			}
		}
		if i == 0 {
			firstMatched = matched
			require.NoError(t, os.RemoveAll(filepath.Join(appDir, ".otelc-build")))
		} else {
			assert.NotEqual(
				t,
				string(firstMatched),
				string(matched),
				"the targets must produce different matched rules",
			)
		}
	}
}
