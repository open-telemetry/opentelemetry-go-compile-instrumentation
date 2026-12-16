# Instrumentation Configuration Sources

This document describes the `otel.instrumentation.go` mechanism for declaring which
instrumentation packages a project uses. It covers the tool file format, how per-package rule
files are discovered, the full resolution protocol, and the rule-source precedence model.

For a quick introduction, see [Managing Instrumentations](getting-started.md#managing-instrumentations)
in the Getting Started guide and [Loading Rules](rules.md#loading-rules) in the rules
reference. This document is the authoritative protocol specification.

## Table of Contents

- [Overview](#overview)
- [The Tool File](#the-tool-file)
  - [Naming](#naming)
  - [Format](#format)
  - [Module scope](#module-scope)
- [Per-Package Rule Files](#per-package-rule-files)
- [Discovery and Resolution Protocol](#discovery-and-resolution-protocol)
- [Rule Source Precedence](#rule-source-precedence)
- [Vendored Projects](#vendored-projects)
- [Errors and Diagnostics](#errors-and-diagnostics)
- [Composing Instrumentation Packages](#composing-instrumentation-packages)
- [See Also](#see-also)

## Overview

By default, `otelc` instruments every dependency it finds using manifest-based automatic discovery.
This zero-configuration model works for getting started, but an explicit tool file gives you reproducible,
source-controlled builds.

The tool file mechanism gives you explicit, source-controlled control. You declare which
instrumentation packages to enable using the standard Go `tools.go` pattern. `otelc` reads
the imports in that file, resolves each one as a Go package, and loads the rule files found
there.

This approach mirrors how [DataDog Orchestrion](https://github.com/DataDog/orchestrion)
manages its instrumentation configuration with `orchestrion.tool.go`, and it realizes the
vendor-agnostic design described in [#567](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/issues/567).

Any third-party package can ship instrumentation by including `*.otelc.yml` rule files. A
single blank import in your tool file activates it.

## The Tool File

### Naming

`otelc` recognizes two filenames, both treated identically:

| Filename | Role |
| --- | --- |
| `otel.instrumentation.go` | Canonical name |
| `otelc.tool.go` | Compatibility alias |

Use `otel.instrumentation.go`. The alias is accepted for compatibility with the issue tracker
and early documentation, but the canonical name is preferred.

Having both files in the same module is an error. See [Errors and Diagnostics](#errors-and-diagnostics).

### Format

The tool file follows the standard Go `tools.go` pattern:

```go
//go:build tools

package tools

import (
    _ "go.opentelemetry.io/otelc-contrib/instrumentation/net/http/otelchttp/server"
    _ "go.opentelemetry.io/otelc-contrib/instrumentation/google.golang.org/grpc/otelcgrpc/server"
)
```

Rules:

- The `//go:build tools` constraint is **required** so the file never compiles into the
  binary. `go mod` still tracks the imports as real dependencies.
- The package name must be `tools` (or any valid identifier — `package tools` is the
  convention).
- **Every import must be a blank import** (`_ "path"`). Named imports and dot imports are
  rejected at load time.

`otelc pin` can create or update the tool file automatically, discover applicable
instrumentation packages, and run `go mod tidy`.

After creating or editing the tool file manually, run `go mod tidy` to record the new
dependencies in `go.mod` and `go.sum`.

For current limitations around committing generated instrumentation files, see
[Managing Instrumentations](getting-started.md#managing-instrumentations).

### Module scope

> [!NOTE]
> Tool files are module-scoped, not package-scoped. They must be placed next to the module's
> `go.mod` file. For example, if an instrumentation package has import path
> `github.com/example/foo/bar` but the module root is `github.com/example/foo`, the tool
> file must live in `github.com/example/foo`.

For multi-module Go workspaces built in a single `otelc` invocation, `otelc` discovers tool
files in every module root that is part of the build. The rule sets from all discovered tool
files are unioned together.

## Per-Package Rule Files

An instrumentation package provides its rules in one or more YAML files placed in the
package directory. `otelc` recognizes the following filenames:

| Pattern | Example |
| --- | --- |
| `otelc.yml` | `otelc.yml` |
| `otelc.yaml` | `otelc.yaml` |
| `*.otelc.yml` | `http.otelc.yml` |
| `*.otelc.yaml` | `http.otelc.yaml` |

> [!NOTE]
> Some older design documents refer to `otel.instrumentation.yml`. That name is aspirational;
> the tool only reads the four `*.otelc.yml` / `otelc.yml` patterns listed above.

Rule files are discovered in the **package directory** (not the module root), and the walk
skips any subdirectory that contains its own `go.mod` — so sub-modules are not accidentally
included. The rule schema is documented in [Instrumentation Rules](rules.md).

Each rule file should declare its minimum required `otelc` version with the reserved
top-level `version` key:

```yaml
version: "v1.2.0"

my_rule:
  target: example.com/package
  # ...
```

The requirement is evaluated per file. If a package contains multiple rule files, the
highest declared minimum is the package's effective requirement. This also keeps standalone
files supplied through `--rules` self-contained. An unversioned file is treated as
requiring `v1.0.0` and produces a warning.

> [!NOTE]
> `otelc` v1.2.0 is the first release that supports the top-level `version` key, so
> `v1.2.0` is the lowest meaningful value. Earlier releases parse every top-level key
> as a rule and fail on a scalar `version` entry.

## Discovery and Resolution Protocol

When `otelc` finds a tool file during setup, it runs the following algorithm to build the
complete rule set:

1. **Parse.** The tool file is parsed with `go/parser` using `parser.ImportsOnly`. The
   `//go:build tools` constraint is intentionally ignored — the file is read even though it
   never compiles into the binary.

2. **Collect imports.** All blank imports (`_ "path"`) are extracted in the order they
   appear. Any non-blank import (named or dot) causes an immediate error.

3. **Resolve packages.** All collected import paths are resolved in a single
   `packages.Load` call from the directory containing the tool file, using the project's
   normal module graph (including `replace` directives and the module proxy).

4. **Discover per-package config.** For each resolved package:
   - The tool looks for a tool file (`otel.instrumentation.go` / `otelc.tool.go`) in the
     package's **module root** (not the package directory).
   - It also walks the **package directory** for `*.otelc.yml` / `otelc.yml` rule files,
     skipping any sub-module boundaries.
   - A package that has neither a tool file nor any rule files is an error and fails the
     build immediately.

5. **Recurse.** If a resolved package's module contains its own tool file, that tool file is
   added to the work queue. Both import paths and tool-file paths are de-duplicated, so
   diamond dependencies and shared modules are handled correctly.

6. **Load rules.** Rule files collected from all discovered packages are parsed and merged
   into the active rule set.

The entire traversal is bounded by the set of import paths reachable from the starting tool
files. Packages outside that reachable set are never loaded.

## Rule Source Precedence

The full precedence model is documented in [Rule Sources and Precedence](configuration.md#rule-sources-and-precedence).
In short: `OTELC_RULES` > `--rules` > tool files > embedded defaults. Each base source
replaces those below it; to layer additional rule files on top without replacing the active
base source, use `--extra-rules` or `OTELC_EXTRA_RULES` (see
[Loading Rules](rules.md#loading-rules)).

## Vendored Projects

`otelc` handles single-module projects with a `vendor/` directory in two ways:

- **Offline vendored builds (`-mod=vendor` preserved):** When `otel.instrumentation.go` (or `otelc.tool.go`) exists and all of its external imports are present in `vendor/modules.txt`, `otelc` keeps `-mod=vendor`, does not mutate `go.mod` or `GOFLAGS`, and reads instrumentation rules and dependency versions directly from `vendor/` (allowing `GOPROXY=off` builds with an empty module cache). Run `otelc pin` to pin and run `go mod vendor` automatically (emitting a warning before overwriting `vendor/`).
- **Zero-config fallback (`-mod=mod`):** If no tool file exists or any external tool-file import is missing from `vendor/modules.txt`, `otelc` forces `-mod=mod` for the build so `vendor/` is left untouched.

Cases to be aware of:

- **Files outside imported package directories:** `go mod vendor` only copies package files (`otel.instrumentation.go`, `metadata.yaml`, `*.otelc.yml`) from directories of **imported packages** — it neither copies parent module-root files nor unimported subdirectories. Regular module builds walk subdirectories of the module cache and find them, whereas vendored builds drop them:
  - Placing `otel.instrumentation.go` or `metadata.yaml` at module root `mod/` while applications import `mod/pkg` drops `mod/` files in `vendor/`.
  - Placing `*.otelc.yml` or `metadata.yaml` in an unimported subdirectory `mod/sub/` while applications import `mod/` drops `mod/sub/` in `vendor/`.
- **Recommended vendor-safe layout:** Keep `go.mod`, `*.otelc.yml`, `metadata.yaml`, and `otel.instrumentation.go` in the **same imported package directory** (one module per instrumentation package), or blank-import any rule-bearing subpackage from a normal `.go` file. When an instrumentation depends on rules from another instrumentation module, include both `otel.instrumentation.go` (`//go:build tools`) and a regular `stub.go` blank-importing that dependency so `go mod tidy` and `go mod vendor` include it in `go.mod` and `vendor/`.
- **`add_file` sources (`//go:build ignore`):** `go mod vendor` skips files tagged `//go:build ignore` unless matched by `//go:embed`. See [File Addition Rule](rules.md#6-file-addition-rule).
- **Go workspaces (`go.work`):** Workspace vendoring (`go work vendor`) is not yet supported.

## Errors and Diagnostics

**Both config file names present in the same module.** Only one is allowed. Remove
`otelc.tool.go` and keep `otel.instrumentation.go`.

**Non-blank import in the tool file.** Every import must use the blank identifier
(`_ "path"`). Named or dot imports are rejected at load time.

**Imported package is not part of a module.** Run `go mod tidy` to ensure the module graph
is consistent.

**Imported package is not an instrumentation package.** The package provides neither a
nested tool file nor any `*.otelc.yml` rule files. Remove the import or verify you have the
correct package path.

**Package load failure.** Run `go mod download` and confirm `go build ./...` succeeds before
retrying. See [Troubleshooting](troubleshooting.md#package-resolution-failures) for more.

## Composing Instrumentation Packages

Instrumentation packages can re-use other instrumentation packages by including their own
tool file. `otelc` discovers these nested tool files recursively.

The `test/apps/customrules` fixture in this repository demonstrates two-level composition:

**`test/apps/customrules/otel.instrumentation.go`** — the application's tool file:

```go
//go:build tools

package tools

import (
    _ "go.opentelemetry.io/otelc/test/apps/customrules/instrumentation"
)
```

**`test/apps/customrules/instrumentation/otel.instrumentation.go`** — the intermediate
package's tool file, which activates the base instrumentation:

```go
//go:build tools

package tools

import (
    _ "go.opentelemetry.io/otelc/test/apps/customrules/base"
)
```

**`test/apps/customrules/instrumentation/otelc.yaml`** — a custom rule shipped alongside the intermediate package:

```yaml
custom_rule:
  target: main
  where:
    func: CustomTarget
  do:
    - inject_hooks:
        before: BeforeCustom
        path: go.opentelemetry.io/otelc/test/apps/customrules/instrumentation
```

When `otelc` processes the application's tool file, it:

1. Resolves `test/apps/customrules/instrumentation` and finds `otelc.yaml` there.
2. Finds `instrumentation/otel.instrumentation.go` in the same module — recurses.
3. Resolves `test/apps/customrules/base` and finds its `otelc.yaml` rules.
4. Loads both the custom rule and the base rules.

This pattern lets library authors or platform teams distribute pre-configured instrumentation
packages that applications activate with a single blank import.

## See Also

- [Instrumentation Registry](registry.md) — official Sigstore-verified registry resolution, caching, and `OTELC_REGISTRY_JSON`.
- [Instrumentation Rules](rules.md) — rule schema, `target`, `where`, `do` reference.
- [Configuration and Fine-Tuning](configuration.md) — how to scope and filter instrumentation.
- [ADR-0003: Structured Rule Schema](adr/0003-structured-rule-schema.md) — the frozen
  `target`/`where`/`do` schema decision.
- [Issue #567](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/issues/567) —
  the tracking issue for the import-driven configuration model.
