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
)

// TestModfileVendorPin runs otelc pin with -modfile in a vendored repository.
// Both go mod tidy and go mod vendor must target the alternate modfile so
// vendor/modules.txt stays in sync with alt.mod while go.mod stays untouched.
func TestModfileVendorPin(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	tests := []struct {
		name    string
		goflags string
		pinArgs []string
	}{
		{name: "flag", pinArgs: []string{"pin", "--", "-modfile=alt.mod"}},
		{name: "GOFLAGS", goflags: "-modfile=alt.mod", pinArgs: []string{"pin"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			appDir := writePinApp(t)

			// Add a local external module so initial `go mod vendor` creates vendor/modules.txt.
			depDir := t.TempDir()
			writeTestFile(t, depDir, "go.mod", "module example.com/pinvendordep\n\ngo 1.25.0\n")
			writeTestFile(t, depDir, "dep.go", "package pinvendordep\n\nfunc Value() int { return 1 }\n")

			goModBytes, readErr := os.ReadFile(filepath.Join(appDir, "go.mod"))
			require.NoError(t, readErr)
			goMod := string(goModBytes) +
				"\nrequire example.com/pinvendordep v0.0.0\n" +
				"replace example.com/pinvendordep => " + filepath.ToSlash(depDir) + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(appDir, "go.mod"), []byte(goMod), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(appDir, "alt.mod"), []byte(goMod), 0o644))
			writeTestFile(t, appDir, "dep_use.go", "package main\n\nimport _ \"example.com/pinvendordep\"\n")

			// Seed vendor/ before pinning so vendoring is active.
			vendorCmd := exec.CommandContext(t.Context(), "go", "mod", "vendor")
			vendorCmd.Dir = appDir
			out, vendorErr := vendorCmd.CombinedOutput()
			require.NoError(t, vendorErr, "initial go mod vendor failed:\n%s", out)
			require.FileExists(t, filepath.Join(appDir, "vendor", "modules.txt"))

			env := append(os.Environ(), "GOFLAGS="+tt.goflags)
			runOtelcCommand(t, appDir, env, otelcPath, tt.pinArgs...)

			// go.mod must remain untouched; alt.mod and vendor/modules.txt must have the instrumentation.
			afterGoMod, readErr := os.ReadFile(filepath.Join(appDir, "go.mod"))
			require.NoError(t, readErr)
			require.Equal(t, goMod, string(afterGoMod))

			altMod, readErr := os.ReadFile(filepath.Join(appDir, "alt.mod"))
			require.NoError(t, readErr)
			require.Contains(
				t,
				string(altMod),
				"go.opentelemetry.io/otelc-contrib/instrumentation/net/http/otelchttp/client",
			)

			modulesTxt, readErr := os.ReadFile(filepath.Join(appDir, "vendor", "modules.txt"))
			require.NoError(t, readErr)
			require.Contains(
				t,
				string(modulesTxt),
				"go.opentelemetry.io/otelc-contrib/instrumentation/net/http/otelchttp/client",
			)

			// Verify Go considers vendor/ consistent with alt.mod.
			checkCmd := exec.CommandContext(t.Context(), "go", "list", "-mod=vendor", "-modfile=alt.mod", "-m")
			checkCmd.Dir = appDir
			checkOut, checkErr := checkCmd.CombinedOutput()
			require.NoError(t, checkErr, "vendor/ is inconsistent with alt.mod:\n%s", checkOut)

			// Re-running otelc pin in steady state must succeed and leave go.mod untouched.
			runOtelcCommand(t, appDir, env, otelcPath, tt.pinArgs...)
			afterSecondGoMod, readErr := os.ReadFile(filepath.Join(appDir, "go.mod"))
			require.NoError(t, readErr)
			require.Equal(t, goMod, string(afterSecondGoMod))
		})
	}
}

// TestModfileVendorBuild_PreservesVendorMode verifies that both CLI -modfile
// and GOFLAGS=-modfile resolve the alternate modfile before vendor detection,
// preserving offline -mod=vendor builds when go.mod and alt.mod declare
// different module paths and otel.instrumentation.go imports a package local
// to alt.mod.
func TestModfileVendorBuild_PreservesVendorMode(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	tests := []struct {
		name      string
		goflags   string
		buildArgs []string
	}{
		{
			name:      "CLI flag",
			buildArgs: []string{"go", "build", "-modfile=alt.mod", "-mod=vendor", "-o", appBinaryName(), "."},
		},
		{
			name:      "GOFLAGS",
			goflags:   "-modfile=alt.mod",
			buildArgs: []string{"go", "build", "-mod=vendor", "-o", appBinaryName(), "."},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			app := copyTestApp(t, "vendored")
			writeTestFile(t, app, "internal/localmark/localmark.go", "package localmark\n")
			writeTestFile(t, app, "otel.instrumentation.go", `//go:build tools

package tools

import (
	_ "go.opentelemetry.io/otelc/test/apps/vendored/hooks"
	_ "go.opentelemetry.io/otelc/test/apps/vendored/internal/localmark"
)
`)
			goMod(t, app, "vendor")

			altModBytes, readErr := os.ReadFile(filepath.Join(app, "go.mod"))
			require.NoError(t, readErr)
			require.NoError(t, os.WriteFile(filepath.Join(app, "alt.mod"), altModBytes, 0o644))
			require.NoError(t, os.WriteFile(
				filepath.Join(app, "go.mod"),
				[]byte("module example.com/other\n\ngo 1.26.0\n"),
				0o644,
			))

			emptyCache := t.TempDir()
			env := append(os.Environ(), "GOPROXY=off", "GOMODCACHE="+emptyCache, "GOFLAGS="+tt.goflags)
			runOtelcCommand(t, app, env, otelcPath, tt.buildArgs...)

			runCmd := exec.CommandContext(t.Context(), filepath.Join(app, appBinaryName()))
			runCmd.Dir = app
			out, runErr := runCmd.CombinedOutput()
			require.NoError(t, runErr, string(out))
			require.Contains(t, string(out), "vendored hook executed")
		})
	}
}
