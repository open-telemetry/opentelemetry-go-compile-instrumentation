# 11. Embeddable distributions

Date: 2026-12-23

## Status

Proposed

## Context

Downstream OpenTelemetry Go distributions (vendor wrappers or corporate builds) want to ship a single Go binary backed by `otelc` with their own binary name, tool file conventions, directive aliases, and default instrumentation registries, without maintaining a fork.

Today `otelc` cannot be embedded as a Go library:

1. Command construction and root lifecycle live in `tool/cmd/otelc` (`package main`), which another Go module cannot import. That package owns `GOFLAGS` stripping, `DiscoverWorkDir`, `.gitignore` generation, build deadlines, logging, and profiling.
2. Core engine packages sit under `tool/internal/` (`setup`, `instrument`, `rule`, `manifest`, `configuration`, `session`, `buildserver`), which Go's `internal` boundary hides from external modules.
3. Identity and discovery defaults are package constants in `tool/util/shared.go` and `tool/internal/setup/` (`otelc`, `otel.instrumentation.go`, `otelc.tool.go`, `//otelc:ignore`, `go.opentelemetry.io/otelc` in `ensureOtelcRequire`, and the embedded manifest).

[ADR-0002](0002-api-design-and-project-structure.md) separates `pkg/` and `tool/` so instrumented applications never depend on tool internals. Because the root module `go.opentelemetry.io/otelc` is already at `v1.x`, any exported package in `tool/` carries Go semver obligations, so exporting `tool/internal/*` or `urfave/cli/v3` types directly would lock in an overly broad API surface.

## Decision

1. Export one additive-only package `go.opentelemetry.io/otelc/tool/distro` with an opaque `Distribution` constructed through functional options and a single entrypoint:

   ```go
   type Option func(*Distribution) error
   type Distribution struct { /* unexported fields */ }

   func NewDistribution(opts ...Option) (Distribution, error)
   func Main(ctx context.Context, args []string, d Distribution) int
   ```

   Functional options match OpenTelemetry Go conventions, keep internal fields hidden, and prevent new options from breaking callers that use unkeyed struct literals. Returning an error from `NewDistribution` validates option inputs up front instead of panicking or failing lazily on specific subcommands. The public signature contains no `urfave/cli` types and no engine internal types. `args` follows `os.Args` convention (`args[0]` is the program name). `Main` owns process-level lifecycle (`GOFLAGS` and `OTELC_*` environment setup, signal handling, and stdio) and is not safe for concurrent in-process calls. `tool/cmd/otelc/main.go` becomes a thin caller of `Main(ctx, os.Args, d)` with default options, and default `otelc` behavior stays unchanged.

2. Keep `Option` constructors to declarative distribution settings (omitted options fall back to `otelc` defaults), plumbed through `context.Context` rather than mutable package globals (keeping `gochecknoglobals` intact):

   - `WithName` and `WithVersion`: distribution display name (used in CLI help, `version` output, and user-facing diagnostics) and distribution version (used in `version` output, build-cache identity, and `pkg/hook` linker metadata per #708). Compatibility checks (`checkRuleFileVersion`, ADR-0010 `min_otelc_version`, and `otelc_min_version`) continue to use the embedded `go.opentelemetry.io/otelc` module version resolved from `debug.ReadBuildInfo().Deps`, not `WithVersion`.
   - `WithToolFile` and `WithToolFileAliases`: `WithToolFile` sets the primary tool filename written by `pin` when no tool file exists yet (default `otel.instrumentation.go`). Canonical `otel.instrumentation.go` and `otelc.tool.go`, `ToolFile`, and `ToolFileAliases` are recognized across both the main module and dependency modules. In the main module, having more than one recognized tool file in the same directory remains an error. In dependency modules, `findToolFile` selects by precedence (`ToolFile` when customized, then `otel.instrumentation.go`, then `otelc.tool.go`, then `ToolFileAliases` in configured order). Distribution-owned instrumentation modules can then ship a custom `ToolFile` alongside `otel.instrumentation.go`, while dual-file migration packages still prefer canonical files over legacy aliases. Distributions that enable legacy aliases in dependencies remain responsible for avoiding unmigrated files that fail `otelc` tool-file parsing.
   - `WithDirectiveAliases`: map from distribution directive names to built-in `otelc` directives (for example, mapping a custom ignore directive to `otelc:ignore`). Configured aliases are reserved against directive rules alongside `BuiltinDirectives`, and they normalize to their target built-in directive before file-level and function-level precedence runs. Directive aliases apply across all compiled packages in the build (main module and dependencies) so libraries and instrumentation packages behave consistently. Implementations must extend the `//otelc:` fast-path source scan to cover configured alias prefixes.
   - `WithSelfModule` and `WithGenerateCommand`: Go module path and `//go:generate` command used by `pin`. When `SelfModule` is set, `ensureOtelcRequire` never injects `go.opentelemetry.io/otelc` or `go.opentelemetry.io/otelc/tool/cmd/otelc`. When `SelfModule` is already required in `go.mod`, `ensureOtelcRequire` is a full no-op (no `f.AddTool`, no version bump, and no `go mod tidy` trigger) so `-mod=readonly` and offline builds do not modify `go.mod`. When `SelfModule` is not yet required, `ensureOtelcRequire` does not modify `go.mod` or force `go mod tidy` unless a future additive option (such as `WithToolCmd`) opts into managing `require` or `tool` directives. When `WithGenerateCommand` is set, `pin --generate=false` strips both the configured generate command prefix and the default `otelc` generate command prefix.
   - `WithRegistryResolver`, `WithRegistries`, `WithTrustedModules`, and `WithPreferredModules`: aligned with [ADR-0010](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/2060) (to become a relative link once merged), where a catalog discovers releases and a registry contains the `schema_version: 1` instrumentation list. `WithRegistryResolver` accepts a minimal interface (`Resolve(ctx context.Context) ([]Registry, error)`) that returns ordered, validated `Registry` values built via `ParseRegistry(data []byte) (Registry, error)`. Keeping `Registry` opaque protects `v1` semver from internal schema changes. The resolver replaces the default Ecosystem Explorer fetch, suppresses the custom-registry `stderr` warning, and owns its own transport, signature verification, caching, and fallback. When `Resolve` returns an error, `otelc` fails rather than falling back to the bundled upstream snapshot. `WithRegistries(registries ...Registry)` is a convenience option backed by a static resolver; passing both `WithRegistryResolver` and `WithRegistries` returns a validation error from `NewDistribution`. At runtime, `OTELC_REGISTRY_JSON` still overrides resolution, and its `default` sentinel invokes the configured distribution resolver. `WithTrustedModules` replaces the default `go.opentelemetry.io/**` auto-pin trust list (while `OTELC_AUTOPIN_TRUSTED_MODULES` still overrides it at runtime), and `WithPreferredModules` prepends higher-priority module prefixes ahead of the default ADR-0010 ranking table.

3. Leave CLI cosmetics to the wrapper, while `Main` remains the owner of `otelc`'s flag parser (`urfave/cli`) and default command UI (including interactive `pin`). Downstream binaries preprocess around `Main` (handling their own top-level help text, env-var aliases, wrapper-specific flags, and removed-command stubs before forwarding `go`, `pin`, and `toolexec` into `Main`) rather than replacing `otelc`'s parser. Because `otelc` invokes `-toolexec=<os.Executable()> toolexec`, wrappers must route top-level `toolexec` straight into `Main` even when other commands are nested under a wrapper subcommand. Keep that path free of extra flag parsing and heavy `init()` dependencies so per-spawn overhead stays flat.

4. Out of scope: exporting `tool/internal/*` packages, exposing `urfave/cli` command structs, exporting mutable registry Go struct fields, making internal cross-process environment variables (`OTELC_HELD_BUILD_LOCKS`, `OTELC_BUILD_SERVER_AUTH`, and similar) or `.otelc-build` internal artifact filenames configurable, and exporting programmatic command-level APIs (`Go`, `Pin`, `Toolexec`) below `Main` (those can be added additively later in the same package if interactive `pin` requires replaceable distribution UIs).

## Rollout

1. Extract `tool/cmd/otelc` into the new package with `NewDistribution()` as a pure no-op refactor.
2. Plumb `Distribution` settings through `context.Context` in `tool/internal/setup` and `tool/internal/instrument` with unit tests covering a non-default distribution.
3. Wire `WithRegistryResolver`, `WithRegistries`, `WithTrustedModules`, and `WithPreferredModules` against ADR-0010 as registry discovery lands.

## Consequences

- Downstream distributions can import `go.opentelemetry.io/otelc` directly as a normal Go dependency with zero forks or patches.
- The exported API stays tiny and additive-only inside the `v1` root module, insulating external callers from `urfave/cli` upgrades, struct layout changes, and internal refactors.
- Adding a new override point requires an explicit `Option` constructor rather than exposing internal engine types.
- Because `toolexec` runs once per compiler/linker action, downstream wrappers remain responsible for keeping their own `main` package init cost small.
