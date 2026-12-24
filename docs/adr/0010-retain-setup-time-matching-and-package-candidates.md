# ADR-0010: Retain Setup-Time Matching and Introduce Package-Level Candidate Metadata

- **Status:** Proposed
- **Date:** 2026-12-24
- **Related:** #552, #1086, PR #2021, PR #1719, #1857, #1930, #1931, #1934, ADR-0009

## 1. Context

Issue #552 proposes moving file-level AST matching from `setup` into `toolexec`, allowing matching to use the exact source files passed to the compiler.

The original motivation includes avoiding unnecessary file-level matching, improving cache behavior, and using compiler-authoritative file inputs.

Since #552 was opened, several architectural improvements have changed the trade-offs:

- **#1857:** Introduced the shared Go `GOCACHE`.
- **#1930:** Decoupled tool identity from target-specific `matched.json` contents through `rules_digest`.
- **#1931:** Introduced fast pre-filtering to reduce unnecessary AST parsing during setup.
- **#1934:** Introduced compileindex sharding.
- **ADR-0009:** Proposes an overlay-based approach for making rule-added imports visible to the Go command.

Separately, PR #2021 introduces package-level candidate metadata in `matched.json`, preserving the distinction between rules that pass target/version filtering and rules that are actually applied to source files.

This ADR evaluates two independent questions:

1. Should file-level matching move from setup to `toolexec`?
2. Should `matched.json` expose package-level candidate metadata independently of that migration?

The decisions should not be coupled. Deferring the complete #552 migration does not eliminate the value of improving the existing `matched.json` schema.

## 2. Current Architecture and Responsibility Boundaries

### Setup

Setup currently owns:

- Build package and dependency discovery.
- Rule loading and target/version filtering.
- File-level AST matching.
- Candidate and applied-rule collection.
- Hook path resolution.
- Injected dependency matching.
- Import-cycle checking and linkname validation.
- `rules_digest` computation.
- `otelc.runtime.go` generation.
- `matched.json` and compileindex artifact generation.

### Toolexec

Toolexec currently owns:

- Compiler and linker interception.
- Tool identity verification through `-V=full`.
- Compile rule-set loading.
- Package/file rule-set matching.
- Instrumentation application.

This separation allows setup to establish the build-wide instrumentation requirements before Go plans compilation, while toolexec applies instrumentation during compiler execution.

## 3. Evaluation of the Full #552 Migration

### 3.1 Cache behavior

#1857 introduced shared `GOCACHE`, and #1930 decoupled tool identity from target-specific matching artifacts.

A warm-cache build still executes setup, but Go can skip compiler execution when cached compilation results are available. Consequently, moving file-level matching into toolexec does not eliminate setup work on cache hits.

The original cache-related motivation for #552 is therefore weaker after these changes.

### 3.2 Matching performance

#1931 introduced fast pre-filtering to avoid unnecessary AST parsing. This addresses an important portion of the setup-time matching overhead without moving matching into separate compiler invocations.

Any further migration should demonstrate measurable benefits against the optimized setup implementation rather than relying on the original performance assumptions.

### 3.3 Import-cycle checking

`checkRuleImportCycles` operates on the imports of applied rules during setup.

If setup only retains package-level candidates, checking imports from every candidate could produce false-positive cycle errors for rules that never match a source file.

Moving the check to toolexec is too late for build-graph decisions that must happen before compiler execution.

### 3.4 Runtime generation

Setup generates `otelc.runtime.go` before Go plans the build.

The generated runtime imports the hook packages required by applied instrumentation rules.

Moving all file-level matching to toolexec would require setup to either import all candidate hooks or retain enough matching logic to identify the hooks actually required.

The former introduces unnecessary dependencies; the latter retains much of the existing matching responsibility.

### 3.5 ADR-0009 and overlay imports

ADR-0009 proposes exposing rule-added imports to the Go command through an overlay.

This requires setup to determine which imports are actually needed before build planning.

Using every candidate rule as an import source could introduce unnecessary dependencies and false-positive errors.

Exact setup-time matching is therefore compatible with this direction.

### 3.6 Compiler-authoritative inputs

Toolexec has a genuine advantage: it receives the actual compiler input file list.

This can improve handling of certain generated files, CGO-related inputs, and user-provided overlays.

However, this advantage does not establish that a complete migration is necessary. Targeted handling of demonstrated discrepancies may provide a better trade-off.

## 4. Candidate Metadata and Existing Debugging Support

PR #1719 introduced `setup.matches.jsonl`, available through `--debug`, providing detailed matching diagnostics, including rejection reasons and version mismatches.

This raises a valid question: does adding `candidates` to `matched.json` duplicate existing debugging functionality?

The two artifacts serve different purposes.

| Dimension | `setup.matches.jsonl` (#1719) | `matched.json` (#2021) |
|---|---|---|
| Primary purpose | Detailed diagnostic trace | Structured build artifact |
| Availability | Through `--debug` | Normal build artifact |
| Information | Matching decisions, rejection reasons and version mismatches | Candidate state, version context and applied rule maps |
| Main use | Investigating matching behavior | Representing build instrumentation state |
| Consumption | Debugging workflow | Build pipeline and potential structured consumers |

The distinction is not that candidate metadata replaces rejection diagnostics. It does not.

Instead, it makes candidate state part of the normal structured build artifact, without requiring debug mode.

### Why candidate metadata is useful

There are two distinct stages in rule selection:

1. A rule passes target and version filtering and becomes a candidate.
2. A candidate matches the package's source files and becomes an applied rule.

These stages answer different questions:

- Which rules were eligible for this package?
- Which rules actually matched and were applied?

The existing file-keyed rule maps represent the applied state. Package-level candidate metadata preserves the earlier eligibility state.

Without candidates, `matched.json` primarily exposes the applied result. With candidates, it can represent both the eligible rule set and the applied rule set.

This distinction is valuable for structured inspection of build artifacts and provides a foundation for potential future consumers that need candidate information without enabling diagnostic tracing.

The existing debug output remains the appropriate source for detailed rejection reasons.

### Why the version field matters

The `version` field has independent value.

It exposes version context in the normal build artifact, allowing inspection without enabling `--debug`.

This is particularly useful when examining why a package's instrumentation state differs across dependency versions or build configurations.

Therefore, the version field and candidate metadata should be evaluated as complementary schema improvements rather than treating either as a replacement for `setup.matches.jsonl`.

## 5. Independent Value of PR #2021

PR #2021 introduces:

- `InstRuleSet.Version`.
- `InstRuleSet.Candidates` through `InstRuleCandidates`.
- Package-level candidate metadata representing rules that pass target/version filtering.
- Preservation of existing file-keyed applied-rule maps.
- Best-effort candidate hook-path resolution that respects vendor mode.
- Isolation of candidate rule pointers from applied rule pointers.
- Correct handling of candidate-only rule sets in instrumentation matching and warning logic.

Importantly, PR #2021 does not require the complete #552 migration.

It improves the information represented by the existing setup-time matching architecture.

### Backward compatibility

The PR preserves existing applied-rule maps and current toolexec matching behavior.

Existing instrumentation application remains based on the applied rules. Candidate metadata adds information without changing which instrumentation rules are applied.

This makes the change an incremental schema improvement rather than an architectural replacement.

### Review-driven correctness improvements

The implementation also addresses important edge cases identified during review:

- Candidate-only rule sets must not suppress the no-instrumentation warning.
- Candidate-only empty sets must not shadow applied sets in multi-main builds.
- Candidate rule resolution must not mutate shared applied-rule pointers.
- Candidate path resolution must preserve `-mod=vendor` behavior.
- Regression coverage must preserve existing matching behavior.

These safeguards matter because introducing candidate metadata must not change the semantics of applied instrumentation.

## 6. Options Considered

### Option A: Retain setup-time matching and introduce candidate metadata

Keep file-level matching in setup and preserve both candidate and applied information in `matched.json`.

**Advantages:**

- Retains exact applied-rule information for import-cycle checks.
- Preserves accurate runtime hook generation.
- Avoids a complete matching architecture migration.
- Provides package-level candidate visibility in normal build artifacts.
- Preserves existing applied-rule maps and toolexec behavior.
- Evaluates #2021 independently of #552.

**Trade-offs:**

- Introduces additional metadata and schema complexity.
- Candidate metadata overlaps conceptually with some information available through debug output.
- Future schema consumers must distinguish candidates from applied rules.

### Option B: Move file-level matching entirely into toolexec

Move AST matching to compiler interception and retain package-level candidates in setup.

**Advantages:**

- Uses the compiler's actual input file list.
- Can address certain compiler-input discrepancies.

**Trade-offs:**

- Does not remove setup execution on warm-cache builds.
- Complicates import-cycle checking and runtime generation.
- Creates tension with setup-time overlay import collection.
- Introduces additional matching and reconciliation complexity.

### Option C: Hybrid matching

Retain setup matching for build-wide responsibilities and add targeted compiler-side rechecking for demonstrated discrepancies.

**Advantages:**

- Preserves setup-time invariants.
- Provides a possible solution for exceptional compiler-input cases.

**Trade-offs:**

- Requires two matching paths.
- Needs explicit reconciliation and precedence rules.
- Should only be introduced when concrete correctness gaps justify the complexity.

## 7. Decision

**Proposed decision: Retain setup-time file-level matching and accept PR #2021 as an independent, backward-compatible schema improvement.**

The full #552 migration should be deferred because subsequent cache and matching improvements have weakened its original performance motivation, while import-cycle checking, runtime generation, and proposed overlay handling continue to depend on exact applied-rule information during setup.

PR #2021 addresses a different concern.

It improves the normal `matched.json` artifact by preserving package-level candidate information alongside the existing applied-rule maps.

Although #1719 provides detailed debugging diagnostics, it does not make the two artifacts interchangeable: debug traces explain matching decisions, while `matched.json` represents structured build instrumentation state.

The candidate metadata provides a distinction between rule eligibility and actual application. The version field additionally exposes version context without requiring debug mode.

The additional schema complexity is justified by preserving these separate states in the normal build artifact, while maintaining existing instrumentation behavior.

Therefore, PR #2021 should be reviewed and merged independently of whether #552 is pursued in the future.

## 8. Relationship Between #2021, #1086, and #552

These efforts address related but separate concerns:

- **#552:** Changes where file-level matching takes place.
- **#1086:** Provides the broader context for candidate-related schema work.
- **PR #2021:** Adds package-level candidate and version metadata to the existing `matched.json` representation.

The full #552 migration is not a prerequisite for #2021.

Likewise, deferring #552 should not automatically defer or block the schema improvement.

PR #2021 preserves the current matching architecture while making its intermediate and final rule states more explicit.

Its merge decision should be based on the value and correctness of the schema change itself.

## 9. Consequences

### Positive

- Preserves the existing setup/toolexec responsibility boundary.
- Retains exact applied-rule information for setup-time build decisions.
- Makes candidate and applied rule states distinguishable in normal build artifacts.
- Exposes version context without requiring debug mode.
- Preserves existing instrumentation behavior.
- Provides a structured foundation for potential future consumers.
- Allows #2021 to proceed independently of the full #552 migration.

### Trade-offs

- `matched.json` contains additional metadata.
- Consumers must understand the difference between candidates and applied rules.
- Detailed rejection diagnostics still belong to `setup.matches.jsonl`.
- The compiler-authoritative input edge cases remain potential areas for targeted improvements.

## 10. Follow-up Plan

1. Retain setup-time file-level matching.
2. Review and merge PR #2021 as an independent schema improvement.
3. Preserve the distinction between candidate and applied rule metadata in documentation.
4. Continue evaluating ADR-0009 and its implications for rule-added imports.
5. Keep `setup.matches.jsonl` as the detailed diagnostic mechanism.
6. Add targeted regression tests if compiler-input discrepancies involving overlays, generated files, CGO, or build constraints are demonstrated.
7. Reconsider hybrid or complete #552 migration only when reproducible measurements or correctness requirements justify it.

## Summary

The improvements introduced by #1857, #1930, #1931, and #1934 have changed the original performance and cache-related motivations behind #552. Additionally, setup-time responsibilities such as import-cycle checking, runtime generation, and proposed overlay import handling benefit from exact applied-rule information.

Retaining setup-time file-level matching is therefore the preferred architectural direction.

PR #2021 provides a separate improvement: it makes package-level candidate state and version context available in the normal `matched.json` artifact while preserving existing applied-rule maps and toolexec behavior.

The detailed diagnostics provided by #1719 remain complementary. They explain why matching decisions occurred, while #2021 makes candidate and applied states available as structured build metadata.

**The proposed outcome is to retain setup-time matching, defer the full #552 migration, and merge PR #2021 independently as a backward-compatible improvement to the existing matching artifact.**