// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"bytes"
	_ "embed"
	"os"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	TargetRuntime          = "runtime"
	GLSFileName            = "runtime_gls.go"
	InitDoneAtomicFileName = "runtime_initdone_atomic.go"
	InitDoneLegacyFileName = "runtime_initdone_legacy.go"
)

//go:embed runtime_gls.go
var RuntimeGLSSource []byte

//go:embed runtime_initdone_atomic.go
var RuntimeInitDoneAtomicSource []byte

//go:embed runtime_initdone_legacy.go
var RuntimeInitDoneLegacySource []byte

// AllEmbeddedSources returns the concatenated bytes of every embedded
// internal runtime file BuildRuleSet can add, for callers that need a single
// hash covering all of them, such as the rules digest cache key.
func AllEmbeddedSources() []byte {
	all := make([]byte, 0, len(RuntimeGLSSource)+len(RuntimeInitDoneAtomicSource)+len(RuntimeInitDoneLegacySource))
	all = append(all, RuntimeGLSSource...)
	all = append(all, RuntimeInitDoneAtomicSource...)
	all = append(all, RuntimeInitDoneLegacySource...)
	return all
}

// StructRule returns the InstStructRule that adds GLS context and suppression
// fields to the runtime.g struct.
func StructRule() *rule.InstStructRule {
	return &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "add_gls_field",
			Target: rule.NewTarget(TargetRuntime),
		},
		Struct: rule.NewStructSelector("g"),
		NewField: []*rule.InstStructField{
			{Name: "otel_trace_context", Type: "interface{}"},
			{Name: "otel_baggage_container", Type: "interface{}"},
			{Name: "otel_ignored_call_count", Type: "int"},
		},
	}
}

// RawRule returns the InstRawRule that injects the goroutine context propagation
// defer into runtime.newproc1.
//
// When the parent goroutine carries neither trace context nor baggage, the
// propagation path skips cloning and skips registering the defer. CleanupRawRule
// clears GLS fields on dead goroutines in runtime.gfput before they enter gFree,
// so recycled goroutines start with nil GLS without needing newproc1 to write nil.
func RawRule() *rule.InstRawRule {
	return &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "goroutine_propagate",
			Target: rule.NewTarget(TargetRuntime),
		},
		Func: "newproc1",
		Raw: `if callergp.otel_trace_context != nil || callergp.otel_baggage_container != nil {
	var otelTraceContext, otelBaggageContainer any
	if callergp.otel_trace_context != nil {
		otelTraceContext = propagateGoroutineContext(callergp.otel_trace_context)
	}
	if callergp.otel_baggage_container != nil {
		otelBaggageContainer = propagateGoroutineContext(callergp.otel_baggage_container)
	}
	defer func() {
		if otelTraceContext != nil {
			{{.FuncReturn 0}}.otel_trace_context = otelTraceContext
		}
		if otelBaggageContainer != nil {
			{{.FuncReturn 0}}.otel_baggage_container = otelBaggageContainer
		}
	}()
}`,
	}
}

// CleanupRawRule returns the InstRawRule that clears GLS fields in runtime.gfput
// before a dead g enters gFree. This prevents recycled goroutines from inheriting
// stale GLS state when newproc1 takes the nil-GLS fast path and avoids retaining
// dead goroutine contexts in gFree.
//
// Each field has its own non-zero guard. Unconditional nil stores to interface
// fields invoke the GC write barrier even when the field is already nil, and
// unconditional writes dirty the g cache line on every goroutine exit in the
// common nil-GLS path.
func CleanupRawRule() *rule.InstRawRule {
	return &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "goroutine_cleanup",
			Target: rule.NewTarget(TargetRuntime),
		},
		Func: "gfput",
		Raw: `if gp.otel_trace_context != nil {
	gp.otel_trace_context = nil
}
if gp.otel_baggage_container != nil {
	gp.otel_baggage_container = nil
}
if gp.otel_ignored_call_count != 0 {
	gp.otel_ignored_call_count = 0
}`,
	}
}

// FileRule returns the InstFileRule that injects runtime_gls.go into stdlib runtime.
// ResolvedPath is intentionally empty so matched.json contains no work-dir paths.
func FileRule() *rule.InstFileRule {
	return &rule.InstFileRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "gls_linker",
			Target: rule.NewTarget(TargetRuntime),
		},
		File: GLSFileName,
		Path: util.InternalPath,
	}
}

// InitDoneAtomicFileRule returns the InstFileRule that injects the Go 1.27+
// variant of OtelcInitDone into stdlib runtime. Its go1.27 build constraint
// is evaluated against the target's own build context when the rule is
// applied, so only this or InitDoneLegacyFileRule actually lands in the
// build.
func InitDoneAtomicFileRule() *rule.InstFileRule {
	return &rule.InstFileRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "gls_initdone_atomic",
			Target: rule.NewTarget(TargetRuntime),
		},
		File: InitDoneAtomicFileName,
		Path: util.InternalPath,
	}
}

// InitDoneLegacyFileRule returns the InstFileRule that injects the
// pre-Go-1.27 variant of OtelcInitDone into stdlib runtime. See
// InitDoneAtomicFileRule.
func InitDoneLegacyFileRule() *rule.InstFileRule {
	return &rule.InstFileRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "gls_initdone_legacy",
			Target: rule.NewTarget(TargetRuntime),
		},
		File: InitDoneLegacyFileName,
		Path: util.InternalPath,
	}
}

// ReadInternalFile returns the embedded source bytes for an internal runtime file.
func ReadInternalFile(name string) ([]byte, error) {
	switch name {
	case GLSFileName:
		return RuntimeGLSSource, nil
	case InitDoneAtomicFileName:
		return RuntimeInitDoneAtomicSource, nil
	case InitDoneLegacyFileName:
		return RuntimeInitDoneLegacySource, nil
	}
	return nil, ex.Newf("unknown internal runtime file %q", name)
}

// SupportsInitDoneAtomic reports whether procSource, the real source of the
// runtime/proc.go being compiled, declares mainInitDone, the atomic.Bool the
// runtime has exposed since Go 1.27. Older Go versions only expose
// main_init_done, a chan bool. This is checked against the actual source
// being compiled, rather than a go1.27 build constraint evaluated against
// otelc's own build.Default.ReleaseTags: that reflects the Go version that
// built the otelc binary, which can differ from the toolchain actually
// compiling the target module (for example, a module pinning an older go
// directive, or GOTOOLCHAIN selecting a different one).
func SupportsInitDoneAtomic(procSource []byte) bool {
	return bytes.Contains(procSource, []byte("mainInitDone"))
}

// BuildRuleSet creates the matched rule set for stdlib runtime. When procFile
// is empty, there is no proc.go source to check at all, so both InitDone file
// rules are added, conservatively, and left for a later, less precise check
// to narrow down. When procFile is set but cannot be read, that source was
// expected to settle which variant applies, so this returns an error instead
// of adding both: together, they declare OtelcInitDone and otelcInitWarned
// twice, which fails compilation.
func BuildRuleSet(runtime2File, procFile string) (*rule.InstRuleSet, error) {
	rset := rule.NewInstRuleSet(TargetRuntime)
	rset.PackageName = TargetRuntime
	rset.IsTest = false

	if runtime2File != "" {
		rset.AddStructRule(runtime2File, StructRule())
	}
	rset.AddFileRule(FileRule())
	if procFile == "" {
		rset.AddFileRule(InitDoneAtomicFileRule())
		rset.AddFileRule(InitDoneLegacyFileRule())
		return rset, nil
	}

	rset.AddRawRule(procFile, RawRule())
	rset.AddRawRule(procFile, CleanupRawRule())
	procSource, err := os.ReadFile(procFile)
	if err != nil {
		return nil, ex.Wrapf(err, "reading runtime proc.go source to select the OtelcInitDone variant")
	}
	if SupportsInitDoneAtomic(procSource) {
		rset.AddFileRule(InitDoneAtomicFileRule())
	} else {
		rset.AddFileRule(InitDoneLegacyFileRule())
	}

	return rset, nil
}

// Rules returns the built-in GLS instrumentation rules.
func Rules() []rule.InstRule {
	return []rule.InstRule{
		StructRule(), RawRule(), CleanupRawRule(),
		FileRule(), InitDoneAtomicFileRule(), InitDoneLegacyFileRule(),
	}
}
