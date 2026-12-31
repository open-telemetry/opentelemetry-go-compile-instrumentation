// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import "unsafe"

func Wrapper(size uintptr) uintptr {
	println("Wrapped!")
	return size
}

func loop(n int) {
	total := uintptr(0)
	for i := 0; i < n; i++ {
		//otelc:ignore
		size := unsafe.Sizeof(i)
		total += size
	}
	kept := unsafe.Sizeof(n)
	println(total + kept)
}

func main() {}
