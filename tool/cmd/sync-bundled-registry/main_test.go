// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/registry"
)

type stubBundleVerifier struct {
	ts time.Time
}

func (s stubBundleVerifier) VerifyBundle(_ context.Context, _, _ []byte, _ bool) (time.Time, error) {
	return s.ts, nil
}

func TestSyncBundledData_SuccessAndAntiRollback(t *testing.T) {
	reg := registry.ReleaseRegistry{
		SchemaVersion: registry.SchemaVersion,
		Instrumentations: []registry.Instrumentation{
			{
				Name:         "otelcgin",
				TargetModule: "github.com/gin-gonic/gin",
				Module: registry.Module{
					Path:    "go.opentelemetry.io/otelc-contrib/instrumentation/github.com/gin-gonic/gin/otelcgin",
					Version: "v0.1.0",
				},
			},
		},
	}
	rawNoHash, err := json.Marshal(reg)
	require.NoError(t, err)
	sum := sha256.Sum256(rawNoHash)
	hash := hex.EncodeToString(sum[:])[:12]
	reg.RegistryHash = hash
	relBytes, err := json.Marshal(reg)
	require.NoError(t, err)

	cat := registry.Catalog{
		SchemaVersion: registry.SchemaVersion,
		Repositories: []registry.CatalogRepository{
			{
				Name:     registry.BundledContribRepoName,
				Releases: []registry.CatalogRelease{{Version: "v0.2.0", RegistryHash: hash}},
			},
		},
	}
	catBytes, err := json.Marshal(cat)
	require.NoError(t, err)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/catalog.json":
			_, _ = w.Write(catBytes)
		case "/catalog.json.sigstore.json", "/releases/registry-" + hash + ".json.sigstore.json":
			_, _ = w.Write([]byte(`{}`))
		case "/releases/registry-" + hash + ".json":
			_, _ = w.Write(relBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dataDir := t.TempDir()
	trustTS := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	newRoot := []byte(`{"mediaType":"application/vnd.dev.sigstore.trustedroot+json;version=0.1"}`)

	err = syncBundledData(t.Context(), syncConfig{
		dataDir:          dataDir,
		catalogURL:       srv.URL + "/catalog.json",
		httpClient:       srv.Client(),
		verifier:         stubBundleVerifier{ts: trustTS},
		trustedRootBytes: newRoot,
	})
	require.NoError(t, err)

	gotRoot, err := os.ReadFile(filepath.Join(dataDir, "trusted_root.json"))
	require.NoError(t, err)
	assert.Equal(t, newRoot, gotRoot)

	gotMetaRaw, err := os.ReadFile(filepath.Join(dataDir, "bundled-registry.meta.json"))
	require.NoError(t, err)
	var meta registry.BundledMeta
	require.NoError(t, json.Unmarshal(gotMetaRaw, &meta))
	assert.Equal(t, hash, meta.RegistryHash)
	assert.Equal(t, "v0.2.0", meta.Version)

	// Older timestamp must fail anti-rollback without overwriting trusted_root.json.
	olderTS := trustTS.Add(-1 * time.Hour)
	err = syncBundledData(t.Context(), syncConfig{
		dataDir:          dataDir,
		catalogURL:       srv.URL + "/catalog.json",
		httpClient:       srv.Client(),
		verifier:         stubBundleVerifier{ts: olderTS},
		trustedRootBytes: []byte(`{"should":"not-be-written"}`),
	})
	require.ErrorContains(t, err, "anti-rollback")

	gotRootAfter, err := os.ReadFile(filepath.Join(dataDir, "trusted_root.json"))
	require.NoError(t, err)
	assert.Equal(t, newRoot, gotRootAfter)
}

func TestReadExistingTrustTimestamp_BlankTimestampRejected(t *testing.T) {
	metaPath := filepath.Join(t.TempDir(), "bundled-registry.meta.json")
	require.NoError(
		t,
		os.WriteFile(
			metaPath,
			[]byte(`{"registry_hash":"0123456789ab","version":"v0.1.0","bundled_trust_timestamp":"   "}`),
			0o644,
		),
	)
	_, err := readExistingTrustTimestamp(metaPath)
	require.ErrorContains(t, err, "empty bundled_trust_timestamp")
}

func TestSyncBundledData_EdgeCases(t *testing.T) {
	inst := registry.Instrumentation{
		Name:         "test-inst",
		TargetModule: "example.com/dep",
		Module:       registry.Module{Path: "example.com/otel/dep", Version: "v0.2.0"},
	}
	relBytes, err := json.Marshal(registry.ReleaseRegistry{
		SchemaVersion:    registry.SchemaVersion,
		Instrumentations: []registry.Instrumentation{inst},
	})
	require.NoError(t, err)
	sum := sha256.Sum256(relBytes)
	hash := hex.EncodeToString(sum[:])[:12]

	relBytes, err = json.Marshal(registry.ReleaseRegistry{
		SchemaVersion:    registry.SchemaVersion,
		RegistryHash:     hash,
		Instrumentations: []registry.Instrumentation{inst},
	})
	require.NoError(t, err)

	catBytes, err := json.Marshal(registry.Catalog{
		SchemaVersion: registry.SchemaVersion,
		Repositories: []registry.CatalogRepository{
			{
				Name:     registry.BundledContribRepoName,
				Releases: []registry.CatalogRelease{{Version: "v0.2.0", RegistryHash: hash}},
			},
		},
	})
	require.NoError(t, err)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/catalog.json":
			_, _ = w.Write(catBytes)
		case "/catalog.json.sigstore.json", "/releases/registry-" + hash + ".json.sigstore.json":
			_, _ = w.Write([]byte(`{}`))
		case "/releases/registry-" + hash + ".json":
			_, _ = w.Write(relBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	trustTS := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	rootBytes := []byte(`{"mediaType":"application/vnd.dev.sigstore.trustedroot+json;version=0.1"}`)

	t.Run("no-op determinism produces identical files", func(t *testing.T) {
		dataDir := t.TempDir()
		cfg := syncConfig{
			dataDir:          dataDir,
			catalogURL:       srv.URL + "/catalog.json",
			httpClient:       srv.Client(),
			verifier:         stubBundleVerifier{ts: trustTS},
			trustedRootBytes: rootBytes,
		}
		require.NoError(t, syncBundledData(t.Context(), cfg))
		firstRel, readErr := os.ReadFile(filepath.Join(dataDir, "bundled-registry.json"))
		require.NoError(t, readErr)
		firstMeta, readErr := os.ReadFile(filepath.Join(dataDir, "bundled-registry.meta.json"))
		require.NoError(t, readErr)
		firstRoot, readErr := os.ReadFile(filepath.Join(dataDir, "trusted_root.json"))
		require.NoError(t, readErr)

		require.NoError(t, syncBundledData(t.Context(), cfg))
		secondRel, readErr := os.ReadFile(filepath.Join(dataDir, "bundled-registry.json"))
		require.NoError(t, readErr)
		secondMeta, readErr := os.ReadFile(filepath.Join(dataDir, "bundled-registry.meta.json"))
		require.NoError(t, readErr)
		secondRoot, readErr := os.ReadFile(filepath.Join(dataDir, "trusted_root.json"))
		require.NoError(t, readErr)

		assert.Equal(t, firstRel, secondRel)
		assert.Equal(t, firstMeta, secondMeta)
		assert.Equal(t, firstRoot, secondRoot)
	})

	t.Run("malformed meta rejected", func(t *testing.T) {
		dataDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dataDir, "bundled-registry.meta.json"), []byte(`{bad`), 0o644))
		syncErr := syncBundledData(t.Context(), syncConfig{
			dataDir:          dataDir,
			catalogURL:       srv.URL + "/catalog.json",
			httpClient:       srv.Client(),
			verifier:         stubBundleVerifier{ts: trustTS},
			trustedRootBytes: rootBytes,
		})
		require.ErrorContains(t, syncErr, "decoding existing")
	})

	t.Run("release verification failure does not overwrite trusted_root.json", func(t *testing.T) {
		dataDir := t.TempDir()
		origRoot := []byte(`{"original":true}`)
		require.NoError(t, os.WriteFile(filepath.Join(dataDir, "trusted_root.json"), origRoot, 0o644))

		syncErr := syncBundledData(t.Context(), syncConfig{
			dataDir:          dataDir,
			catalogURL:       srv.URL + "/catalog.json",
			httpClient:       srv.Client(),
			verifier:         selectiveVerifier{failOn: relBytes, ts: trustTS},
			trustedRootBytes: rootBytes,
		})
		require.ErrorContains(t, syncErr, "verifying release bundle")

		gotRoot, readErr := os.ReadFile(filepath.Join(dataDir, "trusted_root.json"))
		require.NoError(t, readErr)
		assert.Equal(t, origRoot, gotRoot)
	})

	t.Run("invalid instrumentation in release rejected", func(t *testing.T) {
		badRel, marshalErr := json.Marshal(registry.ReleaseRegistry{
			SchemaVersion: registry.SchemaVersion,
			RegistryHash:  hash,
			Instrumentations: []registry.Instrumentation{{
				Name:   "bad-pseudo",
				Module: registry.Module{Path: "example.com/bad", Version: "v0.0.0-20260101000000-abcdef123456"},
			}},
		})
		require.NoError(t, marshalErr)

		badSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/catalog.json":
				_, _ = w.Write(catBytes)
			case "/catalog.json.sigstore.json", "/releases/registry-" + hash + ".json.sigstore.json":
				_, _ = w.Write([]byte(`{}`))
			case "/releases/registry-" + hash + ".json":
				_, _ = w.Write(badRel)
			default:
				http.NotFound(w, r)
			}
		}))
		defer badSrv.Close()

		syncErr := syncBundledData(t.Context(), syncConfig{
			dataDir:          t.TempDir(),
			catalogURL:       badSrv.URL + "/catalog.json",
			httpClient:       badSrv.Client(),
			verifier:         stubBundleVerifier{ts: trustTS},
			trustedRootBytes: rootBytes,
		})
		require.ErrorContains(t, syncErr, "validating instrumentation")
	})

	t.Run("missing contrib repository rejected", func(t *testing.T) {
		_, findErr := findLatestContribRelease(&registry.Catalog{
			SchemaVersion: registry.SchemaVersion,
			Repositories:  []registry.CatalogRepository{{Name: "other"}},
		})
		require.ErrorContains(t, findErr, "not found in catalog")
	})
}

type selectiveVerifier struct {
	failOn []byte
	ts     time.Time
}

func (v selectiveVerifier) VerifyBundle(_ context.Context, payload, _ []byte, _ bool) (time.Time, error) {
	if string(payload) == string(v.failOn) {
		return time.Time{}, errors.New("bad release signature")
	}
	return v.ts, nil
}
