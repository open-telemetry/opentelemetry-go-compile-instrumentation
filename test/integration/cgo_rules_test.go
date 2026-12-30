//go:build integration && cgo

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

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

// TestInjectCodeInCgoPackage checks that a rule whose target is a cgo source
// file applies to the cgo-generated code: on Go 1.28, where cgo runs as a
// separate action and the compiler reads *.cgo1.go from its own -objdir, and
// on Go 1.26, where the generated file sits in the compile output directory
// and the rules already match it.
func TestInjectCodeInCgoPackage(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	appDir := t.TempDir()
	writeTestFile(t, appDir, "go.mod", "module example.com/cgoapp\n\ngo 1.25.0\n")
	writeTestFile(t, appDir, "native/native.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package native

// int add(int a, int b) { return a + b; }
import "C"

func Add(a, b int) int { return int(C.add(C.int(a), C.int(b))) }
`)
	writeTestFile(t, appDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"example.com/cgoapp/native"
)

func main() {
	fmt.Println(native.Add(1, 2))
}
`)
	rulesPath := filepath.Join(appDir, "rules.yml")
	writeTestFile(t, appDir, "rules.yml", `trace_add:
  target: example.com/cgoapp/native
  where:
    func: Add
  do:
    - inject_code:
        raw: |-
          println("hooked Add")
`)

	outputPath := filepath.Join(appDir, "app_bin")
	if util.IsWindows() {
		outputPath += ".exe"
	}
	env := append(os.Environ(), "OTELC_RULES="+rulesPath, "CGO_ENABLED=1")
	runOtelcCommand(t, appDir, env, otelcPath, "go", "build", "-o", outputPath, ".")

	runCmd := exec.CommandContext(t.Context(), outputPath)
	runCmd.Dir = appDir
	runOut, err := runCmd.CombinedOutput()
	require.NoError(t, err, "running built binary failed: %s", string(runOut))
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(runOut), "\r\n", "\n")), "\n")
	require.Len(t, lines, 2, "output: %s", runOut)
	require.Equal(t, "hooked Add", lines[0])
	require.Equal(t, "3", lines[1])
}
