//go:build ignore

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// This variant of OtelcInitDone targets Go versions older than 1.27, before
// the runtime's init-done signal became the atomic.Bool mainInitDone. These
// versions only expose it as main_init_done, a chan bool closed once all
// package init functions (including main's) have finished. See
// runtime_initdone_atomic.go for the variant used on Go 1.27+, and
// runtime_gls.go for the API stability policy that also applies to this
// file.
//
// Setup picks between this file and runtime_initdone_atomic.go by checking
// the actual runtime/proc.go source being compiled for mainInitDone, not by
// a go1.27 build constraint (see SupportsInitDoneAtomic).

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
	done := false
	select {
	case <-main_init_done:
		done = true
	default:
	}
	if !done && otelcInitWarned.CompareAndSwap(0, 1) {
		println("otelc: skipping hook call(s) before package initialization finished; see docs/troubleshooting.md")
	}
	return done
}
