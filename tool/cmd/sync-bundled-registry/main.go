// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
	"golang.org/x/mod/semver"

	"go.opentelemetry.io/otelc/tool/internal/registry"
)

func main() {
	if err := run(context.Background()); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "sync-bundled-registry: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	var (
		dataDir         string
		catalogURL      string
		trustedRootOnly bool
	)
	flag.StringVar(&dataDir, "data-dir", "tool/data", "directory containing bundled registry data files")
	flag.StringVar(&catalogURL, "catalog-url", registry.DefaultCatalogURL, "official registry catalog URL")
	flag.BoolVar(&trustedRootOnly, "trusted-root-only", false, "only refresh trusted_root.json from Sigstore TUF")
	flag.Parse()

	httpClient := registry.NewHardenedHTTPClient()

	trustedRootBytes, err := registry.FetchTrustedRootFromTUF(ctx, httpClient)
	if err != nil {
		return fmt.Errorf("fetching trusted_root.json: %w", err)
	}
	if trustedRootOnly {
		return writeFile(filepath.Join(dataDir, "trusted_root.json"), trustedRootBytes)
	}

	trustedMat, err := root.NewTrustedRootFromJSON(trustedRootBytes)
	if err != nil {
		return fmt.Errorf("parsing trusted_root.json: %w", err)
	}
	verifier := registry.NewVerifier("", httpClient)
	verifier.EmbeddedMaterial = trustedMat

	return syncBundledData(ctx, syncConfig{
		dataDir:          dataDir,
		catalogURL:       catalogURL,
		httpClient:       httpClient,
		verifier:         verifier,
		trustedRootBytes: trustedRootBytes,
	})
}

type bundleVerifier interface {
	VerifyBundle(ctx context.Context, payload, sigstoreBundleJSON []byte, allowTUFRefresh bool) (time.Time, error)
}

type syncConfig struct {
	dataDir          string
	catalogURL       string
	httpClient       *http.Client
	verifier         bundleVerifier
	trustedRootBytes []byte
}

func syncBundledData(ctx context.Context, cfg syncConfig) error {
	existingTS, err := readExistingTrustTimestamp(filepath.Join(cfg.dataDir, "bundled-registry.meta.json"))
	if err != nil {
		return err
	}

	catBytes, _, err := registry.FetchBytes(ctx, cfg.httpClient, cfg.catalogURL, registry.MaxJSONBytes, "")
	if err != nil {
		return fmt.Errorf("fetching catalog: %w", err)
	}
	catBundle, _, err := registry.FetchBytes(
		ctx,
		cfg.httpClient,
		cfg.catalogURL+".sigstore.json",
		registry.MaxBundleBytes,
		"",
	)
	if err != nil {
		return fmt.Errorf("fetching catalog bundle: %w", err)
	}

	catTS, err := cfg.verifier.VerifyBundle(ctx, catBytes, catBundle, false)
	if err != nil {
		return fmt.Errorf("verifying catalog bundle: %w", err)
	}
	if !existingTS.IsZero() && catTS.Before(existingTS) {
		return fmt.Errorf(
			"anti-rollback check failed: fetched catalog timestamp %s is older than existing bundled_trust_timestamp %s",
			catTS.UTC().Format(time.RFC3339Nano),
			existingTS.UTC().Format(time.RFC3339Nano),
		)
	}

	cat, err := registry.ParseCatalog(catBytes)
	if err != nil {
		return fmt.Errorf("validating catalog: %w", err)
	}

	latest, err := findLatestContribRelease(cat)
	if err != nil {
		return err
	}
	if hashErr := registry.ValidateRegistryHash(latest.RegistryHash); hashErr != nil {
		return hashErr
	}

	relURL, err := registry.ReleaseURLForHash(cfg.catalogURL, latest.RegistryHash)
	if err != nil {
		return err
	}
	relBytes, _, err := registry.FetchBytes(ctx, cfg.httpClient, relURL, registry.MaxJSONBytes, "")
	if err != nil {
		return fmt.Errorf("fetching release registry: %w", err)
	}
	relBundle, _, err := registry.FetchBytes(ctx, cfg.httpClient, relURL+".sigstore.json", registry.MaxBundleBytes, "")
	if err != nil {
		return fmt.Errorf("fetching release bundle: %w", err)
	}
	if _, verifyErr := cfg.verifier.VerifyBundle(ctx, relBytes, relBundle, false); verifyErr != nil {
		return fmt.Errorf("verifying release bundle: %w", verifyErr)
	}

	reg, parseErr := registry.ParseReleaseRegistry(relBytes, latest.RegistryHash)
	if parseErr != nil {
		return fmt.Errorf("validating release registry: %w", parseErr)
	}
	for _, inst := range reg.Instrumentations {
		if valErr := registry.ValidateInstrumentation(inst); valErr != nil {
			return fmt.Errorf("validating instrumentation %q: %w", inst.Name, valErr)
		}
	}

	meta := registry.BundledMeta{
		RegistryHash:          latest.RegistryHash,
		Version:               latest.Version,
		BundledTrustTimestamp: catTS.UTC().Format(time.RFC3339Nano),
	}
	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding metadata: %w", err)
	}
	metaBytes = append(metaBytes, '\n')

	if writeErr := writeFile(filepath.Join(cfg.dataDir, "trusted_root.json"), cfg.trustedRootBytes); writeErr != nil {
		return writeErr
	}
	if writeErr := writeFile(filepath.Join(cfg.dataDir, "bundled-registry.json"), relBytes); writeErr != nil {
		return writeErr
	}
	return writeFile(filepath.Join(cfg.dataDir, "bundled-registry.meta.json"), metaBytes)
}

func readExistingTrustTimestamp(metaPath string) (time.Time, error) {
	raw, err := os.ReadFile(metaPath)
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("reading existing %s: %w", metaPath, err)
	}
	var meta registry.BundledMeta
	if unmarshalErr := json.Unmarshal(raw, &meta); unmarshalErr != nil {
		return time.Time{}, fmt.Errorf("decoding existing %s: %w", metaPath, unmarshalErr)
	}
	rawTS := strings.TrimSpace(meta.BundledTrustTimestamp)
	if rawTS == "" {
		return time.Time{}, fmt.Errorf("existing %s has empty bundled_trust_timestamp", metaPath)
	}
	ts, parseErr := time.Parse(time.RFC3339Nano, rawTS)
	if parseErr != nil {
		return time.Time{}, fmt.Errorf("parsing existing bundled_trust_timestamp %q: %w", rawTS, parseErr)
	}
	return ts, nil
}

func findLatestContribRelease(cat *registry.Catalog) (registry.CatalogRelease, error) {
	for _, repo := range cat.Repositories {
		if repo.Name != registry.BundledContribRepoName {
			continue
		}
		var best registry.CatalogRelease
		found := false
		for _, rel := range repo.Releases {
			if !semver.IsValid(rel.Version) || semver.Prerelease(rel.Version) != "" {
				continue
			}
			if !found || semver.Compare(rel.Version, best.Version) > 0 {
				best = rel
				found = true
			}
		}
		if found {
			return best, nil
		}
	}
	return registry.CatalogRelease{}, errors.New("opentelemetry-go-compile-contrib release not found in catalog")
}

func writeFile(path string, content []byte) error {
	const perm = 0o644
	return os.WriteFile(path, content, perm)
}
