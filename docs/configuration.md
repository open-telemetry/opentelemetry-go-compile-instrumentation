# Configuration and Fine-Tuning

This guide covers how to scope, filter, and tune `otelc` instrumentation for your project. It
assumes you have already completed the [Getting Started](getting-started.md) setup. For the full
rule schema reference, see [Instrumentation Rules](rules.md).

## Experimental concurrent compilation

`OTELC_UNLOCKED_COMPILE=1` allows `otelc go build` and `otelc go install` of
package targets to release the module lock after setup. Setup and restoration
of `go.mod`, `go.sum`, and generated source files remain serialized. Compilation
uses a Go overlay and an invocation-owned metadata directory outside
`.otelc-build`, so another invocation's setup or cleanup cannot delete its inputs.
The invocation directory is removed when the command finishes; abrupt termination
may leave a temporary directory behind.

This is opt-in. Tests, named-file builds, vendored projects, debug builds,
inherited sessions, user-supplied `-overlay`/`-modfile` flags or non-`readonly`
`-mod` flags (including quoted tokens in `GOFLAGS`), builds tracking
`go.work.sum`, and builds where setup's `go.mod` edits make the go command
select a different Go version (for example, setup raises the `go` line above
the local Go) retain the lock throughout compilation.
Restoration failure aborts the build before unlocking rather than compiling
against an unrestored module. Concurrent compilation may not improve wall time
on CPU-limited machines and uses additional temporary disk space. Unlocked
builds use the same `GOCACHE` as `go build`, so they reuse compiler outputs
between builds. Invocation-specific overlay paths can reduce warm-cache reuse even
with a persistent `GOCACHE`. Compare both full rebuilds and incremental builds
before enabling this in CI; releasing the lock does not guarantee a speedup.

Each `otelc go` and `otelc setup` run truncates `debug.log` at start, while it holds
the build lock. With `OTELC_UNLOCKED_COMPILE=1`, runs only append.

### Enable concurrent builds

From your own module, enable the optimization for one package build:

```bash
OTELC_UNLOCKED_COMPILE=1 otelc go build -o ./app ./cmd/app
```

The setting permits compilation to overlap; it does not launch multiple builds
for you. For two commands in the same module, run them concurrently with distinct
output paths. Replace `./cmd/a` and `./cmd/b` with your package targets:

```bash
export OTELC_UNLOCKED_COMPILE=1
export GOCACHE="${XDG_CACHE_HOME:-$HOME/.cache}/otelc/go-build"
mkdir -p "$GOCACHE" bin

otelc go build -o bin/a ./cmd/a &
first=$!
otelc go build -o bin/b ./cmd/b &
second=$!

# Wait for both commands and report failure if either build fails.
status=0
wait "$first" || status=1
wait "$second" || status=1
test "$status" -eq 0
```

Keep the cache outside `.otelc-build`: shared cleanup may remove that directory.
There is no separate setup command to run first; each invocation performs its own
serialized setup and restores the module before releasing the lock. Unsupported
builds automatically keep the lock even when the variable is enabled.

To return to fully locked builds, unset the variable or explicitly set it to `0`:

```bash
unset OTELC_UNLOCKED_COMPILE
# Or override it for one command:
OTELC_UNLOCKED_COMPILE=0 otelc go build -o ./app ./cmd/app
```

To compare modes, time the same commands with `OTELC_UNLOCKED_COMPILE=0` and `1`,
keeping package targets, cache configuration, and Go flags identical. Measure the
wall time until **both** background commands finish, not just the time to launch
them. Warm each mode separately, alternate run order, and report full rebuilds
(`-a`) separately from normal cached builds. Do not compare a cold cache in one
mode with a warm cache in the other.

### Build lock scope and concurrency evaluation

`otelc` uses advisory file locks to protect state during setup and build execution. Understanding what each lock coordinates helps distinguish expected contention from build failures:

- **Work-directory lock:** `.otelc-build.lock` in the work directory protects the `.otelc-build` directory and generated build artifacts. When the work directory is located at the module root, this and the module lock share the same underlying path.
- **Module lock:** `.otelc-build.lock` in the module root protects `go.mod`, `go.sum`, and temporary tool requirements during setup and teardown. Because `otelc` temporarily mutates module files, invocations targeting the same Go module contend on this lock even if distinct `--work-dir` directories are provided.
- **Workspace lock:** In Go workspace mode, `.otelc-build.lock` in the `go.work` directory coordinates updates to `go.work.sum` across member modules.

In standard mode (`OTELC_UNLOCKED_COMPILE=0`), `otelc` holds these locks across the setup phase, the invoked Go compiler subprocess, and cleanup. Note that while `otelc` serializes separate command invocations targeting the same module, Go itself compiles packages in parallel within each subprocess using its configured worker threads (`GOMAXPROCS`).

When evaluating concurrency gains:

- **Use representative multi-target workloads:** Synthetic single-package builds do not reflect real compilation bottlenecks.
- **Isolate disk I/O and cache effects:** Verify that compiler outputs can be cached across invocations by keeping `GOCACHE` pointed to a persistent directory outside `.otelc-build`.
- **Monitor lock wait logs:** If concurrent commands spend significant time waiting on locks, check whether they share a Go module root before considering decoupled build targets or opt-in unlocked compilation.

## Selecting Instrumentations

By default, `otelc` discovers applicable instrumentation rules from the manifest for every
dependency it finds in your module graph. This zero-configuration mode works well for
getting started: run `otelc go build` and all [supported libraries](getting-started.md#supported-libraries)
are instrumented automatically.

For projects that need tighter control — because they use a narrow set of libraries, because
they ship a library themselves, or because they need reproducible, auditable builds — you can
declare exactly which instrumentations to enable either at **build-time** or at **run-time**.

- **Build-Time Selection**: See [External Configuration Sources](external-configuration.md)
for the `otel.instrumentation.go` mechanism that makes this explicit and source-controlled.

### Runtime selection without rebuilding

The `otel.instrumentation.go` mechanism above is resolved at build time. To turn instrumentations
on or off at **runtime** — without rebuilding the binary — set these environment variables, which
the injected SDK reads at startup:

- **`OTEL_GO_ENABLED_INSTRUMENTATIONS`** — comma-separated allowlist. When set, only the listed
  instrumentations run; all others are turned off.
- **`OTEL_GO_DISABLED_INSTRUMENTATIONS`** — comma-separated denylist. The listed instrumentations
  are turned off. Applied after the enabled list.

Names are lowercase and matched case-insensitively, e.g. `nethttp,grpc`. When neither variable is
set, all instrumentations compiled into the binary run (the default). When both are set, the
enabled allowlist is applied first, then the disabled list removes entries from it.

An unrecognized name is silently ignored. Because `OTEL_GO_ENABLED_INSTRUMENTATIONS` is an
allowlist, a typo in it turns off every other instrumentation with no warning, so take care to use
the exact names below.

| Name | Instruments |
| --- | --- |
| `amqp` | RabbitMQ client (`github.com/rabbitmq/amqp091-go`) |
| `anthropic` | Anthropic Go SDK (`github.com/anthropics/anthropic-sdk-go`) |
| `aws_sdk_v2` | AWS SDK for Go v2 (`github.com/aws/aws-sdk-go-v2`) |
| `database` | `database/sql` (standard library) |
| `echo` | Echo web framework (`github.com/labstack/echo/v4`) |
| `elastic` | Elasticsearch client (`github.com/olivere/elastic/v7`) |
| `fiber` | Fiber web framework (`github.com/gofiber/fiber/v2`) |
| `gin` | Gin web framework (`github.com/gin-gonic/gin`) |
| `gocql` | Cassandra gocql driver (`github.com/apache/cassandra-gocql-driver/v2`) |
| `grpc` | gRPC client and server (`google.golang.org/grpc`) |
| `k8s_client_go` | Kubernetes client-go (`k8s.io/client-go`) |
| `kafka` | Kafka producer and consumer (`github.com/segmentio/kafka-go`) |
| `linodego` | Linode API client (`github.com/linode/linodego/v2`) |
| `logs/log` | `log` (standard library) |
| `logs/logrus` | Logrus logger (`github.com/sirupsen/logrus`) |
| `logs/slog` | `log/slog` (standard library) |
| `logs/zap` | Zap logger (`go.uber.org/zap`) |
| `mongodb` | MongoDB driver v1 (`go.mongodb.org/mongo-driver`) |
| `mongodb_v2` | MongoDB driver v2 (`go.mongodb.org/mongo-driver/v2`) |
| `nethttp` | `net/http` client and server (standard library) |
| `openai` | OpenAI Go SDK (`github.com/openai/openai-go`) |
| `opensearch` | OpenSearch client (`github.com/opensearch-project/opensearch-go/v5`) |
| `redis` | go-redis client (`github.com/redis/go-redis/v9`) |
| `runtimemetrics` | Go runtime metrics collected by the injected SDK (no third-party library) |
| `stripe` | Stripe Go SDK (`github.com/stripe/stripe-go`) |

The `net/http` client and server share the `nethttp` name, as do the Kafka producer and consumer
under `kafka`; neither pair can be toggled independently.

```bash
# Run only net/http and gRPC instrumentation
OTEL_GO_ENABLED_INSTRUMENTATIONS=nethttp,grpc ./myapp

# Run everything except net/http
OTEL_GO_DISABLED_INSTRUMENTATIONS=nethttp ./myapp
```

> [!NOTE]
> These variables only gate instrumentations already compiled into the binary. To control what is
> compiled in, use `otel.instrumentation.go` (see
> [External Configuration Sources](external-configuration.md)).

## Application behavior configuration

`--instrumentation-config` selects one application configuration file for
build-time validation. It must appear before the `go` subcommand:

```sh
otelc --instrumentation-config ./instrumentation.yaml go build .
```

The file uses the OpenTelemetry `instrumentation/development` configuration
model and `file_format` 1.x supported by otelc's pinned schema. `otelc` parses
the SDK model with pinned `otelconf/x` and validates selected instrumentation
options against the upstream schema and module metadata. `${ENV}` substitutions
in the file resolve during setup; declared process-start overrides remain a
separate runtime concern. Selected fields not represented by the pinned parser
are rejected rather than silently discarded; unselected blocks are warned
about and ignored.

Setup normalizes the selected option values and metadata defaults into a
versioned JSON snapshot embedded in the application. Hooks can read the
immutable snapshot through `hook.ConfigurationSnapshot()`; the application does
not need the configuration file or a YAML parser at runtime. Selected metadata
and resolved values participate in the Go build-cache identity, while source
paths and process-start environment overrides do not. Changing a selected
configuration value or behavioral metadata therefore rebuilds the affected
instrumented output. Declared process-start overrides and typed rule accessors
are handled by the follow-up configuration issues.

The snapshot has a versioned shape, for example:

```json
{"version":1,"values":{"go.kafka.enabled":true}}
```

The file does not select or enable instrumentation. Configuration for
unselected instrumentation is warned about and ignored. Selected modules
without `metadata.yaml` are reported when the supplied configuration cannot be
validated without their metadata.

Represent option paths with nested YAML mappings rather than literal dotted
keys. Dotted keys at an option-path level are rejected to avoid ambiguity;
dots remain valid as data inside a declared map-valued option.

There is no implicit configuration-file discovery. Supplying the flag more than
once is an error; conflicting file sources are never resolved by precedence.
See the [configuration metadata reference](../tool/internal/configuration/README.md)
for the supported metadata fields and shared catalog.

## Rule Sources and Precedence

`otelc` resolves rules from the following sources, in priority order (highest first):

1. **`OTELC_RULES` environment variable** — path to a rule file or comma-separated list of
   paths. When set, `--rules`, tool files, and manifest discovery are ignored (use
   `--extra-rules` / `OTELC_EXTRA_RULES` to layer additional rules on top).
2. **`--rules` flag** — same format as `OTELC_RULES`. Takes effect when `OTELC_RULES` is not
   set.
3. **Tool files** (`otel.instrumentation.go` / `otelc.tool.go`) — when the project declares
   instrumentations explicitly. See [External Configuration Sources](external-configuration.md).
4. **Manifest-based automatic discovery** — dynamically discovers rules for dependencies matching the
   instrumentation manifest when no explicit tool file or `--rules` flag is provided.

Each base source entirely replaces those below it. Base sources are not merged: when `--rules` is provided,
tool files and manifest discovery are not consulted.

To layer additional rule files on top of `otel.instrumentation.go` (or an active base source)
without replacing it, use `--extra-rules` or `OTELC_EXTRA_RULES` (see
[Loading Rules](rules.md#loading-rules)).

### Using `--rules` for development and debugging

`--rules` loads rules from a file or a directory tree. Paths can be comma-separated to load
from multiple locations:

```bash
# Single file
otelc --rules my-rules.yml go build .

# Directory — all *.otelc.yml and otelc.yml files inside are loaded
otelc --rules custom-rules/ go build .

# Multiple sources
otelc --rules base-rules/,extra.otelc.yml go build .
```

Each rule file is read once, even if it appears more than once in the list or in a listed
directory. When two rule files define a rule with the same name, the rule from the file that comes
last is used. Files come in list order. The files in a directory come in path-name order
(`a.otelc.yml` before `b.otelc.yml`). A file that appears again later in the list counts at its
last position.

> [!NOTE]
> `--rules` is a global `otelc` flag and must appear **before** the `go` subcommand.
> `otelc go` passes all arguments after `go` directly to the Go toolchain without parsing
> them, so `otelc go build --rules ...` would forward `--rules` to `go build` instead.

The `OTELC_RULES` environment variable accepts the same format and is useful in CI pipelines
where you want to inject rules without modifying the build command:

```bash
OTELC_RULES=ci-rules/ otelc go build .
```

> [!NOTE]
> `--rules` and `OTELC_RULES` are intended for development and debugging, not for production
> configuration. For stable, versioned instrumentation, use the `otel.instrumentation.go`
> mechanism described in [External Configuration Sources](external-configuration.md).

## Build server

`otelc go` starts a local build server to share build metadata and export resolution
between compiler processes. Set `OTELC_BUILD_SERVER=off` to use disk artifacts and
local export resolution instead. If the server fails, `otelc` uses this fallback
and logs the error to `debug.log` when `--debug` (`OTELC_DEBUG=1`) is set.

## Limiting the Whole Build's Duration

`--timeout` (or `OTELC_BUILD_TIMEOUT`) bounds the whole `otelc go` invocation: setup, the `go`
command it runs, and every `toolexec` process that command spawns. It is off by default; Ctrl-C
and a CI job's own time limit already stop a hung build without it. Set it when you specifically
want `otelc` itself to give up and exit non-zero after a fixed duration, for example to fail fast
in a script rather than rely on an outer timeout that would also kill unrelated work:

```bash
otelc --timeout 10m go build .
```

A nested `otelc` build (one a test binary runs, or one otelc starts itself to resolve a
rule-added import) shares the outer build's deadline instead of getting its own fresh timeout,
the same way `--rules`/`OTELC_RULES` are inherited.

> [!NOTE]
> For `otelc go test`, this also bounds running the tests themselves, which overlaps with Go's
> own `-timeout` flag to `go test`. The two serve different purposes: `go test -timeout` catches
> a single hung test, while `--timeout` here is a backstop on the entire `otelc` invocation
> (setup included). Prefer `go test -timeout` for the former; use `--timeout` only when you need
> the latter.

## Narrowing What Gets Instrumented

Rules target packages and locations within them using three fields — the full schema is in
[Instrumentation Rules](rules.md). This section covers when to reach for each one.

- **`target`** — the package import path. Use an exact path for a single package, a
  [glob](rules.md#glob-targets) (`google.golang.org/grpc*`) to cover a package family, or
  `$root` to match your own module without hardcoding its path. See
  [Special `target` values](rules.md#special-target-values).
- **`version`** — restricts the rule to a [version range](rules.md#top-level-fields).
  Omit to match all versions.
- **`where.file`** predicates narrow to specific source files:
  - `has_func` / `has_struct` — when the same function name appears in multiple files and
    only one should be hooked.
  - `has_package` — use alongside a glob target to distinguish `foo` from `foo_test` within
    the same match.
  - `is_test` — restrict a rule to test builds (`otelc go test`) or exclude them. Has no
    effect under `otelc go build`.
  - `all-of`, `one-of`, `not` — compose predicates. See
    [`where.file` semantics](rules.md#wherefile-semantics).

### Source directives (`//otelc:ignore`, `//otelc:instrument`)

When you cannot express an exclusion through a rule — or want the opt-out to live next to the
code it applies to — annotate the source directly. These directives are line comments with
**no space after `//`** (`//otelc:ignore`, not `// otelc:ignore`).

- **Ignore a single function.** Put `//otelc:ignore` in the comment directly above a function
  or method declaration. No rule changes the function:

  ```go
  //otelc:ignore
  func doNotInstrument() { /* ... */ }
  ```

  - Rules that target the function (`inject_hooks`, `inject_code`, `expand_directive`) are
    skipped, and no trampoline is injected.
  - `wrap_call`, `set_fields`, and `wrap_literal` skip the calls and struct literals in the
    function, also in its function literals.
  - Hooks do not run while the function runs, such as the hooks of an `inject_hooks` rule on
    a library function that it calls. This includes the functions it calls and its deferred
    calls, and also the callbacks it runs, such as the handler that an ignored middleware calls.
    A goroutine that it starts, with `go f()` or `go func() { ... }()`, runs with hooks
    on, and so does a function literal that runs after the function returns.

- **Ignore a whole file.** Put `//otelc:ignore` in the file's leading comment block, before
  the `package` clause. Every rule targeting that file is skipped:

  ```go
  //otelc:ignore

  package mypkg
  ```

- **Opt specific functions back in.** In a file that carries a file-level `//otelc:ignore`,
  add `//otelc:instrument` above a function to force that one to be instrumented anyway:

  ```go
  //otelc:ignore

  package mypkg

  //otelc:instrument
  func stillInstrumented() { /* ... */ }
  ```

- **Ignore a single call site.** Put `//otelc:ignore` in the comment directly above the
  statement that holds the call. That one call is skipped and every other call to the same
  function stays instrumented:

  ```go
  //otelc:ignore
  db, err := sql.Open("postgres", dsn)
  ```

  This form covers a call to a function you do not own — for example a library's `sql.Open` —
  as it annotates your own call site, not the library's declaration. It works for both a
  `wrap_call` rule and an `inject_hooks` rule.

Keep in mind:

- Only **function rules** are overridable. A file-level `//otelc:ignore` unconditionally skips
  non-function rules (struct/raw/call/decl/directive) for that file — there is no
  `//otelc:instrument` equivalent to force them through.
- If a function carries both `//otelc:instrument` and `//otelc:ignore`, **`//otelc:ignore`
  wins** — the directive closest to the declaration takes precedence.
- The annotated statement must not return, break, continue, or jump out of its enclosing
  block. Assign the call's result to a variable in its own statement, then use the variable in
  the control-flow statement on its own, unannotated line.
- The annotated statement must hold only one call. `//otelc:ignore` suppresses hooks for the
  whole statement, so a statement with more than one call, such as `combine(a(), b())`, would
  suppress hooks for every call in it. Give each other call its own statement first, then use
  its result in the annotated statement.

## Runtime Tuning

`otelc` injects an OpenTelemetry SDK initialization package into instrumented binaries. The
SDK reads standard OTel environment variables at startup. There is no `otelc`-specific
configuration for exporters, samplers, or resource attributes — set those through the
[OTel SDK environment variable specification](https://opentelemetry.io/docs/specs/otel/configuration/sdk-environment-variables/).

Two `otelc`-specific runtime knobs bound the goroutine-local storage (GLS) span tracker.
Instrumentation that does not pass `context.Context` through all call boundaries relies on GLS
to propagate trace context:

- `OTEL_GLS_MAX_SPANS` (default `1000`) controls the depth of a single goroutine's local span
  stack. Once a goroutine's *live* (unended) span count reaches this limit, further spans are
  not tracked for implicit propagation: `trace.SpanFromContext(context.Background())` on that
  goroutine keeps returning the span that was already on top of the stack until it ends and the
  stack drops back below the limit. This is logged at debug level
  (`OTEL_LOG_LEVEL=debug`); increase the limit if legitimately deep call stacks trigger it.
  Values must be positive integers; any other value (including `0`, negative numbers, and
  non-numeric strings) is silently ignored and the default is used. For example,
  `OTEL_GLS_MAX_SPANS=2000` allows up to 2000 live spans per goroutine.
- `OTEL_GLS_MAX_SPAN_STATES` (default `100000`) bounds the shared span lifecycle map used across
  all goroutines to recognize when a span has ended. Once it is full, the oldest tracked entry is
  evicted (also logged at debug level) to make room for new spans. Eviction marks that entry
  ended, so a span still in flight loses implicit propagation and spans started under it are no
  longer linked to it as parent. Raise the limit if a workload keeps more spans concurrently in
  flight than the default allows.
- `OTEL_LOG_LEVEL` (values: `none`, `debug`, `info`, `warn`, `error`; default `none`) controls
  `otelc`'s own runtime logging, including the GLS eviction and per-goroutine cap messages
  above. Logging is off unless you set a level; unknown values also turn it off. Logs go to
  stderr. Set it to `debug` to surface the messages above.
- **`OTEL_GO_SIMPLE_SPAN_PROCESSOR`** — set to `true` to use `SimpleSpanProcessor` instead of
  the default `BatchSpanProcessor` for the trace exporter, exporting each span immediately
  rather than in batches. Useful for debugging when you need spans to appear without waiting
  for a batch timeout, at the cost of export throughput. Must be exactly the lowercase string
  `true`; unlike `OTEL_SDK_DISABLED` below, other values (`True`, `TRUE`, `1`) are ignored.

One standard OTel variable worth calling out explicitly is **`OTEL_SDK_DISABLED`**: set to
`true` (case-insensitive) to disable the injected SDK entirely — no providers are installed
and no telemetry is collected or exported. Every other value, including unset, leaves the SDK
enabled.

See the [GLS operation notes in opentelemetry-go-compile-contrib](https://github.com/open-telemetry/opentelemetry-go-compile-contrib/blob/main/docs/instrument-guide.md#gls-operation-for-otel-sdk-instrumentation) for the
operational constraints.

Run-time behavior can also be controlled using the two `otelc`-specific environment variables:

- `OTEL_GO_ENABLED_INSTRUMENTATIONS`: Use this to specify which instrumentations should be enabled at run-time itself.
- `OTEL_GO_DISABLED_INSTRUMENTATIONS`: Use this to specify which instrumentations to disable at run-time.

## Verifying Your Configuration

After a build, the file `.otelc-build/matched.json` lists every rule that matched a dependency
and the locations it was applied. Inspect it to confirm that the instrumentations you expect
are active:

```bash
cat .otelc-build/matched.json | jq '.[].Name'
```

If instrumentation is not applied, `otelc` prints a warning to stderr:

```
Warning: no instrumentation will be applied
```

Common causes:

- The `target` import path does not match any dependency in the module graph (check with
  `go list -m all`).
- The `version` range excludes the version actually in use.
- A `--rules` or `OTELC_RULES` override replaced the rules that would have matched.
- The project uses `otel.instrumentation.go` but the declared packages have no matching rules.

For a structured diagnosis workflow, see [Troubleshooting](troubleshooting.md).

The `.otelc-build/` directory is retained after every build and removed only when you run
`otelc cleanup`. It also contains `debug.log`, `debug/main/otelc.runtime.go`, and other
artifacts described in [Inspecting Build Artifacts](troubleshooting.md#inspecting-build-artifacts).
`otelc` writes a `.gitignore` into it that ignores everything, so git does not list the directory
as untracked, and `git clean -fd` keeps it. Use `otelc cleanup` or `git clean -fdx` to remove it.

## See Also

- [Instrumentation Rules](rules.md) — full rule schema reference, including all `where.file`
  predicates, target glob grammar, and rule type definitions.
- [External Configuration Sources](external-configuration.md) — declare instrumentations
  explicitly via `otel.instrumentation.go` for reproducible, auditable builds.
- [Troubleshooting](troubleshooting.md) — diagnose why instrumentation was not applied.
