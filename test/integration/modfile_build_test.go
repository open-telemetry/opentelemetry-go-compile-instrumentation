// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
)

// TestModfileBuild builds an application with -modfile. The go command reads
// that file instead of go.mod, so otelc has to pin the instrumentation into it,
// and restore it after the build.
func TestModfileBuild(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	tests := []struct {
		name    string
		goflags string
		args    []string
		pkg     string
	}{
		{name: "flag", args: []string{"-modfile=alt.mod"}, pkg: "."},
		{name: "GOFLAGS", goflags: "-modfile=alt.mod", pkg: "."},
		{name: "GOFLAGS and a package in a subdirectory", goflags: "-modfile=alt.mod", pkg: "./cmd/app"},
		{name: "flag overrides GOFLAGS", goflags: "-modfile=missing.mod", args: []string{"-modfile=alt.mod"}, pkg: "."},
		{name: "empty flag resets flag", args: []string{"-modfile=missing.mod", "-modfile="}, pkg: "."},
		{name: "empty flag resets GOFLAGS", goflags: "-modfile=missing.mod", args: []string{"-modfile="}, pkg: "."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			appDir := writePinApp(t)
			goMod, readErr := os.ReadFile(filepath.Join(appDir, "go.mod"))
			require.NoError(t, readErr)
			require.NoError(t, os.WriteFile(filepath.Join(appDir, "alt.mod"), goMod, 0o644))
			mainGo, readErr := os.ReadFile(filepath.Join(appDir, "main.go"))
			require.NoError(t, readErr)
			require.NoError(t, os.MkdirAll(filepath.Join(appDir, "cmd", "app"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(appDir, "cmd", "app", "main.go"), mainGo, 0o644))

			binary := filepath.Join(appDir, "app")
			args := append([]string{"go", "build"}, tt.args...)
			args = append(args, "-o", binary, tt.pkg)
			runOtelcCommand(t, appDir, append(os.Environ(), "GOFLAGS="+tt.goflags), otelcPath, args...)

			buildInfo := goOutput(t, appDir, "version", "-m", binary)
			require.Contains(
				t,
				buildInfo,
				"go.opentelemetry.io/otelc-contrib/instrumentation/net/http/otelchttp/client",
			)

			for _, name := range []string{"go.mod", "alt.mod"} {
				after, afterErr := os.ReadFile(filepath.Join(appDir, name))
				require.NoError(t, afterErr)
				require.Equal(t, string(goMod), string(after), "%s was not restored after the build", name)
			}
			require.NoFileExists(t, filepath.Join(appDir, "alt.sum"))
			require.NoFileExists(t, filepath.Join(appDir, "missing.mod"))
		})
	}
}
