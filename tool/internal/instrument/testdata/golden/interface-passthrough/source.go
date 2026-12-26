// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

// interface{}/any params and returns are read and written through the stored
// pointer in the generated accessors, like every other type.
func InterfacePassthrough(v interface{}) (r any) {
	return v
}

func main() {}
