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

1. Export one additive-only package under `tool/` (for example `go.opentelemetry.io/otelc/tool/distro`) with an opaque `Distribution` constructed through functional options and a single entrypoint:

   ```go
   type Option func(*Distribution)
   type Distribution struct { /* unexported fields */ }

   func NewDistribution(opts ...Option) Distribution
   func Main(ctx context.Context, args []string, d Distribution) int
   ```

   Functional options match OpenTelemetry Go conventions, keep internal fields hidden, and prevent new options from breaking callers using unkeyed struct literals. The public signature contains no `urfave/cli` types and no engine internal types. `tool/cmd/otelc/main.go` becomes a thin caller of `Main(ctx, os.Args, NewDistribution())`, keeping default `otelc` behavior unchanged.

2. Keep `Option` constructors to declarative distribution settings (omitted options fall back to `otelc` defaults), plumbed through `context.Context` rather than mutable package globals (keeping `gochecknoglobals` intact):

   - `WithName` and `WithVersion`: display name and build-tool identity (reused for `pkg/hook` linker metadata per #708).
   - `WithToolFile` and `WithToolFileAliases`: `WithToolFile` sets the default filename written by `pin` when no tool file exists yet (default `otel.instrumentation.go`). Canonical `otel.instrumentation.go` and `otelc.tool.go`, `ToolFile`, and `ToolFileAliases` are recognized across both the main module and dependency modules. In the main module, having more than one recognized tool file in the same directory remains an error. In dependency modules, `findToolFile` selects by precedence (`otel.instrumentation.go`, then `otelc.tool.go`, then `ToolFile`, then `ToolFileAliases` in configured order) so both distribution-owned instrumentation modules using a custom filename and dual-file migration dependencies (shipping canonical `otel.instrumentation.go` alongside a legacy alias) work cleanly.
   - `WithDirectiveAliases`: map from distribution directive names to built-in `otelc` directives (for example mapping a custom ignore directive to `otelc:ignore`). Directive aliases apply across all compiled packages in the build (main module and dependencies) so libraries and instrumentation packages carrying a distribution's ignore directive behave consistently.
   - `WithSelfModule` and `WithGenerateCommand`: Go module path and `//go:generate` command used by `pin`. When `SelfModule` is set and already required in `go.mod`, `ensureOtelcRequire` is a no-op (skipping `f.AddTool`, skipping adding `go.opentelemetry.io/otelc`, and skipping version bumps) so `-mod=readonly` and offline builds do not modify `go.mod` or trigger `go mod tidy`. When `SelfModule` is set and not yet required, `ensureOtelcRequire` does not inject `go.opentelemetry.io/otelc/tool/cmd/otelc`; a `WithToolCmd` option can be added additively later if a distribution wants `pin` to manage a `tool` directive in `go.mod`.
   - `WithRegistryResolver`, `WithRegistries`, `WithTrustedModules`, and `WithPreferredModules`: aligned with [ADR-0010](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/2060), where a catalog discovers releases and a registry contains the `schema_version: 1` instrumentation list. `WithRegistryResolver` accepts a minimal interface (`Resolve(ctx context.Context) ([]Registry, error)`) returning ordered, validated `Registry` values constructed via `ParseRegistry(data []byte) (Registry, error)` (keeping `Registry` fields opaque so internal schema changes do not break `v1` semver, and suppressing the custom-registry `stderr` warning). `WithRegistries(payloads ...[]byte)` provides a convenience option for static compiled-in ADR-0010 registry JSON bytes. `WithTrustedModules` and `WithPreferredModules` configure auto-pin trust patterns and target conflict ranking overrides alongside custom resolution.

3. Leave CLI cosmetics to the wrapper, while `Main` remains the owner of `otelc`'s flag parser (`urfave/cli`) and default command UI (including interactive `pin`). Downstream binaries preprocess around `Main` (handling their own top-level help text, env-var aliases, wrapper-specific flags, and removed-command stubs before forwarding `go`, `pin`, and `toolexec` into `Main`) rather than replacing `otelc`'s parser. Wrappers should route `toolexec` straight into `Main` with no extra flag parsing or heavy `init()` dependencies so per-spawn overhead stays flat.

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
