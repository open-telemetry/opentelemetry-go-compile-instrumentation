// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"bytes"
	"context"
	"go/token"
	"log/slog"
	"strings"
	"testing"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
)

// The directive sits on a statement inside a function body that holds no
// function literal, so it annotates no function and the rule matches nothing.
const directiveInsideBodySource = `package main

func main() {
	//otelc:span
	value := 1
	println(value)
}
`

const directiveOnFuncSource = `package main

//otelc:span
func foo() {
	println("hello")
}
`

func TestApplyDirectiveRule_NoMatchingFuncs(t *testing.T) {
	root, err := ast.NewAstParser().ParseSource(directiveInsideBodySource)
	require.NoError(t, err)

	r := &rule.InstDirectiveRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "span_directive",
			Imports: map[string]string{"fmt": "fmt"},
		},
		Directive: "otelc:span",
		Template:  `fmt.Println("span start: {{.FuncName}}")`,
	}

	modified, err := newTestPhase().applyDirectiveRule(context.Background(), r, root)

	require.NoError(t, err)
	assert.False(t, modified, "a rule that instruments nothing must not request the globals file")
	assert.Zero(t, countImportSpecs(root), "imports must not be injected when no func is instrumented")
}

func TestApplyDirectiveRule_MatchingFunc(t *testing.T) {
	root, err := ast.NewAstParser().ParseSource(directiveOnFuncSource)
	require.NoError(t, err)

	r := &rule.InstDirectiveRule{
		InstBaseRule: rule.InstBaseRule{Name: "span_directive"},
		Directive:    "otelc:span",
		Template:     `println("span start: {{.FuncName}}")`,
	}

	modified, err := newTestPhase().applyDirectiveRule(context.Background(), r, root)

	require.NoError(t, err)
	assert.True(t, modified)
	funcDecl, ok := root.Decls[0].(*dst.FuncDecl)
	require.True(t, ok, "expected *dst.FuncDecl, got %T", root.Decls[0])
	assert.Len(t, funcDecl.Body.List, 2, "rendered statement should be prepended to the body")
}

func TestRenderDirective(t *testing.T) {
	tests := []struct {
		name          string
		src           string
		template      string
		directiveArgs []ast.DirectiveArg
		withImports   bool
		expected      string
	}{
		{
			name:     "FuncName no spaces",
			src:      "package main\nfunc Foo() {}",
			template: "call({{.FuncName}})",
			expected: "call(Foo)",
		},
		{
			name:     "FuncName with spaces",
			src:      "package main\nfunc Foo() {}",
			template: "call({{ .FuncName }})",
			expected: "call(Foo)",
		},
		{
			name:     "FuncArgument",
			src:      "package main\nfunc Foo(ctx int, name string) {}",
			template: "use({{ .FuncArgument 0 }}, {{ .FuncArgument 1 }})",
			expected: "use(ctx, name)",
		},
		{
			name:     "FuncReturn",
			src:      "package main\nfunc Foo() (int, error) { return 0, nil }",
			template: "check({{ .FuncReturn 0 }}, {{ .FuncReturn 1 }})",
			expected: "check(_unnamedRetVal_h1_0, _unnamedRetVal_h1_1)",
		},
		{
			name:     "counts",
			src:      "package main\nfunc Foo(a, b int) (int, error) { return 0, nil }",
			template: "n={{.FuncArgumentCount}} m={{.FuncReturnCount}}",
			expected: "n=2 m=2",
		},
		{
			name:     "template without any Func tag leaves function untouched",
			src:      "package main\nfunc Foo() {}",
			template: `println("static")`,
			expected: `println("static")`,
		},
		{
			name:     "trim markers",
			src:      "package main\nfunc Foo() {}",
			template: "call({{- .FuncName -}})",
			expected: "call(Foo)",
		},
		{
			name:        "FuncArgumentOfType matched",
			src:         "package main\nimport \"context\"\nfunc Foo(ctx context.Context, name string) {}",
			template:    "use({{ .FuncArgumentOfType \"context.Context\" }})",
			withImports: true,
			expected:    "use(ctx)",
		},
		{
			name:        "FuncArgumentOfType no match",
			src:         "package main\nfunc Foo(name string) {}",
			template:    "use({{ .FuncArgumentOfType \"io.Reader\" }})",
			withImports: true,
			expected:    "use()",
		},
		{
			name:        "FuncReturnOfType matched",
			src:         "package main\nfunc Foo() (int, error) { return 0, nil }",
			template:    "check({{ .FuncReturnOfType \"error\" }})",
			withImports: true,
			expected:    "check(_unnamedRetVal_h1_1)",
		},
		{
			name:        "FuncReturnOfType no match",
			src:         "package main\nfunc Foo() (int, error) { return 0, nil }",
			template:    "check({{ .FuncReturnOfType \"string\" }})",
			withImports: true,
			expected:    "check()",
		},
		{
			name:        "FuncArgumentThatImplements matched",
			src:         "package main\nimport \"context\"\nfunc Foo(name string, ctx context.Context) {}",
			template:    "use({{ .FuncArgumentThatImplements \"context.Context\" }})",
			withImports: true,
			expected:    "use(ctx)",
		},
		{
			name:        "FuncArgumentThatImplements no match",
			src:         "package main\nfunc Foo(name string) {}",
			template:    "use({{ .FuncArgumentThatImplements \"context.Context\" }})",
			withImports: true,
			expected:    "use()",
		},
		{
			name:        "FuncReturnThatImplements matched",
			src:         "package main\nfunc Foo() (int, error) { return 0, nil }",
			template:    "check({{ .FuncReturnThatImplements \"error\" }})",
			withImports: true,
			expected:    "check(_unnamedRetVal_h1_1)",
		},
		{
			name:          "DirectiveArgs ranges over key:value pairs",
			src:           "package main\nfunc Foo() {}",
			template:      "{{ range .DirectiveArgs }}{{.Key}}={{.Value}} {{ end }}",
			directiveArgs: []ast.DirectiveArg{{Key: "span.name", Value: "my-op"}, {Key: "tag", Value: "v1"}},
			expected:      "span.name=my-op tag=v1 ",
		},
		{
			name:          "DirectiveArg looks up a single key",
			src:           "package main\nfunc Foo() {}",
			template:      "name={{ .DirectiveArg \"span.name\" }}",
			directiveArgs: []ast.DirectiveArg{{Key: "span.name", Value: "my-op"}},
			expected:      "name=my-op",
		},
		{
			name:          "DirectiveArg missing key returns empty",
			src:           "package main\nfunc Foo() {}",
			template:      "name={{ .DirectiveArg \"missing\" }}",
			directiveArgs: []ast.DirectiveArg{{Key: "span.name", Value: "my-op"}},
			expected:      "name=",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				funcDecl *dst.FuncDecl
				imports  map[string]string
			)
			if tt.withImports {
				funcDecl, imports = parseFuncWithImports(t, tt.src)
			} else {
				funcDecl = parseFunc(t, tt.src)
			}
			tmpl, err := rule.ParseFuncTemplate(tt.template)
			require.NoError(t, err)

			result, err := renderDirective(tmpl, newFuncTemplateData(funcDecl, tt.directiveArgs, imports, "h1"))

			require.NoError(t, err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestParseFuncTemplate_UnknownTagFails(t *testing.T) {
	_, err := rule.ParseFuncTemplate("{{Bogus}}")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not defined")
}

func TestParseFuncTemplate_CompositeLiteralFails(t *testing.T) {
	// text/template treats every "{{ ... }}" as an action, so incidental
	// adjacent Go braces (e.g. a composite literal like []Point{{X: 1, Y: 2}})
	// fail to parse. Datadog/orchestrion's code.Template has the same
	// limitation for the same reason (plain text/template.Parse with no
	// escaping).
	_, err := rule.ParseFuncTemplate(`attrs := []Point{{X: 1, Y: 2}}; call({{.FuncName}})`)

	require.Error(t, err)
}

func TestRenderDirective_OutOfRangeArgument(t *testing.T) {
	funcDecl := parseFunc(t, "package main\nfunc Foo() {}")
	tmpl, err := rule.ParseFuncTemplate("{{.FuncArgument 0}}")
	require.NoError(t, err)

	_, err = renderDirective(tmpl, newFuncTemplateData(funcDecl, nil, nil, "h1"))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of range")
}

func TestApplyDirectiveRule(t *testing.T) {
	t.Run("successfully applies directive to function with body", func(t *testing.T) {
		r := &rule.InstDirectiveRule{
			InstBaseRule: rule.InstBaseRule{Name: "test_directive"},
			Directive:    "otelc:test",
			Template:     "println(\"{{.FuncName}}\")",
		}
		funcDecl := &dst.FuncDecl{
			Name: dst.NewIdent("myFunc"),
			Type: &dst.FuncType{
				Params: &dst.FieldList{},
			},
			Body: &dst.BlockStmt{
				List: []dst.Stmt{
					&dst.ExprStmt{
						X: &dst.CallExpr{
							Fun: dst.NewIdent("println"),
							Args: []dst.Expr{
								&dst.BasicLit{Kind: token.STRING, Value: `"body"`},
							},
						},
					},
				},
			},
			Decs: dst.FuncDeclDecorations{
				NodeDecs: dst.NodeDecs{
					Start: dst.Decorations{"//otelc:test\n"},
				},
			},
		}
		root := &dst.File{
			Decls: []dst.Decl{funcDecl},
		}

		ip := &instrumentPhase{logger: slog.Default()}
		modified, err := ip.applyDirectiveRule(context.Background(), r, root)
		require.NoError(t, err)
		assert.True(t, modified)
		assert.Len(t, funcDecl.Body.List, 2)
	})

	t.Run("returns error on invalid template syntax", func(t *testing.T) {
		r := &rule.InstDirectiveRule{
			InstBaseRule: rule.InstBaseRule{Name: "test_directive"},
			Directive:    "otelc:test",
			Template:     "println(\"{{FuncName\")",
		}
		// A matching func must be present: applyDirectiveRule now checks for
		// matches before validating the template (see #1045), so an empty file
		// would short-circuit to (false, nil) before ever reaching the invalid
		// template and this test would no longer exercise the path it's testing.
		funcDecl := &dst.FuncDecl{
			Name: dst.NewIdent("myFunc"),
			Type: &dst.FuncType{Params: &dst.FieldList{}},
			Body: &dst.BlockStmt{List: []dst.Stmt{}},
			Decs: dst.FuncDeclDecorations{
				NodeDecs: dst.NodeDecs{
					Start: dst.Decorations{"//otelc:test\n"},
				},
			},
		}
		root := &dst.File{Decls: []dst.Decl{funcDecl}}

		ip := &instrumentPhase{logger: slog.Default()}
		modified, err := ip.applyDirectiveRule(context.Background(), r, root)
		require.Error(t, err)
		assert.False(t, modified)
	})

	t.Run("returns error on unknown template tag", func(t *testing.T) {
		r := &rule.InstDirectiveRule{
			InstBaseRule: rule.InstBaseRule{Name: "test_directive"},
			Directive:    "otelc:test",
			Template:     "println(\"{{.UnknownTag}}\")",
		}
		funcDecl := &dst.FuncDecl{
			Name: dst.NewIdent("myFunc"),
			Type: &dst.FuncType{Params: &dst.FieldList{}},
			Body: &dst.BlockStmt{List: []dst.Stmt{}},
			Decs: dst.FuncDeclDecorations{
				NodeDecs: dst.NodeDecs{
					Start: dst.Decorations{"//otelc:test\n"},
				},
			},
		}
		root := &dst.File{Decls: []dst.Decl{funcDecl}}

		ip := &instrumentPhase{logger: slog.Default()}
		modified, err := ip.applyDirectiveRule(context.Background(), r, root)
		require.Error(t, err)
		assert.False(t, modified)
		assert.Contains(t, err.Error(), "can't evaluate field UnknownTag")
	})

	t.Run("returns error on invalid Go syntax in rendered snippet", func(t *testing.T) {
		r := &rule.InstDirectiveRule{
			InstBaseRule: rule.InstBaseRule{Name: "test_directive"},
			Directive:    "otelc:test",
			Template:     "println( { {{.FuncName}}",
		}
		funcDecl := &dst.FuncDecl{
			Name: dst.NewIdent("myFunc"),
			Type: &dst.FuncType{Params: &dst.FieldList{}},
			Body: &dst.BlockStmt{List: []dst.Stmt{}},
			Decs: dst.FuncDeclDecorations{
				NodeDecs: dst.NodeDecs{
					Start: dst.Decorations{"//otelc:test\n"},
				},
			},
		}
		root := &dst.File{Decls: []dst.Decl{funcDecl}}

		ip := &instrumentPhase{logger: slog.Default()}
		modified, err := ip.applyDirectiveRule(context.Background(), r, root)
		require.Error(t, err)
		assert.False(t, modified)
		assert.Contains(t, err.Error(), "parsing rendered template")
	})

	t.Run("returns error when directive args fail to parse", func(t *testing.T) {
		r := &rule.InstDirectiveRule{
			InstBaseRule: rule.InstBaseRule{Name: "test_directive"},
			Directive:    "otelc:test",
			Template:     "println(\"{{.FuncName}}\")",
		}
		funcDecl := &dst.FuncDecl{
			Name: dst.NewIdent("myFunc"),
			Type: &dst.FuncType{Params: &dst.FieldList{}},
			Body: &dst.BlockStmt{List: []dst.Stmt{}},
			Decs: dst.FuncDeclDecorations{
				NodeDecs: dst.NodeDecs{
					// Unclosed quote makes tokenize (via FindFuncsByDirective) fail
					// before any imports or template work happens.
					Start: dst.Decorations{"//otelc:test key:\"unterminated\n"},
				},
			},
		}
		root := &dst.File{Decls: []dst.Decl{funcDecl}}

		ip := &instrumentPhase{logger: slog.Default()}
		modified, err := ip.applyDirectiveRule(context.Background(), r, root)
		require.Error(t, err)
		assert.False(t, modified)
		assert.Contains(t, err.Error(), "parsing directive args")
	})

	t.Run("declared-but-unused rule import does not error on an alias conflict", func(t *testing.T) {
		// The rule declares an import that its own template never
		// references, so nothing in the injected code needs "context" to
		// resolve and the import is not added.
		r := &rule.InstDirectiveRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    "test_directive",
				Imports: map[string]string{"context": "context"},
			},
			Directive: "otelc:test",
			Template:  "println(\"{{.FuncName}}\")",
		}
		funcDecl := &dst.FuncDecl{
			Name: dst.NewIdent("myFunc"),
			Type: &dst.FuncType{Params: &dst.FieldList{}},
			Body: &dst.BlockStmt{List: []dst.Stmt{}},
			Decs: dst.FuncDeclDecorations{
				NodeDecs: dst.NodeDecs{
					Start: dst.Decorations{"//otelc:test\n"},
				},
			},
		}
		root := &dst.File{
			Decls: []dst.Decl{
				&dst.GenDecl{
					Tok: token.IMPORT,
					Specs: []dst.Spec{
						&dst.ImportSpec{
							Name: dst.NewIdent("ctx"),
							Path: &dst.BasicLit{Value: `"context"`},
						},
					},
				},
				funcDecl,
			},
		}

		ip := &instrumentPhase{logger: slog.Default()}
		modified, err := ip.applyDirectiveRule(context.Background(), r, root)
		require.NoError(t, err)
		assert.True(t, modified)
	})

	t.Run("rule import alias mismatch imports the rule's alias", func(t *testing.T) {
		// The template references "context", the rule's own alias for
		// "context", but the file already imports it as "ctx". The
		// injected code keeps "context", and "context" is imported again
		// under that alias.
		r := &rule.InstDirectiveRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    "test_directive",
				Imports: map[string]string{"context": "context"},
			},
			Directive: "otelc:test",
			Template:  "context.TODO()",
		}
		funcDecl := &dst.FuncDecl{
			Name: dst.NewIdent("myFunc"),
			Type: &dst.FuncType{Params: &dst.FieldList{}},
			Body: &dst.BlockStmt{List: []dst.Stmt{}},
			Decs: dst.FuncDeclDecorations{
				NodeDecs: dst.NodeDecs{
					Start: dst.Decorations{"//otelc:test\n"},
				},
			},
		}
		root := &dst.File{
			Decls: []dst.Decl{
				&dst.GenDecl{
					Tok: token.IMPORT,
					Specs: []dst.Spec{
						&dst.ImportSpec{
							Name: dst.NewIdent("ctx"),
							Path: &dst.BasicLit{Value: `"context"`},
						},
					},
				},
				funcDecl,
				&dst.GenDecl{
					Tok: token.VAR,
					Specs: []dst.Spec{&dst.ValueSpec{
						Names:  []*dst.Ident{dst.NewIdent("_")},
						Values: []dst.Expr{&dst.SelectorExpr{X: dst.NewIdent("ctx"), Sel: dst.NewIdent("Background")}},
					}},
				},
			},
		}

		ip := &instrumentPhase{logger: slog.Default()}
		modified, err := ip.applyDirectiveRule(context.Background(), r, root)

		require.NoError(t, err)
		assert.True(t, modified)
		require.Len(t, funcDecl.Body.List, 1)
		stmt, ok := funcDecl.Body.List[0].(*dst.ExprStmt)
		require.True(t, ok, "expected *dst.ExprStmt, got %T", funcDecl.Body.List[0])
		call, ok := stmt.X.(*dst.CallExpr)
		require.True(t, ok, "expected *dst.CallExpr, got %T", stmt.X)
		sel, ok := call.Fun.(*dst.SelectorExpr)
		require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
		ident, ok := sel.X.(*dst.Ident)
		require.True(t, ok)
		assert.Equal(t, "context", ident.Name, "injected code must keep the rule's alias")
		assert.Equal(t, "TODO", sel.Sel.Name)
		assert.Equal(
			t,
			2,
			countImportSpecs(root),
			"the rule's alias must be imported next to the file's import",
		)
	})

	t.Run("dot-import conflict surfaces as an error", func(t *testing.T) {
		r := &rule.InstDirectiveRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    "test_directive",
				Imports: map[string]string{".": "runtime"},
			},
			Directive: "otelc:test",
			Template:  "println(\"{{.FuncName}}\")",
		}
		funcDecl := &dst.FuncDecl{
			Name: dst.NewIdent("myFunc"),
			Type: &dst.FuncType{Params: &dst.FieldList{}},
			Body: &dst.BlockStmt{List: []dst.Stmt{}},
			Decs: dst.FuncDeclDecorations{
				NodeDecs: dst.NodeDecs{
					Start: dst.Decorations{"//otelc:test\n"},
				},
			},
		}
		root := &dst.File{
			Decls: []dst.Decl{
				&dst.GenDecl{
					Tok: token.IMPORT,
					Specs: []dst.Spec{
						&dst.ImportSpec{
							Name: dst.NewIdent("rt"),
							Path: &dst.BasicLit{Value: `"runtime"`},
						},
					},
				},
				funcDecl,
			},
		}

		ip := &instrumentPhase{logger: slog.Default()}
		modified, err := ip.applyDirectiveRule(context.Background(), r, root)

		require.Error(t, err)
		assert.False(t, modified)
		assert.Contains(t, err.Error(), "dot-import conflict")
	})

	t.Run("template parse failure short-circuits before imports are added", func(t *testing.T) {
		r := &rule.InstDirectiveRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    "test_directive",
				Imports: map[string]string{"context": "context"},
			},
			Directive: "otelc:test",
			Template:  "println(\"{{FuncName\")",
		}
		funcDecl := &dst.FuncDecl{
			Name: dst.NewIdent("myFunc"),
			Type: &dst.FuncType{Params: &dst.FieldList{}},
			Body: &dst.BlockStmt{List: []dst.Stmt{}},
			Decs: dst.FuncDeclDecorations{
				NodeDecs: dst.NodeDecs{
					Start: dst.Decorations{"//otelc:test\n"},
				},
			},
		}
		root := &dst.File{Decls: []dst.Decl{funcDecl}}

		ip := &instrumentPhase{logger: slog.Default()}
		modified, err := ip.applyDirectiveRule(context.Background(), r, root)
		require.Error(t, err)
		assert.False(t, modified)
		// The template is parsed before imports are added, so a rule with a
		// broken template must fail without ever touching the file's imports.
		assert.Zero(t, countImportSpecs(root))
	})
}

func TestApplyDirectiveRule_RuleAliasForUnaliasedImportedPath(t *testing.T) {
	// The target file imports a divergent-name dependency unaliased. Its name
	// comes from ip.importNames, not a live package lookup, and the rule's
	// alias is imported next to it.
	const importPath = "github.com/redis/go-redis/v9"
	root, err := ast.NewAstParser().ParseSource(`package main

import "` + importPath + `"

var _ = redis.Nil

//otelc:test
func foo() {
	println("hello")
}
`)
	require.NoError(t, err)

	r := &rule.InstDirectiveRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "test_directive",
			Imports: map[string]string{"traced": importPath},
		},
		Directive: "otelc:test",
		Template:  "traced.NewClient()",
	}

	ip := &instrumentPhase{logger: slog.Default()}
	ip.importNames = map[string]string{importPath: "redis"}

	modified, err := ip.applyDirectiveRule(context.Background(), r, root)

	require.NoError(t, err)
	assert.True(t, modified)
	funcDecl := findFuncDeclInFile(t, root, "foo")
	require.Len(t, funcDecl.Body.List, 2)
	stmt, ok := funcDecl.Body.List[0].(*dst.ExprStmt)
	require.True(t, ok, "expected *dst.ExprStmt, got %T", funcDecl.Body.List[0])
	call, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", stmt.X)
	sel, ok := call.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", ident.Name, "injected code must keep the rule's alias")
	assert.Equal(t, "NewClient", sel.Sel.Name)
	assert.Equal(t, 2, countImportSpecs(root), "the rule's alias must be imported next to the file's import")
}

func TestApplyDirectiveRule_RuleAliasShadowedByParameterReportsConflict(t *testing.T) {
	root, err := ast.NewAstParser().ParseSource(`package main

import f "fmt"

//otelc:test
func foo(traced sink) {
	println("hello")
}
`)
	require.NoError(t, err)

	r := &rule.InstDirectiveRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "test_directive",
			Imports: map[string]string{"traced": "fmt"},
		},
		Directive: "otelc:test",
		Template:  "traced.Println()",
	}

	modified, err := newTestPhase().applyDirectiveRule(context.Background(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rule import alias conflict")
	assert.False(t, modified)
	funcDecl := findFuncDeclInFile(t, root, "foo")
	require.Len(t, funcDecl.Body.List, 1, "must not inject code that would resolve to the wrong identifier")
}

func TestApplyDirectiveRule_FuncLitRuleAliasShadowedByEnclosingScopeReportsConflict(t *testing.T) {
	tests := []struct {
		name string
		src  string
	}{
		{
			name: "enclosing func parameter",
			src: `package main

import f "fmt"

func foo(traced sink) {
	//otelc:test
	inner := func() {
		println("hello")
	}
	inner()
}
`,
		},
		{
			name: "enclosing block variable",
			src: `package main

import f "fmt"

func foo() {
	if traced := 1; traced > 0 {
		//otelc:test
		inner := func() {
			println("hello")
		}
		inner()
	}
}
`,
		},
		{
			name: "package-level enclosing func literal parameter",
			src: `package main

import f "fmt"

var outer = func(traced int) {
	//otelc:test
	inner := func() {
		println("hello")
	}
	inner()
}
`,
		},
		{
			name: "package-level enclosing func literal local",
			src: `package main

import f "fmt"

var outer = func() {
	traced := 1
	//otelc:test
	inner := func() {
		println(traced)
	}
	inner()
}
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, err := ast.NewAstParser().ParseSource(tt.src)
			require.NoError(t, err)

			r := &rule.InstDirectiveRule{
				InstBaseRule: rule.InstBaseRule{
					Name:    "test_directive",
					Imports: map[string]string{"traced": "fmt"},
				},
				Directive: "otelc:test",
				Template:  "traced.Println()",
			}

			modified, err := newTestPhase().applyDirectiveRule(context.Background(), r, root)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "rule import alias conflict")
			assert.False(t, modified)
		})
	}
}

const directiveOnFuncLiteralsSource = `package main

import "errors"

func run(f func()) { f() }

func main() {
	//otelc:test
	local := func(a int, _ string) (int, error) {
		return a, errors.New("failed")
	}
	_, _ = local(1, "x")

	run(
		//otelc:test
		func() {
			println("argument")
		},
	)
}
`

// funcLitAt returns the function literal on the right side of the
// assignment at body index idx of the function name in root.
func funcLitAt(t *testing.T, root *dst.File, name string, idx int) *dst.FuncLit {
	t.Helper()
	stmt, ok := findFuncDeclInFile(t, root, name).Body.List[idx].(*dst.AssignStmt)
	require.True(t, ok, "expected *dst.AssignStmt at index %d", idx)
	lit, ok := stmt.Rhs[0].(*dst.FuncLit)
	require.True(t, ok, "expected *dst.FuncLit, got %T", stmt.Rhs[0])
	return lit
}

func TestApplyDirectiveRule_FuncLiterals(t *testing.T) {
	root, err := ast.NewAstParser().ParseSource(directiveOnFuncLiteralsSource)
	require.NoError(t, err)

	r := &rule.InstDirectiveRule{
		InstBaseRule: rule.InstBaseRule{Name: "test_directive"},
		Directive:    "otelc:test",
		Template:     `println("{{ .FuncName }}", "{{ .FuncReturnOfType "error" }}")`,
	}

	modified, err := newTestPhase().applyDirectiveRule(context.Background(), r, root)

	require.NoError(t, err)
	assert.True(t, modified)

	local := funcLitAt(t, root, "main", 0)
	require.Len(t, local.Body.List, 2, "rendered statement should be prepended to the literal body")
	assert.Equal(t, []string{`""`, `"_unnamedRetVal_` + r.Identity() + `_1"`}, callArgs(t, local.Body.List[0]))
	results := local.Type.Results.List
	require.Len(t, results, 2)
	require.Len(t, results[1].Names, 1, "the unnamed error result must be named so injected code can read it")
	assert.Equal(t, "_unnamedRetVal_"+r.Identity()+"_1", results[1].Names[0].Name)

	runStmt, ok := findFuncDeclInFile(t, root, "main").Body.List[2].(*dst.ExprStmt)
	require.True(t, ok)
	argument, ok := runStmt.X.(*dst.CallExpr).Args[0].(*dst.FuncLit)
	require.True(t, ok)
	require.Len(t, argument.Body.List, 2)
	assert.Equal(t, []string{`""`, `""`}, callArgs(t, argument.Body.List[0]))
}

func TestRenderDirective_FuncLit(t *testing.T) {
	root, err := ast.NewAstParser().ParseSource(directiveOnFuncLiteralsSource)
	require.NoError(t, err)
	lit := funcLitAt(t, root, "main", 0)

	tmpl, err := rule.ParseFuncTemplate(
		`{{ .FuncName }}|{{ .FuncArgumentCount }}|{{ .FuncArgument 0 }}|{{ .FuncArgument 1 }}|` +
			`{{ .FuncReturnCount }}|{{ .FuncReturn 0 }}|{{ .FuncArgumentOfType "int" }}|{{ .DirectiveArg "k" }}`)
	require.NoError(t, err)

	result, err := renderDirective(tmpl,
		newFuncTemplateData(funcLitDecl(lit), []ast.DirectiveArg{{Key: "k", Value: "v"}}, nil, "h1"))

	require.NoError(t, err)
	assert.Equal(t, "|2|a|_ignoredParam_h1_0|2|_unnamedRetVal_h1_0|a|v", result)
	assert.Equal(t, "_ignoredParam_h1_0", lit.Type.Params.List[1].Names[0].Name,
		"a blank parameter of the literal must be renamed in place")
	assert.Equal(t, "_unnamedRetVal_h1_0", lit.Type.Results.List[0].Names[0].Name,
		"an unnamed result of the literal must be renamed in place")
}

func TestApplyDirectiveRule_WarnsOnStrayDirective(t *testing.T) {
	ip := newTestPhase()
	var logs bytes.Buffer
	ip.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ip.parser = ast.NewAstParser()
	root, err := ip.parser.ParseSource(`package main

func run(f func()) { f() }

func main() {
	//otelc:test
	run(func() {})

	//otelc:test
	f := func() {}
	f()
}
`)
	require.NoError(t, err)

	r := &rule.InstDirectiveRule{
		InstBaseRule: rule.InstBaseRule{Name: "test_directive"},
		Directive:    "otelc:test",
		Template:     `println("{{ .FuncName }}")`,
	}

	modified, err := ip.applyDirectiveRule(context.Background(), r, root)

	require.NoError(t, err)
	assert.True(t, modified)
	out := logs.String()
	assert.Equal(t, 1, strings.Count(out, "Ignoring directive comment that annotates no function"), out)
	assert.Contains(t, out, "level=WARN")
	assert.Contains(t, out, "pos=7:2", "the warning must point at the call that holds the directive")
	assert.Contains(t, out, "func=\"literal at 10:7\"")
}

// callArgs returns the arguments of the call in the expression statement stmt.
func callArgs(t *testing.T, stmt dst.Stmt) []string {
	t.Helper()
	exprStmt, ok := stmt.(*dst.ExprStmt)
	require.True(t, ok, "expected *dst.ExprStmt, got %T", stmt)
	call, ok := exprStmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", exprStmt.X)
	args := make([]string, 0, len(call.Args))
	for _, arg := range call.Args {
		args = append(args, exprString(t, arg))
	}
	return args
}

func TestApplyDirectiveRule_UnrelatedSelectorsAndTargetNamesExcluded(t *testing.T) {
	t.Run("unrelated file alias not selected", func(t *testing.T) {
		root, err := ast.NewAstParser().ParseSource(`package main

import traced "strings"

func helper() string { return traced.TrimSpace("a") }

//otelc:test
func foo() {}
`)
		require.NoError(t, err)
		r := &rule.InstDirectiveRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    "test_directive",
				Imports: map[string]string{"traced": "fmt"},
			},
			Directive: "otelc:test",
			Template:  `_ = 1`,
		}

		modified, err := newTestPhase().applyDirectiveRule(context.Background(), r, root)

		require.NoError(t, err)
		assert.True(t, modified)
		assert.Equal(t, 1, countImportSpecs(root))
	})

	t.Run("FuncArgument naming rule alias is not flagged or imported", func(t *testing.T) {
		root, err := ast.NewAstParser().ParseSource(`package main

type sink struct{}

func (sink) Method() {}

//otelc:test
func foo(traced sink) {}
`)
		require.NoError(t, err)
		r := &rule.InstDirectiveRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    "test_directive",
				Imports: map[string]string{"traced": "fmt"},
			},
			Directive: "otelc:test",
			Template:  `{{ .FuncArgument 0 }}.Method()`,
		}

		modified, err := newTestPhase().applyDirectiveRule(context.Background(), r, root)

		require.NoError(t, err)
		assert.True(t, modified)
		assert.Zero(t, countImportSpecs(root))
	})

	t.Run("explicit rule alias alongside FuncArgument still reports conflict", func(t *testing.T) {
		root, err := ast.NewAstParser().ParseSource(`package main

type sink struct{}

func (sink) Method() {}

//otelc:test
func foo(traced sink) {}
`)
		require.NoError(t, err)
		r := &rule.InstDirectiveRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    "test_directive",
				Imports: map[string]string{"traced": "fmt"},
			},
			Directive: "otelc:test",
			Template:  "{{ .FuncArgument 0 }}.Method()\ntraced.Println()",
		}

		modified, err := newTestPhase().applyDirectiveRule(context.Background(), r, root)

		require.Error(t, err)
		assert.False(t, modified)
		assert.Contains(t, err.Error(), "rule import alias conflict")
	})
}

func TestApplyDirectiveRule_SkipsIgnoredFunctionAndItsLiterals(t *testing.T) {
	root, err := ast.NewAstParser().ParseSource(`package main

//otelc:ignore
//otelc:span
func ignored() {
	//otelc:span
	inner := func() {
		println("inner")
	}
	inner()
}

//otelc:span
func kept() {
	println("kept")
}
`)
	require.NoError(t, err)
	r := &rule.InstDirectiveRule{
		InstBaseRule: rule.InstBaseRule{Name: "span_directive"},
		Directive:    "otelc:span",
		Template:     `println("span")`,
	}

	modified, err := newTestPhase().applyDirectiveRule(context.Background(), r, root)

	require.NoError(t, err)
	assert.True(t, modified)
	assert.Len(t, findFuncDeclInFile(t, root, "ignored").Body.List, 2)
	assert.Len(t, funcLitAt(t, root, "ignored", 0).Body.List, 1, "a literal in an ignored function is skipped")
	assert.Len(t, findFuncDeclInFile(t, root, "kept").Body.List, 2)
}

func TestApplyDirectiveRule_AllTargetsIgnoredAddsNoImport(t *testing.T) {
	root, err := ast.NewAstParser().ParseSource(`package main

//otelc:ignore
//otelc:span
func ignored() {
	println("ignored")
}
`)
	require.NoError(t, err)
	r := &rule.InstDirectiveRule{
		InstBaseRule: rule.InstBaseRule{Name: "span_directive", Imports: map[string]string{"fmt": "fmt"}},
		Directive:    "otelc:span",
		Template:     `fmt.Println("span")`,
	}

	modified, err := newTestPhase().applyDirectiveRule(context.Background(), r, root)

	require.NoError(t, err)
	assert.False(t, modified)
	assert.Len(t, findFuncDeclInFile(t, root, "ignored").Body.List, 1)
	assert.Zero(t, countImportSpecs(root), "the rule's import must not be added")
}

func TestApplyDirectiveRule_IgnoredFunctionWithoutBody(t *testing.T) {
	root, err := ast.NewAstParser().ParseSource(`package main

//otelc:ignore
//otelc:span
func Asm(x int) int
`)
	require.NoError(t, err)
	r := &rule.InstDirectiveRule{
		InstBaseRule: rule.InstBaseRule{Name: "span_directive"},
		Directive:    "otelc:span",
		Template:     `println("span")`,
	}

	modified, err := newTestPhase().applyDirectiveRule(context.Background(), r, root)

	require.NoError(t, err, "an ignored function is skipped before its body is checked")
	assert.False(t, modified)
}
