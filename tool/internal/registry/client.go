// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
)

const defaultToken = "default"

// Resolve loads instrumentation entries from OTELC_REGISTRY_JSON or the official
// Sigstore-verified Ecosystem Explorer registry, with bundled fallback when allowed.
func Resolve(ctx context.Context, opts ResolveOptions) (*ResolveResult, error) {
	rawEnv := strings.TrimSpace(os.Getenv(util.EnvOtelcRegistryJSON))
	entries := parseRegistryEnv(rawEnv)
	catalogURL := opts.CatalogURL
	if catalogURL == "" {
		catalogURL = DefaultCatalogURL
	}
	if hasCustomRegistryEntry(entries, catalogURL) {
		_, _ = fmt.Fprintf(
			os.Stderr,
			"WARNING: %s is set (%q); custom registries skip Sigstore verification.\n",
			util.EnvOtelcRegistryJSON,
			rawEnv,
		)
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = NewHardenedHTTPClient()
	}
	cache := newCacheStore(opts.CacheDir)
	verifier := opts.Verifier
	if verifier == nil {
		verifier = NewVerifier(cache.dir, httpClient)
	}

	oc := officialClient{
		catalogURL: catalogURL,
		httpClient: httpClient,
		cache:      cache,
		verifier:   verifier,
	}

	var all []Instrumentation
	var warnings []string
	seenOfficial := false

	for _, entry := range entries {
		if entry == defaultToken || entry == DefaultCatalogURL {
			if seenOfficial {
				continue
			}
			seenOfficial = true
			insts, warns, err := oc.resolve(ctx, opts)
			warnings = append(warnings, warns...)
			if err != nil {
				return nil, err
			}
			all = append(all, insts...)
			continue
		}

		if hash, ok := parseOfficialReleaseURL(entry, catalogURL); ok {
			insts, warns, err := oc.resolveOfficialReleaseURL(ctx, entry, hash, opts)
			warnings = append(warnings, warns...)
			if err != nil {
				return nil, err
			}
			all = append(all, insts...)
			continue
		}

		insts, warns, err := resolveCustom(ctx, entry, httpClient, opts)
		warnings = append(warnings, warns...)
		if err != nil {
			return nil, err
		}
		all = append(all, insts...)
	}

	return &ResolveResult{
		Instrumentations: resolveTargetConflicts(all),
		Warnings:         warnings,
	}, nil
}

func hasCustomRegistryEntry(entries []string, catalogURL string) bool {
	for _, entry := range entries {
		if entry == defaultToken || entry == DefaultCatalogURL {
			continue
		}
		if _, ok := parseOfficialReleaseURL(entry, catalogURL); ok {
			continue
		}
		return true
	}
	return false
}

func parseOfficialReleaseURL(rawURL, catalogURL string) (string, bool) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != httpsScheme || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	catU, err := url.Parse(catalogURL)
	if err != nil || !strings.EqualFold(u.Host, catU.Host) {
		return "", false
	}
	dir := path.Dir(catU.Path)
	prefix := dir + "/releases/"
	if dir == "/" {
		prefix = "/releases/"
	}
	base := path.Base(u.Path)
	if u.Path != prefix+base {
		return "", false
	}
	if !strings.HasPrefix(base, "registry-") || !strings.HasSuffix(base, ".json") {
		return "", false
	}
	hash := strings.TrimSuffix(strings.TrimPrefix(base, "registry-"), ".json")
	if ValidateRegistryHash(hash) != nil {
		return "", false
	}
	return hash, true
}

func parseRegistryEnv(raw string) []string {
	if raw == "" {
		return []string{defaultToken}
	}
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return []string{defaultToken}
	}
	return out
}

type officialClient struct {
	catalogURL string
	httpClient *http.Client
	cache      *cacheStore
	verifier   *Verifier
}

func (oc officialClient) resolve(ctx context.Context, opts ResolveOptions) ([]Instrumentation, []string, error) {
	if !strings.HasPrefix(oc.catalogURL, "https://") {
		return fallbackOrError(opts, ex.Newf("official catalog URL %q must use https://", oc.catalogURL))
	}

	_, bundledTS, metaErr := loadBundledMeta()
	if metaErr != nil {
		return fallbackOrError(opts, metaErr)
	}

	catalog, _, warnings, err := oc.fetchVerifiedCatalog(ctx, bundledTS)
	if err != nil {
		if errors.Is(err, ErrCatalogNotFound) {
			err = ex.Wrapf(
				ErrCatalogNotFound,
				"registry schema may have changed, please upgrade otelc",
			)
		}
		return fallbackOrError(opts, err)
	}

	var resolved []Instrumentation
	contribResolved := false

	for _, repo := range catalog.Repositories {
		rel, ok := selectCompatibleRelease(repo.Releases, opts.OtelcVersion, opts.ProjectGoVersion)
		if !ok {
			warnings = append(warnings, fmt.Sprintf("no compatible release found in repository %q", repo.Name))
			continue
		}
		if hashErr := ValidateRegistryHash(rel.RegistryHash); hashErr != nil {
			warnings = append(warnings, fmt.Sprintf("repository %q: %v", repo.Name, hashErr))
			continue
		}
		reg, relErr := oc.fetchVerifiedRelease(ctx, rel.RegistryHash)
		if relErr != nil {
			warnings = append(warnings, fmt.Sprintf("repository %q (%q): %v", repo.Name, rel.Version, relErr))
			continue
		}
		valid, entryWarns := filterValidInstrumentations(reg.Instrumentations, repo.Name)
		warnings = append(warnings, entryWarns...)
		compat := FilterCompatibleInstrumentations(valid, opts.OtelcVersion, opts.ProjectGoVersion)
		resolved = append(resolved, withRepository(compat, repo.Name)...)
		if repo.Name == BundledContribRepoName {
			contribResolved = true
		}
	}

	if !contribResolved {
		if !opts.AllowBundledFallback {
			return nil, warnings, ex.Newf("failed to resolve %s from official registry", BundledContribRepoName)
		}
		warnings = append(warnings, fmt.Sprintf("falling back to bundled %s snapshot", BundledContribRepoName))
		bundled, bWarns, bErr := loadBundledInstrumentations(opts.OtelcVersion, opts.ProjectGoVersion)
		warnings = append(warnings, bWarns...)
		if bErr != nil {
			return nil, warnings, bErr
		}
		resolved = append(resolved, bundled...)
	}

	return resolved, warnings, nil
}

func fallbackOrError(opts ResolveOptions, cause error) ([]Instrumentation, []string, error) {
	if !opts.AllowBundledFallback {
		return nil, nil, cause
	}
	bundled, bWarns, bErr := loadBundledInstrumentations(opts.OtelcVersion, opts.ProjectGoVersion)
	warnings := make([]string, 0, 1+len(bWarns))
	warnings = append(
		warnings,
		fmt.Sprintf(
			"official registry unavailable (%v); falling back to bundled %s snapshot",
			cause,
			BundledContribRepoName,
		),
	)
	warnings = append(warnings, bWarns...)
	if bErr != nil {
		return nil, warnings, ex.Join(cause, bErr)
	}
	return bundled, warnings, nil
}

func (oc officialClient) fetchVerifiedCatalog(
	ctx context.Context,
	bundledTS time.Time,
) (*Catalog, time.Time, []string, error) {
	cachedBytes, cachedTS, cachedETag, hasCached := oc.cache.readVerifiedCatalog(ctx, oc.verifier)
	var cachedCatalog *Catalog
	if hasCached {
		var parseErr error
		cachedCatalog, parseErr = ParseCatalog(cachedBytes)
		if parseErr != nil {
			hasCached = false
			cachedTS = time.Time{}
			cachedETag = ""
		}
	}
	if hasControlChar(cachedETag) {
		cachedETag = ""
	}

	minAllowed := maxTimestamp(bundledTS, cachedTS)

	// Only send the etag when cached catalog verified offline AND >= max(bundledTS, cachedTS).
	sendETag := ""
	if hasCached && (minAllowed.IsZero() || !cachedTS.Before(minAllowed)) {
		sendETag = cachedETag
	}

	catBytes, newETag, fetchErr := FetchBytes(ctx, oc.httpClient, oc.catalogURL, MaxJSONBytes, sendETag)
	if errors.Is(fetchErr, ErrNotModified) {
		if !hasCached {
			return nil, time.Time{}, nil, ex.New("received 304 Not Modified without verified cached catalog")
		}
		if !minAllowed.IsZero() && cachedTS.Before(minAllowed) {
			return nil, time.Time{}, nil, ex.New("cached catalog failed anti-rollback check on 304 Not Modified")
		}
		return cachedCatalog, cachedTS, nil, nil
	}
	if errors.Is(fetchErr, ErrNotFound) {
		return nil, time.Time{}, nil, ErrCatalogNotFound
	}
	if fetchErr != nil {
		if hasCached && (bundledTS.IsZero() || !cachedTS.Before(bundledTS)) {
			warn := fmt.Sprintf("official registry unavailable (%v); using verified cached catalog", fetchErr)
			return cachedCatalog, cachedTS, []string{warn}, nil
		}
		return nil, time.Time{}, nil, fetchErr
	}

	bundleBytes, _, bundleErr := FetchBytes(ctx, oc.httpClient, oc.catalogURL+".sigstore.json", MaxBundleBytes, "")
	if bundleErr != nil {
		if !errors.Is(bundleErr, ErrNotFound) && hasCached && (bundledTS.IsZero() || !cachedTS.Before(bundledTS)) {
			warn := fmt.Sprintf("official registry unavailable (%v); using verified cached catalog", bundleErr)
			return cachedCatalog, cachedTS, []string{warn}, nil
		}
		return nil, time.Time{}, nil, bundleErr
	}

	verifiedTS, verifyErr := oc.verifier.VerifyBundle(ctx, catBytes, bundleBytes, true)
	if verifyErr != nil {
		return nil, time.Time{}, nil, verifyErr
	}
	if !minAllowed.IsZero() && verifiedTS.Before(minAllowed) {
		return nil, time.Time{}, nil, ex.Newf(
			"catalog anti-rollback check failed: fetched timestamp %s is older than minimum allowed %s",
			verifiedTS.UTC().Format(time.RFC3339Nano),
			minAllowed.UTC().Format(time.RFC3339Nano),
		)
	}

	// Validate shape BEFORE writing to cache so a release-for-catalog substitution cannot poison cache.
	catalog, parseErr := ParseCatalog(catBytes)
	if parseErr != nil {
		return nil, time.Time{}, nil, parseErr
	}

	writeErr := oc.cache.writeCatalog(ctx, oc.verifier, catalogCacheEntry{
		catBytes:    catBytes,
		bundleBytes: bundleBytes,
		verifiedTS:  verifiedTS,
		etag:        newETag,
	})
	if writeErr != nil {
		// Cache write failure should not block a verified in-memory response.
		_ = writeErr
	}
	return catalog, verifiedTS, nil, nil
}

func hasControlChar(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func (oc officialClient) resolveOfficialReleaseURL(
	ctx context.Context,
	releaseURL, hash string,
	opts ResolveOptions,
) ([]Instrumentation, []string, error) {
	reg, err := oc.fetchVerifiedReleaseFromURL(ctx, releaseURL, hash)
	if err != nil {
		return nil, nil, err
	}
	valid, warnings := filterValidInstrumentations(reg.Instrumentations, releaseURL)
	compat := FilterCompatibleInstrumentations(valid, opts.OtelcVersion, opts.ProjectGoVersion)
	return withRepository(compat, releaseURL), warnings, nil
}

func (oc officialClient) fetchVerifiedRelease(ctx context.Context, hash string) (*ReleaseRegistry, error) {
	releaseURL, err := ReleaseURLForHash(oc.catalogURL, hash)
	if err != nil {
		return nil, err
	}
	return oc.fetchVerifiedReleaseFromURL(ctx, releaseURL, hash)
}

func (oc officialClient) fetchVerifiedReleaseFromURL(
	ctx context.Context,
	releaseURL, hash string,
) (*ReleaseRegistry, error) {
	if cachedBytes, ok := oc.cache.readVerifiedRelease(ctx, oc.verifier, hash); ok {
		if reg, err := ParseReleaseRegistry(cachedBytes, hash); err == nil {
			return reg, nil
		}
	}

	relBytes, _, err := FetchBytes(ctx, oc.httpClient, releaseURL, MaxJSONBytes, "")
	if err != nil {
		return nil, err
	}
	bundleBytes, _, err := FetchBytes(ctx, oc.httpClient, releaseURL+".sigstore.json", MaxBundleBytes, "")
	if err != nil {
		return nil, err
	}

	if _, verifyErr := oc.verifier.VerifyBundle(ctx, relBytes, bundleBytes, true); verifyErr != nil {
		return nil, verifyErr
	}

	// Validate shape and hash BEFORE writing to cache so a swapped release cannot poison cache.
	reg, parseErr := ParseReleaseRegistry(relBytes, hash)
	if parseErr != nil {
		return nil, parseErr
	}

	_ = oc.cache.writeRelease(ctx, hash, relBytes, bundleBytes)
	return reg, nil
}

// ReleaseURLForHash resolves the release registry JSON URL relative to catalogURL.
func ReleaseURLForHash(catalogURL, hash string) (string, error) {
	u, err := url.Parse(catalogURL)
	if err != nil {
		return "", ex.Wrapf(err, "parsing catalog URL")
	}
	relRef, err := url.Parse("releases/registry-" + hash + ".json")
	if err != nil {
		return "", ex.Wrapf(err, "building release URL")
	}
	return u.ResolveReference(relRef).String(), nil
}

func selectCompatibleRelease(releases []CatalogRelease, otelcVersion, projectGoVersion string) (CatalogRelease, bool) {
	var best CatalogRelease
	found := false

	for _, rel := range releases {
		if !semver.IsValid(rel.Version) || semver.Prerelease(rel.Version) != "" {
			continue
		}
		if !IsReleaseCompatible(rel, otelcVersion, projectGoVersion) {
			continue
		}
		if !found || semver.Compare(rel.Version, best.Version) > 0 {
			best = rel
			found = true
		}
	}
	return best, found
}

func resolveCustom(
	ctx context.Context,
	entry string,
	httpClient *http.Client,
	opts ResolveOptions,
) ([]Instrumentation, []string, error) {
	var raw []byte
	var err error
	if strings.HasPrefix(entry, "http://") || strings.HasPrefix(entry, "https://") {
		raw, _, err = FetchBytes(ctx, httpClient, entry, MaxJSONBytes, "")
		if err != nil {
			return nil, nil, ex.Wrapf(err, "fetching custom registry %q", entry)
		}
	} else {
		raw, err = os.ReadFile(entry)
		if err != nil {
			return nil, nil, ex.Wrapf(err, "reading custom registry %q", entry)
		}
	}

	reg, parseErr := ParseReleaseRegistry(raw, "")
	if parseErr != nil {
		return nil, nil, ex.Wrapf(parseErr, "parsing custom registry %q", entry)
	}
	valid, warnings := filterValidInstrumentations(reg.Instrumentations, entry)
	compat := FilterCompatibleInstrumentations(valid, opts.OtelcVersion, opts.ProjectGoVersion)
	return withRepository(compat, entry), warnings, nil
}

func withRepository(insts []Instrumentation, repo string) []Instrumentation {
	for i := range insts {
		insts[i].Repository = repo
	}
	return insts
}

const (
	tierOtelcContrib = iota
	tierOtelContrib
	tierOtel
	tierOther
)

func modulePathTier(modPath string) int {
	switch {
	case modPath == "go.opentelemetry.io/otelc-contrib" || strings.HasPrefix(modPath, "go.opentelemetry.io/otelc-contrib/"):
		return tierOtelcContrib
	case modPath == "go.opentelemetry.io/contrib" || strings.HasPrefix(modPath, "go.opentelemetry.io/contrib/"):
		return tierOtelContrib
	case modPath == "go.opentelemetry.io" || strings.HasPrefix(modPath, "go.opentelemetry.io/"):
		return tierOtel
	default:
		return tierOther
	}
}

type indexedInstrumentation struct {
	inst  Instrumentation
	index int
}

func compareInstrumentationPrecedence(a, b indexedInstrumentation) int {
	if ta, tb := modulePathTier(a.inst.Module.Path), modulePathTier(b.inst.Module.Path); ta != tb {
		return ta - tb
	}
	if a.inst.Module.Path != b.inst.Module.Path {
		return strings.Compare(a.inst.Module.Path, b.inst.Module.Path)
	}
	// When two different sources provide the exact same module.path, prefer the later
	// registry entry (for example, OTELC_REGISTRY_JSON="default,z-override.json").
	if a.inst.Repository != b.inst.Repository {
		return b.index - a.index
	}
	if a.inst.Group != b.inst.Group {
		return strings.Compare(a.inst.Group, b.inst.Group)
	}
	return strings.Compare(a.inst.Name, b.inst.Name)
}

func resolveTargetConflicts(insts []Instrumentation) []Instrumentation {
	if len(insts) == 0 {
		return insts
	}
	byTarget := make(map[string][]indexedInstrumentation)
	for i, inst := range insts {
		byTarget[inst.TargetModule] = append(byTarget[inst.TargetModule], indexedInstrumentation{
			inst:  inst,
			index: i,
		})
	}

	type repoGroup struct {
		repo  string
		group string
	}
	winners := make(map[string]repoGroup, len(byTarget))
	for target, entries := range byTarget {
		slices.SortStableFunc(entries, compareInstrumentationPrecedence)
		winners[target] = repoGroup{
			repo:  entries[0].inst.Repository,
			group: entries[0].inst.Group,
		}
	}

	out := make([]Instrumentation, 0, len(insts))
	for _, inst := range insts {
		w := winners[inst.TargetModule]
		if inst.Repository == w.repo && inst.Group == w.group {
			out = append(out, inst)
		}
	}
	return out
}

func filterValidInstrumentations(insts []Instrumentation, source string) ([]Instrumentation, []string) {
	valid := make([]Instrumentation, 0, len(insts))
	var warnings []string
	for _, inst := range insts {
		if err := ValidateInstrumentation(inst); err != nil {
			warnings = append(
				warnings,
				fmt.Sprintf("skipping malformed instrumentation %q from %q: %v", inst.Name, source, err),
			)
			continue
		}
		valid = append(valid, inst)
	}
	return valid, warnings
}
