//go:build ignore

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// This variant of OtelcInitDone targets Go 1.27 and newer, where the runtime
// exposes completion of all package init functions (including main's) as the
// atomic.Bool mainInitDone. See runtime_initdone_legacy.go for the variant
// used on older Go versions, and runtime_gls.go for the API stability policy
// that also applies to this file.
//
// Setup picks between this file and runtime_initdone_legacy.go by checking
// the actual runtime/proc.go source being compiled for mainInitDone, not by
// a go1.27 build constraint: otelc's own build.Default.ReleaseTags reflects
// the Go version that built the otelc binary, which can differ from the
// toolchain actually compiling the target module (see
// SupportsInitDoneAtomic).

package runtime

import (
	_ "unsafe"

	"internal/runtime/atomic"
)

// otelcInitWarned ensures the pre-init hook-skip warning below prints at
// most once per process. internal/runtime/atomic has no Bool.CompareAndSwap,
// so this uses Uint32 as a 0/1 flag instead.
var otelcInitWarned atomic.Uint32

// OtelcInitDone reports whether every package's init functions, including
// main's, have finished running. A hook called through //go:linkname before
// that point can observe state its own package has not set up yet (see
// "Package initialization order" in docs/troubleshooting.md), so the
// trampoline checks this before calling into a hook. The first time it
// gates a call away, it prints one warning so the skip is not silent.
//
//go:linkname OtelcInitDone
func OtelcInitDone() bool {
	done := mainInitDone.Load()
	if !done && otelcInitWarned.CompareAndSwap(0, 1) {
		println("otelc: skipping hook call(s) before package initialization finished; see docs/troubleshooting.md")
	}
	return done
}
