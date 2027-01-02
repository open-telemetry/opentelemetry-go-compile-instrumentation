// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hooks

import "go.opentelemetry.io/otelc/pkg/hook"

// helper takes the hook context from a Before hook, so the context is
// passed to another function and not only used as a method receiver.
//
//go:noinline
func helper(ctx hook.HookContext) { ctx.SetData(true) }

func S1Before0(ctx hook.HookContext) {
	ctx.SetSkipCall(false)
}

func S1Before3(ctx hook.HookContext, p0, p1, p2 int) {
	ctx.SetSkipCall(false)
}

func S1Before6(ctx hook.HookContext, p0, p1, p2, p3, p4, p5 int) {
	ctx.SetSkipCall(false)
}

// S2After0 reads param 0. S*AfterN suffixes denote result count (0 or 2), unlike hooks/hooks.go where AfterN denotes parameter count.
func S2After0(ctx hook.HookContext) {
	_ = ctx.GetParam(0)
}

func S2After2(ctx hook.HookContext, r0, r1 int) {
	_ = ctx.GetParam(0)
	ctx.SetReturnVal(0, r0)
}

func S3Before0(ctx hook.HookContext) {
	ctx.SetData(true)
	ctx.SetSkipCall(false)
}

func S3Before3(ctx hook.HookContext, p0, p1, p2 int) {
	ctx.SetData(true)
	ctx.SetSkipCall(false)
}

func S3Before6(ctx hook.HookContext, p0, p1, p2, p3, p4, p5 int) {
	ctx.SetData(true)
	ctx.SetSkipCall(false)
}

func S3After0(ctx hook.HookContext) {
	_ = ctx.GetData()
}

func S3After2(ctx hook.HookContext, r0, r1 int) {
	if ctx.GetData() != nil {
		ctx.SetReturnVal(0, r0)
	}
}

// S4Before0 sets param 0 and data. S2, S4, and S7 rely on out-of-range N0 param calls being no-ops and callers passing p0 == 1.
func S4Before0(ctx hook.HookContext) {
	ctx.SetParam(0, 1)
	ctx.SetData(true)
}

func S4Before3(ctx hook.HookContext, p0, p1, p2 int) {
	ctx.SetParam(0, 1)
	ctx.SetData(true)
}

func S4Before6(ctx hook.HookContext, p0, p1, p2, p3, p4, p5 int) {
	ctx.SetParam(0, 1)
	ctx.SetData(true)
}

func S4After0(ctx hook.HookContext) {
	_ = ctx.GetData()
}

func S4After2(ctx hook.HookContext, r0, r1 int) {
	_ = ctx.GetData()
}

func S5Before0(ctx hook.HookContext) {
	ctx.SetData(true)
}

func S5Before3(ctx hook.HookContext, p0, p1, p2 int) {
	ctx.SetData(true)
}

func S5Before6(ctx hook.HookContext, p0, p1, p2, p3, p4, p5 int) {
	ctx.SetData(true)
}

func S5After0(ctx hook.HookContext) {
	_ = ctx.GetData()
}

func S5After2(ctx hook.HookContext, r0, r1 int) {
	_ = ctx.GetData()
}

func S6Before0(ctx hook.HookContext) {
	helper(ctx)
}

func S6Before3(ctx hook.HookContext, p0, p1, p2 int) {
	helper(ctx)
}

func S6Before6(ctx hook.HookContext, p0, p1, p2, p3, p4, p5 int) {
	helper(ctx)
}

func S7Before0(ctx hook.HookContext) {
	ctx.SetParam(0, 1)
}

func S7Before3(ctx hook.HookContext, p0, p1, p2 int) {
	ctx.SetParam(0, 1)
}

func S7Before6(ctx hook.HookContext, p0, p1, p2, p3, p4, p5 int) {
	ctx.SetParam(0, 1)
}
