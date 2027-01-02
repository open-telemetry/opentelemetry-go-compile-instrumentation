// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	_ "embed"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	TargetRuntime = "runtime"
	GLSFileName   = "runtime_gls.go"
)

//go:embed runtime_gls.go
var RuntimeGLSSource []byte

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

// ReadInternalFile returns the embedded source bytes for an internal runtime file.
func ReadInternalFile(name string) ([]byte, error) {
	if name == GLSFileName {
		return RuntimeGLSSource, nil
	}
	return nil, ex.Newf("unknown internal runtime file %q", name)
}

// BuildRuleSet creates the matched rule set for stdlib runtime.
func BuildRuleSet(runtime2File, procFile string) *rule.InstRuleSet {
	rset := rule.NewInstRuleSet(TargetRuntime)
	rset.PackageName = TargetRuntime
	rset.IsTest = false

	if runtime2File != "" {
		rset.AddStructRule(runtime2File, StructRule())
	}
	if procFile != "" {
		rset.AddRawRule(procFile, RawRule())
		rset.AddRawRule(procFile, CleanupRawRule())
	}
	rset.AddFileRule(FileRule())

	return rset
}

// Rules returns the built-in GLS instrumentation rules.
func Rules() []rule.InstRule {
	return []rule.InstRule{StructRule(), RawRule(), CleanupRawRule(), FileRule()}
}
