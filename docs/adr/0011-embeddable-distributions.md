# 11. Embeddable distributions

Date: 2026-12-23

## Status

Proposed

## Context

Downstream OpenTelemetry Go distributions (vendor wrappers or corporate builds) want to ship a single Go binary backed by `otelc` with their own binary name, tool file conventions, directive aliases, and default instrumentation catalog, without maintaining a fork.

Today `otelc` cannot be embedded as a Go library:

1. Command construction and root lifecycle live in `tool/cmd/otelc` (`package main`), which another Go module cannot import. That package owns `GOFLAGS` stripping, `DiscoverWorkDir`, `.gitignore` generation, build deadlines, logging, and profiling.
2. Core engine packages sit under `tool/internal/` (`setup`, `instrument`, `rule`, `manifest`, `configuration`, `session`, `buildserver`), which Go's `internal` boundary hides from external modules.
3. Identity and discovery defaults are package constants in `tool/util/shared.go` and `tool/internal/setup/` (`otelc`, `otel.instrumentation.go`, `otelc.tool.go`, `//otelc:ignore`, `go.opentelemetry.io/otelc` in `ensureOtelcRequire`, and the embedded manifest).

[ADR-0002](0002-api-design-and-project-structure.md) separates `pkg/` and `tool/` so instrumented applications never depend on tool internals. Because the root module `go.opentelemetry.io/otelc` is already at `v1.x`, any exported package in `tool/` carries Go semver obligations, so exporting `tool/internal/*` or `urfave/cli/v3` types directly would lock in an overly broad API surface.

## Decision

1. Export one additive-only package under `tool/` (for example `go.opentelemetry.io/otelc/tool/distro`) with a single plain-data entrypoint:

   ```go
   func Main(ctx context.Context, args []string, d Distribution) int
   ```

   The public signature contains no `urfave/cli` types and no engine internal types. `tool/cmd/otelc/main.go` becomes a thin caller of `Main(ctx, os.Args, DefaultDistribution())`, keeping default `otelc` behavior unchanged.

2. Keep `Distribution` to declarative data fields (zero values fall back to `otelc` defaults), plumbed through `context.Context` rather than mutable package globals (keeping `gochecknoglobals` intact):

   - `Name` and `Version`: display name and build-tool identity (reused for `pkg/hook` linker metadata per #708).
   - `ToolFile` and `ToolFileAliases`: default tool filename written by `pin`, plus recognized aliases. Aliases apply to the main module only; dependency modules continue using canonical `otel.instrumentation.go` and `otelc.tool.go` so legacy dependency files do not interfere with rule discovery.
   - `DirectiveAliases`: map from distribution directive names to built-in `otelc` directives (for example mapping a custom ignore directive to `otelc:ignore`). Unlike `ToolFileAliases`, directive aliases apply across all compiled packages in the build (main module and dependencies) so libraries and instrumentation packages carrying a distribution's ignore directive behave consistently.
   - `SelfModule` and `GenerateCommand`: Go module path and `//go:generate` command used by `pin`. When `SelfModule` is set and already required in `go.mod`, `ensureOtelcRequire` is a no-op (skipping `f.AddTool`, skipping adding `go.opentelemetry.io/otelc`, and skipping version bumps) so `-mod=readonly` and offline builds do not modify `go.mod` or trigger `go mod tidy`. When `SelfModule` is set and not yet required, `ensureOtelcRequire` does not inject `go.opentelemetry.io/otelc/tool/cmd/otelc`; a `ToolCmd` field can be added additively later if a distribution wants `pin` to manage a `tool` directive in `go.mod`.
   - `Catalog`, `TrustedModules`, and `PreferredModules`: optional compiled-in `schema_version: 1` catalog bytes (matching [ADR-0010](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/2060)) that replace the default manifest without printing the custom-registry `stderr` warning, together with auto-pin trust patterns and target conflict ranking overrides.

3. Leave CLI cosmetics to the wrapper. Downstream binaries handle their own top-level help text, env-var aliases, wrapper-specific flags, and removed-command stubs before calling `Main`, forwarding `go`, `pin`, and `toolexec`. Wrappers should route `toolexec` straight into `Main` with no extra flag parsing or heavy `init()` dependencies so per-spawn overhead stays flat.

4. Out of scope: exporting `tool/internal/*` packages, exposing `urfave/cli` command structs, and making internal cross-process environment variables (`OTELC_HELD_BUILD_LOCKS`, `OTELC_BUILD_SERVER_AUTH`, and similar) or `.otelc-build` internal artifact filenames configurable.

## Rollout

1. Extract `tool/cmd/otelc` into the new root package with `DefaultDistribution()` as a pure no-op refactor.
2. Plumb `Distribution` fields through `context.Context` in `tool/internal/setup` and `tool/internal/instrument` with unit tests covering a non-default distribution.
3. Align `Catalog`, `TrustedModules`, and `PreferredModules` with ADR-0010 as registry discovery lands.

## Consequences

- Downstream distributions can import `go.opentelemetry.io/otelc` directly as a normal Go dependency with zero forks or patches.
- The exported API stays tiny and additive-only inside the `v1` root module, insulating external callers from `urfave/cli` upgrades and internal refactors.
- Adding a new override point requires an explicit field addition to `Distribution` rather than exposing internal engine details.
- Because `toolexec` runs once per compiler/linker action, downstream wrappers remain responsible for keeping their own `main` package init cost small.
