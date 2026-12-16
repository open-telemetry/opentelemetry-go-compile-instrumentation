// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"encoding/json"
	"net/http"

	"go.opentelemetry.io/otelc/tool/ex"
)

const (
	DefaultCatalogURL = "https://explorer.opentelemetry.io/data/otelc/v1/catalog.json"
	SchemaVersion     = 1

	// Sigstore OIDC identity pinning.
	SigstoreOIDCIssuer  = "https://token.actions.githubusercontent.com"
	SigstoreWorkflowSAN = "https://github.com/open-telemetry/opentelemetry-ecosystem-explorer/.github/workflows/build-otelc-registry.yml@refs/heads/main"

	// BundledContribRepoName is the repository name of the bundled fallback snapshot in catalog.json.
	BundledContribRepoName = "opentelemetry-go-compile-contrib"
)

type Catalog struct {
	SchemaVersion int                 `json:"schema_version"`
	Repositories  []CatalogRepository `json:"repositories"`
}

type CatalogRepository struct {
	Name     string           `json:"name"`
	Releases []CatalogRelease `json:"releases"`
}

type CatalogRelease struct {
	Version         string `json:"version"`
	RegistryHash    string `json:"registry_hash"`
	MinOtelcVersion string `json:"min_otelc_version,omitempty"`
	MinGoVersion    string `json:"min_go_version,omitempty"`
}

type ReleaseRegistry struct {
	SchemaVersion    int               `json:"schema_version"`
	RegistryHash     string            `json:"registry_hash,omitempty"`
	Instrumentations []Instrumentation `json:"instrumentations"`
}

type Instrumentation struct {
	Name            string `json:"name"`
	DisplayName     string `json:"display_name,omitempty"`
	Description     string `json:"description,omitempty"`
	Stability       string `json:"stability,omitempty"`
	TargetModule    string `json:"target_module,omitempty"`
	Group           string `json:"group,omitempty"`
	Module          Module `json:"module"`
	GoMinVersion    string `json:"go_min_version,omitempty"`
	OtelcMinVersion string `json:"otelc_min_version,omitempty"`
	Repository      string `json:"-"`
}

type Module struct {
	Path    string `json:"path"`
	Version string `json:"version"`
}

// BundledMeta records metadata for the embedded fallback registry snapshot.
type BundledMeta struct {
	RegistryHash          string `json:"registry_hash"`
	Version               string `json:"version"`
	BundledTrustTimestamp string `json:"bundled_trust_timestamp"`
}

// ResolveOptions configures registry resolution.
type ResolveOptions struct {
	OtelcVersion         string
	ProjectGoVersion     string
	AllowBundledFallback bool

	// Optional overrides for testing.
	CatalogURL string
	CacheDir   string
	HTTPClient *http.Client
	Verifier   *Verifier
}

// ResolveResult contains resolved instrumentations and non-fatal warnings.
type ResolveResult struct {
	Instrumentations []Instrumentation
	Warnings         []string
}

type catalogWire struct {
	Catalog
	RegistryHash     json.RawMessage `json:"registry_hash"`
	Instrumentations json.RawMessage `json:"instrumentations"`
}

func ParseCatalog(data []byte) (*Catalog, error) {
	var wire catalogWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return nil, ex.Wrapf(err, "decoding catalog JSON")
	}
	if wire.SchemaVersion != SchemaVersion {
		return nil, ex.Newf("unsupported catalog schema_version %d (expected %d)", wire.SchemaVersion, SchemaVersion)
	}
	if wire.Repositories == nil {
		return nil, ex.New("invalid catalog JSON: missing repositories field")
	}
	if len(wire.RegistryHash) > 0 {
		return nil, ex.New("invalid catalog JSON: unexpected registry_hash field")
	}
	if len(wire.Instrumentations) > 0 {
		return nil, ex.New("invalid catalog JSON: unexpected instrumentations field")
	}
	return &wire.Catalog, nil
}

type releaseWire struct {
	ReleaseRegistry
	Repositories json.RawMessage `json:"repositories"`
}

func ParseReleaseRegistry(data []byte, expectedHash string) (*ReleaseRegistry, error) {
	var wire releaseWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return nil, ex.Wrapf(err, "decoding release registry JSON")
	}
	if len(wire.Repositories) > 0 {
		return nil, ex.New(
			"invalid release registry JSON: unexpected repositories field (must use the flat registry JSON format)",
		)
	}
	if wire.SchemaVersion != SchemaVersion {
		return nil, ex.Newf(
			"unsupported release registry schema_version %d (expected %d)",
			wire.SchemaVersion,
			SchemaVersion,
		)
	}
	if wire.Instrumentations == nil {
		return nil, ex.New("invalid release registry JSON: missing instrumentations field")
	}
	if expectedHash != "" && wire.RegistryHash != expectedHash {
		return nil, ex.Newf("release registry_hash mismatch: got %q, want %q", wire.RegistryHash, expectedHash)
	}
	return &wire.ReleaseRegistry, nil
}
