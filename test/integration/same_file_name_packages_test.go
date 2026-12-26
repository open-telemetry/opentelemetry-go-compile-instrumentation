// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
)

// TestSameFileNamePackagesKeepTheirOwnInstrumentedFiles builds a module whose
// packages all have a source file with the same base name (util.go) and are all
// instrumented, so every package's compile writes util.go and
// otelc.globals.go at the same time. On Go 1.28 the compiler's -o points at the
// shared $WORK/export directory and the package's own directory is the one in
// -linkobj; otelc must write each package's instrumented files into that own
// directory or concurrent compiles overwrite each other's files, producing
// wrong binaries or redeclared errors (#2130).
func TestSameFileNamePackagesKeepTheirOwnInstrumentedFiles(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	names := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	appDir := t.TempDir()
	writeTestFile(t, appDir, "go.mod", "module example.com/samefilename\n\ngo 1.25.0\n")

	var imports, namesCall strings.Builder
	for _, name := range names {
		fmt.Fprintf(&imports, "\t%s \"example.com/samefilename/%s/util\"\n", name, name)
		fmt.Fprintf(&namesCall, "%s.Name() + ", name)
		writeTestFile(t, appDir, filepath.Join(name, "util", "util.go"), fmt.Sprintf(`package util

func Name() string { return %q }
`, name))
	}
	namesCallString := strings.TrimSuffix(namesCall.String(), " + ")
	writeTestFile(t, appDir, "main.go", fmt.Sprintf(`package main

import (
	"fmt"

%s)

func main() {
	fmt.Println(%s)
}
`, imports.String(), namesCallString))

	rulesPath := filepath.Join(appDir, "rules.yml")
	writeTestFile(t, appDir, "rules.yml", `count_name:
  target: "example.com/samefilename/*/util"
  where:
    func: Name
  do:
    - inject_code:
        raw: |-
          println("hook")
`)

	// A fresh build cache makes the builds below compile every package through
	// otelc instead of reusing archives from an earlier build.
	gocache := filepath.Join(t.TempDir(), "gocache")
	require.NoError(t, os.MkdirAll(gocache, 0o755))
	env := append(os.Environ(),
		"OTELC_RULES="+rulesPath,
		"GOWORK=off",
		"GOCACHE="+gocache,
	)

	binary := filepath.Join(appDir, "app")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	for i := range 3 {
		runOtelcCommand(t, appDir, env, otelcPath, "go", "build", "-o", binary, ".")

		cmd := exec.CommandContext(t.Context(), binary)
		cmd.Dir = appDir
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, runErr := cmd.Output()
		require.NoError(t, runErr, "run %d of the built binary failed: %s", i+1, stderr.String())
		require.Equal(t, "abcdefgh", strings.TrimSpace(string(out)), "run %d printed the wrong package output", i+1)
		require.Contains(t, stderr.String(), "hook", "run %d did not run the injected code", i+1)
	}
}
