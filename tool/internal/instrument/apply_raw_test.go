// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"fmt"
	"go/parser"
	"go/token"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/dave/dst"
	"github.com/dave/dst/decorator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

// renameReturnValues deliberately does not salt with a rule hash: raw and
// directive rules that reference unnamed return values directly by their bare
// positional name ("_unnamedRetValN") depend on these stable names remaining
// unsalted. Salting this name breaks rules that reference "_unnamedRetValN"
// literally instead of using template helpers like {{.FuncReturn N}} (as
// runtime.newproc1 historically did before migrating).
func TestRenameReturnValuesUsesStableBareNames(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc F() (int, string) { return 0, \"\" }")

	renameReturnValues(funcDecl)

	names := []string{funcDecl.Type.Results.List[0].Names[0].Name, funcDecl.Type.Results.List[1].Names[0].Name}
	assert.Equal(t, []string{unnamedRetValName + "0", unnamedRetValName + "1"}, names)
}

func TestInsertRaw_SharedSyntheticName(t *testing.T) {
	ctx := util.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))

	ruleA, err := rule.NewInstRawRule([]byte(`
target: main
func: Foo
raw: "use({{ .FuncArgument 0 }})"
`), "ruleA")
	require.NoError(t, err)
	ruleB, err := rule.NewInstRawRule([]byte(`
target: main
func: Foo
raw: "log({{ .FuncArgument 0 }})"
`), "ruleB")
	require.NoError(t, err)
	require.NotEqual(t, ruleA.Identity(), ruleB.Identity(),
		"test setup: the two rules must actually differ for this check to mean anything")

	// Mirrors InstrumentPhase.instrument: multiple rules for one file are
	// applied to the same parsed root/decl in sequence, not to independent
	// copies (see groupRules/instrument in instrument.go).
	funcDecl := parseFunc(t, "package main\nfunc Foo(int) {}")
	require.NoError(t, insertRaw(ctx, ruleA, funcDecl, nil, rawAliasContext{}))
	require.NoError(t, insertRaw(ctx, ruleB, funcDecl, nil, rawAliasContext{}))

	require.Len(t, funcDecl.Body.List, 2)
	argOf := func(stmt dst.Stmt) (string, string) {
		call := stmt.(*dst.ExprStmt).X.(*dst.CallExpr)
		return call.Fun.(*dst.Ident).Name, call.Args[0].(*dst.Ident).Name
	}
	var argForUse, argForLog string
	for _, stmt := range funcDecl.Body.List {
		fn, arg := argOf(stmt)
		switch fn {
		case "use":
			argForUse = arg
		case "log":
			argForLog = arg
		default:
			t.Fatalf("unexpected call %q in generated body", fn)
		}
	}

	assert.Equal(t, argForUse, argForLog,
		"both rules must resolve the unnamed parameter to the same identifier")
	assert.Equal(t, fmt.Sprintf("_ignoredParam_%s_0", ruleA.Identity()), argForUse,
		"the parameter must be salted with the first rule's Identity, since ruleA runs first")
}

func TestInsertRaw_TypeHelpersUseFileImports(t *testing.T) {
	ctx := util.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))

	t.Run("aliased import", func(t *testing.T) {
		root := parseFile(t, `package main

import althttp "net/http"

func Handler(r *althttp.Request) (resp *althttp.Request, err error) {
	return r, nil
}
`)
		rawRule, err := rule.NewInstRawRule([]byte(`
target: main
func: Handler
raw: 'use({{ .FuncArgumentOfType "*net/http.Request" }}, {{ .FuncReturnOfType "*net/http.Request" }})'
`), "typed")
		require.NoError(t, err)

		funcDecl := findFuncDeclInFile(t, root, "Handler")
		aliases := rawAliasContext{imports: ast.ImportAliasMap(root, nil)}
		require.NoError(t, insertRaw(ctx, rawRule, funcDecl, root, aliases))

		call := funcDecl.Body.List[0].(*dst.ExprStmt).X.(*dst.CallExpr)
		require.Len(t, call.Args, 2)
		assert.Equal(t, "r", call.Args[0].(*dst.Ident).Name)
		assert.Equal(t, "resp", call.Args[1].(*dst.Ident).Name)
	})

	t.Run("disambiguates shared default package name", func(t *testing.T) {
		root := parseFile(t, `package main

import (
	htmltemplate "html/template"
	"text/template"
)

func Handler(t *template.Template) (page *htmltemplate.Template, err error) {
	return nil, nil
}
`)
		raw := "use(" +
			`{{ .FuncArgumentOfType "*text/template.Template" }}, ` +
			`"{{ .FuncArgumentOfType "*html/template.Template" }}", ` +
			`{{ .FuncReturnOfType "*html/template.Template" }}, ` +
			`"{{ .FuncReturnOfType "*text/template.Template" }}")`
		rawRule, err := rule.NewInstRawRule([]byte(
			"target: main\nfunc: Handler\nraw: '"+raw+"'\n",
		), "typed")
		require.NoError(t, err)

		funcDecl := findFuncDeclInFile(t, root, "Handler")
		aliases := rawAliasContext{imports: ast.ImportAliasMap(root, nil)}
		require.NoError(t, insertRaw(ctx, rawRule, funcDecl, root, aliases))

		call := funcDecl.Body.List[0].(*dst.ExprStmt).X.(*dst.CallExpr)
		require.Len(t, call.Args, 4)
		assert.Equal(t, "t", call.Args[0].(*dst.Ident).Name)
		assert.Equal(t, `""`, call.Args[1].(*dst.BasicLit).Value,
			"text/template.Template must not match *html/template.Template")
		assert.Equal(t, "page", call.Args[2].(*dst.Ident).Name)
		assert.Equal(t, `""`, call.Args[3].(*dst.BasicLit).Value,
			"html/template.Template must not match *text/template.Template")
	})
}

func TestInsertRawAtPattern(t *testing.T) {
	ctx := util.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))

	tests := []struct {
		name           string
		src            string
		pattern        string
		placement      string
		expectInserted bool
		expected       string
	}{
		{
			name: "basic insert",
			src: `package main

func a() {
	println("x")
}
`,
			pattern:        `^println\("x"\)$`,
			expectInserted: true,
			expected: `package main

func a() {
	print("Hello, ")
	print("World!")
	println("x")
}
`,
		},
		{
			name: "only first match",
			src: `package main

func a() {
	println("x")
	println("x")
}
`,
			pattern:        `^println\("x"\)$`,
			expectInserted: true,
			expected: `package main

func a() {
	print("Hello, ")
	print("World!")
	println("x")
	println("x")
}
`,
		},
		{
			name: "nested block",
			src: `package main

func a() {
	if true {
		println("x")
	}
}
`,
			pattern:        `^println\("x"\)$`,
			expectInserted: true,
			expected: `package main

func a() {
	if true {
		print("Hello, ")
		print("World!")
		println("x")
	}
}
`,
		},
		{
			name: "first match in nested block",
			src: `package main

func a() {
	if true {
		println("x")
	}
	println("x")
}
`,
			pattern:        `^println\("x"\)$`,
			expectInserted: true,
			expected: `package main

func a() {
	if true {
		print("Hello, ")
		print("World!")
		println("x")
	}
	println("x")
}
`,
		},
		{
			name: "match block statement header",
			src: `package main

func a() {
	go func() {
		println("x")
	}()
}
`,
			pattern:        `^go func\(\) \{`,
			expectInserted: true,
			expected: `package main

func a() {
	print("Hello, ")
	print("World!")
	go func() {
		println("x")
	}()
}
`,
		},
		{
			name: "multiple statements in a single line",
			src: `package main

func a() {
	println("y"); println("x")
}
`,
			pattern:        `^println\("x"\)$`,
			expectInserted: true,
			expected: `package main

func a() {
	println("y")
	print("Hello, ")
	print("World!")
	println("x")
}
`,
		},
		{
			name: "place after the matched statement",
			src: `package main

func a() {
	println("y")
	println("x")
}
`,
			pattern:        `^println\("y"\)$`,
			placement:      "after",
			expectInserted: true,
			expected: `package main

func a() {
	println("y")
	print("Hello, ")
	print("World!")
	println("x")
}
`,
		},
		{
			name: "statement in a switch case",
			src: `package main

func a(op string) {
	switch op {
	case "read":
		println("x")
	}
}
`,
			pattern:        `^println\("x"\)$`,
			expectInserted: true,
			expected: `package main

func a(op string) {
	switch op {
	case "read":
		print("Hello, ")
		print("World!")
		println("x")
	}
}
`,
		},
		{
			name: "statement in a select case",
			src: `package main

func a(ch chan int) {
	select {
	case <-ch:
		println("y")
		println("x")
	}
}
`,
			pattern:        `^println\("y"\)$`,
			placement:      "after",
			expectInserted: true,
			expected: `package main

func a(ch chan int) {
	select {
	case <-ch:
		println("y")
		print("Hello, ")
		print("World!")
		println("x")
	}
}
`,
		},
		{
			name: "case clause is not a statement to insert beside",
			src: `package main

func a(op string) {
	switch op {
	case "read":
		println("x")
	}
}
`,
			pattern:        `^case "read":`,
			expectInserted: false,
			expected: `package main

func a(op string) {
	switch op {
	case "read":
		println("x")
	}
}
`,
		},
		{
			name: "select communication is not a statement list entry",
			src: `package main

func a(ch chan int) {
	select {
	case v := <-ch:
		println(v)
	}
}
`,
			pattern:        `^v := <-ch$`,
			expectInserted: false,
			expected: `package main

func a(ch chan int) {
	select {
	case v := <-ch:
		println(v)
	}
}
`,
		},
		{
			name: "if init statement is not a statement list entry",
			src: `package main

func a() {
	if x := 1; x > 0 {
	}
}
`,
			pattern:        `^x := 1$`,
			expectInserted: false,
			expected: `package main

func a() {
	if x := 1; x > 0 {
	}
}
`,
		},
		{
			name: "empty block",
			src: `package main

func a() {}
`,
			pattern:        `^println\("x"\)$`,
			expectInserted: false,
			expected: `package main

func a() {}
`,
		},
		{
			name: "no matches",
			src: `package main

func a() {
	println("y")
}
`,
			pattern:        `^println\("x"\)$`,
			expectInserted: false,
			expected: `package main

func a() {
	println("y")
}
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, parseErr := parser.ParseFile(fset, "", tt.src, parser.ParseComments)
			require.NoError(t, parseErr)

			dec := decorator.NewDecorator(fset)
			dstFile, decorateErr := dec.DecorateFile(f)
			require.NoError(t, decorateErr)

			restorer := decorator.NewRestorer()
			_, restoreErr := restorer.RestoreFile(dstFile)
			require.NoError(t, restoreErr)

			var fn *dst.FuncDecl
			for _, decl := range dstFile.Decls {
				if f, ok := decl.(*dst.FuncDecl); ok && f.Name.Name == "a" {
					fn = f
					break
				}
			}
			require.NotNil(t, fn, "function a not found")

			stmts := []dst.Stmt{
				&dst.ExprStmt{
					X: &dst.CallExpr{
						Fun:  dst.NewIdent("print"),
						Args: []dst.Expr{&dst.BasicLit{Kind: token.STRING, Value: `"Hello, "`}},
					},
				},
				&dst.ExprStmt{
					X: &dst.CallExpr{
						Fun:  dst.NewIdent("print"),
						Args: []dst.Expr{&dst.BasicLit{Kind: token.STRING, Value: `"World!"`}},
					},
				},
			}

			pos := insertPos{
				pattern:   regexp.MustCompile(tt.pattern),
				placement: tt.placement,
			}
			inserted, insertErr := insertRawAtPattern(ctx, fn, restorer, rawInsertion{pos: pos, stmts: stmts})
			require.NoError(t, insertErr)
			require.Equal(t, tt.expectInserted, inserted)

			var modifiedSrc strings.Builder
			decorator.Fprint(&modifiedSrc, dstFile)

			require.Equal(t, tt.expected, modifiedSrc.String())
		})
	}
}

func TestInsertRawAtPatternSkipsUnrestorableStmt(t *testing.T) {
	ctx := util.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))

	src := `package main

func a() {
	println("skip")
	println("x")
}
`
	fset := token.NewFileSet()
	f, parseErr := parser.ParseFile(fset, "", src, parser.ParseComments)
	require.NoError(t, parseErr)

	dec := decorator.NewDecorator(fset)
	dstFile, decorateErr := dec.DecorateFile(f)
	require.NoError(t, decorateErr)

	restorer := decorator.NewRestorer()
	_, restoreErr := restorer.RestoreFile(dstFile)
	require.NoError(t, restoreErr)

	fn := dstFile.Decls[0].(*dst.FuncDecl)
	// Replace the first statement with a node the restorer does not know.
	// RenderNode then fails, the walker must warn and keep looking.
	fn.Body.List[0] = &dst.ExprStmt{
		X: &dst.CallExpr{
			Fun:  dst.NewIdent("println"),
			Args: []dst.Expr{&dst.BasicLit{Kind: token.STRING, Value: `"skip"`}},
		},
	}

	stmts := []dst.Stmt{
		&dst.ExprStmt{
			X: &dst.CallExpr{
				Fun:  dst.NewIdent("print"),
				Args: []dst.Expr{&dst.BasicLit{Kind: token.STRING, Value: `"ok"`}},
			},
		},
	}
	pos := insertPos{
		pattern:   regexp.MustCompile(`^println\("x"\)$`),
		placement: "",
	}
	inserted, insertErr := insertRawAtPattern(ctx, fn, restorer, rawInsertion{pos: pos, stmts: stmts})
	require.NoError(t, insertErr)
	require.True(t, inserted)

	var modifiedSrc strings.Builder
	require.NoError(t, decorator.Fprint(&modifiedSrc, dstFile))
	assert.Contains(t, modifiedSrc.String(), `print("ok")`)
	assert.Contains(t, modifiedSrc.String(), `println("x")`)
}

func TestInsertRawInvalidRegexPattern(t *testing.T) {
	ctx := util.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", "package main\nfunc main() {}", parser.ParseComments)
	require.NoError(t, err)

	dec := decorator.NewDecorator(fset)
	dstFile, err := dec.DecorateFile(f)
	require.NoError(t, err)

	fn := dstFile.Decls[0].(*dst.FuncDecl)

	rawRule := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "invalid-regex"},
		Func:         "main",
		Raw:          `println("test")`,
		Pattern:      `[unclosed-bracket`,
	}

	err = insertRaw(ctx, rawRule, fn, dstFile, rawAliasContext{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid raw rule pattern")
}

func renderRawCode(raw string, decl *dst.FuncDecl, hash string) (string, error) {
	if !strings.Contains(raw, "{{") {
		return raw, nil
	}
	tmpl, err := rule.ParseFuncTemplate(raw)
	if err != nil {
		return "", err
	}
	return tmpl.Execute(newFuncTemplateData(decl, nil, nil, hash))
}

func TestRenderRawCode(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		raw      string
		expected string
	}{
		{
			name:     "no braces left untouched",
			src:      "package main\nfunc Foo(a int) {}",
			raw:      `println("static")`,
			expected: `println("static")`,
		},
		{
			name:     "FuncName",
			src:      "package main\nfunc Foo() {}",
			raw:      "call({{.FuncName}})",
			expected: "call(Foo)",
		},
		{
			name:     "FuncArgument",
			src:      "package main\nfunc Foo(ctx int, name string) {}",
			raw:      "use({{ .FuncArgument 0 }}, {{ .FuncArgument 1 }})",
			expected: "use(ctx, name)",
		},
		{
			name:     "FuncReturn",
			src:      "package main\nfunc Foo() (int, error) { return 0, nil }",
			raw:      "check({{ .FuncReturn 0 }}, {{ .FuncReturn 1 }})",
			expected: "check(_unnamedRetVal_h1_0, _unnamedRetVal_h1_1)",
		},
		{
			name:     "counts",
			src:      "package main\nfunc Foo(a, b int) (int, error) { return 0, nil }",
			raw:      "n={{.FuncArgumentCount}} m={{.FuncReturnCount}}",
			expected: "n=2 m=2",
		},
		{
			name:     "trim markers",
			src:      "package main\nfunc Foo() {}",
			raw:      "call({{- .FuncName -}})",
			expected: "call(Foo)",
		},
		{
			name:     "receiver excluded from FuncArgument",
			src:      "package main\ntype T struct{}\nfunc (t T) Foo(a int) {}",
			raw:      "use({{ .FuncArgument 0 }})",
			expected: "use(a)",
		},
		{
			name:     "Receiver",
			src:      "package main\ntype T struct{}\nfunc (t T) Foo(a int) {}",
			raw:      "use({{ .Receiver }}, {{ .FuncArgument 0 }})",
			expected: "use(t, a)",
		},
		{
			name:     "blank receiver gets a synthetic name",
			src:      "package main\ntype T struct{}\nfunc (_ T) Foo(a int) {}",
			raw:      "use({{ .Receiver }})",
			expected: "use(_ignoredParam_h1_0)",
		},
		{
			name:     "unnamed receiver gets a synthetic name",
			src:      "package main\ntype T struct{}\nfunc (T) Foo(a int) {}",
			raw:      "use({{ .Receiver }})",
			expected: "use(_ignoredParam_h1_0)",
		},
		{
			name:     "unnamed parameter gets a synthetic name",
			raw:      "use({{ .FuncArgument 0 }})",
			src:      "package main\nfunc Foo(int) {}",
			expected: "use(_ignoredParam_h1_0)",
		},
		{
			name:     "blank parameter gets a synthetic name",
			src:      "package main\nfunc Foo(_ int) {}",
			raw:      "use({{ .FuncArgument 0 }})",
			expected: "use(_ignoredParam_h1_0)",
		},
		{
			name:     "blank named return gets a synthetic name",
			src:      "package main\nfunc Foo() (_ int) { return 0 }",
			raw:      "check({{ .FuncReturn 0 }})",
			expected: "check(_ignoredRetVal_h1_0)",
		},
		{
			name:     "named return values are collected as-is",
			src:      "package main\nfunc Foo() (a int, b error) { return 0, nil }",
			raw:      "check({{ .FuncReturn 0 }}, {{ .FuncReturn 1 }})",
			expected: "check(a, b)",
		},
		{
			name:     "control-flow actions are available",
			src:      "package main\nfunc Foo(a int) {}",
			raw:      "{{ if gt .FuncArgumentCount 0 }}has args{{ else }}no args{{ end }}",
			expected: "has args",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			funcDecl := parseFunc(t, tt.src)

			result, err := renderRawCode(tt.raw, funcDecl, "h1")

			require.NoError(t, err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestRenderRawCode_HashSaltsSyntheticNames(t *testing.T) {
	// Each call parses its own funcDecl
	src := "package main\nfunc Foo(int) {}"
	raw := "use({{ .FuncArgument 0 }})"

	result1, err := renderRawCode(raw, parseFunc(t, src), "h1")
	require.NoError(t, err)

	result2, err := renderRawCode(raw, parseFunc(t, src), "h2")
	require.NoError(t, err)

	assert.NotEqual(t, result1, result2, "different hashes must salt the synthetic name differently")
	assert.Equal(t, "use(_ignoredParam_h1_0)", result1)
	assert.Equal(t, "use(_ignoredParam_h2_0)", result2)
}

func TestRenderRawCode_UnknownTagFails(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo() {}")

	_, err := renderRawCode("{{Foo}}", funcDecl, "h1")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not defined")
}

func TestRenderRawCode_CompositeLiteralFails(t *testing.T) {
	// text/template treats every "{{ ... }}" as an action, so incidental
	// adjacent Go braces (e.g. a composite literal like []Point{{X: 1, Y: 2}})
	// fail to parse. Datadog/orchestrion's code.Template has the same
	// limitation for the same reason (plain text/template.Parse with no
	// escaping).
	funcDecl := parseFunc(t, "package main\nfunc Foo() {}")

	_, err := renderRawCode(`attrs := []Point{{X: 1, Y: 2}}; call({{.FuncName}})`, funcDecl, "h1")

	require.Error(t, err)
}

func TestRenderRawCode_OutOfRangeArgument(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo() {}")

	_, err := renderRawCode("{{.FuncArgument 0}}", funcDecl, "h1")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of range")
}

func TestRenderRawCode_NegativeArgumentIndex(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo(a int) {}")

	_, err := renderRawCode("{{.FuncArgument -1}}", funcDecl, "h1")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of range")
}

func TestRenderRawCode_OutOfRangeReturn(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo() {}")

	_, err := renderRawCode("{{.FuncReturn 0}}", funcDecl, "h1")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of range")
}

func TestRenderRawCode_NegativeReturnIndex(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo() (int, error) { return 0, nil }")

	_, err := renderRawCode("{{.FuncReturn -1}}", funcDecl, "h1")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of range")
}

func TestRenderRawCode_ReceiverOnFunctionWithoutReceiver(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo() {}")

	_, err := renderRawCode("{{.Receiver}}", funcDecl, "h1")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no receiver")
}

func TestRenderRawCode_InvalidTemplateSyntax(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo() {}")

	_, err := renderRawCode("{{.FuncName", funcDecl, "h1")

	require.Error(t, err)
}

func TestRenderRawCode_NonIntegerArgumentIndex(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo(a int) {}")

	_, err := renderRawCode("{{.FuncArgument abc}}", funcDecl, "h1")

	require.Error(t, err)
}

// --- rule import alias tests ---

func TestApplyRawRule_ImportAliasMismatchImportsRuleAlias(t *testing.T) {
	// The rule's raw code is written against the alias "traced" for "fmt".
	// The file already imports "fmt" under its own alias "f". The injected
	// code must use "f", not fail the build.
	root := parseFile(t, `package main

import (
	f "fmt"
)

func Run() {}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "inject_fmt",
			Imports: map[string]string{"traced": "fmt"},
		},
		Func: "Run",
		Raw:  `traced.Println("hi")`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.NoError(t, err)
	fn := findFuncDeclInFile(t, root, "Run")
	require.Len(t, fn.Body.List, 1)
	stmt, ok := fn.Body.List[0].(*dst.ExprStmt)
	require.True(t, ok, "expected *dst.ExprStmt, got %T", fn.Body.List[0])
	call, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", stmt.X)
	sel, ok := call.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", ident.Name, "injected code must keep the rule's alias")
	assert.Equal(t, "Println", sel.Sel.Name)
}

func TestApplyRawRule_RuleAliasShadowedByParameterReportsConflict(t *testing.T) {
	root := parseFile(t, `package main

import f "fmt"

func Run(traced sink) {}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "inject_fmt",
			Imports: map[string]string{"traced": "fmt"},
		},
		Func: "Run",
		Raw:  `traced.Println("hi")`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rule import alias conflict")
	fn := findFuncDeclInFile(t, root, "Run")
	assert.Empty(t, fn.Body.List, "must not inject code that would resolve to the wrong identifier")
}

func TestApplyRawRule_NewImportShadowedByParameterReportsConflict(t *testing.T) {
	// The file does not import fmt, so the rule's alias is a new import. A
	// parameter with the same name still shadows it in the injected code.
	root := parseFile(t, `package main

func Run(traced sink) {}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "inject_fmt",
			Imports: map[string]string{"traced": "fmt"},
		},
		Func: "Run",
		Raw:  `traced.Println("hi")`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rule import alias conflict")
	assert.Zero(t, countImportSpecs(root), "must not import an alias that the injected code cannot use")
}

func TestApplyRawRule_UnusedRuleAliasNotCheckedForShadowing(t *testing.T) {
	// The template does not use "traced" for this function, so a parameter
	// with that name does not stop the rule.
	root := parseFile(t, `package main

func Run(traced sink) {}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "inject_fmt",
			Imports: map[string]string{"traced": "fmt"},
		},
		Func: "Run",
		Raw:  `{{ if eq .FuncName "Other" }}traced.Println("hi"){{ else }}_ = 1{{ end }}`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.NoError(t, err)
	fn := findFuncDeclInFile(t, root, "Run")
	require.Len(t, fn.Body.List, 1)
	assert.Zero(t, countImportSpecs(root))
}

func TestRenderRawCode_TemplateLogicSeesRealNames(t *testing.T) {
	// Template conditionals compare against the target's real names.
	root := parseFile(t, `package main

func Foo(ctx context) {}
`)
	decl := findFuncDeclInFile(t, root, "Foo")

	result, err := renderRawCode(
		`{{ if eq .FuncName "Foo" }}matched{{ else }}nomatch{{ end }}|`+
			`{{ if eq (.FuncArgument 0) "ctx" }}arg{{ end }}|{{ len .FuncName }}`,
		decl, "h1")

	require.NoError(t, err)
	assert.Equal(t, "matched|arg|3", result)
}

func TestApplyRawRule_RuleAliasShadowedByBodyLocalReportsConflict(t *testing.T) {
	// The target function declares the rule's alias as a body-level local, so
	// the rule's qualifier would resolve to the local instead of the import.
	root := parseFile(t, `package main

import f "fmt"

func Run() {
	traced := sink{}
	_ = traced
}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "inject_fmt",
			Imports: map[string]string{"traced": "fmt"},
		},
		Func: "Run",
		Raw:  `traced.Println("hi")`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rule import alias conflict")
	fn := findFuncDeclInFile(t, root, "Run")
	assert.Len(t, fn.Body.List, 2, "must not inject code that would resolve to the wrong identifier")
}

func TestApplyRawRule_PatternShadowedByNestedLocalReportsConflict(t *testing.T) {
	// The pattern matches a statement inside a nested block that binds the
	// rule's alias, so the injected qualifier would resolve to that local
	// instead of the import.
	root := parseFile(t, `package main

import (
	f "fmt"
	"net/http"
)

func Run(ok bool) {
	if ok {
		traced := sink{}
		_ = traced
		http.Get("url")
	}
}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "inject_fmt",
			Imports: map[string]string{"traced": "fmt"},
		},
		Func:    "Run",
		Pattern: `^http\.Get\("url"\)$`,
		Raw:     `traced.Println("hi")`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rule import alias conflict")
	fn := findFuncDeclInFile(t, root, "Run")
	stmt, ok := fn.Body.List[0].(*dst.IfStmt)
	require.True(t, ok, "expected *dst.IfStmt, got %T", fn.Body.List[0])
	require.Len(t, stmt.Body.List, 3, "must not inject code that would resolve to the wrong identifier")
	last, ok := stmt.Body.List[2].(*dst.ExprStmt)
	require.True(t, ok, "expected *dst.ExprStmt, got %T", stmt.Body.List[2])
	assert.Equal(t, "http", last.X.(*dst.CallExpr).Fun.(*dst.SelectorExpr).X.(*dst.Ident).Name)
}

func TestApplyRawRule_PatternShadowInBlockOutsideMatchPathAppliesRule(t *testing.T) {
	// The shadowing local lives in the then-block while the pattern matches a
	// statement in the else-block; the local is not visible at the insertion
	// point, so the rule applies and the injected qualifier stays bound to the
	// import.
	root := parseFile(t, `package main

import (
	f "fmt"
	"net/http"
)

func Run(ok bool) {
	if ok {
		traced := sink{}
		_ = traced
	} else {
		http.Get("url")
	}
}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "inject_fmt",
			Imports: map[string]string{"traced": "fmt"},
		},
		Func:    "Run",
		Pattern: `^http\.Get\("url"\)$`,
		Raw:     `traced.Println("hi")`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.NoError(t, err)
	fn := findFuncDeclInFile(t, root, "Run")
	ifStmt, ok := fn.Body.List[0].(*dst.IfStmt)
	require.True(t, ok, "expected *dst.IfStmt, got %T", fn.Body.List[0])
	require.NotNil(t, ifStmt.Else)
	elseBlock, ok := ifStmt.Else.(*dst.BlockStmt)
	require.True(t, ok, "expected *dst.BlockStmt, got %T", ifStmt.Else)
	require.Len(t, elseBlock.List, 2, "the raw statement must be inserted before the matched statement")
	injected, ok := elseBlock.List[0].(*dst.ExprStmt)
	require.True(t, ok, "expected *dst.ExprStmt, got %T", elseBlock.List[0])
	call, ok := injected.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", injected.X)
	sel, ok := call.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", ident.Name, "injected code must keep the rule's alias")
	assert.Equal(t, "Println", sel.Sel.Name)
}

func TestInsertRaw_DoesNotRewriteArgumentNamedSameAsRuleAlias(t *testing.T) {
	root := parseFile(t, `package main

func Run(traced Sink) {}
`)
	funcDecl := findFuncDeclInFile(t, root, "Run")
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "call_method"},
		Func:         "Run",
		Raw:          `{{ .FuncArgument 0 }}.Method()`,
	}
	aliases := rawAliasContext{}

	err := insertRaw(t.Context(), r, funcDecl, root, aliases)

	require.NoError(t, err)
	stmt, ok := funcDecl.Body.List[0].(*dst.ExprStmt)
	require.True(t, ok, "expected *dst.ExprStmt, got %T", funcDecl.Body.List[0])
	call, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", stmt.X)
	sel, ok := call.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", ident.Name, "the argument's own name must not be treated as the rule's import qualifier")
	assert.Equal(t, "Method", sel.Sel.Name)
}

func TestApplyRawRule_RuleAliasForUnaliasedImportedPath(t *testing.T) {
	// The target file imports a divergent-name dependency unaliased. Its name
	// comes from ip.importNames, not a live package lookup, and the rule's
	// alias is imported next to it.
	const importPath = "github.com/redis/go-redis/v9"
	root := parseFile(t, `package main

import "`+importPath+`"

var _ = redis.Nil

func Run() {}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "use_client",
			Imports: map[string]string{"traced": importPath},
		},
		Func: "Run",
		Raw:  "traced.Ping()",
	}

	ip := newTestPhase()
	ip.importNames = map[string]string{importPath: "redis"}

	_, err := ip.applyRawRule(t.Context(), r, root)

	require.NoError(t, err)
	fn := findFuncDeclInFile(t, root, "Run")
	require.Len(t, fn.Body.List, 1)
	stmt, ok := fn.Body.List[0].(*dst.ExprStmt)
	require.True(t, ok, "expected *dst.ExprStmt, got %T", fn.Body.List[0])
	call, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", stmt.X)
	sel, ok := call.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", ident.Name, "injected code must keep the rule's alias")
	assert.Equal(t, "Ping", sel.Sel.Name)
	assert.Equal(t, 2, countImportSpecs(root), "the rule's alias must be imported next to the file's import")
}

func TestApplyRawRule_RenderTemplateErrorWraps(t *testing.T) {
	root := parseFile(t, `package main

func Run() {}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "bad_template"},
		Func:         "Run",
		Raw:          "use({{ .FuncArgument 0 }})",
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of range")
}

func TestApplyRawRule_ParseSnippetErrorPropagates(t *testing.T) {
	root := parseFile(t, `package main

func Run() {}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "invalid_raw"},
		Func:         "Run",
		Raw:          "not valid go code +++",
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
}

func TestApplyRawRule_FuncNotFound(t *testing.T) {
	root := parseFile(t, `package main

func Run() {}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "missing_func"},
		Func:         "Missing",
		Raw:          `println("hi")`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "can not find function Missing")
}

func TestApplyRawRule_SignatureMismatch(t *testing.T) {
	root := parseFile(t, `package main

func Process(s string) {}
`)
	doc, err := rule.ParseFile([]byte(`
raw_with_signature:
  target: main
  where:
    func: Process
    signature:
      args: [context.Context]
  do:
    - inject_code:
        raw: 'println("injected")'
`))
	require.NoError(t, err)
	rules, err := doc.Rules()
	require.NoError(t, err)
	require.Len(t, rules, 1)
	raw, ok := rules[0].(*rule.InstRawRule)
	require.True(t, ok)

	_, err = newTestPhase().applyRawRule(t.Context(), raw, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "can not find function Process")
}

func TestApplyRawRule_InsertRawErrorPropagates(t *testing.T) {
	root := parseFile(t, `package main

func Run() {
	println("x")
}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "no_match"},
		Func:         "Run",
		Raw:          `println("hi")`,
		Pattern:      `^println\("nope"\)$`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no statement matches the pattern")
}

func TestApplyRawRule_NosplitSafety(t *testing.T) {
	t.Run("rejects call to non-nosplit func in same file", func(t *testing.T) {
		root := parseFile(t, `package runtime

func unsafeHelper() { println("split") }

//go:nosplit
func fastPath() { println("work") }
`)
		r := &rule.InstRawRule{
			InstBaseRule: rule.InstBaseRule{Name: "raw_nosplit_bad"},
			Func:         "fastPath",
			Raw:          `unsafeHelper()`,
		}

		_, err := newTestPhase().applyRawRule(t.Context(), r, root)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "not marked //go:nosplit")
		assert.Contains(t, err.Error(), "unsafeHelper")
		assert.Contains(t, err.Error(), "fastPath")
	})

	t.Run("allows call when callee directive is separated by blank line", func(t *testing.T) {
		root := parseFile(t, `package runtime

//go:nosplit

func spacedHelper() { println("nosplit") }

//go:nosplit
func fastPath() { println("work") }
`)
		r := &rule.InstRawRule{
			InstBaseRule: rule.InstBaseRule{Name: "raw_nosplit_spaced"},
			Func:         "fastPath",
			Raw:          `spacedHelper()`,
		}

		_, err := newTestPhase().applyRawRule(t.Context(), r, root)
		require.NoError(t, err)
	})

	t.Run("allows call to //go:nosplit func in same file", func(t *testing.T) {
		root := parseFile(t, `package runtime

//go:nosplit
func safeHelper() { println("safe") }

//go:nosplit
func fastPath() { println("work") }
`)
		r := &rule.InstRawRule{
			InstBaseRule: rule.InstBaseRule{Name: "raw_nosplit_ok"},
			Func:         "fastPath",
			Raw:          `safeHelper()`,
		}

		_, err := newTestPhase().applyRawRule(t.Context(), r, root)
		require.NoError(t, err)
	})

	t.Run("checks other package and add_file sources in compileArgs", func(t *testing.T) {
		dir := t.TempDir()
		mainFile := filepath.Join(dir, "main.go")
		addFile := filepath.Join(dir, "otelc.helpers.go")
		require.NoError(t, os.WriteFile(mainFile, []byte(`package runtime

//go:nosplit
func fastPath() {}
`), 0o600))
		require.NoError(t, os.WriteFile(addFile, []byte(`package runtime

//go:nosplit
func safeAdded() {}

func unsafeAdded() {}
`), 0o600))

		ip := &instrumentPhase{
			logger:            slog.New(slog.DiscardHandler),
			workDir:           dir,
			currentSourceFile: mainFile,
			compileArgs:       []string{"compile", "-p", "runtime", mainFile, addFile},
		}

		badRule := &rule.InstRawRule{
			InstBaseRule: rule.InstBaseRule{Name: "call_added_bad"},
			Func:         "fastPath",
			Raw:          `unsafeAdded()`,
		}
		root, parseErr := ip.parseFile(mainFile)
		require.NoError(t, parseErr)
		_, err := ip.applyRawRule(t.Context(), badRule, root)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsafeAdded")

		okRule := &rule.InstRawRule{
			InstBaseRule: rule.InstBaseRule{Name: "call_added_ok"},
			Func:         "fastPath",
			Raw:          `safeAdded()`,
		}
		_, err = ip.applyRawRule(t.Context(), okRule, root)
		require.NoError(t, err)
	})

	t.Run("allows bodyless intrinsics, builtins, imported calls, and local closures", func(t *testing.T) {
		root := parseFile(t, `package runtime

import "unsafe"

type g struct{}

func getg() *g

func helper(p unsafe.Pointer) { _ = p }

//go:nosplit
func fastPath(p unsafe.Pointer) {
	_ = p
}
`)
		r := &rule.InstRawRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    "safe_kinds",
				Imports: map[string]string{"atomic": "sync/atomic"},
			},
			Func: "fastPath",
			Raw: `gp := getg()
_ = gp
_ = unsafe.Add(p, 1)
var count atomic.Uint32
_ = count.Load()
println(len("ok"))
helper := func() {}
helper()`,
		}

		_, err := newTestPhase().applyRawRule(t.Context(), r, root)
		require.NoError(t, err)
	})

	t.Run("rejects nested call and known receiver method without //go:nosplit", func(t *testing.T) {
		root := parseFile(t, `package runtime

type g struct{}

func (gp *g) splitMethod() {}

func splitFunc() {}

//go:nosplit
func fastPath(gp *g) {
	println("step")
}
`)
		nestedRule := &rule.InstRawRule{
			InstBaseRule: rule.InstBaseRule{Name: "nested_split"},
			Func:         "fastPath",
			Pattern:      `^println\("step"\)$`,
			Raw:          `defer func() { splitFunc() }()`,
		}
		_, err := newTestPhase().applyRawRule(t.Context(), nestedRule, root)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "splitFunc")

		methodRule := &rule.InstRawRule{
			InstBaseRule: rule.InstBaseRule{Name: "method_split"},
			Func:         "fastPath",
			Raw:          `gp.splitMethod()`,
		}
		_, err = newTestPhase().applyRawRule(t.Context(), methodRule, root)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "g.splitMethod")
	})

	t.Run("warns when receiver method type is unknown", func(t *testing.T) {
		var logs strings.Builder
		root := parseFile(t, `package runtime

type g struct{ m *m }
type m struct{}

func (mp *m) slow() {}
func getg() *g

//go:nosplit
func fastPath() {}
`)
		ip := &instrumentPhase{
			logger: slog.New(slog.NewTextHandler(&logs, nil)),
		}
		r := &rule.InstRawRule{
			InstBaseRule: rule.InstBaseRule{Name: "warn_unknown_recv"},
			Func:         "fastPath",
			Raw:          `getg().m.slow()`,
		}

		_, err := ip.applyRawRule(t.Context(), r, root)
		require.NoError(t, err)
		assert.Contains(t, logs.String(), "may lack //go:nosplit")
	})
}

func TestApplyRawRule_NosplitSiblingTypesAndEdgeCases(t *testing.T) {
	tmpDir := t.TempDir()
	siblingPath := filepath.Join(tmpDir, "sibling.go")
	missingPath := filepath.Join(tmpDir, "missing.go")
	currentPath := filepath.Join(tmpDir, "current.go")
	siblingSrc := `package runtime

type g struct{}
type box[T any] struct{}
type pair[T, U any] struct{}

func init() {}
func _() {}

func newBox[T any]() (*box[T])
func newPair() pair[int, string]
func (box[T]) step() {}
func (pair[T, U]) pairStep() {}
func (*g) asmMethod()
func newWorker() *g

//go:nosplit
func (gp *g) fastSibling() {}

//go:nosplit

func spacedSibling() {}

func (gp *g) slowSibling() {}
`
	require.NoError(t, os.WriteFile(siblingPath, []byte(siblingSrc), 0o600))

	currentSrc := `package runtime

//go:nosplit
func fastPath() {}
`
	require.NoError(t, os.WriteFile(currentPath, []byte(currentSrc), 0o600))
	root := parseFile(t, currentSrc)

	ip := newTestPhase()
	ip.currentSourceFile = currentPath
	ip.compileArgs = []string{"compile", currentPath, siblingPath, missingPath}

	allowRule := &rule.InstRawRule{
		Func: "fastPath",
		Raw:  `var fn = func(local func()) { local(); newWorker().fastSibling(); spacedSibling() }; fn(nil)`,
	}
	_, err := ip.applyRawRule(t.Context(), allowRule, root)
	require.NoError(t, err)

	rootCall := parseFile(t, currentSrc)
	_, callMethodErr := ip.applyRawRule(t.Context(), &rule.InstRawRule{
		Func: "fastPath",
		Raw:  `newBox[int]().step()`,
	}, rootCall)
	require.Error(t, callMethodErr)
	assert.Contains(t, callMethodErr.Error(), "box.step")
	assert.Contains(t, callMethodErr.Error(), `"inject_code"`)

	rootPair := parseFile(t, currentSrc)
	_, pairErr := ip.applyRawRule(t.Context(), &rule.InstRawRule{
		Func: "fastPath",
		Raw:  `newPair().pairStep()`,
	}, rootPair)
	require.Error(t, pairErr)
	assert.Contains(t, pairErr.Error(), "pair.pairStep")

	rootSibling := parseFile(t, currentSrc)
	_, workerErr := ip.applyRawRule(t.Context(), &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "worker_call"},
		Func:         "fastPath",
		Raw:          `newWorker().slowSibling()`,
	}, rootSibling)
	require.Error(t, workerErr)
	assert.Contains(t, workerErr.Error(), "g.slowSibling")
}

func TestApplyRawRule_NosplitLexicalScoping(t *testing.T) {
	const src = `package runtime

import "sync/atomic"

type worker struct{}

func (w *worker) slowMethod() {}
func makeWorker() *worker
func helper()                 {}
func laterLocal()             {}

//go:nosplit
func fastPath(w *worker) {
	var ch chan func()
	var anyVal any = ch
	_ = anyVal
	println("marker")
	laterLocal := func() {}
	_ = laterLocal
}
`

	allowed := []struct {
		name      string
		pattern   string
		placement string
		raw       string
	}{
		{
			name: "allows local closure inside nested block",
			raw:  `{ helper := func() {}; helper() }`,
		},
		{
			name: "allows local closure in if header and branches",
			raw:  `if helper := func() {}; helper != nil { helper() } else { helper() }`,
		},
		{
			name: "allows local closures in for, switch, type switch, range, and select clauses",
			raw: `for helper := func() {}; helper != nil; { helper(); break }
switch helper := func() {}; { case true: helper() }
switch helper := any(func() {}).(type) { case func(): helper() }
for _, helper := range []func(){func() {}} { helper() }
select { case helper := <-make(chan func()): helper(); default: }`,
		},
		{
			name:      "allows local declared before pattern target",
			pattern:   `^_ = laterLocal$`,
			placement: "before",
			raw:       `laterLocal()`,
		},
		{
			name:      "allows local declared by matched statement with placement after",
			pattern:   `^laterLocal := func\(\) \{\}$`,
			placement: "after",
			raw:       `laterLocal()`,
		},
		{
			name: "allows call to atomic package when unshadowed",
			raw:  `var n atomic.Uint32; _ = n.Load()`,
		},
	}

	for _, tt := range allowed {
		t.Run(tt.name, func(t *testing.T) {
			root := parseFile(t, src)
			r := &rule.InstRawRule{
				InstBaseRule: rule.InstBaseRule{Name: "nosplit_scope_ok"},
				Func:         "fastPath",
				Pattern:      tt.pattern,
				Placement:    tt.placement,
				Raw:          tt.raw,
			}
			_, err := newTestPhase().applyRawRule(t.Context(), r, root)
			require.NoError(t, err)
		})
	}

	rejected := []struct {
		name      string
		pattern   string
		placement string
		raw       string
		wantSub   string
	}{
		{
			name:    "rejects outer call after nested block closure",
			raw:     `{ helper := func() {}; helper() }; helper()`,
			wantSub: "helper",
		},
		{
			name:    "rejects outer call after if header closure",
			raw:     `if helper := func() {}; helper != nil { helper() }; helper()`,
			wantSub: "helper",
		},
		{
			name:    "rejects outer call before later local in block",
			raw:     `{ helper() }; helper := func() {}; _ = helper`,
			wantSub: "helper",
		},
		{
			name:    "rejects call inside if header init before binding",
			raw:     `if helper := func() func() { helper(); return nil }(); helper != nil { helper() }`,
			wantSub: "helper",
		},
		{
			name:    "rejects outer call before closure parameter with same name",
			raw:     `helper(); var fn = func(helper func()) { helper() }; fn(nil)`,
			wantSub: "helper",
		},
		{
			name:    "rejects outer call after closure parameter with same name",
			raw:     `var fn = func(helper func()) { helper() }; fn(nil); helper()`,
			wantSub: "helper",
		},
		{
			name:    "rejects top-level call when target body binds same name later",
			raw:     `laterLocal()`,
			wantSub: "laterLocal",
		},
		{
			name:      "rejects call injected before later local in target body",
			pattern:   `^println\("marker"\)$`,
			placement: "before",
			raw:       `{ laterLocal() }`,
			wantSub:   "laterLocal",
		},
		{
			name:    "rejects shadowed import alias calling slow method",
			raw:     `if atomic := makeWorker(); atomic != nil { _ = atomic }; makeWorker().slowMethod()`,
			wantSub: "worker.slowMethod",
		},
	}

	for _, tt := range rejected {
		t.Run(tt.name, func(t *testing.T) {
			root := parseFile(t, src)
			r := &rule.InstRawRule{
				InstBaseRule: rule.InstBaseRule{Name: "nosplit_scope_bad"},
				Func:         "fastPath",
				Pattern:      tt.pattern,
				Placement:    tt.placement,
				Raw:          tt.raw,
			}
			_, err := newTestPhase().applyRawRule(t.Context(), r, root)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantSub)
			assert.Contains(t, err.Error(), "not marked //go:nosplit")
		})
	}

	t.Run("shadowed import alias does not bypass method check and warns on unknown receiver", func(t *testing.T) {
		var logs strings.Builder
		root := parseFile(t, src)
		ip := &instrumentPhase{logger: slog.New(slog.NewTextHandler(&logs, nil))}
		r := &rule.InstRawRule{
			InstBaseRule: rule.InstBaseRule{Name: "shadow_alias"},
			Func:         "fastPath",
			Raw:          `if atomic := makeWorker(); atomic != nil { atomic.slowMethod() }`,
		}
		_, err := ip.applyRawRule(t.Context(), r, root)
		require.NoError(t, err)
		assert.Contains(t, logs.String(), "may lack //go:nosplit")
	})

	t.Run("shadowed param and helper function do not misresolve receiver types", func(t *testing.T) {
		root := parseFile(t, `package runtime

type worker struct{}
type other struct{}

func (w *worker) step() {}
//go:nosplit
func (o *other) step() {}
func makeWorker() *worker

//go:nosplit
func fastPath(w *worker) {}
`)
		r := &rule.InstRawRule{
			InstBaseRule: rule.InstBaseRule{Name: "shadow_types"},
			Func:         "fastPath",
			Raw: `fn := func(w *other) { w.step() }
_ = fn
makeWorker := func() *other { return nil }
makeWorker().step()`,
		}
		_, err := newTestPhase().applyRawRule(t.Context(), r, root)
		require.NoError(t, err)
	})

	t.Run("skips nosplit check for pattern targets inside a func literal", func(t *testing.T) {
		root := parseFile(t, `package runtime

func splitHelper() {}
func systemstack(fn func()) { fn() }

//go:nosplit
func fastPath() {
	systemstack(func() {
		println("inside-closure")
	})
}
`)
		r := &rule.InstRawRule{
			InstBaseRule: rule.InstBaseRule{Name: "closure_target"},
			Func:         "fastPath",
			Pattern:      `^println\("inside-closure"\)$`,
			Raw:          `splitHelper()`,
		}
		_, err := newTestPhase().applyRawRule(t.Context(), r, root)
		require.NoError(t, err)
	})
}

func TestApplyRawRule_DotImportConflictSurfacesAsAnError(t *testing.T) {
	root := parseFile(t, `package main

import rt "runtime"

func Run() {}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "inject_raw",
			Imports: map[string]string{".": "runtime"},
		},
		Func: "Run",
		Raw:  `println("hi")`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "dot-import conflict")
}

func TestApplyRawRule_SkipsDuplicateIdentity(t *testing.T) {
	// Two rule packages can ship the same inject_code content under different
	// names. Identity() is content-derived, so the second apply must not
	// inject again (that redeclares otelcCalls and fails the compile).
	root := parseFile(t, `package main

func Work() {
	println("work")
}
`)
	raw := "otelcCalls := 1\nprintln(\"instrumented\", otelcCalls)"
	ruleA := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "count_work_a"},
		Func:         "Work",
		Raw:          raw,
	}
	ruleB := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "count_work_b"},
		Func:         "Work",
		Raw:          raw,
	}
	require.Equal(t, ruleA.Identity(), ruleB.Identity())

	ip := newTestPhase()
	requireRawRule(t, ip, ruleA, root)
	requireRawRule(t, ip, ruleB, root)

	fn := findFuncDeclInFile(t, root, "Work")
	assigns := 0
	for _, stmt := range fn.Body.List {
		as, ok := stmt.(*dst.AssignStmt)
		if !ok {
			continue
		}
		for _, lhs := range as.Lhs {
			ident, isIdent := lhs.(*dst.Ident)
			if isIdent && ident.Name == "otelcCalls" {
				assigns++
			}
		}
	}
	assert.Equal(t, 1, assigns, "identical inject_code must be applied once")
	assert.Len(t, fn.Body.List, 3, "two injected stmts plus the original println")
}

func TestApplyRawRule_SameRawDifferentPatternAndPlacement(t *testing.T) {
	// Identity() hashes only target/version/func/recv/raw, so two rules that
	// inject the same snippet at different match sites share an Identity().
	// Both must still apply: pattern and placement are part of the application.
	root := parseFile(t, `package main

func Work() {
	println("start")
	println("end")
}
`)
	raw := `println("instrumented")`
	before := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "before_start"},
		Func:         "Work",
		Raw:          raw,
		Pattern:      `^println\("start"\)$`,
		Placement:    "before",
	}
	after := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "after_end"},
		Func:         "Work",
		Raw:          raw,
		Pattern:      `^println\("end"\)$`,
		Placement:    "after",
	}
	require.Equal(t, before.Identity(), after.Identity(),
		"test setup: Identity() must collide so this exercises the omitted fields")

	ip := newTestPhase()
	requireRawRule(t, ip, before, root)
	requireRawRule(t, ip, after, root)

	fn := findFuncDeclInFile(t, root, "Work")
	assert.Equal(t, []string{`"instrumented"`, `"start"`, `"end"`, `"instrumented"`},
		printlnFirstArgs(t, fn),
		"same raw at different pattern/placement must apply twice")
}

func TestApplyRawRule_SameRawDifferentImports(t *testing.T) {
	// Imports are also omitted from Identity(). Distinct alias maps are
	// distinct applications even when the injected snippet is identical.
	root := parseFile(t, `package main

func Work() {}
`)
	raw := `println("instrumented")`
	withFmt := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "with_fmt",
			Imports: map[string]string{"fmt": "fmt"},
		},
		Func: "Work",
		Raw:  raw,
	}
	withLog := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "with_log",
			Imports: map[string]string{"log": "log"},
		},
		Func: "Work",
		Raw:  raw,
	}
	require.Equal(t, withFmt.Identity(), withLog.Identity(),
		"test setup: Identity() must collide so this exercises the omitted Imports field")

	ip := newTestPhase()
	requireRawRule(t, ip, withFmt, root)
	requireRawRule(t, ip, withLog, root)

	fn := findFuncDeclInFile(t, root, "Work")
	assert.Len(t, fn.Body.List, 2, "same raw with different imports must apply twice")
}

func TestApplyRawRule_AppliesToInitInSeparateFiles(t *testing.T) {
	// Go allows one func init() per file. Setup attaches a raw rule targeting
	// init to every matching file; package-wide dedup would skip the second.
	fileA := parseFile(t, `package p

func init() {
	println("a")
}
`)
	fileB := parseFile(t, `package p

func init() {
	println("b")
}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "count_init"},
		Func:         "init",
		Raw:          `println("instrumented")`,
	}

	ip := newTestPhase()
	requireRawRule(t, ip, r, fileA)
	requireRawRule(t, ip, r, fileB)

	initA := findFuncDeclInFile(t, fileA, "init")
	initB := findFuncDeclInFile(t, fileB, "init")
	assert.Equal(t, []string{`"instrumented"`, `"a"`}, printlnFirstArgs(t, initA))
	assert.Equal(t, []string{`"instrumented"`, `"b"`}, printlnFirstArgs(t, initB))
}

func TestApplyRawRule_EmptyPlacementSameAsBefore(t *testing.T) {
	// insertRaw treats omitted placement as "before". Those two spellings
	// must share a dedup key so the same snippet is not injected twice.
	root := parseFile(t, `package main

func Work() {
	println("work")
}
`)
	raw := `println("instrumented")`
	omitted := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "omitted"},
		Func:         "Work",
		Raw:          raw,
		Pattern:      `^println\("work"\)$`,
	}
	before := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "explicit_before"},
		Func:         "Work",
		Raw:          raw,
		Pattern:      `^println\("work"\)$`,
		Placement:    "before",
	}
	require.Equal(t, omitted.Identity(), before.Identity(),
		"test setup: Identity() must collide so this exercises Placement canonicalization")

	ip := newTestPhase()
	requireRawRule(t, ip, omitted, root)
	requireRawRule(t, ip, before, root)

	fn := findFuncDeclInFile(t, root, "Work")
	assert.Equal(t, []string{`"instrumented"`, `"work"`}, printlnFirstArgs(t, fn),
		"empty placement and before must apply once")
}

func TestApplyRawRule_UnrelatedSelectorsInFileDoNotSelectUnusedImport(t *testing.T) {
	tests := []struct {
		name string
		src  string
	}{
		{
			name: "file imports same alias for another package",
			src: `package main

import traced "strings"

func helper() string { return traced.TrimSpace("a") }
func Run() {}
`,
		},
		{
			name: "file uses local variable matching unused rule alias",
			src: `package main

type sink struct{}

func (sink) Do() {}

func helper() {
	traced := sink{}
	traced.Do()
}

func Run() {}
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := parseFile(t, tt.src)
			importsBefore := countImportSpecs(root)
			r := &rule.InstRawRule{
				InstBaseRule: rule.InstBaseRule{
					Name:    "unused_import",
					Imports: map[string]string{"traced": "fmt"},
				},
				Func: "Run",
				Raw:  `_ = 1`,
			}

			_, err := newTestPhase().applyRawRule(t.Context(), r, root)

			require.NoError(t, err)
			assert.Equal(t, importsBefore, countImportSpecs(root))
		})
	}
}

func TestApplyRawRule_TargetNamesExcludedFromRuleAliases(t *testing.T) {
	tests := []struct {
		name string
		src  string
		recv string
		raw  string
	}{
		{
			name: "parameter via FuncArgument",
			src: `package main

type sink struct{}

func (sink) Method() {}

func Run(traced sink) {}
`,
			raw: `{{ .FuncArgument 0 }}.Method()`,
		},
		{
			name: "receiver via Receiver",
			src: `package main

type sink struct{}

func (sink) Method() {}

func (traced sink) Run() {}
`,
			recv: "sink",
			raw:  `{{ .Receiver }}.Method()`,
		},
		{
			name: "parameter matching false-branch rule alias",
			src: `package main

type sink struct{}

func (sink) Method() {}

func Run(traced sink) {}
`,
			raw: `{{ if eq .FuncName "Other" }}traced.Println("x"){{ end }}
{{ .FuncArgument 0 }}.Method()`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := parseFile(t, tt.src)
			r := &rule.InstRawRule{
				InstBaseRule: rule.InstBaseRule{
					Name:    "target_ident",
					Imports: map[string]string{"traced": "fmt"},
				},
				Func: "Run",
				Recv: tt.recv,
				Raw:  tt.raw,
			}

			_, err := newTestPhase().applyRawRule(t.Context(), r, root)

			require.NoError(t, err)
			assert.Zero(t, countImportSpecs(root))
			assert.Contains(t, renderFile(t, root), "traced.Method()")
		})
	}
}

func TestApplyRawRule_RuleAliasAlongsideTargetIdentStillReportsConflict(t *testing.T) {
	root := parseFile(t, `package main

type sink struct{}

func (sink) Method() {}

func Run(traced sink) {}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "shadowed_alongside_arg",
			Imports: map[string]string{"traced": "fmt"},
		},
		Func: "Run",
		Raw:  "{{ .FuncArgument 0 }}.Method()\ntraced.Println(\"hi\")",
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rule import alias conflict")
}

func TestApplyRawRule_InvalidTemplateReturnsError(t *testing.T) {
	root := parseFile(t, `package main

func Run() {}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "bad_template"},
		Func:         "Run",
		Raw:          "{{ .FuncName",
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rendering template")
}

func printlnFirstArgs(t *testing.T, fn *dst.FuncDecl) []string {
	t.Helper()
	args := make([]string, 0, len(fn.Body.List))
	for _, stmt := range fn.Body.List {
		expr, ok := stmt.(*dst.ExprStmt)
		require.True(t, ok, "expected *dst.ExprStmt, got %T", stmt)
		call, ok := expr.X.(*dst.CallExpr)
		require.True(t, ok, "expected *dst.CallExpr, got %T", expr.X)
		ident, ok := call.Fun.(*dst.Ident)
		require.True(t, ok, "expected *dst.Ident, got %T", call.Fun)
		require.Equal(t, "println", ident.Name)
		require.NotEmpty(t, call.Args)
		lit, ok := call.Args[0].(*dst.BasicLit)
		require.True(t, ok, "expected *dst.BasicLit, got %T", call.Args[0])
		args = append(args, lit.Value)
	}
	return args
}

// initBodyLens returns the number of statements in each init function of root.
func initBodyLens(root *dst.File) []int {
	var lens []int
	for _, decl := range root.Decls {
		if fn, ok := decl.(*dst.FuncDecl); ok && fn.Name.Name == "init" {
			lens = append(lens, len(fn.Body.List))
		}
	}
	return lens
}

func TestApplyRawRule_InjectsIntoEveryInit(t *testing.T) {
	root := parseFile(t, `package main

func init() { println("first") }

func Run() {}

func init() { println("second") }
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "every_init"},
		Func:         "init",
		Raw:          `println("injected")`,
	}

	requireRawRule(t, newTestPhase(), r, root)

	assert.Equal(t, []int{2, 2}, initBodyLens(root))
}

func TestApplyRawRule_PatternSkipsInitWithoutMatch(t *testing.T) {
	root := parseFile(t, `package main

func init() { println("first") }

func init() { println("second") }
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "pattern_init"},
		Func:         "init",
		Raw:          `println("injected")`,
		Pattern:      `^println\("second"\)$`,
	}

	requireRawRule(t, newTestPhase(), r, root)

	assert.Equal(t, []int{1, 2}, initBodyLens(root))
}

func TestApplyRawRule_PatternMatchingNoInitFails(t *testing.T) {
	root := parseFile(t, `package main

func init() { println("first") }

func init() { println("second") }
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "pattern_none"},
		Func:         "init",
		Raw:          `println("injected")`,
		Pattern:      `^println\("nope"\)$`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no statement matches the pattern")
}

func TestApplyRawRule_SkipsIgnoredInit(t *testing.T) {
	root := parseFile(t, `package main

//otelc:ignore
func init() { println("ignored") }

func init() { println("kept") }
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "every_init"},
		Func:         "init",
		Raw:          `println("injected")`,
	}

	applied, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.NoError(t, err)
	assert.True(t, applied)
	assert.Equal(t, []int{1, 2}, initBodyLens(root))
}

// TestApplyRawRule_PatternOnlyInIgnoredInit checks that a pattern that no
// other init matches is not an error when an init with //otelc:ignore was
// skipped, as when that init is the only one.
func TestApplyRawRule_PatternOnlyInIgnoredInit(t *testing.T) {
	root := parseFile(t, `package main

//otelc:ignore
func init() { println("target") }

func init() { println("other") }
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "init_pattern"},
		Func:         "init",
		Pattern:      `target`,
		Raw:          `println("injected")`,
	}

	applied, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.NoError(t, err)
	assert.False(t, applied)
	assert.Equal(t, []int{1, 1}, initBodyLens(root))
}

// TestApplyRawRule_PatternMatchingNoInitWithIgnoredInit checks that a
// pattern that matches no init is still an error when one of them has
// //otelc:ignore above it.
func TestApplyRawRule_PatternMatchingNoInitWithIgnoredInit(t *testing.T) {
	for name, source := range map[string]string{
		"two inits": `package main

//otelc:ignore
func init() { println("target") }

func init() { println("other") }
`,
		"only the ignored init": `package main

//otelc:ignore
func init() { println("target") }
`,
	} {
		t.Run(name, func(t *testing.T) {
			r := &rule.InstRawRule{
				InstBaseRule: rule.InstBaseRule{Name: "init_pattern"},
				Func:         "init",
				Pattern:      `typo`,
				Raw:          `println("injected")`,
			}

			_, err := newTestPhase().applyRawRule(t.Context(), r, parseFile(t, source))

			require.Error(t, err)
			assert.Contains(t, err.Error(), "no statement matches the pattern")
		})
	}
}

func TestApplyRawRule_AllTargetsIgnoredLeavesFileUnchanged(t *testing.T) {
	const source = `package main

//otelc:ignore
func Run() {
	println("body")
}
`
	root := parseFile(t, source)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "raw_ignored", Imports: map[string]string{"fmt": "fmt"}},
		Func:         "Run",
		Raw:          `fmt.Println("injected")`,
	}

	applied, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.NoError(t, err)
	assert.False(t, applied)
	assert.Zero(t, countImportSpecs(root), "the rule's import must not be added")
	assert.Equal(t, renderFile(t, parseFile(t, source)), renderFile(t, root))
}

func TestApplyRawRule_IgnoredFunctionWithoutBody(t *testing.T) {
	root := parseFile(t, `package main

//otelc:ignore
func Asm(x int) int
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "raw_asm"},
		Func:         "Asm",
		Raw:          `println("injected")`,
	}

	applied, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.NoError(t, err, "an ignored function is skipped before its body is checked")
	assert.False(t, applied)
}

// TestApplyRawRule_PatternOnIgnoredFunctionErrors checks that a rule that
// cannot be matched against an ignored function reports an error, and does not
// treat the function as one that the rule skips.
func TestApplyRawRule_PatternOnIgnoredFunctionErrors(t *testing.T) {
	tests := []struct {
		name    string
		source  string
		pattern string
		wantErr string
	}{
		{
			name:    "invalid pattern",
			source:  "package main\n\n//otelc:ignore\nfunc Run() { println() }\n",
			pattern: `[`,
			wantErr: "invalid raw rule pattern",
		},
		{
			name:    "function without a body",
			source:  "package main\n\n//otelc:ignore\nfunc Run()\n",
			pattern: `println`,
			wantErr: "no statement matches the pattern",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := parseFile(t, tt.source)
			r := &rule.InstRawRule{
				InstBaseRule: rule.InstBaseRule{Name: "raw_pattern"},
				Func:         "Run",
				Pattern:      tt.pattern,
				Raw:          `println("injected")`,
			}

			applied, err := newTestPhase().applyRawRule(t.Context(), r, root)

			require.ErrorContains(t, err, tt.wantErr)
			assert.False(t, applied)
		})
	}
}

func TestApplyRawRule_AddImportErrorPropagates(t *testing.T) {
	root := parseFile(t, "package main\n\nfunc Run() {}\n")
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "inject_missing",
			Imports: map[string]string{"missing": "example.invalid/nonexistent/pkg"},
		},
		Func: "Run",
		Raw:  `missing.Call()`,
	}

	applied, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.ErrorContains(t, err, "adding imports for inject_missing")
	assert.False(t, applied)
}

// requireRawRule applies r to root and requires no error.
func requireRawRule(t *testing.T, ip *instrumentPhase, r *rule.InstRawRule, root *dst.File) {
	t.Helper()
	_, err := ip.applyRawRule(t.Context(), r, root)
	require.NoError(t, err)
}

func TestApplyRawRule_WithoutFuncLiteralShadowedByEnclosingLocalReportsConflict(t *testing.T) {
	// The literal's own scope is clean, but the function around it declares
	// the rule's alias, so the qualifier would resolve to that local.
	root := parseFile(t, `package main

func Run() {
	traced := sink{}
	f := func() error { return nil }
	_, _ = traced, f
}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "inject_fmt",
			Imports: map[string]string{"traced": "fmt"},
		},
		Kind:       rule.FuncKindLiteral,
		LastResult: "error",
		Raw:        `traced.Println("hi")`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rule import alias conflict in a function literal")
	assert.Contains(t, err.Error(), "func literal")
}

func TestApplyRawRule_WithoutFuncLiteralParameterConflictNamesLiteral(t *testing.T) {
	root := parseFile(t, `package main

var handler = func(traced int) error { return nil }
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "inject_fmt",
			Imports: map[string]string{"traced": "fmt"},
		},
		LastResult: "error",
		Raw:        `traced.Println("hi")`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rule import alias conflict in a function literal")
}

func TestApplyRawRule_WithoutFuncConflictNamesReceiver(t *testing.T) {
	root := parseFile(t, `package main

type T struct{}

func (t *T) Do(traced int) error { return nil }
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "inject_fmt",
			Imports: map[string]string{"traced": "fmt"},
		},
		LastResult: "error",
		Raw:        `traced.Println("hi")`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "func (*T).Do")
}

func TestApplyRawRule_WithoutFuncLiteralInPackageVarShadowedReportsConflict(t *testing.T) {
	root := parseFile(t, `package main

var outer = func(traced int) func() error {
	return func() error { return nil }
}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "inject_fmt",
			Imports: map[string]string{"traced": "fmt"},
		},
		Kind:       rule.FuncKindLiteral,
		Signature:  &rule.FuncSignature{Returns: []string{"error"}},
		LastResult: "error",
		Raw:        `traced.Println("hi")`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rule import alias conflict")
}

func TestApplyRawRule_WithoutFuncSkipsDuplicateOnLiteral(t *testing.T) {
	// The FuncDecl view of a literal is built again for each rule, so the
	// de-duplication must key on the literal itself.
	root := parseFile(t, `package main

var handler = func() error { return nil }
`)
	newRule := func(name string) *rule.InstRawRule {
		return &rule.InstRawRule{
			InstBaseRule: rule.InstBaseRule{Name: name},
			LastResult:   "error",
			Raw:          `println("injected")`,
		}
	}

	ip := newTestPhase()
	requireRawRule(t, ip, newRule("a"), root)
	requireRawRule(t, ip, newRule("b"), root)

	lit := root.Decls[0].(*dst.GenDecl).Specs[0].(*dst.ValueSpec).Values[0].(*dst.FuncLit)
	assert.Len(t, lit.Body.List, 2, "identical inject_code must be applied once")
}

func TestApplyRawRule_WithoutFuncNoMatch(t *testing.T) {
	root := parseFile(t, `package main

func Run() {}
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_errors"},
		LastResult:   "error",
		Raw:          `println("hi")`,
	}

	requireRawRule(t, newTestPhase(), r, root)
	assert.Empty(t, findFuncDeclInFile(t, root, "Run").Body.List)
}

func TestApplyRawRule_WithoutFuncTemplateErrorNamesLiteral(t *testing.T) {
	root := parseFile(t, `package main

var handler = func() error { return nil }
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "receiver"},
		LastResult:   "error",
		Raw:          `println({{ .Receiver }})`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "a function literal has no receiver")
}

func TestApplyRawRule_WithoutFuncParseErrorNamesLiteral(t *testing.T) {
	root := parseFile(t, `package main

var handler = func() error { return nil }
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "broken"},
		LastResult:   "error",
		Raw:          `println({{ "(" }}`,
	}

	_, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing code for func literal")
}

// TestApplyRawRule_WithoutFuncAfterDeclWrap checks that a function literal of
// the source is still a target after an assign_value wrap rewrote the
// initializer that holds it.
func TestApplyRawRule_WithoutFuncAfterDeclWrap(t *testing.T) {
	ip := newTestPhase()
	ip.parser = ast.NewAstParser()
	root, err := ip.parser.ParseSource(`package main

func identity(f func() error) func() error { return f }

var Check = func() error { return nil }
`)
	require.NoError(t, err)

	wrap := &rule.InstDeclRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_check"},
		Identifier:   "Check",
		Kind:         "var",
		Wrap:         "identity({{ . }})",
	}
	require.NoError(t, ip.applyDeclRule(t.Context(), wrap, root))

	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "literals"},
		Kind:         rule.FuncKindLiteral,
		LastResult:   "error",
		Raw:          `println("injected")`,
	}
	applied, err := ip.applyRawRule(t.Context(), r, root)
	require.NoError(t, err)
	assert.True(t, applied, "the source literal moved by the wrap must still be instrumented")
}

func TestApplyRawRule_WithoutFuncSkipsIgnoredFunctionAndItsLiterals(t *testing.T) {
	root := parseFile(t, `package main

//otelc:ignore
func Ignored() error {
	f := func() error { return nil }
	return f()
}

func Kept() error { return nil }
`)
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_errors"},
		LastResult:   "error",
		Raw:          `println("injected")`,
	}

	applied, err := newTestPhase().applyRawRule(t.Context(), r, root)

	require.NoError(t, err)
	assert.True(t, applied)
	ignored := findFuncDeclInFile(t, root, "Ignored")
	assert.Len(t, ignored.Body.List, 2, "the ignored function must be unchanged")
	lit := ignored.Body.List[0].(*dst.AssignStmt).Rhs[0].(*dst.FuncLit)
	assert.Len(t, lit.Body.List, 1, "a literal in the ignored function must be unchanged")
	assert.Len(t, findFuncDeclInFile(t, root, "Kept").Body.List, 2)
}
