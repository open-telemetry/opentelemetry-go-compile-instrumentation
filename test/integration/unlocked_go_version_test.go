//go:build integration

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package test

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
)

// Setup raises the module's go 1.25.0 line to the version otelc requires.
// With OTELC_UNLOCKED_COMPILE=1 the build must still run the Go that the
// edited go.mod selects: under the lock when the original go.mod selects an
// older Go, and outside the lock when both select the same Go.
func TestUnlockedBuildUsesSetupGoVersion(t *testing.T) {
	t.Parallel()

	version := runtime.Version()
	if !strings.HasPrefix(version, "go1.") || strings.ContainsAny(version, " -") {
		t.Skipf("toolchain %q cannot be selected by GOTOOLCHAIN", version)
	}
	otelc, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelc, err = filepath.Abs(otelc)
	require.NoError(t, err)

	for _, test := range []struct {
		name, toolchain string
		locked          bool
	}{
		{name: "older Go before setup", toolchain: "go1.25.0+auto", locked: true},
		{name: "same Go before and after setup", toolchain: version + "+auto"},
	} {
		t.Run(test.name, func(t *testing.T) {
			module := concurrentBuildsModule(t, []string{"a"})
			binary := filepath.Join(t.TempDir(), "app")
			if runtime.GOOS == "windows" {
				binary += ".exe"
			}
			env := append(preparedBuildBaseEnvironment(), "GOWORK=off", "GOTOOLCHAIN="+test.toolchain,
				"OTELC_UNLOCKED_COMPILE=1", "OTEL_SDK_DISABLED=true")
			runOtelcCommand(t, module, env, otelc, "--work-dir", ".", "go", "build", "-o", binary, "./cmd/a")

			log := statsLog(t, module)
			// The build must run the Go that the edited go.mod selects: the
			// "after" version setup logs when it changed, else the running Go.
			want := version
			m := regexp.MustCompile(`setup changed the selected Go version.* after=(\S+)`).FindStringSubmatch(log)
			assert.Equal(t, test.locked, m != nil)
			if m != nil {
				want = m[1]
			}
			goVersion := strings.TrimSpace(goOutput(t, module, "version", binary))
			assert.True(t, strings.HasSuffix(goVersion, " "+want), "%s, want %s", goVersion, want)
			// Only the unlocked compile builds from the -overlay snapshot.
			build := regexp.MustCompile(`(?m)^.*Running go build with toolexec.*$`).FindString(log)
			t.Logf("toolexec build: %s", build)
			require.NotEmpty(t, build, "log:\n%s", log)
			assert.Equal(t, test.locked, !strings.Contains(build, "-overlay="), build)
			goMod, readErr := os.ReadFile(filepath.Join(module, "go.mod"))
			require.NoError(t, readErr)
			assert.Equal(t, concurrentBuildsGoMod, string(goMod))
		})
	}
}
