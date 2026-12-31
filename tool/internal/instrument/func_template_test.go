// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/ast"
)

func TestFuncTemplateData_FuncName(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo() {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	assert.Equal(t, "Foo", data.FuncName())
}

func TestFuncTemplateData_FuncArgument(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo(ctx int, name string) {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	v, err := data.FuncArgument(0)
	require.NoError(t, err)
	assert.Equal(t, "ctx", v)

	v, err = data.FuncArgument(1)
	require.NoError(t, err)
	assert.Equal(t, "name", v)
}

func TestFuncTemplateData_FuncArgumentExcludesReceiver(t *testing.T) {
	funcDecl := parseFunc(t, "package main\ntype T struct{}\nfunc (t T) Foo(x int) {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	v, err := data.FuncArgument(0)
	require.NoError(t, err)
	assert.Equal(t, "x", v)
}

func TestFuncTemplateData_VariadicArgument(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo(a string, b ...int) {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	v, err := data.FuncArgument(0)
	require.NoError(t, err)
	assert.Equal(t, "a", v)

	v, err = data.FuncArgument(1)
	require.NoError(t, err)
	assert.Equal(t, "b", v)

	assert.Equal(t, 2, data.FuncArgumentCount())
}

func TestFuncTemplateData_FuncReturn(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo() (int, error) { return 0, nil }")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	v, err := data.FuncReturn(0)
	require.NoError(t, err)
	assert.Equal(t, "_unnamedRetVal_h1_0", v)

	v, err = data.FuncReturn(1)
	require.NoError(t, err)
	assert.Equal(t, "_unnamedRetVal_h1_1", v)
}

func TestFuncTemplateData_Counts(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo(a, b int) (int, error) { return 0, nil }")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	assert.Equal(t, 2, data.FuncArgumentCount())
	assert.Equal(t, 2, data.FuncReturnCount())
}

func TestFuncTemplateData_FuncArgumentOutOfRange(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo(a int) {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	_, err := data.FuncArgument(1)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of range")
}

func TestFuncTemplateData_FuncReturnOutOfRange(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo() {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	_, err := data.FuncReturn(0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of range")
}

func TestFuncTemplateData_FuncArgumentOfType(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nimport \"context\"\nfunc Foo(ctx context.Context, name string) {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	v, err := data.FuncArgumentOfType("context.Context")
	require.NoError(t, err)
	assert.Equal(t, "ctx", v)

	v, err = data.FuncArgumentOfType("io.Reader")
	require.NoError(t, err)
	assert.Empty(t, v)
}

func TestFuncTemplateData_FuncArgumentOfTypeResolvesAliasedImport(t *testing.T) {
	source := "package main\nimport althttp \"net/http\"\nfunc Foo(r *althttp.Request) {}"
	funcDecl, imports := parseFuncWithImports(t, source)
	data := newFuncTemplateData(funcDecl, nil, imports, "h1")

	v, err := data.FuncArgumentOfType("*net/http.Request")
	require.NoError(t, err)
	assert.Equal(t, "r", v, "althttp is an alias for net/http, so it must match *net/http.Request")
}

func TestFuncTemplateData_FuncArgumentOfTypeDisambiguatesSharedTail(t *testing.T) {
	source := "package main\nimport \"text/template\"\nfunc Foo(t *template.Template) {}"
	funcDecl, imports := parseFuncWithImports(t, source)
	data := newFuncTemplateData(funcDecl, nil, imports, "h1")

	v, err := data.FuncArgumentOfType("*html/template.Template")
	require.NoError(t, err)
	assert.Empty(
		t, v, "text/template.Template must not match html/template.Template despite sharing the tail \"template\"",
	)

	v, err = data.FuncArgumentOfType("*text/template.Template")
	require.NoError(t, err)
	assert.Equal(t, "t", v)
}

func TestFuncTemplateData_FuncArgumentOfTypeExcludesReceiver(t *testing.T) {
	funcDecl := parseFunc(t, "package main\ntype T struct{}\nfunc (t T) Foo(x int) {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	v, err := data.FuncArgumentOfType("T")
	require.NoError(t, err)
	assert.Empty(t, v, "the receiver is not part of FuncArgumentOfType's search space")

	v, err = data.FuncArgumentOfType("int")
	require.NoError(t, err)
	assert.Equal(t, "x", v)
}

func TestFuncTemplateData_FuncArgumentOfTypeInvalidType(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo(a int) {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	_, err := data.FuncArgumentOfType("[]")
	require.Error(t, err)
}

func TestFuncTemplateData_FuncReturnOfType(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo() (int, error) { return 0, nil }")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	v, err := data.FuncReturnOfType("error")
	require.NoError(t, err)
	assert.Equal(t, "_unnamedRetVal_h1_1", v)

	v, err = data.FuncReturnOfType("string")
	require.NoError(t, err)
	assert.Empty(t, v)
}

func TestFuncTemplateData_FuncReturnOfTypeNoResults(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo() {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	v, err := data.FuncReturnOfType("error")
	require.NoError(t, err)
	assert.Empty(t, v)
}

func TestFuncTemplateData_FuncReturnOfTypeInvalidType(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo() (int, error) { return 0, nil }")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	_, err := data.FuncReturnOfType("[]")
	require.Error(t, err)
}

// TestFuncTemplateData_PredeclaredTypeShadow covers issue #2167 for the
// FuncReturnOfType helper: a return type that only shares its name with a
// predeclared type must not be selected.
func TestFuncTemplateData_PredeclaredTypeShadow(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		funcName string
		want     string
	}{
		{
			name:     "direct type parameter",
			src:      "package main\nfunc shadow[error any](v error) error { return v }",
			funcName: "shadow",
		},
		{
			name:     "receiver type parameter",
			src:      "package main\ntype box[T any] struct{ v T }\nfunc (b box[error]) get() error { return b.v }",
			funcName: "get",
		},
		{
			name:     "package declared type",
			src:      "package main\ntype error int\nfunc own() error { return 0 }",
			funcName: "own",
		},
		{
			name:     "real predeclared error",
			src:      "package main\nfunc real() error { return nil }",
			funcName: "real",
			want:     "_unnamedRetVal_h1_0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := parseFile(t, tt.src)
			funcDecl := findFuncDeclInFile(t, root, tt.funcName)
			data := newFuncTemplateData(funcDecl, nil, nil, "h1", root)
			got, err := data.FuncReturnOfType("error")
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFuncTemplateData_DirectiveArgs(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo() {}")
	args := []ast.DirectiveArg{{Key: "span.name", Value: "my-op"}, {Key: "tag", Value: "v1"}}
	data := newFuncTemplateData(funcDecl, args, nil, "h1")

	assert.Equal(t, args, data.DirectiveArgs())
	assert.Equal(t, "my-op", data.DirectiveArg("span.name"))
	assert.Equal(t, "v1", data.DirectiveArg("tag"))
	assert.Empty(t, data.DirectiveArg("missing"))
}

func TestFuncTemplateData_Receiver(t *testing.T) {
	funcDecl := parseFunc(t, "package main\ntype T struct{}\nfunc (t T) Foo(x int) {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	v, err := data.Receiver()
	require.NoError(t, err)
	assert.Equal(t, "t", v)
}

func TestFuncTemplateData_ReceiverBlankName(t *testing.T) {
	funcDecl := parseFunc(t, "package main\ntype T struct{}\nfunc (_ T) Foo(x int) {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	v, err := data.Receiver()
	require.NoError(t, err)
	assert.Equal(t, "_ignoredParam_h1_0", v)
}

func TestFuncTemplateData_ReceiverUnnamed(t *testing.T) {
	funcDecl := parseFunc(t, "package main\ntype T struct{}\nfunc (T) Foo(x int) {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	v, err := data.Receiver()
	require.NoError(t, err)
	assert.Equal(t, "_ignoredParam_h1_0", v)
}

func TestFuncTemplateData_ReceiverNoReceiver(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo(x int) {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	_, err := data.Receiver()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no receiver")
}

func TestFuncTemplateData_ReceiverThenFuncArgumentStillExcludesReceiver(t *testing.T) {
	funcDecl := parseFunc(t, "package main\ntype T struct{}\nfunc (t T) Foo(x int) {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	recv, err := data.Receiver()
	require.NoError(t, err)
	assert.Equal(t, "t", recv)

	v, err := data.FuncArgument(0)
	require.NoError(t, err)
	assert.Equal(t, "x", v)
}

func TestFuncTemplateData_DirectiveArgsEmpty(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo() {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	assert.Empty(t, data.DirectiveArgs())
	assert.Empty(t, data.DirectiveArg("span.name"))
}

func TestFuncTemplateData_FuncArgumentOfTypeComposite(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo(n int, body []byte, opts map[string]any) {}")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	v, err := data.FuncArgumentOfType("[]byte")
	require.NoError(t, err)
	assert.Equal(t, "body", v)

	v, err = data.FuncArgumentOfType("map[string]any")
	require.NoError(t, err)
	assert.Equal(t, "opts", v)

	v, err = data.FuncArgumentOfType("[]string")
	require.NoError(t, err)
	assert.Empty(t, v)
}

func TestFuncTemplateData_FuncReturnOfTypeComposite(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo() ([]byte, error) { return nil, nil }")
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")

	v, err := data.FuncReturnOfType("[]byte")
	require.NoError(t, err)
	assert.Equal(t, "_unnamedRetVal_h1_0", v)

	v, err = data.FuncReturnOfType("[]int")
	require.NoError(t, err)
	assert.Empty(t, v)
}

func TestMaskedFuncTemplateData_CoversAndMasksTargets(t *testing.T) {
	funcDecl := parseFunc(t, `package main
func Foo(a int, b error) (int, error) { return a, b }
`)
	data := newFuncTemplateData(funcDecl, nil, nil, "h1")
	assert.Empty(t, data.recordTargetIdent(""))

	masked := &maskedFuncTemplateData{
		funcTemplateData: data,
		placeholder:      "__otelcTargetIdent",
	}

	ret, err := masked.FuncReturn(0)
	require.NoError(t, err)
	assert.Equal(t, "__otelcTargetIdent", ret)

	argByType, err := masked.FuncArgumentOfType("int")
	require.NoError(t, err)
	assert.Equal(t, "__otelcTargetIdent", argByType)

	missingArgByType, err := masked.FuncArgumentOfType("string")
	require.NoError(t, err)
	assert.Empty(t, missingArgByType)

	retByType, err := masked.FuncReturnOfType("error")
	require.NoError(t, err)
	assert.Equal(t, "__otelcTargetIdent", retByType)

	missingRetByType, err := masked.FuncReturnOfType("string")
	require.NoError(t, err)
	assert.Empty(t, missingRetByType)

	argImpl, err := masked.FuncArgumentThatImplements("error")
	require.NoError(t, err)
	assert.Equal(t, "__otelcTargetIdent", argImpl)

	retImpl, err := masked.FuncReturnThatImplements("error")
	require.NoError(t, err)
	assert.Equal(t, "__otelcTargetIdent", retImpl)
}
