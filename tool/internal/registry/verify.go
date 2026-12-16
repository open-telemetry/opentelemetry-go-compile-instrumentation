// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/sigstore/sigstore-go/pkg/verify"
	tufmetadata "github.com/theupdateframework/go-tuf/v2/metadata"
	tuffetcher "github.com/theupdateframework/go-tuf/v2/metadata/fetcher"

	"go.opentelemetry.io/otelc/tool/data"
	"go.opentelemetry.io/otelc/tool/ex"
)

// Verifier verifies Sigstore bundles against embedded, cached, or refreshed TUF trust roots.
type Verifier struct {
	OIDCIssuer  string
	WorkflowSAN string
	CacheDir    string
	HTTPClient  *http.Client

	// Injectable hooks for offline unit testing.
	EmbeddedMaterial  root.TrustedMaterial
	LoadCachedTUF     func(tufDir string) (root.TrustedMaterial, error)
	RefreshTUF        func(ctx context.Context, tufDir string, client *http.Client) (root.TrustedMaterial, error)
	disableSCTForTest bool

	tufRefreshed  bool
	refreshedRoot root.TrustedMaterial
}

// NewVerifier creates a Verifier with default OIDC identity pinning and hardened HTTP client.
func NewVerifier(cacheDir string, httpClient *http.Client) *Verifier {
	if httpClient == nil {
		httpClient = NewHardenedHTTPClient()
	}
	return &Verifier{
		OIDCIssuer:  SigstoreOIDCIssuer,
		WorkflowSAN: SigstoreWorkflowSAN,
		CacheDir:    cacheDir,
		HTTPClient:  httpClient,
	}
}

// VerifyBundle verifies payload against sigstoreBundleJSON and returns the earliest
// verified signing timestamp from VerificationResult.VerifiedTimestamps.
// When allowTUFRefresh is false (used for offline cache reads), it never performs
// a network TUF refresh and does not consume the once-per-run refresh budget.
func (v *Verifier) VerifyBundle(
	ctx context.Context,
	payload, sigstoreBundleJSON []byte,
	allowTUFRefresh bool,
) (time.Time, error) {
	var b bundle.Bundle
	if err := json.Unmarshal(sigstoreBundleJSON, &b); err != nil {
		return time.Time{}, ex.Wrapf(err, "decoding sigstore bundle")
	}

	issuer := v.OIDCIssuer
	if issuer == "" {
		issuer = SigstoreOIDCIssuer
	}
	san := v.WorkflowSAN
	if san == "" {
		san = SigstoreWorkflowSAN
	}
	certID, err := verify.NewShortCertificateIdentity(issuer, "", san, "")
	if err != nil {
		return time.Time{}, ex.Wrapf(err, "building certificate identity")
	}

	embedded, err := v.getEmbeddedMaterial()
	if err != nil {
		return time.Time{}, err
	}

	ts, verifyErr := verifyWithMaterial(payload, &b, embedded, certID, v.disableSCTForTest)
	if verifyErr == nil {
		return ts, nil
	}
	lastErr := verifyErr

	if v.refreshedRoot != nil {
		rTS, rErr := verifyWithMaterial(payload, &b, v.refreshedRoot, certID, v.disableSCTForTest)
		if rErr == nil {
			return rTS, nil
		}
		lastErr = rErr
	}
	tufDir := v.tufCacheDir()
	if tufDir != "" {
		if cachedMat, cacheErr := v.loadCachedTUFMaterial(ctx, tufDir); cacheErr == nil {
			cTS, cErr := verifyWithMaterial(payload, &b, cachedMat, certID, v.disableSCTForTest)
			if cErr == nil {
				return cTS, nil
			}
			lastErr = cErr
		}
	}

	if !allowTUFRefresh || v.tufRefreshed {
		return time.Time{}, ex.Wrapf(lastErr, "sigstore verification failed against embedded and cached trust roots")
	}
	v.tufRefreshed = true

	refreshedMat, refreshErr := v.refreshTUFMaterial(ctx, tufDir)
	if refreshErr != nil {
		return time.Time{}, ex.Wrapf(
			ex.Join(lastErr, refreshErr),
			"sigstore verification failed and TUF refresh failed",
		)
	}
	v.refreshedRoot = refreshedMat

	ts, verifyErr = verifyWithMaterial(payload, &b, refreshedMat, certID, v.disableSCTForTest)
	if verifyErr != nil {
		return time.Time{}, ex.Wrapf(verifyErr, "sigstore verification failed after TUF refresh")
	}
	return ts, nil
}

func (v *Verifier) tufCacheDir() string {
	if v.CacheDir == "" {
		return ""
	}
	return filepath.Join(v.CacheDir, "tuf")
}

func (v *Verifier) getEmbeddedMaterial() (root.TrustedMaterial, error) {
	if v.EmbeddedMaterial != nil {
		return v.EmbeddedMaterial, nil
	}
	tr, err := root.NewTrustedRootFromJSON(data.GetTrustedRootJSON())
	if err != nil {
		return nil, ex.Wrapf(err, "loading embedded trusted_root.json")
	}
	return tr, nil
}

func (v *Verifier) loadCachedTUFMaterial(ctx context.Context, tufDir string) (root.TrustedMaterial, error) {
	var tr root.TrustedMaterial
	err := withTUFReadLock(ctx, v.CacheDir, func() error {
		if v.LoadCachedTUF != nil {
			var hookErr error
			tr, hookErr = v.LoadCachedTUF(tufDir)
			return hookErr
		}
		entries, readErr := os.ReadDir(tufDir)
		if readErr != nil || len(entries) == 0 {
			return ex.New("no cached TUF metadata")
		}
		opts := tuf.DefaultOptions().
			WithCachePath(tufDir).
			WithForceCache().
			WithFetcher(&offlineTUFFetcher{})
		var loadErr error
		_, tr, loadErr = loadTrustedRootFromTUF(opts)
		return loadErr
	})
	if err != nil {
		return nil, err
	}
	return tr, nil
}

func (v *Verifier) refreshTUFMaterial(ctx context.Context, tufDir string) (root.TrustedMaterial, error) {
	if v.RefreshTUF != nil {
		return v.RefreshTUF(ctx, tufDir, v.HTTPClient)
	}
	httpClient := v.HTTPClient
	if httpClient == nil {
		httpClient = NewHardenedHTTPClient()
	}
	fetcher := &hardenedTUFFetcher{ctx: ctx, client: httpClient}

	if tufDir != "" {
		if tmpDir, err := os.MkdirTemp("", "otelc-tuf-*"); err == nil {
			defer func() { _ = os.RemoveAll(tmpDir) }()
			return v.refreshTUFMaterialWithCacheDir(ctx, tufDir, tmpDir, fetcher)
		}
	}

	// Cache-less / unwritable-tempdir fallback: run TUF completely in memory.
	opts := tuf.DefaultOptions().
		WithContext(ctx).
		WithDisableLocalCache().
		WithFetcher(fetcher)
	_, tr, err := loadTrustedRootFromTUF(opts)
	return tr, err
}

func (v *Verifier) refreshTUFMaterialWithCacheDir(
	ctx context.Context,
	tufDir, tmpDir string,
	fetcher tuffetcher.Fetcher,
) (root.TrustedMaterial, error) {
	_ = withTUFReadLock(ctx, v.CacheDir, func() error {
		return copyDirFiles(tufDir, tmpDir)
	})
	opts := tuf.DefaultOptions().
		WithContext(ctx).
		WithCachePath(tmpDir).
		WithFetcher(fetcher)
	_, tr, err := loadTrustedRootFromTUF(opts)
	if err != nil {
		return nil, err
	}
	// Best-effort persist back to tufDir under write lock; read-only cache dirs
	// still succeed using the in-memory refreshed root.
	_ = persistTUFDirIfNewer(ctx, v.CacheDir, tmpDir, tufDir)
	return tr, nil
}

func loadTrustedRootFromTUF(opts *tuf.Options) ([]byte, root.TrustedMaterial, error) {
	client, err := tuf.New(opts)
	if err != nil {
		return nil, nil, ex.Wrapf(err, "initializing TUF client")
	}
	targetJSON, err := client.GetTarget("trusted_root.json")
	if err != nil {
		return nil, nil, ex.Wrapf(err, "fetching trusted_root.json via TUF")
	}
	tr, err := root.NewTrustedRootFromJSON(targetJSON)
	if err != nil {
		return nil, nil, ex.Wrapf(err, "parsing trusted_root.json")
	}
	return targetJSON, tr, nil
}

func persistTUFDirIfNewer(ctx context.Context, cacheDir, tmpDir, tufDir string) error {
	return withTUFWriteLock(ctx, cacheDir, func() error {
		diskVer, hasDisk := readTUFTimestampVersion(tufDir)
		newVer, hasNew := readTUFTimestampVersion(tmpDir)
		if !hasNew || (hasDisk && diskVer >= newVer) {
			return nil
		}
		return copyDirFiles(tmpDir, tufDir)
	})
}

func readTUFTimestampVersion(dir string) (int, bool) {
	tsPath := filepath.Join(dir, tuf.URLToPath(tuf.DefaultMirror), "timestamp.json")
	data, err := os.ReadFile(tsPath)
	if err != nil {
		return 0, false
	}
	var meta struct {
		Signed struct {
			Version int `json:"version"`
		} `json:"signed"`
	}
	if unmarshalErr := json.Unmarshal(data, &meta); unmarshalErr != nil || meta.Signed.Version <= 0 {
		return 0, false
	}
	return meta.Signed.Version, true
}

func copyDirFiles(srcDir, dstDir string) error {
	rootDir, err := os.OpenRoot(srcDir)
	if err != nil {
		return err
	}
	defer func() { _ = rootDir.Close() }()
	return filepath.WalkDir(srcDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || !d.Type().IsRegular() {
			return walkErr
		}
		rel, relErr := filepath.Rel(srcDir, path)
		if relErr != nil {
			return relErr
		}
		content, readErr := rootDir.ReadFile(rel)
		if readErr != nil {
			return readErr
		}
		return writeCacheFileAtomic(filepath.Join(dstDir, rel), content)
	})
}

func verifyWithMaterial(
	payload []byte,
	b *bundle.Bundle,
	material root.TrustedMaterial,
	certID verify.CertificateIdentity,
	disableSCTForTest bool,
) (time.Time, error) {
	opts := []verify.VerifierOption{
		verify.WithTransparencyLog(1),
		verify.WithObserverTimestamps(1),
	}
	if !disableSCTForTest {
		opts = append(opts, verify.WithSignedCertificateTimestamps(1))
	}
	sv, err := verify.NewVerifier(material, opts...)
	if err != nil {
		return time.Time{}, ex.Wrapf(err, "creating sigstore verifier")
	}
	policy := verify.NewPolicy(
		verify.WithArtifact(bytes.NewReader(payload)),
		verify.WithCertificateIdentity(certID),
	)
	res, err := sv.Verify(b, policy)
	if err != nil {
		return time.Time{}, ex.Wrapf(err, "verifying sigstore bundle")
	}
	if len(res.VerifiedTimestamps) == 0 {
		return time.Time{}, ex.New("sigstore verification succeeded but returned no verified timestamps")
	}
	earliest := res.VerifiedTimestamps[0].Timestamp
	for _, ts := range res.VerifiedTimestamps[1:] {
		if ts.Timestamp.Before(earliest) {
			earliest = ts.Timestamp
		}
	}
	if earliest.IsZero() {
		return time.Time{}, ex.New("sigstore verification returned zero verified timestamp")
	}
	return earliest, nil
}

// FetchTrustedRootFromTUF fetches trusted_root.json from Sigstore's public-good TUF CDN
// using the provided hardened HTTP client. Used by sync-bundled-registry.
func FetchTrustedRootFromTUF(ctx context.Context, client *http.Client) ([]byte, error) {
	if client == nil {
		client = NewHardenedHTTPClient()
	}
	opts := tuf.DefaultOptions().
		WithContext(ctx).
		WithDisableLocalCache().
		WithFetcher(&hardenedTUFFetcher{ctx: ctx, client: client})
	targetJSON, _, err := loadTrustedRootFromTUF(opts)
	if err != nil {
		return nil, err
	}
	return targetJSON, nil
}

type offlineTUFFetcher struct{}

var _ tuffetcher.Fetcher = (*offlineTUFFetcher)(nil)

func (*offlineTUFFetcher) DownloadFile(_ string, _ int64, _ time.Duration) ([]byte, error) {
	return nil, ex.New("network disabled for offline TUF cache read")
}

type hardenedTUFFetcher struct {
	ctx    context.Context
	client *http.Client
}

var _ tuffetcher.Fetcher = (*hardenedTUFFetcher)(nil)

func (f *hardenedTUFFetcher) DownloadFile(urlPath string, maxLength int64, _ time.Duration) ([]byte, error) {
	if !strings.HasPrefix(urlPath, "https://") {
		return nil, ex.Newf("refusing non-HTTPS TUF URL %q", urlPath)
	}
	req, err := http.NewRequestWithContext(f.ctx, http.MethodGet, urlPath, nil)
	if err != nil {
		return nil, err
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, &tufmetadata.ErrDownloadHTTP{StatusCode: resp.StatusCode, URL: urlPath}
	}
	if maxLength <= 0 {
		maxLength = MaxJSONBytes
	}
	return readBounded(resp.Body, maxLength)
}
