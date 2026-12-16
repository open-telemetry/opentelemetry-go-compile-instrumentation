// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0
package data

import (
	"bytes"
	_ "embed"
)

//go:embed instrumentation-manifest.json
var manifestJSON []byte

//go:embed bundled-registry.json
var bundledRegistryJSON []byte

//go:embed bundled-registry.meta.json
var bundledRegistryMeta []byte

//go:embed trusted_root.json
var trustedRootJSON []byte

// GetManifestJSON returns a copy of the embedded instrumentation-manifest.json.
func GetManifestJSON() []byte {
	return bytes.Clone(manifestJSON)
}

// GetBundledRegistryJSON returns a copy of the embedded bundled-registry.json.
func GetBundledRegistryJSON() []byte {
	return bytes.Clone(bundledRegistryJSON)
}

// GetBundledRegistryMeta returns a copy of the embedded bundled-registry.meta.json.
func GetBundledRegistryMeta() []byte {
	return bytes.Clone(bundledRegistryMeta)
}

// GetTrustedRootJSON returns a copy of the embedded trusted_root.json.
func GetTrustedRootJSON() []byte {
	return bytes.Clone(trustedRootJSON)
}
