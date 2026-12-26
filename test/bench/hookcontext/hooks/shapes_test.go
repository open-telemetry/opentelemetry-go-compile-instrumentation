// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hooks

import (
	"testing"

	"go.opentelemetry.io/otelc/pkg/hook/hooktest"
)

func TestShapeHooks(t *testing.T) {
	t.Run("S1", func(t *testing.T) {
		for _, fn := range []func(*hooktest.MockHookContext){
			func(ctx *hooktest.MockHookContext) { S1Before0(ctx) },
			func(ctx *hooktest.MockHookContext) { S1Before3(ctx, 1, 2, 3) },
			func(ctx *hooktest.MockHookContext) { S1Before6(ctx, 1, 2, 3, 4, 5, 6) },
		} {
			ctx := hooktest.NewMockHookContext()
			ctx.SetSkipCall(true)
			fn(ctx)
			if ctx.IsSkipCall() {
				t.Error("expected SkipCall=false")
			}
		}
	})

	t.Run("S2", func(t *testing.T) {
		ctx0 := hooktest.NewMockHookContext(1)
		S2After0(ctx0)

		ctx2 := hooktest.NewMockHookContext(1)
		ctx2.ReturnVals = []any{0, 0}
		S2After2(ctx2, 7, 1)
		if got := ctx2.GetReturnVal(0); got != 7 {
			t.Errorf("S2After2: ReturnVal(0) = %v, want 7", got)
		}
	})

	t.Run("S3", func(t *testing.T) {
		for _, before := range []func(*hooktest.MockHookContext){
			func(ctx *hooktest.MockHookContext) { S3Before0(ctx) },
			func(ctx *hooktest.MockHookContext) { S3Before3(ctx, 1, 2, 3) },
			func(ctx *hooktest.MockHookContext) { S3Before6(ctx, 1, 2, 3, 4, 5, 6) },
		} {
			ctx := hooktest.NewMockHookContext()
			ctx.SetSkipCall(true)
			ctx.ReturnVals = []any{0, 0}
			before(ctx)
			if ctx.IsSkipCall() {
				t.Error("expected SkipCall=false")
			}
			if ctx.GetData() != true {
				t.Errorf("expected Data=true, got %v", ctx.GetData())
			}
			S3After0(ctx)
			S3After2(ctx, 9, 1)
			if got := ctx.GetReturnVal(0); got != 9 {
				t.Errorf("S3After2: ReturnVal(0) = %v, want 9", got)
			}
		}
	})

	t.Run("S4", func(t *testing.T) {
		for _, before := range []func(*hooktest.MockHookContext){
			func(ctx *hooktest.MockHookContext) { S4Before0(ctx) },
			func(ctx *hooktest.MockHookContext) { S4Before3(ctx, 1, 2, 3) },
			func(ctx *hooktest.MockHookContext) { S4Before6(ctx, 1, 2, 3, 4, 5, 6) },
		} {
			ctx := hooktest.NewMockHookContext(0)
			before(ctx)
			if got := ctx.GetParam(0); got != 1 {
				t.Errorf("expected Param(0)=1, got %v", got)
			}
			if ctx.GetData() != true {
				t.Errorf("expected Data=true, got %v", ctx.GetData())
			}
			S4After0(ctx)
			S4After2(ctx, 1, 2)
		}
	})

	t.Run("S5", func(t *testing.T) {
		for _, before := range []func(*hooktest.MockHookContext){
			func(ctx *hooktest.MockHookContext) { S5Before0(ctx) },
			func(ctx *hooktest.MockHookContext) { S5Before3(ctx, 1, 2, 3) },
			func(ctx *hooktest.MockHookContext) { S5Before6(ctx, 1, 2, 3, 4, 5, 6) },
		} {
			ctx := hooktest.NewMockHookContext()
			before(ctx)
			if ctx.GetData() != true {
				t.Errorf("expected Data=true, got %v", ctx.GetData())
			}
			S5After0(ctx)
			S5After2(ctx, 1, 2)
		}
	})

	t.Run("S6", func(t *testing.T) {
		for _, before := range []func(*hooktest.MockHookContext){
			func(ctx *hooktest.MockHookContext) { S6Before0(ctx) },
			func(ctx *hooktest.MockHookContext) { S6Before3(ctx, 1, 2, 3) },
			func(ctx *hooktest.MockHookContext) { S6Before6(ctx, 1, 2, 3, 4, 5, 6) },
		} {
			ctx := hooktest.NewMockHookContext()
			before(ctx)
			if ctx.GetData() != true {
				t.Errorf("expected Data=true, got %v", ctx.GetData())
			}
		}
	})

	t.Run("S7", func(t *testing.T) {
		for _, before := range []func(*hooktest.MockHookContext){
			func(ctx *hooktest.MockHookContext) { S7Before0(ctx) },
			func(ctx *hooktest.MockHookContext) { S7Before3(ctx, 1, 2, 3) },
			func(ctx *hooktest.MockHookContext) { S7Before6(ctx, 1, 2, 3, 4, 5, 6) },
		} {
			ctx := hooktest.NewMockHookContext(0)
			before(ctx)
			if got := ctx.GetParam(0); got != 1 {
				t.Errorf("expected Param(0)=1, got %v", got)
			}
		}
	})
}
