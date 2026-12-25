// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hooks

import (
	"fmt"
	"reflect"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func PanicAfterSetParamBefore(ctx hook.HookContext, _ int) {
	ctx.SetParam(0, 42)
	panic("before hook panic")
}

func ReassignParamAfter(ctx hook.HookContext, _ int) {
	ctx.SetReturnVal(0, ctx.GetParam(0).(int)*10)
}

func SetResultAfter(ctx hook.HookContext, _ int, _ error) {
	ctx.SetReturnVal(0, 99)
}

func SkipSetResultBefore(ctx hook.HookContext, _ int) {
	ctx.SetSkipCall(true)
}

func SkipSetResultAfter(ctx hook.HookContext, _ int) {
	ctx.SetReturnVal(0, 5)
}

func RecurseBefore(ctx hook.HookContext, n int) {
	ctx.SetData(n * 10)
}

func RecurseAfter(ctx hook.HookContext, _ int) {
	ctx.SetReturnVal(0, ctx.GetData())
}

func setParamInlined(ctx hook.HookContext) { ctx.SetParam(0, 11) }

//go:noinline
func setParamNoinline(ctx hook.HookContext) { ctx.SetParam(0, 12) }

func HelperInlinedBefore(ctx hook.HookContext, _ int) {
	setParamInlined(ctx)
}

func HelperNoinlineBefore(ctx hook.HookContext, _ int) {
	setParamNoinline(ctx)
}

func PanicTargetAfter(ctx hook.HookContext, _ int) {
	fmt.Println("PanicTarget after hook ran")
}

func AfterOnlyNameAfter(ctx hook.HookContext, _ string) {
	ctx.SetReturnVal(0, ctx.GetPackageName()+"."+ctx.GetFuncName())
}

func GenericAfterOnlyNameAfter(ctx hook.HookContext, _ any, _ string) {
	ctx.SetReturnVal(1, ctx.GetPackageName()+"."+ctx.GetFuncName())
}

func GenericAfterOnlyMethodNameAfter(ctx hook.HookContext, _ string) {
	ctx.SetReturnVal(0, ctx.GetPackageName()+"."+ctx.GetFuncName())
}

func ConcurrentBefore(ctx hook.HookContext, n int) {
	ctx.SetParam(0, n+1)
}

func ConcurrentAfter(ctx hook.HookContext, _ int) {
	ctx.SetReturnVal(0, ctx.GetReturnVal(0).(int)*2)
}

func RetsReadyBefore(ctx hook.HookContext, _ int) {
	ctx.SetReturnVal(0, "wrong-type")
	ctx.SetData(fmt.Sprintf("%d/%v", ctx.GetReturnValCount(), ctx.GetReturnVal(0)))
}

func RetsReadyAfter(ctx hook.HookContext, _ int) {
	fmt.Printf("RetsReady: before=%s after=%d/%v\n", ctx.GetData(), ctx.GetReturnValCount(), ctx.GetReturnVal(0))
}

func PanicAfterSetResultAfter(ctx hook.HookContext, _ int) {
	ctx.SetReturnVal(0, 88)
	panic("after hook panic")
}

func ClearErrorAfter(ctx hook.HookContext, _ int, _ error) {
	ctx.SetReturnVal(1, nil)
}

func VariadicSumBefore(ctx hook.HookContext, _ int, _ ...int) {
	if nums, ok := ctx.GetParam(1).([]int); ok && len(nums) == 2 {
		ctx.SetParam(1, []int{10, 20})
	}
}

func MethodRecvBefore(ctx hook.HookContext, _ any, _ int) {
	v := reflect.New(reflect.TypeOf(ctx.GetParam(0))).Elem()
	v.FieldByName("Base").SetInt(100)
	ctx.SetParam(0, v.Interface())
}
