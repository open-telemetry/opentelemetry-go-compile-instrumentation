// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"

	"go.opentelemetry.io/otelc/tool/internal/instrument/testdata/golden/call-rule-append-args-multi-value/helpers/lib"
)

func defaults() (lib.Option, lib.Option) { return "a", "b" }

func echo(_ context.Context, req *lib.Request[Msg]) (*lib.Response[Msg], error) {
	return &lib.Response[Msg]{Msg: req.Msg}, nil
}

func handlerArgs() (string, func(context.Context, *lib.Request[Msg]) (*lib.Response[Msg], error)) {
	return "echo", echo
}

func registerArgs() (string, lib.Option) { return "name", "a" }

func dialArgs() (string, lib.Option, lib.Option) { return "addr", "a", "b" }
