// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

// shapes lists one call of each target whose hooks use the hook context.
// Each call returns the sum of the target results, or sink when the target
// returns nothing.
var shapes = []struct {
	name string
	call func() int
}{
	{"S1N0R0", func() int { S1N0R0(); return sink }},
	{"S1N0R2", func() int { r0, r1 := S1N0R2(); return r0 + r1 }},
	{"S1N3R0", func() int { S1N3R0(1, 2, 3); return sink }},
	{"S1N3R2", func() int { r0, r1 := S1N3R2(1, 2, 3); return r0 + r1 }},
	{"S1N6R0", func() int { S1N6R0(1, 2, 3, 4, 5, 6); return sink }},
	{"S1N6R2", func() int { r0, r1 := S1N6R2(1, 2, 3, 4, 5, 6); return r0 + r1 }},
	{"S2N0R0", func() int { S2N0R0(); return sink }},
	{"S2N0R2", func() int { r0, r1 := S2N0R2(); return r0 + r1 }},
	{"S2N3R0", func() int { S2N3R0(1, 2, 3); return sink }},
	{"S2N3R2", func() int { r0, r1 := S2N3R2(1, 2, 3); return r0 + r1 }},
	{"S2N6R0", func() int { S2N6R0(1, 2, 3, 4, 5, 6); return sink }},
	{"S2N6R2", func() int { r0, r1 := S2N6R2(1, 2, 3, 4, 5, 6); return r0 + r1 }},
	{"S3N0R0", func() int { S3N0R0(); return sink }},
	{"S3N0R2", func() int { r0, r1 := S3N0R2(); return r0 + r1 }},
	{"S3N3R0", func() int { S3N3R0(1, 2, 3); return sink }},
	{"S3N3R2", func() int { r0, r1 := S3N3R2(1, 2, 3); return r0 + r1 }},
	{"S3N6R0", func() int { S3N6R0(1, 2, 3, 4, 5, 6); return sink }},
	{"S3N6R2", func() int { r0, r1 := S3N6R2(1, 2, 3, 4, 5, 6); return r0 + r1 }},
	{"S4N0R0", func() int { S4N0R0(); return sink }},
	{"S4N0R2", func() int { r0, r1 := S4N0R2(); return r0 + r1 }},
	{"S4N3R0", func() int { S4N3R0(1, 2, 3); return sink }},
	{"S4N3R2", func() int { r0, r1 := S4N3R2(1, 2, 3); return r0 + r1 }},
	{"S4N6R0", func() int { S4N6R0(1, 2, 3, 4, 5, 6); return sink }},
	{"S4N6R2", func() int { r0, r1 := S4N6R2(1, 2, 3, 4, 5, 6); return r0 + r1 }},
	{"S5N0R0", func() int { S5N0R0(); return sink }},
	{"S5N0R2", func() int { r0, r1 := S5N0R2(); return r0 + r1 }},
	{"S5N3R0", func() int { S5N3R0(1, 2, 3); return sink }},
	{"S5N3R2", func() int { r0, r1 := S5N3R2(1, 2, 3); return r0 + r1 }},
	{"S5N6R0", func() int { S5N6R0(1, 2, 3, 4, 5, 6); return sink }},
	{"S5N6R2", func() int { r0, r1 := S5N6R2(1, 2, 3, 4, 5, 6); return r0 + r1 }},
	{"S6N0R0", func() int { S6N0R0(); return sink }},
	{"S6N0R2", func() int { r0, r1 := S6N0R2(); return r0 + r1 }},
	{"S6N3R0", func() int { S6N3R0(1, 2, 3); return sink }},
	{"S6N3R2", func() int { r0, r1 := S6N3R2(1, 2, 3); return r0 + r1 }},
	{"S6N6R0", func() int { S6N6R0(1, 2, 3, 4, 5, 6); return sink }},
	{"S6N6R2", func() int { r0, r1 := S6N6R2(1, 2, 3, 4, 5, 6); return r0 + r1 }},
	{"S7N0R0", func() int { S7N0R0(); return sink }},
	{"S7N0R2", func() int { r0, r1 := S7N0R2(); return r0 + r1 }},
	{"S7N3R0", func() int { S7N3R0(1, 2, 3); return sink }},
	{"S7N3R2", func() int { r0, r1 := S7N3R2(1, 2, 3); return r0 + r1 }},
	{"S7N6R0", func() int { S7N6R0(1, 2, 3, 4, 5, 6); return sink }},
	{"S7N6R2", func() int { r0, r1 := S7N6R2(1, 2, 3, 4, 5, 6); return r0 + r1 }},
}

//go:noinline
func S1N0R0() { sink = 1 }

//go:noinline
func S1N0R2() (int, int) { return 1, 1 }

//go:noinline
func S1N3R0(p0, p1, p2 int) { sink = p0 + p1 + p2 + 1 }

//go:noinline
func S1N3R2(p0, p1, p2 int) (int, int) { return p0 + p1 + p2 + 1, 1 }

//go:noinline
func S1N6R0(p0, p1, p2, p3, p4, p5 int) { sink = p0 + p1 + p2 + p3 + p4 + p5 + 1 }

//go:noinline
func S1N6R2(p0, p1, p2, p3, p4, p5 int) (int, int) {
	return p0 + p1 + p2 + p3 + p4 + p5 + 1, 1
}

//go:noinline
func S2N0R0() { sink = 1 }

//go:noinline
func S2N0R2() (int, int) { return 1, 1 }

//go:noinline
func S2N3R0(p0, p1, p2 int) { sink = p0 + p1 + p2 + 1 }

//go:noinline
func S2N3R2(p0, p1, p2 int) (int, int) { return p0 + p1 + p2 + 1, 1 }

//go:noinline
func S2N6R0(p0, p1, p2, p3, p4, p5 int) { sink = p0 + p1 + p2 + p3 + p4 + p5 + 1 }

//go:noinline
func S2N6R2(p0, p1, p2, p3, p4, p5 int) (int, int) {
	return p0 + p1 + p2 + p3 + p4 + p5 + 1, 1
}

//go:noinline
func S3N0R0() { sink = 1 }

//go:noinline
func S3N0R2() (int, int) { return 1, 1 }

//go:noinline
func S3N3R0(p0, p1, p2 int) { sink = p0 + p1 + p2 + 1 }

//go:noinline
func S3N3R2(p0, p1, p2 int) (int, int) { return p0 + p1 + p2 + 1, 1 }

//go:noinline
func S3N6R0(p0, p1, p2, p3, p4, p5 int) { sink = p0 + p1 + p2 + p3 + p4 + p5 + 1 }

//go:noinline
func S3N6R2(p0, p1, p2, p3, p4, p5 int) (int, int) {
	return p0 + p1 + p2 + p3 + p4 + p5 + 1, 1
}

//go:noinline
func S4N0R0() { sink = 1 }

//go:noinline
func S4N0R2() (int, int) { return 1, 1 }

//go:noinline
func S4N3R0(p0, p1, p2 int) { sink = p0 + p1 + p2 + 1 }

//go:noinline
func S4N3R2(p0, p1, p2 int) (int, int) { return p0 + p1 + p2 + 1, 1 }

//go:noinline
func S4N6R0(p0, p1, p2, p3, p4, p5 int) { sink = p0 + p1 + p2 + p3 + p4 + p5 + 1 }

//go:noinline
func S4N6R2(p0, p1, p2, p3, p4, p5 int) (int, int) {
	return p0 + p1 + p2 + p3 + p4 + p5 + 1, 1
}

//go:noinline
func S5N0R0() { sink = 1 }

//go:noinline
func S5N0R2() (int, int) { return 1, 1 }

//go:noinline
func S5N3R0(p0, p1, p2 int) { sink = p0 + p1 + p2 + 1 }

//go:noinline
func S5N3R2(p0, p1, p2 int) (int, int) { return p0 + p1 + p2 + 1, 1 }

//go:noinline
func S5N6R0(p0, p1, p2, p3, p4, p5 int) { sink = p0 + p1 + p2 + p3 + p4 + p5 + 1 }

//go:noinline
func S5N6R2(p0, p1, p2, p3, p4, p5 int) (int, int) {
	return p0 + p1 + p2 + p3 + p4 + p5 + 1, 1
}

//go:noinline
func S6N0R0() { sink = 1 }

//go:noinline
func S6N0R2() (int, int) { return 1, 1 }

//go:noinline
func S6N3R0(p0, p1, p2 int) { sink = p0 + p1 + p2 + 1 }

//go:noinline
func S6N3R2(p0, p1, p2 int) (int, int) { return p0 + p1 + p2 + 1, 1 }

//go:noinline
func S6N6R0(p0, p1, p2, p3, p4, p5 int) { sink = p0 + p1 + p2 + p3 + p4 + p5 + 1 }

//go:noinline
func S6N6R2(p0, p1, p2, p3, p4, p5 int) (int, int) {
	return p0 + p1 + p2 + p3 + p4 + p5 + 1, 1
}

//go:noinline
func S7N0R0() { sink = 1 }

//go:noinline
func S7N0R2() (int, int) { return 1, 1 }

//go:noinline
func S7N3R0(p0, p1, p2 int) { sink = p0 + p1 + p2 + 1 }

//go:noinline
func S7N3R2(p0, p1, p2 int) (int, int) { return p0 + p1 + p2 + 1, 1 }

//go:noinline
func S7N6R0(p0, p1, p2, p3, p4, p5 int) { sink = p0 + p1 + p2 + p3 + p4 + p5 + 1 }

//go:noinline
func S7N6R2(p0, p1, p2, p3, p4, p5 int) (int, int) {
	return p0 + p1 + p2 + p3 + p4 + p5 + 1, 1
}
