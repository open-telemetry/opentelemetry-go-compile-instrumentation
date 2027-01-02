// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

func open() error {
	check := func() error {
		return nil
	}
	return check()
}

func main() {
	_ = open()
}
