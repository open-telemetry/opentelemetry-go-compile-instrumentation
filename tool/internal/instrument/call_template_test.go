// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"go/token"
	"testing"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	toolast "go.opentelemetry.io/otelc/tool/internal/ast"
)

func TestNewCallTemplate_Success(t *testing.T) {
	text := "wrapper({{ . }})"

	tmpl, err := newCallTemplate(text)

	require.NoError(t, err)
	assert.NotNil(t, tmpl)
	assert.Equal(t, text, tmpl.String())
}

func TestNewCallTemplate_InvalidSyntax(t *testing.T) {
	text := "wrapper({{ .Field )" // Invalid template syntax - missing closing }}

	tmpl, err := newCallTemplate(text)

	require.Error(t, err)
	assert.Nil(t, tmpl)
	assert.Contains(t, err.Error(), "failed to parse template")
}

func TestNewCallTemplate_InvalidSyntaxKeepsCause(t *testing.T) {
	tmpl, err := newCallTemplate("wrapper({{ .CallArgument foo }})")

	require.Error(t, err)
	assert.Nil(t, tmpl)
	assert.Contains(t, err.Error(), `function "foo" not defined`)
}

func TestNewCallTemplate_EmptyTemplate(t *testing.T) {
	text := ""

	tmpl, err := newCallTemplate(text)

	require.NoError(t, err)
	assert.NotNil(t, tmpl)
	assert.Equal(t, text, tmpl.String())
}

func TestCallTemplateData_FuncName(t *testing.T) {
	t.Run("no enclosing function errors", func(t *testing.T) {
		d := &callTemplateData{}

		_, err := d.FuncName()

		require.Error(t, err)
		assert.Contains(t, err.Error(), "no enclosing function is available")
	})

	t.Run("delegates to enclosing function", func(t *testing.T) {
		enclosing := parseFunc(t, "package main\nfunc Handler() {}")
		d := &callTemplateData{enclosing: newFuncTemplateData(enclosing, nil, nil, "")}

		name, err := d.FuncName()

		require.NoError(t, err)
		assert.Equal(t, "Handler", name)
	})
}

func TestCallTemplateData_FuncArgument(t *testing.T) {
	t.Run("no enclosing function errors", func(t *testing.T) {
		d := &callTemplateData{}

		_, err := d.FuncArgument(0)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "no enclosing function is available")
	})

	t.Run("delegates to enclosing function", func(t *testing.T) {
		enclosing := parseFunc(t, "package main\nfunc Handler(name string) {}")
		d := &callTemplateData{enclosing: newFuncTemplateData(enclosing, nil, nil, "")}

		arg, err := d.FuncArgument(0)

		require.NoError(t, err)
		assert.Equal(t, "name", arg)
	})
}

func TestCallTemplateData_FuncReturn(t *testing.T) {
	t.Run("no enclosing function errors", func(t *testing.T) {
		d := &callTemplateData{}

		_, err := d.FuncReturn(0)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "no enclosing function is available")
	})

	t.Run("delegates to enclosing function", func(t *testing.T) {
		enclosing := parseFunc(t, "package main\nfunc Handler() (err error) { return nil }")
		d := &callTemplateData{enclosing: newFuncTemplateData(enclosing, nil, nil, "")}

		ret, err := d.FuncReturn(0)

		require.NoError(t, err)
		assert.Equal(t, "err", ret)
	})
}

func TestCallTemplateData_FuncArgumentCount(t *testing.T) {
	t.Run("no enclosing function errors", func(t *testing.T) {
		d := &callTemplateData{}

		_, err := d.FuncArgumentCount()

		require.Error(t, err)
		assert.Contains(t, err.Error(), "no enclosing function is available")
	})

	t.Run("delegates to enclosing function", func(t *testing.T) {
		enclosing := parseFunc(t, "package main\nfunc Handler(a, b string) {}")
		d := &callTemplateData{enclosing: newFuncTemplateData(enclosing, nil, nil, "")}

		count, err := d.FuncArgumentCount()

		require.NoError(t, err)
		assert.Equal(t, 2, count)
	})
}

func TestCallTemplateData_FuncReturnCount(t *testing.T) {
	t.Run("no enclosing function errors", func(t *testing.T) {
		d := &callTemplateData{}

		_, err := d.FuncReturnCount()

		require.Error(t, err)
		assert.Contains(t, err.Error(), "no enclosing function is available")
	})

	t.Run("delegates to enclosing function", func(t *testing.T) {
		enclosing := parseFunc(t, "package main\nfunc Handler() (int, error) { return 0, nil }")
		d := &callTemplateData{enclosing: newFuncTemplateData(enclosing, nil, nil, "")}

		count, err := d.FuncReturnCount()

		require.NoError(t, err)
		assert.Equal(t, 2, count)
	})
}

func TestCallTemplateData_Receiver(t *testing.T) {
	t.Run("no enclosing function errors", func(t *testing.T) {
		d := &callTemplateData{}

		_, err := d.Receiver()

		require.Error(t, err)
		assert.Contains(t, err.Error(), "no enclosing function is available")
	})

	t.Run("enclosing function without receiver errors", func(t *testing.T) {
		enclosing := parseFunc(t, "package main\nfunc Handler() {}")
		d := &callTemplateData{enclosing: newFuncTemplateData(enclosing, nil, nil, "")}

		_, err := d.Receiver()

		require.Error(t, err)
		assert.Contains(t, err.Error(), "no receiver")
	})

	t.Run("delegates to enclosing function", func(t *testing.T) {
		enclosing := parseFunc(t, "package main\ntype T struct{}\nfunc (t T) Handler() {}")
		d := &callTemplateData{enclosing: newFuncTemplateData(enclosing, nil, nil, "")}

		recv, err := d.Receiver()

		require.NoError(t, err)
		assert.Equal(t, "t", recv)
	})
}

func TestCallTemplateData_FuncReturnOfType(t *testing.T) {
	t.Run("no enclosing function gives no match", func(t *testing.T) {
		d := &callTemplateData{}

		ret, err := d.FuncReturnOfType("error")

		require.NoError(t, err)
		assert.Empty(t, ret)
	})

	t.Run("delegates to enclosing function", func(t *testing.T) {
		enclosing := parseFunc(t, "package main\nfunc Handler() (err error) { return nil }")
		d := &callTemplateData{enclosing: newFuncTemplateData(enclosing, nil, nil, "")}

		ret, err := d.FuncReturnOfType("error")

		require.NoError(t, err)
		assert.Equal(t, "err", ret)
	})
}

func TestCompileExpression_ReceiverWithEnclosingMethod(t *testing.T) {
	tmpl, err := newCallTemplate("traced({{ .Receiver }}, {{ . }})")
	require.NoError(t, err)

	enclosing := parseFunc(t, "package main\ntype T struct{}\nfunc (t T) Handler() {}")
	originalCall := &dst.CallExpr{Fun: &dst.Ident{Name: "funcCall"}}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, enclosing, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	require.Len(t, resultCall.Args, 2)
	recvArg, ok := resultCall.Args[0].(*dst.Ident)
	require.True(t, ok, "expected *dst.Ident, got %T", resultCall.Args[0])
	assert.Equal(t, "t", recvArg.Name)
}

func TestCallTemplateData_CallArgumentCount(t *testing.T) {
	t.Run("not a call errors", func(t *testing.T) {
		d := &callTemplateData{}

		_, err := d.CallArgumentCount()

		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires the wrapped expression to be a function call")
	})

	t.Run("returns number of call arguments", func(t *testing.T) {
		d := &callTemplateData{
			isCall:   true,
			callArgs: []dst.Expr{&dst.Ident{Name: "a"}, &dst.Ident{Name: "b"}, &dst.Ident{Name: "c"}},
		}

		count, err := d.CallArgumentCount()

		require.NoError(t, err)
		assert.Equal(t, 3, count)
	})

	t.Run("zero arguments", func(t *testing.T) {
		d := &callTemplateData{isCall: true}

		count, err := d.CallArgumentCount()

		require.NoError(t, err)
		assert.Equal(t, 0, count)
	})
}

func TestCompileExpression_FuncArgumentWithEnclosingFunc(t *testing.T) {
	tmpl, err := newCallTemplate("traced({{ .FuncArgument 0 }}, {{ . }})")
	require.NoError(t, err)

	enclosing := parseFunc(t, "package main\nfunc Handler(name string) {}")
	originalCall := &dst.CallExpr{Fun: &dst.Ident{Name: "funcCall"}}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, enclosing, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	require.Len(t, resultCall.Args, 2)
	nameArg, ok := resultCall.Args[0].(*dst.Ident)
	require.True(t, ok, "expected *dst.Ident, got %T", resultCall.Args[0])
	assert.Equal(t, "name", nameArg.Name)
}

func TestCompileExpression_FuncReturnWithEnclosingFunc(t *testing.T) {
	tmpl, err := newCallTemplate("wrap({{ .FuncReturn 0 }}, {{ . }})")
	require.NoError(t, err)

	enclosing := parseFunc(t, "package main\nfunc Handler() (result string) { return result }")
	originalCall := &dst.CallExpr{Fun: &dst.Ident{Name: "funcCall"}}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, enclosing, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	require.Len(t, resultCall.Args, 2)
	retArg, ok := resultCall.Args[0].(*dst.Ident)
	require.True(t, ok, "expected *dst.Ident, got %T", resultCall.Args[0])
	assert.Equal(t, "result", retArg.Name,
		"the marker added at render time must be stripped, leaving the result's real name")
}

func TestCompileExpression_FuncReturnOutOfRange(t *testing.T) {
	tmpl, err := newCallTemplate("wrap({{ .FuncReturn 5 }})")
	require.NoError(t, err)

	enclosing := parseFunc(t, "package main\nfunc Handler() (result string) { return result }")
	originalCall := &dst.CallExpr{Fun: &dst.Ident{Name: "funcCall"}}

	_, _, err = tmpl.compileExpression(originalCall, callSite{}, enclosing, nil, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "FuncReturn index 5 out of range [0, 1)")
}

func TestCompileExpression_FuncTagWithoutEnclosingFuncErrors(t *testing.T) {
	tmpl, err := newCallTemplate("traced({{ .FuncName }})")
	require.NoError(t, err)

	originalCall := &dst.CallExpr{Fun: &dst.Ident{Name: "funcCall"}}

	_, _, err = tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no enclosing function is available")
}

func TestCompileExpression_FuncArgumentOfType_Found(t *testing.T) {
	tmpl, err := newCallTemplate(`traced({{ .FuncArgumentOfType "context.Context" }}, {{ . }})`)
	require.NoError(t, err)

	enclosing := parseFunc(t, "package main\nfunc Handler(ctx context.Context, name string) {}")
	originalCall := &dst.CallExpr{Fun: &dst.Ident{Name: "funcCall"}}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, enclosing, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	require.Len(t, resultCall.Args, 2)
	argIdent, ok := resultCall.Args[0].(*dst.Ident)
	require.True(t, ok, "expected *dst.Ident, got %T", resultCall.Args[0])
	assert.Equal(t, "ctx", argIdent.Name)
}

func TestCompileExpression_FuncArgumentOfType_NotFound(t *testing.T) {
	tmpl, err := newCallTemplate(`wrap("{{ .FuncArgumentOfType "io.Reader" }}", {{ . }})`)
	require.NoError(t, err)

	enclosing := parseFunc(t, "package main\nfunc Handler(ctx context.Context, name string) {}")
	originalCall := &dst.CallExpr{Fun: &dst.Ident{Name: "funcCall"}}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, enclosing, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	require.Len(t, resultCall.Args, 2)
	lit, ok := resultCall.Args[0].(*dst.BasicLit)
	require.True(t, ok, "expected *dst.BasicLit, got %T", resultCall.Args[0])
	assert.Equal(t, `""`, lit.Value)
}

func TestCompileExpression_FuncArgumentOfType_SkipsUnsupportedParamTypes(t *testing.T) {
	tmpl, err := newCallTemplate(`traced({{ .FuncArgumentOfType "context.Context" }}, {{ . }})`)
	require.NoError(t, err)

	// data []byte has a type shape (slice) that MatchesTypeName cannot
	// compare against a plain type-name filter
	enclosing := parseFunc(t, "package main\nfunc Handler(data []byte, ctx context.Context) {}")
	originalCall := &dst.CallExpr{Fun: &dst.Ident{Name: "funcCall"}}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, enclosing, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	require.Len(t, resultCall.Args, 2)
	argIdent, ok := resultCall.Args[0].(*dst.Ident)
	require.True(t, ok, "expected *dst.Ident, got %T", resultCall.Args[0])
	assert.Equal(t, "ctx", argIdent.Name)
}

func TestCompileExpression_FuncArgumentOfType_NoEnclosingFuncMatchesNothing(t *testing.T) {
	tmpl, err := newCallTemplate(`traced({{ .FuncArgumentOfType "context.Context" }}{{ . }})`)
	require.NoError(t, err)

	originalCall := &dst.CallExpr{Fun: &dst.Ident{Name: "funcCall"}}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	require.Len(t, resultCall.Args, 1, "only the wrapped call is left")
}

func TestCompileExpression_FuncReturnOfType_Found(t *testing.T) {
	tmpl, err := newCallTemplate(`traced({{ .FuncReturnOfType "error" }}, {{ . }})`)
	require.NoError(t, err)

	enclosing := parseFunc(t, "package main\nfunc Handler() (err error) { return nil }")
	originalCall := &dst.CallExpr{Fun: &dst.Ident{Name: "funcCall"}}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, enclosing, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	require.Len(t, resultCall.Args, 2)
	argIdent, ok := resultCall.Args[0].(*dst.Ident)
	require.True(t, ok, "expected *dst.Ident, got %T", resultCall.Args[0])
	assert.Equal(t, "err", argIdent.Name)
}

func TestCompileExpression_FuncReturnOfType_NoEnclosingFuncMatchesNothing(t *testing.T) {
	tmpl, err := newCallTemplate(`traced({{ .FuncReturnOfType "error" }}{{ . }})`)
	require.NoError(t, err)

	originalCall := &dst.CallExpr{Fun: &dst.Ident{Name: "funcCall"}}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	require.Len(t, resultCall.Args, 1, "only the wrapped call is left")
}

func TestCallTemplateData_ThatImplementsWithoutEnclosingFunc(t *testing.T) {
	d := &callTemplateData{}

	arg, err := d.FuncArgumentThatImplements("context.Context")
	require.NoError(t, err)
	assert.Empty(t, arg)

	ret, err := d.FuncReturnThatImplements("error")
	require.NoError(t, err)
	assert.Empty(t, ret)
}

// funcLitSite returns the call site of a call inside the first function
// literal of src, along with the literal.
func funcLitSite(t *testing.T, src string) (callSite, *dst.FuncDecl) {
	t.Helper()
	file := parseFile(t, src)
	var lit *dst.FuncLit
	dst.Inspect(file, func(node dst.Node) bool {
		if l, ok := node.(*dst.FuncLit); ok && lit == nil {
			lit = l
		}
		return true
	})
	require.NotNil(t, lit, "source has no function literal")
	var decl *dst.FuncDecl
	for _, d := range file.Decls {
		if fd, ok := d.(*dst.FuncDecl); ok {
			decl = fd
		}
	}
	return callSite{lit: lit}, decl
}

func TestCompileExpression_FuncLiteralOverridesDeclaration(t *testing.T) {
	site, decl := funcLitSite(t, `package main

import "context"

func Outer(ctx context.Context) {
	_ = func(inner context.Context, n int) {}
}
`)
	tmpl, err := newCallTemplate(
		`traced({{ .FuncArgumentOfType "context.Context" }}, {{ .FuncArgumentCount }}, "{{ .FuncName }}", {{ . }})`)
	require.NoError(t, err)
	originalCall := &dst.CallExpr{Fun: &dst.Ident{Name: "funcCall"}}

	result, _, err := tmpl.compileExpression(originalCall, site, decl, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	require.Len(t, resultCall.Args, 4)
	assert.Equal(t, "inner", resultCall.Args[0].(*dst.Ident).Name)
	assert.Equal(t, "2", resultCall.Args[1].(*dst.BasicLit).Value)
	assert.Equal(t, `""`, resultCall.Args[2].(*dst.BasicLit).Value)
}

func TestCompileExpression_FuncLiteralWithoutDeclaration(t *testing.T) {
	site, _ := funcLitSite(t, `package main

import "context"

var handler = func(ctx context.Context) {}
`)
	tmpl, err := newCallTemplate(`traced({{ .FuncArgument 0 }}, {{ . }})`)
	require.NoError(t, err)
	originalCall := &dst.CallExpr{Fun: &dst.Ident{Name: "funcCall"}}

	result, _, err := tmpl.compileExpression(originalCall, site, nil, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	assert.Equal(t, "ctx", resultCall.Args[0].(*dst.Ident).Name)
}

func TestCallTemplateData_ReceiverInFuncLiteral(t *testing.T) {
	t.Run("a literal in a method uses the method receiver", func(t *testing.T) {
		site, decl := funcLitSite(t, `package main

type T struct{}

func (t *T) Run() {
	_ = func() {}
}
`)
		tmpl, err := newCallTemplate(`traced({{ .Receiver }}, {{ . }})`)
		require.NoError(t, err)
		originalCall := &dst.CallExpr{Fun: &dst.Ident{Name: "funcCall"}}

		result, _, err := tmpl.compileExpression(originalCall, site, decl, nil, nil)

		require.NoError(t, err)
		assert.Equal(t, "t", result.(*dst.CallExpr).Args[0].(*dst.Ident).Name)
	})

	t.Run("a literal in a plain function has no receiver", func(t *testing.T) {
		site, decl := funcLitSite(t, `package main

func Run() {
	_ = func() {}
}
`)
		tmpl, err := newCallTemplate(`traced({{ .Receiver }}, {{ . }})`)
		require.NoError(t, err)
		originalCall := &dst.CallExpr{Fun: &dst.Ident{Name: "funcCall"}}

		_, _, err = tmpl.compileExpression(originalCall, site, decl, nil, nil)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "no receiver")
	})
}

func TestCompileExpression_CallArgumentIsWrappedCallNotEnclosingFunc(t *testing.T) {
	tmpl, err := newCallTemplate("traced({{ .CallArgument 0 }}, {{ .FuncArgument 0 }}, {{ . }})")
	require.NoError(t, err)

	enclosing := parseFunc(t, "package main\nfunc Handler(outerParam string) {}")
	originalCall := &dst.CallExpr{
		Fun:  &dst.Ident{Name: "getValue"},
		Args: []dst.Expr{&dst.Ident{Name: "innerArg"}},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, enclosing, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	require.Len(t, resultCall.Args, 3)

	callArg, ok := resultCall.Args[0].(*dst.Ident)
	require.True(t, ok, "expected *dst.Ident, got %T", resultCall.Args[0])
	assert.Equal(t, "innerArg", callArg.Name, "CallArgument must resolve to the wrapped call's own argument")

	funcArg, ok := resultCall.Args[1].(*dst.Ident)
	require.True(t, ok, "expected *dst.Ident, got %T", resultCall.Args[1])
	assert.Equal(t, "outerParam", funcArg.Name, "FuncArgument must resolve to the enclosing function's parameter")
}

func TestCompileExpression_WithoutDotExpression(t *testing.T) {
	tmpl, err := newCallTemplate(`replacement({{ .CallArgumentCount }}, {{ .CallArgument 0 }})`)
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun:  &dst.Ident{Name: "sideEffectingCall"},
		Args: []dst.Expr{&dst.Ident{Name: "a"}, &dst.Ident{Name: "b"}},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	require.Len(t, resultCall.Args, 2)
	countLit, ok := resultCall.Args[0].(*dst.BasicLit)
	require.True(t, ok, "expected *dst.BasicLit, got %T", resultCall.Args[0])
	assert.Equal(t, "2", countLit.Value,
		"CallArgumentCount must still resolve even without referencing the call itself")
}

func TestCompileExpression_NoPlaceholderRendered(t *testing.T) {
	tests := []struct {
		name string
		text string
	}{
		{name: "CallArgument in false branch", text: `{{ if false }}{{ .CallArgument 0 }}{{ end }}replacement()`},
		{name: "CallArgument in comment", text: `{{/* .CallArgument 0 */}}replacement()`},
		{name: "dot in comment", text: `{{/* . */}}replacement()`},
		{name: "only CallArgumentCount", text: `replacement({{ .CallArgumentCount }})`},
		{name: "CallArguments in false branch", text: `{{ if false }}{{ .CallArguments }}{{ end }}replacement()`},
		{name: "CallReceiver in false branch", text: `{{ if false }}{{ .CallReceiver }}{{ end }}replacement()`},
		{name: "only CallFuncName", text: `replacement("{{ .CallFuncName }}")`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl, err := newCallTemplate(tt.text)
			require.NoError(t, err)

			originalCall := &dst.CallExpr{
				Fun:  &dst.Ident{Name: "f"},
				Args: []dst.Expr{&dst.Ident{Name: "a"}},
			}

			result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

			require.Error(t, err)
			assert.Nil(t, result)
			assert.Contains(t, err.Error(), "template output did not use {{ . }}, {{ .CallReceiver }}, "+
				"{{ .CallArguments }} or {{ .CallArgument N }}")
		})
	}

	t.Run("only CallMethodName", func(t *testing.T) {
		tmpl, err := newCallTemplate(`replacement("{{ .CallMethodName }}")`)
		require.NoError(t, err)

		result, _, err := tmpl.compileExpression(
			mustParseCall(t, `log.Info("a")`), callSite{methodCall: true}, nil, nil, nil,
		)

		require.Error(t, err)
		assert.Nil(t, result)
		assert.Contains(t, err.Error(), "template output did not use {{ . }}, {{ .CallReceiver }}, "+
			"{{ .CallArguments }} or {{ .CallArgument N }}")
	})
}

func TestCompileExpression_PerBranchDotUsage(t *testing.T) {
	tmpl, err := newCallTemplate(
		`{{- if .CallArgumentCount -}}` +
			`rebuilt({{ .CallArgument 0 }})` +
			`{{- else -}}` +
			`wrapped({{ . }})` +
			`{{- end -}}`,
	)
	require.NoError(t, err)

	t.Run("branch without dot drops the original call", func(t *testing.T) {
		originalCall := &dst.CallExpr{
			Fun:  &dst.Ident{Name: "getValue"},
			Args: []dst.Expr{&dst.Ident{Name: "a"}},
		}

		result, _, resErr := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)
		require.NoError(t, resErr)

		resultCall, ok := result.(*dst.CallExpr)
		require.True(t, ok, "expected *dst.CallExpr, got %T", result)
		fn, ok := resultCall.Fun.(*dst.Ident)
		require.True(t, ok)
		assert.Equal(t, "rebuilt", fn.Name)
	})

	t.Run("branch with dot requires it to survive", func(t *testing.T) {
		originalCall := &dst.CallExpr{
			Fun: &dst.Ident{Name: "getValue"},
		}

		result, _, resErr := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)
		require.NoError(t, resErr)

		resultCall, ok := result.(*dst.CallExpr)
		require.True(t, ok, "expected *dst.CallExpr, got %T", result)
		fn, ok := resultCall.Fun.(*dst.Ident)
		require.True(t, ok)
		assert.Equal(t, "wrapped", fn.Name)
		require.Len(t, resultCall.Args, 1)
		_, ok = resultCall.Args[0].(*dst.CallExpr)
		require.True(t, ok, "expected the original call to survive inside the wrapper")
	})
}

func TestCompileExpression_CallArgumentCount(t *testing.T) {
	tmpl, err := newCallTemplate("wrap({{ .CallArgumentCount }}, {{ . }})")
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun:  &dst.Ident{Name: "getValue"},
		Args: []dst.Expr{&dst.Ident{Name: "a"}, &dst.Ident{Name: "b"}},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	require.Len(t, resultCall.Args, 2)
	countLit, ok := resultCall.Args[0].(*dst.BasicLit)
	require.True(t, ok, "expected *dst.BasicLit, got %T", resultCall.Args[0])
	assert.Equal(t, "2", countLit.Value)
}

func TestCompileExpression_CallArgumentOutOfRange(t *testing.T) {
	tmpl, err := newCallTemplate("wrap({{ .CallArgument 5 }})")
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun:  &dst.Ident{Name: "f"},
		Args: []dst.Expr{&dst.Ident{Name: "a"}},
	}

	_, _, err = tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of range")
}

func TestCompileExpression_CallArgumentUnwrapsParens(t *testing.T) {
	tmpl, err := newCallTemplate("wrap({{ .CallArgument 0 }}, {{ .CallArgumentCount }}, {{ . }})")
	require.NoError(t, err)

	call := &dst.CallExpr{
		Fun:  &dst.Ident{Name: "f"},
		Args: []dst.Expr{&dst.Ident{Name: "a"}},
	}
	parenthesized := &dst.ParenExpr{X: call}

	result, _, err := tmpl.compileExpression(parenthesized, callSite{}, nil, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	require.Len(t, resultCall.Args, 3)
	arg, ok := resultCall.Args[0].(*dst.Ident)
	require.True(t, ok, "expected *dst.Ident, got %T", resultCall.Args[0])
	assert.Equal(t, "a", arg.Name)
	countLit, ok := resultCall.Args[1].(*dst.BasicLit)
	require.True(t, ok, "expected *dst.BasicLit, got %T", resultCall.Args[1])
	assert.Equal(t, "1", countLit.Value)
}

func TestCompileExpression_CallArgumentRequiresCallExpr(t *testing.T) {
	tmpl, err := newCallTemplate("wrap({{ .CallArgument 0 }})")
	require.NoError(t, err)

	nonCall := &dst.BasicLit{Kind: token.INT, Value: "5"}

	_, _, err = tmpl.compileExpression(nonCall, callSite{}, nil, nil, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "function call")
}

func TestCompileExpression_CallArgumentComplexExpression(t *testing.T) {
	tmpl, err := newCallTemplate("wrap({{ .CallArgument 0 }})")
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun: &dst.Ident{Name: "f"},
		Args: []dst.Expr{
			&dst.BinaryExpr{X: &dst.Ident{Name: "a"}, Op: token.ADD, Y: &dst.Ident{Name: "b"}},
		},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	require.Len(t, resultCall.Args, 1)
	arg, ok := resultCall.Args[0].(*dst.BinaryExpr)
	require.True(t, ok, "expected *dst.BinaryExpr, got %T", resultCall.Args[0])
	xIdent, ok := arg.X.(*dst.Ident)
	require.True(t, ok, "expected *dst.Ident, got %T", arg.X)
	assert.Equal(t, "a", xIdent.Name)
}

func TestCompileExpression_RuleAliasesSkipCallArgument(t *testing.T) {
	// The wrapped call's argument is spliced in as its original AST, so a
	// qualifier in it that shares a rule alias's name is kept as written and
	// is not reported as a use of the rule's import.
	tmpl, err := newCallTemplate("wrap.Sprint({{ .CallArgument 0 }})")
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun: &dst.SelectorExpr{X: &dst.Ident{Name: "http"}, Sel: &dst.Ident{Name: "Get"}},
		Args: []dst.Expr{
			&dst.CallExpr{
				Fun: &dst.SelectorExpr{X: &dst.Ident{Name: "traced"}, Sel: &dst.Ident{Name: "URL"}},
			},
		},
	}
	ruleImports := map[string]string{"wrap": "fmt", "traced": "example.com/traced"}

	result, aliases, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, ruleImports)

	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"wrap": true}, aliases,
		"only the template's own qualifiers are uses of the rule's imports")
	outer, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	outerSel, ok := outer.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", outer.Fun)
	assert.Equal(t, "wrap", outerSel.X.(*dst.Ident).Name, "the rule's own qualifier must be kept")
	require.Len(t, outer.Args, 1)
	argCall, ok := outer.Args[0].(*dst.CallExpr)
	require.True(t, ok, "expected the argument to stay a *dst.CallExpr, got %T", outer.Args[0])
	argSel, ok := argCall.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", argCall.Fun)
	assert.Equal(t, "traced", argSel.X.(*dst.Ident).Name, "the wrapped call's argument code must be kept")
}

func TestCompileExpression_CallArgumentSameIndexTwice(t *testing.T) {
	tmpl, err := newCallTemplate("combine({{ .CallArgument 0 }}, {{ .CallArgument 0 }})")
	require.NoError(t, err)

	// A selector has no side effects, so the template can use it twice.
	originalArg := &dst.SelectorExpr{X: &dst.Ident{Name: "cfg"}, Sel: &dst.Ident{Name: "Timeout"}}
	originalCall := &dst.CallExpr{
		Fun:  &dst.Ident{Name: "f"},
		Args: []dst.Expr{originalArg},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.NoError(t, err)
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)
	require.Len(t, resultCall.Args, 2)

	for i, arg := range resultCall.Args {
		sel, selOk := arg.(*dst.SelectorExpr)
		require.True(t, selOk, "expected *dst.SelectorExpr for arg %d, got %T", i, arg)
		assert.Equal(t, "Timeout", sel.Sel.Name)
		assert.NotSame(t, originalArg, sel,
			"each occurrence must receive its own AST copy")
	}
	assert.NotSame(t, resultCall.Args[0], resultCall.Args[1],
		"repeated occurrences of the same index must not share one AST")
}

func TestCompileExpression_CallArgumentOutOfRangeMessageUnchanged(t *testing.T) {
	tmpl, err := newCallTemplate("wrap({{ .CallArgument 1 }})")
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun:  &dst.Ident{Name: "f"},
		Args: []dst.Expr{&dst.Ident{Name: "a"}},
	}

	_, _, err = tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.Error(t, err)
	// The delegate validation keeps the original error text verbatim inside
	// text/template's own error wrapping.
	assert.Contains(t, err.Error(), "error calling CallArgument: CallArgument index 1 out of range [0, 1)")
}

func TestCompileExpression_CallArgumentPlaceholderNotReplaced(t *testing.T) {
	tmpl, err := newCallTemplate(`wrapper("{{ .CallArgument 0 }}")`)
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun:  &dst.Ident{Name: "f"},
		Args: []dst.Expr{&dst.Ident{Name: "a"}},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "did not contain expected placeholder expression for {{ .CallArgument 0 }}")
}

func TestCompileExpression_SimpleWrapping(t *testing.T) {
	tmpl, err := newCallTemplate("wrapper({{ . }})")
	require.NoError(t, err)

	// Create a simple call expression: funcCall()
	originalCall := &dst.CallExpr{
		Fun: &dst.Ident{Name: "funcCall"},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.NoError(t, err)
	assert.NotNil(t, result)

	// Verify it's a call expression
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", result)

	// Verify the outer wrapper function
	wrapperIdent, ok := resultCall.Fun.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "wrapper", wrapperIdent.Name)

	// Verify the original call is inside
	require.Len(t, resultCall.Args, 1)
	innerCall, ok := resultCall.Args[0].(*dst.CallExpr)
	require.True(t, ok)
	innerIdent, ok := innerCall.Fun.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "funcCall", innerIdent.Name)
}

func TestCompileExpression_IIFE(t *testing.T) {
	tmpl, err := newCallTemplate("(func() int { return {{ . }} })()")
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun: &dst.Ident{Name: "getValue"},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.NoError(t, err)
	assert.NotNil(t, result)

	// Verify it's a call expression (the IIFE invocation)
	_, ok := result.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr for IIFE, got %T", result)
}

func TestCompileExpression_MultiplePlaceholders(t *testing.T) {
	// Template with multiple {{ . }} occurrences
	tmpl, err := newCallTemplate("combine({{ . }}, {{ . }})")
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun: &dst.Ident{Name: "getValue"},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.NoError(t, err)
	assert.NotNil(t, result)

	// Verify it's a call expression
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok)

	// Verify both arguments are present
	assert.Len(t, resultCall.Args, 2)
}

func TestCompileExpression_InvalidGoSyntax(t *testing.T) {
	// Template that parses fine but produces invalid Go syntax
	tmpl, err := newCallTemplate("func {{ . }}") // "func" keyword without proper syntax
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun: &dst.Ident{Name: "test"},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "can not parse snippet")
}

func TestCompileExpression_ComplexNestedExpression(t *testing.T) {
	tmpl, err := newCallTemplate("outer(middle({{ . }}))")
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun: &dst.Ident{Name: "inner"},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.NoError(t, err)
	assert.NotNil(t, result)

	// Verify nested structure: outer(middle(inner()))
	outerCall, ok := result.(*dst.CallExpr)
	require.True(t, ok)
	assert.Equal(t, "outer", outerCall.Fun.(*dst.Ident).Name)

	require.Len(t, outerCall.Args, 1)
	middleCall, ok := outerCall.Args[0].(*dst.CallExpr)
	require.True(t, ok)
	assert.Equal(t, "middle", middleCall.Fun.(*dst.Ident).Name)

	require.Len(t, middleCall.Args, 1)
	innerCall, ok := middleCall.Args[0].(*dst.CallExpr)
	require.True(t, ok)
	assert.Equal(t, "inner", innerCall.Fun.(*dst.Ident).Name)
}

func TestCompileExpression_WithBinaryExpression(t *testing.T) {
	tmpl, err := newCallTemplate("{{ . }} + 1")
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun: &dst.Ident{Name: "getValue"},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.NoError(t, err)
	assert.NotNil(t, result)

	// Verify it's a binary expression
	binaryExpr, ok := result.(*dst.BinaryExpr)
	require.True(t, ok, "expected *dst.BinaryExpr, got %T", result)

	// Verify the left side is our call
	leftCall, ok := binaryExpr.X.(*dst.CallExpr)
	require.True(t, ok)
	assert.Equal(t, "getValue", leftCall.Fun.(*dst.Ident).Name)
}

func TestCompileExpression_SelectorExpression(t *testing.T) {
	tmpl, err := newCallTemplate("{{ . }}.Field")
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun: &dst.Ident{Name: "getStruct"},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.NoError(t, err)
	assert.NotNil(t, result)

	// Verify it's a selector expression
	selExpr, ok := result.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", result)
	assert.Equal(t, "Field", selExpr.Sel.Name)

	// Verify X is our call
	call, ok := selExpr.X.(*dst.CallExpr)
	require.True(t, ok)
	assert.Equal(t, "getStruct", call.Fun.(*dst.Ident).Name)
}

func TestCompileExpression_EmptyResult(t *testing.T) {
	// Template that produces nothing (empty expression)
	tmpl, err := newCallTemplate("")
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun: &dst.Ident{Name: "test"},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	// Should error because the function body is empty
	require.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "empty source")
}

func TestCompileExpression_WhitespaceOnlyResult(t *testing.T) {
	// A template producing only whitespace must be treated the same as an
	// empty result, not surfaced as an opaque parse error.
	tmpl, err := newCallTemplate("   \n\t  ")
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun: &dst.Ident{Name: "test"},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "empty source")
}

func TestCompileExpression_PlaceholderNotReplaced(t *testing.T) {
	tmpl, err := newCallTemplate(`wrapper("{{ . }}")`)
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun: &dst.Ident{Name: "test"},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "did not contain expected placeholder expression")
}

func TestCompileExpression_MultipleStatements(t *testing.T) {
	tmpl, err := newCallTemplate("first(); {{ . }}")
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun: &dst.Ident{Name: "test"},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	require.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "single expression statement")
}

func TestCompileExpression_NonExpressionStatement(t *testing.T) {
	// Template that produces a non-expression statement
	// This is tricky - we need something that parses as a statement but not as an expression
	tmpl, err := newCallTemplate("return")
	require.NoError(t, err)

	originalCall := &dst.CallExpr{
		Fun: &dst.Ident{Name: "test"},
	}

	result, _, err := tmpl.compileExpression(originalCall, callSite{}, nil, nil, nil)

	// Should error because it's not an expression statement
	require.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "expected expression statement")
}

func TestReplacePlaceholder_SingleOccurrence(t *testing.T) {
	// Create AST with _.PLACEHOLDER_0
	astWithPlaceholder := &dst.CallExpr{
		Fun: &dst.Ident{Name: "wrapper"},
		Args: []dst.Expr{
			&dst.SelectorExpr{
				X:   &dst.Ident{Name: "_"},
				Sel: &dst.Ident{Name: "PLACEHOLDER_0"},
			},
		},
	}

	// Create replacement node
	replacement := &dst.CallExpr{
		Fun: &dst.Ident{Name: "originalCall"},
	}

	// Replace
	result, replaced := replacePlaceholder(astWithPlaceholder, replacement)

	// Verify
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok)
	assert.True(t, replaced)
	assert.Equal(t, "wrapper", resultCall.Fun.(*dst.Ident).Name)

	require.Len(t, resultCall.Args, 1)
	replacedCall, ok := resultCall.Args[0].(*dst.CallExpr)
	require.True(t, ok)
	assert.Equal(t, "originalCall", replacedCall.Fun.(*dst.Ident).Name)
}

func TestReplacePlaceholder_MultipleOccurrences(t *testing.T) {
	// Create AST with two _.PLACEHOLDER_0 occurrences
	astWithPlaceholders := &dst.CallExpr{
		Fun: &dst.Ident{Name: "combine"},
		Args: []dst.Expr{
			&dst.SelectorExpr{
				X:   &dst.Ident{Name: "_"},
				Sel: &dst.Ident{Name: "PLACEHOLDER_0"},
			},
			&dst.SelectorExpr{
				X:   &dst.Ident{Name: "_"},
				Sel: &dst.Ident{Name: "PLACEHOLDER_0"},
			},
		},
	}

	replacement := &dst.Ident{Name: "value"}

	result, replaced := replacePlaceholder(astWithPlaceholders, replacement)

	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok)
	assert.True(t, replaced)
	require.Len(t, resultCall.Args, 2)

	// Both should be replaced
	arg1, ok := resultCall.Args[0].(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "value", arg1.Name)

	arg2, ok := resultCall.Args[1].(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "value", arg2.Name)
}

func TestReplacePlaceholder_NoPlaceholders(t *testing.T) {
	// Create AST without placeholders
	astWithoutPlaceholder := &dst.CallExpr{
		Fun: &dst.Ident{Name: "simpleCall"},
		Args: []dst.Expr{
			&dst.Ident{Name: "arg1"},
		},
	}

	replacement := &dst.Ident{Name: "shouldNotAppear"}

	result, replaced := replacePlaceholder(astWithoutPlaceholder, replacement)

	// Verify AST is unchanged
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok)
	assert.False(t, replaced)
	assert.Equal(t, "simpleCall", resultCall.Fun.(*dst.Ident).Name)

	require.Len(t, resultCall.Args, 1)
	arg, ok := resultCall.Args[0].(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "arg1", arg.Name)
}

func TestReplacePlaceholder_NestedStructure(t *testing.T) {
	// Create nested AST with placeholder deep inside
	astWithNested := &dst.CallExpr{
		Fun: &dst.Ident{Name: "outer"},
		Args: []dst.Expr{
			&dst.CallExpr{
				Fun: &dst.Ident{Name: "middle"},
				Args: []dst.Expr{
					&dst.SelectorExpr{
						X:   &dst.Ident{Name: "_"},
						Sel: &dst.Ident{Name: "PLACEHOLDER_0"},
					},
				},
			},
		},
	}

	replacement := &dst.Ident{Name: "innerValue"}

	result, replaced := replacePlaceholder(astWithNested, replacement)

	// Navigate to the nested location
	outerCall, ok := result.(*dst.CallExpr)
	require.True(t, ok)
	assert.True(t, replaced)

	middleCall, ok := outerCall.Args[0].(*dst.CallExpr)
	require.True(t, ok)

	innerValue, ok := middleCall.Args[0].(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "innerValue", innerValue.Name)
}

func TestReplacePlaceholder_WrongSelectorPrefix(t *testing.T) {
	// Create selector that looks like placeholder but has wrong prefix (x.PLACEHOLDER_0)
	astWithWrongPrefix := &dst.CallExpr{
		Fun: &dst.Ident{Name: "wrapper"},
		Args: []dst.Expr{
			&dst.SelectorExpr{
				X:   &dst.Ident{Name: "x"}, // Not "_"
				Sel: &dst.Ident{Name: "PLACEHOLDER_0"},
			},
		},
	}

	replacement := &dst.Ident{Name: "shouldNotReplace"}

	result, replaced := replacePlaceholder(astWithWrongPrefix, replacement)

	// Verify not replaced
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok)
	assert.False(t, replaced)

	selector, ok := resultCall.Args[0].(*dst.SelectorExpr)
	require.True(t, ok)
	assert.Equal(t, "x", selector.X.(*dst.Ident).Name)
	assert.Equal(t, "PLACEHOLDER_0", selector.Sel.Name)
}

func TestReplacePlaceholder_WrongSelectorName(t *testing.T) {
	// Create selector with right prefix but wrong name (_.OTHER)
	astWithWrongName := &dst.CallExpr{
		Fun: &dst.Ident{Name: "wrapper"},
		Args: []dst.Expr{
			&dst.SelectorExpr{
				X:   &dst.Ident{Name: "_"},
				Sel: &dst.Ident{Name: "OTHER"}, // Not "PLACEHOLDER_0"
			},
		},
	}

	replacement := &dst.Ident{Name: "shouldNotReplace"}

	result, replaced := replacePlaceholder(astWithWrongName, replacement)

	// Verify not replaced
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok)
	assert.False(t, replaced)

	selector, ok := resultCall.Args[0].(*dst.SelectorExpr)
	require.True(t, ok)
	assert.Equal(t, "_", selector.X.(*dst.Ident).Name)
	assert.Equal(t, "OTHER", selector.Sel.Name)
}

func TestReplacePlaceholder_ComplexAST(t *testing.T) {
	// Create complex AST with binary expressions, function calls, etc.
	astComplex := &dst.BinaryExpr{
		Op: 0, // placeholder for operator
		X: &dst.CallExpr{
			Fun: &dst.Ident{Name: "left"},
			Args: []dst.Expr{
				&dst.SelectorExpr{
					X:   &dst.Ident{Name: "_"},
					Sel: &dst.Ident{Name: "PLACEHOLDER_0"},
				},
			},
		},
		Y: &dst.CallExpr{
			Fun: &dst.Ident{Name: "right"},
			Args: []dst.Expr{
				&dst.BasicLit{Value: "42"},
			},
		},
	}

	replacement := &dst.Ident{Name: "replacedValue"}

	result, replaced := replacePlaceholder(astComplex, replacement)

	// Verify structure
	binaryExpr, ok := result.(*dst.BinaryExpr)
	require.True(t, ok)
	assert.True(t, replaced)

	leftCall, ok := binaryExpr.X.(*dst.CallExpr)
	require.True(t, ok)

	replacedIdent, ok := leftCall.Args[0].(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "replacedValue", replacedIdent.Name)

	// Right side should be unchanged
	rightCall, ok := binaryExpr.Y.(*dst.CallExpr)
	require.True(t, ok)
	assert.Equal(t, "right", rightCall.Fun.(*dst.Ident).Name)
}

func TestReplacePlaceholder_NonSelectorNode(t *testing.T) {
	// Create AST with non-selector nodes (should be ignored by replacer)
	astWithLiteral := &dst.CallExpr{
		Fun: &dst.Ident{Name: "wrapper"},
		Args: []dst.Expr{
			&dst.BasicLit{Value: "\"string\""},
			&dst.Ident{Name: "ident"},
		},
	}

	replacement := &dst.Ident{Name: "shouldNotAppear"}

	result, replaced := replacePlaceholder(astWithLiteral, replacement)

	// Verify unchanged
	resultCall, ok := result.(*dst.CallExpr)
	require.True(t, ok)
	assert.False(t, replaced)
	require.Len(t, resultCall.Args, 2)

	lit, ok := resultCall.Args[0].(*dst.BasicLit)
	require.True(t, ok)
	assert.Equal(t, "\"string\"", lit.Value)

	ident, ok := resultCall.Args[1].(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "ident", ident.Name)
}

func TestCompileExpression_UnknownTemplateTag(t *testing.T) {
	// text/template rejects an unrecognized bare identifier like "something"
	// at parse time (as an undefined function call), so newCallTemplate is
	// where the error now surfaces rather than compileExpression.
	_, err := newCallTemplate("wrapper({{ something }})")
	require.Error(t, err)
}

func TestParseGoExpression_NonExpressionStatement(t *testing.T) {
	_, err := parseGoExpression("return")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not parse as an expression statement")
}

func TestParseGoExpression_EmptyBody(t *testing.T) {
	_, err := parseGoExpression("")
	require.Error(t, err)
}

func TestParseGoTypeExpression_NoType(t *testing.T) {
	// "var _ = 1" has no explicit type on the value spec, so the parsed shape
	// must be rejected rather than silently producing a nil type.
	_, err := parseGoTypeExpression("= 1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected spec shape")
}

func TestParseGoExpression_Success(t *testing.T) {
	expr, err := parseGoExpression("grpc.WithInsecure()")
	require.NoError(t, err)

	call, ok := expr.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", expr)
	sel, ok := call.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
	assert.Equal(t, "WithInsecure", sel.Sel.Name)
}

func TestParseGoExpression_MultipleStatementsRejected(t *testing.T) {
	// Regression test: parseSnippetFuncDecl used to only look at the first
	// statement of the parsed body, silently discarding any statements after
	// it (e.g. "a(); b()" would parse as just "a()"). The shared
	// AstParser.ParseSnippet-backed implementation must reject this instead.
	_, err := parseGoExpression("a(); b()")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not parse as a single statement")
}

func TestParseGoTypeExpression_Success(t *testing.T) {
	typeExpr, err := parseGoTypeExpression("grpc.DialOption")
	require.NoError(t, err)

	sel, ok := typeExpr.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", typeExpr)
	assert.Equal(t, "DialOption", sel.Sel.Name)
}

func TestParseGoTypeExpression_MultipleStatementsRejected(t *testing.T) {
	// Regression test: mirrors TestParseGoExpression_MultipleStatementsRejected
	// for the type-string parsing path.
	_, err := parseGoTypeExpression("int\nvar y int")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not parse as a single statement")
}

// mustParseCall parses src as a call expression.
func mustParseCall(t *testing.T, src string) *dst.CallExpr {
	t.Helper()
	expr, err := parseGoExpression(src)
	require.NoError(t, err)
	call, ok := expr.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", expr)
	return call
}

// renderResult renders a compiled expression back to Go source text.
func renderResult(t *testing.T, expr dst.Expr) string {
	t.Helper()
	text, err := toolast.RenderExpr(expr)
	require.NoError(t, err)
	return text
}

func TestCallTemplateData_CallReceiver(t *testing.T) {
	t.Run("not a call errors", func(t *testing.T) {
		d := &callTemplateData{}

		_, err := d.CallReceiver()

		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires the wrapped expression to be a function call")
	})

	t.Run("call without receiver errors", func(t *testing.T) {
		d := &callTemplateData{isCall: true}

		_, err := d.CallReceiver()

		require.Error(t, err)
		assert.Contains(t, err.Error(), "CallReceiver is only available for a call matched by method_call")
	})

	t.Run("returns receiver source", func(t *testing.T) {
		call := mustParseCall(t, `getLogger().Info("x")`)
		d := &callTemplateData{isCall: true, callRecv: call.Fun.(*dst.SelectorExpr).X}

		recv, err := d.CallReceiver()

		require.NoError(t, err)
		assert.Equal(t, "getLogger()", recv)
	})
}

func TestCallTemplateData_CallArguments(t *testing.T) {
	tests := []struct {
		name string
		call string
		want string
	}{
		{name: "no arguments", call: "log.Sync()", want: ""},
		{name: "arguments", call: `log.Info("x", field("a"))`, want: `"x", field("a")`},
		{name: "spread", call: `log.Info("x", fields...)`, want: `"x", fields...`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			call := mustParseCall(t, tt.call)
			d := &callTemplateData{isCall: true, callArgs: call.Args, callEllipsis: call.Ellipsis}

			args, err := d.CallArguments()

			require.NoError(t, err)
			assert.Equal(t, tt.want, args)
		})
	}

	t.Run("not a call errors", func(t *testing.T) {
		d := &callTemplateData{}

		_, err := d.CallArguments()

		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires the wrapped expression to be a function call")
	})
}

func TestCompileExpression_CallReceiverAndCallArguments(t *testing.T) {
	tests := []struct {
		name    string
		call    string
		replace string
		want    string
	}{
		{
			name:    "arguments",
			call:    `log.Info("x", field("a"))`,
			replace: "{{ .CallReceiver }}.With(trace()...).Info({{ .CallArguments }})",
			want:    `log.With(trace()...).Info("x", field("a"))`,
		},
		{
			name:    "spread keeps the ellipsis",
			call:    `getLogger().Info("x", fields...)`,
			replace: "{{ .CallReceiver }}.With(trace()...).Info({{ .CallArguments }})",
			want:    `getLogger().With(trace()...).Info("x", fields...)`,
		},
		{
			name:    "no arguments",
			call:    `log.Sync()`,
			replace: "{{ .CallReceiver }}.With(trace()...).Sync({{ .CallArguments }})",
			want:    `log.With(trace()...).Sync()`,
		},
		{
			name:    "only arguments and none passed",
			call:    `log.Sync()`,
			replace: "flush({{ .CallArguments }})",
			want:    `flush()`,
		},
		{
			name:    "receiver only",
			call:    `s.log.Sync()`,
			replace: "flush({{ .CallReceiver }})",
			want:    `flush(s.log)`,
		},
		{
			name:    "arguments after other arguments",
			call:    `log.Info("x", fields...)`,
			replace: "info({{ .CallReceiver }}, {{ .CallArguments }})",
			want:    `info(log, "x", fields...)`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl, err := newCallTemplate(tt.replace)
			require.NoError(t, err)

			result, _, err := tmpl.compileExpression(
				mustParseCall(t, tt.call),
				callSite{methodCall: true},
				nil,
				nil,
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, tt.want, renderResult(t, result))
		})
	}
}

func TestCompileExpression_RuleAliasesSkipCallReceiver(t *testing.T) {
	tmpl, err := newCallTemplate("wrap.Wrap({{ .CallReceiver }}).Info({{ .CallArguments }})")
	require.NoError(t, err)

	result, aliases, err := tmpl.compileExpression(
		mustParseCall(t, `traced.Logger.Info(traced.Value)`),
		callSite{methodCall: true}, nil, nil, map[string]string{"wrap": "fmt", "traced": "example.com/traced"},
	)

	require.NoError(t, err)
	assert.Equal(t, `wrap.Wrap(traced.Logger).Info(traced.Value)`, renderResult(t, result))
	assert.Equal(t, map[string]bool{"wrap": true}, aliases,
		"the receiver and arguments are the target's code, not uses of the rule's imports")
}

func TestCompileExpression_CallReceiverWithoutMethodCallErrors(t *testing.T) {
	tmpl, err := newCallTemplate("{{ .CallReceiver }}.Info({{ .CallArguments }})")
	require.NoError(t, err)

	_, _, err = tmpl.compileExpression(mustParseCall(t, `log.Info("x")`), callSite{}, nil, nil, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "CallReceiver is only available for a call matched by method_call")
}

func TestCompileExpression_CallPartPlaceholderNotSwapped(t *testing.T) {
	tests := []struct {
		name    string
		replace string
		wantErr string
	}{
		{
			name:    "CallReceiver in a string literal",
			replace: `wrapper("{{ .CallReceiver }}")`,
			wantErr: "template output did not contain expected placeholder expression for {{ .CallReceiver }}",
		},
		{
			name:    "CallArguments in a string literal",
			replace: `wrapper({{ .CallReceiver }}, "{{ .CallArguments }}")`,
			wantErr: "template output did not contain expected placeholder expression for {{ .CallArguments }}",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl, err := newCallTemplate(tt.replace)
			require.NoError(t, err)

			_, _, err = tmpl.compileExpression(
				mustParseCall(t, `log.Info("x")`),
				callSite{methodCall: true},
				nil,
				nil,
				nil,
			)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestCompileExpression_CallArgumentsOnNonCallErrors(t *testing.T) {
	tmpl, err := newCallTemplate("f({{ .CallArguments }})")
	require.NoError(t, err)

	_, _, err = tmpl.compileExpression(&dst.BasicLit{Kind: token.INT, Value: "5"}, callSite{}, nil, nil, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "requires the wrapped expression to be a function call")
}

func TestCompileExpression_ReservedPlaceholderInTemplateText(t *testing.T) {
	// The template text names the receiver placeholder itself, in a rule
	// matched by function_call, so the call has no receiver.
	const replace = "(func() { use(_.CALLRECV, {{ .CallArguments }}) })()"
	tests := []struct {
		name     string
		deferred bool
		wantErr  string
	}{
		{
			name:    "plain call",
			wantErr: "template output uses _.CALLRECV, a name reserved for otelc placeholders",
		},
		{
			name:     "deferred call",
			deferred: true,
			wantErr:  `uses the argument 0 ("x") inside a function literal`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl, err := newCallTemplate(replace)
			require.NoError(t, err)

			_, _, err = tmpl.compileExpression(
				mustParseCall(t, `fmt.Println("x")`), callSite{deferred: tt.deferred}, nil, nil, nil,
			)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestCompileExpression_CallPartsEvaluation(t *testing.T) {
	tests := []struct {
		name     string
		call     string
		replace  string
		deferred bool
		wantErr  string
	}{
		{
			name:    "plain receiver used twice",
			call:    `log.Info(x)`,
			replace: "(func() { use({{ .CallReceiver }}); {{ . }} })()",
		},
		{
			name:    "plain receiver dropped",
			call:    `log.Info(x)`,
			replace: "other.Info({{ .CallArguments }})",
		},
		{
			name:    "side effect receiver used twice",
			call:    `getLogger().Info(x)`,
			replace: "(func() { use({{ .CallReceiver }}); {{ . }} })()",
			wantErr: "evaluates the receiver getLogger() 2 times",
		},
		{
			name:    "side effect receiver dropped",
			call:    `getLogger().Info(x)`,
			replace: "other.Info({{ .CallArguments }})",
			wantErr: "evaluates the receiver getLogger() 0 times",
		},
		{
			name:    "side effect argument used twice",
			call:    `log.Info(field())`,
			replace: "{{ .CallReceiver }}.Info({{ .CallArguments }}, {{ .CallArgument 0 }})",
			wantErr: "evaluates the argument 0 (field()) 2 times",
		},
		{
			name:    "side effect argument dropped",
			call:    `log.Info("x", field())`,
			replace: `{{ .CallReceiver }}.Info({{ .CallArgument 0 }})`,
			wantErr: "evaluates the argument 1 (field()) 0 times",
		},
		{
			name:    "side effect arguments reordered",
			call:    `log.Info(a(), b())`,
			replace: `{{ .CallReceiver }}.Info({{ .CallArgument 1 }}, {{ .CallArgument 0 }})`,
			wantErr: "evaluates the argument 1 (b()) before the argument 0 (a())",
		},
		{
			name:    "side effect receiver after arguments",
			call:    `getLogger().Info(a())`,
			replace: `info({{ .CallArguments }}, {{ .CallReceiver }})`,
			wantErr: "evaluates the argument 0 (a()) before the receiver getLogger()",
		},
		{
			name:     "deferred call rebuilt in place",
			call:     `log.Info(a())`,
			replace:  "{{ .CallReceiver }}.With(trace()...).Info({{ .CallArguments }})",
			deferred: true,
		},
		{
			name:     "deferred plain receiver in function literal",
			call:     `log.Info("x")`,
			replace:  "(func() { {{ .CallReceiver }}.Info({{ .CallArguments }}) })()",
			deferred: true,
			wantErr:  "uses the receiver log inside a function literal",
		},
		{
			name:     "deferred argument in function literal",
			call:     `log.Info(a())`,
			replace:  "info({{ .CallReceiver }}, func() { use({{ .CallArguments }}) })",
			deferred: true,
			wantErr:  "uses the argument 0 (a()) inside a function literal",
		},
		{
			name:     "deferred original call in function literal",
			call:     `log.Info("x")`,
			replace:  "info({{ .CallReceiver }}, func() { {{ . }} })",
			deferred: true,
			wantErr:  "uses the receiver log inside a function literal",
		},
		{
			name:    "selector receiver used twice",
			call:    `s.log.Info(x)`,
			replace: "(func() { use({{ .CallReceiver }}); {{ . }} })()",
		},
		{
			name:    "selector chain receiver used twice",
			call:    `a.b.c.Info(x)`,
			replace: "(func() { use({{ .CallReceiver }}); {{ . }} })()",
		},
		{
			name:    "parenthesized receiver used twice",
			call:    `(log).Info(x)`,
			replace: "(func() { use({{ .CallReceiver }}); {{ . }} })()",
		},
		{
			name:    "side effect argument with only CallArgument and the original call",
			call:    `log.Info(a())`,
			replace: "pair({{ .CallArgument 0 }}, {{ . }})",
			wantErr: "evaluates the argument 0 (a()) 2 times",
		},
		{
			name:    "side effect arguments reordered with only CallArgument",
			call:    `f(a(), b())`,
			replace: "g({{ .CallArgument 1 }}, {{ .CallArgument 0 }})",
			wantErr: "evaluates the argument 1 (b()) before the argument 0 (a())",
		},
		{
			name:     "deferred argument in function literal with only CallArgument",
			call:     `f(a())`,
			replace:  "g(func() { use({{ .CallArgument 0 }}) })",
			deferred: true,
			wantErr:  "uses the argument 0 (a()) inside a function literal",
		},
		{
			name:    "plain arguments reordered with only CallArgument",
			call:    `f(a, b)`,
			replace: "g({{ .CallArgument 1 }}, {{ .CallArgument 0 }})",
		},
		{
			name:    "function literal outside defer",
			call:    `getLogger().Info(a())`,
			replace: "(func() { {{ .CallReceiver }}.Info({{ .CallArguments }}) })()",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl, err := newCallTemplate(tt.replace)
			require.NoError(t, err)
			site := callSite{methodCall: true, deferred: tt.deferred}

			_, _, err = tmpl.compileExpression(mustParseCall(t, tt.call), site, nil, nil, nil)

			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestCompileExpression_EvaluationCheckSkippedWithOnlyOriginalCall(t *testing.T) {
	// The evaluation checks apply only to templates that use a call part.
	// {{ . }} alone keeps the original call as it is.
	tmpl, err := newCallTemplate("pair({{ . }}, {{ . }})")
	require.NoError(t, err)

	result, _, err := tmpl.compileExpression(
		mustParseCall(t, `log.Info(a())`),
		callSite{methodCall: true},
		nil,
		nil,
		nil,
	)

	require.NoError(t, err)
	assert.Equal(t, `pair(log.Info(a()), log.Info(a()))`, renderResult(t, result))
}

func TestCompileExpression_TargetNamesExcludedFromRuleAliases(t *testing.T) {
	src := `package main

type sink struct{}

func (s sink) Method(v any) {}

func (traced sink) WrapMethod() {
	outer := func(arg sink, rcv sink) {
		_ = http.Get("url")
	}
	outer(traced, traced)
}

func Run(traced sink) (res sink) {
	_ = http.Get("url")
	return res
}
`
	root, err := toolast.NewAstParser().ParseSource(src)
	require.NoError(t, err)
	runDecl := findFuncDeclInFile(t, root, "Run")
	wrapMethodDecl := findFuncDeclInFile(t, root, "WrapMethod")

	var nestedLit *dst.FuncLit
	dst.Inspect(wrapMethodDecl, func(n dst.Node) bool {
		if fl, ok := n.(*dst.FuncLit); ok {
			nestedLit = fl
			return false
		}
		return true
	})
	require.NotNil(t, nestedLit)

	ruleImports := map[string]string{"traced": "fmt"}

	t.Run("enclosing FuncArgument does not count as rule alias", func(t *testing.T) {
		tmpl, tmplErr := newCallTemplate(`{{ .FuncArgument 0 }}.Method({{ . }})`)
		require.NoError(t, tmplErr)

		_, aliases, compErr := tmpl.compileExpression(
			mustParseCall(t, `http.Get("url")`),
			callSite{},
			runDecl,
			nil,
			ruleImports,
		)

		require.NoError(t, compErr)
		assert.Empty(t, aliases)
	})

	t.Run("enclosing FuncArgumentOfType does not count as rule alias", func(t *testing.T) {
		tmpl, tmplErr := newCallTemplate(`{{ .FuncArgumentOfType "sink" }}.Method({{ . }})`)
		require.NoError(t, tmplErr)

		_, aliases, compErr := tmpl.compileExpression(
			mustParseCall(t, `http.Get("url")`),
			callSite{},
			runDecl,
			nil,
			ruleImports,
		)

		require.NoError(t, compErr)
		assert.Empty(t, aliases)
	})

	t.Run("enclosing Receiver from declaring method in closure does not count as rule alias", func(t *testing.T) {
		tmpl, tmplErr := newCallTemplate(`{{ .Receiver }}.Method({{ . }})`)
		require.NoError(t, tmplErr)

		_, aliases, compErr := tmpl.compileExpression(
			mustParseCall(t, `http.Get("url")`),
			callSite{lit: nestedLit},
			wrapMethodDecl,
			nil,
			ruleImports,
		)

		require.NoError(t, compErr)
		assert.Empty(t, aliases)
	})

	t.Run("rule alias written alongside target name is still reported", func(t *testing.T) {
		tmpl, tmplErr := newCallTemplate(`traced.Sprintf("%v", {{ .FuncArgument 0 }}.Method({{ . }}))`)
		require.NoError(t, tmplErr)

		_, aliases, compErr := tmpl.compileExpression(
			mustParseCall(t, `http.Get("url")`),
			callSite{},
			runDecl,
			nil,
			ruleImports,
		)

		require.NoError(t, compErr)
		assert.Equal(t, map[string]bool{"traced": true}, aliases)
	})
}

func TestCallTemplateData_CallMethodName(t *testing.T) {
	t.Run("not a call errors", func(t *testing.T) {
		d := &callTemplateData{}

		_, err := d.CallMethodName()

		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires the wrapped expression to be a function call")
	})

	t.Run("non-method call errors", func(t *testing.T) {
		tmpl, err := newCallTemplate("{{ . }}")
		require.NoError(t, err)
		d := tmpl.newCallTemplateData(mustParseCall(t, `http.Get("url")`), callSite{}, nil, nil)

		_, err = d.CallMethodName()

		require.Error(t, err)
		assert.Contains(t, err.Error(), "CallMethodName is only available for a call matched by method_call")
	})

	t.Run("returns method name for method_call", func(t *testing.T) {
		tmpl, err := newCallTemplate("{{ . }}")
		require.NoError(t, err)
		d := tmpl.newCallTemplateData(mustParseCall(t, `getLogger().Warn("x")`), callSite{methodCall: true}, nil, nil)

		name, err := d.CallMethodName()

		require.NoError(t, err)
		assert.Equal(t, "Warn", name)
	})
}

func TestCallTemplateData_CallFuncName(t *testing.T) {
	t.Run("not a call errors", func(t *testing.T) {
		d := &callTemplateData{}

		_, err := d.CallFuncName()

		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires the wrapped expression to be a function call")
	})

	t.Run("method_call errors", func(t *testing.T) {
		tmpl, err := newCallTemplate("{{ . }}")
		require.NoError(t, err)
		d := tmpl.newCallTemplateData(mustParseCall(t, `log.Info("x")`), callSite{methodCall: true}, nil, nil)

		_, err = d.CallFuncName()

		require.Error(t, err)
		assert.Contains(t, err.Error(), "CallFuncName is only available for a call matched by function_call")
	})

	t.Run("anonymous func literal call errors", func(t *testing.T) {
		tmpl, err := newCallTemplate("{{ . }}")
		require.NoError(t, err)
		d := tmpl.newCallTemplateData(mustParseCall(t, `func() {}()`), callSite{}, nil, nil)

		_, err = d.CallFuncName()

		require.Error(t, err)
		assert.Contains(t, err.Error(), "CallFuncName is only available for a call to a named function")
	})

	for _, tt := range []struct {
		name string
		call string
		want string
	}{
		{name: "qualified function call", call: `http.Get("url")`, want: "Get"},
		{name: "generic single type arg", call: `generic.Id[int](1)`, want: "Id"},
		{name: "generic multiple type args", call: `generic.Convert[int, string](1, fn)`, want: "Convert"},
		{name: "parenthesized callee", call: `(http.Head)("url")`, want: "Head"},
		{name: "unqualified identifier call", call: `Get("url")`, want: "Get"},
		{name: "unqualified generic call", call: `Id[int](1)`, want: "Id"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tmpl, err := newCallTemplate("{{ . }}")
			require.NoError(t, err)
			d := tmpl.newCallTemplateData(mustParseCall(t, tt.call), callSite{}, nil, nil)

			name, err := d.CallFuncName()

			require.NoError(t, err)
			assert.Equal(t, tt.want, name)
		})
	}
}

func TestCompileExpression_CallMethodNameAndCallFuncName(t *testing.T) {
	t.Run("rebuilds method call with CallMethodName", func(t *testing.T) {
		tmpl, err := newCallTemplate("{{ .CallReceiver }}.With(trace()...).{{ .CallMethodName }}({{ .CallArguments }})")
		require.NoError(t, err)

		for _, tt := range []struct {
			call string
			want string
		}{
			{call: `log.Debug("a", 1)`, want: `log.With(trace()...).Debug("a", 1)`},
			{call: `getLogger().Warn("b", fields...)`, want: `getLogger().With(trace()...).Warn("b", fields...)`},
			{call: `s.log.Sync()`, want: `s.log.With(trace()...).Sync()`},
		} {
			result, _, compErr := tmpl.compileExpression(
				mustParseCall(t, tt.call), callSite{methodCall: true}, nil, nil, nil,
			)
			require.NoError(t, compErr)
			assert.Equal(t, tt.want, renderResult(t, result))
		}
	})

	t.Run("rebuilds function call with CallFuncName", func(t *testing.T) {
		tmpl, err := newCallTemplate("traced.{{ .CallFuncName }}({{ .CallArguments }})")
		require.NoError(t, err)

		for _, tt := range []struct {
			call string
			want string
		}{
			{call: `http.Get("url")`, want: `traced.Get("url")`},
			{call: `generic.Id[int](42)`, want: `traced.Id(42)`},
		} {
			result, _, compErr := tmpl.compileExpression(mustParseCall(t, tt.call), callSite{}, nil, nil, nil)
			require.NoError(t, compErr)
			assert.Equal(t, tt.want, renderResult(t, result))
		}
	})

	t.Run("CallMethodName fails on function_call site", func(t *testing.T) {
		tmpl, err := newCallTemplate("traced.{{ .CallMethodName }}({{ .CallArguments }})")
		require.NoError(t, err)

		_, _, err = tmpl.compileExpression(mustParseCall(t, `http.Get("url")`), callSite{}, nil, nil, nil)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "CallMethodName is only available for a call matched by method_call")
	})

	t.Run("CallFuncName fails on method_call site", func(t *testing.T) {
		tmpl, err := newCallTemplate("{{ .CallReceiver }}.With().{{ .CallFuncName }}({{ .CallArguments }})")
		require.NoError(t, err)

		_, _, err = tmpl.compileExpression(mustParseCall(t, `log.Info("x")`), callSite{methodCall: true}, nil, nil, nil)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "CallFuncName is only available for a call matched by function_call")
	})

	t.Run("non-call expression fails for both", func(t *testing.T) {
		for _, replace := range []string{
			`wrapper("{{ .CallMethodName }}", {{ . }})`,
			`wrapper("{{ .CallFuncName }}", {{ . }})`,
		} {
			tmpl, err := newCallTemplate(replace)
			require.NoError(t, err)
			_, _, err = tmpl.compileExpression(&dst.BasicLit{Value: "5"}, callSite{}, nil, nil, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "requires the wrapped expression to be a function call")
		}
	})
}
