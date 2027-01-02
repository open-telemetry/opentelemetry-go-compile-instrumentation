// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

type T struct{}

func (t *T) Bind(s string) error { return nil }

func (t *T) ShouldBind(s string) error { return nil }

func main() {
	t := &T{}
	_ = t.Bind("a")
	_ = t.ShouldBind("b")
}
