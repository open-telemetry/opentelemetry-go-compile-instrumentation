// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"errors"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
)

func TestGetHookFuncCachesParsedFile(t *testing.T) {
	dir := t.TempDir()
	hookFile := filepath.Join(dir, "hook.go")
	// Two hook functions in one file, as a real instrumentation package
	// typically has many rules sharing one hook file.
	require.NoError(t, os.WriteFile(
		hookFile,
		[]byte("package hook\n\nfunc beforeA() {}\nfunc beforeB() {}\n"),
		0o600,
	))

	ip := &instrumentPhase{}
	ruleA := &rule.InstFuncRule{Before: "beforeA", ResolvedPath: dir}
	first, err := ip.getHookFunc(ruleA, true)
	require.NoError(t, err)
	require.NotNil(t, first)

	// Corrupt the file so a real re-parse would fail; a second lookup for a
	// *different* rule sharing the same file only succeeds if it reuses the
	// cached parse instead of re-reading and re-parsing hook.go.
	require.NoError(t, os.WriteFile(hookFile, []byte("not valid go"), 0o600))

	ruleB := &rule.InstFuncRule{Before: "beforeB", ResolvedPath: dir}
	second, err := ip.getHookFunc(ruleB, true)
	require.NoError(t, err)
	assert.Equal(t, "beforeB", second.Name.Name)
}

func TestGetHookFuncPropagatesParseError(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "hook.go"),
		[]byte("not valid go"),
		0o600,
	))

	ip := &instrumentPhase{}
	r := &rule.InstFuncRule{Before: "beforeA", ResolvedPath: dir}
	_, err := ip.getHookFunc(r, true)
	require.Error(t, err)
}

// writeHookFiles writes each name -> content pair under dir, creating
// subdirectories as needed.
func writeHookFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
}

func TestFindHookFileOnlyReadsPackageDir(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
	}{
		{
			// A nested v2 package declares a hook of the same name with another
			// signature, and its directory sorts before the real hook file.
			name: "nested package",
			files: map[string]string{
				"zz_hook.go": "package hook\n\nfunc BeforeA(n int) {}\n",
				"v2/hook.go": "package hook\n\nfunc BeforeA(s string) {}\n",
				"v2/go.mod":  "module example.com/hook/v2\n",
			},
		},
		{
			// A fixture under testdata is not part of the package and does not
			// parse.
			name: "testdata",
			files: map[string]string{
				"zz_hook.go":         "package hook\n\nfunc BeforeA(n int) {}\n",
				"testdata/broken.go": "not valid go",
			},
		},
		{
			// The go command never builds a test file or a file starting with
			// "_" into the package.
			name: "ignored files",
			files: map[string]string{
				"hook_test.go": "package hook_test\n\nfunc BeforeA(s string) {}\n",
				"_hook.go":     "package hook\n\nfunc BeforeA(s string) {}\n",
				"zz_hook.go":   "package hook\n\nfunc BeforeA(n int) {}\n",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeHookFiles(t, dir, tt.files)

			ip := &instrumentPhase{}
			r := &rule.InstFuncRule{Before: "BeforeA", ResolvedPath: dir}
			file, decl, err := ip.findHookFile(r, r.Before)
			require.NoError(t, err)
			require.NotNil(t, decl)
			assert.Equal(t, filepath.Join(dir, "zz_hook.go"), file)
		})
	}

	t.Run("missing directory", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing")
		ip := &instrumentPhase{}
		r := &rule.InstFuncRule{Before: "BeforeA", ResolvedPath: missing}
		_, _, err := ip.findHookFile(r, r.Before)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "reading hook directory")
	})
}

func TestGetHookFuncFindsHooksInSeparateFiles(t *testing.T) {
	dir := t.TempDir()
	writeHookFiles(t, dir, map[string]string{
		"after.go":  "package hook\n\nfunc AfterA(err error) {}\n",
		"before.go": "package hook\n\nfunc BeforeA(n int) {}\n",
	})

	ip := &instrumentPhase{}
	r := &rule.InstFuncRule{Before: "BeforeA", After: "AfterA", ResolvedPath: dir}

	before, err := ip.getHookFunc(r, true)
	require.NoError(t, err)
	assert.Equal(t, "BeforeA", before.Name.Name)

	after, err := ip.getHookFunc(r, false)
	require.NoError(t, err)
	assert.Equal(t, "AfterA", after.Name.Name)
}

func TestGetHookFuncReportsMissingHook(t *testing.T) {
	dir := t.TempDir()
	writeHookFiles(t, dir, map[string]string{
		"hook.go": "package hook\n\nfunc BeforeA(n int) {}\n",
	})

	ip := &instrumentPhase{}
	r := &rule.InstFuncRule{Func: "Target", Before: "BeforeA", After: "AfterA", ResolvedPath: dir}

	_, err := ip.getHookFunc(r, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no hook AfterA found for Target")
}

func TestMaterializeTemplateClonesIndependently(t *testing.T) {
	ip1 := &instrumentPhase{target: &dst.File{}}
	require.NoError(t, ip1.materializeTemplate())

	ip2 := &instrumentPhase{target: &dst.File{}}
	require.NoError(t, ip2.materializeTemplate())

	// Mutate ip1's hook context type name, as implementHookContext does per
	// instrumented function, and confirm ip2's independently-cloned copy is
	// unaffected by it.
	typeSpec1 := ip1.hookCtxDecl.Specs[0].(*dst.TypeSpec) //nolint:forcetypeassert // test
	originalName := typeSpec1.Name.Name
	typeSpec1.Name.Name += "Suffix"

	typeSpec2 := ip2.hookCtxDecl.Specs[0].(*dst.TypeSpec) //nolint:forcetypeassert // test
	assert.Equal(t, originalName, typeSpec2.Name.Name)
}

func TestBaseTypeName(t *testing.T) {
	tests := []struct {
		name     string
		typeSrc  string
		expected string
	}{
		{
			name:     "simple ident",
			typeSrc:  "int",
			expected: "int",
		},
		{
			name:     "pointer type",
			typeSrc:  "*string",
			expected: "*string",
		},
		{
			name:     "double pointer",
			typeSrc:  "**float64",
			expected: "**float64",
		},
		{
			name:     "package qualified type",
			typeSrc:  "pkg.Type",
			expected: "Type",
		},
		{
			name:     "pointer to package qualified type",
			typeSrc:  "*pkg.Type",
			expected: "*Type",
		},
		{
			name:     "interface type",
			typeSrc:  "interface{}",
			expected: "interface{}",
		},
		{
			name:     "non-empty interface type",
			typeSrc:  "interface{ Read(p []byte) (n int, err error) }",
			expected: "interface{Read([]byte) (int, error)}",
		},
		{
			name:     "interface type with embedded interface",
			typeSrc:  "interface{ pkg.Reader }",
			expected: "interface{Reader}",
		},
		{
			name:     "empty struct type",
			typeSrc:  "struct{}",
			expected: "struct{}",
		},
		{
			name:     "non-empty struct type",
			typeSrc:  "struct{ Name string }",
			expected: "struct{Name string}",
		},
		{
			name:     "struct type with embedded field",
			typeSrc:  "struct{ pkg.Base }",
			expected: "struct{Base}",
		},
		{
			name:     "fixed-size array type with literal length",
			typeSrc:  "[5]int",
			expected: "[5]int",
		},
		{
			name:     "fixed-size array type with named length",
			typeSrc:  "[N]int",
			expected: "[N]int",
		},
		{
			name:     "func type with no params or results",
			typeSrc:  "func()",
			expected: "func()",
		},
		{
			name:     "func type with unnamed params and multiple results",
			typeSrc:  "func(int, string) (bool, error)",
			expected: "func(int, string) (bool, error)",
		},
		{
			name:     "func type with a single result",
			typeSrc:  "func(int) string",
			expected: "func(int) string",
		},
		{
			name:     "generic type with one type argument",
			typeSrc:  "Foo[int]",
			expected: "Foo[int]",
		},
		{
			name:     "generic type with multiple type arguments",
			typeSrc:  "Foo[int, string]",
			expected: "Foo[int, string]",
		},
		{
			name:     "array type",
			typeSrc:  "[]int",
			expected: "[]int",
		},
		{
			name:     "nested array type",
			typeSrc:  "[][]string",
			expected: "[][]string",
		},
		{
			name:     "array of pointer type",
			typeSrc:  "[]*int",
			expected: "[]*int",
		},
		{
			name:     "array of package qualified type",
			typeSrc:  "[]pkg.Type",
			expected: "[]Type",
		},
		{
			name:     "ellipsis type",
			typeSrc:  "...int",
			expected: "...int",
		},
		{
			name:     "ellipsis of pointer type",
			typeSrc:  "...*string",
			expected: "...*string",
		},
		{
			name:     "ellipsis of package qualified type",
			typeSrc:  "...pkg.Type",
			expected: "...Type",
		},
		{
			name:     "map type",
			typeSrc:  "map[string]int",
			expected: "map[string]int",
		},
		{
			name:     "map of package qualified types",
			typeSrc:  "map[pkg.Key]*pkg.Val",
			expected: "map[Key]*Val",
		},
		{
			name:     "channel type",
			typeSrc:  "chan bool",
			expected: "chan bool",
		},
		{
			name:     "receive channel type",
			typeSrc:  "<-chan int",
			expected: "<-chan int",
		},
		{
			name:     "send channel type",
			typeSrc:  "chan<- string",
			expected: "chan<- string",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Parse a function with the type as a parameter
			src := "package main\nfunc f(p " + tt.typeSrc + ") {}"
			parser := ast.NewAstParser()
			file, err := parser.ParseSource(src)
			require.NoError(t, err)

			funcDecl, ok := file.Decls[0].(*dst.FuncDecl)
			require.True(t, ok)
			require.NotNil(t, funcDecl.Type.Params)
			require.Len(t, funcDecl.Type.Params.List, 1)

			typeExpr := funcDecl.Type.Params.List[0].Type
			result := baseTypeName(typeExpr)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestBaseTypeName_NilExpr(t *testing.T) {
	assert.Empty(t, baseTypeName(nil))
}

func TestCheckHookDecl(t *testing.T) {
	tests := []struct {
		name        string
		trampSrc    string
		hookSrc     string
		before      bool
		expectError bool
		errorMsg    string
	}{
		{
			name: "valid before hook - pointer types match value types",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *string, param1 *int) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, p1 string, p2 int) {}`,
			before: true,
		},
		{
			name: "valid before hook - slice and variadic compatibility",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *[]string, param1 *[]int) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, p1 []string, p2 ...int) {}`,
			before: true,
		},
		{
			name: "valid before hook - map and chan types",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *map[string]int, param1 *chan bool) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, p1 map[string]int, p2 chan bool) {}`,
			before: true,
		},
		{
			name: "valid before hook - any/interface{} wildcard",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *string) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, p1 any) {}`,
			before: true,
		},
		{
			name: "valid before hook - slice of any matching variadic interface{}",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *[]any) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, p1 ...interface{}) {}`,
			before: true,
		},
		{
			name: "valid before hook - slice of concrete type matching variadic interface{}",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *[]SpanEndOption) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, p1 ...interface{}) {}`,
			before: true,
		},
		{
			name: "valid after hook - pointer types match value types",
			trampSrc: `
package main
func OtelAfterTrampoline(hookContext *HookContext, ret0 *float32, ret1 *error) {}`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx hook.HookContext, r1 float32, r2 error) {}`,
			before: false,
		},
		{
			name: "invalid - before hook first param is not HookContext",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *string) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
func H1Before(notCtx int, p1 string) {}`,
			before:      true,
			expectError: true,
			errorMsg:    "hook func first param must be HookContext, got int",
		},
		{
			name: "invalid - after hook param count mismatch",
			trampSrc: `
package main
func OtelAfterTrampoline(hookContext *HookContext, ret0 *string) {}`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx hook.HookContext) {}`,
			before:      false,
			expectError: true,
			errorMsg:    "expected 2 params, got 1",
		},
		{
			name: "invalid - after hook type mismatch",
			trampSrc: `
package main
func OtelAfterTrampoline(hookContext *HookContext, ret0 *string) {}`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx hook.HookContext, r1 int) {}`,
			before:      false,
			expectError: true,
			errorMsg:    "type mismatch, expected string, got int",
		},
		{
			name: "invalid - missing HookContext in hook",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *string) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
func H1Before(p1 string) {}`,
			before:      true,
			expectError: true,
			errorMsg:    "expected 2 params, got 1",
		},
		{
			name: "invalid - type mismatch basic",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *string, param1 *int) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, p1 string, p2 string) {}`,
			before:      true,
			expectError: true,
			errorMsg:    "type mismatch, expected int, got string",
		},
		{
			name: "invalid - scalar vs slice mismatch",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *string) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, p1 []string) {}`,
			before:      true,
			expectError: true,
			errorMsg:    "type mismatch, expected string, got []string",
		},
		{
			name: "invalid - map vs chan mismatch",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *map[string]int) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, p1 chan bool) {}`,
			before:      true,
			expectError: true,
			errorMsg:    "type mismatch, expected map[string]int, got chan bool",
		},
		{
			name: "invalid - slice element type mismatch",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *[]string) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, p1 []int) {}`,
			before:      true,
			expectError: true,
			errorMsg:    "type mismatch, expected []string, got []int",
		},
		{
			name: "valid before hook - pointer parameters keep their pointer",
			trampSrc: `
package main
func OtelBeforeTrampoline(recv0 **Client, param0 **http.Request, param1 *[]*Span) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, c *http.Client, r *http.Request, s []*trace.Span) {}`,
			before: true,
		},
		{
			// The hook is linked to a declaration typed after the target, so a
			// hook taking int for a *int parameter would read the pointer bits.
			name: "invalid - before hook drops a pointer",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 **int) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, p1 int) {}`,
			before:      true,
			expectError: true,
			errorMsg:    "type mismatch, expected *int, got int",
		},
		{
			name: "invalid - before hook adds a pointer",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *http.Request) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, r *http.Request) {}`,
			before:      true,
			expectError: true,
			errorMsg:    "type mismatch, expected Request, got *Request",
		},
		{
			name: "invalid - before hook takes a pointer to HookContext",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *string) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx *hook.HookContext, p1 string) {}`,
			before:      true,
			expectError: true,
			errorMsg:    "hook func first param must be HookContext, got *HookContext",
		},
		{
			name: "valid after hook - generated HookContext parameter and pointer result",
			trampSrc: `
package main
func OtelAfterTrampoline(hookContext HookContext, arg0 **Conn, arg1 *error) {}`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx hook.HookContext, c *net.Conn, err error) {}`,
			before: false,
		},
		{
			name: "invalid - after hook drops a pointer inside a slice",
			trampSrc: `
package main
func OtelAfterTrampoline(hookContext HookContext, arg0 *[]*Row) {}`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx hook.HookContext, rows []Row) {}`,
			before:      false,
			expectError: true,
			errorMsg:    "type mismatch, expected []*Row, got []Row",
		},
		{
			name: "invalid - after hook takes a pointer to HookContext (OtelHookContext trampoline)",
			trampSrc: `
package main
func OtelAfterTrampoline(hookContext OtelHookContext, arg0 *string) {}`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx *hook.HookContext, s string) {}`,
			before:      false,
			expectError: true,
			errorMsg:    "type mismatch, expected HookContext, got *HookContext",
		},
		{
			name: "invalid - after hook takes a pointer to HookContext (HookContext trampoline)",
			trampSrc: `
package main
func OtelAfterTrampoline(hookContext HookContext, arg0 *string) {}`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx *hook.HookContext, s string) {}`,
			before:      false,
			expectError: true,
			errorMsg:    "type mismatch, expected HookContext, got *HookContext",
		},
		{
			// Regression: baseTypeName used to normalize every non-empty
			// interface to the literal placeholder "interface{...}", so
			// structurally distinct interfaces collided and falsely matched.
			name: "invalid - distinct anonymous interfaces don't collide",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *interface{ Read(p []byte) (n int, err error) }) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, p1 interface{ Write(p []byte) (n int, err error) }) {}`,
			before:      true,
			expectError: true,
			errorMsg:    "type mismatch",
		},
		{
			name: "valid before hook - matching anonymous interfaces",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *interface{ Read(p []byte) (n int, err error) }) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, p1 interface{ Read(p []byte) (n int, err error) }) {}`,
			before: true,
		},
		{
			// Same class of bug as the anonymous interface case above, but for
			// anonymous struct types.
			name: "invalid - distinct anonymous structs don't collide",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *struct{ Name string }) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, p1 struct{ Age int }) {}`,
			before:      true,
			expectError: true,
			errorMsg:    "type mismatch",
		},
		{
			name: "invalid - before hook []any for concrete slice without targetParams",
			trampSrc: `
package main
func OtelBeforeTrampoline(param0 *[]string) (hookContext *HookContext, skipCall bool) { return nil, false }`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, p1 []any) {}`,
			before:      true,
			expectError: true,
			errorMsg:    "use any instead of []any",
		},
		{
			name: "invalid - after hook []any for concrete slice",
			trampSrc: `
package main
func OtelAfterTrampoline(hookContext HookContext, arg0 *[]string) {}`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx hook.HookContext, p1 []any) {}`,
			before:      false,
			expectError: true,
			errorMsg:    "use any instead of []any",
		},
		{
			name: "invalid - after hook ...any for concrete slice",
			trampSrc: `
package main
func OtelAfterTrampoline(hookContext HookContext, arg0 *[]string) {}`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx hook.HookContext, p1 ...any) {}`,
			before:      false,
			expectError: true,
			errorMsg:    "use any instead of ...any",
		},
		{
			name: "valid - after hook []any for slice of any",
			trampSrc: `
package main
func OtelAfterTrampoline(hookContext HookContext, arg0 *[]any) {}`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx hook.HookContext, p1 []any) {}`,
			before: false,
		},
		{
			name: "valid - after hook ...any for slice of any",
			trampSrc: `
package main
func OtelAfterTrampoline(hookContext HookContext, arg0 *[]any) {}`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx hook.HookContext, p1 ...any) {}`,
			before: false,
		},
		{
			name: "valid - after hook plain any for concrete slice",
			trampSrc: `
package main
func OtelAfterTrampoline(hookContext HookContext, arg0 *[]string) {}`,
			hookSrc: `
package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx hook.HookContext, p1 any) {}`,
			before: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			trampFunc := parseFunc(t, tt.trampSrc)
			hookFunc := parseFunc(t, tt.hookSrc)

			ip := &instrumentPhase{}
			if tt.before {
				ip.beforeTrampFunc = trampFunc
			} else {
				ip.afterTrampFunc = trampFunc
			}

			err := ip.checkHookDecl(hookFunc, nil, tt.before)

			if tt.expectError {
				require.Error(t, err)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg)
				}
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestCheckHookDeclVariadicAny covers the variadic forms accepted and rejected
// for issue #1601: ...any must work for a variadic whose element type the hook
// cannot name, while plain any must be rejected for a variadic of a concrete
// type (a type-parameter variadic receives the whole slice instead). An
// any-element slice and an any-element variadic are interchangeable.
func TestCheckHookDeclVariadicAny(t *testing.T) {
	tests := []struct {
		name      string
		targetSrc string
		hookSrc   string
		errorMsg  string
	}{
		{
			name: "valid - ...any for variadic of unnameable element type",
			targetSrc: `package main
type options struct{ name string }
func New(id int, opts ...func(*options)) string { return "" }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, id int, opts ...any) {}`,
		},
		{
			name: "valid - ...any for variadic of a type parameter",
			targetSrc: `package main
func New[T any](id int, opts ...T) string { return "" }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, id int, opts ...any) {}`,
		},
		{
			name: "valid - plain any for variadic of a type parameter",
			targetSrc: `package main
func New[T any](id int, opts ...T) string { return "" }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, id int, opts any) {}`,
		},
		{
			name: "valid - []any for variadic of any",
			targetSrc: `package main
func New(id int, opts ...any) string { return "" }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, id int, opts []any) {}`,
		},
		{
			name: "valid - ...any for non-variadic slice of any",
			targetSrc: `package main
func New(id int, opts []any) string { return "" }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, id int, opts ...any) {}`,
		},
		{
			name: "invalid - plain any for variadic",
			targetSrc: `package main
func New(id int, opts ...string) string { return "" }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, id int, opts any) {}`,
			errorMsg: "use ...any instead of any",
		},
		{
			name: "invalid - plain any for variadic of any",
			targetSrc: `package main
func New(id int, opts ...any) string { return "" }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, id int, opts any) {}`,
			errorMsg: "use ...any instead of any",
		},
		{
			name: "invalid - []any for variadic",
			targetSrc: `package main
func New(id int, opts ...string) string { return "" }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, id int, opts []any) {}`,
			errorMsg: "use ...any instead of []any",
		},
		{
			name: "invalid - ...any for non-variadic slice",
			targetSrc: `package main
func New(id int, opts []string) string { return "" }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, id int, opts ...any) {}`,
			errorMsg: "use any instead of ...any",
		},
		{
			name: "invalid - []any for non-variadic slice",
			targetSrc: `package main
func New(id int, opts []string) string { return "" }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, id int, opts []any) {}`,
			errorMsg: "use any instead of []any",
		},
		{
			name: "invalid - []any for non-variadic slice of unnameable func type",
			targetSrc: `package main
type options struct{ name string }
func New(id int, opts []func(*options)) string { return "" }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, id int, opts []any) {}`,
			errorMsg: "use any instead of []any",
		},
		{
			name: "invalid - []any for non-variadic generic slice",
			targetSrc: `package main
func New[T any](id int, opts []T) string { return "" }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, id int, opts []any) {}`,
			errorMsg: "use any instead of []any",
		},
		{
			name: "valid - plain any for non-variadic slice of unnameable func type",
			targetSrc: `package main
type options struct{ name string }
func New(id int, opts []func(*options)) string { return "" }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, id int, opts any) {}`,
		},
		{
			name: "invalid - scalar vs []any reports type mismatch",
			targetSrc: `package main
func New(id int, name string) string { return "" }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1Before(ctx hook.HookContext, id int, name []any) {}`,
			errorMsg: "type mismatch, expected string, got []interface{}",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			targetFunc := parseFunc(t, tt.targetSrc)
			hookFunc := parseFunc(t, tt.hookSrc)

			ip := &instrumentPhase{targetFunc: targetFunc}
			ip.beforeTrampFunc = &dst.FuncDecl{
				Name: ast.Ident("OtelBeforeTrampoline"),
				Type: &dst.FuncType{},
			}
			ip.buildTrampSignature(true)

			err := ip.checkHookDecl(hookFunc, findTargetParamType(targetFunc), true)
			if tt.errorMsg == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.errorMsg)
		})
	}
}

func TestCheckAfterHookSliceAny(t *testing.T) {
	tests := []struct {
		name      string
		targetSrc string
		hookSrc   string
		errorMsg  string
	}{
		{
			name: "invalid - []any for concrete slice result",
			targetSrc: `package main
type options struct{ name string }
func Build() []func(*options) { return nil }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx hook.HookContext, opts []any) {}`,
			errorMsg: "use any instead of []any",
		},
		{
			name: "invalid - ...any for concrete slice result",
			targetSrc: `package main
func Build() []int { return nil }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx hook.HookContext, nums ...any) {}`,
			errorMsg: "use any instead of ...any",
		},
		{
			name: "invalid - []any for generic slice result",
			targetSrc: `package main
func Build[T any]() []T { return nil }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx hook.HookContext, items []any) {}`,
			errorMsg: "use any instead of []any",
		},
		{
			name: "valid - plain any for concrete slice result",
			targetSrc: `package main
type options struct{ name string }
func Build() []func(*options) { return nil }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx hook.HookContext, opts any) {}`,
		},
		{
			name: "valid - []any for []any result",
			targetSrc: `package main
func Build() []any { return nil }`,
			hookSrc: `package testdata
import "go.opentelemetry.io/otelc/pkg/hook"
func H1After(ctx hook.HookContext, items []any) {}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			targetFunc := parseFunc(t, tt.targetSrc)
			hookFunc := parseFunc(t, tt.hookSrc)

			ip := &instrumentPhase{targetFunc: targetFunc}
			ip.afterTrampFunc = &dst.FuncDecl{
				Name: ast.Ident("OtelAfterTrampoline"),
				Type: &dst.FuncType{},
			}
			ip.buildTrampSignature(false)

			err := ip.checkHookDecl(hookFunc, nil, false)
			if tt.errorMsg == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.errorMsg)
		})
	}
}

func TestNeedsAnySliceConversion(t *testing.T) {
	tests := []struct {
		name       string
		targetType string
		hookType   string
		want       bool
	}{
		{name: "concrete variadic and ...any", targetType: "...func(*options)", hookType: "...any", want: true},
		{
			name:       "concrete variadic and ...interface{}",
			targetType: "...func(*options)",
			hookType:   "...interface{}",
			want:       true,
		},
		{name: "any variadic and ...any", targetType: "...any", hookType: "...any", want: false},
		{name: "exact variadic", targetType: "...string", hookType: "...string", want: false},
		{name: "non-variadic target", targetType: "[]string", hookType: "...any", want: false},
		{name: "non-variadic hook", targetType: "...string", hookType: "[]any", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			targetType := parseType(t, tt.targetType)
			hookType := parseType(t, tt.hookType)
			assert.Equal(t, tt.want, needsAnySliceConversion(targetType, hookType))
		})
	}
}

// parseType parses a standalone type expression by wrapping it in a parameter.
func parseType(t *testing.T, typeSrc string) dst.Expr {
	t.Helper()
	field := parseFunc(t, "package main\nfunc F(p "+typeSrc+") {}").Type.Params.List[0]
	return field.Type
}

// genHookContext mirrors the HookContextImpl the trampoline generates for a
// concrete *int param and *error return (see setValue/getValue): Set writes
// through the stored pointer, using the zero value when val is nil. The real
// type is synthesized per target function and can't be imported, so we stand it
// in here to run the nil path that the golden suite only compiles, never runs.
type genHookContext struct {
	params     []any
	returnVals []any
}

func (c *genHookContext) SetParam(idx int, val any) {
	if idx == 0 {
		if val == nil {
			*c.params[0].(*int) = 0
		} else {
			*c.params[0].(*int) = val.(int)
		}
	}
}

func (c *genHookContext) GetParam(idx int) any {
	if idx == 0 {
		return *c.params[0].(*int)
	}
	return nil
}

func (c *genHookContext) SetReturnVal(idx int, val any) {
	if idx == 0 {
		if val == nil {
			*c.returnVals[0].(*error) = nil
		} else {
			*c.returnVals[0].(*error) = val.(error)
		}
	}
}

func (c *genHookContext) GetReturnVal(idx int) any {
	if idx == 0 {
		return *c.returnVals[0].(*error)
	}
	return nil
}

// TestHookContextSetNilWritesZeroValue is the runtime guard for #726: before the
// fix, Set*(idx, nil) replaced the slot with nil, so the next Get* panicked on
// the type assertion and the underlying value never changed. A nil val must now
// write the concrete type's zero value through the stored pointer.
func TestHookContextSetNilWritesZeroValue(t *testing.T) {
	param := 42
	retVal := errors.New("boom")
	c := &genHookContext{
		params:     []any{&param},
		returnVals: []any{&retVal},
	}

	require.NotPanics(t, func() { c.SetParam(0, nil) })
	assert.Equal(t, 0, c.GetParam(0))
	assert.Equal(t, 0, param) // written through the pointer, not just the slot

	require.NotPanics(t, func() { c.SetReturnVal(0, nil) })
	assert.Nil(t, c.GetReturnVal(0))
	require.NoError(t, retVal) // the error itself was zeroed to nil

	c.SetParam(0, 7)
	assert.Equal(t, 7, c.GetParam(0))
}

func TestImplTemplate_ParseAndMaterialize(t *testing.T) {
	p := ast.NewAstParser()
	astRoot, err := p.ParseSource(templateImpl)
	require.NoError(t, err)
	require.NotNil(t, astRoot)

	// Verify that GetKeyData, SetKeyData, and HasKeyData methods are present in templateImpl
	foundGetKeyData := false
	foundSetKeyData := false
	foundHasKeyData := false

	for _, decl := range astRoot.Decls {
		if funcDecl, ok := decl.(*dst.FuncDecl); ok {
			switch funcDecl.Name.Name {
			case "GetKeyData":
				foundGetKeyData = true
			case "SetKeyData":
				foundSetKeyData = true
			case "HasKeyData":
				foundHasKeyData = true
			}
		}
	}

	require.True(t, foundGetKeyData, "GetKeyData must be present in impl.tmpl")
	require.True(t, foundSetKeyData, "SetKeyData must be present in impl.tmpl")
	require.True(t, foundHasKeyData, "HasKeyData must be present in impl.tmpl")
}

// typeParamsT builds a type-parameter list with a single parameter named "T".
func typeParamsT() *dst.FieldList {
	return &dst.FieldList{
		List: []*dst.Field{{Names: []*dst.Ident{dst.NewIdent("T")}}},
	}
}

func TestIsTypeParameter(t *testing.T) {
	tp := typeParamsT()
	assert.True(t, isTypeParameter(dst.NewIdent("T"), tp))
	assert.False(t, isTypeParameter(dst.NewIdent("string"), tp))
	assert.False(t, isTypeParameter(dst.NewIdent("T"), nil))
	// Non-identifier expressions are never type parameters.
	assert.False(t, isTypeParameter(&dst.StarExpr{X: dst.NewIdent("T")}, tp))
}

func TestContainsTypeParameter(t *testing.T) {
	tp := typeParamsT()

	// Real nested cases must work
	assert.True(t, containsTypeParameter(dst.NewIdent("T"), tp))
	assert.True(t, containsTypeParameter(&dst.StarExpr{X: dst.NewIdent("T")}, tp))
	assert.True(t, containsTypeParameter(&dst.ArrayType{Elt: dst.NewIdent("T")}, tp))
	assert.True(t, containsTypeParameter(&dst.MapType{Key: dst.NewIdent("string"), Value: dst.NewIdent("T")}, tp))

	// Generic index expressions
	assert.True(t, containsTypeParameter(&dst.IndexExpr{X: dst.NewIdent("Container"), Index: dst.NewIdent("T")}, tp))
	assert.False(t, containsTypeParameter(&dst.IndexExpr{X: dst.NewIdent("Container"), Index: dst.NewIdent("int")}, tp))
	assert.True(t, containsTypeParameter(
		&dst.IndexListExpr{X: dst.NewIdent("Container"), Indices: []dst.Expr{dst.NewIdent("T"), dst.NewIdent("U")}},
		tp,
	))
	assert.False(t, containsTypeParameter(
		&dst.IndexListExpr{
			X:       dst.NewIdent("Container"),
			Indices: []dst.Expr{dst.NewIdent("int"), dst.NewIdent("string")},
		},
		tp,
	))

	// Non-matching identifiers
	assert.False(t, containsTypeParameter(dst.NewIdent("string"), tp))
	assert.False(t, containsTypeParameter(dst.NewIdent("T"), nil))

	// False-positive risks must return false
	assert.False(
		t,
		containsTypeParameter(
			&dst.SelectorExpr{
				X:   dst.NewIdent("pkg"),
				Sel: dst.NewIdent("T"),
			}, tp,
		),
		"selector name pkg.T should not match",
	)

	funcType := &dst.FuncType{
		Params: &dst.FieldList{List: []*dst.Field{
			{Names: []*dst.Ident{dst.NewIdent("T")}, Type: dst.NewIdent("int")},
		}},
	}
	assert.False(t, containsTypeParameter(funcType, tp), "parameter named T should not match")

	// Anonymous composite types containing type parameters
	assert.True(
		t,
		containsTypeParameter(&dst.ParenExpr{X: dst.NewIdent("T")}, tp),
		"parenthesized type (T) should match",
	)

	structType := &dst.StructType{
		Fields: &dst.FieldList{List: []*dst.Field{
			{Names: []*dst.Ident{dst.NewIdent("X")}, Type: dst.NewIdent("T")},
		}},
	}
	assert.True(t, containsTypeParameter(structType, tp), "struct{ X T } should match")

	interfaceType := &dst.InterfaceType{
		Methods: &dst.FieldList{List: []*dst.Field{
			{Names: []*dst.Ident{dst.NewIdent("M")}, Type: &dst.FuncType{
				Params: &dst.FieldList{List: []*dst.Field{
					{Type: dst.NewIdent("T")},
				}},
			}},
		}},
	}
	assert.True(t, containsTypeParameter(interfaceType, tp), "interface{ M(T) } should match")
}

func TestReplaceTypeParamsWithAny(t *testing.T) {
	tp := typeParamsT()

	t.Run("bare type parameter becomes interface{}", func(t *testing.T) {
		got := replaceTypeParamsWithAny(dst.NewIdent("T"), tp)
		assert.IsType(t, &dst.InterfaceType{}, got)
	})

	t.Run("pointer to type parameter becomes interface{}", func(t *testing.T) {
		got := replaceTypeParamsWithAny(&dst.StarExpr{X: dst.NewIdent("T")}, tp)
		assert.IsType(t, &dst.InterfaceType{}, got)
	})

	t.Run("slice of type parameter becomes interface{}", func(t *testing.T) {
		got := replaceTypeParamsWithAny(&dst.ArrayType{Elt: dst.NewIdent("T")}, tp)
		assert.IsType(t, &dst.InterfaceType{}, got)
	})

	t.Run("map with type parameter key and value becomes interface{}", func(t *testing.T) {
		got := replaceTypeParamsWithAny(&dst.MapType{Key: dst.NewIdent("T"), Value: dst.NewIdent("T")}, tp)
		assert.IsType(t, &dst.InterfaceType{}, got)
	})

	t.Run("channel of type parameter becomes interface{}", func(t *testing.T) {
		got := replaceTypeParamsWithAny(&dst.ChanType{Dir: dst.SEND, Value: dst.NewIdent("T")}, tp)
		assert.IsType(t, &dst.InterfaceType{}, got)
	})

	t.Run("generic index expression becomes interface{}", func(t *testing.T) {
		got := replaceTypeParamsWithAny(&dst.IndexExpr{X: dst.NewIdent("GenStruct"), Index: dst.NewIdent("T")}, tp)
		assert.IsType(t, &dst.InterfaceType{}, got)
	})

	t.Run("generic index list expression becomes interface{}", func(t *testing.T) {
		got := replaceTypeParamsWithAny(
			&dst.IndexListExpr{X: dst.NewIdent("GenStruct"), Indices: []dst.Expr{dst.NewIdent("T"), dst.NewIdent("U")}},
			tp,
		)
		assert.IsType(t, &dst.InterfaceType{}, got)
	})

	t.Run("variadic type parameter becomes interface{}", func(t *testing.T) {
		got := replaceTypeParamsWithAny(&dst.Ellipsis{Elt: dst.NewIdent("T")}, tp)
		assert.IsType(t, &dst.InterfaceType{}, got)
	})

	t.Run("func type with type parameter becomes interface{}", func(t *testing.T) {
		fn := &dst.FuncType{
			Params: &dst.FieldList{List: []*dst.Field{
				{Names: []*dst.Ident{dst.NewIdent("x")}, Type: dst.NewIdent("T")},
			}},
			Results: &dst.FieldList{List: []*dst.Field{
				{Type: dst.NewIdent("T")},
			}},
		}
		got := replaceTypeParamsWithAny(fn, tp)
		assert.IsType(t, &dst.InterfaceType{}, got)
	})

	t.Run("non-type-param identifier is returned unchanged", func(t *testing.T) {
		in := dst.NewIdent("string")
		got := replaceTypeParamsWithAny(in, tp)
		assert.Same(t, in, got)
	})

	t.Run("selector expression is returned unchanged", func(t *testing.T) {
		in := &dst.SelectorExpr{X: dst.NewIdent("pkg"), Sel: dst.NewIdent("Type")}
		got := replaceTypeParamsWithAny(in, tp)
		assert.Same(t, in, got)
	})
}

func TestReferencesTypeParameter(t *testing.T) {
	tp := typeParamsT()

	assert.True(t, referencesTypeParameter(dst.NewIdent("T"), tp), "bare type parameter")
	assert.True(t, referencesTypeParameter(&dst.StarExpr{X: dst.NewIdent("T")}, tp), "pointer to type parameter")
	assert.True(t, referencesTypeParameter(&dst.ArrayType{Elt: dst.NewIdent("T")}, tp), "slice of type parameter")
	assert.True(t, referencesTypeParameter(
		&dst.IndexExpr{X: dst.NewIdent("GenStruct"), Index: dst.NewIdent("T")}, tp),
		"generic-instantiated type")

	assert.False(t, referencesTypeParameter(dst.NewIdent("string"), tp), "unrelated concrete type")
	assert.False(t, referencesTypeParameter(&dst.ArrayType{Elt: dst.NewIdent("string")}, tp), "slice of concrete type")
	assert.False(t, referencesTypeParameter(dst.NewIdent("T"), nil), "nil typeParams")
	assert.False(t, referencesTypeParameter(nil, tp), "nil type expression")

	// In func(T int), T names a parameter rather than its type.
	funcTypeWithCollidingParamName := &dst.FuncType{
		Params: &dst.FieldList{List: []*dst.Field{
			{Names: []*dst.Ident{dst.NewIdent("T")}, Type: dst.NewIdent("int")},
		}},
	}
	assert.False(t, referencesTypeParameter(funcTypeWithCollidingParamName, tp),
		"parameter name colliding with type parameter is not a type reference")

	funcTypeWithRealReference := &dst.FuncType{
		Params: &dst.FieldList{List: []*dst.Field{
			{Names: []*dst.Ident{dst.NewIdent("x")}, Type: dst.NewIdent("T")},
		}},
	}
	assert.True(t, referencesTypeParameter(funcTypeWithRealReference, tp),
		"func parameter whose type is the type parameter")

	interfaceWithGenericMethod := &dst.InterfaceType{
		Methods: &dst.FieldList{List: []*dst.Field{
			{
				Names: []*dst.Ident{dst.NewIdent("Get")},
				Type:  &dst.FuncType{Results: &dst.FieldList{List: []*dst.Field{{Type: dst.NewIdent("T")}}}},
			},
		}},
	}
	assert.True(t, referencesTypeParameter(interfaceWithGenericMethod, tp),
		"interface literal with a method referencing the type parameter")

	interfaceWithoutGenericMethod := &dst.InterfaceType{
		Methods: &dst.FieldList{List: []*dst.Field{
			{
				Names: []*dst.Ident{dst.NewIdent("Close")},
				Type:  &dst.FuncType{Results: &dst.FieldList{List: []*dst.Field{{Type: dst.NewIdent("error")}}}},
			},
		}},
	}
	assert.False(t, referencesTypeParameter(interfaceWithoutGenericMethod, tp),
		"interface literal with no method referencing the type parameter")

	// The T in testing.T belongs to the imported package.
	testingT := &dst.StarExpr{X: &dst.SelectorExpr{X: dst.NewIdent("testing"), Sel: dst.NewIdent("T")}}
	assert.False(t, referencesTypeParameter(testingT, tp),
		"*testing.T is not a reference despite the selector name colliding with T")
}

// parseReceiverType returns the file and the receiver type expression of a
// method declared on the given receiver source, e.g. "*GenStruct[T]". The
// synthetic file has no matching type declaration, so constraint recovery
// attempted against it necessarily falls back to any.
func parseReceiverType(t *testing.T, recvSrc string) (*dst.File, dst.Expr) {
	t.Helper()

	src := "package main\nfunc (r " + recvSrc + ") m() {}"
	return parseReceiverSource(t, src)
}

// parseReceiverTypeWithDecl returns the file and the receiver type expression
// of a method declared on recvSrc, where typeDecl is the source of the
// generic type's own declaration (e.g. "type GenStruct[T comparable] struct{}"),
// placed ahead of the method in the same file so constraint recovery can find
// it. imports, if non-empty, is a complete import declaration inserted before
// typeDecl.
func parseReceiverTypeWithDecl(t *testing.T, imports, typeDecl, recvSrc string) (*dst.File, dst.Expr) {
	t.Helper()

	src := "package main\n" + imports + "\n" + typeDecl + "\nfunc (r " + recvSrc + ") m() {}"
	return parseReceiverSource(t, src)
}

func parseReceiverSource(t *testing.T, src string) (*dst.File, dst.Expr) {
	t.Helper()

	parser := ast.NewAstParser()
	file, err := parser.ParseSource(src)
	require.NoError(t, err)

	var funcDecl *dst.FuncDecl
	for _, decl := range file.Decls {
		if fd, ok := decl.(*dst.FuncDecl); ok {
			funcDecl = fd
			break
		}
	}
	require.NotNil(t, funcDecl, "source must declare exactly one func")
	require.NotNil(t, funcDecl.Recv)
	require.Len(t, funcDecl.Recv.List, 1)

	return file, funcDecl.Recv.List[0].Type
}

// typeParamNames lists the parameter names in a field list, so a test can
// assert on the names without reaching into the dst structure each time.
func typeParamNames(t *testing.T, fields *dst.FieldList) []string {
	t.Helper()
	if fields == nil {
		return nil
	}

	names := make([]string, 0, len(fields.List))
	for _, field := range fields.List {
		require.Len(t, field.Names, 1, "each type parameter should carry exactly one name")
		names = append(names, field.Names[0].Name)
	}
	return names
}

func TestExtractReceiverTypeParams(t *testing.T) {
	tests := []struct {
		name     string
		recvSrc  string
		expected []string
	}{
		{
			name:     "value receiver without type parameters",
			recvSrc:  "GenStruct",
			expected: nil,
		},
		{
			name:     "pointer receiver without type parameters",
			recvSrc:  "*GenStruct",
			expected: nil,
		},
		{
			name:     "value receiver with one type parameter",
			recvSrc:  "GenStruct[T]",
			expected: []string{"T"},
		},
		{
			name:     "pointer receiver with one type parameter",
			recvSrc:  "*GenStruct[T]",
			expected: []string{"T"},
		},
		{
			name:     "value receiver with two type parameters",
			recvSrc:  "GenStruct[T, U]",
			expected: []string{"T", "U"},
		},
		{
			name:     "pointer receiver with two type parameters",
			recvSrc:  "*GenStruct[T, U]",
			expected: []string{"T", "U"},
		},
		{
			name:     "pointer receiver with three type parameters",
			recvSrc:  "*GenStruct[T, U, V]",
			expected: []string{"T", "U", "V"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file, recvType := parseReceiverType(t, tt.recvSrc)

			params := extractReceiverTypeParams(file, recvType)

			if tt.expected == nil {
				assert.Nil(t, params, "a receiver without type parameters should produce no field list")
				return
			}

			require.NotNil(t, params)
			assert.Equal(t, tt.expected, typeParamNames(t, params))
		})
	}
}

// TestExtractReceiverTypeParamsConstraint_NoMatchingDecl documents the
// fallback: when the receiver's generic type declaration can't be found in
// file (here, because the synthetic source doesn't declare it at all), the
// constraint widens to any rather than failing.
func TestExtractReceiverTypeParamsConstraint_NoMatchingDecl(t *testing.T) {
	file, recvType := parseReceiverType(t, "*GenStruct[T, U]")

	params := extractReceiverTypeParams(file, recvType)
	require.NotNil(t, params)
	require.Len(t, params.List, 2)

	for _, field := range params.List {
		constraint, ok := field.Type.(*dst.Ident)
		require.True(t, ok, "expected the constraint to be a plain identifier")
		assert.Equal(t, "any", constraint.Name)
	}
}

// TestExtractReceiverTypeParamsConstraint_Recovered covers recovering the
// real constraint from the receiver's own type declaration when it's present
// in the same file: a built-in constraint, a package-qualified one, and a
// receiver that renames its type parameter relative to the declaration
// (constraints are matched positionally, not by name).
func TestExtractReceiverTypeParamsConstraint_Recovered(t *testing.T) {
	tests := []struct {
		name         string
		imports      string
		typeDecl     string
		recvSrc      string
		wantNames    []string
		wantIdent    string // for a plain identifier constraint, e.g. "comparable"
		wantSelector string // for a package-qualified constraint, e.g. "constraints.Ordered"
	}{
		{
			name:      "built-in constraint",
			typeDecl:  "type GenStruct[T comparable] struct{}",
			recvSrc:   "GenStruct[T]",
			wantNames: []string{"T"},
			wantIdent: "comparable",
		},
		{
			name:      "renamed type parameter still resolves by position",
			typeDecl:  "type GenStruct[T comparable] struct{}",
			recvSrc:   "GenStruct[U]",
			wantNames: []string{"U"},
			wantIdent: "comparable",
		},
		{
			name:         "package-qualified constraint",
			imports:      `import "golang.org/x/exp/constraints"`,
			typeDecl:     "type GenStruct[T constraints.Ordered] struct{}",
			recvSrc:      "GenStruct[T]",
			wantNames:    []string{"T"},
			wantSelector: "constraints.Ordered",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file, recvType := parseReceiverTypeWithDecl(t, tt.imports, tt.typeDecl, tt.recvSrc)

			params := extractReceiverTypeParams(file, recvType)
			require.NotNil(t, params)
			require.Len(t, params.List, 1)
			assert.Equal(t, tt.wantNames, typeParamNames(t, params))

			switch {
			case tt.wantIdent != "":
				constraint, ok := params.List[0].Type.(*dst.Ident)
				require.True(t, ok, "expected the constraint to be a plain identifier")
				assert.Equal(t, tt.wantIdent, constraint.Name)
			case tt.wantSelector != "":
				sel, ok := params.List[0].Type.(*dst.SelectorExpr)
				require.True(t, ok, "expected the constraint to be a package-qualified selector")
				pkgIdent, ok := sel.X.(*dst.Ident)
				require.True(t, ok)
				assert.Equal(t, tt.wantSelector, pkgIdent.Name+"."+sel.Sel.Name)
			}
		})
	}
}

// TestExtractReceiverTypeParamsConstraint_MultipleParams covers positional
// matching against a declaration with several type parameters and mixed
// constraints, including one field whose two names share a single constraint.
func TestExtractReceiverTypeParamsConstraint_MultipleParams(t *testing.T) {
	file, recvType := parseReceiverTypeWithDecl(t, "",
		"type GenStruct[T, U comparable, V any] struct{}",
		"GenStruct[T, U, V]")

	params := extractReceiverTypeParams(file, recvType)
	require.NotNil(t, params)
	require.Len(t, params.List, 3)
	assert.Equal(t, []string{"T", "U", "V"}, typeParamNames(t, params))

	for i, want := range []string{"comparable", "comparable", "any"} {
		constraint, ok := params.List[i].Type.(*dst.Ident)
		require.True(t, ok)
		assert.Equal(t, want, constraint.Name)
	}
}

// TestExtractReceiverTypeParamsConstraint_NameCollision covers a declaration
// whose type parameter shares its name with the selector of a qualified
// constraint. Remapping to the receiver's names must rewrite only genuine type
// parameter references, so fmt.Stringer keeps its selector instead of becoming
// the nonexistent fmt.A.
func TestExtractReceiverTypeParamsConstraint_NameCollision(t *testing.T) {
	file, recvType := parseReceiverTypeWithDecl(t, `import "fmt"`,
		"type GenStruct[Stringer any, V fmt.Stringer] struct{}",
		"GenStruct[A, B]")

	params := extractReceiverTypeParams(file, recvType)
	require.NotNil(t, params)
	require.Len(t, params.List, 2)
	assert.Equal(t, []string{"A", "B"}, typeParamNames(t, params))

	sel, ok := params.List[1].Type.(*dst.SelectorExpr)
	require.True(t, ok, "expected the constraint to be a package-qualified selector")
	pkgIdent, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "fmt", pkgIdent.Name)
	assert.Equal(t, "Stringer", sel.Sel.Name,
		"the selector names fmt.Stringer and must not be renamed to the receiver's parameter")
}

// TestExtractReceiverTypeParamsConstraint_MethodNameCollision covers the same
// hazard for a name a constraint declares rather than references: an interface
// method whose name matches a type parameter must keep its own name.
func TestExtractReceiverTypeParamsConstraint_MethodNameCollision(t *testing.T) {
	file, recvType := parseReceiverTypeWithDecl(t, "",
		"type GenStruct[T any, V interface{ T() string }] struct{}",
		"GenStruct[A, B]")

	params := extractReceiverTypeParams(file, recvType)
	require.NotNil(t, params)
	require.Len(t, params.List, 2)
	assert.Equal(t, []string{"A", "B"}, typeParamNames(t, params))

	iface, ok := params.List[1].Type.(*dst.InterfaceType)
	require.True(t, ok, "expected the constraint to be an interface")
	require.Len(t, iface.Methods.List, 1)
	require.Len(t, iface.Methods.List[0].Names, 1)
	assert.Equal(t, "T", iface.Methods.List[0].Names[0].Name,
		"the interface declares the method name and must not be renamed")
}

// TestExtractReceiverTypeParamsConstraint_SingleParamNameCollision covers the
// single type parameter path, which builds its field list separately from the
// multi-parameter one. A one parameter receiver cannot carry an inter-parameter
// constraint, having no sibling to reference, but it can still collide with the
// selector of its own qualified constraint.
func TestExtractReceiverTypeParamsConstraint_SingleParamNameCollision(t *testing.T) {
	file, recvType := parseReceiverTypeWithDecl(t, `import "fmt"`,
		"type GenStruct[Stringer fmt.Stringer] struct{}",
		"GenStruct[A]")

	params := extractReceiverTypeParams(file, recvType)
	require.NotNil(t, params)
	require.Len(t, params.List, 1)
	assert.Equal(t, []string{"A"}, typeParamNames(t, params))

	sel, ok := params.List[0].Type.(*dst.SelectorExpr)
	require.True(t, ok, "expected the constraint to be a package-qualified selector")
	pkgIdent, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "fmt", pkgIdent.Name)
	assert.Equal(t, "Stringer", sel.Sel.Name,
		"the selector names fmt.Stringer and must not be renamed to the receiver's parameter")
}

// TestReceiverBaseTypeName_NonIdent covers the defensive fallback directly: a
// non-identifier base expression, which no valid Go receiver form actually
// produces, returns "" rather than panicking.
func TestReceiverBaseTypeName_NonIdent(t *testing.T) {
	nonIdent := &dst.SelectorExpr{X: ast.Ident("pkg"), Sel: ast.Ident("GenStruct")}

	assert.Empty(t, receiverBaseTypeName(nonIdent))
}

// TestFindGenericTypeDecl_NilFileOrEmptyName covers both guard conditions in
// findGenericTypeDecl directly: a nil file and an empty type name should each
// short-circuit to nil without walking file.Decls.
func TestFindGenericTypeDecl_NilFileOrEmptyName(t *testing.T) {
	file, _ := parseReceiverTypeWithDecl(t, "", "type GenStruct[T comparable] struct{}", "GenStruct[T]")

	assert.Nil(t, findGenericTypeDecl(nil, "GenStruct"))
	assert.Nil(t, findGenericTypeDecl(file, ""))
}

// TestReceiverConstraintAt_EmptyNamesField covers the defensive n=1 fallback
// in the position-walking loop. A type parameter field with no names doesn't
// occur in valid Go, but the loop should still advance past it by one
// position instead of looping forever or reading out of range.
func TestReceiverConstraintAt_EmptyNamesField(t *testing.T) {
	original := &dst.FieldList{
		List: []*dst.Field{
			{Names: nil, Type: ast.Ident("comparable")},
			{Names: []*dst.Ident{ast.Ident("T")}, Type: ast.Ident("any")},
		},
	}

	constraint := receiverConstraintAt(original, 1)

	ident, ok := constraint.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "any", ident.Name)
}

// TestExtractReceiverTypeParamsNestedPointer covers the recursive path. A
// doubly-indirected receiver is not valid Go, but the function recurses
// through StarExpr without limit and callers reach it from expressions that
// have not been validated yet.
func TestExtractReceiverTypeParamsNestedPointer(t *testing.T) {
	file, inner := parseReceiverType(t, "*GenStruct[T]")
	nested := &dst.StarExpr{X: inner}

	params := extractReceiverTypeParams(file, nested)

	require.NotNil(t, params)
	assert.Equal(t, []string{"T"}, typeParamNames(t, params))
}

// requireInitDoneCond asserts that cond is a call to the linknamed
// OtelcInitDone helper (or the unqualified func, inside package runtime
// itself) and returns the call's function identifier name.
func requireInitDoneCond(t *testing.T, cond dst.Expr) string {
	t.Helper()
	call, ok := cond.(*dst.CallExpr)
	require.True(t, ok, "expects a call to the init-done helper, got %T", cond)
	ident, ok := call.Fun.(*dst.Ident)
	require.True(t, ok, "expects a call to the linknamed helper, got %T", call.Fun)
	return ident.Name
}

func TestHookGuardCond_WithoutBuildWideIgnoreUsage(t *testing.T) {
	ip := &instrumentPhase{target: parseFile(t, "package main\n")}

	got, err := ip.hookGuardCond("HBefore", false)
	require.NoError(t, err)
	cond, ok := got.(*dst.BinaryExpr)
	require.True(
		t, ok,
		"with no //otelc:ignore usage in this build, the guard still checks the hook var and init-done",
	)
	assert.Equal(t, token.LAND, cond.Op)

	notNil, ok := cond.X.(*dst.BinaryExpr)
	require.True(t, ok)
	assert.Equal(t, token.NEQ, notNil.Op)

	assert.Equal(t, "otelc_OtelcInitDone", requireInitDoneCond(t, cond.Y))

	src := renderFile(t, ip.target)
	assert.Contains(t, src, "//go:linkname otelc_OtelcInitDone runtime.OtelcInitDone")
	assert.Contains(t, src, "func otelc_OtelcInitDone() bool")
}

func TestHookGuardCond_WithBuildWideIgnoreUsage(t *testing.T) {
	ip := &instrumentPhase{target: parseFile(t, "package main\n"), buildUsesIgnoreDirective: true}

	got, err := ip.hookGuardCond("HBefore", false)
	require.NoError(t, err)
	cond, ok := got.(*dst.BinaryExpr)
	require.True(t, ok)
	require.Equal(t, token.LAND, cond.Op)

	inner, ok := cond.X.(*dst.BinaryExpr)
	require.True(t, ok, "expects the hook-var/init-done pair nested on the left")
	require.Equal(t, token.LAND, inner.Op)
	assert.Equal(t, "otelc_OtelcInitDone", requireInitDoneCond(t, inner.Y))

	notSuppressed, ok := cond.Y.(*dst.UnaryExpr)
	require.True(t, ok)
	assert.Equal(t, token.NOT, notSuppressed.Op)

	call, ok := notSuppressed.X.(*dst.CallExpr)
	require.True(t, ok)
	ident, ok := call.Fun.(*dst.Ident)
	require.True(t, ok, "expects a call to the linknamed helper, got %T", call.Fun)
	assert.Equal(t, "otelc_HooksSuppressed", ident.Name)

	src := renderFile(t, ip.target)
	assert.Contains(t, src, `_ "unsafe"`)
	assert.Contains(t, src, "//go:linkname otelc_HooksSuppressed runtime.HooksSuppressed")
	assert.Contains(t, src, "func otelc_HooksSuppressed() bool")
	assert.Contains(t, src, "//go:linkname otelc_OtelcInitDone runtime.OtelcInitDone")
	assert.Contains(t, src, "func otelc_OtelcInitDone() bool")
	assert.NotContains(t, src, `"runtime"`)

	// A second file in the same package must reuse the linknamed helpers
	// without emitting duplicate package-level declarations.
	ip.target = parseFile(t, "package main\n")
	_, err = ip.hookGuardCond("HAfter", false)
	require.NoError(t, err)
	secondSrc := renderFile(t, ip.target)
	assert.NotContains(t, secondSrc, "func otelc_HooksSuppressed() bool")
	assert.NotContains(t, secondSrc, "func otelc_OtelcInitDone() bool")
	assert.NotContains(t, secondSrc, `"unsafe"`)
}

func TestHookGuardCond_TargetFuncIsInitSkipsInitDoneCheck(t *testing.T) {
	file, initDecl := parseFileFunc(t, "package main\n\nfunc init() {}\n")
	ip := &instrumentPhase{target: file, targetFunc: initDecl}

	got, err := ip.hookGuardCond("HBefore", false)
	require.NoError(t, err)
	cond, ok := got.(*dst.BinaryExpr)
	require.True(t, ok, "the hook var check alone must still be a binary expression")
	assert.Equal(t, token.NEQ, cond.Op, "an init target must not be combined with OtelcInitDone, "+
		"since init functions never observe it as true while they themselves run")

	src := renderFile(t, ip.target)
	assert.NotContains(t, src, "OtelcInitDone",
		"no linkname declaration for OtelcInitDone should be emitted for an init-only target")
}

func TestHookGuardCond_AllowPreInitSkipsOnlyReadiness(t *testing.T) {
	ip := &instrumentPhase{target: parseFile(t, "package main\n"), buildUsesIgnoreDirective: true}

	got, err := ip.hookGuardCond("HBefore", true)
	require.NoError(t, err)
	cond, ok := got.(*dst.BinaryExpr)
	require.True(t, ok)
	require.Equal(t, token.LAND, cond.Op)

	notNil, ok := cond.X.(*dst.BinaryExpr)
	require.True(t, ok)
	assert.Equal(t, token.NEQ, notNil.Op)
	assert.Equal(t, "HBefore", notNil.X.(*dst.Ident).Name)

	notSuppressed, ok := cond.Y.(*dst.UnaryExpr)
	require.True(t, ok)
	assert.Equal(t, token.NOT, notSuppressed.Op)
	require.Equal(t, "otelc_HooksSuppressed", requireInitDoneCond(t, notSuppressed.X))

	src := renderFile(t, ip.target)
	assert.NotContains(t, src, "OtelcInitDone")
	assert.Contains(t, src, "//go:linkname otelc_HooksSuppressed runtime.HooksSuppressed")
}

func TestHookGuardCond_InsideRuntimePackageItselfIsUnqualified(t *testing.T) {
	ip := &instrumentPhase{
		target:                   parseFile(t, "package runtime\n"),
		buildUsesIgnoreDirective: true,
		compileArgs:              []string{"-p", "runtime"},
	}

	got, err := ip.hookGuardCond("HBefore", false)
	require.NoError(t, err)
	cond, ok := got.(*dst.BinaryExpr)
	require.True(t, ok)

	inner, ok := cond.X.(*dst.BinaryExpr)
	require.True(t, ok)
	assert.Equal(t, "OtelcInitDone", requireInitDoneCond(t, inner.Y))

	notSuppressed, ok := cond.Y.(*dst.UnaryExpr)
	require.True(t, ok)

	call, ok := notSuppressed.X.(*dst.CallExpr)
	require.True(t, ok)
	_, isSelector := call.Fun.(*dst.SelectorExpr)
	assert.False(t, isSelector, "a call inside package runtime itself must not qualify itself with a self-import")
	ident, ok := call.Fun.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "HooksSuppressed", ident.Name)
}

func TestEnsureRuntimeLinknameDecl_Guards(t *testing.T) {
	ensureUnsafeImportIn(nil)

	ip := &instrumentPhase{compileArgs: []string{"-p", "main"}}
	require.NoError(t, ip.ensureRuntimeLinknameDecl(nil, hooksSuppressedLinkName, hooksSuppressedFuncName, true))
	assert.Empty(t, ip.emittedHookDecls)

	runtimeIP := &instrumentPhase{compileArgs: []string{"-p", "runtime"}}
	runtimeFile := parseFile(t, "package runtime\n")
	require.NoError(
		t, runtimeIP.ensureRuntimeLinknameDecl(runtimeFile, hooksSuppressedLinkName, hooksSuppressedFuncName, true),
	)
	assert.Empty(t, runtimeIP.emittedHookDecls)
	assert.NotContains(t, renderFile(t, runtimeFile), hooksSuppressedLinkName)

	// A file that already declares the generated helper's name is a
	// collision: silently treating it as the generated declaration would
	// make the guard call whatever that function does instead of the real
	// runtime readiness check, so this must fail clearly instead.
	existingFile := parseFile(t, "package main\nfunc otelc_HooksSuppressed() bool\n")
	err := ip.ensureRuntimeLinknameDecl(existingFile, hooksSuppressedLinkName, hooksSuppressedFuncName, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "otelc_HooksSuppressed")
	rendered := renderFile(t, existingFile)
	assert.Equal(t, 1, strings.Count(rendered, "func otelc_HooksSuppressed()"))
	assert.NotContains(t, rendered, `_ "unsafe"`)
}

// TestExtractReceiverTypeParamsConstraint_RenamedInterParam covers a receiver
// that renames the type parameters while a constraint refers to a sibling
// parameter. type M[K any, V ~[]K] used as func (m M[A, B]) must recover V's
// constraint as ~[]A, following the receiver's names, not the declaration's ~[]K.
// A verbatim ~[]K would refer to a name the trampoline never declares and would
// not compile.
func TestExtractReceiverTypeParamsConstraint_RenamedInterParam(t *testing.T) {
	file, recvType := parseReceiverTypeWithDecl(t, "",
		"type M[K any, V ~[]K] struct{ k K; v V }", "M[A, B]")

	params := extractReceiverTypeParams(file, recvType)
	require.NotNil(t, params)
	assert.Equal(t, []string{"A", "B"}, typeParamNames(t, params))
	require.Len(t, params.List, 2)

	// The second parameter's constraint is ~[]A: a ~ over a slice of the first
	// receiver parameter, re-scoped from the declaration's ~[]K.
	tilde, ok := params.List[1].Type.(*dst.UnaryExpr)
	require.True(t, ok, "constraint should be a ~ expression")
	slice, ok := tilde.X.(*dst.ArrayType)
	require.True(t, ok, "constraint should be ~[]T")
	elem, ok := slice.Elt.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "A", elem.Name,
		"inter-parameter constraint must use the receiver name A, not the declaration name K")
}

// TestTypeParamDeclNames covers the positional flattening directly: a nil list
// yields no names, a grouped field (type M[K, V any] declares K then V under
// one field) contributes each name in order, and a field with no names, which
// valid Go does not produce, still advances by one empty slot rather than being
// dropped.
func TestTypeParamDeclNames(t *testing.T) {
	assert.Nil(t, typeParamDeclNames(nil))

	params := &dst.FieldList{
		List: []*dst.Field{
			{Names: []*dst.Ident{ast.Ident("K"), ast.Ident("V")}, Type: ast.Ident("any")},
			{Names: nil, Type: ast.Ident("comparable")},
			{Names: []*dst.Ident{ast.Ident("T")}, Type: ast.Ident("any")},
		},
	}

	assert.Equal(t, []string{"K", "V", "", "T"}, typeParamDeclNames(params))
}

func TestHookLinkName(t *testing.T) {
	a := hookLinkName("example.com/app/hooks", "Before")
	b := hookLinkName("example.com/app/hooks2", "Before")
	c := hookLinkName("example.com/app/hooks", "After")
	assert.True(t, strings.HasPrefix(a, "otelc_hook_"))
	assert.True(t, strings.HasSuffix(a, "_Before"))
	assert.NotEqual(t, a, b, "different hook paths must not share a local name")
	assert.NotEqual(t, a, c, "Before and After from the same path must differ")
	assert.Equal(t, a, hookLinkName("example.com/app/hooks", "Before"))
}

// Regression for #1606: hook //go:linkname stubs were named after the hook's
// short name and only skipped when that name was already in the current file.

func writeHookPkg(t *testing.T, dir, pkg, fnName string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "hook.go"),
		[]byte("package "+pkg+"\n\nfunc "+fnName+"(ctx HookContext) {}\n"),
		0o600,
	))
}

func applyHookRule(t *testing.T, ip *instrumentPhase, root *dst.File, funcName string, r *rule.InstFuncRule) {
	t.Helper()
	fn := findFuncDeclInFile(t, root, funcName)
	ip.target = root
	if ip.parser == nil {
		ip.parser = ast.NewAstParser()
	}
	_, err := ip.applyFuncRule(t.Context(), r, root, fn, true)
	require.NoError(t, err)
}

// linknameStubs collects go:linkname hook stubs declared in root, excluding
// the runtime package's own helper stubs (HooksSuppressed, OtelcInitDone)
// that hookGuardCond emits alongside them; callers of this helper care about
// hook-rule stubs specifically.
func linknameStubs(root *dst.File) [][2]string {
	var stubs [][2]string
	for _, decl := range root.Decls {
		fn, ok := decl.(*dst.FuncDecl)
		if !ok {
			continue
		}
		for _, c := range fn.Decs.Start {
			rest, found := strings.CutPrefix(c, "//go:linkname ")
			if !found {
				continue
			}
			fields := strings.Fields(rest)
			if len(fields) == 2 && !strings.HasPrefix(fields[1], suppressHooksPackage+".") {
				stubs = append(stubs, [2]string{fields[0], fields[1]})
			}
		}
	}
	return stubs
}

func TestAddHookDecl_CrossFileSameHookDoesNotRedeclare(t *testing.T) {
	// Same hook used by rules on A and C in two files of one package. The stub
	// must be declared once and both trampolines must call that local name.
	hookDir := t.TempDir()
	writeHookPkg(t, hookDir, "hooks", "Before")

	ruleA := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook_a"},
		Func:         "A",
		Before:       "Before",
		Path:         "example.com/app/hooks",
		ResolvedPath: hookDir,
	}
	ruleC := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook_c"},
		Func:         "C",
		Before:       "Before",
		Path:         "example.com/app/hooks",
		ResolvedPath: hookDir,
	}

	ip := newTestPhase()
	fileA := parseFile(t, "package lib\n\nfunc A() int { return 1 }\n")
	fileC := parseFile(t, "package lib\n\nfunc C() int { return 3 }\n")
	applyHookRule(t, ip, fileA, "A", ruleA)
	applyHookRule(t, ip, fileC, "C", ruleC)

	stubs := append(linknameStubs(fileA), linknameStubs(fileC)...)
	require.Len(t, stubs, 1, "one hook stub for the package, not one per file")
	assert.Equal(t, "example.com/app/hooks.Before", stubs[0][1])
	assert.NotEqual(t, "Before", stubs[0][0], "local stub must not reuse the hook's short name")

	local := stubs[0][0]
	srcA := renderFile(t, fileA)
	srcC := renderFile(t, fileC)
	assert.Contains(t, srcA, "if "+local+" != nil")
	assert.Contains(t, srcC, "if "+local+" != nil")
	assert.NotContains(t, srcA, "if Before != nil")
	assert.NotContains(t, srcC, "if Before != nil")
}

func TestAddHookDecl_SameNameDifferentPathsStayDistinct(t *testing.T) {
	// Two Before hooks from different packages in one file must each get a
	// stub linked to their own path. Sharing one Before stub drops the second.
	hooksDir := t.TempDir()
	hooks2Dir := t.TempDir()
	writeHookPkg(t, hooksDir, "hooks", "Before")
	writeHookPkg(t, hooks2Dir, "hooks2", "Before")

	ruleA := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook_a"},
		Func:         "A",
		Before:       "Before",
		Path:         "example.com/app/hooks",
		ResolvedPath: hooksDir,
	}
	ruleB := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook_b"},
		Func:         "B",
		Before:       "Before",
		Path:         "example.com/app/hooks2",
		ResolvedPath: hooks2Dir,
	}

	ip := newTestPhase()
	root := parseFile(t, "package lib\n\nfunc A() int { return 1 }\n\nfunc B() int { return 2 }\n")
	applyHookRule(t, ip, root, "A", ruleA)
	applyHookRule(t, ip, root, "B", ruleB)

	stubs := linknameStubs(root)
	require.Len(t, stubs, 2)
	remotes := []string{stubs[0][1], stubs[1][1]}
	assert.ElementsMatch(t, []string{
		"example.com/app/hooks.Before",
		"example.com/app/hooks2.Before",
	}, remotes)
	assert.NotEqual(t, stubs[0][0], stubs[1][0])
	assert.NotEqual(t, "Before", stubs[0][0])
	assert.NotEqual(t, "Before", stubs[1][0])

	src := renderFile(t, root)
	assert.Contains(t, src, "if "+stubs[0][0]+" != nil")
	assert.Contains(t, src, "if "+stubs[1][0]+" != nil")
	assert.NotContains(t, src, "if Before != nil")
}

func TestAddHookDecl_HookNameMatchingTargetFuncDoesNotCallTarget(t *testing.T) {
	// A hook named B must not bind to the target file's own func B.
	hookDir := t.TempDir()
	writeHookPkg(t, hookDir, "hooks", "B")

	r := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook_a"},
		Func:         "A",
		Before:       "B",
		Path:         "example.com/app/hooks",
		ResolvedPath: hookDir,
	}

	ip := newTestPhase()
	root := parseFile(t, "package lib\n\nfunc A() int { return 1 }\n\nfunc B() int { return 2 }\n")
	applyHookRule(t, ip, root, "A", r)

	stubs := linknameStubs(root)
	require.Len(t, stubs, 1, "hook named B must still get a linkname stub")
	assert.Equal(t, "example.com/app/hooks.B", stubs[0][1])
	assert.NotEqual(t, "B", stubs[0][0])

	src := renderFile(t, root)
	assert.Contains(t, src, "func B() int")
	assert.Contains(t, src, "if "+stubs[0][0]+" != nil")
	assert.NotContains(t, src, "if B != nil")
}

// TestApplyFuncRule_BeforeHookLinknameCollisionPropagatesError covers the
// otelc_OtelcInitDone collision branch as callBeforeHook's caller actually
// observes it: applyFuncRule must fail instead of silently instrumenting the
// target with a call to whatever the colliding function does.
func TestApplyFuncRule_BeforeHookLinknameCollisionPropagatesError(t *testing.T) {
	hookDir := t.TempDir()
	writeHookPkg(t, hookDir, "hooks", "Before")

	r := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook_a"},
		Func:         "A",
		Before:       "Before",
		Path:         "example.com/app/hooks",
		ResolvedPath: hookDir,
	}

	ip := newTestPhase()
	root := parseFile(
		t, "package lib\n\nfunc otelc_OtelcInitDone() bool { return true }\n\nfunc A() int { return 1 }\n",
	)
	fn := findFuncDeclInFile(t, root, "A")
	ip.target = root
	ip.parser = ast.NewAstParser()

	_, err := ip.applyFuncRule(t.Context(), r, root, fn, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "otelc_OtelcInitDone")
}

// TestApplyFuncRule_AfterHookLinknameCollisionPropagatesError is the same
// regression as the Before case above, through callAfterHook instead.
func TestApplyFuncRule_AfterHookLinknameCollisionPropagatesError(t *testing.T) {
	hookDir := t.TempDir()
	writeHookPkg(t, hookDir, "hooks", "After")

	r := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook_a"},
		Func:         "A",
		After:        "After",
		Path:         "example.com/app/hooks",
		ResolvedPath: hookDir,
	}

	ip := newTestPhase()
	root := parseFile(t, "package lib\n\nfunc otelc_OtelcInitDone() bool { return true }\n\nfunc A() {}\n")
	fn := findFuncDeclInFile(t, root, "A")
	ip.target = root
	ip.parser = ast.NewAstParser()

	_, err := ip.applyFuncRule(t.Context(), r, root, fn, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "otelc_OtelcInitDone")
}

func TestIsHookContextType(t *testing.T) {
	assert.True(t, isHookContextType("HookContext"))
	assert.True(t, isHookContextType("OtelHookContext"))
	assert.False(t, isHookContextType("*HookContext"))
	assert.False(t, isHookContextType("string"))
	assert.False(t, isHookContextType(""))
}

func TestMatchBaseType_HookContext(t *testing.T) {
	assert.True(t, matchBaseType("OtelHookContext", "HookContext"))
	assert.True(t, matchBaseType("HookContext", "OtelHookContext"))
	assert.True(t, matchBaseType("OtelHookContext", "OtelHookContext"))
	assert.True(t, matchBaseType("HookContext", "HookContext"))
	assert.False(t, matchBaseType("OtelHookContext", "*HookContext"))
	assert.False(t, matchBaseType("*HookContext", "HookContext"))
	assert.False(t, matchBaseType("OtelHookContext", "string"))
	assert.False(t, matchBaseType("string", "OtelHookContext"))
}

func TestAddHookDecl_PreservesNonEmptyInterfaceTypes(t *testing.T) {
	hookDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(hookDir, "hook.go"),
		[]byte("package hooks\n\n"+
			"func BeforeClose(ctx HookContext, c interface{ Tag() string }) {}\n\n"+
			"func AfterOpen(ctx HookContext, c interface{ Tag() string }) {}\n"),
		0o600,
	))

	root := parseFile(t, "package lib\n\n"+
		"func Close(c interface{ Tag() string }) {}\n\n"+
		"func Open() interface{ Tag() string } { return nil }\n")
	ip := newTestPhase()

	applyHookRule(t, ip, root, "Close", &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook_close"},
		Func:         "Close",
		Before:       "BeforeClose",
		Path:         "example.com/app/hooks",
		ResolvedPath: hookDir,
	})
	applyHookRule(t, ip, root, "Open", &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook_open"},
		Func:         "Open",
		After:        "AfterOpen",
		Path:         "example.com/app/hooks",
		ResolvedPath: hookDir,
	})

	src := renderFile(t, root)
	beforeStub := hookLinkName("example.com/app/hooks", "BeforeClose")
	afterStub := hookLinkName("example.com/app/hooks", "AfterOpen")
	assert.Contains(t, src, "func "+beforeStub+"(hookContext OtelHookContext, param0 interface{ Tag() string })")
	assert.Contains(t, src, "func "+afterStub+"(hookContext OtelHookContext, arg0 interface{ Tag() string })")
}

func TestBuildTrampSignature_SiblingGenericReceiverConstraints(t *testing.T) {
	pkgDir := t.TempDir()
	hookDir := t.TempDir()

	typesFile := filepath.Join(pkgDir, "types.go")
	methodsFile := filepath.Join(pkgDir, "methods.go")
	aliasFile := filepath.Join(pkgDir, "alias_methods.go")
	otherBoxFile := filepath.Join(pkgDir, "other_box.go")

	require.NoError(t, os.WriteFile(typesFile, []byte(`package lib

import "cmp"

type Plain int

type Box[K comparable, V cmp.Ordered] struct{}

type Pair[A cmp.Ordered, B cmp.Ordered] struct{}

type ComparableOnly[T comparable] struct{}
`), 0o600))
	methodsSrc := `package lib

func (b *Box[A, cmp]) Match(a A, c cmp) bool { return false }

func (b *Box[X, Y]) Inspect(x X, y Y) {}
`
	require.NoError(t, os.WriteFile(methodsFile, []byte(methodsSrc), 0o600))
	aliasSrc := `package lib

import mycmp "cmp"

func (b *Box[A, B]) Compare(a A, bVal B) int { return 0 }
`
	require.NoError(t, os.WriteFile(aliasFile, []byte(aliasSrc), 0o600))
	otherSrc := `package lib

type Local[T comparable] struct{}

func (l *Local[T]) Ok() {}
`
	require.NoError(t, os.WriteFile(otherBoxFile, []byte(otherSrc), 0o600))
	badSyntaxFile := filepath.Join(pkgDir, "broken.go")
	require.NoError(t, os.WriteFile(badSyntaxFile, []byte("package lib\n\nfunc (\n"), 0o600))

	require.NoError(t, os.WriteFile(filepath.Join(hookDir, "hooks.go"), []byte(`package hooks

func BeforeMatch(ctx HookContext, recv any, a any, c any) {}
func AfterMatch(ctx HookContext, res bool) {}
func BeforeInspect(ctx HookContext, recv any, x any, y any) {}
func BeforeCompare(ctx HookContext, recv any, a any, b any) {}
func AfterCompare(ctx HookContext, res int) {}
func BeforeCombine(ctx HookContext, recv any, x any, y any) {}
func BeforeDup(ctx HookContext, recv any, a any, b any) {}
func BeforePlain(ctx HookContext, recv any, t any) {}
`), 0o600))

	t.Run("recovers constraints and avoids shadowing renamed cmp parameter", func(t *testing.T) {
		root := parseFile(t, methodsSrc)
		ip := newTestPhase()
		ip.compileArgs = []string{"-o", "lib.a", badSyntaxFile, typesFile, methodsFile, otherBoxFile}
		ip.currentSourceFile = filepath.Clean(methodsFile)

		matchRule := &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "hook_match"},
			Func:         "Match",
			Recv:         "*Box",
			Before:       "BeforeMatch",
			Path:         "example.com/app/hooks",
			ResolvedPath: hookDir,
		}
		applyHookRule(t, ip, root, "Match", matchRule)

		inspectRule := &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "hook_inspect"},
			Func:         "Inspect",
			Recv:         "*Box",
			Before:       "BeforeInspect",
			Path:         "example.com/app/hooks",
			ResolvedPath: hookDir,
		}
		applyHookRule(t, ip, root, "Inspect", inspectRule)

		src := renderFile(t, root)
		// Type parameter renamed to "cmp" forces an aliased import for sibling's "cmp".
		assert.Contains(t, src, `otelc_cmp "cmp"`)
		assert.Contains(
			t,
			src,
			"OtelBeforeTrampoline_Match"+matchRule.Identity()+"[A comparable, cmp otelc_cmp.Ordered]",
		)
		// Subsequent method without a shadowing parameter reuses the newly added otelc_cmp alias.
		assert.Contains(
			t,
			src,
			"OtelBeforeTrampoline_Inspect"+inspectRule.Identity()+"[X comparable, Y otelc_cmp.Ordered]",
		)
		assert.Equal(t, 1, strings.Count(src, `"cmp"`), "both trampolines share one added cmp import")
	})

	t.Run("reuses existing alias for constraint import in target file", func(t *testing.T) {
		root := parseFile(t, aliasSrc)
		ip := newTestPhase()
		ip.compileArgs = []string{"-o", "lib.a", typesFile, aliasFile}
		ip.currentSourceFile = filepath.Clean(aliasFile)

		compareRule := &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "hook_compare"},
			Func:         "Compare",
			Recv:         "*Box",
			Before:       "BeforeCompare",
			After:        "AfterCompare",
			Path:         "example.com/app/hooks",
			ResolvedPath: hookDir,
		}
		applyHookRule(t, ip, root, "Compare", compareRule)

		src := renderFile(t, root)
		assert.Equal(t, 1, strings.Count(src, `"cmp"`), "existing alias for cmp must be reused without duplicating")
		assert.Contains(
			t,
			src,
			"OtelBeforeTrampoline_Compare"+compareRule.Identity()+"[A comparable, B mycmp.Ordered]",
		)
		assert.Contains(
			t,
			src,
			"OtelAfterTrampoline_Compare"+compareRule.Identity()+"[A comparable, B mycmp.Ordered]",
		)
	})

	t.Run("allocates fresh alias when existing import alias is shadowed by type parameter", func(t *testing.T) {
		shadowedFile := filepath.Join(pkgDir, "shadowed_methods.go")
		shadowedSrc := `package lib

import "cmp"

var _ = cmp.Less[int]

func (b *Box[A, cmp]) Match(a A, c cmp) bool { return false }
`
		require.NoError(t, os.WriteFile(shadowedFile, []byte(shadowedSrc), 0o600))

		root := parseFile(t, shadowedSrc)
		ip := newTestPhase()
		ip.compileArgs = []string{"-o", "lib.a", typesFile, shadowedFile}
		ip.currentSourceFile = filepath.Clean(shadowedFile)

		shadowRule := &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "hook_shadowed"},
			Func:         "Match",
			Recv:         "*Box",
			Before:       "BeforeMatch",
			After:        "AfterMatch",
			Path:         "example.com/app/hooks",
			ResolvedPath: hookDir,
		}
		applyHookRule(t, ip, root, "Match", shadowRule)

		src := renderFile(t, root)
		assert.Contains(t, src, `otelc_cmp "cmp"`)
		assert.Equal(t, 2, strings.Count(src, `"cmp"`), "existing cmp import stays and one otelc_cmp alias is added")
		assert.Contains(
			t,
			src,
			"OtelBeforeTrampoline_Match"+shadowRule.Identity()+"[A comparable, cmp otelc_cmp.Ordered]",
		)
		assert.Contains(
			t,
			src,
			"OtelAfterTrampoline_Match"+shadowRule.Identity()+"[A comparable, cmp otelc_cmp.Ordered]",
		)
		assert.NotContains(t, src, "[A comparable, cmp cmp.Ordered]")
	})

	t.Run("combines receiver and shared constraint import without alias clash", func(t *testing.T) {
		pairSrc := `package lib

func (p *Pair[X, Y]) Combine(x X, y Y) {}

func (c *ComparableOnly[T]) Check(t T) {}
`
		pairFile := filepath.Join(pkgDir, "pair.go")
		require.NoError(t, os.WriteFile(pairFile, []byte(pairSrc), 0o600))

		root := parseFile(t, pairSrc)
		ip := newTestPhase()
		ip.compileArgs = []string{"-o", "lib.a", typesFile, pairFile}
		ip.currentSourceFile = filepath.Clean(pairFile)

		combineRule := &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "hook_combine"},
			Func:         "Combine",
			Recv:         "*Pair",
			Before:       "BeforeCombine",
			Path:         "example.com/app/hooks",
			ResolvedPath: hookDir,
		}
		applyHookRule(t, ip, root, "Combine", combineRule)

		plainRule := &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "hook_plain"},
			Func:         "Check",
			Recv:         "*ComparableOnly",
			Before:       "BeforePlain",
			Path:         "example.com/app/hooks",
			ResolvedPath: hookDir,
		}
		applyHookRule(t, ip, root, "Check", plainRule)

		src := renderFile(t, root)
		assert.Contains(t, src, "\t\"cmp\"\n")
		assert.Contains(
			t,
			src,
			"OtelBeforeTrampoline_Combine"+combineRule.Identity()+"[X cmp.Ordered, Y cmp.Ordered]",
		)
		assert.Contains(
			t,
			src,
			"OtelBeforeTrampoline_Check"+plainRule.Identity()+"[T comparable]",
		)

		recvParam := &dst.Field{
			Names: []*dst.Ident{dst.NewIdent("K")},
			Type:  dst.NewIdent("comparable"),
		}
		funcParam := &dst.Field{
			Names: []*dst.Ident{dst.NewIdent("V")},
			Type:  dst.NewIdent("any"),
		}
		merged := mergeTypeParamLists(
			&dst.FieldList{List: []*dst.Field{recvParam}},
			&dst.FieldList{List: []*dst.Field{funcParam}},
		)
		require.NotNil(t, merged)
		assert.Len(t, merged.List, 2)
	})

	t.Run("avoids colliding with top-level ValueSpec and base otelc alias", func(t *testing.T) {
		clashSrc := `package lib

var cmp = 1
const otelc_cmp = 2

func (p *Pair[X, Y]) Dup(x X, y Y) {}
`
		clashFile := filepath.Join(pkgDir, "clash.go")
		require.NoError(t, os.WriteFile(clashFile, []byte(clashSrc), 0o600))

		root := parseFile(t, clashSrc)
		ip := newTestPhase()
		ip.compileArgs = []string{"-o", "lib.a", typesFile, clashFile}
		ip.currentSourceFile = filepath.Clean(clashFile)

		dupRule := &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "hook_dup"},
			Func:         "Dup",
			Recv:         "*Pair",
			Before:       "BeforeDup",
			Path:         "example.com/app/hooks",
			ResolvedPath: hookDir,
		}
		applyHookRule(t, ip, root, "Dup", dupRule)

		src := renderFile(t, root)
		assert.Contains(t, src, `otelc_cmp1 "cmp"`)
		assert.Contains(
			t,
			src,
			"OtelBeforeTrampoline_Dup"+dupRule.Identity()+"[X otelc_cmp1.Ordered, Y otelc_cmp1.Ordered]",
		)
	})

	t.Run("active declaring file still populates later sibling lookups", func(t *testing.T) {
		var nilPhase *instrumentPhase
		decl, aliases := nilPhase.findSiblingGenericTypeDecl("")
		assert.Nil(t, decl)
		assert.Nil(t, aliases)

		// Step 1: compile typesFile first while it triggers sibling scan (looking for MissingType).
		ip := newTestPhase()
		ip.compileArgs = []string{"-o", "lib.a", typesFile, aliasFile}
		ip.currentSourceFile = filepath.Clean(typesFile)
		decl, _ = ip.findSiblingGenericTypeDecl("MissingType")
		assert.Nil(t, decl)

		// Step 2: now instrument aliasFile in the same instrumentPhase; Box from typesFile must still load.
		aliasRoot := parseFile(t, aliasSrc)
		ip.currentSourceFile = filepath.Clean(aliasFile)
		compareRule := &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "hook_compare"},
			Func:         "Compare",
			Recv:         "*Box",
			Before:       "BeforeCompare",
			Path:         "example.com/app/hooks",
			ResolvedPath: hookDir,
		}
		applyHookRule(t, ip, aliasRoot, "Compare", compareRule)
		assert.Contains(
			t,
			renderFile(t, aliasRoot),
			"OtelBeforeTrampoline_Compare"+compareRule.Identity()+"[A comparable, B mycmp.Ordered]",
		)
	})

	t.Run("covers constraint import edge cases and error propagation", func(t *testing.T) {
		assert.Equal(t, "otelc_pkg", freeConstraintImportAlias("", map[string]bool{}))
		assert.Equal(t, "otelc_pkg", freeConstraintImportAlias("_", map[string]bool{}))

		ip := newTestPhase()
		ip.target = parseFile(t, "package lib\n")
		ip.targetFunc = &dst.FuncDecl{Name: dst.NewIdent("M"), Type: &dst.FuncType{}}
		tp := &dst.FieldList{List: []*dst.Field{
			{Names: []*dst.Ident{dst.NewIdent("A")}},
			{
				Names: []*dst.Ident{dst.NewIdent("B")},
				Type:  &dst.SelectorExpr{X: &dst.ParenExpr{X: dst.NewIdent("cmp")}, Sel: dst.NewIdent("Ordered")},
			},
			{
				Names: []*dst.Ident{dst.NewIdent("C")},
				Type:  &dst.SelectorExpr{X: dst.NewIdent("other"), Sel: dst.NewIdent("Constraint")},
			},
		}}
		require.NoError(t, ip.resolveSiblingConstraintImports(t.Context(), "edge_rule", tp, map[string]string{
			"cmp": "cmp",
		}))

		// Propagate imports.Existing / addRuleImports errors via Before and After createTrampoline paths.
		errPhase := newTestPhase()
		errPhase.target = parseFile(t, "package lib\nimport \"example.com/missing/pkg\"\n")
		errPhase.targetFunc = &dst.FuncDecl{Name: dst.NewIdent("M"), Type: &dst.FuncType{}}
		require.Error(t, errPhase.resolveSiblingConstraintImports(t.Context(), "missing_import_target", &dst.FieldList{
			List: []*dst.Field{{
				Names: []*dst.Ident{dst.NewIdent("A")},
				Type:  &dst.SelectorExpr{X: dst.NewIdent("cmp"), Sel: dst.NewIdent("Ordered")},
			}},
		}, map[string]string{"cmp": "cmp"}))

		badFlagSrc := `package lib
import "example.com/missing/pkg"
func (b *Box[A, B]) Compare(a A, bVal B) int { return 0 }
`
		for _, isBefore := range []bool{true, false} {
			root := parseFile(t, badFlagSrc)
			failIP := newTestPhase()
			failIP.target = root
			failIP.compileArgs = []string{"-o", "lib.a", "-C", filepath.Join(pkgDir, "missing-dir"), typesFile}
			failIP.currentSourceFile = filepath.Clean(aliasFile)
			failIP.targetFunc = root.Decls[1].(*dst.FuncDecl)
			r := &rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{Name: "fail_rule"},
				Func:         "Compare",
				Recv:         "*Box",
				Path:         "example.com/app/hooks",
				ResolvedPath: hookDir,
			}
			if isBefore {
				r.Before = "BeforeCompare"
			} else {
				r.After = "AfterCompare"
			}
			require.Error(t, failIP.createTrampoline(t.Context(), r))
		}
	})
}
