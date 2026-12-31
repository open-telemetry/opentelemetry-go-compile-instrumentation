# Instrumentation Rules Documentation

## Table of Contents

- [Schema Reference](#schema-reference)
  - [Rule shape](#rule-shape)
  - [Top-level fields](#top-level-fields)
  - [Added-import cycles](#added-import-cycles)
  - [Quick demo](#quick-demo)
  - [`where` semantics](#where-semantics)
    - [`where.one-of`](#whereone-of)
  - [`where.file` semantics](#wherefile-semantics)
  - [`do` semantics](#do-semantics)
    - [Application order](#application-order)
  - [Modifier names → rule types](#modifier-names--rule-types)
  - [Special `target` values](#special-target-values)
  - [Glob targets](#glob-targets)
  - [Target lists](#target-lists)
  - [Valid and invalid shapes](#valid-and-invalid-shapes)
- [Loading Rules](#loading-rules)
  - [Rule Source Precedence](#rule-source-precedence)
- [Rule Types](#rule-types)
  - [1. Function Hook Rule](#1-function-hook-rule)
  - [2. Struct Field Injection Rule](#2-struct-field-injection-rule)
  - [3. Raw Code Injection Rule](#3-raw-code-injection-rule)
  - [4. Call Wrapping Rule](#4-call-wrapping-rule)
    - [Example 1: Wrapping Standard Library Calls](#example-1-wrapping-standard-library-calls)
    - [Example 2: Third-Party Library with Custom Alias](#example-2-third-party-library-with-custom-alias)
    - [Example 3: Using IIFE for Complex Wrapping with Deferred Cleanup](#example-3-using-iife-for-complex-wrapping-with-deferred-cleanup)
    - [Example 4: Appending gRPC Interceptors (non-ellipsis)](#example-4-appending-grpc-interceptors-non-ellipsis)
    - [Example 5: Appending gRPC Interceptors (ellipsis call)](#example-5-appending-grpc-interceptors-ellipsis-call)
  - [5. Directive Rule](#5-directive-rule)
  - [6. File Addition Rule](#6-file-addition-rule)
  - [7. Named Declaration Rule](#7-named-declaration-rule)
  - [8. Composite Literal Rule](#8-composite-literal-rule)
  - [9. Expose Variables Rule](#9-expose-variables-rule)

This document explains the different types of instrumentation rules used by the Go compile-time instrumentation tool. These rules, defined in YAML files, allow for the injection of code into target Go packages.

The schema is the 2-tier `target` / `version` + `where` / `do` surface decided in [ADR-0003](adr/0003-structured-rule-schema.md). `where` carries non-package selectors, `do` carries modifiers, and the modifier name in `do` declares the rule type.

Rules are typically distributed as `*.otelc.yml` files within instrumentation packages. Instrumentation packages may also contain an `otel.instrumentation.go` (or `otelc.tool.go`) file that composes other instrumentation packages through blank imports.

## Schema Reference

### Rule shape

Every rule file declares the minimum `otelc` version required to read it. The reserved
top-level `version` key is followed by map entries whose keys are rule names:

```yaml
version: "v1.2.0"

rule_name:
  target: <package pattern or list>   # required
  version: <version range>            # optional
  required: <bool>                    # optional; fail setup if the rule matches nothing
  where:                              # optional; non-package selectors
    <selector keys>
    file:
      <file predicate keys>
  do:                                 # required; modifier(s)
    - <modifier name>:
        <modifier keys>
  imports:                            # optional; injected imports
    <alias>: <path>
  name: <explicit name>               # optional; defaults to YAML key
```

The file-level `version` is a released `otelc` semantic version. Each rule's nested
`version` field is unrelated: it limits the versions of the target package to which that
rule applies. When a package contains multiple rule files, `otelc` enforces the highest
minimum version declared by those files. Legacy files without a top-level `version` are
treated as requiring `v1.0.0` and produce a warning.

> [!NOTE]
> `otelc` v1.2.0 is the first release that supports the top-level `version` key.
> Earlier releases parse every top-level key as a rule and reject a scalar
> `version` entry, so they cannot read a file that declares it; those releases
> use the instrumentation rules bundled with them instead. Published
> instrumentation rule files — including the rules published in
> `opentelemetry-go-compile-contrib` — declare `version: "v1.2.0"`. A rule file that relies on
> functionality added in a later `otelc` release should declare that release as
> its minimum version.

### Top-level fields

| Key        | Required | Meaning                                                                         |
| ---------- | -------- | ------------------------------------------------------------------------------- |
| `target`   | yes      | Package pattern, or a list of them, matched against the `-p` flag.              |
| `version`  | no       | Version range `start_inclusive,end_exclusive`. Omit to match all.               |
| `required` | no       | `true` fails setup when the target package is in the build but nothing matches. |
| `where`    | no       | Non-package selectors and file-level predicates.                                |
| `do`       | yes      | Ordered modifier list. Modifier name declares the rule type.                    |
| `imports`  | no       | `alias: path` map merged into instrumented files.                               |
| `name`     | no       | Explicit rule name; defaults to the YAML map key.                               |

Field notes:

- `target` (pattern or list, required): The import path of the Go package to be instrumented. For example, `golang.org/x/time/rate` or `main` for the main package. May also be a glob to match a package family — see [Glob targets](#glob-targets). It can also be a list of patterns, including entries that exclude packages. See [Target lists](#target-lists).
- `version` (string, optional): Specifies a version range for the target package using the format `start_inclusive,end_exclusive`. For example, `v0.11.0,v0.12.0` matches versions ≥ `v0.11.0` and < `v0.12.0`. Omit to match all versions.
- `required` (bool, optional): When `true`, setup fails if the rule's target package is in the build, at a version inside `version`, but the rule matches nothing in it. Defaults to `false`.
  Only modifiers that accept `required`: `inject_hooks`, `inject_code`, `add_struct_fields`, `assign_value`. `expose_vars` rejects the key because setup already fails on a missing name.
  `required: true` cannot be combined with the `where.file.is_test` predicate. `is_test` limits a rule to either test builds or normal builds, so a correct rule would fail setup under `otelc go build` or `otelc go test`.
  It also cannot be combined with the `param_implements`, `result_implements`, `last_result_implements`, or `struct.implements` selectors. The setup-phase match does not check them against type information, so it could not detect that the rule matches nothing. See [Matching by interface](#matching-by-interface).
- `where` (map, optional): Non-package selectors. Flat selector keys inside `where` are an implicit `all-of`. File-level predicates live under `where.file`. See [ADR-0003](adr/0003-structured-rule-schema.md#where-semantics) for the full list of selector keys and the qualifier composition (`all-of`, `one-of`, `not`).
- `do` (sequence, required): Ordered list of modifier entries. Each entry is a single-key map whose key names the modifier (`inject_hooks`, `inject_code`, `add_struct_fields`, `add_file`, `wrap_call`, `expand_directive`, `assign_value`, `set_fields`, `wrap_literal`, `expose_vars`). A single-modifier rule may also use map form (`do: <modifier>: …`), but the canonical form is the sequence form.
- `imports` (map[string]string, optional): A map of imports to inject into the instrumented file. The key is the import alias and the value is the import path. For standard imports without an alias, use the package name as both key and value. For blank imports, use `_` as the key. Function hook rules do not require this field — their imports are detected automatically from the hook source file.

  ```yaml
  imports:
    fmt: "fmt"       # Standard import: import "fmt"
    ctx: "context"   # Aliased import: import ctx "context"
    _: "unsafe"      # Blank import: import _ "unsafe"
  ```

  The injected code uses the aliases as written. When the instrumented file already imports a path under another alias, otelc imports the path again under the rule's alias. If the file no longer uses its own import of that path after the rule is applied, otelc renames that import to the rule's alias instead. The build fails when a parameter, result, or local variable at the place where the code is injected has the same name as an alias that the code uses, or when a declaration in the file does. A dot import is the exception: the file must dot-import the path itself.

  When the rules remove the last use of another import of the file, for example a `wrap_call` template that drops the matched call, otelc blanks that import (`_ "path"`), so the package stays in the build. An import that the file did not use before the rules ran is left as it is. A dot import is not blanked by this mechanism, so the build still fails if the rules remove its last use indirectly (for example, inside the arguments of some other call the rules rewrite). The one exception is a `function_call` rule matching a dot-imported call directly (see below): if every call that rule matched through the dot import had its identifier replaced away, otelc blanks that dot import itself.

#### Added-import cycles

otelc resolves a rule-added import with a nested build. That build sees each package's original imports only, so Go cannot detect a cycle that the added imports form: when the rule for `p` adds an import of `q` and the rule for `q` adds an import of `p`, each nested build starts another one and the build never ends. otelc stops this and fails the build:

```
rules add an import cycle: p adds q; q adds p
```

The added imports must not require each other in a cycle. This applies to the `imports` field and to function hook rules alike, whose imports are resolved the same way.

An added import must also not depend on the package it is added to. Each compile only sees its own imports, so the compiles succeed and the link fails with an error such as `inittask ... is not schedulable`. otelc checks this before it compiles and fails the build:

```
rule "wrap_new" adds import "example.com/app/helper" to "example.com/app/a", but example.com/app/helper imports example.com/app/a
```

To fix it, exclude the package from the rule's target (see [Target lists](#target-lists)). A `wrap_call` rule is checked only for the packages where it wraps a call, and a `set_fields` rule only for the packages where it changes a literal. An import that the rule's code does not use is not checked. For a `method_call` rule, otelc type-checks a package only when the import that the rule adds to it could close a cycle.

### Quick demo

A single rule that instruments `(*sql.DB).Exec` — but only in files that also define an `init` function:

```yaml
instrument_sql_exec:
  target: database/sql
  where:
    func: Exec
    recv: "*DB"
    file:
      all-of:
        - has_func: init
  do:
    - inject_hooks:
        before: BeforeExec
        after: AfterExec
        path: github.com/example/sqlinstr
```

`target` pins the rule to the `database/sql` package. The `where` block narrows it further: `func` + `recv` together match only the `(*sql.DB).Exec` method. The `where.file` block adds a file-level gate — the hook is injected only into source files that also declare an `init` function (useful when setup code lives alongside `init`). Finally, `do` names the modifier (`inject_hooks`) and declares this as a Function Hook Rule; the tool will call `BeforeExec` at entry and `AfterExec` at exit, importing them from the given path automatically.

### `where` semantics

- Flat selector keys inside `where` are an implicit `all-of`.
- Composition sub-groups `all-of`, `one-of`, `not` may appear at any position
  to compose nested selector groups.
- Point selector keys recognized at the top of `where`:
  `func`, `recv`, `struct`, `struct_literal`, `function_call`, `method_call`,
  `directive`, `kind`, `identifier`.
- File-level predicates live under `where.file`.
- `target` and `version` **must not** appear inside `where`. They are
  package-scope selectors and stay top-level.

#### `where.one-of`

`one-of` at the top of `where` lets one rule match several functions or
several calls. All of these rules use the same `do` and keep the name of the rule entry.

```yaml
# Hook both sql.Open and sql.OpenDB with the same hooks.
trace_open:
  target: database/sql
  where:
    one-of:
      - func: Open
      - func: OpenDB
  do:
    - inject_hooks:
        before: BeforeOpen
        after: AfterOpen
        path: github.com/example/sqlinstr
```

This rule loads as two Function Hook Rules: one for `Open` and one for
`OpenDB`.

- `one-of` must be a non-empty list. Each item is a map that sets exactly one
  selector.
- `func`, `function_call`, `method_call`, and `struct_literal` are the
  supported selectors.
- None of `func`, `function_call`, `method_call`, or `struct_literal` can also
  be set next to `one-of`. Add them to the list instead.
- Other keys set next to `one-of`, such as `recv` and `file`, apply to every
  alternative.
- With `required: true`, every alternative must match.

### `where.file` semantics

- Predicate keys: `has_func`, `has_recv`, `has_struct`, `has_directive`,
  `has_package`, `is_test`. Combinator keys: `all-of`, `one-of`, `not`.
- `has_recv` inside `where.file` narrows `has_func` to a specific receiver type.
- `has_package` matches source files whose **declared `package` clause** equals
  the given name. This is the `package foo` line in the source file, not the
  import path (use `target` for that) and not the build's test-ness (use
  `is_test` for that). Its main use case is with a glob target that spans
  multiple compiles: `example.com/foo*` matches both `example.com/foo` and
  `example.com/foo_test`; `has_package` then selects which declared name to
  instrument. See the example below.
- `is_test` is a tri-state boolean that gates on whether the file belongs to a
  test build — a compilation the Go toolchain produces only under `go test` (a
  package augmented with its `_test.go` files, an external `xxx_test` package,
  or the generated test-main runner). `is_test: true` matches only test builds,
  `is_test: false` only non-test builds, and omitting it applies no filter. It
  takes effect when building through `otelc go test`; a plain `otelc go build`
  never produces test builds. Production code in a package whose tests are all
  external (`package xxx_test`, no in-package `_test.go`) shares a single
  compile with normal builds, so `is_test` cannot gate that code. It cannot be
  used in a rule that sets `required: true`.
- Exactly one leaf predicate must be active per `where.file` node;
  compositions are expressed via `all-of` / `one-of` / `not`.
- `has_directive` matches source files that contain the specified Go compiler directive
  in the file's leading run of comments (before the `package` clause). Directives
  attached to declarations or other AST nodes are not treated as file-level directives.
- During the setup phase, leaf predicates (`has_func`, `has_recv`,
  `has_struct`, `has_directive`, `has_package`, `is_test`) and the `where.file` combinators
  documented below are executed. `all-of` and `not` placed at the top level of
  `where` (outside `where.file`) are validated but return a descriptive "not yet
  supported" error at build time. `one-of` at the top level of `where` is
  supported for `func`, `function_call`, `method_call`, and `struct_literal`
  alternatives. See [`where.one-of`](#whereone-of).

**`has_package` example — filter within a glob-matched package family:**

`target` selects by import path. An exact target already distinguishes
`example.com/foo` from `example.com/foo_test` — they compile under distinct
import paths. `has_package` adds value with a glob target that covers both:

```yaml
# Apply only to external test files (package foo_test) within the foo* family.
# The glob target matches both example.com/foo and example.com/foo_test;
# has_package narrows to the external test package, is_test guards test builds.
trace_external_test:
  target: example.com/foo*
  where:
    func: TestHelper
    file:
      all-of:
        - is_test: true
        - has_package: foo_test
  do:
    - inject_hooks:
        before: BeforeTestHelper
        path: example.com/foo/otel
```

#### Combining `where.file` predicates

`all-of`, `one-of`, and `not` compose `where.file` predicates into boolean
expressions. A combinator **owns the node it appears on**: it cannot be mixed
with a sibling leaf predicate (`has_func`, `has_struct`, etc.) or another
combinator on the same node — that combination is **rejected at build time**
with a descriptive error, never silently ignored. Nest predicates inside the
combinator to express multiple conditions; combinators may be nested to any
depth. Presence is keyed on the YAML key, so an explicit empty list (for
example `all-of: []`) is a deliberate predicate, not an omission.

`all-of` matches when **every** nested predicate matches (logical AND); an
empty `all-of: []` matches vacuously (always true).

```yaml
# Instrument Connect only in the driver-registration file — the source file
# that declares both an `init` function and the `Driver` type.
register_driver:
  target: github.com/example/sqldriver
  where:
    func: Connect
    file:
      all-of:
        - has_func: init
        - has_struct: Driver
  do:
    - inject_hooks:
        before: BeforeConnect
        path: github.com/example/sqldriver/otel
```

`one-of` matches when **at least one** nested predicate matches (logical OR);
an empty `one-of: []` never matches (vacuously false).

```yaml
# Instrument Exec in the files that hold the driver's statement-execution
# code — those declaring either a `Conn` or a `Stmt` type.
trace_exec:
  target: github.com/example/sqldriver
  where:
    func: Exec
    file:
      one-of:
        - has_struct: Conn
        - has_struct: Stmt
  do:
    - inject_hooks:
        before: BeforeExec
        path: github.com/example/sqldriver/otel
```

`not` matches when its single nested predicate does **not** match (logical
negation). Unlike `all-of`/`one-of`, `not` is unary — it wraps exactly one
predicate, so there is no list and thus no empty-set case.

```yaml
# Instrument Connect everywhere except the in-memory mock file — the source
# file that declares a `MockConn` type, which must not be wrapped.
trace_connect:
  target: github.com/example/sqldriver
  where:
    func: Connect
    file:
      not:
        has_struct: MockConn
  do:
    - inject_hooks:
        before: BeforeConnect
        path: github.com/example/sqldriver/otel
```

### `do` semantics

`do` accepts two YAML shapes; both normalize to the same ordered internal list:

```yaml
# Sequence form — canonical, supports one or more modifiers.
do:
  - inject_hooks:
      before: BeforeOpen
      path: github.com/example/sql

# Map form — sugar for a single modifier.
do:
  inject_hooks:
    before: BeforeOpen
    path: github.com/example/sql
```

Rules:

- The sequence form is canonical and used in all in-repo examples.
- Each list item is a single-key map whose key names the modifier.
- Duplicate modifier kinds are allowed. Items of the same kind are applied in declaration order. See [Application order](#application-order) for what this means for the generated code.
- `do` must not be missing or empty.

#### Application order

otelc applies the rules that match a file one at a time. `add_file` and `expose_vars` rules come first. By default, the other rules are applied by modifier kind, in this order: `inject_hooks`, `add_struct_fields`, `inject_code`, `wrap_call`, `set_fields` and `wrap_literal`, `expand_directive`, `assign_value`. Rules of the same kind keep an order that does not change between builds, but that depends on where the rules come from.

`expand_directive`, and `inject_code` without `pattern`, put their code above the code that is already at the start of the function, so the code of the rule applied last runs first. This is also true for two items of one `do` sequence: the code of the second item runs first. `inject_code` with `pattern` puts its code next to the matched statement. With `placement: before`, the code of the rule applied first runs first. With `placement: after`, the code of the rule applied last runs first.

To set the order of this code, use `order` (integer, optional, default `0`) on an `inject_code` or `expand_directive` modifier. Rules with a lower `order` are applied first, so at the start of a function the code of a rule with a higher `order` runs first. Rules with the same `order` keep the default order. `order` changes the order of rules of all kinds. For example, an `inject_code` with a negative `order` is applied before the `inject_hooks` rules, so its code runs after their `before` hooks. The other modifiers do not accept `order`, and `order` is not accepted at the top level of a rule.

In this example, the tracer must start before the span of an annotated `main` starts, and stop after the span ends:

```yaml
start_tracer:
  target: main
  where:
    func: main
  do:
    - inject_code:
        order: 50
        raw: |-
          tracer.Start()
          defer tracer.Stop()
  imports:
    tracer: example.com/tracer

span_directive:
  target: main
  where:
    directive: "otelc:span"
  do:
    - expand_directive:
        template: |-
          span := tracer.StartSpan("{{ .FuncName }}")
          defer span.End()
  imports:
    tracer: example.com/tracer
```

Without `order`, `start_tracer` is applied first and the span code runs before `tracer.Start()`. With `order: 50`, the result is:

```go
//otelc:span
func main() {
    tracer.Start()
    defer tracer.Stop()
    span := tracer.StartSpan("main")
    defer span.End()
    // original body
}
```

### Modifier names → rule types

| Modifier            | Internal rule type  |
| ------------------- | ------------------- |
| `inject_hooks`      | `InstFuncRule`      |
| `inject_code`       | `InstRawRule`       |
| `add_struct_fields` | `InstStructRule`    |
| `add_file`          | `InstFileRule`      |
| `wrap_call`         | `InstCallRule`      |
| `expand_directive`  | `InstDirectiveRule` |
| `assign_value`      | `InstDeclRule`      |
| `set_fields`        | `InstLitRule`       |
| `wrap_literal`      | `InstLitRule`       |
| `expose_vars`       | `InstVarRule`       |

**Planned:** rule type will be derived from the modifier key in `do`. The current implementation still infers from field presence and ignores the modifier name; see #546 for the planned migration.

### Special `target` values

- `target: main` — matches the compile-time package named `main`. Under
  `otelc go test`, the main package compiles under its import path instead, so
  `target: main` does not reach it or its `_test.go` files. List `main` together
  with `$root` (or the import path) to cover both builds and tests.
- `target: test_main` — not currently supported; reserved for future work.
- `target: $root` — matches the root module of the build and every package
  below it. If a build spans multiple modules, it matches the union of all
  resolved roots. The setup phase expands this selector through the normal glob
  target matcher, so rules do not need to hardcode the application's module
  path. It does not match packages named `main`, which compile as `main`
  rather than under the module path; list both to reach them.
- Both `$root` and `main` can also be excluded in a [target list](#target-lists):
  `not: main` keeps a rule out of the main package, and `not: $root` keeps it
  to dependencies outside the root module.
- An empty or whitespace-only `target` is rejected at load time: `target` is
  the sole package selector, so a rule without one can never match.

### Glob targets

`target` accepts glob syntax so a single rule can instrument a whole package
family instead of one exact import path. A target is treated as a glob when it
contains any of `*`, `?`, `[`, or `{`; otherwise it stays an exact match and
keeps the fast map-lookup path.

Glob matching uses [`bmatcuk/doublestar`](https://github.com/bmatcuk/doublestar#patterns);
`/` is the segment delimiter:

| Pattern | Matches | Does **not** match |
| --- | --- | --- |
| `example.com/svc/*` | `example.com/svc/users` | `example.com/svc`, `example.com/svc/users/v2` |
| `example.com/svc/**` | `example.com/svc` and every descendant (`example.com/svc/users/v2`) | `example.com/other` |

- `*` matches within a single segment and never crosses `/`. `?`, `[...]`
  character classes, and `{alt1,alt2}` alternation also work per doublestar.
- `**` matches zero or more whole segments (`example.com/svc/**` matches both
  `example.com/svc` and `example.com/svc/users/v2`). Per doublestar, a `**`
  fused into a segment (`foo**`, `**bar`) is treated as a single-segment `*`.
- A malformed pattern (for example an unclosed `[`) is rejected at load time. A
  reversed range such as `[z-a]` is **not** an error; it simply never matches.

See the [doublestar pattern reference](https://github.com/bmatcuk/doublestar#patterns)
for the full grammar.

### Target lists

`target` also accepts a list, the same way in every rule type. Each entry is a
pattern (an import path, a glob, `$root`, or `main`) that adds packages, or a
`not:` entry whose pattern removes them:

```yaml
wrap_get:
  target:
    - $root
    - main
    - not: example.com/app/internal/generated/**
  where:
    function_call: net/http.Get
  do:
    - wrap_call:
        replace: tracedGet({{ . }})
```

- A package is selected when it matches at least one pattern and no `not:`
  entry. The order of the entries does not matter.
- A list selects nothing by default, so it needs at least one pattern. A list
  of only `not:` entries is rejected at load time.
- A single string is the same as a list with one pattern.

### Valid and invalid shapes

```yaml
# Minimal valid rule
open_hook:
  target: database/sql
  where:
    func: Open
  do:
    - inject_hooks:
        before: BeforeOpen
        path: github.com/example/sql

# File-level predicate — only in files that also declare an init function
open_hook_with_init:
  target: database/sql
  where:
    func: Open
    file:
      has_func: init
  do:
    - inject_hooks:
        before: BeforeOpen
        path: github.com/example/sql

# Several functions in one rule — loads as one rule per alternative
open_hooks:
  target: database/sql
  where:
    one-of:
      - func: Open
      - func: OpenDB
  do:
    - inject_hooks:
        before: BeforeOpen
        path: github.com/example/sql

# target inside where is rejected
invalid_target_in_where:
  where:
    target: net/http   # ERROR: target must be top-level
    func: Serve
  do:
    - inject_hooks:
        before: BeforeServe
        path: github.com/example/nethttp

# empty do is rejected
invalid_empty_do:
  target: net/http
  do: []             # ERROR: do must not be empty

# multi-key do item is rejected
invalid_multi_key_do_item:
  target: net/http
  do:
    - inject_hooks:
        before: BeforeServe
        path: github.com/example/nethttp
      inject_code:   # ERROR: each do item must be a single-key map
        raw: println("bad")

# scalar where.file is rejected
invalid_where_file_shape:
  target: net/http
  where:
    file: init       # ERROR: where.file must be a map
  do:
    - add_file:
        file: helpers.go
        path: github.com/example/helpers
```

---

## Loading Rules

Rules are normally distributed through instrumentation packages and enabled using `otel.instrumentation.go` (or `otelc.tool.go`) files.

For development and debugging, rules may also be loaded directly using the `--rules` (or `OTELC_RULES` environment variable) flag, or layered on top of existing rule sources using `--extra-rules` (or `OTELC_EXTRA_RULES`).

### Rule Source Precedence

When multiple base rule sources are present, `otelc` resolves the primary rule set using the following precedence order (highest to lowest):

1. `OTELC_RULES` environment variable
2. `--rules` flag
3. `otel.instrumentation.go` / `otelc.tool.go`
4. Default embedded rules.

Only the highest-precedence base source that is present is used:

- If `OTELC_RULES` is set, `--rules` and tool-file discovery are ignored.
- If `--rules` is provided, discovery through tool files is skipped.
- If an `otel.instrumentation.go` (or `otelc.tool.go`) file exists, embedded
  rules are not used.
- Default embedded rules are only used when no higher-precedence rule source is
  available.

#### Layering Extra Rule Files (`--extra-rules` / `OTELC_EXTRA_RULES`)

Unlike `--rules` and `OTELC_RULES`, which replace tool-file discovery, `--extra-rules` (and `OTELC_EXTRA_RULES`) are **additive**: they load additional rule files or directories (comma-separated, using the same format as `--rules`) and append them after the resolved base rules.

- When both `--extra-rules` and `OTELC_EXTRA_RULES` are set, `--extra-rules` takes precedence over `OTELC_EXTRA_RULES` (passing `--extra-rules=` disables `OTELC_EXTRA_RULES`).
- Rules loaded from `--extra-rules` / `OTELC_EXTRA_RULES` are combined with `otel.instrumentation.go` (or whichever base rule source is active) in deterministic order: base rules first, followed by extra rules.
- If a canonical rule file was already loaded by the active base source, it is skipped in `--extra-rules` / `OTELC_EXTRA_RULES` so its rules are not applied twice.

For task-oriented guidance on choosing between these sources and verifying your
configuration, see [Configuration and Fine-Tuning](configuration.md). For the full
protocol of the tool-file mechanism (how imports are resolved, how rule files are
discovered), see [External Configuration Sources](external-configuration.md).

---

## Rule Types

There are several types of rules, each designed for a specific kind of code modification. Rule type is determined by the modifier name inside `do`.

### 1. Function Hook Rule

This is the most common rule type. It injects function calls at the beginning (`before`) and/or end (`after`) of a target function or method.

**Use Cases:**

- Wrapping functions with tracing spans.
- Adding logging statements to function entries and exits.
- Recording metrics about function calls.

**Selectors (under `where`):**

- `func` (string, required): The name of the target function to be instrumented.
- `recv` (string, optional): The receiver type for a method. For a standalone function, this field should be omitted. For a pointer receiver, it should be prefixed with `*`, e.g., `*MyStruct`. Write the type name alone, without its package or type parameters: a method of `GenStruct[T]` uses `*GenStruct` or `GenStruct`. A `func` or `recv` that is not written this way fails when the rule loads.

To hook several functions with one rule, list them as `func` alternatives under [`where.one-of`](#whereone-of).

**Modifier (`do: - inject_hooks:`):**

- `before` (string, optional): The name of the function to be called at the entry of the target function.
- `after` (string, optional): The name of the function to be called just before the target function returns.
- `path` (string, required): The import path for the package containing the `before` and `after` hook functions.

  The package referenced by `path` must be available in the user's module at build time. When using
  `otel.instrumentation.go` (whether written manually or generated automatically), the imported
  module is added to the build graph automatically. When supplying rules via `--rules` or the
  `OTELC_RULES` environment variable, the package must already be listed in the user's `go.mod`.

**Example:**

```yaml
hook_helloworld:
  target: main
  where:
    func: Example
  do:
    - inject_hooks:
        before: MyHookBefore
        after: MyHookAfter
        path: "go.opentelemetry.io/otelc/demo/app/basic/instrumentation"
```

This rule will inject `MyHookBefore` at the start of the `Example` function in the `main` package, and `MyHookAfter` at the end. The hook functions are located in the specified `path`.

The tool automatically reads the hook source file and ensures all of its imports are present in the build. No `imports:` field is needed for function hook rules.

#### Signature Sub-Filters

By default the rule matches any function with the given name (and optional receiver). Eight optional sub-filters, placed under `where` alongside `func`, can narrow the match further by inspecting the function's parameter and result types. All specified sub-filters must match (AND logic); omitting a sub-filter places no constraint on that aspect of the signature. The same sub-filters, except for `param_implements`, `result_implements`, and `last_result_implements`, apply to `inject_code` rules.

| Field | Type | Semantics |
| --- | --- | --- |
| `signature` | object | Exact match — the parameter list and result list must match the given type sequences in order |
| `signature_contains` | object | Partial match — at least one of the listed arg types appears anywhere in the parameter list **or** at least one of the listed return types appears anywhere in the result list |
| `result` | string | Any return type matches the named type |
| `last_result` | string | The last return type matches the named type |
| `param` | string | Any parameter type matches the named type |
| `param_implements` | string | Any parameter type is the named interface or implements it |
| `result_implements` | string | Any return type is the named interface or implements it |
| `last_result_implements` | string | The last return type is the named interface or implements it |

`signature` and `signature_contains` each take an object with two optional lists:

- `args` — type names for parameters
- `returns` — type names for results

Type names follow the form `[*][pkg.]Name`, for example `error`, `context.Context`, `*http.Request`. Matching is structural (AST-level) rather than type-checker-based, so the package qualifier must match the local identifier used in the source file (typically the last path component, e.g. `http` for `"net/http"`).

> **Note on scalar filter semantics:** `result`, `last_result`, and `param` perform an exact type-name match. For example, `result: error` matches functions that literally return the `error` type, but not functions that return a concrete type (e.g. `*MyError`) that happens to implement `error`. Use `result_implements`, `last_result_implements`, and `param_implements` to also match such types; see [Matching by interface](#matching-by-interface).
>
> **Composite types:** A type name can be a slice, array, map, channel, variadic or function type, written as in Go: `[]byte`, `[4]byte`, `map[string]any`, `chan struct{}`, `<-chan error`, `...string`, `*[]byte`, or `func(context.Context) error`. Package-qualified names inside them use the import path, as in `[]*net/http.Request`. A composite name matches only that shape: `[]byte` does not match `[]string`, `[4]byte`, or `...byte`, and the element type alone does not match either, so `args: [string]` matches a `string` argument, not `[]string` or `chan string`. A `func` type is compared by its parameter and result types, without names. `struct{}` matches only the empty struct, and `interface{}` is the same as `any`. A named generic type such as `Seq[T]` and an interface with methods cannot be written, and a filter that is not valid fails the build with an error.

**Example — match only functions with a specific signature:**

```yaml
hook_open:
  target: example.com/store
  where:
    func: Open
    signature:
      args: [context.Context, string]
      returns: ["*Connection", error]
  do:
    - inject_hooks:
        before: OnOpen
        path: example.com/hooks/store
```

The rule only applies when `Open` takes exactly a `context.Context` and a `string` and returns exactly a `*Connection` and an `error`. Functions named `Open` with different signatures are left untouched.

**Example — match any function that accepts a `context.Context`:**

```yaml
hook_ctx_funcs:
  target: example.com/worker
  where:
    func: Process
    signature_contains:
      args: [context.Context]
  do:
    - inject_hooks:
        before: OnProcess
        path: example.com/hooks/worker
```

**Example — match functions whose last return value is `error`:**

```yaml
hook_fallible:
  target: example.com/db
  where:
    func: Query
    last_result: error
  do:
    - inject_hooks:
        before: OnQuery
        path: example.com/hooks/db
```

**Example — match by interface:**

```yaml
hook_fallible_custom:
  target: example.com/db
  where:
    func: Query
    param_implements: context.Context
    last_result_implements: error
  do:
    - inject_hooks:
        before: OnQuery
        path: example.com/hooks/db
```

This rule matches `func Query(c *RequestContext, q string) (*Rows, *QueryError)` when `*RequestContext` implements `context.Context` (for example through an embedded `context.Context` field) and `*QueryError` implements `error`.

#### Matching by interface

The `param_implements`, `result_implements`, and `last_result_implements` selectors and the `FuncArgumentThatImplements` and `FuncReturnThatImplements` template helpers take the name of an interface type, written as `[pkg.]Name` where `pkg` is the import path of its package (for example `error`, `context.Context`, `net/http.Handler`). A parameter or result matches when its type is that interface or implements it:

- The method set of the declared type decides, as in Go. A `T` value whose methods have pointer receivers does not implement the interface, and a `*T` does.
- A struct that embeds the interface, such as `struct{ context.Context }`, implements it.
- A parameter whose type is a type parameter matches when its constraint implements the interface, for example `T` in `func F[T context.Context](t T)`. A type parameter constrained by `any` does not match.
- The receiver of a method is never a parameter.
- A pointer type, or a name that resolves to a type that is not an interface (for example `int` or `net/http.Request`), is an error.

otelc type checks the target package once, before it changes any file, and only when one of its rules uses these selectors or helpers. A setup-phase match does not use type information, so a function rule with these selectors is first matched by name, receiver and the other sub-filters, and the instrument phase then skips the functions that do not satisfy them. For this reason, these selectors cannot be used in a rule that sets `required: true`.

When there is no type information for a parameter or result, it matches by type name, as `param` and `FuncArgumentOfType` do. This happens when the package has a type error that affects that type (otelc ignores type errors in the rest of the package), and for every parameter when the package of the interface is not visible from the target package: the target package does not import it, and the exported API of its imports does not refer to it.

**Stack frames and line markers:**

The trampoline call that the tool adds to the target function gets the same line markers as the code of the Raw Code Injection Rule. In stack traces, it shows the file `/<generated>` (on Windows, `<generated>` at the root of the volume). The original statements of the function keep their original file path and line number. See "Stack frames and line markers" in the [Raw Code Injection Rule](#3-raw-code-injection-rule) section.

### 2. Struct Field Injection Rule

This rule adds one or more new fields to one or more target struct types.

**Use Cases:**

- Adding a context field to a struct to enable tracing through its methods.
- Extending existing data structures with new information without modifying the original source code.
- Attaching per-instance state to every exported struct or every struct implementing an interface in a package without listing each type name individually.

**Selectors (under `where`):**

- `struct` (string or object, required): Selects which package-level struct type declarations to modify.
  - **Exact name (string):** Matches the single struct with that name (for example `struct: MyStruct`).
  - **Filter (object):** Matches every non-generic package-level defined struct declaration in the target package that satisfies all specified predicates (at least one key is required; generic structs such as `type Box[T any] struct{}`, type aliases, and blank `_` declarations are skipped):
    - `exported` (bool, optional): `true` matches only exported struct declarations; `false` matches only unexported struct declarations; omitting it matches both.
    - `implements` (string, optional): Interface type name written as `[pkg.]Name` (for example `error`, `io.Closer`, `net/http.Handler`). Reuses the same type-aware resolution model as [Matching by interface](#matching-by-interface): otelc type-checks the target package once at instrument time, and a struct `T` matches when either `T` or `*T` implements the interface (both value-receiver and pointer-receiver methods satisfy the check). A pointer type or a name that resolves to a non-interface type is an error. If the interface type is not visible to the target package (neither from an imported package nor referenced by the exported API of its imports), the rule matches nothing (there is no type-name fallback as with function-signature selectors).

When a pattern rule matches, `add_struct_fields` (including `accessors: true`) applies to every matched struct declaration in the package. Under `--debug` (`OTELC_DEBUG=1`), otelc logs the matched struct names and records them in the `structs` field of the setup and instrument `*.matches.jsonl` decision streams, so rule authors can see when the matched set changes between library versions. Note that `setup.matches.jsonl` records AST candidates matching the visibility filter before the instrument phase evaluates `implements` with `go/types`, while each file's `<file>.matches.jsonl` records the structs actually modified at instrument time.

> **Caveats for pattern selectors:** Adding fields to every matching struct changes the layout of all matched types. This can break unkeyed struct literals (`T{1, 2}`), type comparability (`==` or map keys when the added field type is non-comparable, such as `any`), `encoding/binary` size or layout assumptions, and `runtime`/stdlib structs with compiler-known layouts. If any matched struct already declares a field with the same name, the build fails with an error.

**Modifier (`do: - add_struct_fields:`):**

- `new_field` (list of objects, required): A list of new fields to add to the struct. Each object in the list must contain:
  - `name` (string, required): The name of the new field. It must be a valid Go identifier.
  - `type` (string, required): The Go type of the new field.
  - `accessors` (bool, optional): Also add a getter and a setter for the field that a hook package
    can call. See [Field accessors for hooks](#field-accessors-for-hooks).

**Example:**

```yaml
add_new_field:
  target: main
  where:
    struct: MyStruct
  do:
    - add_struct_fields:
        new_field:
          - name: NewField
            type: string
```

This rule adds a new field named `NewField` of type `string` to the `MyStruct` struct in the `main` package.

**Example (selecting structs by pattern):**

```yaml
tag_exported_closers:
  target: example.com/lib
  where:
    struct:
      exported: true
      implements: io.Closer
  do:
    - add_struct_fields:
        new_field:
          - name: otelState
            type: any
            accessors: true
```

This rule adds `otelState any` and the `otelcGet_<Struct>_otelState` / `otelcSet_<Struct>_otelState` accessors to every exported struct in `example.com/lib` whose value or pointer type implements `io.Closer`.

**Import Handling:**

If your new struct fields use types from external packages, specify those imports at the top level (`imports` is shared across selectors and modifiers):

```yaml
add_context_field:
  target: main
  where:
    struct: MyStruct
  do:
    - add_struct_fields:
        new_field:
          - name: ctx
            type: context.Context
  imports:
    context: "context"
```

#### Field accessors for hooks

A hook package compiles against the uninstrumented target package, so it cannot see a field that
`add_struct_fields` adds. Set `accessors: true` on the field and otelc also adds two functions to
the target package, `otelcGet_<Struct>_<Field>` and `otelcSet_<Struct>_<Field>`, each marked with
`//go:linkname`. The hook package declares them without a body and links to them by their symbol
name, which is the target package's escaped symbol prefix, a `.`, and the function name:

```yaml
conn_state:
  target: example.com/lib
  where:
    struct: Conn
  do:
    - add_struct_fields:
        new_field:
          - name: otelState
            type: any
            accessors: true
```

```go
package hooks

import (
	_ "unsafe" // for go:linkname

	"example.com/lib"
)

//go:linkname connState example.com/lib.otelcGet_Conn_otelState
func connState(c *lib.Conn) any

//go:linkname setConnState example.com/lib.otelcSet_Conn_otelState
func setConnState(c *lib.Conn, v any)
```

The symbol prefix is not always the raw import path. Go escapes it the same way as
`cmd/internal/objabi.PathToPrefix` (otelc has a copy in `util.LinknameSymbolPrefix` in
`tool/util/shared.go`): a `.` in the last path element becomes `%2e`, and `%`, `"`, spaces, control
characters and non-ASCII bytes become `%xx` anywhere in the path. For a target such as
`gopkg.in/yaml.v3`, the hook must write:

```go
//go:linkname nodeState gopkg.in/yaml%2ev3.otelcGet_Node_otelState
func nodeState(n *yaml.Node) any
```

Writing `gopkg.in/yaml.v3.otelcGet_Node_otelState` instead fails at link time with
`relocation target not defined`. Paths like `example.com/lib` or `github.com/nats-io/nats.go/jetstream`,
whose last element has no dot, are unchanged.

This gives hooks per-instance state without a global side table keyed by the object. Packages in
the module cache must not get new imports, so pick a field type the target file can already spell:
a predeclared type such as `any`, or a type from a package that file already imports. If the
target module's `go.mod` declares a Go version older than 1.18, as
`gopkg.in/yaml.v3` does, write `interface{}` instead, since `any` does not exist at that language
version. The hook declarations must match the field type exactly. Accessors are not
supported on generic structs or on a `_` field.

### 3. Raw Code Injection Rule

This rule injects a string of raw Go code at the beginning of a target function. This offers great flexibility but should be used with caution as the injected code is not checked for correctness at definition time.

**Use Cases:**

- Injecting complex logic that cannot be expressed with a simple function call.
- Quick and dirty debugging or logging.
- Prototyping new instrumentation strategies.
- Custom instrumentation for traces and metrics.

**Selectors (under `where`):**

- `func` (string, optional): The name of the target function. Without `func`, the rule targets every function, method, and function literal whose signature satisfies the signature sub-filters, so at least one of them is required. See [Selecting functions by signature](#selecting-functions-by-signature).
- `recv` (string, optional): The receiver type for a method, written as for [Function Hook Rule](#1-function-hook-rule). Requires `func`.
- `signature`, `signature_contains`, `param`, `result`, `last_result` (optional): The same signature sub-filters as [Function Hook Rule](#signature-sub-filters). They narrow the match to functions whose parameter and result types satisfy the filter. A filter that does not match leaves the function uninstrumented.
- `kind` (string, optional): `func` limits the rule to function and method declarations, and `func_literal` to function literals. `func_literal` requires a rule without `func`. When `kind` is not set, a rule with `func` targets declarations, and a rule without `func` targets both.
- `pattern` (string, optional): The position within the function where the raw code should be injected. By default, the code is injected at the start of the function body. If provided, the value must be a valid regular expression. Requires `func`.

  The pattern is matched against the canonical gofmt representation for each statement in the function body (not always the exact original source formatting). The injected code is placed immediately before/after the first statement that matches the pattern.

  If no statement matches the pattern, an error is returned.

- `placement` (string, optional): Determines where to inject the raw code when a `pattern` is specified. Can be either `before` (default) or `after`.

**Modifier (`do: - inject_code:`):**

- `raw` (string, required): The raw Go code to be injected. The code will be inserted at the beginning of the target function. If the string contains `{{`, it is additionally rendered as a Go standard [text/template](https://pkg.go.dev/text/template) template using the shared function template variables below before being parsed; code with no `{{` is injected verbatim, unaffected by this rendering step.

- `lang` (string, optional): The minimum Go language version required by the injected code (e.g. `go1.18` or `go1.21`). When set, `otelc` raises the `-lang` flag on the compile command when the target module declares an older Go version. This allows modern language features like `any` or generics to compile. Language versions higher than `lang` are never lowered.

- **`//go:nosplit` safety check:** When `inject_code` injects statements into a function marked `//go:nosplit`, calls to functions or methods declared with a Go body in the same package (including `add_file` sources) that lack `//go:nosplit` fail instrumentation with a descriptive error. Mark helper functions called from `//go:nosplit` targets with `//go:nosplit`.

Top-level `imports` (map[string]string, optional): A map of imports to inject into the target file. Required when the injected code references packages not already imported by the target. Same format as [Top-level fields](#top-level-fields).

**Template Placeholders:**

| Placeholder                             | Replaced with                                                                                 |
| --------------------------------------- | --------------------------------------------------------------------------------------------- |
| `{{.FuncName}}`                         | The name of the target function, or "" for a function literal                                 |
| `{{.FuncArgument N}}`                   | The identifier of the N-th (0-indexed) parameter, excluding the receiver                      |
| `{{.FuncReturn N}}`                     | The identifier of the N-th (0-indexed) return value                                           |
| `{{.FuncArgumentCount}}`                | The number of parameters, excluding the receiver                                              |
| `{{.FuncReturnCount}}`                  | The number of return values                                                                   |
| `{{.Receiver}}`                         | The identifier of the target method's receiver; errors if the target has no receiver          |
| `{{.FuncArgumentThatImplements iface}}` | The first parameter, excluding the receiver, whose type is or implements the interface, or "" |
| `{{.FuncReturnThatImplements iface}}`   | The first return value whose type is or implements the interface, or ""                       |

Whitespace and `-` trim markers around the placeholder are honored per normal `text/template` rules, so `{{.FuncName}}`, `{{ .FuncName }}`, and `{{- .FuncName -}}` are equivalent. Unnamed parameters and return values, and blank (`_`) names, are assigned a synthetic name the first time a template references them. A `{{ ... }}` span that names one of these placeholders but is otherwise malformed (an out-of-range index, or `{{.Receiver}}` on a function with no receiver) fails the build with a descriptive error. Because the template engine is Go's `text/template`, standard control-flow actions such as `{{if}}`/`{{else}}`/`{{end}}` and `{{range}}` are also available.

**Example with function template variables:**

```yaml
raw_args:
  target: main
  where:
    func: divide
  do:
    - inject_code:
        raw: |-
          println("enter {{ .FuncName }}, arg0={{ .FuncArgument 0 }}")
```

Given `func divide(a int, b int) (int, error) { ... }`, the injected code becomes `println("enter divide, arg0=a")`.

**Example with `{{.Receiver}}`:**

```yaml
raw_receiver:
  target: main
  where:
    func: Divide
    recv: "*Calculator"
  do:
    - inject_code:
        raw: |-
          println("enter {{ .FuncName }}, recv={{ .Receiver }}")
```

Given `func (c *Calculator) Divide(a int, b int) (int, error) { ... }`, the injected code becomes `println("enter Divide, recv=c")`.

**Example:**

```yaml
raw_helloworld:
  target: main
  where:
    func: Example
  do:
    - inject_code:
        raw: 'go func(){ println("RawCode") }()'
```

This rule injects a new goroutine that prints "RawCode" at the start of the `Example` function in the `main` package.

**Example with imports:**

Raw code frequently references packages that the target file does not already import. Use the top-level `imports:` field to inject those declarations:

```yaml
raw_with_hash:
  target: main
  where:
    func: Example
  do:
    - inject_code:
        raw: |
          go func(){
            h := sha256.New()
            h.Write([]byte("RawCode"))
            fmt.Printf("RawCode: %x\n", h.Sum(nil))
          }()
  imports:
    fmt: "fmt"
    sha256: "crypto/sha256"
```

**Example with pattern:**

Sometimes you may want to inject raw code at a specific location within the function body rather than at the start. Use the `pattern` field with a regex pattern to specify the injection point:

```yaml
raw_with_pattern:
  target: main
  where:
    func: Example
    pattern: '^println\\("hello"\\)$'
  do:
    - inject_code:
        raw: 'go func(){ println("RawCode") }()'
```

If `Example()` looks like this:

```go
func Example() {
  if true {
    println("hello")
  }
}
```

The injected code will be placed immediately before the `println("hello")` statement.

Note the pattern starts with `^`. During AST traversal, outer statements (such as `if`, `for`, or `go func`) are visited before their inner statements. Since matching is performed on the formatted string of each statement, a loose pattern may accidentally match a parent statement if it contains the target code.

Anchoring the pattern with `^` (and usually `$`) ensures that only the exact statement is matched, preventing insertion at the wrong level (e.g., before an entire block instead of the intended inner statement).

**Stack frames and line markers:**

The tool puts a `/*line /<generated>:1*/` directive on the first statement of each run of injected statements. The next injected lines get the next line numbers in `/<generated>`: 2, 3, and so on. These numbers count printed lines, not statements. An injected statement that uses several lines takes several numbers. In stack traces, injected code shows the file `/<generated>`. On Windows, the file is at the root of the volume of the instrumented file, for example `C:\<generated>`, or `\\server\share\<generated>` for a UNC path. For an extended UNC path (`\\?\UNC\server\share\...`), the file is `\\?\UNC\server\share\<generated>` with Go 1.27 and later, and `\\?\UNC\<generated>` with Go 1.26, because the volume that Go finds for this path is different. The name is absolute, so Go does not join it with the directory of the file, and it does not depend on the work directory of the compiler. A stack filter can match it exactly, or by the suffix `<generated>`. For an extended UNC path, use the suffix if the filter must work with Go 1.26 and Go 1.27. The first original statement after a run gets a directive that restores its original absolute file path and line number. The next original statements keep their original lines. The first original declaration of an instrumented file also gets a restore directive, also when no rule changed it. The reason is that the compiler reads a copy of the file in a work directory, so without this directive the code above the first run shows the path of the copy. Exception: the tool cannot restore an original file name (from a `//line` directive in the source) that has characters that cannot be in a comment, or that ends in `:` and digits (for example `foo:7`), because Go would read these digits as a line number. Then the code after the injected code can show `/<generated>` until the next valid position. Exception: injected code that starts with its own line directive that Go reads (a `/*line*/` comment, or a `//line` comment at the top level) keeps that position, and gets no `/<generated>` directive. Exception: when the printer changes the layout of the user code, the lines after it are off until the next directive. For example, the printer puts two statements of one line on two lines, so the second statement and the code after it are one line late. Exception: if the volume name of the instrumented file has characters that cannot be in a comment, the file of the injected code is `<generated>`, without a volume. This name is relative, so Go 1.27 joins it with the directory of the instrumented file, and Go 1.26 does not.

The same applies to the trampoline code of the [Function Hook Rule](#1-function-hook-rule).

A `//line` comment of the user inside a function body (for example, in code that goyacc writes) stays in the file. The printer indents it, so Go would ignore it. The tool adds a restore directive after it, so the code keeps the line that the comment gives. This is done in every function of an instrumented file, also in a function that no rule changed. The same exceptions apply as above. Also, the tool cannot restore a statement directly after a comment that gives line 1 (for example `//line foo.go:1`), because its directive must give line 0, which Go does not accept. The tool then restores the next statement. Directives have a line and no column. A `/*line*/` comment of the user is not changed.

A rule can also put generated code inside a statement that the user wrote (for example, a call rule that replaces a call with a wrapper of several lines, or a struct rule that adds a field to a type declaration). The tool does not put a directive on this code: it keeps the line of the statement. Known limit: a stack frame in this code shows the user file, and not `/<generated>`. The extra printed lines move the lines after it, so the tool restores the next original statement (or the closing brace of the block, or the next top-level declaration). The same is true for a `//line` comment of the user inside an expression (for example, in the arguments of a call or in a composite literal): the printer indents it, so the tool restores the code after it.

With `go build -trimpath`, the Go compiler rewrites the original file path in the same way as for normal Go files. Injected code stays in `/<generated>` (on Windows, `<generated>` at the root of the volume), because the compiler does not rewrite this name. For a UNC path, the name includes the server and the share (for an extended UNC path, only with Go 1.27 and later).

#### Selecting functions by signature

A rule without `func` targets every function body of its target packages whose signature satisfies the signature sub-filters: function declarations, method declarations, and function literals, nested literals and literals in package-level variables included. A declaration without a body is skipped. The rule only targets function bodies of the source, not code that other rules inject.

This rule wraps the returned error of every function, method, and function literal of the application, `main` included:

```yaml
wrap_errors:
  target: [$root, main]
  where:
    last_result: error
  do:
    - inject_code:
        raw: |-
          {{- with .FuncReturnOfType "error" }}
          defer func() {
            if {{ . }} != nil {
              {{ . }} = otelcfmt.Errorf("wrapped: %w", {{ . }})
            }
          }()
          {{- end }}
  imports:
    otelcfmt: fmt
```

Add `kind: func_literal` to only change function literals, or `kind: func` to only change declarations. `recv` and `pattern` cannot be used without `func`.

### 4. Call Wrapping Rule

This rule wraps function calls at call sites with instrumentation code. Unlike the Function Hook Rule which instruments function definitions, this rule instruments where functions are called.

**Use Cases:**

- Wrapping HTTP client calls with tracing.
- Adding context to database query calls.
- Monitoring third-party library calls without modifying the library.
- Call-site specific instrumentation (different behavior per call location).

**Selectors (under `where`):**

| Field           | Type   | Required                             | Notes                                                                            |
| --------------- | ------ | ------------------------------------ | -------------------------------------------------------------------------------- |
| `function_call` | string | One of `function_call`/`method_call` | Qualified function name: `package/path.FunctionName`                             |
| `method_call`   | string | One of `function_call`/`method_call` | Qualified method name: `package/path.Type.Method` or `package/path.*Type.Method` |

To wrap calls to several functions or methods with one rule, list them as `function_call` or `method_call` alternatives under [`where.one-of`](#whereone-of). Use `{{ .CallMethodName }}` or `{{ .CallFuncName }}` to preserve the matched call name when rebuilding calls in `replace`.

**Modifier (`do: - wrap_call:`):**

| Field           | Type       | Required                                     | Notes                                                                                                                                                                                                                                                   |
| --------------- | ---------- | -------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `replace`       | string     | No (one of `replace`/`append_args` required) | Uses `{{ . }}` for the original call, or `{{ .CallReceiver }}`, `{{ .CallArguments }}` and `{{ .CallArgument N }}` for its parts. Must produce a Go expression, and a call expression when the matched call is the call of a `defer` or `go` statement. |
| `append_args`   | `[]string` | No (one of `replace`/`append_args` required) | Go expression strings appended as additional arguments to the matched call                                                                                                                                                                              |
| `variadic_type` | string     | No                                           | Element type for the ellipsis IIFE wrapper (e.g. `grpc.DialOption`). Required when any matched call uses `...` spread.                                                                                                                                  |

Top-level `imports` (map[string]string, optional): Additional imports needed for injected code (alias: path). Packages must be in the target module's `go.mod`.

**`replace` and `append_args` are independent and can both be set.** When both are present, `append_args` is applied first (arguments are appended to the call), then `replace` wraps the modified call.

**`replace` String System:**

The `replace` field uses Go's standard [text/template](https://pkg.go.dev/text/template) package for code generation. This provides:

- **Placeholder Substitution**: `{{ . }}` is replaced with the original function call's AST node
- **Placeholder Requirement**: The replace string must contain `{{ . }}`, `{{ .CallReceiver }}`, `{{ .CallArguments }}` or `{{ .CallArgument N }}`. Without `{{ . }}`, the original call is dropped and the new expression is built from its parts
- **Type Safety**: The replace string is compiled at rule creation time and validated
- **Expression Output**: The replace string must produce a valid Go expression; the result may be any expression type (not limited to call expressions). The exception is the call of a `defer` or `go` statement, which Go requires to be a call: there the result must be a call expression, or the build fails

Currently supported replace string features:

- Simple wrapping: `wrapper({{ . }})`
- IIFE (Immediately-Invoked Function Expression): `(func() T { return {{ . }} })()`
- Complex expressions with multiple statements using IIFE
- Replacing the call with another call that takes the same arguments: `tracedConnect({{ .CallArgument 0 }}, {{ .CallArgument 1 }})`
- Rebuilding a method call around a wrapped receiver: `{{ .CallReceiver }}.With(fields()...).Info({{ .CallArguments }})`

**Template Placeholders:**

| Placeholder                             | Replaced with                                                                                                    |
| --------------------------------------- | ---------------------------------------------------------------------------------------------------------------- |
| `{{.FuncName}}`                         | The name of the annotated function                                                                               |
| `{{.FuncArgument N}}`                   | The identifier of the N-th (0-indexed) parameter of the enclosing function, excluding the receiver               |
| `{{.FuncReturn N}}`                     | The identifier of the N-th (0-indexed) return value of the enclosing function                                    |
| `{{.FuncArgumentCount}}`                | The number of parameters of the enclosing function, excluding the receiver                                       |
| `{{.FuncReturnCount}}`                  | The number of return values of the enclosing function                                                            |
| `{{.Receiver}}`                         | The identifier of the enclosing method's receiver                                                                |
| `{{.FuncArgumentOfType type}}`          | The first parameter of the enclosing function, excluding the receiver, matching the given type                   |
| `{{.FuncReturnOfType type}}`            | The first return value of the enclosing function matching the given type                                         |
| `{{.FuncArgumentThatImplements iface}}` | The first parameter of the enclosing function, excluding the receiver, whose type is or implements the interface |
| `{{.FuncReturnThatImplements iface}}`   | The first return value of the enclosing function whose type is or implements the interface                       |
| `{{.CallReceiver}}`                     | The source text of the receiver expression of the wrapped method call itself (`log` in `log.Info(msg)`)          |
| `{{.CallMethodName}}`                   | The method name of the wrapped method call itself (`Info` in `log.Info(msg)`)                                    |
| `{{.CallFuncName}}`                     | The function name of the wrapped function call itself (`Get` in `http.Get(url)`)                                 |
| `{{.CallArgument N}}`                   | The source text of the N-th (0-indexed) argument of the wrapped call expression itself                           |
| `{{.CallArgumentCount}}`                | The number of arguments in the wrapped call expression itself                                                    |
| `{{.CallArguments}}`                    | The source text of all arguments of the wrapped call expression itself, as written, including a final `...`      |

These resolve against two different things: `Func*`/`Receiver` placeholders describe the **enclosing function** (the innermost function declaration or function literal that contains the matched call site), while `Call*` placeholders describe **the matched call expression itself** — e.g. for `fmt.Println("hello", name)`, `{{.CallArgument 0}}` is the literal `"hello"`, not one of the enclosing function's parameters. In the same way, in `func (s *Server) Handle(log *Logger) { log.Info("x") }`, `{{.Receiver}}` is `s` and `{{.CallReceiver}}` is `log`.

When the call is inside a function literal, the `Func*` placeholders describe that literal, not the function declaration around it. A literal has no name, so `{{.FuncName}}` is `""` there, and `{{.Receiver}}` is the receiver of the method that contains the literal. A literal can also sit outside every function declaration, e.g. `var handler = func(ctx context.Context) { ... }`, and its parameters are available the same way.

A call site with no enclosing function or function literal (e.g. a package-level variable initializer such as `var resp, _ = http.Get(url)`) gives `""` for `{{.FuncArgumentOfType}}`, `{{.FuncReturnOfType}}`, `{{.FuncArgumentThatImplements}}` and `{{.FuncReturnThatImplements}}`, as when nothing matches, so a template can test the result and fall back to `{{ . }}`. The other `Func*` placeholders and `{{.Receiver}}` fail the build there with a descriptive error. `{{.Receiver}}` additionally fails the build if the enclosing function is not a method (has no receiver). `Call*` placeholders don't need an enclosing function, but only work when the wrapped expression is itself a function call — using one on a non-call expression (e.g. a decl rule's `wrap` applied to `var x = 5`) also fails the build with a descriptive error. `{{.CallReceiver}}` and `{{.CallMethodName}}` additionally require a call matched by `method_call`: a `function_call` rule that uses them fails to load, and a decl or literal `wrap`, which has no `method_call`, fails the build. `{{.CallFuncName}}` is only available when calling a named function (without `method_call`): a `method_call` rule that uses it fails to load, and calling an anonymous function literal fails the build.

`{{.CallReceiver}}` renders the receiver as written at the call site. It does not add the `&` or `*` that Go adds for a method call, and it names the outer value for a method promoted from an embedded field. `{{.CallArguments}}` renders an empty string for a call without arguments, so a template that puts another argument after it breaks on such calls (`info({{.CallArguments}}, extra)` becomes `info(, extra)`). Guard it with `{{ if .CallArgumentCount }}`…`{{ end }}`. When the call spreads its last argument (`log.Info(msg, fields...)`), the rendered list ends with `...`, so it must be the last argument of the call in the template.

Whitespace and `-` trim markers around the placeholder are honored per normal `text/template` rules, so `{{.FuncName}}`, `{{ .FuncName }}`, and `{{- .FuncName -}}` are equivalent. Unnamed parameters and return values and blank (`_`) names, are assigned a synthetic name the first time a template references them.

**Example: `FuncArgument`**

```yaml
wrap_println:
  target: main
  where:
    function_call: fmt.Println
  do:
    - wrap_call:
        replace: |-
          (func() (int, error) {
            println("handler arg:", {{ .FuncArgument 0 }})
            return {{ . }}
          })()
```

Given:

```go
func Handler(name string) {
    fmt.Println("hello")
}
```

`{{ .FuncArgument 0 }}` resolves to `name`:

```go
func Handler(name string) {
    (func() (int, error) {
        println("handler arg:", name)
        return fmt.Println("hello")
    })()
}
```

**Example: `Receiver`**

```yaml
wrap_println_recv:
  target: main
  where:
    function_call: fmt.Println
  do:
    - wrap_call:
        replace: |-
          (func() (int, error) {
            println("handler recv:", {{ .Receiver }})
            return {{ . }}
          })()
```

Given:

```go
func (h Handler) Serve(name string) {
    fmt.Println("hello")
}
```

`{{ .Receiver }}` resolves to `h`:

```go
func (h Handler) Serve(name string) {
    (func() (int, error) {
        println("handler recv:", h)
        return fmt.Println("hello")
    })()
}
```

**Example: `CallArgument` and `FuncArgumentOfType`**

```yaml
wrap_println:
  target: main
  where:
    function_call: fmt.Println
  do:
    - wrap_call:
        replace: |-
          (func() (int, error) {
            println("call arg0:", {{ .CallArgument 0 }}, "nargs:", {{ .CallArgumentCount }}, "reader ok:", {{ .FuncArgumentOfType "io.Reader" }} != nil)
            return {{ . }}
          })()
```

Given:

```go
func Handler(r io.Reader, name string) {
    fmt.Println("hello", name)
}
```

`{{ .CallArgument 0 }}` resolves to the call's own first argument (`"hello"`, a literal - not one of `Handler`'s parameters), `{{ .CallArgumentCount }}` resolves to `2`, and `{{ .FuncArgumentOfType "io.Reader" }}` resolves to `r` (the enclosing function's parameter):

```go
func Handler(r io.Reader, name string) {
    (func() (int, error) {
        println("call arg0:", "hello", "nargs:", 2, "reader ok:", r != nil)
        return fmt.Println("hello", name)
    })()
}
```

**Evaluation of the receiver and arguments:**

A template that uses `{{.CallReceiver}}`, `{{.CallArguments}}` or `{{.CallArgument N}}` must evaluate the receiver and the arguments as the original call does. In such a template, every placeholder that stands for code of the original call counts, including `{{ . }}`. The build fails with a descriptive error when the template output uses a receiver or argument the wrong number of times, out of order, or inside a function literal under `defer`/`go`. The check counts the uses in the output text, so it does not see loops, conditions, or `&&` and `||`.

- A receiver or argument that is a name or a literal, wrapped in any mix of selectors and parentheses (`s.log`, `a.b.c`, `(log)`), can be used any number of times, or not at all.
- Any other receiver or argument, such as a call (`getLogger()`), must be used exactly once, in the order of the original call: the receiver first, then the arguments from left to right.
- When the matched call is the call of a `defer` or `go` statement, the template must not use the receiver or an argument inside a function literal. The statement evaluates them when it runs, and a function literal would evaluate them later.

**Example: `CallReceiver` and `CallArguments`**

```yaml
wrap_info:
  target: main
  where:
    method_call: go.uber.org/zap.*Logger.Info
  do:
    - wrap_call:
        replace: '{{ .CallReceiver }}.With(tracefields.From({{ .FuncArgumentOfType "context.Context" }})...).Info({{ .CallArguments }})'
  imports:
    tracefields: example.com/tracefields
```

Given:

```go
func handle(ctx context.Context, log *zap.Logger, fields []zap.Field) {
    log.Info("handled", fields...)
    defer getLogger().Info("done")
}
```

The call is rebuilt around its receiver, and the arguments are forwarded as written:

```go
func handle(ctx context.Context, log *zap.Logger, fields []zap.Field) {
    log.With(tracefields.From(ctx)...).Info("handled", fields...)
    defer getLogger().With(tracefields.From(ctx)...).Info("done")
}
```

**`append_args` Semantics:**

The `append_args` field appends one or more Go expressions as additional arguments to each matched call.

- **Non-ellipsis calls** (e.g. `grpc.NewClient(addr, opt1)`): the new expressions are appended directly — `grpc.NewClient(addr, opt1, newArg)`.
- **Ellipsis calls** (e.g. `grpc.Dial(addr, opts...)`): `variadic_type` must be set. An IIFE wrapper is generated that appends the new args to the spread argument:

```go
// Before:
grpc.Dial(addr, opts...)

// After (variadic_type: "grpc.DialOption"):
grpc.Dial(addr, func(v ...grpc.DialOption) []grpc.DialOption {
    return append(append([]grpc.DialOption{}, v...), grpc.WithUnaryInterceptor(otelgrpc.UnaryClientInterceptor()))
}(opts...)...)
```

If a matched call uses `...` and `variadic_type` is not set, the call is **skipped** with a logged warning.

- **A call whose only argument returns several values** (e.g. `lib.New(defaults())` with `func defaults() (lib.Option, lib.Option)`): Go accepts such an argument only on its own, so the call is changed into a call of a function literal. The literal takes the values, calls the function with them and the new arguments, and returns its results. `variadic_type` is not needed:

```go
// Before:
lib.New(defaults())

// After:
func(otelcArg0 lib.Option, otelcArg1 lib.Option) *lib.Client {
    return lib.New(otelcArg0, otelcArg1, lib.Option("traced"))
}(defaults())
```

`defaults()` is still evaluated where it was, also in a `go` or `defer` statement. Explicit type arguments such as `lib.NewHandler[Req, Res](args())` are kept. The literal uses the parameter and result types of the called function. When the file does not import the package of one of these types, otelc adds an import with a name that starts with `otelc`. otelc needs type information about the package to find such a call. If type-checking the package fails, the arguments are appended as written, and the compiler reports the call. The build fails with an error that names the rule and the call when a type cannot be written in the file, such as an unexported type of another package, and for a `method_call` rule.

**Understanding function_call Matching:**

The `function_call` field must use the qualified format: `package/path.FunctionName`

Examples:

- `net/http.Get` matches `http.Get()` where `http` is imported from `"net/http"`
- `github.com/redis/go-redis/v9.Get` matches `redis.Get()` from that package
- `database/sql.Open` matches `sql.Open()` calls
- `slices.Sort` matches both `slices.Sort(s)` and the instantiation `slices.Sort[[]int](s)`
- `net/http.Get` also matches the unqualified call `Get()` in a file that dot-imports `net/http` (`import . "net/http"`), the same way the Go compiler resolves it

**What does NOT match:**

- An unqualified call like `Get()` without a package prefix, unless the file dot-imports the rule's package
- Calls from different packages (e.g., `other.Get()` when rule specifies `net/http.Get`)
- A call to a local declaration that shadows a dot-imported name (e.g. a parameter or local variable named `Get`)

**Understanding method_call Matching:**

`method_call` matches a call by its receiver type. Use the format `package/path.Type.Method` for a value receiver, or `package/path.*Type.Method` for a pointer receiver. As with the `recv` field on function hook rules, a rule with `*` matches only a pointer receiver, and a rule without `*` matches only a value receiver.

The `*` and the type name name the method's declared receiver, not the type of the call-site variable. Go takes the address of an addressable value automatically, so a value-typed variable still satisfies a pointer-receiver rule. For example, method `Info` has the declared receiver `*Logger`. The rule `go.uber.org/zap.*Logger.Info` matches the call `l.Info()`, even where `l` has the type `zap.Logger`, not `*zap.Logger`.

The same applies to methods promoted from an embedded type: the rule names the type that *declares* the method, not the struct the call is made on. For example, `Embedder` embeds `Logger`, and `Logger` declares `Info`; the rule `…/Logger.Info` matches `e.Info()`, and a rule for `…/Embedder.Info` does not match.

Examples:

- `go.uber.org/zap.*Logger.Info` matches `logger.Info(...)` where `logger` has a pointer-receiver `*zap.Logger`
- `database/sql.*DB.QueryContext` matches `db.QueryContext(...)` where `db` has a pointer-receiver `*sql.DB`

**What does NOT match:**

- A same-named method on a different type
- A pointer-receiver method when the rule omits `*` (or vice versa)
- A call through an interface-typed receiver (see below)

**Calls through interfaces never match:**

`method_call` matches only a call whose receiver type is concrete. When a call goes through an interface-typed variable, the type checker sees only the interface, not the concrete type that the variable holds at runtime. For this reason, a `method_call` rule never matches a call made through an interface-typed receiver, even when the concrete type would otherwise match.

For example, suppose variable `w` has the static type `io.Writer` and holds a `*bytes.Buffer`:

- The rule `io.Writer.Write` does not match the call `w.Write(p)`. A match here would match every concrete type that implements `io.Writer`, not only calls on an `io.Writer` value.
- The rule `bytes.*Buffer.Write` also does not match the call `w.Write(p)`. The type checker cannot see the concrete type behind an interface value.

To instrument a method, write the rule against the concrete type, and call that method through a variable of the concrete type, not through an interface.

**Packages that get the rule:**

A package can only hold a value of a type when it depends on the package of that type, or is that package. otelc adds a `method_call` rule only to those packages, even when the target is `"**"`. A package reaches the type through any chain of imports, for example a function of another package that returns the type, a type alias, or a struct that embeds the type.

**Examples:**

#### Example 1: Wrapping Standard Library Calls

```yaml
wrap_http_get:
  target: myapp/server
  where:
    function_call: net/http.Get
  do:
    - wrap_call:
        replace: "tracedGet({{ . }})"
```

In the `myapp/server` package, this transforms:

```go
import "net/http"

func fetchData(url string) {
    resp, err := http.Get(url)  // Original call
    // becomes:
    resp, err := tracedGet(http.Get(url))  // Wrapped call
}
```

**Note:** The `tracedGet` function must be available in the target package, either defined locally or imported.

**What gets wrapped:** Only `http.Get()` calls where `http` is imported from `"net/http"`

**What does NOT get wrapped:**

- `Get()` calls without the `http.` qualifier
- `other.Get()` calls where `other` is a different package

---

#### Example 2: Third-Party Library with Custom Alias

```yaml
wrap_redis_get:
  target: myapp/cache
  where:
    function_call: github.com/redis/go-redis/v9.Get
  do:
    - wrap_call:
        replace: "tracedRedisGet(ctx, {{ . }})"
```

In the `myapp/cache` package:

```go
import redis "github.com/redis/go-redis/v9"

func getValue(ctx context.Context, key string) {
    val, err := redis.Get(ctx, key)  // Original
    // becomes:
    val, err := tracedRedisGet(ctx, redis.Get(ctx, key))  // Wrapped
}
```

**Note:** The `tracedRedisGet` function must be available in the target package.

---

#### Example 3: Using IIFE for Complex Wrapping with Deferred Cleanup

This example demonstrates the power of the `replace` string by using an IIFE (Immediately-Invoked Function Expression) to wrap a call with complex logic:

```yaml
wrap_with_unsafe:
  target: client
  where:
    function_call: myapp/utils.Helper
  do:
    - wrap_call:
        replace: "(func() (float32, error) { r, e := {{ . }}; _ = unsafe.Sizeof(r); return r, e })()"
```

This uses an immediately-invoked function expression (IIFE) to inject logic after the call:

```go
package client

import (
    "unsafe"
    utils "myapp/utils"
)

func process() {
    result, err := utils.Helper("test", 42)
    // becomes:
    result, err := (func() (float32, error) {
        r, e := utils.Helper("test", 42)
        _ = unsafe.Sizeof(r)  // Additional logic
        return r, e
    })()
}
```

**Note:** The `unsafe` package must be imported in the target file for this replace string to work.

---

#### Example 4: Appending gRPC Interceptors (non-ellipsis)

```yaml
add_otel_grpc_interceptors:
  target: myapp
  where:
    function_call: google.golang.org/grpc.NewClient
  do:
    - wrap_call:
        append_args:
          - "grpc.WithUnaryInterceptor(otelgrpc.UnaryClientInterceptor())"
          - "grpc.WithStreamInterceptor(otelgrpc.StreamClientInterceptor())"
  imports:
    grpc: "google.golang.org/grpc"
    otelgrpc: "go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
```

This transforms `grpc.NewClient("localhost:50051")` into:

```go
grpc.NewClient("localhost:50051",
    grpc.WithUnaryInterceptor(otelgrpc.UnaryClientInterceptor()),
    grpc.WithStreamInterceptor(otelgrpc.StreamClientInterceptor()))
```

---

#### Example 5: Appending gRPC Interceptors (ellipsis call)

When the call site uses a spread (`opts...`), set `variadic_type`:

```yaml
add_otel_grpc_dial_interceptors:
  target: myapp
  where:
    function_call: google.golang.org/grpc.Dial
  do:
    - wrap_call:
        append_args:
          - "grpc.WithUnaryInterceptor(otelgrpc.UnaryClientInterceptor())"
        variadic_type: "grpc.DialOption"
  imports:
    grpc: "google.golang.org/grpc"
    otelgrpc: "go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
```

This transforms `grpc.Dial(addr, opts...)` into:

```go
grpc.Dial(addr, func(v ...grpc.DialOption) []grpc.DialOption {
    return append(append([]grpc.DialOption{}, v...), grpc.WithUnaryInterceptor(otelgrpc.UnaryClientInterceptor()))
}(opts...)...)
```

---

#### Example 6: Wrapping a Method Call by Receiver Type

```yaml
wrap_query_context:
  target: myapp
  where:
    method_call: database/sql.*DB.QueryContext
  do:
    - wrap_call:
        replace: "tracedQuery({{ . }})"
```

Gives:

```go
func fetch(db *sql.DB, ctx context.Context) {
    rows, err := db.QueryContext(ctx, "SELECT 1")
    // becomes:
    rows, err := tracedQuery(db.QueryContext(ctx, "SELECT 1"))
}
```

---

**Important Notes:**

- The `{{ . }}` placeholder in the `replace` string represents the original function or method call. Use `{{ .CallReceiver }}`, `{{ .CallArguments }}` or `{{ .CallArgument N }}` instead to build the new expression from the call's parts.
- The `replace` string must be a valid Go expression that includes `{{ . }}`, `{{ .CallReceiver }}`, `{{ .CallArguments }}` or `{{ .CallArgument N }}`. For the call of a `defer` or `go` statement, it must produce a call expression.
- The `replace` string can only reference packages and functions that are already imported or defined in the target file.
- Call rules only affect call sites in the target package, not the function or method definition itself.
- Multiple calls to the same function or method will all be wrapped independently.
- Use the qualified format `package/path.FunctionName` for functions, or `package/path.Type.Method` (`package/path.*Type.Method` for a pointer receiver) for methods.
- All packages referenced in `append_args` must be in the target module's `go.mod`.
- Ellipsis calls without `variadic_type` are skipped with a logged warning.
- A rule must set exactly one of `function_call` or `method_call`.

### 5. Directive Rule

This rule instruments functions and function literals annotated with a magic comment (a "directive") by prepending templated Go code into their bodies. The template is rendered once per annotated function, and the resulting statements are inserted at the top of the function body.

**Use Cases:**

- Automatically injecting tracing spans into functions the author has opted into with a comment.
- Adding logging or metrics boilerplate that developers annotate functions with.
- Any "opt-in" instrumentation where the annotation lives in source code rather than a rule file.

**Fields:**

**Selectors (under `where`):**

- `directive` (string, required): The directive name to match, without the leading `//`. Must not contain spaces. For example, `otelc:span` matches the comment `//otelc:span`. Note that a space after `//` (e.g., `// otelc:span`) does **not** match — the directive must immediately follow `//`. Any text after the directive name (separated by whitespace) is parsed as `key:value` arguments — see `{{.DirectiveArgs}}` / `{{.DirectiveArg key}}` below.

**Modifier (`do: - expand_directive:`):**

- `template` (string, required): Go statements to prepend to each matching function body. Rendered with Go's standard [text/template](https://pkg.go.dev/text/template) using `{{` / `}}` delimiters. Supported placeholders are the shared function template variables listed below, referenced as fields on the template's `.` (e.g. `{{.FuncName}}`). Whitespace and `-` trim markers around the placeholder are honored per normal `text/template` rules, so `{{.FuncName}}`, `{{ .FuncName }}`, and `{{- .FuncName -}}` are equivalent.

Top-level `imports` (map[string]string, optional): Additional imports needed by the injected code. Same format as [Top-level fields](#top-level-fields).

**Template Placeholders:**

| Placeholder                             | Replaced with                                                                                 |
| --------------------------------------- | --------------------------------------------------------------------------------------------- |
| `{{.FuncName}}`                         | The name of the annotated function, or "" for a function literal                              |
| `{{.FuncArgument N}}`                   | The identifier of the N-th (0-indexed) parameter, excluding the receiver                      |
| `{{.FuncReturn N}}`                     | The identifier of the N-th (0-indexed) return value                                           |
| `{{.FuncArgumentCount}}`                | The number of parameters, excluding the receiver                                              |
| `{{.FuncReturnCount}}`                  | The number of return values                                                                   |
| `{{.FuncArgumentOfType type}}`          | The first parameter (excluding the receiver) matching the given type, or ""                   |
| `{{.FuncReturnOfType type}}`            | The first return value matching the given type, or ""                                         |
| `{{.FuncArgumentThatImplements iface}}` | The first parameter (excluding the receiver) whose type is or implements the interface, or "" |
| `{{.FuncReturnThatImplements iface}}`   | The first return value whose type is or implements the interface, or ""                       |
| `{{.DirectiveArgs}}`                    | The `key:value` arguments parsed from the matched directive comment                           |
| `{{.DirectiveArg key}}`                 | The value of the named directive argument, or "" if not present                               |

Unnamed parameters and return values (e.g. `func(int, string)`) and blank (`_`) names are assigned a synthetic name the first time a template references them, so they can be read via `{{.FuncArgument N}}` / `{{.FuncReturn N}}` like any other. A `{{ ... }}` span that names one of these placeholders but is otherwise malformed (an out-of-range index) fails the build with an error.

`{{.DirectiveArgs}}` and `{{.DirectiveArg key}}` read the `key:value` arguments that followed the directive name in the matched comment (e.g. `span.name:"custom-op" tag:foo` in `//otelc:span span.name:"custom-op" tag:foo`). Arguments are whitespace-separated `key:value` pairs; a value may be a Go double-quoted string (supporting the usual Go escape sequences), but single-quoted values are rejected. A directive comment with no arguments yields an empty `{{.DirectiveArgs}}`, and `{{.DirectiveArg key}}` returns "" for any key when the argument is absent.

Because the template engine is Go's `text/template`, standard control-flow actions such as `{{if}}`/`{{else}}`/`{{end}}` and `{{range}}` are available alongside the placeholders above. Note that every `{{ ... }}` span is parsed as a template action, so incidental adjacent Go braces (e.g. a composite literal like `[]Point{{X: 1, Y: 2}}`) will fail to parse — the same limitation Datadog/orchestrion's `code.Template` has for the same reason.

**Example:**

```yaml
span_directive:
  target: main
  where:
    directive: "otelc:span"
  do:
    - expand_directive:
        template: |-
          println("span start: {{ .FuncName }}, arg0={{ .FuncArgument 0 }}")
          defer println("span end: {{ .FuncName }}")
```

Given this source file:

```go
//otelc:span
func foo(name string) {
    println("hello")
}
```

The instrumented output becomes:

```go
//otelc:span
func foo(name string) {
    println("span start: foo, arg0=name")
    defer println("span end: foo")
    println("hello")
}
```

**Example: `FuncArgumentOfType`, `FuncReturnOfType`, and `DirectiveArg`**

```yaml
span_directive:
  target: main
  where:
    directive: "otelc:span"
  do:
    - expand_directive:
        template: |-
          println("span name:", {{ printf "%q" (.DirectiveArg "span.name") }})
          println("ctx arg:", {{ .FuncArgumentOfType "context.Context" }} != nil)
          println("err ret:", {{ .FuncReturnOfType "error" }} == nil)
```

Given:

```go
//otelc:span span.name:"custom-op"
func divide(ctx context.Context, a int, b int) (int, error) {
    return a / b, nil
}
```

`{{ .DirectiveArg "span.name" }}` resolves to `custom-op`, `{{ .FuncArgumentOfType "context.Context" }}` resolves to `ctx`, and `{{ .FuncReturnOfType "error" }}` resolves to the synthesized name for the unnamed `error` result:

```go
//otelc:span span.name:"custom-op"
func divide(ctx context.Context, a int, b int) (_unnamedRetVal0 int, _unnamedRetVal1 error) {
    println("span name:", "custom-op")
    println("ctx arg:", ctx != nil)
    println("err ret:", _unnamedRetVal1 == nil)
    return a / b, nil
}
```

**Function literals:**

A directive also annotates function literals. The directive comment is placed on its own line, immediately before one of these:

| Placement                                                      | Annotated literals                       |
| -------------------------------------------------------------- | ---------------------------------------- |
| The literal itself (e.g. a call argument or a slice element)   | The literal                              |
| A `var` declaration or spec, at package level or in a function | Each literal among the values            |
| An assignment (`x := func() {...}` or `x = func() {...}`)      | Each literal on the right side           |
| A `return` statement                                           | Each literal among the results           |
| A `go`, `defer`, or expression statement                       | The called literal (`go func() {...}()`) |
| A send statement (`ch <- func() {...}`)                        | The sent literal                         |
| A key:value element (`Field: func() {...}`)                    | The value literal                        |

A call of a literal counts as that literal, so `x := func() int {...}()` annotates the literal. The arguments of a call do not: a directive before `run(func() {...})` annotates nothing, but a directive on its own line before the argument annotates it.

The template placeholders work the same way as for a declaration, with these differences:

- `{{.FuncName}}` is "" because a literal has no name. A template can test it with `{{ if .FuncName }}`, or take a name from a directive argument with `{{ .DirectiveArg "span.name" }}`.
- Unnamed parameters and results of the literal get synthetic names, so a deferred statement can read a returned `error` through `{{.FuncReturnOfType "error"}}`.

A directive applies only to the function it annotates. In an annotated function, a nested literal is instrumented only if it carries its own directive. A literal that two directives annotate (for example, the statement and the literal itself) is instrumented once, with the arguments of the first directive.

Example:

```go
func main() {
    //otelc:span span.name:"load"
    load := func(ctx context.Context) error {
        return nil
    }
    _ = load(context.Background())
}
```

With the first example rule above, the literal becomes:

```go
    //otelc:span span.name:"load"
    load := func(ctx context.Context) error {
        println("span start: , arg0=ctx")
        defer println("span end: ")
        return nil
    }

**Example: `FuncArgumentThatImplements` and `FuncReturnThatImplements`**

```yaml
span_directive:
  target: main
  where:
    directive: "otelc:span"
  do:
    - expand_directive:
        template: |-
          println("parent ctx:", {{ .FuncArgumentThatImplements "context.Context" }} != nil)
          defer func() { println("failed:", {{ .FuncReturnThatImplements "error" }} != nil) }()
```

Given:

```go
// RequestContext implements context.Context, like *gin.Context.
type RequestContext struct{ context.Context }

type QueryError struct{}

func (*QueryError) Error() string { return "query failed" }

//otelc:span
func query(c *RequestContext, q string) (int, *QueryError) {
    return 0, nil
}
```

`{{ .FuncArgumentThatImplements "context.Context" }}` resolves to `c`, and `{{ .FuncReturnThatImplements "error" }}` resolves to the synthesized name of the `*QueryError` result. `FuncArgumentOfType` and `FuncReturnOfType` would resolve to "" for both:

```go
//otelc:span
func query(c *RequestContext, q string) (_unnamedRetVal0 int, _unnamedRetVal1 *QueryError) {
    println("parent ctx:", c != nil)
    defer func() { println("failed:", _unnamedRetVal1 != nil) }()
    return 0, nil
}
```

**Important Notes:**

- The directive comment must be placed immediately before the function declaration, or before a function literal or a statement that holds one (see **Function literals** above).
- A directive comment that annotates no function (for example, before a statement without a function literal, or at the end of a line) is ignored, and the tool logs a warning with its position.
- The `//` must not be followed by a space (i.e., `//otelc:span`, not `// otelc:span`).
- The `directive` field must not include the leading `//`.
- Functions without the directive comment are not affected.
- Multiple functions in the same file can carry the directive; each gets the template applied independently with its own placeholder values.
- `FuncArgumentOfType` and `FuncReturnOfType` match on syntactic type name only (e.g. `context.Context`, `*http.Request`, `error`); they do not perform interface-satisfaction checks, so a custom type that merely implements `context.Context` is not matched. Use `FuncArgumentThatImplements` and `FuncReturnThatImplements` for that; see [Matching by interface](#matching-by-interface).

### 6. File Addition Rule

This rule adds a new Go source file to the target package.

**Use Cases:**

- Adding new helper functions required by other hooks.
- Introducing new functionalities or APIs to an existing package.

**Selectors:** none. File rules apply to the target package as a whole and have no point selector.
`where.file` predicates are checked against the package as a whole: `has_func: X` holds if any
file declares `X`, `not` negates that, and the branches of `all-of` can be satisfied by different
files. Units the toolchain generates, such as the test main, have no source files, so `is_test`
still applies there but no file-content predicate matches.

A rule targeting `main` also applies to the `main` package that `go test` generates, so the added file — including any `func init()` in it — is compiled into test binaries built by `otelc go test` as well as into the application binary.

**Modifier (`do: - add_file:`):**

- `file` (string, required): The name of the new file to be added (e.g., `newfile.go`). It must be a relative path inside the directory of the package given by `path`. Absolute paths, `..` segments, and symlinks that are absolute or point outside that directory are rejected.
- `path` (string, required): The import path of the package where the content of the new file is located. The instrumentation tool will find the file within this package.

  The package referenced by `path` must be importable by `go/packages`. If the implementation files are marked with `//go:build ignore` (for example because they rely on otelc compile-time transformations), include a small buildable stub file so the package remains importable during rule resolution. To ensure `go mod vendor` also copies `//go:build ignore` files into `vendor/`, reference them with `//go:embed <file>` inside a `//go:build tools` file (so `go mod vendor` retains them without embedding their bytes in normal builds).

  The package must also be available in the user's module at build time. When using
  `otel.instrumentation.go` (whether written manually or generated automatically), the imported
  module is added to the build graph automatically. When supplying rules via `--rules` or the
  `OTELC_RULES` environment variable, the package must already be listed in the user's `go.mod`.

- `links` (optional list of package import paths) specifies which packages to import for
  initialization. If omitted, otelc imports the package named by `path`. Use `links: []`
  to disable this implicit import. The added file keeps its own imports.
  During package tests, otelc imports a link target that depends on the package under
  test through an external test package to avoid a cycle.

**Example:**

```yaml
add_new_file:
  target: main
  do:
    - add_file:
        file: "new_helpers.go"
        path: "github.com/my-org/my-repo/instrumentation/helpers"
        links: [github.com/my-org/my-repo/instrumentation/hooks]
```

This rule would take the file `new_helpers.go` from the `github.com/my-org/my-repo/instrumentation/helpers` package and add it to the `main` package during compilation.

**Import Handling:**

File rules typically don't need the `imports` field because the added file already contains its own import declarations. However, you can use the top-level `imports:` to add additional imports to the file being added:

```yaml
add_file_with_extra_imports:
  target: main
  do:
    - add_file:
        file: "helpers.go"
        path: "github.com/my-org/my-repo/instrumentation/helpers"
  imports:
    log: "log" # Add extra import to the copied file
```

### 7. Named Declaration Rule

This rule targets a named package-level symbol (variable, constant, function, or type) and replaces or wraps its initializer. It is the primary mechanism for overriding or decorating default values in third-party packages without modifying their source — for example, replacing a default HTTP transport with an instrumented one, or wrapping an existing transport to inject OTel tracing.

**Use Cases:**

- Replacing a package-level `var` with an instrumented implementation (e.g., `http.DefaultTransport`).
- Wrapping an existing package-level `var` initializer with an OTel instrumentation layer.
- Toggling a package-level flag or sentinel value for observability purposes.
- Substituting a registered implementation at compile time.

**Selectors (under `where`):**

- `kind` (string, optional): Constrains the kind of symbol to match. Valid values: `var`, `const`, or omitted/empty to match any kind. (`func` and `type` are recognized but not currently supported — no action can be applied to them.)
- `identifier` (string, required): The name of the top-level symbol to match.

**Modifier (`do: - assign_value:`):**

- `replace` (string, optional): A Go expression to assign as the new value of the matched `var` or `const`. Mutually exclusive with `wrap`. Not valid when `kind` is `func` or `type`.
- `wrap` (string, optional): A Go expression template that wraps the existing initializer of the matched `var` or `const`. `{{ . }}` is substituted with the original expression. Mutually exclusive with `replace`. Not valid when `kind` is `func` or `type`.

Top-level `imports` (map[string]string, optional): Additional imports needed by the injected expression. Same format as [Top-level fields](#top-level-fields).

> **Note:** Exactly one of `replace` or `wrap` must be set.

**Example (replace):**

```yaml
assign_default_transport:
  target: net/http
  where:
    kind: var
    identifier: DefaultTransport
  do:
    - assign_value:
        replace: |
          &http.Transport{
            MaxIdleConns:    100,
            MaxConnsPerHost: 100,
          }
  imports:
    http: "net/http"
```

This rule replaces `http.DefaultTransport` in the `net/http` package with a custom `*http.Transport` at compile time, enabling all outbound HTTP calls to use the configured transport — a common pattern for injecting tracing or connection-pool tuning without modifying the standard library source.

**Example (wrap):**

```yaml
wrap_default_transport:
  target: net/http
  where:
    kind: var
    identifier: DefaultTransport
  do:
    - assign_value:
        wrap: "otelhttp.NewTransport({{ . }})"
  imports:
    otelhttp: "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
```

This rule wraps the existing `http.DefaultTransport` value with `otelhttp.NewTransport`, injecting OTel tracing into all outbound HTTP calls without replacing the transport configuration.

**Notes:**

- `replace` must be a valid Go expression (not a statement).
- `wrap` must contain `{{ . }}` as a placeholder for the original expression. The template must produce exactly one expression.
- `wrap` returns an error at instrumentation time if the matched declaration has no initializer (e.g., `var X T` without `= ...`).
- If `replace` targets one name in a multi-name declaration (e.g., `var a, b = ...`), only that name's initializer is replaced; sibling names are left untouched. If the declaration's names and initializers don't correspond one-to-one (e.g., a tuple-valued `var a, b = f()`), the rule reports an error instead of guessing.
- If `wrap` targets one name in a multi-name declaration, only that name's initializer is wrapped; sibling names are left untouched. The same one-to-one requirement applies as for `replace`.
- Omitting `kind` matches the first symbol with the given name regardless of kind.

### 8. Composite Literal Rule

This rule sets fields on composite (struct) literals of a given type, or wraps the whole literal, wherever those literals are written in the target package. It reaches values that are constructed inline, which the Function Hook Rule and Call Wrapping Rule cannot see because there is no function to hook.

**Use Cases:**

- Configuring a third-party type that has no constructor, so every consumer writes the literal by hand.
- Marking the values one package creates, so instrumentation elsewhere can tell them apart from values created by application code.

**Selectors (under `where`):**

- `struct_literal` (string, required): The qualified type name in the form `package/path.TypeName`.

To apply the same field settings or wrapper to several struct types with one rule, list them as `struct_literal` alternatives under [`where.one-of`](#whereone-of).

**Modifier (`do: - set_fields:`):**

- `field` (list of objects, required): The fields to set on each matched literal. Each object contains:
  - `name` (string, required): The field name. It must be a Go identifier other than `_`.
  - `value` (string, optional): A Go expression assigned to the field. When `wrap` is also set, it applies only to literals that omit the field.
  - `wrap` (string, optional): A Go expression template applied to the value the literal already assigns to this field. `{{ . }}` is substituted with that expression.

At least one of `value` or `wrap` must be set. They describe different situations, so both may be set on one entry. This differs from `assign_value`, where `replace` and `wrap` are mutually exclusive: a declaration either has an initializer or does not, whereas whether a field is present varies from one literal to the next.

| Keys    | Field present | Field absent            |
| ------- | ------------- | ----------------------- |
| `value` | overridden    | set                     |
| `wrap`  | wrapped       | skipped, with a warning |
| both    | wrapped       | set                     |

Top-level `imports` (map[string]string, optional): Additional imports needed by the injected values. Same format as [Top-level fields](#top-level-fields).

**Example:**

```yaml
mark_internal_transports:
  target: example.com/tracer
  where:
    struct_literal: net/http.Transport
  do:
    - set_fields:
        field:
          - name: Internal
            value: "true"
```

```go
&http.Transport{MaxIdleConns: 100}
// → &http.Transport{Internal: true, MaxIdleConns: 100}
```

The `Internal` field itself comes from a separate [Struct Field Injection Rule](#2-struct-field-injection-rule) against `net/http`; this rule only sets values.

**Example with `wrap`:**

`value` can only assign an expression the rule spells out in full. Use `wrap` when the replacement has to build on whatever the literal already assigns, which is often a value computed at the construction site and therefore impossible to name in a rule:

```yaml
instrument_clients:
  target: example.com/app
  where:
    struct_literal: net/http.Client
  do:
    - set_fields:
        field:
          - name: Transport
            wrap: "otelhttp.NewTransport({{ . }})"
            value: "otelhttp.NewTransport(http.DefaultTransport)"
  imports:
    http: "net/http"
    otelhttp: "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
```

```go
// a client that sets its own transport has it wrapped
&http.Client{Transport: myTransport}
// → &http.Client{Transport: otelhttp.NewTransport(myTransport)}

// one that does not gets value instead. An absent Transport means
// http.DefaultTransport, so naming it explicitly instruments the client
// rather than wrapping a nil.
&http.Client{}
// → &http.Client{Transport: otelhttp.NewTransport(http.DefaultTransport)}
```

**Modifier (`do: - wrap_literal:`):**

`set_fields` changes one field at a time, so it cannot pass several fields of the same literal to one function. `wrap_literal` wraps the literal as a whole, so the wrapping function receives every field.

- `pointer` (string, optional): A Go expression template applied to `&T{...}`. `{{ . }}` is substituted with the whole `&T{...}` expression.
- `value` (string, optional): A Go expression template applied to `T{...}`. `{{ . }}` is substituted with the `T{...}` expression.

At least one of `pointer` or `value` must be set, and each must contain `{{ . }}`. `&T{...}` and `T{...}` have different types, so each form has its own template. A form without a template is left alone.

**Example with `wrap_literal`:**

```yaml
observe_cluster:
  target:
    - "**"
    - not: github.com/gocql/gocql/**
  where:
    struct_literal: github.com/gocql/gocql.ClusterConfig
  do:
    - wrap_literal:
        pointer: "gocqltrace.Observe({{ . }})"
        value: "*gocqltrace.Observe(&{{ . }})"
  imports:
    gocqltrace: example.com/gocqltrace
```

```go
&gocql.ClusterConfig{Hosts: []string{"10.0.0.1"}, Keyspace: "app"}
// → gocqltrace.Observe(&gocql.ClusterConfig{Hosts: []string{"10.0.0.1"}, Keyspace: "app"})

gocql.ClusterConfig{Hosts: hosts}
// → *gocqltrace.Observe(&gocql.ClusterConfig{Hosts: hosts})
```

The rewritten package imports `gocqltrace`, so `gocqltrace`'s `init` runs before any literal in that package is built, including one in a package-level variable.

`set_fields` and `wrap_literal` can appear in the same rule. They run in `do` order, so with `set_fields` first, the wrapped literal already has its fields set.

**Matching:**

`struct_literal` uses the same qualified form as `function_call`. It matches both the `T{...}` and `&T{...}` spellings, which share one composite-literal node, matches a generic type with explicit type arguments (`T[int]{...}`), and resolves the package qualifier through the file's imports, so an aliased import (`import nethttp "net/http"`) matches on the import path rather than the alias.

**Notes:**

- Not matched: unqualified literals of a type declared in the target package itself (`Transport{...}`), literals with an elided type such as elements of a slice literal (`[]http.Transport{{...}}`), and chained qualifiers (`outer.http.Transport{...}`).
- A field already present is modified in place, keeping its position. A field not present is prepended. Every other element is left alone.
- Go rejects a literal that mixes keyed and positional elements, so a positional literal (`image.Point{1, 2}`) cannot take these fields. Such literals are skipped with a warning rather than producing code that does not compile.
- `value` must be a valid Go expression and `wrap` must produce one. Neither is type-checked against the field at rule-definition time, so a mismatch surfaces as a compile error in the instrumented build.
- `wrap` must contain `{{ . }}`; a template without it is rejected at load time.
- `set_fields` sets named fields, so it cannot restructure a literal: no reordering or removing elements, and one field's expression cannot read another's. Use `wrap_literal` when the instrumentation needs several fields of the literal.
- `wrap_literal` treats `&T{...}` and `&(T{...})` as the pointer form, and every other `T{...}` as the value form. It wraps positional literals too, since it adds no elements. Nested literals of the type are wrapped innermost first.
- The `pointer` and `value` templates are not type-checked at load time. A template whose result has the wrong type surfaces as a compile error in the instrumented build.
- Setting the same field twice in one rule is rejected at load time.

### 9. Expose Variables Rule

This rule generates unexported `//go:linkname` getter functions in the target package so hook packages and `add_file` bridges can read unexported package-level variables without exporting them in the package API. The returned `*T` points at the variable itself, so a hook can also write through it.

**Use Cases:**

- Reading package-level defaults or state (such as `defaultClient`) from an instrumentation hook.
- Acquiring a package-level synchronization primitive (such as `sync.Mutex`) before reading shared package state.

**Selectors (under `where`):**

- `expose_vars` does not accept point selectors (`func`, `struct`, `identifier`, etc.) or `required` (setup already fails when a listed variable name is missing).
- `where.file` predicates (such as `is_test` or `has_package`) are supported and evaluated across the target package, matching `add_file`.
- Under `go test`, `target: main` does not match the test copy of a main package.

**Modifier (`do: - expose_vars:`):**

- `names` (list of strings, required): Non-empty list of package-level variable names in the target package. Each name must be a valid non-blank Go identifier with no duplicates in the list.

For each listed variable `v` of type `T`, otelc emits a generated file (`otelc.vars.go`) into the target package with an unexported getter marked with a one-argument `//go:linkname` push directive:

```go
//go:linkname otelcVar_<Name>
func otelcVar_<Name>() *<T> { return &<Name> }
```

Returning `*T` avoids copying non-copyable types such as `sync.Mutex`, `sync.Once`, or `atomic.Int64`, works for variables with inferred types (`var defaultClient = &Client{}`), and reflects later reassignments to the variable.

**Example:**

```yaml
version: "v1.2.0"

expose_client_vars:
  target: example.com/lib
  do:
    - expose_vars:
        names:
          - defaultClient
          - mu
```

A hook package declares bodyless pull stubs targeting `<symbol-prefix>.otelcVar_<Name>` (using `util.LinknameSymbolPrefix` escaping for dotted path segments, the same convention as [Field accessors for hooks](#field-accessors-for-hooks)):

```go
package hooks

import (
	"sync"
	_ "unsafe" // for go:linkname

	"example.com/lib"
)

//go:linkname getDefaultClient example.com/lib.otelcVar_defaultClient
func getDefaultClient() **lib.Client

//go:linkname getMu example.com/lib.otelcVar_mu
func getMu() *sync.Mutex
```

**Setup Validation:**

During setup, otelc type-checks the target package, plus the hook packages and bridges that reference `otelcVar_`, and fails the build before compilation when:

- A listed name does not exist or is a `const`, `func`, or `type` instead of a package-level `var`.
- The variable's type cannot be named outside the target package (for example, an unexported named type, a type from `package main`, an inaccessible `internal` or `vendor` package, or an anonymous struct/interface with unexported fields or methods).
- The generated getter `otelcVar_<Name>` collides with an existing declaration in the target package.
- A hook package or `add_file` bridge declares a bodyless `//go:linkname` targeting `otelcVar_<Name>` with a mismatched signature or with `//go:noescape`. Setup checks only packages that a rule names directly, not packages that hooks import.

If at least one `expose_vars` rule is active and a hook package declares a bodyless `//go:linkname` targeting an `otelcVar_<Name>` symbol that no active rule exposes, setup logs a warning instead of failing so multi-version hook packages can keep dead-code stubs for other library versions.
