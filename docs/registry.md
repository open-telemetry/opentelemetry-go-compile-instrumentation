# Instrumentation Registry

`otelc` resolves instrumentation packages from the OpenTelemetry Ecosystem Explorer registry when generating a new `otel.instrumentation.go` file during `otelc pin` or `otelc go build`.

## Official Registry Resolution and Security

By default, `otelc` fetches the official catalog and per-release registries over HTTPS and verifies each payload with Sigstore before parsing or caching it.

### Resolution Flow

1. Fetch `https://explorer.opentelemetry.io/data/otelc/v1/catalog.json` and `catalog.json.sigstore.json`, then verify the Sigstore bundle.
2. For each repository in the catalog, pick the highest compatible stable SemVer release (skipping prereleases) that satisfies `min_otelc_version` and `min_go_version` for the current `otelc` binary and Go compiler version (`go env GOVERSION`, falling back to `go.mod`).
3. Fetch `releases/registry-<12-hex>.json` relative to the catalog URL (where `<12-hex>` matches `^[0-9a-f]{12}$`) along with its `.sigstore.json` bundle, verify the bundle, and confirm the payload's `registry_hash` matches the requested hash.
4. Validate each instrumentation entry and filter by `go_min_version` (against the minimum Go compiler version across target modules via `go env GOVERSION`, falling back to `go.mod`) and `otelc_min_version`.
5. Resolve conflicts for each `target_module`, including empty ones, across repositories and registries. Rank matching entries by `module.path` (`go.opentelemetry.io/otelc-contrib/`, `go.opentelemetry.io/contrib/`, `go.opentelemetry.io/`, then alphabetical order) and keep only those in the winning `(repository, group)` pair.

### Sigstore Verification and Trust Roots

`otelc` verifies every official catalog and release `.sigstore.json` bundle with `sigstore-go`. Verification requires:

- Fulcio OIDC issuer `https://token.actions.githubusercontent.com` and exact workflow Subject Alternative Name (SAN) `https://github.com/open-telemetry/opentelemetry-ecosystem-explorer/.github/workflows/build-otelc-registry.yml@refs/heads/main`.
- At least 1 Rekor transparency log entry, 1 observer timestamp, and 1 Signed Certificate Timestamp (SCT).

`otelc` checks trust roots in order:

1. The embedded `trusted_root.json` compiled into `otelc`.
2. The local TUF cache at `<UserCacheDir>/otelc/tuf`.
3. An online TUF refresh, attempted at most once per CLI invocation if both the embedded and cached roots fail. If the cache directory is missing or read-only, `otelc` falls back to an in-memory TUF client.

Offline cache reads never make network requests or spend the once-per-invocation TUF refresh budget.

### Anti-Rollback Protection

`otelc` sets a minimum allowed catalog timestamp from the newer of two values: the embedded `bundled_trust_timestamp` and the Sigstore-verified timestamp of any valid cached catalog. It rejects remote catalogs with an older verified timestamp.

Before persisting refreshed TUF metadata to `<UserCacheDir>/otelc/tuf`, `otelc` compares `signed.version` in `timestamp.json` on disk against the refreshed copy and skips the write if disk holds an equal or newer version.

### Network and Cache Hardening

Official catalog, official release, and TUF requests require `https://`. The HTTP client sets a 15-second request timeout, 10-second dial and TLS handshake timeouts, and a 5-redirect limit, rejecting HTTPS-to-HTTP downgrades. `otelc` caps response sizes at 10 MiB for registry and catalog JSON and 1 MiB for `.sigstore.json` bundles.

Cache writes under `<UserCacheDir>/otelc/` use atomic file replacement with `0700` directory permissions and `0600` file permissions. Concurrent processes coordinate through separate `cache.lock` and `tuf.lock` advisory file locks (5-second timeout, 50 ms retry) so TUF verification during a catalog write cannot deadlock.

### Caching and Offline Fallback

When a valid cached catalog meets the anti-rollback timestamp floor, `otelc` sends its `ETag` in `If-None-Match` and reuses the cached catalog on `304 Not Modified`.

On non-404 network errors or HTTP 5xx responses, `otelc` reuses the verified cached catalog with a warning if its verified timestamp is at least `bundled_trust_timestamp`. When the official registry is unreachable or returns HTTP 404 and no usable verified cache exists, `otelc` falls back to the embedded `opentelemetry-go-compile-contrib` snapshot and prints a warning.

## Configuring Registries with `OTELC_REGISTRY_JSON`

Set `OTELC_REGISTRY_JSON` to a comma-separated list of registry sources to override or extend the default official catalog:

```sh
# Extend the Sigstore-verified official registry with a local custom registry
export OTELC_REGISTRY_JSON="default,/path/to/custom-registry.json"

# Combine the official registry with a custom HTTPS registry
export OTELC_REGISTRY_JSON="default,https://example.com/otelc-registry.json"
```

Supported entry forms:

- `default` or `https://explorer.opentelemetry.io/data/otelc/v1/catalog.json` resolves the official Sigstore-verified catalog. Repeated entries are deduplicated.
- Official release URLs (`https://explorer.opentelemetry.io/data/otelc/v1/releases/registry-<12-hex>.json`) resolve a pinned official release snapshot. `otelc` verifies their Sigstore bundles and `registry_hash` values and emits no custom-registry warning.
- Local file paths and custom `http://` or `https://` URLs load flat registry JSON without Sigstore verification, and `otelc` prints a warning to `stderr` whenever any custom entry is present. Errors on custom entries fail the command without falling back to the bundled snapshot. `otelc` still runs schema validation, entry validation, and Go/`otelc` version filtering on custom entries.

## Custom Registry JSON Format

Custom registries must use the flat release registry format (`schema_version: 1` and an `instrumentations` array). `otelc` rejects the multi-repository `catalog.json` format (any file with a `repositories` field).

### Example

```json
{
  "schema_version": 1,
  "instrumentations": [
    {
      "name": "my-custom-http",
      "display_name": "Custom HTTP Instrumentation",
      "description": "Instruments internal HTTP client calls",
      "stability": "stable",
      "target_module": "net/http",
      "group": "http",
      "module": {
        "path": "example.com/otel/instrumentation/net/http/otelhttp",
        "version": "v0.1.0"
      },
      "go_min_version": "1.24",
      "otelc_min_version": "v0.10.0"
    }
  ]
}
```

### Field Reference and Validation Rules

| Field               | Required | Description and Validation                                                                                                                                                  |
| ------------------- | -------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `schema_version`    | Yes      | Must be `1`.                                                                                                                                                                |
| `instrumentations`  | Yes      | Array of instrumentation entries (cannot be `null` or omitted).                                                                                                             |
| `name`              | No       | Unique identifier for the instrumentation entry.                                                                                                                            |
| `display_name`      | No       | Display name.                                                                                                                                                               |
| `description`       | No       | Short summary of what the instrumentation covers.                                                                                                                           |
| `stability`         | No       | Stability level (for example, `stable` or `development`).                                                                                                                   |
| `target_module`     | No       | Target Go import path or module path matched against build dependencies. Non-empty values must pass `module.CheckImportPath`. An empty `target_module` matches every build. |
| `group`             | No       | Logical grouping name.                                                                                                                                                      |
| `module.path`       | Yes      | Go module path of the instrumentation package, validated with `module.Check`.                                                                                               |
| `module.version`    | Yes      | Exact Go module SemVer (for example, `v0.1.0`), validated with `module.Check`. Rejects pseudo-versions.                                                                     |
| `go_min_version`    | No       | Minimum Go compiler version required (checked via `go env GOVERSION`, falling back to `go.mod`, for example `1.24`).                                                        |
| `otelc_min_version` | No       | Minimum `otelc` version required (for example, `v0.10.0`).                                                                                                                  |

`otelc` skips invalid entries with a warning and keeps the valid entries from the same registry.

## See Also

- [External Configuration Sources](external-configuration.md): `otel.instrumentation.go` tool files and `otelc pin`.
- [Configuration and Fine-Tuning](configuration.md): scoping and filtering instrumentation.
