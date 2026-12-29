# Troubleshooting

## Table of Contents

- ["Nothing Got Instrumented"](#nothing-got-instrumented)
- [Enabling Debug Output](#enabling-debug-output)
- [Inspecting Build Artifacts](#inspecting-build-artifacts)
- [Common Errors](#common-errors)
  - [Build lock contention and nested invocation waits](#build-lock-contention-and-nested-invocation-waits)
- [Hook and Instrumentation Limitations](#hook-and-instrumentation-limitations)
- [Getting Help](#getting-help)

This guide covers common problems with `otelc` instrumentation: why instrumentation may not
be applied, how to read debug output, what the build artifacts contain, and the inherent
limitations of compile-time hook injection.

For configuration options and how to scope instrumentation, see
[Configuration and Fine-Tuning](configuration.md). For initial setup, see
[Getting Started](getting-started.md).

## "Nothing Got Instrumented"

When no rule matches any dependency, `otelc` prints to stderr:

```
Warning: no instrumentation will be applied
```

and the build continues without injecting any hooks. This is not a build error.

### Checking what matched

A build with `--debug` keeps the file `.otelc-build/matched.json`, which lists every rule that
matched a dependency. An empty array (`[]`) confirms that no rules matched:

```bash
otelc --debug go build .
cat .otelc-build/matched.json | jq '.[].Name'
```

### Common causes

**The `target` import path does not match any dependency.** The `target` field must be an
exact import path (or a [glob](rules.md#glob-targets)) that appears in the module graph. Confirm
the package is present and find its exact path:

```bash
go list -m all | grep <library-name>
go list ./... | grep <package-name>
```

**The `version` range excludes the installed version.** The version range in your rule must
include the version `go.mod` resolves to. Check the resolved version:

```bash
go list -m <module-path>
```

**A `--rules` or `OTELC_RULES` override replaced the matching rules.** When either flag is
set, `otelc` uses only those rules. Manifest-based automatic discovery and any `otel.instrumentation.go`
declarations are ignored. Remove the override or add your custom rules to the specified file.

**The `otel.instrumentation.go` file declares packages with no matching rules.** When a tool
file is present, `otelc` loads only the rules from the declared instrumentation packages and
bypasses automatic manifest discovery. If those packages contain no rule files (`otelc.yaml`, `*.otelc.yaml`, or `*.otelc.yml`), the matched
set is empty. See [External Configuration Sources](external-configuration.md).

### Instrumented but no spans appear

This is a different problem. Since `otelc` injects the OpenTelemetry SDK initialization
automatically, instrumented binaries emit telemetry by default. If spans do not appear in
your backend, the issue is typically exporter configuration, not instrumentation:

- Verify the exporter endpoint: `OTEL_EXPORTER_OTLP_ENDPOINT`
- Verify the exporter protocol: `OTEL_EXPORTER_OTLP_PROTOCOL` (default: `http/protobuf`)
- Check sampler settings: `OTEL_TRACES_SAMPLER` (default: `parentbased_always_on`)

The [OTel SDK environment variables](https://opentelemetry.io/docs/specs/otel/configuration/sdk-environment-variables/)
specification documents all available knobs.

## Enabling Debug Output

### `--debug` flag and `OTELC_DEBUG`

Run `otelc` with `--debug` (or set `OTELC_DEBUG=1`) to enable verbose logging. The flag is
equivalent to the environment variable:

```bash
otelc --debug go build .
# or
OTELC_DEBUG=1 otelc go build .
```

Debug output goes to `.otelc-build/debug.log`.
Each `otelc go` and `otelc setup` run truncates `debug.log` at start, while it holds
the build lock. With `OTELC_UNLOCKED_COMPILE=1`, runs only append.

### Rule matching decisions

With `--debug` (or `OTELC_DEBUG=1`), the real matcher also writes experimental
JSON Lines diagnostics under `.otelc-build/debug/<escaped-package>/`:

- `setup.matches.jsonl`: target/version and per-source AST decisions during setup.
- `<source-base>.matches.jsonl`: decisions when toolexec applies rules to that source.

For example, a function exists but its argument types differ from the rule:

```json
{"package":"example.com/foo","rule":"client_hook","phase":"setup","source":"/src/foo.go","matched":false,"reason":"signature_mismatch"}
```

Records describe individual decisions, not a package-wide verdict. A rule can fail
in one file and match another. An omitted `source` means a package-level decision.
`matched: true` omits `reason`; in setup it means eligibility, not an applied change.
Function call and struct literal rules are pre-filtered in setup: they require the
rule's package to be imported and the matching call or composite literal to appear in
the file (unless another code-injecting rule already matched the file or package, in
which case any file passing `where` that imports the package stays eligible). Method
call rules are eligible in every file passing `where` of a package that depends on
the package of the receiver type. Instrumentation resolves the final join points.
Use the `.diff` reports to inspect changes.

The initial closed set of rejection codes is:

| Code | Decision |
| --- | --- |
| `version_mismatch` | The resolved version failed the rule's range (including unresolved versions). |
| `no_source_files` | There were no files for precise matching. |
| `where_mismatch` | The real `where` predicate tree returned false for this file. |
| `function_not_found` | No declaration had the requested function name. |
| `receiver_mismatch` | The name existed, but no receiver matched. |
| `signature_mismatch` | A signature, parameter, or result filter failed, including the `*_implements` filters. |
| `struct_not_found` | The requested struct was absent. |
| `directive_not_found` | The requested directive was absent. |
| `declaration_not_found` | No named declaration of the requested kind existed. |
| `import_not_found` | The package (omitted `source`) or file did not import the package of a function call or literal rule. |
| `receiver_not_in_deps` | The package does not depend on the package of a method call rule's receiver type. |
| `call_not_found` | The file imported the package, but contained no matching function call. |
| `literal_not_found` | The file imported the package, but contained no matching struct literal. |

| `ignored` | An `otelc:ignore` directive suppressed instrumentation, of the file, the function, or every matching call site or literal. |
| `no_joinpoint` | A call, literal, or directive rule, or an `inject_code` rule without `func`, found nothing to instrument in this file. |

A rule whose target (exact, glob, list, or `$root`) does not select a package is
never a candidate for it and produces no record, so the stream lists only rules
that could have applied. Duplicate glob candidates are also omitted. Parse, predicate
construction, and transformation errors remain build errors. Predicate failures
report the whole `where` clause, including its combinators, rather than inventing
a single failing leaf. A file rule whose added file is excluded by its build
constraints produces no record: that is decided when the file is added, not by
the matcher. These diagnostics do not alter `matched.json` or build IDs.
Debug setup clears old artifacts; direct toolexec runs append. Record order across
setup workers is unspecified. Go may reuse cached packages without running toolexec;
use `go build -a` when you need fresh instrumentation decisions. The format is
experimental and may change.

### Instrumentation Diffs

When running with `--debug` (or `OTELC_DEBUG=1`), `otelc` writes unified `.diff` reports
showing all source modifications and source additions introduced into the Go compiler:

- **Output paths**: Diffs are written under `.otelc-build/debug/<escaped-package>/`,
  where `<escaped-package>` is derived from the package/import path (the `-p` flag passed
  to the compiler, or `pkg.PkgPath` during setup) with slashes and dots replaced by underscores
  (e.g. `github_com_redis_go-redis_v9` or `example_com_app_cmd_client`). Both runtime helper
  artifacts and compiler phase instrumentation reports use this package-scoped path, so packages
  with identical directory basenames (such as `cmd/client` and `internal/client`) stay separate.
  Slashes and dots are both replaced with underscores, so unusual import paths that collapse to the
  same escaped name can still share a directory.
- **Modified source files**: Reports contain labeled sections for each applied rule in
  application order (`=== rule X/N: <name> ===`), followed by an authoritative full diff
  (`=== full diff: <original> -> <compiled> ===`) that includes any post-processing
  optimizations (such as trampoline jump optimizations).
- **Generated instrumentation files**: Files introduced entirely by instrumentation are
  represented as added-file diffs against `/dev/null`:
  - `otelc.<name>.go.diff`: Added file generated by an `InstFileRule`, attributed to the
    responsible rule (`=== rule: <name> ===`).
  - `otelc.globals.go.diff`: Added file generated for trampoline and hook context globals,
    listing the contributing rules responsible for requiring the globals file.
  - `otelc.runtime.go.diff`: Added file generated during setup to hold runtime imports,
    linkage, and helper declarations required by matched instrumentation rules, listing the
    contributing rules responsible for requiring the runtime file.
- **Stale diff management**:
  - `otelc --debug go build/test/install` automatically resets the `.otelc-build/debug`
    directory at the beginning of each build before setup and compilation begin.
  - When using `otelc` as a direct `-toolexec`/GOFLAGS integration, run `otelc --debug setup`
    immediately before a diagnostic build to reset and prepare the debug artifacts. Direct
    `toolexec` children do not perform global cleanup because Go may invoke them concurrently.
    Repeated direct `go build` invocations without rerunning `otelc --debug setup` are not
    guaranteed to represent a fresh isolated debug report.
- **Go build cache**: The Go toolchain only invokes compiler tools (`-toolexec`) for
  packages that are actually recompiled. If Go serves a package entirely from cache,
  `otelc` does not re-instrument it during that run and no fresh `.diff` is generated.
  To force recompilation and regenerate diffs for all packages, pass `-a` (e.g.
  `otelc --debug go build -a .` or `OTELC_DEBUG=1 go build -a .`). `otelc` builds use the
  same `GOCACHE` as `go build`; instrumented artifacts are stored under their own cache keys,
  so `go clean -cache` removes them together with the plain ones.

### `--stats`

`--stats` (or `OTELC_STATS=1`) prints per-command wall-clock durations for each
`-toolexec` invocation. Use it to identify which compile step is slow:

```bash
otelc --stats go build .
```

With `--stats`, each link logs a `rule-added import resolution` line with
`resolve_phase=link`. Each compile that a rule adds imports to logs the same
line with `resolve_phase=compile`. The line shows how many imports that rules
add the step had to find (`candidates`), how many it read from the session memo
(`memo_hits`), and how many `go list -export` runs it needed (`go_list_calls`).

### Sessions: `OTELC_SESSION_DIR` and `OTELC_MAX_PARALLEL_LOADS`

An `otelc go build`, `go install`, or `go test` owns a session directory,
`session` in the [directory of its build files](#inspecting-build-artifacts).
Every otelc process under that build uses it, including
`otelc go build` commands that a test binary runs. The session keeps the export
files that links found for imports that rules add, so other builds in the same
session do not run `go list -export` again. A new outer build removes the old
session.

When you run `otelc setup` and then `go build -toolexec otelc` yourself, no
otelc build owns the session. It stays in `.otelc-build/session` between your
`go build` runs, until the next `otelc setup` or `otelc go ...` command removes
it. Set `OTELC_SESSION_DIR=off` if you change library sources between those
runs.

- `OTELC_SESSION_DIR=<dir>` makes builds use `<dir>` as their session. otelc
  sets it for the processes it starts, so you rarely need to set it.
- `OTELC_SESSION_DIR=off` turns the session off. Use it if a test changes
  library sources between nested otelc builds that run under one outer build.
- `OTELC_MAX_PARALLEL_LOADS=<n>` limits how many large package loads the otelc
  processes of one session run at the same time. The default is the number of
  CPUs. `0` removes the limit. There is no time limit: a load waits until a
  slot is free.

### `otelc version --verbose`

Prints the tool version, build commit, and build time:

```bash
otelc version --verbose
```

Use this to confirm the installed version before filing a bug report.

## Inspecting Build Artifacts

`otelc` writes working files while it builds. Where they are, and how long they stay, depends on
the command:

| Command | Directory | After the build |
| --- | --- | --- |
| `otelc go build`, `otelc go install` | `otelc/work/<name>-<hash>` in the user cache directory | Removed. Kept when the build fails, or with `OTELC_UNLOCKED_COMPILE=1`. |
| The same with `--debug`, `--stats`, `--work-dir`, or `OTELC_WORK_DIR` | `.otelc-build/` in the work directory | Kept. |
| `otelc go run`, `otelc go test`, `otelc setup`, `otelc pin` | `.otelc-build/` in the work directory | Kept. |

When a build fails and its files are in the user cache directory, `otelc` prints the path. To inspect
the files of any build, run it with `--debug`. The work directory is the current directory
unless you set another one. The user cache directory is `$XDG_CACHE_HOME` or `~/.cache` on Linux,
`~/Library/Caches` on macOS, and `%LocalAppData%` on Windows. When it cannot be used, the files are in
`.otelc-build/`.

While a build has changed `go.mod` or other files of your project, their original versions are always
in `.otelc-build/state`. If the build is killed, the next `otelc` build or `otelc cleanup` in that
directory restores them from there.

Run `otelc cleanup` in the same directory to remove the files from both places.

| File / Directory | Contents |
| --- | --- |
| `.gitignore` | Ignores everything in `.otelc-build/`, so git does not list it as untracked. Written once; an existing file is kept. |
| `debug.log` | Each `otelc go` and `otelc setup` run truncates `debug.log` at start, while it holds the build lock. With `OTELC_UNLOCKED_COMPILE=1`, runs only append. |
| `matched.json` | Rules that matched dependencies; empty array when nothing matched. |
| `debug/<package>/*.diff` | Instrumentation diff reports (per-rule and full diffs, plus `/dev/null` added files). |
| `debug/<package>/*` | Retained copies of instrumented and generated source files sent to the compiler. |
| `debug/<package>/otelc.runtime.go` | Generated helper file for runtime hooks and file declarations for `<package>`. |
| `debug/<package>/otelc.runtime.go.diff` | Setup-generated runtime diff report for `<package>`. |
| `debug/main/go.mod` | Copy of `go.mod` after `otelc` adds its `replace` directives. |
| `debug/<package>/` | Instrumented source files as compiled, one directory per package; `/` and `.` in the import path become `_`. |
| `added_imports.<pid>.json` | Per-process import tracking used during the link phase. |

With `--debug`, `go build -work` is also passed, so Go's own temporary work directory is
preserved after the build. The path is printed at the start of the build output as `WORK=...`.
Inspect the sources there to see the exact code that entered the compiler for each package.
Without `--debug`, Go removes the directory as usual.

## Common Errors

### `no command provided. Only 'go build', 'go install', 'go run' and 'go test' are supported`

`otelc go` was called without a subcommand, or with a subcommand other than `build`,
`install`, `run`, or `test`. Only these four are supported.

### `rule %q has no recognised selector`

A rule in a custom YAML file (loaded via `--rules` or `OTELC_RULES`) has a `where` block
that does not contain any known selector key. Check the rule's `where` block against the
[`where` semantics](rules.md#where-semantics) reference.

### `rule %q has an empty target; target is required`

The `target` field is missing or contains only whitespace. Every rule must declare a non-empty
`target`. Add the import path of the package to instrument.

### Malformed glob in `target`

If `target` contains glob characters (`*`, `?`, `[`, `{`) but is not a valid glob pattern
(for example, an unclosed `[`), the rule is rejected at load time with a descriptive error.
Correct the pattern or use an exact import path. See [Glob targets](rules.md#glob-targets).

### `failed to run build plan`

`otelc` runs a dry build to discover the dependency graph. When this fails, the error message
includes the captured build output. Common causes: the package path passed to `otelc go build`
does not exist, or the module graph has errors. Run `go build` directly first to confirm the
project builds without `otelc`.

### `Bumped go version (X -> Y)` / `Bumped dependency X (A -> B)`

These are warnings, not errors. `otelc` adds its own packages as `replace` directives in
`go.mod`, then runs `go mod tidy`. When tidy raises the `go` directive or updates a
dependency, `otelc` warns you. The build continues. When the `go` directive is raised to
1.23 or newer and `go.mod` does not already set `godebug default=...`, `otelc` adds
`godebug default=go<old>` so runtime `GODEBUG` defaults match the module's original `go`
line (the raised `go` line still sets the compile language version `-lang` for now;
see #2143). In a `go.work` workspace, `cmd/go` reads `go` and `godebug` from `go.work`
rather than `go.mod`, so this only takes effect in single-module builds. Run
`git restore go.mod go.sum` after `otelc cleanup` if you do not want to keep the changes.

### Package-resolution failures

Errors from `pkgload` (for example, `"failed to resolve package name for ..."` or
`"no packages found for ..."`) mean `otelc` could not load a Go package during setup. These
are fatal. Common causes: the package is not in the module graph, the module is not
downloaded, or the module proxy is unreachable. Run `go mod download` and try again.

### Build lock contention and nested invocation waits

`otelc` uses advisory file locks to synchronize access to shared module and build files. During concurrent builds or nested executions, you may encounter one of the following messages:

#### `otelc: another invocation holds the build lock; waiting for it to finish (lock: ...)`

This is normal contention between concurrent `otelc` invocations targeting the same module or work directory, or between modules that share a `go.work` directory (which contend for the workspace lock). The message is printed once when an invocation discovers a held lock; it then waits until the lock becomes free. By default (`OTELC_UNLOCKED_COMPILE=0`), the holder keeps the lock across setup, compilation, and restoration; with [`OTELC_UNLOCKED_COMPILE=1`](configuration.md#experimental-concurrent-compilation), an eligible build releases the module lock after setup, before compilation begins. If the wait persists unexpectedly, check whether another build, editor language server/linter, or background test run is holding the lock.

#### `build lock ... is held by a parent otelc invocation that waits for this one...`

This occurs when a child `otelc` command is invoked from within a process already running under `otelc` (such as an integration test running `otelc go build`) and attempts to reuse the parent's work directory. A child command cannot share the parent's work directory without overwriting active `.otelc-build` state. To resolve this, supply a dedicated `--work-dir` for the nested invocation.

#### `otelc: still waiting for build lock ... An otelc command started under another otelc command ... must get the OTELC_HELD_BUILD_LOCKS environment variable...`

When `otelc` starts an execution, it exports `OTELC_HELD_BUILD_LOCKS` so nested child commands acquire distinct numbered sibling locks instead of waiting indefinitely on their parent, and `OTELC_PARENT_WORK_DIRS` so child commands cannot inadvertently reuse the parent's work directory. If a test runner or custom script spawns a child process with a scrubbed or explicitly filtered environment, the child will fail to detect the parent's lock ownership and wait indefinitely. Launchers that filter the environment must preserve both `OTELC_HELD_BUILD_LOCKS` and `OTELC_PARENT_WORK_DIRS`.

## Hook and Instrumentation Limitations

The following constraints apply to all hook implementations. They come from the compile-time
injection model and cannot be worked around.

**Restricted imports.** Hook code is injected into the target library's compile unit, so
it must not introduce circular dependencies. Imports from the target library itself,
OpenTelemetry packages, and the Go standard library are always safe. Additional third-party
packages are possible if declared in the instrumentation module's `go.mod`, but keep them to
a minimum — every extra dependency widens the transitive dependency graph for every user of
the instrumentation. See the [Instrumentation Authoring Guide](https://github.com/open-telemetry/opentelemetry-go-compile-contrib/blob/main/docs/instrument-guide.md#limitations).

**Generic functions.** When the target function is generic, `HookContext` APIs that modify
parameters or return values (`SetParam`, `SetReturnVal`) cannot be used. The type parameters
are not available to the injected code.

**Package initialization order.** A hook can run before its own package's variable
initializers and `init()` functions, when the instrumented function is called during
package initialization (for example from a driver's `init()`). The hook package is only
imported from package `main`, so Go does not order it before the target package. A hook
that uses state set up at initialization time panics, and the trampoline prints
`failed to exec Before hook` or `failed to exec After hook` while the build and the tests
still pass. Hooks must create such state on first use. See the
[Instrumentation Authoring Guide](https://github.com/open-telemetry/opentelemetry-go-compile-contrib/blob/main/docs/instrument-guide.md#limitations).

Operations that run during package initialization, before runtime initialization has completed,
are skipped by the instrumentation and emit no telemetry. This covers, for example, a
database query or an HTTP request made from an `init()` function or a package-level
variable initializer. Clients and servers created at that time are still instrumented, so
the calls they make after initialization are traced.

**Goroutine-local storage scope.** Some instrumentation uses goroutine-local storage (GLS)
to propagate trace context across boundaries that do not pass `context.Context`. GLS state
is scoped to the goroutine that wrote it: spans started in a goroutine spawned from the
instrumented function are not automatically visible to that function's GLS slot.
GLS is an internal mechanism, not a public API. See the
[GLS operation notes in opentelemetry-go-compile-contrib](https://github.com/open-telemetry/opentelemetry-go-compile-contrib/blob/main/docs/instrument-guide.md#gls-operation-for-otel-sdk-instrumentation)
for the full operational model.

## Getting Help

- [GitHub Discussions](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/discussions) —
  ask questions and discuss usage.
- [GitHub Issues](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/issues) —
  report bugs or request features.
- [OpenTelemetry Slack](https://cloud-native.slack.com) — `#otel-go-compile-instrumentation`
  channel (join via [slack.cncf.io](https://slack.cncf.io)).
