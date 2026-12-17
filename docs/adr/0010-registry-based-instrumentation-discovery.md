# 10. Registry-based instrumentation discovery

Date: 2026-12-17

## Status

Proposed

## Context

`otelc` currently reads available instrumentation packages from a build-time manifest
(`gen-manifest`), which [ADR-0007](0007-migrate-instrumentations-to-contrib.md) noted was
temporary until Ecosystem Explorer registry discovery was ready. Because discovery relies on a
static list, adding an instrumentation, bumping a contrib version, or supporting a third-party
package requires a new `otelc` release.

The [original registry RFC](https://docs.google.com/document/d/1pXCHgbSNQnk23W26xG3xPtfrtLNFy-NBI_zZXukoYOA)
proposed hosting a single registry file on `opentelemetry.io`. Since then, publishing moved to
`opentelemetry-ecosystem-explorer` (`https://explorer.opentelemetry.io/data/otelc/v1/`), and the
single file split into a catalog plus per-release registry files, each paired with a `.sigstore.json`
bundle.

## Registry Formats

### Catalog (`catalog.json`)

Lists repositories, stable releases, compatibility bounds, and content hashes:

```json
{
  "schema_version": 1,
  "repositories": [
    {
      "name": "opentelemetry-go-compile-contrib",
      "releases": [
        {
          "version": "v0.1.0",
          "registry_hash": "a1b2c3d4e5f6",
          "min_otelc_version": "v0.1.0",
          "min_go_version": "1.24"
        }
      ]
    }
  ]
}
```

`registry_hash` is the first 12 lowercase hex characters of the release file's SHA-256 digest.
Catalog files must not contain top-level `registry_hash` or `instrumentations` fields.

### Release and custom registry (`releases/registry-<hash>.json`)

Holds a flat list of instrumentation entries (also used directly by custom registries):

```json
{
  "schema_version": 1,
  "registry_hash": "a1b2c3d4e5f6",
  "instrumentations": [
    {
      "name": "instrumentation-net-http-otelchttp-client",
      "display_name": "net/http client",
      "description": "Instruments outbound HTTP requests.",
      "stability": "development",
      "target_module": "net/http",
      "group": "net/http",
      "module": {
        "path": "go.opentelemetry.io/otelc-contrib/instrumentation/net/http/otelchttp/client",
        "version": "v0.1.0"
      },
      "go_min_version": "1.24",
      "otelc_min_version": "v0.1.0"
    }
  ]
}
```

An empty `target_module` (`""`) applies to every build (for example, SDK initialization). Release
and custom registries must not contain a top-level `repositories` field.

## Decision

1. `otelc` resolves `catalog.json`, picks the highest compatible stable semver release per
   repository (skipping prereleases), and fetches its `releases/registry-<hash>.json`. Verified
   responses are cached locally with conditional `ETag` validation. On transient network or 5xx
   errors, `otelc` falls back to a verified cached catalog if one is on disk and not older than
   the embedded trust floor, or otherwise to a bundled snapshot kept current by scheduled CI.

2. `OTELC_REGISTRY_JSON` accepts a `GOPROXY`-style comma-separated list with a `default` sentinel
   so users can extend or replace the official registry with local files or HTTP(S) URLs using the
   flat release format. Custom entries skip signature verification, warn on `stderr`, and fail on
   error rather than falling back to the bundled snapshot.

3. Releases and entries are filtered against the running `otelc` version and the project's Go
   version (from the Go toolchain, falling back to `go.mod`, taking the lowest version across
   multi-module workspaces). Module paths, versions, and import paths are validated offline, and
   malformed entries are skipped with a warning. When multiple entries compete for the same
   `target_module` (including `""`), `otelc` ranks them by `module.path` prefix
   (`go.opentelemetry.io/otelc-contrib/` > `go.opentelemetry.io/contrib/` >
   `go.opentelemetry.io/` > lexicographical, with later `OTELC_REGISTRY_JSON` entries winning
   identical `module.path` ties) and keeps all entries in the winning `(repository, group)` pair.

4. Interactive and non-interactive `otelc pin` plus `autoPin`
   ([ADR-0005](0005-import-driven-instrumentation-selection.md)) share one dependency discovery
   path. `OTELC_AUTOPIN_TRUSTED_MODULES` (`go.opentelemetry.io/**` by default) gates automatic
   pinning from the official registry; `otelc search` and interactive selection follow in later
   PRs.

5. Official catalog and release files are verified via `.sigstore.json` bundles before JSON
   parsing, pinning the GitHub Actions OIDC issuer and the exact Ecosystem Explorer workflow
   identity, plus Rekor transparency log, SCT, and observer timestamps. Catalogs older than the
   embedded trust floor or verified cached catalog are rejected, and release fetches check that
   the `registry_hash` field matches the requested hash to prevent cross-release file swapping.

   Because `cmd/go` spawns `otelc -toolexec` 1,200 to 1,400 times per cold build
   ([#2057](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/2057)),
   linking `sigstore-go` (`v1.3.0`) adds +175 packages, +7 MB, and +2.4 ms per spawn (+28%) on
   `main` (which still includes `otelconf/x`). Measured on top of #2057 (without `otelconf/x`),
   `sigstore-go` adds +336 packages (279 to 615), +12.75 MB (22.49 MB to 35.24 MB), and +2.55 ms
   per spawn (3.34 ms to 5.89 ms, +76%). Maintainers need to pick one verification approach before
   merging:
   - **Option A (`sigstore-go` in `otelc`):** Full Sigstore and live TUF root rotation with zero
     custom crypto, accepting the binary size and `-toolexec` startup cost.
   - **Option B (Go-stdlib `.sigstore.json` verifier):** Keeps upstream `.sigstore.json` bundles
     with zero new dependencies and no `-toolexec` regression, but requires maintaining our own
     crypto verification code and drops live TUF rotation in favor of an
     embedded trust root updated via CI and releases.
   - **Option C (Separate `otelc-toolexec` binary):** Keeps `sigstore-go` in `otelc` while moving
     the compile-time hook into a thin `otelc-toolexec` binary. Eliminates `-toolexec` overhead
     without custom crypto, at the cost of shipping two binaries (affecting `go install` and
     drop-in `-toolexec` flags).
   - **Option D (Plain Ed25519 signatures in `ecosystem-explorer`):** Verifies signatures with
     lightweight Go stdlib (`crypto/ed25519`) code, adding zero dependencies and zero `-toolexec`
     overhead with no UX change. However, we would have to maintain and rotate an Ed25519 signing
     key in `ecosystem-explorer` ourselves instead of using keyless GitHub OIDC, which was already
     rejected in the original RFC and is listed here only for completeness.

## Consequences

- Adding or updating instrumentations, contrib versions, or third-party registries no longer
  requires an `otelc` release, and we can retire `gen-manifest` and the static manifest.
- Offline or air-gapped builds fall back to the bundled snapshot or `OTELC_REGISTRY_JSON`.
- Maintainers need to pick Option A, B, C, or D for signature verification before merging.
