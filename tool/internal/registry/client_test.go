// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	"go.opentelemetry.io/otelc/tool/util"
)

func signTestPayload(t *testing.T, vs *ca.VirtualSigstore, san string, payload []byte, ts time.Time) []byte {
	t.Helper()
	entity, err := vs.SignAtTime(san, SigstoreOIDCIssuer, payload, ts)
	require.NoError(t, err)

	vc, err := entity.VerificationContent()
	require.NoError(t, err)
	leaf := vc.Certificate()
	require.NotNil(t, leaf)

	sc, err := entity.SignatureContent()
	require.NoError(t, err)
	ms := sc.MessageSignatureContent()
	require.NotNil(t, ms)

	timestamps, err := entity.Timestamps()
	require.NoError(t, err)
	rfc3161 := make([]*protocommon.RFC3161SignedTimestamp, 0, len(timestamps))
	for _, rawTS := range timestamps {
		rfc3161 = append(rfc3161, &protocommon.RFC3161SignedTimestamp{SignedTimestamp: rawTS})
	}

	tlogEntries, err := entity.TlogEntries()
	require.NoError(t, err)
	pbTlogs := make([]*protorekor.TransparencyLogEntry, 0, len(tlogEntries))
	for _, entry := range tlogEntries {
		tle := entry.TransparencyLogEntry()
		if tle.GetKindVersion() == nil {
			tle.KindVersion = &protorekor.KindVersion{Kind: "hashedrekord", Version: "0.0.1"}
		}
		if tle.GetInclusionProof() == nil {
			ip, ipErr := vs.GetInclusionProof(tle.GetCanonicalizedBody())
			require.NoError(t, ipErr)
			rootHash, hexErr := hex.DecodeString(*ip.RootHash)
			require.NoError(t, hexErr)
			hashes := make([][]byte, 0, len(ip.Hashes))
			for _, h := range ip.Hashes {
				hb, hErr := hex.DecodeString(h)
				require.NoError(t, hErr)
				hashes = append(hashes, hb)
			}
			tle.InclusionProof = &protorekor.InclusionProof{
				LogIndex:   *ip.LogIndex,
				RootHash:   rootHash,
				TreeSize:   *ip.TreeSize,
				Hashes:     hashes,
				Checkpoint: &protorekor.Checkpoint{Envelope: *ip.Checkpoint},
			}
		}
		pbTlogs = append(pbTlogs, tle)
	}

	pb := &protobundle.Bundle{
		MediaType: "application/vnd.dev.sigstore.bundle.v0.3+json",
		VerificationMaterial: &protobundle.VerificationMaterial{
			Content: &protobundle.VerificationMaterial_Certificate{
				Certificate: &protocommon.X509Certificate{RawBytes: leaf.Raw},
			},
			TlogEntries: pbTlogs,
			TimestampVerificationData: &protobundle.TimestampVerificationData{
				Rfc3161Timestamps: rfc3161,
			},
		},
		Content: &protobundle.Bundle_MessageSignature{
			MessageSignature: &protocommon.MessageSignature{
				MessageDigest: &protocommon.HashOutput{
					Algorithm: protocommon.HashAlgorithm_SHA2_256,
					Digest:    ms.Digest(),
				},
				Signature: ms.Signature(),
			},
		},
	}

	out, err := protojson.Marshal(pb)
	require.NoError(t, err)
	return out
}

func hash12(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:12]
}

func hardenedTestClient(srv *httptest.Server) *http.Client {
	c := srv.Client()
	hardened := NewHardenedHTTPClient()
	c.CheckRedirect = hardened.CheckRedirect
	c.Timeout = hardened.Timeout
	return c
}

func newTestVerifier(t *testing.T, cacheDir string, client *http.Client, mat root.TrustedMaterial) *Verifier {
	t.Helper()
	v := NewVerifier(cacheDir, client)
	v.EmbeddedMaterial = mat
	v.disableSCTForTest = true
	return v
}

func makeReleaseBytes(t *testing.T, insts []Instrumentation) (string, []byte) {
	t.Helper()
	reg := ReleaseRegistry{
		SchemaVersion:    SchemaVersion,
		Instrumentations: insts,
	}
	rawNoHash, err := json.Marshal(reg)
	require.NoError(t, err)
	h := hash12(rawNoHash)
	reg.RegistryHash = h
	raw, err := json.Marshal(reg)
	require.NoError(t, err)
	return h, raw
}

func TestResolve_OfficialCatalogAndCache(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)

	now := time.Now().UTC().Truncate(time.Second)
	inst := Instrumentation{
		Name:         "otelcgin",
		TargetModule: "github.com/gin-gonic/gin",
		Module: Module{
			Path:    "go.opentelemetry.io/otelc-contrib/instrumentation/github.com/gin-gonic/gin/otelcgin",
			Version: "v0.1.0",
		},
	}
	relHash, relBytes := makeReleaseBytes(t, []Instrumentation{inst})
	relBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, relBytes, now)

	cat := Catalog{
		SchemaVersion: SchemaVersion,
		Repositories: []CatalogRepository{
			{
				Name: BundledContribRepoName,
				Releases: []CatalogRelease{
					{Version: "v0.1.0", RegistryHash: relHash},
				},
			},
		},
	}
	catBytes, err := json.Marshal(cat)
	require.NoError(t, err)
	catBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, catBytes, now)

	var seenIfNoneMatch atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/catalog.json":
			if inm := r.Header.Get("If-None-Match"); inm != "" {
				seenIfNoneMatch.Store(inm)
				if inm == `"v1"` {
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write(catBytes)
		case "/catalog.json.sigstore.json":
			_, _ = w.Write(catBundle)
		case "/releases/registry-" + relHash + ".json":
			_, _ = w.Write(relBytes)
		case "/releases/registry-" + relHash + ".json.sigstore.json":
			_, _ = w.Write(relBundle)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cacheDir := filepath.Join(t.TempDir(), "otelc")
	client := hardenedTestClient(srv)
	verifier := newTestVerifier(t, cacheDir, client, vs)

	opts := ResolveOptions{
		CatalogURL: srv.URL + "/catalog.json",
		CacheDir:   cacheDir,
		HTTPClient: client,
		Verifier:   verifier,
	}

	res1, err := Resolve(t.Context(), opts)
	require.NoError(t, err)
	require.Empty(t, res1.Warnings)
	wantInst := inst
	wantInst.Repository = BundledContribRepoName
	require.Equal(t, []Instrumentation{wantInst}, res1.Instrumentations)

	// Verify cache permissions (0700 dir, 0600 files).
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(cacheDir)
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
		catInfo, statErr := os.Stat(filepath.Join(cacheDir, "catalog.json"))
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o600), catInfo.Mode().Perm())
	}

	// Second run should send If-None-Match and hit 304 Not Modified.
	res2, err := Resolve(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, `"v1"`, seenIfNoneMatch.Load())
	assert.Equal(t, []Instrumentation{wantInst}, res2.Instrumentations)
}

func TestResolve_OTELCRegistryJSON(t *testing.T) {
	customInst := Instrumentation{
		Name:         "custom-gin",
		TargetModule: "example.com/custom-gin",
		Module:       Module{Path: "example.com/otel/gin", Version: "v1.2.3"},
	}
	reg := ReleaseRegistry{
		SchemaVersion:    SchemaVersion,
		Instrumentations: []Instrumentation{customInst},
	}
	regBytes, marshalErr := json.Marshal(reg)
	require.NoError(t, marshalErr)

	customPath := filepath.Join(t.TempDir(), "custom.json")
	require.NoError(t, os.WriteFile(customPath, regBytes, 0o600))

	t.Run("custom file replaces official", func(t *testing.T) {
		t.Setenv(util.EnvOtelcRegistryJSON, customPath)
		res, err := Resolve(t.Context(), ResolveOptions{AllowBundledFallback: true})
		require.NoError(t, err)
		want := customInst
		want.Repository = customPath
		assert.Equal(t, []Instrumentation{want}, res.Instrumentations)
	})

	t.Run("default plus custom HTTP", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/custom.json" {
				_, _ = w.Write(regBytes)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		customURL := srv.URL + "/custom.json"
		t.Setenv(util.EnvOtelcRegistryJSON, "default,"+customURL)
		res, err := Resolve(t.Context(), ResolveOptions{
			CatalogURL:           srv.URL + "/missing-catalog.json",
			CacheDir:             filepath.Join(t.TempDir(), "otelc"),
			HTTPClient:           hardenedTestClient(srv),
			AllowBundledFallback: true,
		})
		require.NoError(t, err)
		want := customInst
		want.Repository = customURL
		assert.Contains(t, res.Instrumentations, want)
		assert.Greater(t, len(res.Instrumentations), 1, "should include bundled fallback + custom")
	})

	t.Run("rejects catalog format in custom entry", func(t *testing.T) {
		catPath := filepath.Join(t.TempDir(), "cat.json")
		require.NoError(t, os.WriteFile(catPath, []byte(`{"schema_version":1,"repositories":[]}`), 0o600))
		t.Setenv(util.EnvOtelcRegistryJSON, catPath)
		_, err := Resolve(t.Context(), ResolveOptions{AllowBundledFallback: true})
		require.ErrorContains(t, err, "flat registry JSON format")
	})

	t.Run("rejects missing instrumentations in custom entry", func(t *testing.T) {
		badPath := filepath.Join(t.TempDir(), "bad.json")
		require.NoError(t, os.WriteFile(badPath, []byte(`{"schema_version":1}`), 0o600))
		t.Setenv(util.EnvOtelcRegistryJSON, badPath)
		_, err := Resolve(t.Context(), ResolveOptions{AllowBundledFallback: true})
		require.ErrorContains(t, err, "missing instrumentations")
	})

	t.Run("deduplicates default and DefaultCatalogURL", func(t *testing.T) {
		var catalogHits atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/catalog.json" {
				catalogHits.Add(1)
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		t.Setenv(util.EnvOtelcRegistryJSON, "default,"+DefaultCatalogURL+",default")
		res, dErr := Resolve(t.Context(), ResolveOptions{
			CatalogURL:           srv.URL + "/catalog.json",
			CacheDir:             filepath.Join(t.TempDir(), "otelc"),
			HTTPClient:           hardenedTestClient(srv),
			AllowBundledFallback: true,
		})
		require.NoError(t, dErr)
		assert.Equal(t, int32(1), catalogHits.Load())
		assert.NotEmpty(t, res.Instrumentations)
	})

	t.Run("custom failure returns error without fallback", func(t *testing.T) {
		t.Setenv(util.EnvOtelcRegistryJSON, filepath.Join(t.TempDir(), "does-not-exist.json"))
		_, err := Resolve(t.Context(), ResolveOptions{AllowBundledFallback: true})
		require.Error(t, err)
	})
}

func TestVerifyBundle_TUFLookupOrderAndBudget(t *testing.T) {
	staleVS, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	activeVS, err := ca.NewVirtualSigstore()
	require.NoError(t, err)

	payload := []byte(`{"schema_version":1,"repositories":[]}`)
	bundle := signTestPayload(t, activeVS, SigstoreWorkflowSAN, payload, time.Now().UTC())

	t.Run("cached TUF succeeds offline when embedded is stale", func(t *testing.T) {
		var refreshCalls atomic.Int32
		v := NewVerifier(t.TempDir(), nil)
		v.EmbeddedMaterial = staleVS
		v.disableSCTForTest = true
		v.LoadCachedTUF = func(string) (root.TrustedMaterial, error) {
			return activeVS, nil
		}
		v.RefreshTUF = func(context.Context, string, *http.Client) (root.TrustedMaterial, error) {
			refreshCalls.Add(1)
			return nil, errors.New("should not refresh")
		}

		_, verifyErr := v.VerifyBundle(t.Context(), payload, bundle, true)
		require.NoError(t, verifyErr)
		assert.Equal(t, int32(0), refreshCalls.Load())
	})

	t.Run("offline cache read does not consume TUF refresh budget", func(t *testing.T) {
		var refreshCalls atomic.Int32
		v := NewVerifier(t.TempDir(), nil)
		v.EmbeddedMaterial = staleVS
		v.disableSCTForTest = true
		v.LoadCachedTUF = func(string) (root.TrustedMaterial, error) {
			return nil, errors.New("no cached tuf")
		}
		v.RefreshTUF = func(context.Context, string, *http.Client) (root.TrustedMaterial, error) {
			refreshCalls.Add(1)
			return activeVS, nil
		}

		// Offline read fails without consuming refresh budget.
		_, err1 := v.VerifyBundle(t.Context(), payload, bundle, false)
		require.Error(t, err1)
		assert.Equal(t, int32(0), refreshCalls.Load())

		// Live read still has its 1 refresh attempt and succeeds.
		_, err2 := v.VerifyBundle(t.Context(), payload, bundle, true)
		require.NoError(t, err2)
		assert.Equal(t, int32(1), refreshCalls.Load())

		// Subsequent failed verification does NOT trigger a second refresh.
		_, err3 := v.VerifyBundle(t.Context(), []byte("tampered"), bundle, true)
		require.Error(t, err3)
		assert.Equal(t, int32(1), refreshCalls.Load())
	})
}

func TestResolve_SecurityNegativeCases(t *testing.T) {
	vs, vsErr := ca.NewVirtualSigstore()
	require.NoError(t, vsErr)
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("tampered catalog falls back to bundled", func(t *testing.T) {
		catBytes := []byte(`{"schema_version":1,"repositories":[]}`)
		catBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, catBytes, time.Now().UTC())

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/catalog.json":
				_, _ = w.Write([]byte(`{"schema_version":1,"repositories":[{"name":"evil","releases":[]}]}`))
			case "/catalog.json.sigstore.json":
				_, _ = w.Write(catBundle)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cacheDir := filepath.Join(t.TempDir(), "otelc")
		client := hardenedTestClient(srv)
		v := newTestVerifier(t, cacheDir, client, vs)
		v.RefreshTUF = func(context.Context, string, *http.Client) (root.TrustedMaterial, error) {
			return nil, errors.New("offline")
		}

		res, err := Resolve(t.Context(), ResolveOptions{
			CatalogURL:           srv.URL + "/catalog.json",
			CacheDir:             cacheDir,
			HTTPClient:           client,
			Verifier:             v,
			AllowBundledFallback: true,
		})
		require.NoError(t, err)
		assert.NotEmpty(t, res.Warnings)
		assert.NotEmpty(t, res.Instrumentations)
	})

	t.Run("wrong OIDC issuer or workflow SAN rejected", func(t *testing.T) {
		catBytes := []byte(`{"schema_version":1,"repositories":[]}`)
		badBundle := signTestPayload(
			t,
			vs,
			"https://github.com/evil/repo/.github/workflows/build.yml@refs/heads/main",
			catBytes,
			now,
		)

		v := newTestVerifier(t, t.TempDir(), nil, vs)
		_, verifyErr := v.VerifyBundle(t.Context(), catBytes, badBundle, false)
		require.Error(t, verifyErr)

		// Wrong OIDC issuer: signed with default issuer, verified expecting a different issuer.
		goodBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, catBytes, now)
		vWrongIssuer := newTestVerifier(t, t.TempDir(), nil, vs)
		vWrongIssuer.OIDCIssuer = "https://evil.example.com"
		_, issuerErr := vWrongIssuer.VerifyBundle(t.Context(), catBytes, goodBundle, false)
		require.Error(t, issuerErr)
	})

	t.Run("tampered release bytes rejected", func(t *testing.T) {
		_, relBytes := makeReleaseBytes(t, []Instrumentation{{
			Name:   "otelcgin",
			Module: Module{Path: "example.com/otel/gin", Version: "v0.1.0"},
		}})
		relBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, relBytes, now)
		v := newTestVerifier(t, t.TempDir(), nil, vs)
		_, verifyErr := v.VerifyBundle(
			t.Context(),
			[]byte(`{"schema_version":1,"instrumentations":[]}`),
			relBundle,
			false,
		)
		require.Error(t, verifyErr)
	})

	t.Run("release-for-catalog substitution rejected by parseCatalog", func(t *testing.T) {
		_, relBytes := makeReleaseBytes(t, []Instrumentation{
			{
				Name: "otelcgin",
				Module: Module{
					Path:    "go.opentelemetry.io/otelc-contrib/instrumentation/github.com/gin-gonic/gin/otelcgin",
					Version: "v0.1.0",
				},
			},
		})
		relBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, relBytes, now)

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/catalog.json":
				_, _ = w.Write(relBytes)
			case "/catalog.json.sigstore.json":
				_, _ = w.Write(relBundle)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cacheDir := filepath.Join(t.TempDir(), "otelc")
		client := hardenedTestClient(srv)
		v := newTestVerifier(t, cacheDir, client, vs)
		_, err := Resolve(t.Context(), ResolveOptions{
			CatalogURL:           srv.URL + "/catalog.json",
			CacheDir:             cacheDir,
			HTTPClient:           client,
			Verifier:             v,
			AllowBundledFallback: false,
		})
		require.Error(t, err)
		assert.NoFileExists(t, filepath.Join(cacheDir, "catalog.json"))
		assert.NoFileExists(t, filepath.Join(cacheDir, "catalog.etag"))
	})

	t.Run("swapped release hash rejected and partial repo failure keeps healthy repo", func(t *testing.T) {
		goodInst := Instrumentation{
			Name:         "custom",
			TargetModule: "example.com/good",
			Module:       Module{Path: "example.com/otel/good", Version: "v1.0.0"},
		}
		goodHash, goodBytes := makeReleaseBytes(t, []Instrumentation{goodInst})
		goodBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, goodBytes, now)

		otherHash, otherBytes := makeReleaseBytes(t, []Instrumentation{{
			Name:   "other",
			Module: Module{Path: "example.com/otel/other", Version: "v1.0.0"},
		}})
		otherBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, otherBytes, time.Now().UTC())

		cat := Catalog{
			SchemaVersion: SchemaVersion,
			Repositories: []CatalogRepository{
				{
					Name:     "partner-repo",
					Releases: []CatalogRelease{{Version: "v1.0.0", RegistryHash: goodHash}},
				},
				{
					Name:     BundledContribRepoName,
					Releases: []CatalogRelease{{Version: "v0.1.0", RegistryHash: "aaaaaaaaaaaa"}},
				},
			},
		}
		catBytes, err := json.Marshal(cat)
		require.NoError(t, err)
		catBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, catBytes, time.Now().UTC())

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/catalog.json":
				_, _ = w.Write(catBytes)
			case "/catalog.json.sigstore.json":
				_, _ = w.Write(catBundle)
			case "/releases/registry-" + goodHash + ".json":
				_, _ = w.Write(goodBytes)
			case "/releases/registry-" + goodHash + ".json.sigstore.json":
				_, _ = w.Write(goodBundle)
			case "/releases/registry-aaaaaaaaaaaa.json":
				_, _ = w.Write(otherBytes) // swapped validly-signed release with wrong hash
			case "/releases/registry-aaaaaaaaaaaa.json.sigstore.json":
				_, _ = w.Write(otherBundle)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		_ = otherHash

		cacheDir := filepath.Join(t.TempDir(), "otelc")
		client := hardenedTestClient(srv)
		v := newTestVerifier(t, cacheDir, client, vs)
		res, err := Resolve(t.Context(), ResolveOptions{
			CatalogURL:           srv.URL + "/catalog.json",
			CacheDir:             cacheDir,
			HTTPClient:           client,
			Verifier:             v,
			AllowBundledFallback: true,
		})
		require.NoError(t, err)
		wantGood := goodInst
		wantGood.Repository = "partner-repo"
		assert.Contains(t, res.Instrumentations, wantGood, "should keep healthy partner repo")
		assert.Greater(t, len(res.Instrumentations), 1, "should also include bundled compile-contrib fallback")
		assert.NotEmpty(t, res.Warnings)
		assert.NoFileExists(t, filepath.Join(cacheDir, "releases", "registry-aaaaaaaaaaaa.json"))
	})

	t.Run("corrupted disk cache omits If-None-Match and recovers without consuming TUF budget", func(t *testing.T) {
		cat := Catalog{SchemaVersion: SchemaVersion, Repositories: []CatalogRepository{}}
		catBytes, err := json.Marshal(cat)
		require.NoError(t, err)
		catBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, catBytes, now)

		var gotETagHeader atomic.Value
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/catalog.json":
				gotETagHeader.Store(r.Header.Get("If-None-Match"))
				_, _ = w.Write(catBytes)
			case "/catalog.json.sigstore.json":
				_, _ = w.Write(catBundle)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cacheDir := filepath.Join(t.TempDir(), "otelc")
		cache := newCacheStore(cacheDir)
		require.NoError(t, writeCacheFileAtomic(cache.catalogPath(), []byte("corrupted")))
		require.NoError(t, writeCacheFileAtomic(cache.catalogBundlePath(), catBundle))
		require.NoError(t, writeCacheFileAtomic(cache.catalogETagPath(), []byte(`"stale"`)))

		var refreshCalls atomic.Int32
		client := hardenedTestClient(srv)
		v := newTestVerifier(t, cacheDir, client, vs)
		v.RefreshTUF = func(context.Context, string, *http.Client) (root.TrustedMaterial, error) {
			refreshCalls.Add(1)
			return nil, errors.New("should not be called")
		}

		_, _, _, err = (officialClient{catalogURL: srv.URL + "/catalog.json", httpClient: client, cache: cache, verifier: v}).fetchVerifiedCatalog(
			t.Context(),
			time.Time{},
		)
		require.NoError(t, err)
		assert.Empty(t, gotETagHeader.Load())
		assert.Equal(t, int32(0), refreshCalls.Load())
	})

	t.Run("expired valid cache rejects older remote catalog", func(t *testing.T) {
		catBytes := []byte(`{"schema_version":1,"repositories":[]}`)
		bundleOld := signTestPayload(t, vs, SigstoreWorkflowSAN, catBytes, time.Now().UTC())
		// RFC3161 TSA timestamps in VirtualSigstore use time.Now() with 1s resolution.
		time.Sleep(1100 * time.Millisecond)
		bundleNew := signTestPayload(t, vs, SigstoreWorkflowSAN, catBytes, time.Now().UTC())

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/catalog.json":
				_, _ = w.Write(catBytes)
			case "/catalog.json.sigstore.json":
				_, _ = w.Write(bundleOld)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cacheDir := filepath.Join(t.TempDir(), "otelc")
		cache := newCacheStore(cacheDir)
		client := hardenedTestClient(srv)
		v := newTestVerifier(t, cacheDir, client, vs)
		require.NoError(t, cache.writeCatalog(t.Context(), v, catalogCacheEntry{
			catBytes:    catBytes,
			bundleBytes: bundleNew,
			verifiedTS:  time.Now().UTC(),
		}))

		_, _, _, err := (officialClient{catalogURL: srv.URL + "/catalog.json", httpClient: client, cache: cache, verifier: v}).fetchVerifiedCatalog(
			t.Context(),
			time.Time{},
		)
		require.ErrorContains(t, err, "anti-rollback")
	})

	t.Run("tampered cache falls back to bundledTS", func(t *testing.T) {
		catBytes := []byte(`{"schema_version":1,"repositories":[]}`)
		catBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, catBytes, time.Now().UTC())

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/catalog.json":
				_, _ = w.Write(catBytes)
			case "/catalog.json.sigstore.json":
				_, _ = w.Write(catBundle)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cacheDir := filepath.Join(t.TempDir(), "otelc")
		cache := newCacheStore(cacheDir)
		client := hardenedTestClient(srv)
		v := newTestVerifier(t, cacheDir, client, vs)
		exactTS, verifyErr := v.VerifyBundle(t.Context(), catBytes, catBundle, false)
		require.NoError(t, verifyErr)

		// Write tampered cache files that fail Sigstore verification.
		require.NoError(t, writeCacheFileAtomic(cache.catalogPath(), catBytes))
		require.NoError(t, writeCacheFileAtomic(cache.catalogBundlePath(), []byte(`{"tampered":true}`)))

		oc := officialClient{catalogURL: srv.URL + "/catalog.json", httpClient: client, cache: cache, verifier: v}
		// Remote equal to bundledTS succeeds because tampered cache is ignored.
		_, gotTS, _, err := oc.fetchVerifiedCatalog(t.Context(), exactTS)
		require.NoError(t, err)
		assert.True(t, exactTS.Equal(gotTS))

		// Re-tamper cache and verify bundledTS still blocks an older remote catalog.
		require.NoError(t, writeCacheFileAtomic(cache.catalogBundlePath(), []byte(`{"tampered":true}`)))
		_, _, _, err = oc.fetchVerifiedCatalog(t.Context(), exactTS.Add(time.Second))
		require.ErrorContains(t, err, "anti-rollback")
	})

	t.Run(
		"stale cachedTS below bundledTS omits ETag and empty new ETag removes stale catalog.etag",
		func(t *testing.T) {
			catBytes := []byte(`{"schema_version":1,"repositories":[]}`)
			bundleOld := signTestPayload(t, vs, SigstoreWorkflowSAN, catBytes, time.Now().UTC())
			time.Sleep(1100 * time.Millisecond)
			bundleNew := signTestPayload(t, vs, SigstoreWorkflowSAN, catBytes, time.Now().UTC())

			var gotIfNoneMatch atomic.Value
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/catalog.json":
					gotIfNoneMatch.Store(r.Header.Get("If-None-Match"))
					_, _ = w.Write(catBytes)
				case "/catalog.json.sigstore.json":
					_, _ = w.Write(bundleNew)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			cacheDir := filepath.Join(t.TempDir(), "otelc")
			cache := newCacheStore(cacheDir)
			client := hardenedTestClient(srv)
			v := newTestVerifier(t, cacheDir, client, vs)
			oldTS, verifyErr := v.VerifyBundle(t.Context(), catBytes, bundleOld, false)
			require.NoError(t, verifyErr)
			require.NoError(t, cache.writeCatalog(t.Context(), v, catalogCacheEntry{
				catBytes:    catBytes,
				bundleBytes: bundleOld,
				verifiedTS:  oldTS,
				etag:        `"old-etag"`,
			}))

			_, verifiedTS, _, fetchErr := (officialClient{
				catalogURL: srv.URL + "/catalog.json",
				httpClient: client,
				cache:      cache,
				verifier:   v,
			}).fetchVerifiedCatalog(t.Context(), oldTS.Add(500*time.Millisecond))
			require.NoError(t, fetchErr)
			assert.False(t, verifiedTS.Before(oldTS.Add(500*time.Millisecond)))
			assert.Empty(t, gotIfNoneMatch.Load())
			assert.NoFileExists(t, cache.catalogETagPath(), "empty new ETag should remove stale catalog.etag")
		},
	)

	t.Run("anti-rollback rejects below bundled_trust_timestamp and allows equal", func(t *testing.T) {
		catBytes := []byte(`{"schema_version":1,"repositories":[]}`)
		catBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, catBytes, time.Now().UTC())

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/catalog.json":
				_, _ = w.Write(catBytes)
			case "/catalog.json.sigstore.json":
				_, _ = w.Write(catBundle)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cacheDir := filepath.Join(t.TempDir(), "otelc")
		cache := newCacheStore(cacheDir)
		client := hardenedTestClient(srv)
		v := newTestVerifier(t, cacheDir, client, vs)

		exactTS, verifyErr := v.VerifyBundle(t.Context(), catBytes, catBundle, false)
		require.NoError(t, verifyErr)

		_, _, _, errOlder := (officialClient{
			catalogURL: srv.URL + "/catalog.json",
			httpClient: client,
			cache:      cache,
			verifier:   v,
		}).fetchVerifiedCatalog(t.Context(), exactTS.Add(time.Second))
		require.ErrorContains(t, errOlder, "anti-rollback")

		_, _, _, errEqual := (officialClient{
			catalogURL: srv.URL + "/catalog.json",
			httpClient: client,
			cache:      cache,
			verifier:   v,
		}).fetchVerifiedCatalog(t.Context(), exactTS)
		require.NoError(t, errEqual)
	})

	t.Run("404 catalog returns ErrCatalogNotFound and falls back", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.NotFoundHandler())
		defer srv.Close()

		res, err := Resolve(t.Context(), ResolveOptions{
			CatalogURL:           srv.URL + "/catalog.json",
			CacheDir:             filepath.Join(t.TempDir(), "otelc"),
			HTTPClient:           hardenedTestClient(srv),
			AllowBundledFallback: true,
		})
		require.NoError(t, err)
		require.NotEmpty(t, res.Warnings)
		assert.Contains(t, strings.Join(res.Warnings, "\n"), "upgrade otelc")
	})

	t.Run("oversized response rejected", func(t *testing.T) {
		_, err := readBounded(bytes.NewReader(make([]byte, 100)), 50)
		require.ErrorContains(t, err, "exceeds maximum allowed size")
	})

	t.Run("HTTPS to HTTP redirect downgrade and >5 redirects rejected", func(t *testing.T) {
		httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}))
		defer httpSrv.Close()

		downgradeSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, httpSrv.URL+"/target", http.StatusFound)
		}))
		defer downgradeSrv.Close()

		_, _, err := FetchBytes(t.Context(), hardenedTestClient(downgradeSrv), downgradeSrv.URL, MaxJSONBytes, "")
		require.ErrorContains(t, err, "downgrade")

		loopSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, r.URL.Path, http.StatusFound)
		}))
		defer loopSrv.Close()

		_, _, err = FetchBytes(t.Context(), hardenedTestClient(loopSrv), loopSrv.URL+"/loop", MaxJSONBytes, "")
		require.ErrorContains(t, err, "stopped after 5 redirects")
	})

	t.Run("malformed entries skipped with warning", func(t *testing.T) {
		valid, warns := filterValidInstrumentations([]Instrumentation{
			{Name: "bad", Module: Module{Path: "-evil", Version: "v0.1.0"}},
			{Name: "good", Module: Module{Path: "example.com/ok", Version: "v0.1.0"}},
		}, "test")
		assert.Len(t, valid, 1)
		assert.Len(t, warns, 1)
	})

	t.Run("empty VerifiedTimestamps rejected", func(t *testing.T) {
		catBytes := []byte(`{"schema_version":1,"repositories":[]}`)
		bundleBytes := signTestPayload(t, vs, SigstoreWorkflowSAN, catBytes, now)
		// Strip RFC3161 timestamps from the bundle JSON so VerifiedTimestamps is empty.
		var raw map[string]any
		require.NoError(t, json.Unmarshal(bundleBytes, &raw))
		vm := raw["verificationMaterial"].(map[string]any)
		delete(vm, "timestampVerificationData")
		stripped, err := json.Marshal(raw)
		require.NoError(t, err)

		v := newTestVerifier(t, t.TempDir(), nil, vs)
		_, verifyErr := v.VerifyBundle(t.Context(), catBytes, stripped, false)
		require.Error(t, verifyErr)
	})
}

func TestBundledFallback_MinVersionFiltering(t *testing.T) {
	insts, warns, err := loadBundledInstrumentations("v0.0.0-dev", "go1.26.0")
	require.NoError(t, err)
	assert.Empty(t, warns)
	assert.NotEmpty(t, insts)
}

func TestWriteCatalog_NoRegressionAndConcurrent(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)

	cacheDir := filepath.Join(t.TempDir(), "otelc")
	cache := newCacheStore(cacheDir)
	v := newTestVerifier(t, cacheDir, nil, vs)

	olderCat := []byte(`{"schema_version":1,"repositories":[{"name":"older","releases":[]}]}`)
	olderBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, olderCat, time.Now().UTC())
	olderTS, err := v.VerifyBundle(t.Context(), olderCat, olderBundle, false)
	require.NoError(t, err)

	time.Sleep(1100 * time.Millisecond)
	newerCat := []byte(`{"schema_version":1,"repositories":[{"name":"newer","releases":[]}]}`)
	newerBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, newerCat, time.Now().UTC())
	newerTS, err := v.VerifyBundle(t.Context(), newerCat, newerBundle, false)
	require.NoError(t, err)

	require.NoError(t, cache.writeCatalog(t.Context(), v, catalogCacheEntry{
		catBytes:    newerCat,
		bundleBytes: newerBundle,
		verifiedTS:  newerTS,
		etag:        `"new-etag"`,
	}))
	require.NoError(t, cache.writeCatalog(t.Context(), v, catalogCacheEntry{
		catBytes:    olderCat,
		bundleBytes: olderBundle,
		verifiedTS:  olderTS,
		etag:        `"old-etag"`,
	}))

	gotCat, err := os.ReadFile(cache.catalogPath())
	require.NoError(t, err)
	assert.Equal(t, newerCat, gotCat, "older writeCatalog must not overwrite newer catalog")

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_ = cache.writeCatalog(t.Context(), v, catalogCacheEntry{
				catBytes:    newerCat,
				bundleBytes: newerBundle,
				verifiedTS:  newerTS,
				etag:        `"conc-etag"`,
			})
		})
	}
	wg.Wait()

	gotBytes, gotTS, _, ok := cache.readVerifiedCatalog(t.Context(), v)
	require.True(t, ok)
	assert.Equal(t, newerCat, gotBytes)
	assert.True(t, newerTS.Equal(gotTS))
}

func TestOfficialResolve_FiltersIncompatibleInstrumentations(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	now := time.Now().UTC()

	relBytes := []byte(`{
		"schema_version":1,
		"registry_hash":"0123456789ab",
		"instrumentations":[
			{"name":"ok","target_module":"example.com/ok","module":{"path":"example.com/otelcok","version":"v0.1.0"},"go_min_version":"1.24"},
			{"name":"too-new-go","target_module":"example.com/go","module":{"path":"example.com/otelcgo","version":"v0.1.0"},"go_min_version":"1.26"},
			{"name":"too-new-otelc","target_module":"example.com/otelc","module":{"path":"example.com/otelcotelc","version":"v0.1.0"},"otelc_min_version":"v99.0.0"}
		]
	}`)
	catBytes := []byte(`{
		"schema_version":1,
		"repositories":[
			{"name":"opentelemetry-go-compile-contrib","releases":[{"version":"v0.1.0","registry_hash":"0123456789ab"}]}
		]
	}`)
	catBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, catBytes, now)
	relBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, relBytes, now)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/catalog.json":
			_, _ = w.Write(catBytes)
		case "/catalog.json.sigstore.json":
			_, _ = w.Write(catBundle)
		case "/releases/registry-0123456789ab.json":
			_, _ = w.Write(relBytes)
		case "/releases/registry-0123456789ab.json.sigstore.json":
			_, _ = w.Write(relBundle)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cacheDir := filepath.Join(t.TempDir(), "otelc")
	client := hardenedTestClient(srv)
	res, err := Resolve(t.Context(), ResolveOptions{
		CatalogURL:           srv.URL + "/catalog.json",
		CacheDir:             cacheDir,
		HTTPClient:           client,
		Verifier:             newTestVerifier(t, cacheDir, client, vs),
		OtelcVersion:         "v0.10.0",
		ProjectGoVersion:     "1.24.0",
		AllowBundledFallback: false,
	})
	require.NoError(t, err)
	require.Len(t, res.Instrumentations, 1)
	assert.Equal(t, "ok", res.Instrumentations[0].Name)
}

func TestFetchVerifiedCatalog_InvalidCachedShapeIgnoredBefore304(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second)

	badShape := []byte(`{"schema_version":1,"instrumentations":[]}`)
	badBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, badShape, now)
	goodCat := []byte(`{"schema_version":1,"repositories":[]}`)
	goodBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, goodCat, now)

	var gotIfNoneMatch atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/catalog.json":
			gotIfNoneMatch.Store(r.Header.Get("If-None-Match"))
			_, _ = w.Write(goodCat)
		case "/catalog.json.sigstore.json":
			_, _ = w.Write(goodBundle)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cacheDir := filepath.Join(t.TempDir(), "otelc")
	cache := newCacheStore(cacheDir)
	require.NoError(t, cache.writeCatalog(t.Context(), nil, catalogCacheEntry{
		catBytes:    badShape,
		bundleBytes: badBundle,
		verifiedTS:  now,
		etag:        `"bad-etag"`,
	}))

	client := hardenedTestClient(srv)
	v := newTestVerifier(t, cacheDir, client, vs)
	cat, _, _, fetchErr := (officialClient{
		catalogURL: srv.URL + "/catalog.json",
		httpClient: client,
		cache:      cache,
		verifier:   v,
	}).fetchVerifiedCatalog(t.Context(), time.Time{})
	require.NoError(t, fetchErr)
	assert.Empty(t, gotIfNoneMatch.Load(), "invalid cached catalog shape must not send If-None-Match")
	assert.Empty(t, cat.Repositories)
}

func TestResolve_DefaultEnvNoWarning(t *testing.T) {
	assert.False(t, hasCustomRegistryEntry(parseRegistryEnv(""), DefaultCatalogURL))
	assert.False(t, hasCustomRegistryEntry(parseRegistryEnv(defaultToken), DefaultCatalogURL))
	assert.False(t, hasCustomRegistryEntry(parseRegistryEnv(DefaultCatalogURL), DefaultCatalogURL))
	assert.False(t, hasCustomRegistryEntry(parseRegistryEnv(defaultToken+","+DefaultCatalogURL), DefaultCatalogURL))
	assert.False(
		t,
		hasCustomRegistryEntry(
			parseRegistryEnv("https://explorer.opentelemetry.io/data/otelc/v1/releases/registry-0123456789ab.json"),
			DefaultCatalogURL,
		),
	)
	assert.True(t, hasCustomRegistryEntry(parseRegistryEnv(defaultToken+",/tmp/custom.json"), DefaultCatalogURL))

	t.Setenv(util.EnvOtelcRegistryJSON, defaultToken)
	res, resolveErr := Resolve(t.Context(), ResolveOptions{
		CatalogURL:           "http://127.0.0.1:0/catalog.json",
		CacheDir:             filepath.Join(t.TempDir(), "otelc"),
		AllowBundledFallback: true,
	})
	require.NoError(t, resolveErr)
	assert.NotEmpty(t, res.Instrumentations)
}

func TestVerifier_InMemoryRefreshedRootAndCacheless(t *testing.T) {
	oldVS, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	newVS, err := ca.NewVirtualSigstore()
	require.NoError(t, err)

	payload := []byte(`{"schema_version":1,"repositories":[]}`)
	bundleBytes := signTestPayload(t, newVS, SigstoreWorkflowSAN, payload, time.Now().UTC())

	var refreshCalls atomic.Int32
	v := &Verifier{
		CacheDir:          "",
		EmbeddedMaterial:  oldVS,
		disableSCTForTest: true,
		RefreshTUF: func(_ context.Context, _ string, _ *http.Client) (root.TrustedMaterial, error) {
			refreshCalls.Add(1)
			return newVS, nil
		},
	}

	_, err = v.VerifyBundle(t.Context(), payload, bundleBytes, true)
	require.NoError(t, err)
	assert.Equal(t, int32(1), refreshCalls.Load())
	assert.NotNil(t, v.refreshedRoot)

	// Subsequent verification reuses in-memory refreshedRoot without another refresh.
	_, err = v.VerifyBundle(t.Context(), payload, bundleBytes, false)
	require.NoError(t, err)
	assert.Equal(t, int32(1), refreshCalls.Load())
}

func TestSelectCompatibleRelease(t *testing.T) {
	t.Run("picks highest compatible stable semver regardless of slice order", func(t *testing.T) {
		releases := []CatalogRelease{
			{Version: "v0.1.0", RegistryHash: "aaaaaaaaaaaa"},
			{Version: "v0.3.0", RegistryHash: "cccccccccccc"},
			{Version: "v0.2.0", RegistryHash: "bbbbbbbbbbbb"},
		}
		got, ok := selectCompatibleRelease(releases, "v0.10.0", "1.26.0")
		require.True(t, ok)
		assert.Equal(t, "v0.3.0", got.Version)
	})

	t.Run("skips prereleases", func(t *testing.T) {
		releases := []CatalogRelease{
			{Version: "v0.1.0", RegistryHash: "aaaaaaaaaaaa"},
			{Version: "v0.2.0-rc.1", RegistryHash: "bbbbbbbbbbbb"},
		}
		got, ok := selectCompatibleRelease(releases, "v0.10.0", "1.26.0")
		require.True(t, ok)
		assert.Equal(t, "v0.1.0", got.Version)

		_, ok = selectCompatibleRelease([]CatalogRelease{
			{Version: "v0.2.0-alpha.1", RegistryHash: "bbbbbbbbbbbb"},
		}, "v0.10.0", "1.26.0")
		assert.False(t, ok)
	})

	t.Run("falls back to older compatible version when newest is incompatible", func(t *testing.T) {
		releases := []CatalogRelease{
			{Version: "v0.3.0", RegistryHash: "cccccccccccc", MinGoVersion: "1.99"},
			{Version: "v0.1.0", RegistryHash: "aaaaaaaaaaaa"},
			{Version: "v0.2.0", RegistryHash: "bbbbbbbbbbbb"},
		}
		got, ok := selectCompatibleRelease(releases, "v0.10.0", "1.26.0")
		require.True(t, ok)
		assert.Equal(t, "v0.2.0", got.Version)
	})
}

func TestReadOnlyCacheDir_AllowsReadsWithoutLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory permissions do not block writes on Windows")
	}
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second)
	catBytes := []byte(`{"schema_version":1,"repositories":[]}`)
	catBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, catBytes, now)

	cacheDir := filepath.Join(t.TempDir(), "otelc")
	cache := newCacheStore(cacheDir)
	require.NoError(t, cache.writeCatalog(t.Context(), nil, catalogCacheEntry{
		catBytes:    catBytes,
		bundleBytes: catBundle,
		verifiedTS:  now,
		etag:        `"etag-ro"`,
	}))
	require.NoError(t, os.Remove(filepath.Join(cacheDir, "cache.lock")))
	require.NoError(t, os.Chmod(cacheDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(cacheDir, 0o700) })

	v := newTestVerifier(t, cacheDir, nil, vs)
	gotBytes, gotTS, gotETag, ok := cache.readVerifiedCatalog(t.Context(), v)
	require.True(t, ok)
	assert.Equal(t, catBytes, gotBytes)
	assert.True(t, now.Equal(gotTS))
	assert.Equal(t, `"etag-ro"`, gotETag)

	// Exclusive write lock must still fail on a read-only cache directory.
	err = cache.writeCatalog(t.Context(), v, catalogCacheEntry{
		catBytes:    catBytes,
		bundleBytes: catBundle,
		verifiedTS:  now.Add(time.Second),
		etag:        `"etag-new"`,
	})
	require.Error(t, err)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestVerifier_SingleTUFRefreshOnFailureWithCacheDir(t *testing.T) {
	oldVS, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	newVS, err := ca.NewVirtualSigstore()
	require.NoError(t, err)

	payload := []byte(`{"schema_version":1,"repositories":[]}`)
	bundleBytes := signTestPayload(t, newVS, SigstoreWorkflowSAN, payload, time.Now().UTC())

	var rootRequests atomic.Int32
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/root.json") || strings.Contains(req.URL.Path, ".root.json") {
				rootRequests.Add(1)
			}
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}),
	}

	v := &Verifier{
		CacheDir:          filepath.Join(t.TempDir(), "otelc"),
		HTTPClient:        client,
		EmbeddedMaterial:  oldVS,
		disableSCTForTest: true,
	}

	_, err = v.VerifyBundle(t.Context(), payload, bundleBytes, true)
	require.Error(t, err)
	afterFirst := rootRequests.Load()
	assert.Equal(t, int32(1), afterFirst, "failed TUF refresh must not fall through to a second in-memory TUF attempt")

	// Subsequent VerifyBundle with allowTUFRefresh=true must not make any more TUF requests.
	_, err = v.VerifyBundle(t.Context(), payload, bundleBytes, true)
	require.Error(t, err)
	assert.Equal(t, afterFirst, rootRequests.Load())
}

func TestPersistTUFDirIfNewer_NoRollback(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "otelc")
	tufDir := filepath.Join(cacheDir, "tuf")
	tufSub := tuf.URLToPath(tuf.DefaultMirror)
	require.NoError(t, os.MkdirAll(filepath.Join(tufDir, tufSub), cacheDirPerm))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(tufDir, tufSub, "timestamp.json"), []byte(`{"signed":{"version":10}}`), 0o600),
	)
	require.NoError(t, os.WriteFile(filepath.Join(tufDir, tufSub, "trusted_root.json"), []byte("newer"), 0o600))

	olderTmp := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(olderTmp, tufSub), cacheDirPerm))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(olderTmp, tufSub, "timestamp.json"), []byte(`{"signed":{"version":5}}`), 0o600),
	)
	require.NoError(t, os.WriteFile(filepath.Join(olderTmp, tufSub, "trusted_root.json"), []byte("older"), 0o600))

	require.NoError(t, persistTUFDirIfNewer(t.Context(), cacheDir, olderTmp, tufDir))
	gotRoot, err := os.ReadFile(filepath.Join(tufDir, tufSub, "trusted_root.json"))
	require.NoError(t, err)
	assert.Equal(t, "newer", string(gotRoot))

	// Equal version must also skip overwriting disk.
	equalTmp := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(equalTmp, tufSub), cacheDirPerm))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(equalTmp, tufSub, "timestamp.json"), []byte(`{"signed":{"version":10}}`), 0o600),
	)
	require.NoError(t, os.WriteFile(filepath.Join(equalTmp, tufSub, "trusted_root.json"), []byte("equal"), 0o600))
	require.NoError(t, persistTUFDirIfNewer(t.Context(), cacheDir, equalTmp, tufDir))
	gotRoot, err = os.ReadFile(filepath.Join(tufDir, tufSub, "trusted_root.json"))
	require.NoError(t, err)
	assert.Equal(t, "newer", string(gotRoot))

	newerTmp := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(newerTmp, tufSub), cacheDirPerm))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(newerTmp, tufSub, "timestamp.json"), []byte(`{"signed":{"version":12}}`), 0o600),
	)
	require.NoError(t, os.WriteFile(filepath.Join(newerTmp, tufSub, "trusted_root.json"), []byte("newest"), 0o600))

	require.NoError(t, persistTUFDirIfNewer(t.Context(), cacheDir, newerTmp, tufDir))
	gotRoot, err = os.ReadFile(filepath.Join(tufDir, tufSub, "trusted_root.json"))
	require.NoError(t, err)
	assert.Equal(t, "newest", string(gotRoot))
}

func TestResolve_OfficialReleaseURLVerified(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second)

	relBytes := []byte(`{
		"schema_version":1,
		"registry_hash":"0123456789ab",
		"instrumentations":[
			{"name":"ok","target_module":"example.com/ok","module":{"path":"example.com/otelcok","version":"v0.1.0"},"go_min_version":"1.24"},
			{"name":"too-new","target_module":"example.com/new","module":{"path":"example.com/otelcnew","version":"v0.1.0"},"go_min_version":"1.27"}
		]
	}`)
	relBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, relBytes, now)

	var tampered atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/registry-0123456789ab.json":
			if tampered.Load() {
				_, _ = w.Write([]byte(`{"schema_version":1,"registry_hash":"0123456789ab","instrumentations":[]}`))
				return
			}
			_, _ = w.Write(relBytes)
		case "/releases/registry-0123456789ab.json.sigstore.json":
			_, _ = w.Write(relBundle)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	relURL := srv.URL + "/releases/registry-0123456789ab.json"
	t.Setenv(util.EnvOtelcRegistryJSON, relURL)

	cacheDir := filepath.Join(t.TempDir(), "otelc")
	client := hardenedTestClient(srv)
	res, err := Resolve(t.Context(), ResolveOptions{
		CatalogURL:       srv.URL + "/catalog.json",
		CacheDir:         cacheDir,
		HTTPClient:       client,
		Verifier:         newTestVerifier(t, cacheDir, client, vs),
		ProjectGoVersion: "1.24.0",
	})
	require.NoError(t, err)
	require.Len(t, res.Instrumentations, 1)
	assert.Equal(t, "ok", res.Instrumentations[0].Name)

	// Without cache, tampered payload for an official release URL must fail Sigstore verification.
	tampered.Store(true)
	emptyCache := filepath.Join(t.TempDir(), "otelc-empty")
	_, err = Resolve(t.Context(), ResolveOptions{
		CatalogURL: srv.URL + "/catalog.json",
		CacheDir:   emptyCache,
		HTTPClient: client,
		Verifier:   newTestVerifier(t, emptyCache, client, vs),
	})
	require.Error(t, err)
}

func TestWithDirLock_CancelsAndTimesOut(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "otelc")
	require.NoError(t, os.MkdirAll(cacheDir, cacheDirPerm))

	lockPath := filepath.Join(cacheDir, "cache.lock")
	holder := flock.New(lockPath)
	require.NoError(t, holder.Lock())
	defer func() { _ = holder.Unlock() }()

	// Blocked write lock exits on context timeout without waiting forever.
	writeCtx, cancelWrite := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancelWrite()
	err := withDirWriteLock(writeCtx, cacheDir, func() error {
		t.Fatal("write callback must not run while lock is held")
		return nil
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// Blocked read lock exits on context cancellation and treats read as a cache miss.
	readCtx, cancelRead := context.WithCancel(t.Context())
	cancelRead()
	err = withDirReadLock(readCtx, cacheDir, func() error {
		t.Fatal("read callback must not run when context is cancelled")
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)

	cache := newCacheStore(cacheDir)
	_, _, _, ok := cache.readVerifiedCatalog(readCtx, NewVerifier(cacheDir, nil))
	assert.False(t, ok)

	// Unlocking releases the lock and leaves cache.lock on disk.
	require.NoError(t, holder.Unlock())
	ran := false
	require.NoError(t, withDirWriteLock(t.Context(), cacheDir, func() error {
		ran = true
		return nil
	}))
	assert.True(t, ran)
	assert.FileExists(t, lockPath)
}

func TestFetchVerifiedCatalog_OfflineCacheFallbackOnServerError(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second)

	catBytes := []byte(`{"schema_version":1,"repositories":[{"name":"cached-repo","releases":[]}]}`)
	catBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, catBytes, now)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream error", http.StatusInternalServerError)
	}))
	defer srv.Close()

	cacheDir := filepath.Join(t.TempDir(), "otelc")
	cache := newCacheStore(cacheDir)
	client := hardenedTestClient(srv)
	v := newTestVerifier(t, cacheDir, client, vs)
	verifiedTS, err := v.VerifyBundle(t.Context(), catBytes, catBundle, false)
	require.NoError(t, err)
	require.NoError(t, cache.writeCatalog(t.Context(), v, catalogCacheEntry{
		catBytes:    catBytes,
		bundleBytes: catBundle,
		verifiedTS:  verifiedTS,
	}))

	oc := officialClient{catalogURL: srv.URL + "/catalog.json", httpClient: client, cache: cache, verifier: v}
	cat, gotTS, warns, err := oc.fetchVerifiedCatalog(t.Context(), verifiedTS)
	require.NoError(t, err)
	require.Len(t, cat.Repositories, 1)
	assert.Equal(t, "cached-repo", cat.Repositories[0].Name)
	assert.True(t, verifiedTS.Equal(gotTS))
	require.Len(t, warns, 1)
	assert.Contains(t, warns[0], "using verified cached catalog")
}

func TestFetchVerifiedCatalog_IgnoresControlCharETag(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second)

	catBytes := []byte(`{"schema_version":1,"repositories":[]}`)
	catBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, catBytes, now)

	var gotIfNoneMatch atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/catalog.json":
			gotIfNoneMatch.Store(r.Header.Get("If-None-Match"))
			_, _ = w.Write(catBytes)
		case "/catalog.json.sigstore.json":
			_, _ = w.Write(catBundle)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cacheDir := filepath.Join(t.TempDir(), "otelc")
	cache := newCacheStore(cacheDir)
	client := hardenedTestClient(srv)
	v := newTestVerifier(t, cacheDir, client, vs)
	verifiedTS, err := v.VerifyBundle(t.Context(), catBytes, catBundle, false)
	require.NoError(t, err)
	require.NoError(t, cache.writeCatalog(t.Context(), v, catalogCacheEntry{
		catBytes:    catBytes,
		bundleBytes: catBundle,
		verifiedTS:  verifiedTS,
		etag:        "\"bad\r\nX-Injected: 1\"",
	}))

	oc := officialClient{catalogURL: srv.URL + "/catalog.json", httpClient: client, cache: cache, verifier: v}
	_, _, _, err = oc.fetchVerifiedCatalog(t.Context(), time.Time{})
	require.NoError(t, err)
	assert.Empty(t, gotIfNoneMatch.Load())
}

func TestVerifyBundle_UnsignedOrCorruptAndExpired(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	payload := []byte(`{"schema_version":1,"repositories":[]}`)
	v := newTestVerifier(t, t.TempDir(), nil, vs)

	_, err = v.VerifyBundle(t.Context(), payload, []byte(`{corrupt`), false)
	require.ErrorContains(t, err, "decoding sigstore bundle")

	_, err = v.VerifyBundle(t.Context(), payload, []byte(`{}`), false)
	require.Error(t, err)

	// VirtualSigstore leaf cert is short-lived; signing 2h in the past fails validity check.
	expiredBundle := signTestPayload(t, vs, SigstoreWorkflowSAN, payload, time.Now().UTC().Add(-2*time.Hour))
	_, err = v.VerifyBundle(t.Context(), payload, expiredBundle, false)
	require.Error(t, err)
}

func TestWriteCatalog_StaleEmbeddedWithCachedTUF(t *testing.T) {
	oldVS, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	newVS, err := ca.NewVirtualSigstore()
	require.NoError(t, err)

	olderCat := []byte(`{"schema_version":1,"repositories":[{"name":"older","releases":[]}]}`)
	olderBundle := signTestPayload(t, newVS, SigstoreWorkflowSAN, olderCat, time.Now().UTC())
	time.Sleep(1100 * time.Millisecond)
	newerCat := []byte(`{"schema_version":1,"repositories":[{"name":"newer","releases":[]}]}`)
	newerBundle := signTestPayload(t, newVS, SigstoreWorkflowSAN, newerCat, time.Now().UTC())

	cacheDir := filepath.Join(t.TempDir(), "otelc")
	cache := newCacheStore(cacheDir)
	v := &Verifier{
		CacheDir:          cacheDir,
		EmbeddedMaterial:  oldVS,
		disableSCTForTest: true,
		LoadCachedTUF: func(_ string) (root.TrustedMaterial, error) {
			return newVS, nil
		},
	}

	newerTS, err := v.VerifyBundle(t.Context(), newerCat, newerBundle, false)
	require.NoError(t, err)
	olderTS, err := v.VerifyBundle(t.Context(), olderCat, olderBundle, false)
	require.NoError(t, err)

	require.NoError(t, cache.writeCatalog(t.Context(), v, catalogCacheEntry{
		catBytes:    newerCat,
		bundleBytes: newerBundle,
		verifiedTS:  newerTS,
	}))
	require.NoError(t, cache.writeCatalog(t.Context(), v, catalogCacheEntry{
		catBytes:    olderCat,
		bundleBytes: olderBundle,
		verifiedTS:  olderTS,
	}))

	gotCat, err := os.ReadFile(cache.catalogPath())
	require.NoError(t, err)
	assert.Equal(t, newerCat, gotCat)
}

func TestParseBundledMeta_RejectsBlankAndMalformed(t *testing.T) {
	_, _, err := parseBundledMeta(
		[]byte(`{"registry_hash":"0123456789ab","version":"v0.1.0","bundled_trust_timestamp":"   "}`),
	)
	require.ErrorContains(t, err, "empty")

	_, _, err = parseBundledMeta(
		[]byte(`{"registry_hash":"0123456789ab","version":"v0.1.0","bundled_trust_timestamp":"not-a-timestamp"}`),
	)
	require.ErrorContains(t, err, "parsing bundled_trust_timestamp")
}

func TestParseOfficialReleaseURL_RejectsUserInfo(t *testing.T) {
	_, ok := parseOfficialReleaseURL(
		"https://user:pass@explorer.opentelemetry.io/data/otelc/v1/releases/registry-0123456789ab.json",
		DefaultCatalogURL,
	)
	assert.False(t, ok)
}

func TestTUFFetchers(t *testing.T) {
	_, err := (&offlineTUFFetcher{}).DownloadFile("https://example.com/root.json", 1024, time.Second)
	require.ErrorContains(t, err, "network disabled")

	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	fetcher := &hardenedTUFFetcher{ctx: t.Context(), client: hardenedTestClient(srv)}

	_, err = fetcher.DownloadFile("http://example.com/1.root.json", 1024, time.Second)
	require.ErrorContains(t, err, "non-HTTPS")

	_, err = fetcher.DownloadFile(srv.URL+"/missing.json", 1024, time.Second)
	require.ErrorContains(t, err, "404")
}
