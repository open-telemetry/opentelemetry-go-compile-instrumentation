# 9. Make rule-added imports visible to the go command

Date: 2026-11-20
Updated: 2026-12-24

## Status

Proposed

## Context

Rules add imports to the packages they instrument (`imports:` on raw/call/lit/struct rules,
the imports of `add_file` sources, and `runtime` for `//otelc:ignore`, which goes into every
func-rule target once any package in the build uses the directive). The go command plans the
build before toolexec runs, so it never sees those imports: their archives are not in the
compile or link importcfg. Today toolexec fills the gap by building each missing package in a
nested `go list -export` and patching importcfg, plus tracking files and link recovery. This is
the instrument phase of the two-phase build in
[ADR-0002](0002-api-design-and-project-structure.md).

That stops working on Go 1.28. `go list -export` now returns `cmd/export` data that the compiler
rejects ([#1740](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/issues/1740), [golang/go#79427](https://github.com/golang/go/issues/79427)). The Go team considers building those packages in a separate
build unsound in general: test variants, PGO, compiler flags and link drift can all differ from
the real build. Their recommendation is to put the imports where the go command can see them,
with `-overlay`.

What `-overlay` can and cannot do (checked on go1.27 and gotip):

- it can add a file to a main module, workspace or GOROOT package, and the new import shows up
  in the importcfg;
- it cannot touch anything under GOMODCACHE (hard error). That includes GOROOT when the
  toolchain was downloaded through `GOTOOLCHAIN`;
- only the last `-overlay` flag counts.

[#1781](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1781) made this work for module cache packages too by replacing the module with a directory of
symlinks/overlay entries. It works, but costs a lot: a shadow module tree, cgo special cases,
`=> .otelc-build/modreplace/... (devel)` in buildinfo, and a go.mod edit on disk.

Instrumentation rules now live in opentelemetry-go-compile-contrib
([ADR-0007](0007-migrate-instrumentations-to-contrib.md)), so the rules this ADR constrains are
mostly maintained there.

Requiring a manual `otelc setup` step plus `-overlay=` on drop-in builds (`go build -toolexec=...`)
breaks existing CI scripts, Dockerfiles, and `GOFLAGS=-toolexec=...` setups
([#2100](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/issues/2100),
[#671](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/issues/671)).
A `gotip` spike (`go1.28-devel_e4ef5a29`, darwin/arm64) checked what works without `-overlay`:

- 1-arg push `//go:linkname` var markers (with `import _ "unsafe"`, even when `unsafe` is not in
  `importcfg`) work in stdlib (`path`, `runtime`) and normal packages under
  `-ldflags=-checklinkname=1` and `-race`, including typed `func` vars and cross-package writes.
- `-checklinkname=1` does not check symbol types, and a 2-arg `//go:linkname` on a `var` defines
  a symbol without a push marker, making build-time signature checking
  ([#2026](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/issues/2026))
  a prerequisite before relying on linkname bridges everywhere.
- An untagged blank-import file (`otelc.anchor.go`) in the main package puts hook archives into
  `importcfg.link` for package builds (`go build -toolexec=... .`), while file-list builds
  (`go build app.go`) and non-main tests (`go test ./subpkg`) drop it and fail with missing
  relocation targets.
- Package initialization follows dependency order and then lexical import-path order across
  imports of `main` (not source-file order). Linkname calls from an instrumented package bypass
  normal import edges, so an instrumented package's `init()` can run before a hook package
  imported by `otelc.anchor.go` finishes its own `init()`.
- In current `opentelemetry-go-compile-contrib`, all four instrumentation `init()` functions sit
  in `//go:build ignore` injected files and only `pkg/runtime/setup.go` runs (`slog.New` and
  `ready.Store(true)`). Plain `go build` still links anchor-imported hook packages, increasing
  uninstrumented binary size.

## Decision

1. `otelc go` automates setup transparently (no manual `otelc setup` step) and retains `-overlay`
   (`.otelc-build/overlay.json`, `otelc.imports.go`, and `otelc.runtime.go`) for builds that
   require it, including file-list builds (`go build main.go`) and non-main tests
   (`go test ./subpkg`). When the build names `.go` files, setup puts the imports into
   `otelc.runtime.go`, which `otelc go` adds to the file list (`toolexecBuildArgs`).
2. Rules must not add new compile-time imports to packages in the module cache, GOROOT under
   `GOTOOLCHAIN`, or rewritten packages targeted by overlay-free drop-in builds. Setup fails with
   an error naming the rule, the package and the import. Rules that need code from another package
   wire it through `//go:linkname` registration hooks, backed by build-time type checking of
   linkname bridge signatures
   ([#2026](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/issues/2026)).
3. otelc follows the same rule: `//otelc:ignore` calls `runtime.SuppressHooks`,
   `UnsuppressHooks` and `HooksSuppressed` by `//go:linkname` instead of importing `runtime`.
   otelc's runtime file marks them as linkname targets for the Go 1.23+ linkname check.
4. For standard drop-in package builds (`go build -toolexec="otelc toolexec" .` or
   `GOFLAGS=-toolexec=...`), `otelc pin` writes a committed, untagged `otelc.anchor.go` file with
   blank imports of active hook and runtime packages so the `go` command compiles and links their
   archives into `importcfg.link` without `-overlay=` or manual `otelc setup`. Hook packages
   referenced by `otelc.anchor.go` must keep `init()` inert (no SDK startup, goroutines, or signal
   handlers on plain `go build`). Each hook package must guard calls until its own initialization
   completes, using a hook-local readiness flag or publishing registration only after
   initialization (a shared check such as `runtime.Ready()` is not sufficient because the runtime
   package initializes before hook packages that import it). File-list drop-in builds and non-main
   `go test ./subpkg` still use `otelc go` or pass `-overlay=` / `otelc.runtime.go` on build
   commands only (never in `GOFLAGS`, where `go mod tidy` and deleted `.otelc-build` directories
   break ordinary `go` commands).
5. Toolexec stops resolving packages via nested `go list -export`. When setup has not run before a
   drop-in build, toolexec computes a stable tool identity before the go command's `-V=full`
   probe returns. The identity covers rule inputs, hook source hashes, and all other inputs
   that affect generated code, without depending on previously matched packages.
   Drop-in bare toolexec performs stateless, serverless per-compile rule matching in memory with
   zero background daemons and zero `.otelc-build/` writes (writing only to the compiler's own
   `$WORK` action directory). Bare `toolexec` reads build configuration from `GOFLAGS`, `$GOENV`,
   `OTELC_*` environment variables, and pinned workspace/module files; CLI-only build flags
   (`-tags`, `-overlay`, `-modfile` passed directly on the `go` command line) remain owned by
   `otelc go`. Lazy matching emits suppression checks for every instrumented hook, so
   `//otelc:ignore` works even when a dependency compiles before its caller. At compile and link
   time, toolexec verifies that required imports and hook
   archives are present in `importcfg` and `importcfg.link`, failing with an actionable error
   pointing at `otelc pin`, `otelc go`, or `-overlay=` when one is missing.

## Rollout

1. The contrib otel rules add no imports to module cache packages (linkname refactor of
   `otel/init` and `otel/sdk/trace`, [opentelemetry-go-compile-contrib#56](https://github.com/open-telemetry/opentelemetry-go-compile-contrib/pull/56)). No behavior change.
2. Add build-time type checking for rule `//go:linkname` bridges
   ([#2026](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/issues/2026))
   and move `//otelc:ignore` to linkname. Automate setup inside `otelc go` and keep toolexec
   resolution as a fallback on Go < 1.28.
3. Generate untagged `otelc.anchor.go` in `otelc pin`, add pre-`-V=full` tool identity, lazy rule
   matching with unconditional suppression checks, and the `importcfg.link` guard in `toolexec`
   ([#2100](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/issues/2100)).
   Cover drop-in cache invalidation (changing a rule between builds without clearing the Go build
   cache) and cross-package `//otelc:ignore` suppression on both cold and warm caches, and measure
   uninstrumented binary size and build cost before deciding whether an opt-in build tag is needed.
4. `fix(tool)!:` remove legacy toolexec `go list -export` resolution. Standard drop-in package
   builds run via `otelc.anchor.go` without `-overlay=`; file-list and non-main test builds use
   `otelc go` or `-overlay=`.

## Consequences

- Rule-added imports and hook archives build in the same build as everything else, on every Go
  version including 1.28. No nested builds, no importcfg patching, no tracking files.
- About 4.9k lines of resolution code go away in step 4.
- Standard drop-in package builds (`go build -toolexec=... .` and `GOFLAGS=-toolexec=...`) keep
  working on Go 1.28+ without manual `otelc setup` or `-overlay=`, once `otelc.anchor.go` is
  pinned. File-list builds and non-main `go test ./subpkg` still need `otelc go` or `-overlay=`.
- Untagged `otelc.anchor.go` links hook and runtime packages into plain `go build` binaries
  (increasing uninstrumented binary size) and requires every anchor-imported hook package to keep
  `init()` inert and guard hooks until its own package initialization completes.
- Custom rules that add new imports to rewritten packages must use `//go:linkname` bridges
  verified by `#2026`. Setup reports violations clearly.
- `go test`: the generated testmain takes no new imports, so rules targeting `main` must not
  add imports either (the contrib SDK init already uses linkname).
- This amends the instrument phase described in ADR-0002.
