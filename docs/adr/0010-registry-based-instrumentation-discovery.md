# 10. Registry-based instrumentation discovery

Date: 2026-12-17

## Status

Accepted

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
   comparing verification options with `BenchmarkOtelcStartup` (`go1.26.10`, `-count=5`, median):

   | Variant                         | Startup                     | Binary size | `dep-pkgs` |
   | ------------------------------- | --------------------------- | ----------- | ---------- |
   | Base (`c16f6e0b`)               | 4.43 ms/op (`4.31 to 4.55`) | 22.81 MB    | 279        |
   | `sigstore-go` (Option A)        | 7.39 ms/op (`6.62 to 8.38`) | 37.11 MB    | 615        |
   | Lightweight verifier (Option B) | 4.23 ms/op (`4.13 to 4.32`) | 23.64 MB    | 299        |

   Options:
   - **Option A (`sigstore-go` in `otelc`):** Full Sigstore and live TUF root rotation with zero
     custom crypto, but adds +336 packages, +14.30 MB (+62.7%), and +2.96 ms per spawn (+67%).
   - **Option B (Lightweight offline `.sigstore.json` verifier, chosen):** Keeps upstream
     `.sigstore.json` bundles and flat `-toolexec` startup (+20 packages, +0.83 MB / +3.6%,
     4.23 ms/op vs 4.43 ms/op base) by gluing Go stdlib crypto with smaller upstream libraries
     (`cyberphone/json-canonicalization`, `digitorus/pkcs7`, `digitorus/timestamp`,
     `google/certificate-transparency-go`, `transparency-dev/formats`, `transparency-dev/merkle`,
     and `golang.org/x/mod`'s `sumdb/note`) instead of `sigstore-go`, `go-tuf`, and
     `protobuf-specs` (430 fewer lines in `go.mod`/`go.sum` than Option A). Keeps `go 1.26.0`
     compatibility by pinning `digitorus/pkcs7` and `digitorus/timestamp` to their `go 1.13`/`1.16`
     commits (HEAD declares `go 1.27`) and `certificate-transparency-go` to `v1.4.0` (`v1.5.0`
     requires `go 1.26.6`). Drops live TUF for an embedded `trusted_root.json` updated by CI:
     Rekor v2 shards, Fulcio CA, and TSA are pinned in `ecosystem-explorer`'s signing config and
     rotated near the end of Sigstore's grace period so recent `otelc` releases already trust the
     new root.
   - **Option C (Separate `otelc-toolexec` binary):** Keeps `sigstore-go` in `otelc` while moving
     the compile-time hook into a thin `otelc-toolexec` binary. Eliminates `-toolexec` overhead
     without custom verification glue, at the cost of shipping two binaries (affecting `go install`,
     `go get -tool`, release packaging, and `-toolexec` flags).
   - **Option D (Plain Ed25519 signatures in `ecosystem-explorer`):** Verifies signatures with
     lightweight Go stdlib (`crypto/ed25519`) code, adding zero dependencies and zero `-toolexec`
     overhead with no UX change. However, we would have to maintain and rotate an Ed25519 signing
     key in `ecosystem-explorer` ourselves instead of using keyless GitHub OIDC, which was already
     rejected in the original RFC and is listed here only for completeness.
   - **Option E (Data-only Go module via `GOPROXY` and `GOSUMDB`):** Publishes and tags the
     registry as a small data-only Go module (under `go.opentelemetry.io/` or a submodule tag),
     keeping `otelc` a single binary with no `-toolexec` regression and reusing Go's built-in
     `sumdb` verification, `GOMODCACHE`, and corporate `GOPROXY` mirrors without custom crypto or
     TUF rotations. Deferred to avoid blocking this ADR on
     [ecosystem-explorer#1023](https://github.com/open-telemetry/opentelemetry-ecosystem-explorer/pull/1023);
     tracked in
     [#2108](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/issues/2108).

## Consequences

- Adding or updating instrumentations, contrib versions, or third-party registries no longer
  requires an `otelc` release, and we can retire `gen-manifest` and the static manifest.
- Offline or air-gapped builds fall back to the bundled snapshot or `OTELC_REGISTRY_JSON`.
- Option B keeps `otelc` as a single binary on `go 1.26.0` with flat `-toolexec` startup. The
  trade-off is maintaining the glue code around the upstream libraries and shipping a patch
  release for an emergency key compromise or CTFE log switch.
- Option E (a Go-module registry) is tracked in
  [#2108](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/issues/2108).
