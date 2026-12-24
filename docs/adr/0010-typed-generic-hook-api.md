# 10. Typed Generic Hook API

Date: 2026-12-24

## Status

Proposed

## Context

The hook context carries per-call state, replaces arguments and results, skips the target
call, and provides indexed access to values and target metadata. This contract comes from
LoongSuite's `api.CallContext`. Earlier hook API discussions call it `inst.HookContext`.
In this checkout, the interface is `hook.HookContext` in `pkg/hook/context.go`. This ADR
uses `HookContext` for that existing contract, not for a new type.

[Issue #1513](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/issues/1513)
discusses reducing hook overhead. PR [#2070](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/2070)
(Design D3) landed typed value fields on the generated `HookContextImpl` for non-generic
targets, removing the `[]interface{}` slices and the escapes caused by storing parameter
and result addresses. Across the `test/bench/hookcontext` suite added in
[#2069](https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/2069),
D3 reduced geomean allocations by 63.7% (from up to 7 allocs/op down to 1 alloc/op on
context-using shapes, while unused-context shapes stay at 0 allocs/op).

D3 leaves a one-context-allocation floor on the interface-dispatched path. `SetData(any)`
still erases the type of per-call state. Indexed methods such as `GetParam` and
`SetReturnVal` still cross an `any` boundary and can require boxing. Removing that last
allocation and restoring compile-time type checking requires an opt-in hook API that does
not cross the `HookContext` interface.

### Evidence from LoongSuite

A source and rule-configuration audit of
[`alibaba/loongsuite-go-agent` at `9576e38`](https://github.com/alibaba/loongsuite-go-agent/tree/9576e38)
covered all **77 rule directories**. Of these, **53 production integrations** contain
conventional entry or exit hook declarations. The source has 308 such declarations,
including tests: 175 entry hooks and 133 exit hooks. The configuration has **259
function-target rules**: 162 paired, 69 entry-only, and 28 exit-only. A rule row and a hook
declaration are different units because several rules can use the same declaration.

The following is the exact method-call census. It counts syntactic invocations under
`pkg/rules/**`, excludes comments, and includes tests. The directory count is the first
component below `pkg/rules`, not a production-only denominator.

| `CallContext` method | Call sites | Distinct rule directories |
| --- | ---: | ---: |
| `SetData` | 134 | 40 |
| `GetData` | 193 | 39 |
| `SetKeyData` | 35 | 4 |
| `GetKeyData` | 35 | 4 |
| `HasKeyData` | 0 | 0 |
| `SetSkipCall` | 4 | 2 |
| `IsSkipCall` | 1 | 1 |
| `GetParam` | 10 | 4 |
| `SetParam` | 148 | 39 |
| `GetParamCount` | 0 | 0 |
| `GetReturnVal` | 2 | 1 |
| `SetReturnVal` | 37 | 12 |
| `GetReturnValCount` | 0 | 0 |
| `GetFuncName` | 0 | 0 |
| `GetPackageName` | 0 | 0 |

`SetParam` occurs in **38/53 production integrations (71.7%)**, with 129 production
calls and 19 test calls. Most writes replace a context, an option slice, or a whole
argument with a wrapper. A read-only `Before(params...)` API therefore covers only
**15/53 (28.3%)** without additional argument-write support. Result replacement has
19 production calls. Keyed state has 35 writes and 35 reads across four directories.
The only production skip-call use skips a void setter.

Writable typed parameter slots (`*P`), typed state and results, opaque generic types
(`[T any]`), and variadic slices (`[]T`) make **53/53 (100%)** of these production hook
directories structurally expressible. This is an audit-based coverage estimate, not a
completed migration or a performance measurement. It assumes that keyed values can become
fields of one state type. It does not prove cross-hook state sharing or generic code
generation. No declared generic target hook was found in the audited rules. LoongSuite's
generator supports generic trampolines but deliberately rejects generic parameter and
result setters.

No audited hook calls `GetFuncName`, `GetPackageName`, `GetParamCount`,
`GetReturnValCount`, or `HasKeyData`. The two shared hook pairs, in Fiber v3 and Neo4j,
have compatible signatures once the receiver can be opaque. They do not dispatch on
runtime target metadata. This supports a typed path for these integrations, but does not
justify removing the dynamic API for other rule authors.

## Decision

Propose an opt-in, context-free typed/generic function API alongside `HookContext`.
Keep the existing rule YAML unchanged. This ADR proposes the contract and prototype
checks. It does not approve removal of the existing API or claim a zero-allocation result.

### Signature contract

In the shapes below, `P0` through `PLast` are target parameter types, including a method's
receiver as the first slot. `R0` through `RLast` are result types. The ellipses in these
shapes mean an ordered list of slots, not Go variadic syntax.

```text
Before-only:    func Before(p0 P0, ..., pLast PLast)
Before + skip:  func Before(p0 P0, ..., pLast PLast) (skip bool)
After-only:     func After(r0 R0, ..., rLast RLast)
Paired:         func Before(p0 P0, ..., pLast PLast) (state State)
                func After(state State, r0 R0, ..., rLast RLast)
Paired + skip:  func Before(p0 P0, ..., pLast PLast) (state State, skip bool)
                func After(state State, r0 R0, ..., rLast RLast)
```

Each `P` or `R` slot independently permits its value type or a pointer to its slot:

- `P` reads the argument value. `*P` permits replacement of the argument before the body.
- `R` reads the result value. `*R` permits replacement of the result before return.
- For a target argument of type `*Request`, read access is `*Request` and slot write access
  is `**Request`. Value access does not make a pointed-to object or slice immutable.
- Hooks spell every slot, including unused slots as `_`. After receives results, not
  parameters. A paired hook retains any needed parameters in `State`.
- A target `...T` parameter is one slice slot. `[]T` reads that slice. `*[]T` permits
  replacing its length, capacity, or backing array. The target body still sees normal
  variadic semantics.

`State` is a hook-defined concrete type, passed by value from Before to After. It can
contain pointers or interface fields when the instrumentation needs them. It does not
implicitly become `any`. The named results `state` and `skip` distinguish a boolean state
from a skip decision. A Before-only hook has no unused state result. An After-only hook
has no synthetic state input. These naming and full-arity rules are proposed syntax for
maintainer review, not existing parser behavior.

A generic hook can avoid naming a target-private type, or preserve a target type parameter:

```go
func Before[T any](value *T, options *[]T) (state int) {
    *options = append(*options, *value)
    return len(*options)
}

func After[T any](state int, result *T) {
    _ = state
    var zero T
    *result = zero
}
```

For a target `func work(value hidden, options ...hidden) hidden`, generated code in the
target package calls `Before[hidden](&value, &options)` and `After[hidden](state, &result)`.
For a target `func work[T any](value T, options ...T) T`, it calls `Before[T]` and `After[T]`.
The hook cannot inspect fields of `T` under an `any` constraint. It can preserve, pass,
zero, or replace values without converting them to `any`.

The generator must make the generic hook implementation available for instantiation in
the target package. A linkname declaration alone cannot supply a generic function body.
The prototype must validate copying the generic hook and its required declarations into
the target package through the existing rule-source pipeline. It must preserve lexical
bindings, avoid identifier conflicts, and respect the import constraints in
[ADR 0009](0009-make-rule-added-imports-visible-to-the-go-command.md). If this cannot work
without new rule configuration, the generic part of this proposal needs another decision.

### Detection and compatibility

`otelc` reads the hook declaration's AST using the existing Before/After rule references.
It first recognizes a legacy context parameter by its resolved type identity, not by the
local import alias. That hook follows the existing generation path without new restrictions.
Otherwise, the declaration is a typed candidate. The generator matches parameter and result
slots to the target, detects value versus pointer access, reads the named `state` and
`skip` results, and checks the paired state types. Type resolution must confirm AST matches,
including aliases and generic constraints. Syntax inspection alone is not type checking.

There are **zero new YAML fields**. Existing hook declarations and rules keep their meaning.
A malformed typed declaration produces a build error that names the hook, target, slot,
and expected type. It must not silently select the legacy path. A pair uses one API style.
Dynamic multi-arity wildcard hooks keep `HookContext`. Typed wildcard hooks are possible
only when every matched target satisfies the same slot contract, including generic matches.
This is a backwards-compatible addition, not a forced migration.

### Generated calls, skip, and panic behavior

The following examples show the proposed generated control flow. `Before` and `After`
stand for statically resolved hook functions. The examples use `println` for the diagnostic
so the panic boundary is explicit. Production generation keeps the existing hook diagnostic
and stack-reporting policy.

For a Before-only hook `func Before(value *int)`, the generated trampoline is concrete:

```go
func otelBefore(value *int) {
    defer func() {
        if p := recover(); p != nil {
            println("Before hook panicked")
        }
    }()
    Before(value)
}

func target(value int) int {
    otelBefore(&value)
    return value + 1
}
```

For an After-only hook `func After(result *int)`, the target uses a named result:

```go
func otelAfter(result *int) {
    defer func() {
        if p := recover(); p != nil {
            println("After hook panicked")
        }
    }()
    After(result)
}

func target(value int) (result int) {
    defer func() { otelAfter(&result) }()
    return value + 1
}
```

For paired hooks, the concrete state and skip decision replace the context object.
Assume `type State struct{ Original int }`,
`func Before(value *int) (state State, skip bool)`, and
`func After(state State, result *int)`:

```go
func otelBefore(value *int) (state State, skip bool) {
    defer func() {
        if p := recover(); p != nil {
            println("Before hook panicked")
        }
    }()
    state, skip = Before(value)
    return
}

func otelAfter(state State, result *int) {
    defer func() {
        if p := recover(); p != nil {
            println("After hook panicked")
        }
    }()
    After(state, result)
}

func target(value int) (result int) {
    state, skip := otelBefore(&value)
    defer func() { otelAfter(state, &result) }()
    if skip {
        return
    }
    return value + 1
}
```

`skip == true` skips only the original body. Result slots start at zero, and After still
runs and can supply replacement results through `*R`. A Before-only skip leaves zero
results. Before does not receive result slots. This preserves one result-write phase.

A Before panic leaves the wrapper's returned state and skip decision at their zero values,
because the assignment does not finish. The target still runs and its paired After receives
zero state. Writes already made through parameter pointers remain visible. An After panic
does not escape into the application, but result writes made before that panic remain.
These are not transactional hooks. State types must permit a safe zero-state After call.

After also runs while the target unwinds from a panic. The target's panic continues outward:
the generated deferred closure does not call `recover`. Recovery occurs only inside the
wrapper around the hook, so it cannot recover the target's panic. After sees the result
slots as they stand during unwinding and cannot turn that panic into a successful return.
An After hook's own `recover()` must not acquire access to the target panic. Regression tests
must check this boundary, existing target defers, and named-result changes during unwinding.

The outer defer is a closure so it takes result values or addresses at exit rather than
capturing read-only results too early. It lives in the target frame, not in a heap-allocated
context. Go can open-code a fixed defer and keep its captured state on the stack. Neither
open-coded defers nor stack allocation are API guarantees. The prototype must check compiler
output for targets where defer count, control flow, or inlining changes that decision.

### Why concrete slots, not an interface type parameter

A direct call with concrete `*P`, `*R`, and value `State` gives escape analysis a callee body
or concrete escape summary. Taking a parameter's address does not itself require a heap
allocation when the callee does not retain it. Eliminating the context also eliminates its
unconditional `SetData(any)` handoff. Interface-typed target parameters remain interface
values because they are part of the target signature, not because the hook API requires it.

`func Before[C inst.HookContext](ctx C)` changes the spelling, not the relevant boundary.
Go's GCShape implementation can share a generic body and pass a dictionary for operations
on `C`. Calling constraint methods through that dictionary still defeats the desired concrete
escape-analysis path and can make `ctx` escape. A generic constraint is not a promise of
full specialization. The same caution applies to operations in `[T any]` hooks: this proposal
does not assume that every generic call inlines or avoids dictionaries.

Before stabilization, compare the legacy baseline, D3, concrete typed hooks, and generic
typed hooks with `-gcflags=-m` and repeated `benchstat` runs. Record Go versions and build
flags. Inspect generated hook call sites for indirect calls and heap moves. Do not infer
zero allocation from source syntax, a single timing run, or an empty non-generic hook alone.

### Visual

```mermaid
flowchart LR
    Rule[Existing Before and After rule references] --> AST[Resolve hook AST and target types]
    AST --> Legacy[HookContext parameter: existing trampoline]
    AST --> Typed[Typed slots: concrete generated calls]
    Typed --> Entry[Before: P or pointer to P]
    Entry --> State[Value State and optional skip]
    State --> Exit[Deferred After: R or pointer to R]
```

## Alternatives Considered

| Alternative | Benefit | Limitation |
| --- | --- | --- |
| Status quo: `HookContext` plus D3 typed fields | Keeps dynamic arity and all existing hooks. Removes slice storage and pointer-retention overhead. | Retains the interface-dispatched context and `any` state/accessor boundary. |
| Generic struct `*inst.HookContext[D]` | A concrete pointer can expose typed state without interface method dispatch. | Generic state alone does not type heterogeneous argument/result slots. It still needs generated fields or another slot contract, and its pointer can still escape. |
| Generic over the interface: `func Before[C inst.HookContext](ctx C)` | Keeps the familiar method contract with a generic parameter. | GCShape dictionary dispatch does not establish concrete escape behavior. Accessors and state still use `any`. |
| Context-free typed/generic functions, recommended | Makes slot writes and state types explicit. Removes the mandatory context object for compatible hooks. | Requires signature validation and a working generic instantiation path. Does not replace heterogeneous dynamic hooks. |

The `inst` spelling in the alternatives describes the API sketches, not a package added by
this ADR. No alternative has an unconditional zero-allocation guarantee.

## Consequences

### Phased delivery

Deliver this proposal in two phases so concrete hooks do not wait on generic source-copy
instantiation:

1. **Phase 1 — Concrete typed hooks:** Support concrete `Before`/`After` functions with
   typed value and `*P`/`*R` slots, full target arity (with `_` placeholders), named
   `(state State, skip bool)` returns, and concrete generated trampolines. This delivers
   zero-context-allocation hooks for all targets whose parameter and result types are
   exported and importable by the hook package.
2. **Phase 2 — Generic `[T any]` hooks:** Add generic hook instantiation in the target
   package (covering unexported target types and generic target functions/methods), gated
   behind a prototype verifying source copying, lexical scoping, and
   [ADR 0009](0009-make-rule-added-imports-visible-to-the-go-command.md) import rules.

### Benefits and migration

Hook authors can replace `SetParam`, `SetReturnVal`, and `SetData` with named typed slots
and a concrete state value. Compile-time type checks replace runtime index and assertion
errors for this path. Existing `HookContext` hooks remain supported with no deprecation
schedule. Start with a Before-only hook, an After-only hook, and a simple paired hook.
Migrate integrations only after behavioral and allocation comparisons pass. Keep dynamic
multi-arity rules on the legacy path.

### Risks and open questions

1. **Escapes remain possible.** A hook that saves `*P` or `*R` in a global, starts a goroutine
   with it, or retains pointers in `State` can move target locals to the heap. Document slot
   pointers as call-scoped. What diagnostics should report retention without promising a
   compiler-independent no-escape contract?
2. **Writable slot syntax (`*P` vs `hook.Slot[T]`).** This ADR recommends `*P` (so
   replacing a `*http.Request` parameter uses `**http.Request`) because it requires zero
   new public types, zero extra imports, and direct Go escape analysis without a generic
   wrapper struct. An alternative is a public `hook.Slot[T]` wrapper with `.Get()` /
   `.Set()`, which avoids `**Request` and removes generic `T` vs `*T` disambiguation at
   the cost of a new public type and GCShape/inlining checks. Maintainer feedback on this
   trade-off is explicitly invited on this draft.
3. **State ownership is explicit.** A single hook pair can replace `SetKeyData`/`GetKeyData`
   with a struct. Helpers can accept that struct or its fields. Independent hooks sharing
   keyed data cannot migrate by assumption. Should they remain legacy hooks, or should a
   later proposal define typed composition? This ADR adds no implicit shared map.
4. **Generic availability is a prototype gate.** How does source copying preserve private
   helper references and types without new YAML, imports, or unsupported generic linknames?
   Does it work for unexported receivers and generic receiver methods as well as functions?
5. **Lifecycle compatibility needs proof.** Confirm hook ordering when typed and legacy
   rules instrument one target. Test zero state after Before panic, skip results, and target
   panic propagation against the current behavior. Any intended difference needs a separate
   maintainer decision before migration.

### Prototype acceptance criteria

All checks below run locally before a stabilization proposal. They are required evidence,
not results established by this documentation change.

| Input or fixture | Expected result | Check and location |
| --- | --- | --- |
| Empty Before-only, After-only, and paired hooks with zero, three, and six parameters | Zero hook-overhead allocations per call for the typed path. Results match plain targets. | Extend `test/bench/hookcontext`, run instrumented binaries with allocation reporting, compare plain, legacy, D3, and typed builds with repeated `benchstat` samples. |
| Concrete and generic slot calls with non-retaining hooks | No hook-induced heap moves of parameter/result slots or state. Fixed defers stay stack-based on supported toolchains. | Rebuild with `-a -gcflags=-m`, and with `-m=2` where needed. Inspect escape and defer diagnostics plus assembly in the same benchmark fixture. |
| Generic function and generic receiver method with mutable arguments/results | Before replacements reach the body. After replacements reach the caller without generic setter panics. | Add instrumented integration tests under `tool/internal/instrument` and a generic benchmark case. |
| Target-private receiver, argument, and result types | Generic hook bodies instantiate in the target package with no `any` boxing bridge or new YAML fields. | Add compile-and-run fixtures under `tool/internal/instrument/testdata`, including private helper dependencies. |
| Variadic slice replacement, skips with multiple results, Before/After panic, and target panic | Correct slice writeback, zero or After-supplied skip results, hook panic isolation, and unchanged target panic propagation. | Add generated-code golden tests and runtime assertions under `tool/internal/instrument`. |
| Existing rules plus mixed legacy/typed rules and invalid typed signatures | Legacy results and ordering remain unchanged. Invalid typed signatures fail with a precise diagnostic. | Run existing unit/integration tests plus new signature fixtures, then `make all`. |

Publish the compiler diagnostics and benchmark samples with the prototype. A measured
regression, an unresolved generic instantiation path, or an incompatible panic boundary
blocks stabilization. The 53/53 audit estimate is a reason to test this design, not a
substitute for those checks.
