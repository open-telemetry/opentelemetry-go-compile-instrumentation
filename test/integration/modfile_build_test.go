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

	appDir := writePinApp(t)
	goMod, err := os.ReadFile(filepath.Join(appDir, "go.mod"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(appDir, "alt.mod"), goMod, 0o644))

	binary := filepath.Join(appDir, "app")
	runOtelcCommand(t, appDir, os.Environ(), otelcPath, "go", "build", "-modfile=alt.mod", "-o", binary, ".")

	buildInfo := goOutput(t, appDir, "version", "-m", binary)
	require.Contains(t, buildInfo, "go.opentelemetry.io/otelc-contrib/instrumentation/net/http/otelchttp/client")

	for _, name := range []string{"go.mod", "alt.mod"} {
		after, readErr := os.ReadFile(filepath.Join(appDir, name))
		require.NoError(t, readErr)
		require.Equal(t, string(goMod), string(after), "%s was not restored after the build", name)
	}
	require.NoFileExists(t, filepath.Join(appDir, "alt.sum"))
}
