// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package testdata

import (
	_ "unsafe"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func ReplaceBefore(ctx hook.HookContext, a int) {
	ctx.SetSkipCall(true)
	ctx.SetReturnVal(0, 7)
}

func ReplaceGenericBefore(ctx hook.HookContext, _ any) {
	ctx.SetSkipCall(true)
	ctx.SetReturnVal(0, 7)
}

func ReplaceAfter(ctx hook.HookContext, n int, err error) {}

func ReplaceInHelperBefore(ctx hook.HookContext) { replace(ctx) }

func SkipBefore(ctx hook.HookContext) { ctx.SetSkipCall(true) }

func replace(ctx hook.HookContext) {
	ctx.SetSkipCall(true)
	ctx.SetReturnVal(0, "hook")
}
