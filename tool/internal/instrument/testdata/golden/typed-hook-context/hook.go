// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package testdata

import "go.opentelemetry.io/otelc/pkg/hook"

func HandleBefore(ctx hook.HookContext, recv any, st any, name string, opts ...int) {
	ctx.SetParam(3, nil)
}

func HandleAfter(ctx hook.HookContext, res any, err error) {
	_ = ctx.GetParam(1)
	ctx.SetReturnVal(1, nil)
}

func SkipBefore(ctx hook.HookContext, recv any, st any) {
	ctx.SetSkipCall(true)
	ctx.SetData(ctx.GetParam(1))
}

func SkipAfter(ctx hook.HookContext, res any) {
	ctx.SetReturnVal(0, nil)
}
