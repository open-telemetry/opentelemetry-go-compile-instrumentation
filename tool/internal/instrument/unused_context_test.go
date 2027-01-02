// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/rule"
)

func TestHookUsesContext(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		want         bool
	}{
		{"empty", "func hook(ctx Context) {}", false},
		{"unnamed", "func hook(Context) {}", false},
		{"blank", "func hook(_ Context) {}", false},
		{"typed argument", "func hook(ctx Context, n int) { consume(n) }", false},
		{"method", "func hook(ctx Context) { ctx.GetParam(0) }", true},
		{"method value", "func hook(ctx Context) { f := ctx.SetSkipCall; f(true) }", true},
		{"pass", "func hook(ctx Context) { consume(ctx) }", true},
		{"store", "func hook(ctx Context) { saved = ctx }", true},
		{"discard", "func hook(ctx Context) { _ = ctx }", true},
		{"closure", "func hook(ctx Context) { f := func() { consume(ctx) }; f() }", true},
		{"shadow", "func hook(ctx Context) { { ctx := 1; consume(ctx) } }", true},
		{"bodyless", "func hook(ctx Context)", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, hookUsesContext(parseFunc(t, "package test\n"+tc.source)))
		})
	}
}

func TestOmitTrampolineContext(t *testing.T) {
	before := parseFunc(t, `package test
 func before() (hookContext *Context, skip bool) {
 defer recoverHook()
 hookContext = &Context{}
 hookContext.params = []interface{}{}
 if enabled { hook(hookContext, *arg) }
 return hookContext, hookContext.skip
 }`)
	omitTrampolineContext(before, true)
	assert.Len(t, before.Body.List, 3)
	// Compare the complete remaining body, including the panic guard and typed arg.
	expected := parseFunc(t, `package test
 func before() (hookContext *Context, skip bool) {
 defer recoverHook()
 if enabled { hook(nil, *arg) }
 return nil, false
 }`)
	assert.Equal(t, expected.Body, before.Body)
	after := parseFunc(t, `package test
 func after(hookContext Context) {
 defer recoverHook()
 enabled = true
 hookContext.(*Context).returnVals = []interface{}{}
 if enabled { hook(hookContext, *result) }
 }`)
	omitTrampolineContext(after, false)
	expectedAfter := parseFunc(t, `package test
 func after(hookContext Context) {
 defer recoverHook()
 enabled = true
 if enabled { hook(nil, *result) }
 }`)
	assert.Equal(t, expectedAfter.Body, after.Body)
}

func TestOmitTrampolineContextRemovesTypedCopies(t *testing.T) {
	before := parseFunc(t, `package test
 func before(param0 *int) (hookContext *Context, skip bool) {
 hookContext = &Context{p0: *param0}
 defer func() {
 *param0 = hookContext.p0
 if err := recover(); err != nil { report(err) }
 }()
 if enabled { hook(hookContext, *param0) }
 return hookContext, hookContext.skip
 }`)
	omitTrampolineContext(before, true)
	expectedBefore := parseFunc(t, `package test
 func before(param0 *int) (hookContext *Context, skip bool) {
 defer func() {
 if err := recover(); err != nil { report(err) }
 }()
 if enabled { hook(nil, *param0) }
 return nil, false
 }`)
	assert.Equal(t, expectedBefore.Body, before.Body)

	after := parseFunc(t, `package test
 func after(hookContext Context, param0 *int, arg0 *int) {
 _otel_ctx := hookContext.(*Context)
 _otel_ctx.p0 = *param0
 _otel_ctx.r0 = *arg0
 _otel_ctx.retsReady = true
 defer func() {
 *arg0 = _otel_ctx.r0
 if err := recover(); err != nil { report(err) }
 }()
 if enabled { hook(hookContext, *arg0) }
 }`)
	omitTrampolineContext(after, false)
	expectedAfter := parseFunc(t, `package test
 func after(hookContext Context, param0 *int, arg0 *int) {
 defer func() {
 if err := recover(); err != nil { report(err) }
 }()
 if enabled { hook(nil, *arg0) }
 }`)
	assert.Equal(t, expectedAfter.Body, after.Body)
}

func TestOmitUnusedContextRemovesTypedAfterParams(t *testing.T) {
	for _, tc := range []struct {
		name, before, after string
		generic             bool
		wantParams          bool
	}{
		{name: "after only"},
		{name: "paired", before: "Before"},
		{name: "before uses context", before: "Before", wantParams: true},
		{name: "after uses context", after: "ctx.GetParam(0)", wantParams: true},
		{name: "generic", generic: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			beforeBody := ""
			if tc.name == "before uses context" {
				beforeBody = "ctx.GetParam(0)"
			}
			source := "package hooks\n" +
				"func Before(ctx Context) { " + beforeBody + " }\n" +
				"func After(ctx Context, result int) { " + tc.after + " }\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "hooks.go"), []byte(source), 0o600))
			target := "func target(a, b int) (result int) { return a + b }"
			if tc.generic {
				target = "func target[T any](a, b int) (result int) { return a + b }"
			}
			file, fn := parseFileFunc(t, "package test\n"+target)
			r := &rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{Name: "unused-after-params"},
				Func:         "target", Before: tc.before, After: "After",
				Path: "example.com/hooks", ResolvedPath: dir,
			}
			args := collectArguments(fn, r.Identity())
			results := collectReturnValues(fn, r.Identity())
			jump := &tJump{
				target: fn, rule: r, typedContext: !tc.generic,
				ifStmt: createTJumpIf(file, r, fn, args, results),
			}
			signature := "hookContext Context, result *int"
			if jump.typedContext {
				signature = "hookContext Context, a *int, b *int, result *int"
			}
			after := parseFunc(t, "package test\nfunc "+makeName(r, fn, false)+"("+signature+`) {
 defer func() { if err := recover(); err != nil { report(err) } }()
 hook(hookContext, *result)
 }`)
			after.Decs.Start.Append("//otelc:ignore")
			file.Decls = append(file.Decls, after)
			ip := newTestPhase()
			ip.target = file
			require.NoError(t, ip.omitUnusedContext(jump))
			wantCount := 2
			if tc.wantParams {
				wantCount += len(args)
			}
			assert.Len(t, after.Type.Params.List, wantCount)
			calls := 0
			dst.Inspect(jump.ifStmt, func(n dst.Node) bool {
				call, ok := n.(*dst.CallExpr)
				if !ok {
					return true
				}
				fun := call.Fun
				if index, isIndex := fun.(*dst.IndexExpr); isIndex {
					fun = index.X
				}
				if id, isIdent := fun.(*dst.Ident); isIdent && id.Name == after.Name.Name {
					calls++
					assert.Len(t, call.Args, wantCount)
					assert.Equal(t, createTrampArgs(results), call.Args[len(call.Args)-1:])
				}
				return true
			})
			assert.Equal(t, 2, calls)
			assert.Contains(t, after.Decs.Start.All(), "//otelc:ignore")
			if !tc.wantParams {
				expected := parseFunc(t, `package test
 func after(result *int) {
 defer func() { if err := recover(); err != nil { report(err) } }()
 hook(nil, *result)
 }`)
				assert.Equal(t, expected.Body, after.Body)
			}
		})
	}
}

func TestRuleUsesContextChecksEveryPlatformDefinition(t *testing.T) {
	const unused = "package hooks\n\nimport \"go.opentelemetry.io/otelc/pkg/hook\"\n\n" +
		"func Before(ctx hook.HookContext, x int) {}\n"
	const used = "package hooks\n\nimport \"go.opentelemetry.io/otelc/pkg/hook\"\n\n" +
		"func Before(ctx hook.HookContext, x int) { ctx.SetParam(0, x+1) }\n"
	tests := []struct {
		name  string
		files map[string]string
		want  bool
	}{
		{"one unused definition", map[string]string{"hooks.go": unused}, false},
		{
			"another platform uses the context",
			map[string]string{
				"a_windows.go": "//go:build windows\n\n" + unused,
				"z_linux.go":   "//go:build linux\n\n" + used,
			},
			true,
		},
		{
			"every platform leaves it unused",
			map[string]string{
				"a_windows.go": "//go:build windows\n\n" + unused,
				"z_linux.go":   "//go:build linux\n\n" + unused,
			},
			false,
		},
		{"hook not found", map[string]string{"other.go": "package hooks\n"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, src := range tt.files {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600))
			}
			ip := newTestPhase()
			r := &rule.InstFuncRule{Before: "Before", Path: "example.com/hooks", ResolvedPath: dir}
			got, err := ip.ruleUsesContext(r)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
