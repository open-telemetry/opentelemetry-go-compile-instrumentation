// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import "unsafe"

func Wrapper(size uintptr) uintptr {
	println("Wrapped!")
	return size
}

func main() {
	x := 42
	_ = unsafe.Sizeof(x)
	_ = unsafe.Alignof(x)
}
