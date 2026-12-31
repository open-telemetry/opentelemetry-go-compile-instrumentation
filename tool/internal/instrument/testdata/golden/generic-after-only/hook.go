// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package testdata

import (
	_ "unsafe"

	"go.opentelemetry.io/otelc/pkg/hook"
)

// These hooks use their context, so the After trampoline is given one. No
// Before trampoline runs to fill it in, so it must carry the names itself.

func GenericFuncAfterOnlyAfter(ctx hook.HookContext, r1 interface{}, r2 error) {
	println(ctx.GetPackageName(), ctx.GetFuncName())
}

func GenericMethodAfterOnlyAfter(ctx hook.HookContext, r1 interface{}, r2 error) {
	println(ctx.GetPackageName(), ctx.GetFuncName())
}
