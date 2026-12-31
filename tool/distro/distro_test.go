// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package distro

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/util"
)

func isolateMainEnv(t *testing.T) {
	t.Helper()
	// Main runs initRoot, which sets OTELC_WORK_DIR and can rewrite GOFLAGS.
	// Restore those, and the profiling variables, so later tests in this
	// package do not inherit them.
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv("GOFLAGS", os.Getenv("GOFLAGS"))
	t.Setenv(envProfilePath, "")
	t.Setenv(envEnabledProfiles, "")
}

func TestNewDistributionDefaults(t *testing.T) {
	_, err := NewDistribution()
	require.NoError(t, err)
}

func TestNewDistributionRejectsNilOption(t *testing.T) {
	_, err := NewDistribution(nil)
	require.ErrorContains(t, err, "nil distribution option")
}

func TestMainVersion(t *testing.T) {
	isolateMainEnv(t)
	d, err := NewDistribution()
	require.NoError(t, err)

	code := Main(t.Context(), []string{"otelc", "version"}, d)
	assert.Equal(t, 0, code)
}

func TestMainHelpUnknownReturnsCode(t *testing.T) {
	isolateMainEnv(t)
	code := Main(t.Context(), []string{"otelc", "help", "not-a-command"}, Distribution{})
	assert.Equal(t, 3, code)
}

func TestMainZeroDistribution(t *testing.T) {
	isolateMainEnv(t)
	code := Main(t.Context(), []string{"otelc", "version"}, Distribution{})
	assert.Equal(t, 0, code)
}
