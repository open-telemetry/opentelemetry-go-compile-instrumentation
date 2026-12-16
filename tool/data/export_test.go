// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package data

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sigstore/sigstore-go/pkg/root"
)

func TestGetManifestJSON(t *testing.T) {
	original := GetManifestJSON()
	require.NotEmpty(t, original)
	assert.True(t, json.Valid(original))

	mutable := GetManifestJSON()
	require.Equal(t, original, mutable)
	mutable[0] ^= 0xff

	assert.NotEqual(t, original, mutable)
	assert.Equal(t, original, GetManifestJSON())
}

func TestGetBundledRegistryAssets(t *testing.T) {
	for _, tc := range []struct {
		name string
		get  func() []byte
	}{
		{name: "bundled-registry.json", get: GetBundledRegistryJSON},
		{name: "bundled-registry.meta.json", get: GetBundledRegistryMeta},
		{name: "trusted_root.json", get: GetTrustedRootJSON},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := tc.get()
			require.NotEmpty(t, original)
			assert.True(t, json.Valid(original))

			mutable := tc.get()
			require.Equal(t, original, mutable)
			mutable[0] ^= 0xff

			assert.NotEqual(t, original, mutable)
			assert.Equal(t, original, tc.get())
		})
	}

	tr, err := root.NewTrustedRootFromJSON(GetTrustedRootJSON())
	require.NoError(t, err)
	require.NotNil(t, tr)
}
