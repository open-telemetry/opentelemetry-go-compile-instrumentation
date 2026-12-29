// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package distro

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewDistributionDefaults(t *testing.T) {
	d, err := NewDistribution()
	require.NoError(t, err)
	assert.Equal(t, defaultName, d.name)
}

func TestNewDistributionRejectsNilOption(t *testing.T) {
	_, err := NewDistribution(nil)
	require.ErrorContains(t, err, "nil distribution option")
}

func TestMainVersion(t *testing.T) {
	d, err := NewDistribution()
	require.NoError(t, err)

	code := Main(t.Context(), []string{"otelc", "version"}, d)
	assert.Equal(t, 0, code)
}

func TestMainZeroDistribution(t *testing.T) {
	code := Main(t.Context(), []string{"otelc", "version"}, Distribution{})
	assert.Equal(t, 0, code)
}
