// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import "go.opentelemetry.io/otelc/tool/internal/instrument/testdata/golden/call-rule-append-args-multi-value/helpers/lib"

type Msg struct{}

func main() {
	// The only argument returns several values.
	_ = lib.New(defaults())
	// One value: the argument is appended as written.
	_ = lib.New(lib.Option("a"))
	// Explicit type arguments stay, and the parameter types need the
	// context package, which this file does not import.
	_ = lib.NewHandler[Msg, Msg](handlerArgs())
	// The type arguments are inferred.
	_ = lib.NewHandler(handlerArgs())
	// No result, in a defer statement.
	defer lib.Register(registerArgs())
	// Two results.
	_, _ = lib.Dial(dialArgs())
}
