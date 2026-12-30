// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"bytes"
	"fmt"
	goast "go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/gcexportdata"

	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/imports"
	"go.opentelemetry.io/otelc/tool/internal/rule"
)

// makeCallFile builds a minimal *dst.File containing a single function whose
// body consists of a single expression statement holding the given call.
func makeCallFile(call *dst.CallExpr) *dst.File {
	return &dst.File{
		Name: &dst.Ident{Name: "main"},
		Decls: []dst.Decl{
			&dst.FuncDecl{
				Name: &dst.Ident{Name: "f"},
				Type: &dst.FuncType{Params: &dst.FieldList{}},
				Body: &dst.BlockStmt{
					List: []dst.Stmt{
						&dst.ExprStmt{X: call},
					},
				},
			},
		},
	}
}

func httpGetCall() *dst.CallExpr {
	return &dst.CallExpr{
		Fun: &dst.SelectorExpr{
			X:   &dst.Ident{Name: "http", Path: "net/http"},
			Sel: &dst.Ident{Name: "Get"},
		},
		Args: []dst.Expr{&dst.BasicLit{Kind: token.STRING, Value: `"url"`}},
	}
}

func httpGetRule(replace string) *rule.InstCallRule {
	return &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_get"},
		FunctionCall: "net/http.Get",
		ImportPath:   "net/http",
		FuncName:     "Get",
		Replace:      replace,
	}
}

func TestWalkCallsWithEnclosingFunc_VisitsAllCallsWithEnclosingFunc(t *testing.T) {
	root := parseFile(t, `package main

import "fmt"

var result = fmt.Sprintf("x")

func A() {
	fmt.Println("a")
}

func B() {
	fmt.Println("b1")
	fmt.Println("b2")
}
`)

	var enclosingNames []string
	walkCallsWithEnclosingFunc(root, func(_ *dst.CallExpr, enclosing callEnclosure) bool {
		name := "<none>"
		if enclosing.funcDecl != nil {
			name = enclosing.funcDecl.Name.Name
		}
		enclosingNames = append(enclosingNames, name)
		return true
	})

	assert.Equal(t, []string{"<none>", "A", "B", "B"}, enclosingNames)
}

func TestWalkCallsWithEnclosingFunc_StopsWithinDecl(t *testing.T) {
	root := parseFile(t, `package main

import "fmt"

func A() {
	fmt.Println("first")
	fmt.Println("second")
}
`)

	visited := 0
	walkCallsWithEnclosingFunc(root, func(_ *dst.CallExpr, _ callEnclosure) bool {
		visited++
		return false
	})

	assert.Equal(t, 1, visited, "must stop inspecting further calls within the same decl once fn returns false")
}

func TestWalkCallsWithEnclosingFunc_StopsAcrossDecls(t *testing.T) {
	root := parseFile(t, `package main

import "fmt"

func A() {
	fmt.Println("a")
}

func B() {
	fmt.Println("b")
}
`)

	var visited []string
	walkCallsWithEnclosingFunc(root, func(_ *dst.CallExpr, enclosing callEnclosure) bool {
		visited = append(visited, enclosing.funcDecl.Name.Name)
		return false
	})

	assert.Equal(t, []string{"A"}, visited)
}

// --- applyCallRule tests ---

func TestApplyCallRule_Success(t *testing.T) {
	file := makeCallFile(httpGetCall())
	r := httpGetRule("traced({{ . }})")

	modified, err := newTestPhase().applyCallRule(t.Context(), r, file)

	require.NoError(t, err)
	require.True(t, modified, "the rule should have changed the file")
	stmt := file.Decls[0].(*dst.FuncDecl).Body.List[0].(*dst.ExprStmt)
	outerCall, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr after wrap, got %T", stmt.X)
	fn, ok := outerCall.Fun.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", fn.Name)
	require.Len(t, outerCall.Args, 1)
	_, ok = outerCall.Args[0].(*dst.CallExpr)
	require.True(t, ok, "expected inner argument to be a call expression")
}

// TestApplyCallRule_DotImportedCallMatches is the regression test for #1957:
// a function_call rule must match an unqualified call to its target
// function when the file dot-imports the target package, the same way a
// dot-imported identifier resolves for the Go compiler itself.
func TestApplyCallRule_DotImportedCallMatches(t *testing.T) {
	file := parseFile(t, `package main

import . "net/http"

func f() {
	Get("url")
}
`)
	r := httpGetRule("traced({{ . }})")

	modified, err := newTestPhase().applyCallRule(t.Context(), r, file)

	require.NoError(t, err)
	require.True(t, modified, "a dot-imported call must still match the rule")
	stmt := file.Decls[1].(*dst.FuncDecl).Body.List[0].(*dst.ExprStmt)
	outerCall, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr after wrap, got %T", stmt.X)
	fn, ok := outerCall.Fun.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", fn.Name)
}

// TestApplyCallRule_DotImportedNameShadowedByLocalDoesNotMatch guards the
// flip side of #1957: a local declaration that shadows the dot-imported
// name is not the target package's function, the same as a qualified call
// through a shadowed package alias (TestMatchesCallRule_ShadowedPackageDoesNotMatch).
func TestApplyCallRule_DotImportedNameShadowedByLocalDoesNotMatch(t *testing.T) {
	file := parseFile(t, `package main

import . "net/http"

func Get(url string) {}

func f() {
	Get("url")
}
`)
	r := httpGetRule("traced({{ . }})")

	modified, err := newTestPhase().applyCallRule(t.Context(), r, file)

	require.NoError(t, err)
	assert.False(t, modified, "a call to a locally declared Get must not match net/http.Get")
}

func TestApplyCallRule_NonCallExprResult(t *testing.T) {
	// Replace produces a selector expression, not a call expression.
	file := makeCallFile(httpGetCall())
	r := httpGetRule("{{ . }}.Response")

	modified, err := newTestPhase().applyCallRule(t.Context(), r, file)

	require.NoError(t, err)
	require.True(t, modified, "the rule should have changed the file")
	stmt := file.Decls[0].(*dst.FuncDecl).Body.List[0].(*dst.ExprStmt)
	_, ok := stmt.X.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr after wrap, got %T", stmt.X)
}

func TestApplyCallRule_InvalidTemplate(t *testing.T) {
	// An unclosed template tag fails text/template parsing in newCallTemplate.
	file := makeCallFile(httpGetCall())
	r := httpGetRule("wrapper({{")

	modified, err := newTestPhase().applyCallRule(t.Context(), r, file)

	require.Error(t, err)
	require.False(t, modified, "a rule that matched nothing or failed must not report a change")
	assert.Contains(t, err.Error(), "failed to parse template")
}

func TestApplyCallRule_AppendArgs(t *testing.T) {
	file := makeCallFile(httpGetCall())
	r := httpGetRule("")
	r.AppendArgs = []string{"traced.Context()"}
	r.Imports = map[string]string{"traced": "fmt"}

	modified, err := newTestPhase().applyCallRule(t.Context(), r, file)

	require.NoError(t, err)
	require.True(t, modified, "the rule should have changed the file")
	fn := findFuncDeclInFile(t, file, "f")
	stmt := fn.Body.List[0].(*dst.ExprStmt)
	call, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", stmt.X)
	require.Len(t, call.Args, 2, "append_args must append onto the matched call")
	assert.True(t, fileImportsPath(file, "fmt"), "import must be added for the append_args-only match")
}

func TestApplyCallRule_InvalidAppendArgs(t *testing.T) {
	file := makeCallFile(httpGetCall())
	r := httpGetRule("")
	r.AppendArgs = []string{"func("}

	_, err := newTestPhase().applyCallRule(t.Context(), r, file)

	require.Error(t, err)
	assert.Contains(t, err.Error(), `append_args entry "func("`)
}

func TestApplyCallRule_AppendArgsWithoutMatch(t *testing.T) {
	// No matching call site: applyCallRule must no-op, including skipping
	// import injection, even though Imports is set on the rule.
	file := makeCallFile(&dst.CallExpr{
		Fun: &dst.SelectorExpr{
			X:   &dst.Ident{Name: "fmt", Path: "fmt"},
			Sel: &dst.Ident{Name: "Println"},
		},
		Args: []dst.Expr{&dst.BasicLit{Kind: token.STRING, Value: `"hello"`}},
	})
	r := httpGetRule("")
	r.AppendArgs = []string{"traced.Context()"}
	r.Imports = map[string]string{"traced": "example.com/traced"}

	modified, err := newTestPhase().applyCallRule(t.Context(), r, file)

	require.NoError(t, err)
	require.False(t, modified, "a rule that matched nothing or failed must not report a change")
	assert.False(t, fileImportsPath(file, "example.com/traced"))
}

func TestApplyCallRule_ReplaceHonorsIgnoreDirective(t *testing.T) {
	root := parseFile(t, `package main

import "net/http"

func Run() {
	//otelc:ignore
	http.Get("ignored")
	http.Get("kept")
}
`)
	r := httpGetRule("traced({{ . }})")

	_, err := newTestPhase().applyCallRule(t.Context(), r, root)

	require.NoError(t, err)
	fn := findFuncDeclInFile(t, root, "Run")
	ignoredStmt := fn.Body.List[0].(*dst.ExprStmt)
	_, ignoredStillBare := ignoredStmt.X.(*dst.CallExpr)
	assert.True(t, ignoredStillBare, "annotated call site must keep its original form")

	keptStmt := fn.Body.List[1].(*dst.ExprStmt)
	keptCall, ok := keptStmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr after wrap, got %T", keptStmt.X)
	fnIdent, ok := keptCall.Fun.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", fnIdent.Name, "the other call site to the same function must stay instrumented")
}

func TestApplyCallRule_AppendArgsHonorsIgnoreDirective(t *testing.T) {
	root := parseFile(t, `package main

import "net/http"

func Run() {
	//otelc:ignore
	http.Get("ignored")
	http.Get("kept")
}
`)
	r := httpGetRule("")
	r.AppendArgs = []string{"traced.Context()"}
	r.Imports = map[string]string{"traced": "fmt"}

	_, err := newTestPhase().applyCallRule(t.Context(), r, root)

	require.NoError(t, err)
	fn := findFuncDeclInFile(t, root, "Run")
	ignoredCall := fn.Body.List[0].(*dst.ExprStmt).X.(*dst.CallExpr)
	assert.Len(t, ignoredCall.Args, 1, "annotated call site must not gain the appended argument")

	keptCall := fn.Body.List[1].(*dst.ExprStmt).X.(*dst.CallExpr)
	assert.Len(t, keptCall.Args, 2, "the other call site to the same function must gain the appended argument")
}

func TestApplyCallRule_AppendArgsFailureIsUnmodified(t *testing.T) {
	// The call matches, but append_args on an ellipsis call needs
	// variadic_type, so the rule fails and leaves the call unchanged.
	call := httpGetCall()
	call.Ellipsis = true
	file := makeCallFile(call)
	r := httpGetRule("")
	r.AppendArgs = []string{"traced.Context()"}
	r.Imports = map[string]string{"traced": "example.com/traced"}

	modified, err := newTestPhase().applyCallRule(t.Context(), r, file)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "variadic_type")
	require.False(t, modified, "a failed rule must not report a change")
	assert.Len(t, call.Args, 1)
	assert.False(t, fileImportsPath(file, "example.com/traced"))
}

func TestApplyCallRule_ImportAliasMismatchImportsRuleAlias(t *testing.T) {
	// The rule is written against the alias "traced" for "fmt". The
	// file already imports "fmt" under its own alias "f". The injected
	// code keeps "traced", and "fmt" is imported again under that alias.
	root := parseFile(t, `package main

import (
	f "fmt"
	"net/http"
)

var _ = f.Sprint

func Run() {
	http.Get("url")
}
`)
	r := httpGetRule("traced.Call({{ . }})")
	r.Imports = map[string]string{"traced": "fmt"}

	_, err := newTestPhase().applyCallRule(t.Context(), r, root)

	require.NoError(t, err)
	run := findFuncDeclInFile(t, root, "Run")
	stmt := run.Body.List[0].(*dst.ExprStmt)
	call, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr after wrap, got %T", stmt.X)
	sel, ok := call.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", ident.Name, "injected code must keep the rule's alias")
	assert.Equal(t, "Call", sel.Sel.Name)
	assert.True(t, fileImportsAlias(root, "traced", "fmt"), "the rule's alias must be imported")
	assert.True(t, fileImportsAlias(root, "f", "fmt"), "the file's own import must be kept")
}

func TestApplyCallRule_UnrelatedSelectorSharingRuleAliasDoesNotBlockRule(t *testing.T) {
	root := parseFile(t, `package main

import (
	f "fmt"
	"net/http"
)

func Other() {
	traced.Value()
}

func Run() {
	http.Get("url")
}
`)
	r := httpGetRule("traced.Call({{ . }})")
	r.Imports = map[string]string{"traced": "fmt"}

	_, err := newTestPhase().applyCallRule(t.Context(), r, root)

	require.NoError(t, err)
	run := findFuncDeclInFile(t, root, "Run")
	stmt := run.Body.List[0].(*dst.ExprStmt)
	call, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr after wrap, got %T", stmt.X)
	sel, ok := call.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", ident.Name, "injected code must keep the rule's alias")
}

func TestApplyCallRule_RuleAliasShadowedByParameterReportsConflict(t *testing.T) {
	root := parseFile(t, `package main

import (
	f "fmt"
	"net/http"
)

func Run(traced sink) {
	http.Get("url")
}
`)
	r := httpGetRule("traced.Call({{ . }})")
	r.Imports = map[string]string{"traced": "fmt"}

	_, err := newTestPhase().applyCallRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rule import alias conflict")
	run := findFuncDeclInFile(t, root, "Run")
	stmt, ok := run.Body.List[0].(*dst.ExprStmt)
	require.True(t, ok, "expected *dst.ExprStmt, got %T", run.Body.List[0])
	_, ok = stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", stmt.X)
	assert.Equal(t, "http", stmt.X.(*dst.CallExpr).Fun.(*dst.SelectorExpr).X.(*dst.Ident).Name,
		"must not wrap the call when the rule's alias would resolve to the wrong identifier")
}

func TestApplyCallRule_RuleAliasShadowedByNestedLocalReportsConflict(t *testing.T) {
	// A nested block binds traced before the call site, so the rule's
	// qualifier would resolve to the local instead of the import.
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
	r := httpGetRule("traced.Call({{ . }})")
	r.Imports = map[string]string{"traced": "fmt"}

	_, err := newTestPhase().applyCallRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rule import alias conflict")
	run := findFuncDeclInFile(t, root, "Run")
	stmt, ok := run.Body.List[0].(*dst.IfStmt)
	require.True(t, ok, "expected *dst.IfStmt, got %T", run.Body.List[0])
	inner, ok := stmt.Body.List[len(stmt.Body.List)-1].(*dst.ExprStmt)
	require.True(t, ok, "expected *dst.ExprStmt, got %T", stmt.Body.List[len(stmt.Body.List)-1])
	assert.Equal(t, "http", inner.X.(*dst.CallExpr).Fun.(*dst.SelectorExpr).X.(*dst.Ident).Name,
		"must not wrap the call when the rule's alias would resolve to the wrong identifier")
}

func TestApplyCallRule_RuleAliasShadowedOutsideCallPathAppliesRule(t *testing.T) {
	// The shadowing local lives in a block that does not contain the call
	// site, so it cannot affect the injected qualifier and the rule applies.
	root := parseFile(t, `package main

import (
	f "fmt"
	"net/http"
)

func Run() {
	if true {
		traced := sink{}
		_ = traced
	}
	http.Get("url")
}
`)
	r := httpGetRule("traced.Call({{ . }})")
	r.Imports = map[string]string{"traced": "fmt"}

	_, err := newTestPhase().applyCallRule(t.Context(), r, root)

	require.NoError(t, err)
	run := findFuncDeclInFile(t, root, "Run")
	stmt, ok := run.Body.List[1].(*dst.ExprStmt)
	require.True(t, ok, "expected *dst.ExprStmt, got %T", run.Body.List[1])
	call, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", stmt.X)
	sel, ok := call.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", ident.Name, "injected code must keep the rule's alias")
	assert.Equal(t, "Call", sel.Sel.Name)
}

func TestApplyCallRule_AppendArgsRuleAliasShadowedAtCallSiteReportsConflict(t *testing.T) {
	// append_args injects the rule's alias at the call site as well, and a
	// local bound between the function entry and the call shadows it there.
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
	r := httpGetRule("")
	r.AppendArgs = []string{"traced.Context()"}
	r.Imports = map[string]string{"traced": "fmt"}

	_, err := newTestPhase().applyCallRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rule import alias conflict")
	run := findFuncDeclInFile(t, root, "Run")
	stmt, ok := run.Body.List[0].(*dst.IfStmt)
	require.True(t, ok, "expected *dst.IfStmt, got %T", run.Body.List[0])
	inner, ok := stmt.Body.List[len(stmt.Body.List)-1].(*dst.ExprStmt)
	require.True(t, ok, "expected *dst.ExprStmt, got %T", stmt.Body.List[len(stmt.Body.List)-1])
	call := inner.X.(*dst.CallExpr)
	assert.Len(t, call.Args, 1, "must not append arguments when the rule's alias would resolve to the wrong identifier")
}

func TestApplyCallReplace_DoesNotRewriteOriginalCallArguments(t *testing.T) {
	call := &dst.CallExpr{
		Fun: &dst.SelectorExpr{X: &dst.Ident{Name: "http"}, Sel: &dst.Ident{Name: "Get"}},
		Args: []dst.Expr{
			&dst.CallExpr{Fun: &dst.SelectorExpr{X: &dst.Ident{Name: "traced"}, Sel: &dst.Ident{Name: "Value"}}},
		},
	}
	root := makeCallFile(call)
	r := httpGetRule(`traced.Wrap({{ . }})`)
	importAliases := map[string]string{"http": "net/http"}

	scope := ruleMatchScope{importAliases: importAliases, dotImportedPaths: ast.DotImportedPaths(root)}
	modified, _, err := newTestPhase().applyCallReplace(t.Context(), r, root, scope, nil)

	require.NoError(t, err)
	assert.True(t, modified)
	stmt := root.Decls[0].(*dst.FuncDecl).Body.List[0].(*dst.ExprStmt)
	outer, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", stmt.X)
	outerSel, ok := outer.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", outer.Fun)
	assert.Equal(t, "traced", outerSel.X.(*dst.Ident).Name, "the rule's own qualifier must be kept")
	assert.Equal(t, "Wrap", outerSel.Sel.Name)
	require.Len(t, outer.Args, 1)
	inner, ok := outer.Args[0].(*dst.CallExpr)
	require.True(t, ok, "expected the substituted call to stay a *dst.CallExpr, got %T", outer.Args[0])
	require.Len(t, inner.Args, 1)
	argCall, ok := inner.Args[0].(*dst.CallExpr)
	require.True(t, ok, "expected original argument to stay a *dst.CallExpr, got %T", inner.Args[0])
	argSel, ok := argCall.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", argCall.Fun)
	assert.Equal(t, "traced", argSel.X.(*dst.Ident).Name,
		"the substituted call's own argument must not be rewritten just because it shares the rule's alias name")
}

func TestApplyCallRule_FuncArgumentUsesEnclosingFunction(t *testing.T) {
	root := parseFile(t, `package main

import "net/http"

func Handler(name string) {
	http.Get("url")
}
`)
	r := httpGetRule("traced({{ .FuncArgument 0 }}, {{ . }})")

	modified, err := newTestPhase().applyCallRule(t.Context(), r, root)

	require.NoError(t, err)
	require.True(t, modified, "the rule should have changed the file")
	handler := findFuncDeclInFile(t, root, "Handler")
	stmt := handler.Body.List[0].(*dst.ExprStmt)
	outerCall, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr after wrap, got %T", stmt.X)
	require.Len(t, outerCall.Args, 2)
	nameArg, ok := outerCall.Args[0].(*dst.Ident)
	require.True(t, ok, "expected *dst.Ident, got %T", outerCall.Args[0])
	assert.Equal(t, "name", nameArg.Name)
}

func TestApplyCallRule_TypeHelpersUseFileImports(t *testing.T) {
	t.Run("aliased import", func(t *testing.T) {
		root := parseFile(t, `package main

import althttp "net/http"

func Handler(r *althttp.Request) (resp *althttp.Request, err error) {
	althttp.Get("url")
	return r, nil
}
`)
		r := httpGetRule(
			"traced(" +
				`{{ .FuncArgumentOfType "*net/http.Request" }}, ` +
				`{{ .FuncReturnOfType "*net/http.Request" }}, ` +
				"{{ . }})",
		)

		modified, err := newTestPhase().applyCallRule(t.Context(), r, root)

		require.NoError(t, err)
		require.True(t, modified, "the rule should have changed the file")
		handler := findFuncDeclInFile(t, root, "Handler")
		outerCall, ok := handler.Body.List[0].(*dst.ExprStmt).X.(*dst.CallExpr)
		require.True(t, ok, "expected *dst.CallExpr after wrap, got %T", handler.Body.List[0].(*dst.ExprStmt).X)
		require.Len(t, outerCall.Args, 3)
		assert.Equal(t, "r", outerCall.Args[0].(*dst.Ident).Name)
		assert.Equal(t, "resp", outerCall.Args[1].(*dst.Ident).Name)
	})

	t.Run("disambiguates shared default package name", func(t *testing.T) {
		root := parseFile(t, `package main

import (
	"fmt"
	htmltemplate "html/template"
	"text/template"
)

func Handler(t *template.Template) (page *htmltemplate.Template, err error) {
	fmt.Println("x")
	return nil, nil
}
`)
		replace := "traced(" +
			`{{ .FuncArgumentOfType "*text/template.Template" }}, ` +
			`"{{ .FuncArgumentOfType "*html/template.Template" }}", ` +
			`{{ .FuncReturnOfType "*html/template.Template" }}, ` +
			`"{{ .FuncReturnOfType "*text/template.Template" }}", ` +
			"{{ . }})"
		r := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "wrap_println"},
			FunctionCall: "fmt.Println",
			ImportPath:   "fmt",
			FuncName:     "Println",
			Replace:      replace,
		}

		modified, err := newTestPhase().applyCallRule(t.Context(), r, root)

		require.NoError(t, err)
		require.True(t, modified, "the rule should have changed the file")
		handler := findFuncDeclInFile(t, root, "Handler")
		outerCall, ok := handler.Body.List[0].(*dst.ExprStmt).X.(*dst.CallExpr)
		require.True(t, ok, "expected *dst.CallExpr after wrap, got %T", handler.Body.List[0].(*dst.ExprStmt).X)
		require.Len(t, outerCall.Args, 5)
		assert.Equal(t, "t", outerCall.Args[0].(*dst.Ident).Name)
		assert.Equal(t, `""`, outerCall.Args[1].(*dst.BasicLit).Value,
			"text/template.Template must not match *html/template.Template")
		assert.Equal(t, "page", outerCall.Args[2].(*dst.Ident).Name)
		assert.Equal(t, `""`, outerCall.Args[3].(*dst.BasicLit).Value,
			"html/template.Template must not match *text/template.Template")
	})
}

func TestApplyCallRule_ConditionalReplace(t *testing.T) {
	replace := `{{- $ctx := .FuncArgumentOfType "context.Context" -}}
{{- if $ctx -}}
traced.Call({{ $ctx }}, {{ .CallArgument 0 }})
{{- else -}}
{{ . }}
{{- end -}}`

	newRule := func() *rule.InstCallRule {
		r := httpGetRule(replace)
		r.Imports = map[string]string{"traced": "fmt"}
		return r
	}

	t.Run("context.Context argument present builds a new call", func(t *testing.T) {
		root := parseFile(t, `package main

import (
	"context"
	"net/http"
)

func Run(ctx context.Context) {
	http.Get("url")
}
`)
		r := httpGetRule(replace)

		modified, err := newTestPhase().applyCallRule(t.Context(), r, root)
		require.NoError(t, err)
		require.True(t, modified, "the rule should have changed the file")

		fn := findFuncDeclInFile(t, root, "Run")
		stmt := fn.Body.List[0].(*dst.ExprStmt)
		call, ok := stmt.X.(*dst.CallExpr)
		require.True(t, ok, "expected *dst.CallExpr, got %T", stmt.X)

		sel, ok := call.Fun.(*dst.SelectorExpr)
		require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
		assert.Equal(t, "traced", sel.X.(*dst.Ident).Name)
		assert.Equal(t, "Call", sel.Sel.Name)
		require.Len(t, call.Args, 2)

		ctxArg, ok := call.Args[0].(*dst.Ident)
		require.True(t, ok, "expected *dst.Ident, got %T", call.Args[0])
		assert.Equal(t, "ctx", ctxArg.Name)
	})

	t.Run("no context.Context argument wraps the original call", func(t *testing.T) {
		root := parseFile(t, `package main

import "net/http"

func Run(name string) {
	http.Get("url")
}
`)
		r := httpGetRule(replace)

		modified, err := newTestPhase().applyCallRule(t.Context(), r, root)
		require.NoError(t, err)
		require.True(t, modified, "the rule should have changed the file")

		fn := findFuncDeclInFile(t, root, "Run")
		stmt := fn.Body.List[0].(*dst.ExprStmt)
		call, ok := stmt.X.(*dst.CallExpr)
		require.True(t, ok, "expected *dst.CallExpr, got %T", stmt.X)

		sel, ok := call.Fun.(*dst.SelectorExpr)
		require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
		assert.Equal(t, "http", sel.X.(*dst.Ident).Name)
		assert.Equal(t, "Get", sel.Sel.Name)
		require.Len(t, call.Args, 1)
	})

	t.Run("correctly add the import", func(t *testing.T) {
		root := parseFile(t, `package main

import (
	"context"
	"net/http"
)

func Run(ctx context.Context) {
	http.Get("url")
}
`)
		modified, err := newTestPhase().applyCallRule(t.Context(), newRule(), root)

		require.NoError(t, err)
		require.True(t, modified, "the rule should have changed the file")
		assert.True(t, fileImportsPath(root, "fmt"), "import must be added when the taken branch references it")
	})

	t.Run("do not add the import", func(t *testing.T) {
		root := parseFile(t, `package main

import "net/http"

func Run(name string) {
	http.Get("url")
}
`)
		modified, err := newTestPhase().applyCallRule(t.Context(), newRule(), root)

		require.NoError(t, err)
		require.True(t, modified, "the rule should have changed the file")
		assert.False(
			t,
			fileImportsPath(root, "fmt"),
			"import must not be added when no matched call site references it",
		)
	})

	t.Run("multiple call sites", func(t *testing.T) {
		root := parseFile(t, `package main

import (
	"context"
	"net/http"
)

func WithContext(ctx context.Context) {
	http.Get("url")
}

func WithoutContext(name string) {
	http.Get("url")
}
`)
		modified, err := newTestPhase().applyCallRule(t.Context(), newRule(), root)

		require.NoError(t, err)
		require.True(t, modified, "the rule should have changed the file")
		assert.True(
			t,
			fileImportsPath(root, "fmt"),
			"import must be kept file-wide when any matched call site needs it",
		)
	})
}

// fileImportsPath reports whether root has a top-level import declaration
// for the given import path.
// fileImportsAlias reports whether root imports path under alias. An
// unaliased import counts under the last element of its path.
func fileImportsAlias(root *dst.File, alias, path string) bool {
	for _, decl := range root.Decls {
		gen, ok := decl.(*dst.GenDecl)
		if !ok || gen.Tok != token.IMPORT {
			continue
		}
		for _, spec := range gen.Specs {
			imp := spec.(*dst.ImportSpec)
			if strings.Trim(imp.Path.Value, `"`) != path {
				continue
			}
			name := path[strings.LastIndex(path, "/")+1:]
			if imp.Name != nil {
				name = imp.Name.Name
			}
			if name == alias {
				return true
			}
		}
	}
	return false
}

func fileImportsPath(root *dst.File, path string) bool {
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.IMPORT {
			continue
		}
		for _, spec := range genDecl.Specs {
			importSpec, specOk := spec.(*dst.ImportSpec)
			if specOk && strings.Trim(importSpec.Path.Value, `"`) == path {
				return true
			}
		}
	}
	return false
}

func TestApplyCallRule_FuncTagWithoutEnclosingFunctionErrors(t *testing.T) {
	root := parseFile(t, `package main

import "net/http"

var resp, _ = http.Get("url")
`)
	r := httpGetRule("traced({{ .FuncName }}, {{ . }})")

	modified, err := newTestPhase().applyCallRule(t.Context(), r, root)

	require.Error(t, err)
	require.False(t, modified, "a rule that matched nothing or failed must not report a change")
	assert.Contains(t, err.Error(), "no enclosing function is available")
}

const ctxConditionalReplace = `{{- $ctx := .FuncArgumentOfType "context.Context" -}}
{{- if $ctx -}}
traced.Call({{ $ctx }}, {{ .CallArgument 0 }})
{{- else -}}
{{ . }}
{{- end -}}`

func TestWalkCallsWithEnclosingFunc_ReportsInnermostFuncLit(t *testing.T) {
	root := parseFile(t, `package main

import "fmt"

var pkg = func() { fmt.Println("pkg") }

var plain = fmt.Sprint("plain")

func A() {
	fmt.Println("a")
	func() {
		fmt.Println("lit")
		func(x int) {
			fmt.Println("nested")
		}(1)
		fmt.Println("after nested")
	}()
}
`)

	type visit struct {
		arg      string
		decl     string
		litParam int
	}
	var visits []visit
	walkCallsWithEnclosingFunc(root, func(call *dst.CallExpr, enclosing callEnclosure) bool {
		if len(call.Args) != 1 {
			return true
		}
		basic, ok := call.Args[0].(*dst.BasicLit)
		if !ok || basic.Kind != token.STRING {
			return true
		}
		v := visit{arg: basic.Value, litParam: -1}
		if enclosing.funcDecl != nil {
			v.decl = enclosing.funcDecl.Name.Name
		}
		if enclosing.lit != nil {
			v.litParam = len(enclosing.lit.Type.Params.List)
		}
		visits = append(visits, v)
		return true
	})

	assert.Equal(t, []visit{
		{arg: `"pkg"`, decl: "", litParam: 0},
		{arg: `"plain"`, decl: "", litParam: -1},
		{arg: `"a"`, decl: "A", litParam: -1},
		{arg: `"lit"`, decl: "A", litParam: 0},
		{arg: `"nested"`, decl: "A", litParam: 1},
		{arg: `"after nested"`, decl: "A", litParam: 0},
	}, visits)
}

func TestApplyCallRule_FuncLiteral(t *testing.T) {
	newRule := func(replace string) *rule.InstCallRule {
		r := httpGetRule(replace)
		r.Imports = map[string]string{"traced": "fmt"}
		return r
	}
	apply := func(t *testing.T, source, replace string) (string, error) {
		t.Helper()
		root := parseFile(t, source)
		_, err := newTestPhase().applyCallRule(t.Context(), newRule(replace), root)
		return renderFile(t, root), err
	}

	t.Run("literal outside any function uses its own parameters", func(t *testing.T) {
		out, err := apply(t, `package main

import (
	"context"
	"net/http"
)

var handler = func(ctx context.Context) {
	http.Get("url")
}
`, ctxConditionalReplace)

		require.NoError(t, err)
		assert.Contains(t, out, `traced.Call(ctx, "url")`)
	})

	t.Run("literal outside any function without a match keeps the call", func(t *testing.T) {
		out, err := apply(t, `package main

import "net/http"

var handler = func(name string) {
	http.Get("url")
}
`, ctxConditionalReplace)

		require.NoError(t, err)
		assert.Contains(t, out, `http.Get("url")`)
		assert.NotContains(t, out, "traced.Call")
	})

	t.Run("literal in a function without context", func(t *testing.T) {
		out, err := apply(t, `package main

import (
	"context"
	"net/http"
)

func Run() {
	h := func(ctx context.Context) { http.Get("url") }
	h(context.Background())
}
`, ctxConditionalReplace)

		require.NoError(t, err)
		assert.Contains(t, out, `traced.Call(ctx, "url")`)
	})

	t.Run("literal parameters win over the declaration", func(t *testing.T) {
		out, err := apply(t, `package main

import (
	"context"
	"net/http"
)

func Run(ctx context.Context) {
	g := func(ctx2 context.Context) { http.Get("url") }
	g(ctx)
}
`, ctxConditionalReplace)

		require.NoError(t, err)
		assert.Contains(t, out, `traced.Call(ctx2, "url")`)
	})

	t.Run("literal without context does not borrow the declaration context", func(t *testing.T) {
		out, err := apply(t, `package main

import (
	"context"
	"net/http"
)

func Run(ctx context.Context) {
	g := func() { http.Get("url") }
	g()
	http.Get("outer")
}
`, ctxConditionalReplace)

		require.NoError(t, err)
		assert.Contains(t, out, `http.Get("url")`)
		assert.Contains(t, out, `traced.Call(ctx, "outer")`)
	})

	t.Run("nested literals use the innermost one", func(t *testing.T) {
		out, err := apply(t, `package main

import (
	"context"
	"net/http"
)

func Run(a context.Context) {
	func(b context.Context) {
		func(c context.Context) { http.Get("deep") }(b)
		http.Get("middle")
	}(a)
}
`, ctxConditionalReplace)

		require.NoError(t, err)
		assert.Contains(t, out, `traced.Call(c, "deep")`)
		assert.Contains(t, out, `traced.Call(b, "middle")`)
	})

	t.Run("call outside every function matches nothing", func(t *testing.T) {
		out, err := apply(t, `package main

import "net/http"

var resp, _ = http.Get("url")
`, ctxConditionalReplace)

		require.NoError(t, err)
		assert.Contains(t, out, `http.Get("url")`)
		assert.NotContains(t, out, "traced.Call")
	})

	t.Run("positional helpers read the literal", func(t *testing.T) {
		out, err := apply(t, `package main

import "net/http"

var handler = func(name string, n int) {
	http.Get("url")
}
`, `traced.Call({{ .FuncArgument 1 }}, {{ .FuncArgumentCount }}, "{{ .FuncName }}", {{ . }})`)

		require.NoError(t, err)
		assert.Contains(t, out, `traced.Call(n, 2, "", http.Get("url"))`)
	})

	t.Run("positional helpers still fail outside every function", func(t *testing.T) {
		_, err := apply(t, `package main

import "net/http"

var resp, _ = http.Get("url")
`, `traced.Call({{ .FuncArgument 0 }}, {{ . }})`)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "no enclosing function is available")
	})

	t.Run("a literal parameter named like a rule alias is rejected", func(t *testing.T) {
		_, err := apply(t, `package main

import "net/http"

var handler = func(traced string) {
	http.Get("url")
}
`, `traced.Call({{ . }})`)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "rule import alias conflict")
	})
}

// findFuncDeclInFile returns the top-level function declaration named name.
func findFuncDeclInFile(t *testing.T, root *dst.File, name string) *dst.FuncDecl {
	t.Helper()
	for _, decl := range root.Decls {
		if fn, ok := decl.(*dst.FuncDecl); ok && fn.Name.Name == name {
			return fn
		}
	}
	require.Fail(t, "function not found", "name: %s", name)
	return nil
}

// parseFile parses source into a *dst.File.
func parseFile(t *testing.T, source string) *dst.File {
	t.Helper()
	parser := ast.NewAstParser()
	root, err := parser.ParseSource(source)
	require.NoError(t, err)
	return root
}

// --- MatchesCallRule tests ---

func TestMatchesCallRule_QualifiedCallMatches(t *testing.T) {
	r := &rule.InstCallRule{
		ImportPath: "net/http",
		FuncName:   "Get",
	}

	call := &dst.CallExpr{
		Fun: &dst.SelectorExpr{
			X: &dst.Ident{
				Name: "http",
				Path: "net/http",
			},
			Sel: &dst.Ident{Name: "Get"},
		},
	}

	matches := MatchesCallRule(call, r, nil, nil)

	assert.True(t, matches)
}

func TestMatchesCallRule_UnqualifiedCallWithoutDotImportDoesNotMatch(t *testing.T) {
	r := &rule.InstCallRule{
		ImportPath: "net/http",
		FuncName:   "Get",
	}

	// Unqualified call: Get() instead of http.Get(), and no file to check for
	// a dot import of net/http, e.g. a call built outside of a parsed file.
	call := &dst.CallExpr{
		Fun: &dst.Ident{Name: "Get"},
	}

	matches := MatchesCallRule(call, r, nil, nil)

	assert.False(t, matches)
}

func TestMatchesCallRule_UnqualifiedCallMatchesDotImport(t *testing.T) {
	r := &rule.InstCallRule{
		ImportPath: "net/http",
		FuncName:   "Get",
	}

	// Unqualified call: Get() instead of http.Get(), with the file dot-importing net/http.
	call := &dst.CallExpr{
		Fun: &dst.Ident{Name: "Get"},
	}
	file := &dst.File{
		Decls: []dst.Decl{
			&dst.GenDecl{
				Tok: token.IMPORT,
				Specs: []dst.Spec{
					&dst.ImportSpec{
						Name: &dst.Ident{Name: "."},
						Path: &dst.BasicLit{Value: `"net/http"`},
					},
				},
			},
		},
	}

	assert.True(t, MatchesCallRule(call, r, nil, ast.DotImportedPaths(file)))
}

func TestMatchesCallRule_UnqualifiedCallWithoutMatchingDotImportDoesNotMatch(t *testing.T) {
	r := &rule.InstCallRule{
		ImportPath: "net/http",
		FuncName:   "Get",
	}

	// The file dot-imports a different package, so Get() is some other
	// package's exported name, not net/http.Get.
	call := &dst.CallExpr{
		Fun: &dst.Ident{Name: "Get"},
	}
	file := &dst.File{
		Decls: []dst.Decl{
			&dst.GenDecl{
				Tok: token.IMPORT,
				Specs: []dst.Spec{
					&dst.ImportSpec{
						Name: &dst.Ident{Name: "."},
						Path: &dst.BasicLit{Value: `"example.com/other"`},
					},
				},
			},
		},
	}

	assert.False(t, MatchesCallRule(call, r, nil, ast.DotImportedPaths(file)))
}

func TestMatchesCallRule_ShadowedDotImportedNameDoesNotMatch(t *testing.T) {
	r := &rule.InstCallRule{
		ImportPath: "net/http",
		FuncName:   "Get",
	}

	// A local declaration of Get is in scope, so it is not net/http's Get,
	// even though the file dot-imports net/http.
	call := &dst.CallExpr{
		Fun: &dst.Ident{Name: "Get", Obj: &dst.Object{Kind: dst.Var, Name: "Get"}},
	}
	file := &dst.File{
		Decls: []dst.Decl{
			&dst.GenDecl{
				Tok: token.IMPORT,
				Specs: []dst.Spec{
					&dst.ImportSpec{
						Name: &dst.Ident{Name: "."},
						Path: &dst.BasicLit{Value: `"net/http"`},
					},
				},
			},
		},
	}

	assert.False(t, MatchesCallRule(call, r, nil, ast.DotImportedPaths(file)))
}

func TestMatchesCallRule_ShadowedPackageDoesNotMatch(t *testing.T) {
	r := &rule.InstCallRule{
		ImportPath: "net/http",
		FuncName:   "Get",
	}
	aliases := map[string]string{"http": "net/http"}

	call := &dst.CallExpr{
		Fun: &dst.SelectorExpr{
			X:   &dst.Ident{Name: "http"},
			Sel: &dst.Ident{Name: "Get"},
		},
	}
	assert.True(t, MatchesCallRule(call, r, aliases, nil))

	// A local declaration of the same name is in scope, so http is not the package.
	call.Fun.(*dst.SelectorExpr).X.(*dst.Ident).Obj = &dst.Object{Kind: dst.Var, Name: "http"}
	assert.False(t, MatchesCallRule(call, r, aliases, nil))
}

func TestMatchesCallRule_WrongPackage(t *testing.T) {
	r := &rule.InstCallRule{
		ImportPath: "net/http",
		FuncName:   "Get",
	}

	call := &dst.CallExpr{
		Fun: &dst.SelectorExpr{
			X: &dst.Ident{
				Name: "other",
				Path: "other/package",
			},
			Sel: &dst.Ident{Name: "Get"},
		},
	}

	matches := MatchesCallRule(call, r, nil, nil)

	assert.False(t, matches)
}

func TestMatchesCallRule_WrongFunctionName(t *testing.T) {
	r := &rule.InstCallRule{
		ImportPath: "net/http",
		FuncName:   "Get",
	}

	call := &dst.CallExpr{
		Fun: &dst.SelectorExpr{
			X: &dst.Ident{
				Name: "http",
				Path: "net/http",
			},
			Sel: &dst.Ident{Name: "Post"}, // Wrong function
		},
	}

	matches := MatchesCallRule(call, r, nil, nil)

	assert.False(t, matches)
}

func TestMatchesCallRule_ChainedSelectorDoesNotMatch(t *testing.T) {
	r := &rule.InstCallRule{
		ImportPath: "net/http",
		FuncName:   "Get",
	}

	// a.b.Get(): sel.X is itself a selector expression, not a plain
	// identifier, so the package qualifier can't be resolved.
	call := &dst.CallExpr{
		Fun: &dst.SelectorExpr{
			X: &dst.SelectorExpr{
				X:   &dst.Ident{Name: "a"},
				Sel: &dst.Ident{Name: "b"},
			},
			Sel: &dst.Ident{Name: "Get"},
		},
	}

	matches := MatchesCallRule(call, r, nil, nil)

	assert.False(t, matches)
}

func TestMatchesCallRule_NonSelectorExpression(t *testing.T) {
	r := &rule.InstCallRule{
		ImportPath: "net/http",
		FuncName:   "Get",
	}

	// Call with non-selector function (e.g., function literal)
	call := &dst.CallExpr{
		Fun: &dst.FuncLit{},
	}

	matches := MatchesCallRule(call, r, nil, nil)

	assert.False(t, matches)
}

func TestMatchesCallRule_ImportAliasFromVersionSuffix(t *testing.T) {
	r := &rule.InstCallRule{
		ImportPath: "example.com/foo/v2",
		FuncName:   "Bar",
	}

	call := &dst.CallExpr{
		Fun: &dst.SelectorExpr{
			X:   &dst.Ident{Name: "foo"},
			Sel: &dst.Ident{Name: "Bar"},
		},
	}

	file := &dst.File{
		Decls: []dst.Decl{
			&dst.GenDecl{
				Tok: token.IMPORT,
				Specs: []dst.Spec{
					&dst.ImportSpec{
						Path: &dst.BasicLit{Value: `"example.com/foo/v2"`},
					},
				},
			},
		},
	}

	importAliases := ast.ImportAliasMap(file, nil)
	matches := MatchesCallRule(call, r, importAliases, ast.DotImportedPaths(file))

	assert.True(t, matches)
}

func TestAppendCallArgs_Empty(t *testing.T) {
	r := &rule.InstCallRule{}
	call := &dst.CallExpr{Fun: &dst.Ident{Name: "f"}}

	modified, err := appendCallArgs(call, r)

	require.NoError(t, err)
	assert.False(t, modified)
	assert.Empty(t, call.Args)
}

func TestAppendCallArgs_SimpleAppend(t *testing.T) {
	r := &rule.InstCallRule{
		AppendArgs: []string{"42", "true"},
	}
	call := &dst.CallExpr{
		Fun:  &dst.Ident{Name: "f"},
		Args: []dst.Expr{&dst.Ident{Name: "a"}},
	}

	modified, err := appendCallArgs(call, r)

	require.NoError(t, err)
	assert.True(t, modified)
	assert.Len(t, call.Args, 3)
}

func TestAppendCallArgs_EllipsisNoVariadicType(t *testing.T) {
	r := &rule.InstCallRule{
		AppendArgs: []string{"42"},
	}
	call := &dst.CallExpr{
		Fun:      &dst.Ident{Name: "f"},
		Args:     []dst.Expr{&dst.Ident{Name: "opts"}},
		Ellipsis: true,
	}

	modified, err := appendCallArgs(call, r)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "variadic_type")
	assert.False(t, modified)
}

func TestAppendCallArgs_EllipsisWithVariadicType(t *testing.T) {
	r := &rule.InstCallRule{
		AppendArgs:   []string{"42"},
		VariadicType: "int",
	}
	call := &dst.CallExpr{
		Fun:      &dst.Ident{Name: "f"},
		Args:     []dst.Expr{&dst.Ident{Name: "opts"}},
		Ellipsis: true,
	}

	modified, err := appendCallArgs(call, r)

	require.NoError(t, err)
	assert.True(t, modified)
	// The outer call still has Ellipsis=true
	assert.True(t, call.Ellipsis)
	// The last arg is now an IIFE call
	require.Len(t, call.Args, 1)
	iifeCall, ok := call.Args[0].(*dst.CallExpr)
	require.True(t, ok, "expected IIFE call expression")
	// The IIFE's function is a FuncLit
	_, ok = iifeCall.Fun.(*dst.FuncLit)
	assert.True(t, ok, "expected FuncLit as IIFE function")
}

func TestAppendCallArgs_EllipsisNoArgs(t *testing.T) {
	r := &rule.InstCallRule{
		AppendArgs:   []string{"42"},
		VariadicType: "int",
	}
	call := &dst.CallExpr{
		Fun:      &dst.Ident{Name: "f"},
		Args:     []dst.Expr{},
		Ellipsis: true,
	}

	modified, err := appendCallArgs(call, r)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no arguments")
	assert.False(t, modified)
}

func TestAppendCallArgs_InvalidVariadicType(t *testing.T) {
	r := &rule.InstCallRule{
		AppendArgs:   []string{"42"},
		VariadicType: "func {{{",
	}
	call := &dst.CallExpr{
		Fun:      &dst.Ident{Name: "f"},
		Args:     []dst.Expr{&dst.Ident{Name: "opts"}},
		Ellipsis: true,
	}

	modified, err := appendCallArgs(call, r)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to parse variadic_type")
	assert.False(t, modified)
}

func TestAppendCallArgs_InvalidExpr(t *testing.T) {
	r := &rule.InstCallRule{
		AppendArgs: []string{"func {{{"},
	}
	call := &dst.CallExpr{Fun: &dst.Ident{Name: "f"}}

	modified, err := appendCallArgs(call, r)

	require.Error(t, err)
	assert.False(t, modified)
}

func TestAppendCallArgs_WithReplace(t *testing.T) {
	// Both append_args and replace: args appended first, then replace wraps.
	call := httpGetCall()
	file := makeCallFile(call)
	r := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_get"},
		FunctionCall: "net/http.Get",
		ImportPath:   "net/http",
		FuncName:     "Get",
		AppendArgs:   []string{"42"},
		Replace:      "wrapper({{ . }})",
	}

	modified, err := newTestPhase().applyCallRule(t.Context(), r, file)
	require.NoError(t, err)
	require.True(t, modified, "the rule should have changed the file")

	stmt := file.Decls[0].(*dst.FuncDecl).Body.List[0].(*dst.ExprStmt)
	outerCall, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr after wrap, got %T", stmt.X)
	// Outer call is "wrapper"
	wrapperIdent, ok := outerCall.Fun.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "wrapper", wrapperIdent.Name)
	// Inner call has 2 args (original + appended 42)
	require.Len(t, outerCall.Args, 1)
	innerCall, ok := outerCall.Args[0].(*dst.CallExpr)
	require.True(t, ok)
	assert.Len(t, innerCall.Args, 2)
}

func TestBuildEllipsisIIFE_Structure(t *testing.T) {
	varType := &dst.Ident{Name: "int"}
	spreadArg := &dst.Ident{Name: "opts"}
	newArgs := []dst.Expr{&dst.BasicLit{Value: "42"}}

	iife := buildEllipsisIIFE(spreadArg, varType, newArgs)

	// Outer call: funcLit(opts...)
	assert.True(t, iife.Ellipsis)
	require.Len(t, iife.Args, 1)
	assert.Equal(t, spreadArg, iife.Args[0])

	funcLit, ok := iife.Fun.(*dst.FuncLit)
	require.True(t, ok)

	// Param: v ...int
	require.Len(t, funcLit.Type.Params.List, 1)
	param := funcLit.Type.Params.List[0]
	assert.Equal(t, "v", param.Names[0].Name)
	_, ok = param.Type.(*dst.Ellipsis)
	assert.True(t, ok)

	// Return: []int
	require.Len(t, funcLit.Type.Results.List, 1)
	retType, ok := funcLit.Type.Results.List[0].Type.(*dst.ArrayType)
	require.True(t, ok)
	assert.Equal(t, "int", retType.Elt.(*dst.Ident).Name)

	// Body: return append(append([]int{}, v...), 42)
	require.Len(t, funcLit.Body.List, 1)
	retStmt, ok := funcLit.Body.List[0].(*dst.ReturnStmt)
	require.True(t, ok)
	require.Len(t, retStmt.Results, 1)
	appendCall, ok := retStmt.Results[0].(*dst.CallExpr)
	require.True(t, ok)
	assert.Equal(t, "append", appendCall.Fun.(*dst.Ident).Name)
	require.Len(t, appendCall.Args, 2)

	copyCall, ok := appendCall.Args[0].(*dst.CallExpr)
	require.True(t, ok)
	assert.Equal(t, "append", copyCall.Fun.(*dst.Ident).Name)
	assert.True(t, copyCall.Ellipsis)
	require.Len(t, copyCall.Args, 2)
	compLit, ok := copyCall.Args[0].(*dst.CompositeLit)
	require.True(t, ok)
	compType, ok := compLit.Type.(*dst.ArrayType)
	require.True(t, ok)
	assert.Equal(t, "int", compType.Elt.(*dst.Ident).Name)
	assert.Equal(t, "v", copyCall.Args[1].(*dst.Ident).Name)
}

func TestMatchesCallRule_ImportAliasFromGopkgIn(t *testing.T) {
	r := &rule.InstCallRule{
		ImportPath: "gopkg.in/yaml.v3",
		FuncName:   "Unmarshal",
	}

	call := &dst.CallExpr{
		Fun: &dst.SelectorExpr{
			X:   &dst.Ident{Name: "yaml"},
			Sel: &dst.Ident{Name: "Unmarshal"},
		},
	}

	file := &dst.File{
		Decls: []dst.Decl{
			&dst.GenDecl{
				Tok: token.IMPORT,
				Specs: []dst.Spec{
					&dst.ImportSpec{
						Path: &dst.BasicLit{Value: `"gopkg.in/yaml.v3"`},
					},
				},
			},
		},
	}

	importAliases := ast.ImportAliasMap(file, nil)
	matches := MatchesCallRule(call, r, importAliases, ast.DotImportedPaths(file))

	assert.True(t, matches)
}

func TestApplyCallRule_NoMatchIsNoOp(t *testing.T) {
	file := makeCallFile(&dst.CallExpr{
		Fun: &dst.SelectorExpr{
			X:   &dst.Ident{Name: "fmt", Path: "fmt"},
			Sel: &dst.Ident{Name: "Println"},
		},
		Args: []dst.Expr{&dst.BasicLit{Kind: token.STRING, Value: `"hello"`}},
	})

	r := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_sizeof"},
		FunctionCall: "unsafe.Sizeof",
		ImportPath:   "unsafe",
		FuncName:     "Sizeof",
		Replace:      "Wrapper({{ . }})",
	}

	modified, err := newTestPhase().applyCallRule(t.Context(), r, file)

	require.NoError(t, err, "applyCallRule must no-op when no calls match")
	require.False(t, modified, "a rule that matched nothing or failed must not report a change")
}

func TestApplyCallAppendArgs_NoMatchReturnsFalse(t *testing.T) {
	// A file with no matching calls should cause applyCallAppendArgs to
	// return false so applyCallRule can skip the file as a no-op.
	file := makeCallFile(&dst.CallExpr{
		Fun: &dst.SelectorExpr{
			X:   &dst.Ident{Name: "fmt", Path: "fmt"},
			Sel: &dst.Ident{Name: "Println"},
		},
		Args: []dst.Expr{&dst.BasicLit{Kind: token.STRING, Value: `"hello"`}},
	})

	r := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "no_match"},
		FunctionCall: "net/http.Get",
		ImportPath:   "net/http",
		FuncName:     "Get",
		AppendArgs:   []string{"ctx"},
	}

	ip := newTestPhase()
	importAliases := ast.ImportAliasMap(file, nil)
	result, _, err := ip.applyCallAppendArgs(t.Context(), r, file, importAliases, ast.DotImportedPaths(file))

	require.NoError(t, err)
	assert.False(t, result, "applyCallAppendArgs must return false when no calls match")
}

func TestApplyCallRule_WrapFailureReturnsError(t *testing.T) {
	// Template parses but generates invalid Go when applied to the matched call.
	file := makeCallFile(httpGetCall())
	r := httpGetRule("not a valid expression {{ . }}")

	modified, err := newTestPhase().applyCallRule(t.Context(), r, file)

	require.Error(t, err)
	require.False(t, modified, "a rule that matched nothing or failed must not report a change")
	assert.Contains(t, err.Error(), "failed to parse generated code")
}

func TestApplyIgnoredCallSites_BracketsAnnotatedStatement(t *testing.T) {
	root := parseFile(t, `package main

import "net/http"

func Run() {
	//otelc:ignore
	http.Get("ignored")
	http.Get("kept")
}
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.NoError(t, err)

	src := renderFile(t, root)
	assert.Contains(
		t,
		src,
		"func Run() {\n"+
			"	otelcIgnoreActive0 := false\n"+
			"	defer func() {\n"+
			"		if otelcIgnoreActive0 {\n"+
			"			otelc_UnsuppressHooks()\n"+
			"		}\n"+
			"	}()\n"+
			"	otelc_SuppressHooks()\n"+
			"	otelcIgnoreActive0 = true\n"+
			"	//otelc:ignore\n"+
			"	http.Get(\"ignored\")\n"+
			"	otelcIgnoreActive0 = false\n"+
			"	otelc_UnsuppressHooks()",
	)
	assert.NotContains(t, src, "otelc_SuppressHooks()\n	http.Get(\"kept\")")
	assert.NotContains(t, src, `"runtime"`)
	assert.Contains(t, src, `_ "unsafe"`)
	assert.Contains(t, src, "//go:linkname otelc_SuppressHooks runtime.SuppressHooks")
	assert.Contains(t, src, "//go:linkname otelc_UnsuppressHooks runtime.UnsuppressHooks")
}

func TestApplyIgnoredCallSites_HoistsGuardForLoopBody(t *testing.T) {
	root := parseFile(t, `package main

func Run(n int) {
	for i := 0; i < n; i++ {
		//otelc:ignore
		hooked(i)
	}
}

func hooked(i int) {}
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.NoError(t, err)

	src := renderFile(t, root)
	assert.Equal(t, 1, strings.Count(src, "defer func()"),
		"the panic guard must be deferred once per function, not once per loop iteration")
	assert.Contains(
		t,
		src,
		"func Run(n int) {\n"+
			"\totelcIgnoreActive0 := false\n"+
			"\tdefer func() {\n"+
			"\t\tif otelcIgnoreActive0 {\n"+
			"\t\t\totelc_UnsuppressHooks()\n"+
			"\t\t}\n"+
			"\t}()\n"+
			"\tfor i := 0; i < n; i++ {\n"+
			"\t\totelc_SuppressHooks()\n"+
			"\t\totelcIgnoreActive0 = true\n"+
			"\t\t//otelc:ignore\n"+
			"\t\thooked(i)\n"+
			"\t\totelcIgnoreActive0 = false\n"+
			"\t\totelc_UnsuppressHooks()\n"+
			"\t}\n"+
			"}",
	)
}

func TestApplyIgnoredCallSites_RejectsGoStatement(t *testing.T) {
	root := parseFile(t, `package main

func Run() {
	//otelc:ignore
	go hooked()
}

func hooked() {}
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "go statement")
}

func TestApplyIgnoredCallSites_RejectsDeferStatement(t *testing.T) {
	root := parseFile(t, `package main

func Run() {
	//otelc:ignore
	defer hooked()
}

func hooked() {}
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "defer statement")
}

func TestApplyIgnoredCallSites_FunctionLiteralGetsOwnGuard(t *testing.T) {
	root := parseFile(t, `package main

func Run() {
	f := func() {
		//otelc:ignore
		hooked()
	}
	f()
}

func hooked() {}
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.NoError(t, err)

	src := renderFile(t, root)
	assert.Contains(
		t,
		src,
		"f := func() {\n"+
			"\t\totelcIgnoreActive0 := false\n"+
			"\t\tdefer func() {\n"+
			"\t\t\tif otelcIgnoreActive0 {\n"+
			"\t\t\t\totelc_UnsuppressHooks()\n"+
			"\t\t\t}\n"+
			"\t\t}()\n"+
			"\t\totelc_SuppressHooks()\n"+
			"\t\totelcIgnoreActive0 = true\n"+
			"\t\t//otelc:ignore\n"+
			"\t\thooked()\n"+
			"\t\totelcIgnoreActive0 = false\n"+
			"\t\totelc_UnsuppressHooks()\n"+
			"\t}",
	)
	assert.NotContains(t, src, "func Run() {\n	otelcIgnoreActive0")
}

func TestApplyIgnoredCallSites_RuntimeNameTakenUsesLinknameWithoutCollision(t *testing.T) {
	// k8s.io/apimachinery/pkg/runtime and github.com/go-openapi/runtime are
	// both named runtime; using //go:linkname avoids importing Go runtime at all.
	root := parseFile(t, `package main

import runtime "example.com/app/runtime"

func Run() {
	//otelc:ignore
	runtime.Start()
}
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.NoError(t, err)

	src := renderFile(t, root)
	assert.NotContains(t, src, "otelcRuntime")
	assert.Contains(t, src, "otelc_SuppressHooks()\n")
	assert.Contains(t, src, "otelc_UnsuppressHooks()")
	assert.Contains(t, src, "\truntime.Start()\n", "the file's own runtime package stays as written")
	assert.Contains(t, src, `runtime "example.com/app/runtime"`)
	assert.Contains(t, src, `_ "unsafe"`)
}

func TestApplyIgnoredCallSites_LeavesExistingRuntimeImportUntouched(t *testing.T) {
	root := parseFile(t, `package main

import rt "runtime"

func Run() {
	//otelc:ignore
	rt.GC()
}
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.NoError(t, err)

	src := renderFile(t, root)
	assert.Contains(t, src, "otelc_SuppressHooks()\n")
	assert.Contains(t, src, "otelc_UnsuppressHooks()")
	assert.Equal(t, 1, strings.Count(src, `"runtime"`), "runtime must not be imported a second time")
}

func TestApplyIgnoredCallSites_NoDirectiveNoChange(t *testing.T) {
	root := parseFile(t, `package main

import "net/http"

func Run() {
	http.Get("kept")
}
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.NoError(t, err)

	src := renderFile(t, root)
	assert.NotContains(t, src, "SuppressHooks")
	assert.NotContains(t, src, `"runtime"`)
	assert.NotContains(t, src, `"unsafe"`)
}

func TestApplyIgnoredCallSites_BracketsInsideNestedBlock(t *testing.T) {
	root := parseFile(t, `package main

func Run() {
	if true {
		//otelc:ignore
		hooked()
	}
}

func hooked() {}
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.NoError(t, err)

	src := renderFile(t, root)
	assert.Contains(
		t,
		src,
		"func Run() {\n"+
			"	otelcIgnoreActive0 := false\n"+
			"	defer func() {\n"+
			"		if otelcIgnoreActive0 {\n"+
			"			otelc_UnsuppressHooks()\n"+
			"		}\n"+
			"	}()\n"+
			"	if true {\n"+
			"		otelc_SuppressHooks()\n"+
			"		otelcIgnoreActive0 = true\n"+
			"		//otelc:ignore\n"+
			"		hooked()\n"+
			"		otelcIgnoreActive0 = false\n"+
			"		otelc_UnsuppressHooks()\n"+
			"	}",
	)
}

func TestApplyIgnoredCallSites_RejectsBareReturn(t *testing.T) {
	root := parseFile(t, `package main

func Run() error {
	//otelc:ignore
	return hooked()
}

func hooked() error { return nil }
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "returns, breaks, continues, or jumps out of")
}

func TestApplyIgnoredCallSites_RejectsBreakInside(t *testing.T) {
	root := parseFile(t, `package main

func Run() {
	for {
		//otelc:ignore
		if hooked() {
			break
		}
	}
}

func hooked() bool { return false }
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "returns, breaks, continues, or jumps out of")
}

func TestApplyIgnoredCallSites_RejectsMultipleCallsInOneStatement(t *testing.T) {
	root := parseFile(t, `package main

func Run() {
	//otelc:ignore
	combine(a(), b())
}

func combine(x, y int) int { return x + y }
func a() int                { return 1 }
func b() int                { return 2 }
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "holds more than one call")
}

func TestApplyIgnoredCallSites_AllowsTypeConversionArgument(t *testing.T) {
	root := parseFile(t, `package main

import "io"

func Run(w io.Writer, s string) {
	//otelc:ignore
	w.Write([]byte(s))
}
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.NoError(t, err)

	src := renderFile(t, root)
	assert.Contains(t, src, "otelc_SuppressHooks()")
}

func TestApplyIgnoredCallSites_AllowsTypeConversionWithRealSecondCall(t *testing.T) {
	root := parseFile(t, `package main

import "io"

func Run(w io.Writer, s string) {
	//otelc:ignore
	w.Write([]byte(id(s)))
}

func id(s string) string { return s }
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "holds more than one call")
}

func TestApplyIgnoredCallSites_AllowsReturnInsideNestedClosure(t *testing.T) {
	root := parseFile(t, `package main

func Run() {
	//otelc:ignore
	wrap(func() bool {
		return hooked()
	})
}

func wrap(f func() bool) {}
func hooked() bool       { return false }
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.NoError(t, err)

	src := renderFile(t, root)
	assert.Contains(t, src, "otelc_SuppressHooks()")
}

func TestApplyIgnoredCallSites_PreservesAssignmentScope(t *testing.T) {
	root := parseFile(t, `package main

func Run() {
	//otelc:ignore
	v, err := hooked()
	_ = v
	_ = err
}

func hooked() (int, error) { return 0, nil }
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.NoError(t, err)

	src := renderFile(t, root)
	assert.Contains(t, src, "v, err := hooked()")
	assert.Contains(t, src, "_ = v")
	assert.Contains(t, src, "_ = err")
}

func TestApplyIgnoredCallSites_DistinctGuardNamesAcrossStatements(t *testing.T) {
	root := parseFile(t, `package main

func Run() {
	//otelc:ignore
	hooked()
	//otelc:ignore
	hooked()
}

func hooked() {}
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.NoError(t, err)

	src := renderFile(t, root)
	assert.Contains(t, src, "otelcIgnoreActive0")
	assert.Contains(t, src, "otelcIgnoreActive1")
	assert.Equal(t, 1, strings.Count(src, "defer func()"))
}

func TestApplyIgnoredCallSites_BracketsEvenWhenAWrapCallRuleAlsoSkippedTheCall(t *testing.T) {
	root := parseFile(t, `package main

import "unsafe"

func Run() {
	x := 42
	//otelc:ignore
	_ = unsafe.Sizeof(x)
}
`)

	ip := newTestPhase()
	r := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_sizeof"},
		FunctionCall: "unsafe.Sizeof",
		ImportPath:   "unsafe",
		FuncName:     "Sizeof",
		Replace:      "Wrapper({{ . }})",
	}
	_, err := ip.applyCallRule(t.Context(), r, root)
	require.NoError(t, err)

	_, err = ip.applyIgnoredCallSites(root)
	require.NoError(t, err)

	src := renderFile(t, root)
	assert.Contains(t, src, "otelc_SuppressHooks()")
	assert.NotContains(t, src, "Wrapper(")
}

func TestApplyIgnoredCallSites_BracketsSwitchCaseBody(t *testing.T) {
	root := parseFile(t, `package main

func Run() {
	switch true {
	case true:
		//otelc:ignore
		hooked()
	}
}

func hooked() {}
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.NoError(t, err)

	src := renderFile(t, root)
	assert.Contains(t, src, "otelc_SuppressHooks()")
	assert.NotContains(t, src, `"runtime"`)
	assert.Contains(t, src, `_ "unsafe"`)
}

func TestApplyIgnoredCallSites_BracketsSelectCommBody(t *testing.T) {
	root := parseFile(t, `package main

func Run(ch chan int) {
	select {
	case <-ch:
		//otelc:ignore
		hooked()
	}
}

func hooked() {}
`)

	_, err := newTestPhase().applyIgnoredCallSites(root)
	require.NoError(t, err)

	src := renderFile(t, root)
	assert.Contains(t, src, "otelc_SuppressHooks()")
	assert.NotContains(t, src, `"runtime"`)
	assert.Contains(t, src, `_ "unsafe"`)
}

func TestApplyIgnoredCallSites_SelfImportUsesUnqualifiedCalls(t *testing.T) {
	root := parseFile(t, `package runtime

func Run() {
	//otelc:ignore
	hooked()
}

func hooked() {}
`)

	ip := newTestPhase()
	ip.compileArgs = []string{"-p", "runtime"}
	_, err := ip.applyIgnoredCallSites(root)
	require.NoError(t, err)

	src := renderFile(t, root)
	assert.Contains(
		t,
		src,
		"func Run() {\n"+
			"	otelcIgnoreActive0 := false\n"+
			"	defer func() {\n"+
			"		if otelcIgnoreActive0 {\n"+
			"			UnsuppressHooks()\n"+
			"		}\n"+
			"	}()\n"+
			"	SuppressHooks()\n"+
			"	otelcIgnoreActive0 = true\n"+
			"	//otelc:ignore\n"+
			"	hooked()\n"+
			"	otelcIgnoreActive0 = false\n"+
			"	UnsuppressHooks()",
	)
	assert.NotContains(t, src, `"runtime"`)
	assert.NotContains(t, src, `"unsafe"`)
}

func TestApplyIgnoredCallSites_PackageClauseNamedRuntimeAtOtherImportPathUsesLinkname(t *testing.T) {
	root := parseFile(t, `package runtime

func Run() {
	//otelc:ignore
	hooked()
}

func hooked() {}
`)

	ip := newTestPhase()
	ip.compileArgs = []string{"-p", "example.com/vendored/runtime"}
	_, err := ip.applyIgnoredCallSites(root)
	require.NoError(t, err)

	src := renderFile(t, root)
	assert.Contains(
		t,
		src,
		"func Run() {\n"+
			"	otelcIgnoreActive0 := false\n"+
			"	defer func() {\n"+
			"		if otelcIgnoreActive0 {\n"+
			"			otelc_UnsuppressHooks()\n"+
			"		}\n"+
			"	}()\n"+
			"	otelc_SuppressHooks()\n"+
			"	otelcIgnoreActive0 = true\n"+
			"	//otelc:ignore\n"+
			"	hooked()\n"+
			"	otelcIgnoreActive0 = false\n"+
			"	otelc_UnsuppressHooks()",
	)
	assert.NotContains(t, src, `"runtime"`)
	assert.Contains(t, src, `_ "unsafe"`)
	assert.Contains(t, src, "//go:linkname otelc_SuppressHooks runtime.SuppressHooks")
}

func TestApplyIgnoredCallSites_DeduplicatesLinknameDeclsAcrossFiles(t *testing.T) {
	ip := newTestPhase()
	ip.compileArgs = []string{"-p", "example.com/app"}

	file1 := parseFile(t, `package app

func First() {
	//otelc:ignore
	helper()
}

func helper() {}
`)
	changed, err := ip.applyIgnoredCallSites(file1)
	require.NoError(t, err)
	assert.True(t, changed)
	src1 := renderFile(t, file1)
	assert.Contains(t, src1, "func otelc_SuppressHooks()")
	assert.Contains(t, src1, "func otelc_UnsuppressHooks()")
	assert.Contains(t, src1, `_ "unsafe"`)

	file2 := parseFile(t, `package app

func Second() {
	//otelc:ignore
	helper()
}
`)
	changed, err = ip.applyIgnoredCallSites(file2)
	require.NoError(t, err)
	assert.True(t, changed)
	src2 := renderFile(t, file2)
	assert.Contains(t, src2, "otelc_SuppressHooks()")
	assert.NotContains(t, src2, "func otelc_SuppressHooks()")
	assert.NotContains(t, src2, "func otelc_UnsuppressHooks()")
	assert.NotContains(t, src2, `"unsafe"`)
}

func TestHasEscapingControlFlow(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		expected bool
	}{
		{
			name:     "plain call",
			src:      `hooked()`,
			expected: false,
		},
		{
			name:     "bare return",
			src:      `return hooked()`,
			expected: true,
		},
		{
			name:     "break",
			src:      `break`,
			expected: true,
		},
		{
			name:     "continue",
			src:      `continue`,
			expected: true,
		},
		{
			name:     "return inside func literal is scoped to it",
			src:      `wrap(func() bool { return hooked() })`,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := parseFile(t, "package main\nfunc Run() {\n"+tt.src+"\n}\n")
			fn := findFuncDeclInFile(t, root, "Run")
			stmt := fn.Body.List[0]
			assert.Equal(t, tt.expected, hasEscapingControlFlow(stmt))
		})
	}
}

func writeTempGoFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestPackageSourceFiles(t *testing.T) {
	dir := t.TempDir()
	goFile := writeTempGoFile(t, dir, "main.go", "package main\n")

	compileArgs := []string{
		"compile",
		"-p", "main",
		"-o", filepath.Join(dir, "main.a"),
		goFile,
		"not_a_go_file.txt",
	}

	files := packageSourceFiles(compileArgs)

	wantAbs, err := filepath.Abs(goFile)
	require.NoError(t, err)
	assert.Equal(t, []string{wantAbs}, files,
		"flags, their values, and non-Go-file args must all be skipped")
}

func TestPackageSourceFiles_ImportPathEndingInGo(t *testing.T) {
	dir := t.TempDir()
	goFile := writeTempGoFile(t, dir, "nats.go", "package nats\n")

	compileArgs := []string{
		"compile",
		"-o", filepath.Join(dir, "nats.a"),
		"-p", "github.com/nats-io/nats.go",
		goFile,
	}

	files := packageSourceFiles(compileArgs)

	wantAbs, err := filepath.Abs(goFile)
	require.NoError(t, err)
	assert.Equal(t, []string{wantAbs}, files,
		"an import path ending in .go is the -p value, not a source file")
}

func TestApplyCallRule_MethodCall_ImportPathEndingInGo(t *testing.T) {
	const pkgPath = "github.com/nats-io/nats.go"
	dir := t.TempDir()
	path := writeTempGoFile(t, dir, "nats.go", `package nats

type Conn struct{}

func (c Conn) Publish(subj string) {}

func run() {
	var c Conn
	c.Publish("orders")
}
`)
	ip := &instrumentPhase{
		logger:      slog.New(slog.DiscardHandler),
		compileArgs: []string{"compile", "-o", filepath.Join(dir, "nats.a"), "-p", pkgPath, path},
	}
	root, err := ip.parseFile(path)
	require.NoError(t, err)

	r := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_publish"},
		MethodCall:   pkgPath + ".Conn.Publish",
		ImportPath:   pkgPath,
		RecvType:     "Conn",
		FuncName:     "Publish",
		Replace:      "traced({{ . }})",
	}

	_, err = ip.applyCallRule(t.Context(), r, root)
	require.NoError(t, err)

	out := renderFile(t, root)
	assert.Contains(t, out, `traced(c.Publish("orders"))`)
}

func TestPackageSourceFiles_NoGoFiles(t *testing.T) {
	compileArgs := []string{"compile", "-p", "main", "-complete"}

	files := packageSourceFiles(compileArgs)

	assert.Empty(t, files)
}

func TestPackageSourceFiles_RelativePathIsResolvedToAbsolute(t *testing.T) {
	dir := t.TempDir()
	writeTempGoFile(t, dir, "rel.go", "package main\n")

	t.Chdir(dir)

	files := packageSourceFiles([]string{"compile", "rel.go"})

	require.Len(t, files, 1)
	assert.True(t, filepath.IsAbs(files[0]), "relative source paths must be resolved to absolute")
	assert.Equal(t, "rel.go", filepath.Base(files[0]))
}

// selectorPosition returns the line and column, in that order, of the
// occurrence-th (1-indexed) "x.name(...)" selector it finds.
//
//nolint:revive // confusing-results conflicts with nonamedreturns
func selectorPosition(t *testing.T, path, name string, occurrence int) (int, int) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	require.NoError(t, err)

	var line, col int
	seen := 0
	goast.Inspect(f, func(n goast.Node) bool {
		sel, ok := n.(*goast.SelectorExpr)
		if !ok || sel.Sel.Name != name {
			return true
		}
		seen++
		if seen == occurrence {
			pos := fset.Position(sel.Sel.Pos())
			line, col = pos.Line, pos.Column
		}
		return true
	})
	require.GreaterOrEqual(t, seen, occurrence, "fewer than %d occurrences of selector %q", occurrence, name)
	return line, col
}

func TestCheckPackageForMethodCalls_ValueAndPointerReceiver(t *testing.T) {
	dir := t.TempDir()
	src := `package sample

type Logger struct{}

func (l Logger) Info(msg string)  {}
func (l *Logger) Warn(msg string) {}

type Embedder struct {
	Logger
}

func run() {
	var l Logger
	l.Info("hi")

	p := &Logger{}
	p.Warn("uh oh")

	var e Embedder
	e.Info("promoted")
}
`
	path := writeTempGoFile(t, dir, "sample.go", src)

	pi, err := checkPackageForMethodCalls("example.com/sample", []string{path}, imports.ImportConfig{})
	require.NoError(t, err)

	line, col := selectorPosition(t, path, "Info", 1) // l.Info("hi")
	importPath, recvType, ok := pi.methodReceiver(filepath.Base(path), line, col)
	require.True(t, ok)
	assert.Equal(t, "example.com/sample", importPath)
	assert.Equal(t, "Logger", recvType)

	line, col = selectorPosition(t, path, "Warn", 1)
	importPath, recvType, ok = pi.methodReceiver(filepath.Base(path), line, col)
	require.True(t, ok)
	assert.Equal(t, "example.com/sample", importPath)
	assert.Equal(t, "*Logger", recvType)

	// Promoted through embedding: the receiver is Logger, not Embedder.
	line, col = selectorPosition(t, path, "Info", 2)
	importPath, recvType, ok = pi.methodReceiver(filepath.Base(path), line, col)
	require.True(t, ok)
	assert.Equal(t, "example.com/sample", importPath)
	assert.Equal(t, "Logger", recvType)
}

func TestCheckPackageForMethodCalls_NonMethodSelectorDoesNotMatch(t *testing.T) {
	dir := t.TempDir()
	src := `package sample

type Point struct{ X int }

func run() {
	p := Point{X: 1}
	_ = p.X // plain field access, not a method call
}
`
	path := writeTempGoFile(t, dir, "sample.go", src)

	pi, err := checkPackageForMethodCalls("example.com/sample", []string{path}, imports.ImportConfig{})
	require.NoError(t, err)

	line, col := selectorPosition(t, path, "X", 1) // p.X
	_, _, ok := pi.methodReceiver(filepath.Base(path), line, col)
	assert.False(t, ok)
}

func TestCheckPackageForMethodCalls_MethodExpressionDoesNotMatch(t *testing.T) {
	// Method expressions (unbound) and bound method calls both share the
	// pkg.Method selector shape, but only the bound call match
	dir := t.TempDir()
	src := `package sample

type Logger struct{}

func (l Logger) Info(msg string) {}

func run() {
	var l Logger
	Logger.Info(l, "hi")
}
`
	path := writeTempGoFile(t, dir, "sample.go", src)

	pi, err := checkPackageForMethodCalls("example.com/sample", []string{path}, imports.ImportConfig{})
	require.NoError(t, err)

	line, col := selectorPosition(t, path, "Info", 1) // Logger.Info(l, "hi")
	_, _, ok := pi.methodReceiver(filepath.Base(path), line, col)
	assert.False(t, ok, "a method expression must not resolve as a bound method call")
}

func TestCheckPackageForMethodCalls_PositionMatchesAstParser(t *testing.T) {
	// Pins the position convention against tool/internal/ast.AstParser,
	// the parser the rewrite pass actually uses.
	dir := t.TempDir()
	src := `package sample

type Logger struct{}

func (l Logger) Info(msg string) {}

func run() {
	var l Logger
	l.Info("hi")
}
`
	path := writeTempGoFile(t, dir, "sample.go", src)

	p := ast.NewAstParser()
	root, err := p.Parse(path, 0)
	require.NoError(t, err)

	var line, col int
	dst.Inspect(root, func(n dst.Node) bool {
		sel, ok := n.(*dst.SelectorExpr)
		if !ok || sel.Sel.Name != "Info" {
			return true
		}
		pos := p.FindPosition(sel.Sel)
		line, col = pos.Line, pos.Column
		return false
	})
	require.NotZero(t, line, "did not find Info selector via dst")

	pi, err := checkPackageForMethodCalls("example.com/sample", []string{path}, imports.ImportConfig{})
	require.NoError(t, err)

	_, recvType, ok := pi.methodReceiver(filepath.Base(path), line, col)
	require.True(t, ok)
	assert.Equal(t, "Logger", recvType)
}

// testMethodCallPkgPath is the package path every method_call test in this
// file compiles its sample source as.
const testMethodCallPkgPath = "example.com/sample"

// methodCallRule builds an InstCallRule directly, bypassing YAML parsing.
func methodCallRule(recvType, funcName, replace string) *rule.InstCallRule {
	return &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_method"},
		MethodCall:   testMethodCallPkgPath + "." + recvType + "." + funcName,
		ImportPath:   testMethodCallPkgPath,
		RecvType:     recvType,
		FuncName:     funcName,
		Replace:      replace,
	}
}

// setupMethodCallPhase parses source through parseFile so the dst and type-checking passes see the same file.
func setupMethodCallPhase(t *testing.T, source string) (*instrumentPhase, *dst.File) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.go")
	require.NoError(t, os.WriteFile(path, []byte(source), 0o600))

	ip := &instrumentPhase{
		logger:      slog.New(slog.DiscardHandler),
		compileArgs: []string{"compile", "-p", testMethodCallPkgPath, "-o", filepath.Join(dir, "sample.a"), path},
	}
	root, err := ip.parseFile(path)
	require.NoError(t, err)
	return ip, root
}

func TestApplyCallRule_MethodCall_ValueReceiver(t *testing.T) {
	ip, root := setupMethodCallPhase(t, `package sample

type Logger struct{}

func (l Logger) Info(msg string) {}

func run() {
	var l Logger
	l.Info("hi")
}
`)
	r := methodCallRule("Logger", "Info", "traced({{ . }})")

	_, err := ip.applyCallRule(t.Context(), r, root)
	require.NoError(t, err)

	out := renderFile(t, root)
	assert.Contains(t, out, `traced(l.Info("hi"))`)
}

func TestApplyCallRule_MethodCall_ParenthesizedCallee(t *testing.T) {
	const source = `package sample

type Logger struct{}

func (Logger) Info(...string) int { return 1 }

func run(l Logger) {
	_ = (l.Info)("hi")
	_ = ((l.Info))("bye")
	//otelc:ignore
	_ = (l.Info)("ignored")
}
`
	t.Run("wrap_call", func(t *testing.T) {
		ip, root := setupMethodCallPhase(t, source)
		r := methodCallRule("Logger", "Info", "traced({{ . }})")

		modified, err := ip.applyCallRule(t.Context(), r, root)
		require.NoError(t, err)
		require.True(t, modified)

		out := renderFile(t, root)
		assert.Contains(t, out, `traced((l.Info)("hi"))`)
		assert.Contains(t, out, `traced((l.Info)("bye"))`)
		assert.Contains(t, out, `_ = (l.Info)("ignored")`)
	})

	t.Run("append_args", func(t *testing.T) {
		ip, root := setupMethodCallPhase(t, source)
		r := methodCallRule("Logger", "Info", "")
		r.AppendArgs = []string{`"added"`}

		modified, err := ip.applyCallRule(t.Context(), r, root)
		require.NoError(t, err)
		require.True(t, modified)

		out := renderFile(t, root)
		assert.Contains(t, out, `(l.Info)("hi", "added")`)
		assert.Contains(t, out, `(l.Info)("bye", "added")`)
		assert.Contains(t, out, `_ = (l.Info)("ignored")`)
	})
}

func TestApplyCallRule_MethodCall_ParenthesizedCalleeKeepsReceiverImports(t *testing.T) {
	ip, root := setupMethodCallPhase(t, `package sample

type Logger []string

func (l Logger) With(...string) Logger { return l }

func run(l Logger) {
	_ = (l.With().With)("outer")
}
`)
	r := methodCallRule("Logger", "With",
		`{{ if eq .CallArgumentCount 0 }}slices.Clone({{ . }}){{ else }}`+
			`{{ .CallReceiver }}.With({{ .CallArguments }}){{ end }}`)
	r.Imports = map[string]string{"slices": "slices"}

	modified, err := ip.applyCallRule(t.Context(), r, root)
	require.NoError(t, err)
	require.True(t, modified)

	assert.Contains(t, renderFile(t, root), `slices.Clone(l.With()).With("outer")`)
	assert.True(t, fileImportsAlias(root, "slices", "slices"))
}

func TestApplyCallRule_MethodCall_PointerReceiver(t *testing.T) {
	ip, root := setupMethodCallPhase(t, `package sample

type DB struct{}

func (db *DB) QueryContext(q string) {}

func run() {
	db := &DB{}
	db.QueryContext("select 1")
}
`)
	r := methodCallRule("*DB", "QueryContext", "traced({{ . }})")

	_, err := ip.applyCallRule(t.Context(), r, root)
	require.NoError(t, err)

	out := renderFile(t, root)
	assert.Contains(t, out, `traced(db.QueryContext("select 1"))`)
}

func TestApplyCallRule_MethodCall_PointerRuleDoesNotMatchValueReceiver(t *testing.T) {
	// "*DB" must not match a value receiver, mirroring InstFuncRule's Recv.
	ip, root := setupMethodCallPhase(t, `package sample

type DB struct{}

func (db DB) QueryContext(q string) {}

func run() {
	var db DB
	db.QueryContext("select 1")
}
`)
	r := methodCallRule("*DB", "QueryContext", "traced({{ . }})")

	_, err := ip.applyCallRule(t.Context(), r, root)
	require.NoError(t, err)

	out := renderFile(t, root)
	assert.NotContains(t, out, "traced(")
}

func TestApplyCallRule_MethodCall_EmbeddedPromotedMethod(t *testing.T) {
	// Info is promoted from Logger to Embedder. The rule targets Logger.
	ip, root := setupMethodCallPhase(t, `package sample

type Logger struct{}

func (l Logger) Info(msg string) {}

type Embedder struct {
	Logger
}

func run() {
	var e Embedder
	e.Info("promoted")
}
`)
	r := methodCallRule("Logger", "Info", "traced({{ . }})")

	_, err := ip.applyCallRule(t.Context(), r, root)
	require.NoError(t, err)

	out := renderFile(t, root)
	assert.Contains(t, out, `traced(e.Info("promoted"))`)
}

func TestApplyCallRule_MethodCall_ChainedSelector(t *testing.T) {
	ip, root := setupMethodCallPhase(t, `package sample

type Client struct{}

func (c *Client) Do(req string) {}

type Wrapper struct {
	Client *Client
}

func run() {
	w := &Wrapper{Client: &Client{}}
	w.Client.Do("req")
}
`)
	r := methodCallRule("*Client", "Do", "traced({{ . }})")

	_, err := ip.applyCallRule(t.Context(), r, root)
	require.NoError(t, err)

	out := renderFile(t, root)
	assert.Contains(t, out, `traced(w.Client.Do("req"))`)
}

func TestApplyCallRule_MethodCall_WrongReceiverTypeDoesNotMatch(t *testing.T) {
	ip, root := setupMethodCallPhase(t, `package sample

type Logger struct{}
type OtherLogger struct{}

func (l Logger) Info(msg string)      {}
func (l OtherLogger) Info(msg string) {}

func run() {
	var o OtherLogger
	o.Info("hi")
}
`)
	var logs bytes.Buffer
	ip.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r := methodCallRule("Logger", "Info", "traced({{ . }})")

	_, err := ip.applyCallRule(t.Context(), r, root)
	require.NoError(t, err)

	out := renderFile(t, root)
	assert.NotContains(t, out, "traced(")
	assert.Empty(t, logs.String(),
		"a call that resolves cleanly to a different type is a correct non-match, not a miss to log")
}

func TestApplyCallRule_MethodCall_NameMismatchSkipsTypeChecking(t *testing.T) {
	// A method-name mismatch must reject before ever building package type
	// info.
	ip, root := setupMethodCallPhase(t, `package sample

type Logger struct{}

func (l Logger) Warn(msg string) {}

func run() {
	var l Logger
	l.Warn("hi")
}
`)
	r := methodCallRule("Logger", "Info", "traced({{ . }})")

	_, err := ip.applyCallRule(t.Context(), r, root)
	require.NoError(t, err)

	assert.False(t, ip.methodCallInfoLoaded,
		"a call whose method name doesn't match the rule must never trigger type-checking")
}

func TestApplyCallRule_MethodCall_CachesPackageInfoAcrossRules(t *testing.T) {
	ip, root := setupMethodCallPhase(t, `package sample

type Logger struct{}

func (l Logger) Info(msg string) {}
func (l Logger) Warn(msg string) {}

func run() {
	var l Logger
	l.Info("hi")
	l.Warn("uh oh")
}
`)
	infoRule := methodCallRule("Logger", "Info", "tracedInfo({{ . }})")
	warnRule := methodCallRule("Logger", "Warn", "tracedWarn({{ . }})")

	_, err := ip.applyCallRule(t.Context(), infoRule, root)
	require.NoError(t, err)
	info := ip.methodCallInfo
	require.NotNil(t, info, "first method_call rule must have built package info")

	_, err = ip.applyCallRule(t.Context(), warnRule, root)
	require.NoError(t, err)
	assert.Same(t, info, ip.methodCallInfo,
		"a second method_call rule on the same package must reuse, not rebuild, the cached package info")

	out := renderFile(t, root)
	assert.Contains(t, out, `tracedInfo(l.Info("hi"))`)
	assert.Contains(t, out, `tracedWarn(l.Warn("uh oh"))`)
}

func TestApplyCallRule_MethodCall_TwoRulesWrapSameCall(t *testing.T) {
	ip, root := setupMethodCallPhase(t, `package sample

type Logger struct{}

func (l Logger) Info(msg string) {}

func run() {
	var l Logger
	l.Info("hi")
}
`)
	firstRule := methodCallRule("Logger", "Info", "first({{ . }})")
	secondRule := methodCallRule("Logger", "Info", "second({{ . }})")

	_, err := ip.applyCallRule(t.Context(), firstRule, root)
	require.NoError(t, err)
	_, err = ip.applyCallRule(t.Context(), secondRule, root)
	require.NoError(t, err)

	out := renderFile(t, root)
	assert.Contains(t, out, `first(second(l.Info("hi")))`)
}

func TestApplyCallRule_MethodCall_MethodExpressionDoesNotMatch(t *testing.T) {
	ip, root := setupMethodCallPhase(t, `package sample

type Logger struct{}

func (l Logger) Info(msg string) {}

func run() {
	var l Logger
	Logger.Info(l, "hi")
	(Logger.Info)(l, "hi")
}
`)
	r := methodCallRule("Logger", "Info", "traced({{ . }})")

	_, err := ip.applyCallRule(t.Context(), r, root)
	require.NoError(t, err)

	out := renderFile(t, root)
	assert.NotContains(t, out, "traced(")
}

func TestMatchesMethodCallRule_TypeCheckFailureSkipsMatch(t *testing.T) {
	ip := &instrumentPhase{
		logger:      slog.New(slog.DiscardHandler),
		compileArgs: []string{"compile", "-p", testMethodCallPkgPath, filepath.Join(t.TempDir(), "missing.go")},
	}
	r := methodCallRule("Logger", "Info", "traced({{ . }})")

	call := &dst.CallExpr{
		Fun: &dst.SelectorExpr{
			X:   &dst.Ident{Name: "l"},
			Sel: &dst.Ident{Name: "Info"},
		},
	}

	assert.False(t, ip.matchesMethodCallRule(t.Context(), call, r))
	assert.True(t, ip.methodCallInfoLoaded)
	assert.Nil(t, ip.methodCallInfo)
}

func TestMatchesMethodCallRule_UnmappedSelectorSkipsMatch(t *testing.T) {
	ip, _ := setupMethodCallPhase(t, `package sample

type Logger struct{}

func (l Logger) Info(msg string) {}
`)
	r := methodCallRule("Logger", "Info", "traced({{ . }})")

	call := &dst.CallExpr{
		Fun: &dst.SelectorExpr{
			X:   &dst.Ident{Name: "l"},
			Sel: &dst.Ident{Name: "Info"},
		},
	}

	assert.False(t, ip.matchesMethodCallRule(t.Context(), call, r))
}

func TestMatchesMethodCallRule_NoSourcePositionLogsMiss(t *testing.T) {
	ip, _ := setupMethodCallPhase(t, `package sample

type Logger struct{}

func (l Logger) Info(msg string) {}
`)
	var logs bytes.Buffer
	ip.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r := methodCallRule("Logger", "Info", "traced({{ . }})")

	call := &dst.CallExpr{
		Fun: &dst.SelectorExpr{
			X:   &dst.Ident{Name: "l"},
			Sel: &dst.Ident{Name: "Info"},
		},
	}

	assert.False(t, ip.matchesMethodCallRule(t.Context(), call, r))
	assert.Contains(t, logs.String(), "no source position")
}

// findCallByMethodName returns the first *dst.CallExpr in root whose Fun is a
// selector naming methodName, e.g. recv.methodName(...).
func findCallByMethodName(root *dst.File, methodName string) *dst.CallExpr {
	var found *dst.CallExpr
	dst.Inspect(root, func(n dst.Node) bool {
		if found != nil {
			return false
		}
		call, ok := n.(*dst.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*dst.SelectorExpr)
		if !ok || sel.Sel.Name != methodName {
			return true
		}
		found = call
		return false
	})
	return found
}

func TestMatchesMethodCallRule_UnresolvedReceiverLogsMiss(t *testing.T) {
	ip, root := setupMethodCallPhase(t, `package sample

type Writer interface {
	Write(p []byte) (int, error)
}

type Buffer struct{}

func (b *Buffer) Write(p []byte) (int, error) { return len(p), nil }

func run() {
	var w Writer = &Buffer{}
	w.Write(nil)
}
`)
	var logs bytes.Buffer
	ip.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r := methodCallRule("*Buffer", "Write", "traced({{ . }})")

	call := findCallByMethodName(root, "Write")
	require.NotNil(t, call, "did not find Write call via dst")

	assert.False(t, ip.matchesMethodCallRule(t.Context(), call, r),
		"a call through an interface-typed receiver must not resolve, so it must not match")
	assert.Contains(t, logs.String(), "could not be resolved to a receiver type")
}

func TestMatchesMethodCallRule_MissLogsFirstTypeError(t *testing.T) {
	// undefinedFn makes the package check record a firstTypeError while
	// still resolving the rest of the package. The call l.Info cannot
	// resolve because l is undeclared, so the miss log must carry the
	// recorded type error.
	ip, root := setupMethodCallPhase(t, `package sample

type Logger struct{}

func (l Logger) Info(msg string) {}

func run() {
	undefinedFn()
	l.Info("hi")
}
`)
	var logs bytes.Buffer
	ip.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r := methodCallRule("Logger", "Info", "traced({{ . }})")

	call := findCallByMethodName(root, "Info")
	require.NotNil(t, call, "did not find Info call via dst")

	assert.False(t, ip.matchesMethodCallRule(t.Context(), call, r))
	assert.Contains(t, logs.String(), "could not be resolved to a receiver type")
	assert.Contains(t, logs.String(), "first_type_error")
	assert.Contains(t, logs.String(), "undefined")
}

func TestCheckPackageForMethodCalls_NonexistentFileFails(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.go")

	_, err := checkPackageForMethodCalls("example.com/sample", []string{missing}, imports.ImportConfig{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "opening")
}

func TestCheckPackageForMethodCalls_SyntaxErrorFails(t *testing.T) {
	dir := t.TempDir()
	path := writeTempGoFile(t, dir, "sample.go", `package sample

func run( {
`)

	_, err := checkPackageForMethodCalls("example.com/sample", []string{path}, imports.ImportConfig{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing")
}

func TestCheckPackageForMethodCalls_TypeErrorIsIgnored(t *testing.T) {
	dir := t.TempDir()
	path := writeTempGoFile(t, dir, "sample.go", `package sample

type Logger struct{}

func (l Logger) Info(msg string) {}

func run() {
	var l Logger
	l.Info("hi")
	var s string = 1
	_ = s
}
`)

	pi, err := checkPackageForMethodCalls("example.com/sample", []string{path}, imports.ImportConfig{})
	require.NoError(t, err)

	line, col := selectorPosition(t, path, "Info", 1)
	_, recvType, ok := pi.methodReceiver(filepath.Base(path), line, col)
	require.True(t, ok, "a type error elsewhere must not prevent resolving unrelated selections")
	assert.Equal(t, "Logger", recvType)
	require.Error(t, pi.firstTypeError, "the type error must still be recorded for later diagnostics")
}

func TestMethodReceiver_PositionNotFound(t *testing.T) {
	pi := &methodCallPackageInfo{selByPos: map[methodCallPosition]*types.Selection{}}

	_, _, ok := pi.methodReceiver("sample.go", 1, 1)

	assert.False(t, ok)
}

func TestMethodReceiver_AnonymousInterfaceReceiverDoesNotMatch(t *testing.T) {
	dir := t.TempDir()
	path := writeTempGoFile(t, dir, "sample.go", `package sample

func run() {
	var a interface{ M() }
	a.M()
}
`)

	pi, err := checkPackageForMethodCalls("example.com/sample", []string{path}, imports.ImportConfig{})
	require.NoError(t, err)

	line, col := selectorPosition(t, path, "M", 1)
	_, _, ok := pi.methodReceiver(filepath.Base(path), line, col)
	assert.False(t, ok, "an anonymous interface receiver has no named type to report")
}

func TestMethodReceiver_NamedInterfaceReceiverDoesNotMatch(t *testing.T) {
	dir := t.TempDir()
	path := writeTempGoFile(t, dir, "sample.go", `package sample

type Writer interface {
	Write(p []byte) (int, error)
}

type Buffer struct{}

func (b *Buffer) Write(p []byte) (int, error) { return len(p), nil }

func run() {
	var w Writer = &Buffer{}
	w.Write(nil)
}
`)

	pi, err := checkPackageForMethodCalls("example.com/sample", []string{path}, imports.ImportConfig{})
	require.NoError(t, err)

	line, col := selectorPosition(t, path, "Write", 1)
	_, _, ok := pi.methodReceiver(filepath.Base(path), line, col)
	assert.False(t, ok,
		"a call through a named interface-typed receiver must not resolve, since go/types reports "+
			"the interface as the receiver, not the concrete *Buffer behind it")
}

// buildFakeArchive writes a minimal cmd/compile-style archive file
func buildFakeArchive(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	const objapi = "go object go1.99\n"
	const marker = "$$B\n"
	const trailer = "\n$$\n"
	payload := objapi + marker + string(data) + trailer

	header := make([]byte, 60)
	copy(header, []byte("__.PKGDEF"))
	sizeStr := strconv.Itoa(len(payload))
	copy(header[48:58], []byte(sizeStr))
	for i := 48 + len(sizeStr); i < 58; i++ {
		header[i] = ' '
	}
	header[58] = '`'
	header[59] = '\n'

	var buf bytes.Buffer
	buf.WriteString("!<arch>\n")
	buf.Write(header)
	buf.WriteString(payload)

	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, buf.Bytes(), 0o600))
	return path
}

func TestExportImporter_Import_Unsafe(t *testing.T) {
	imp := newExportImporter(token.NewFileSet(), nil, nil)

	pkg, err := imp.Import("unsafe")

	require.NoError(t, err)
	assert.Same(t, types.Unsafe, pkg)
}

func TestExportImporter_ImportFrom_MissingArchive(t *testing.T) {
	imp := newExportImporter(token.NewFileSet(), nil, nil)

	_, err := imp.ImportFrom("example.com/missing", "", 0)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no export data for import path")
}

func TestExportImporter_ImportFrom_OpenArchiveError(t *testing.T) {
	dir := t.TempDir()
	imp := newExportImporter(token.NewFileSet(), map[string]string{
		"example.com/gone": filepath.Join(dir, "does-not-exist.a"),
	}, nil)

	_, err := imp.ImportFrom("example.com/gone", "", 0)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "opening export data")
}

func TestExportImporter_ImportFrom_GarbageFile(t *testing.T) {
	dir := t.TempDir()
	path := writeTempGoFile(t, dir, "notanarchive.a", "not an archive at all")
	imp := newExportImporter(token.NewFileSet(), map[string]string{"example.com/bad": path}, nil)

	_, err := imp.ImportFrom("example.com/bad", "", 0)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "decoding export data")
}

func TestExportImporter_ImportFrom_DecodeError(t *testing.T) {
	dir := t.TempDir()
	path := buildFakeArchive(t, dir, "bad.a", []byte("Z"))
	imp := newExportImporter(token.NewFileSet(), map[string]string{"example.com/bad": path}, nil)

	_, err := imp.ImportFrom("example.com/bad", "", 0)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "decoding export data")
}

func TestExportImporter_ImportFrom_SuccessAndCache(t *testing.T) {
	dir := t.TempDir()

	fset := token.NewFileSet()
	pkg := types.NewPackage("example.com/fake", "fake")
	pkg.MarkComplete()
	var data bytes.Buffer
	require.NoError(t, gcexportdata.Write(&data, fset, pkg))

	path := buildFakeArchive(t, dir, "fake.a", data.Bytes())
	imp := newExportImporter(token.NewFileSet(), map[string]string{"example.com/fake": path}, nil)

	got, err := imp.ImportFrom("example.com/fake", "", 0)
	require.NoError(t, err)
	assert.Equal(t, "example.com/fake", got.Path())
	assert.True(t, got.Complete())

	require.NoError(t, os.Remove(path))

	got2, err := imp.ImportFrom("example.com/fake", "", 0)
	require.NoError(t, err, "a cached complete package must not be re-read from disk")
	assert.Same(t, got, got2)
}

func TestExportImporter_ImportFrom_ImportMapFallback(t *testing.T) {
	dir := t.TempDir()

	fset := token.NewFileSet()
	pkg := types.NewPackage("vendor/golang.org/x/net/http2/hpack", "hpack")
	pkg.MarkComplete()
	var data bytes.Buffer
	require.NoError(t, gcexportdata.Write(&data, fset, pkg))

	path := buildFakeArchive(t, dir, "hpack.a", data.Bytes())
	imp := newExportImporter(
		token.NewFileSet(),
		map[string]string{"vendor/golang.org/x/net/http2/hpack": path},
		map[string]string{"golang.org/x/net/http2/hpack": "vendor/golang.org/x/net/http2/hpack"},
	)

	got, err := imp.ImportFrom("golang.org/x/net/http2/hpack", "", 0)
	require.NoError(t, err)
	assert.Equal(t, "vendor/golang.org/x/net/http2/hpack", got.Path())
	assert.True(t, got.Complete())
}

// TestApplyCallRule_UnaliasedImportWithDivergentNameMatches covers a
// package whose declared name differs from the name guessed from its
// import path, for example "redis" for "github.com/redis/go-redis/v9".
// With ip.importNames holding the real name, matching must use that
// name instead of the guess.
func TestApplyCallRule_UnaliasedImportWithDivergentNameMatches(t *testing.T) {
	const importPath = "github.com/redis/go-redis/v9"
	root := parseFile(t, `package main

import "`+importPath+`"

func Run() {
	redis.NewClient()
}
`)
	r := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_new_client"},
		ImportPath:   importPath,
		FuncName:     "NewClient",
		Replace:      "traced({{ . }})",
	}

	ip := newTestPhase()
	ip.importNames = map[string]string{importPath: "redis"}

	_, err := ip.applyCallRule(t.Context(), r, root)

	require.NoError(t, err)
	run := findFuncDeclInFile(t, root, "Run")
	stmt := run.Body.List[0].(*dst.ExprStmt)
	call, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr after wrap, got %T", stmt.X)
	fn, ok := call.Fun.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", fn.Name, "rule must have matched and wrapped the call")
}

func TestApplyCallRule_UnaliasedImportWithDivergentNameMissesWithoutTable(t *testing.T) {
	// This test uses the same fixture, without ip.importNames. Matching
	// reverts to the guess "go-redis" and must silently miss the call.
	const importPath = "github.com/redis/go-redis/v9"
	root := parseFile(t, `package main

import "`+importPath+`"

func Run() {
	redis.NewClient()
}
`)
	r := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_new_client"},
		ImportPath:   importPath,
		FuncName:     "NewClient",
		Replace:      "traced({{ . }})",
	}

	_, err := newTestPhase().applyCallRule(t.Context(), r, root)

	require.NoError(t, err)
	run := findFuncDeclInFile(t, root, "Run")
	stmt := run.Body.List[0].(*dst.ExprStmt)
	_, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok)
	sel, ok := stmt.X.(*dst.CallExpr).Fun.(*dst.SelectorExpr)
	require.True(t, ok, "call must be left unwrapped (still redis.NewClient()), got %T", stmt.X.(*dst.CallExpr).Fun)
	assert.Equal(t, "NewClient", sel.Sel.Name)
}

func TestApplyCallRule_RuleAliasForImportedPathDoesNotResolvePackages(t *testing.T) {
	root := parseFile(t, `package main

import (
	f "example.com/does/not/exist"
	"net/http"
)

func Run() {
	http.Get("url")
}
`)
	r := httpGetRule("traced.Call({{ . }})")
	r.Imports = map[string]string{"traced": "example.com/does/not/exist"}

	_, err := newTestPhase().applyCallRule(t.Context(), r, root)

	require.NoError(t, err)
	run := findFuncDeclInFile(t, root, "Run")
	stmt := run.Body.List[0].(*dst.ExprStmt)
	call, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr after wrap, got %T", stmt.X)
	sel, ok := call.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", ident.Name, "injected code must keep the rule's alias")
	assert.True(t, fileImportsAlias(root, "traced", "example.com/does/not/exist"),
		"the rule's alias must be imported without a live package lookup")
}

func TestApplyCallRule_RuleAliasForUnaliasedImportedPath(t *testing.T) {
	const importPath = "github.com/redis/go-redis/v9"
	root := parseFile(t, `package main

import "`+importPath+`"

func Run() {
	redis.NewClient()
}
`)
	r := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "wrap_new_client",
			Imports: map[string]string{"traced": importPath},
		},
		ImportPath: importPath,
		FuncName:   "NewClient",
		Replace:    "traced.Wrap({{ . }})",
	}

	ip := newTestPhase()
	ip.importNames = map[string]string{importPath: "redis"}

	_, err := ip.applyCallRule(t.Context(), r, root)

	require.NoError(t, err)
	run := findFuncDeclInFile(t, root, "Run")
	stmt := run.Body.List[0].(*dst.ExprStmt)
	call, ok := stmt.X.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr after wrap, got %T", stmt.X)
	sel, ok := call.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", ident.Name, "injected code must keep the rule's alias")
	assert.Equal(t, "Wrap", sel.Sel.Name)
	assert.Equal(t, 2, countImportSpecs(root), "the rule's alias must be imported next to the file's import")
	assert.True(t, fileImportsAlias(root, "traced", importPath))
}

// callReceiverSource is a sample package for the {{ .CallReceiver }} tests.
// Logger stands in for a logger such as zap.Logger.
const callReceiverSource = `package sample

type Field struct{}

type Logger struct{}

func (l *Logger) With(fields ...Field) *Logger { return l }
func (l *Logger) Info(msg string, fields ...Field) {}
func (l *Logger) Sync() error { return nil }

func traceFields() []Field { return nil }
func flush(l *Logger) error { return l.Sync() }
func getLogger() *Logger { return &Logger{} }
func field(s string) Field { return Field{} }

type server struct{}

func (s *server) serve(log *Logger) {
	log.Info("serve")
}

type base struct{ *Logger }

func promoted(b base, value Logger) {
	b.Info("promoted")
	value.Info("addressable")
}

func handle(log *Logger, fields []Field) {
	log.Info("handle", field("a"), field("b"))
	log.Info("spread", fields...)
	log.Info("none")
	getLogger().Info("side effect")
	_ = log.Sync()
	defer log.Info("deferred", field("d"))
	go log.Info("go", fields...)
}
`

const callReceiverRebuild = "{{ .CallReceiver }}.With(traceFields()...).Info({{ .CallArguments }})"

func TestApplyCallRule_MethodCall_CallReceiverRebuildsCall(t *testing.T) {
	ip, root := setupMethodCallPhase(t, callReceiverSource)
	info := methodCallRule("*Logger", "Info", callReceiverRebuild)
	sync := methodCallRule("*Logger", "Sync", "flush({{ .CallReceiver }})")

	_, err := ip.applyCallRule(t.Context(), info, root)
	require.NoError(t, err)
	_, err = ip.applyCallRule(t.Context(), sync, root)
	require.NoError(t, err)

	out := renderFile(t, root)
	for _, want := range []string{
		// The receiver of the matched call, not the enclosing method's s.
		`log.With(traceFields()...).Info("serve")`,
		`log.With(traceFields()...).Info("handle", field("a"), field("b"))`,
		`log.With(traceFields()...).Info("spread", fields...)`,
		`log.With(traceFields()...).Info("none")`,
		`getLogger().With(traceFields()...).Info("side effect")`,
		`_ = flush(log)`,
		`defer log.With(traceFields()...).Info("deferred", field("d"))`,
		`go log.With(traceFields()...).Info("go", fields...)`,
		// The receiver as written, with no implicit & and the outer value of
		// a promoted method.
		`b.With(traceFields()...).Info("promoted")`,
		`value.With(traceFields()...).Info("addressable")`,
	} {
		assert.Contains(t, out, want)
	}
	requireTypeChecks(t, strings.Replace(out, "package sample", "package main", 1))
}

func TestApplyCallRule_FunctionCall_CallReceiverErrors(t *testing.T) {
	root := parseFile(t, `package main

import "net/http"

func Handler() {
	http.Get("url")
}
`)
	r := httpGetRule("traced({{ .CallReceiver }}).Get({{ .CallArguments }})")

	modified, err := newTestPhase().applyCallRule(t.Context(), r, root)

	require.Error(t, err)
	assert.False(t, modified)
	assert.Contains(t, err.Error(), "CallReceiver is only available for a call matched by method_call")
}

func TestApplyCallRule_MethodCall_CallReceiverRejectsUnsafeTemplates(t *testing.T) {
	tests := []struct {
		name    string
		replace string
		wantErr string
	}{
		{
			name:    "side effect receiver used twice",
			replace: "(func() { use({{ .CallReceiver }}); {{ .CallReceiver }}.Info({{ .CallArguments }}) })()",
			wantErr: "evaluates the receiver getLogger() 2 times",
		},
		{
			name:    "side effect receiver with the original call",
			replace: "(func() { use({{ .CallReceiver }}); {{ . }} })()",
			wantErr: "evaluates the receiver getLogger() 2 times",
		},
		{
			name:    "side effect receiver dropped",
			replace: "getLogger2().Info({{ .CallArguments }})",
			wantErr: "evaluates the receiver getLogger() 0 times",
		},
		{
			name:    "arguments before the receiver",
			replace: "infoArgs({{ .CallArguments }}, {{ .CallReceiver }})",
			wantErr: "evaluates the argument 1 (field(\"a\")) before the receiver getLogger()",
		},
		{
			name:    "side effect argument used twice",
			replace: "{{ .CallReceiver }}.Info({{ .CallArguments }}, {{ .CallArgument 1 }})",
			wantErr: "evaluates the argument 1 (field(\"a\")) 2 times",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ip, root := setupMethodCallPhase(t, `package sample

type Field struct{}
type Logger struct{}

func (l *Logger) Info(msg string, fields ...Field) {}

func getLogger() *Logger { return &Logger{} }
func field(s string) Field { return Field{} }

func run() {
	getLogger().Info("x", field("a"))
}
`)
			r := methodCallRule("*Logger", "Info", tt.replace)

			modified, err := ip.applyCallRule(t.Context(), r, root)

			require.Error(t, err)
			assert.False(t, modified)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestApplyCallRule_MethodCall_CallReceiverAllowsRepeatedPlainReceiver(t *testing.T) {
	ip, root := setupMethodCallPhase(t, `package sample

type Logger struct{}

func (l *Logger) Info(msg string) {}

func record(l *Logger) {}

func run(log *Logger) {
	log.Info("x")
}
`)
	r := methodCallRule("*Logger", "Info", "(func() { record({{ .CallReceiver }}); {{ . }} })()")

	_, err := ip.applyCallRule(t.Context(), r, root)
	require.NoError(t, err)

	out := renderFile(t, root)
	assert.Contains(t, out, "record(log)")
	assert.Contains(t, out, `log.Info("x")`)
}

func TestApplyCallRule_MethodCall_CallNestedInDeferredCallIsNotDeferred(t *testing.T) {
	ip, root := setupMethodCallPhase(t, `package sample

type Logger struct{}

func (l *Logger) Info(msg string) error { return nil }

func wrap(err error) {}

func run(log *Logger) {
	defer wrap(log.Info("x"))
}
`)
	// The function literal is allowed: log.Info is an argument of the defer
	// statement's call, not its call.
	r := methodCallRule("*Logger", "Info",
		"(func() error { return {{ .CallReceiver }}.Info({{ .CallArguments }}) })()")

	modified, err := ip.applyCallRule(t.Context(), r, root)

	require.NoError(t, err)
	assert.True(t, modified)
	assert.Contains(t, renderFile(t, root), `defer wrap((func() error { return log.Info("x") })())`)
}

func TestApplyCallRule_DeferOrGoCallReplacedWithNonCallErrors(t *testing.T) {
	const source = `package sample

type Logger struct{}

func (l *Logger) Info(msg string) error { return nil }

func run(log *Logger) {
	%s log.Info("x")
}
`
	for _, keyword := range []string{"defer", "go"} {
		t.Run(keyword, func(t *testing.T) {
			ip, root := setupMethodCallPhase(t, fmt.Sprintf(source, keyword))
			r := methodCallRule("*Logger", "Info", "{{ . }} != nil")

			modified, err := ip.applyCallRule(t.Context(), r, root)

			require.Error(t, err)
			assert.False(t, modified)
			assert.Contains(t, err.Error(), "the template output is a *dst.BinaryExpr, but the matched call "+
				"is the call of a defer or go statement, which must be replaced with a call expression")
		})
	}
}

func TestApplyCallRule_MethodCall_CallPartsKeepPositionsForLaterRules(t *testing.T) {
	const source = `package sample

type Logger struct{}

func (l *Logger) With(k string) *Logger { return l }
func (l *Logger) Info(msg string)        {}
func (l *Logger) Keep(other *Logger)     {}

func tracedWith(l *Logger) *Logger { return l }
func keep(l *Logger)               {}

func run(l *Logger) {
	l.With("k").Info("x")
	l.Keep(l.With("k"))
}
`
	info := methodCallRule("*Logger", "Info", "{{ .CallReceiver }}.Info({{ .CallArguments }})")
	keepRule := methodCallRule("*Logger", "Keep", "keep({{ .CallArgument 0 }})")
	with := methodCallRule("*Logger", "With", "tracedWith({{ . }})")
	orders := map[string][]*rule.InstCallRule{
		"call parts first": {info, keepRule, with},
		"call parts last":  {with, info, keepRule},
	}
	for name, rules := range orders {
		t.Run(name, func(t *testing.T) {
			ip, root := setupMethodCallPhase(t, source)

			for _, r := range rules {
				_, err := ip.applyCallRule(t.Context(), r, root)
				require.NoError(t, err)
			}

			out := renderFile(t, root)
			assert.Contains(t, out, `tracedWith(l.With("k")).Info("x")`)
			assert.Contains(t, out, `keep(tracedWith(l.With("k")))`)
		})
	}
}

func TestApplyCallRule_MethodCall_CallReceiverInDeferredFuncLit(t *testing.T) {
	const source = `package sample

type Logger struct{}

func (l *Logger) Info(msg string) {}

func run(log *Logger) {
	%s log.Info("x")
}
`
	const replace = "(func() { {{ .CallReceiver }}.Info({{ .CallArguments }}) })()"
	for _, keyword := range []string{"defer", "go"} {
		t.Run(keyword+" is rejected", func(t *testing.T) {
			ip, root := setupMethodCallPhase(t, fmt.Sprintf(source, keyword))
			r := methodCallRule("*Logger", "Info", replace)

			modified, err := ip.applyCallRule(t.Context(), r, root)

			require.Error(t, err)
			assert.False(t, modified)
			assert.Contains(t, err.Error(), "uses the receiver log inside a function literal, "+
				"but the matched call is the call of a defer or go statement")
			assert.Contains(t, err.Error(), "rule wrap_method cannot wrap the call at sample.go:8:")
		})
	}
	t.Run("plain statement is accepted", func(t *testing.T) {
		ip, root := setupMethodCallPhase(t, fmt.Sprintf(source, ""))
		r := methodCallRule("*Logger", "Info", replace)

		_, err := ip.applyCallRule(t.Context(), r, root)
		require.NoError(t, err)

		assert.Contains(t, renderFile(t, root), `log.Info("x")`)
	})
}

func TestApplyCallRule_NestedCalls(t *testing.T) {
	for _, tt := range []struct {
		name, replacement, want string
	}{
		{"whole call", "traced({{ . }})", `traced(strings.TrimSpace(traced(strings.TrimSpace(" x "))))`},
		{"call arguments", "traced({{ .CallArguments }})", `traced(traced(" x "))`},
		{"matching wrapper", "strings.TrimSpace({{ . }})", `strings.TrimSpace(strings.TrimSpace(strings.TrimSpace(strings.TrimSpace(" x "))))`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := parseFile(t, `package main
import "strings"
var value = strings.TrimSpace(strings.TrimSpace(" x "))
`)
			r := &rule.InstCallRule{
				InstBaseRule: rule.InstBaseRule{Name: "nested"},
				FunctionCall: "strings.TrimSpace",
				ImportPath:   "strings",
				FuncName:     "TrimSpace",
				Replace:      tt.replacement,
			}
			modified, err := newTestPhase().applyCallRule(t.Context(), r, root)
			require.NoError(t, err)
			require.True(t, modified)
			assert.Contains(t, renderFile(t, root), tt.want)
		})
	}
}

func TestApplyCallRule_NestedMethodReceivers(t *testing.T) {
	ip, root := setupMethodCallPhase(t, `package sample
type Builder struct{}
func (b Builder) Next() Builder { return b }
func run() { var b Builder; _ = b.Next().Next().Next() }
`)
	r := methodCallRule("Builder", "Next", "traced({{ . }})")
	modified, err := ip.applyCallRule(t.Context(), r, root)
	require.NoError(t, err)
	require.True(t, modified)
	assert.Contains(t, renderFile(t, root), `traced(traced(traced(b.Next()).Next()).Next())`)
	// Later rules must still resolve every original method through the clones.
	r.Replace = "second({{ . }})"
	_, err = ip.applyCallRule(t.Context(), r, root)
	require.NoError(t, err)
	assert.Contains(t, renderFile(t, root), `traced(second(traced(second(traced(second(b.Next())).Next())).Next()))`)
}

func TestApplyCallRule_NestedCallsRuntime(t *testing.T) {
	root := parseFile(t, `package main
import (
	"fmt"
	"strings"
)
var events []string
func input() string { events = append(events, "input"); return " x " }
func traced(s string) string { events = append(events, "trace"); return s }
func run() {
	defer strings.TrimSpace(strings.TrimSpace(input()))
	events = append(events, "body")
}
func main() {
	run()
	fmt.Println(events)
}
`)
	r := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "nested"},
		FunctionCall: "strings.TrimSpace",
		ImportPath:   "strings",
		FuncName:     "TrimSpace",
		Replace:      "strings.TrimSpace(traced({{ .CallArguments }}))",
	}
	modified, err := newTestPhase().applyCallRule(t.Context(), r, root)
	require.NoError(t, err)
	require.True(t, modified)
	path := filepath.Join(t.TempDir(), "main.go")
	require.NoError(t, os.WriteFile(path, []byte(renderFile(t, root)), 0o600))
	cmd := exec.CommandContext(t.Context(), "go", "run", path)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	// Both original calls are instrumented once; the input is evaluated once.
	// The arguments of a deferred call are evaluated before the body continues.
	assert.Equal(t, "[input trace trace body]\n", strings.ReplaceAll(string(output), "\r\n", "\n"))
}

func TestApplyCallRule_AppendArgsSpreadDoesNotMutateSpareCapacity(t *testing.T) {
	root := parseFile(t, `package main

import (
	"fmt"
	"sync"
)

func main() {
	opts := make([]any, 1, 4)
	opts[0] = "a"
	spare := opts[:cap(opts)]

	got := fmt.Sprint(opts...)
	fmt.Printf("got=%q spare=%v\n", got, spare)

	_ = append(opts, "b")
	fmt.Printf("after_append=%v\n", opts[:2])

	shared := make([]any, 1, 4)
	shared[0] = "x"
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			_ = fmt.Sprint(shared...)
		})
	}
	wg.Wait()
	fmt.Printf("shared_spare=%v\n", shared[:cap(shared)])
}
`)
	r := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "append_spread"},
		FunctionCall: "fmt.Sprint",
		ImportPath:   "fmt",
		FuncName:     "Sprint",
		AppendArgs:   []string{`"traced"`},
		VariadicType: "any",
	}

	modified, err := newTestPhase().applyCallRule(t.Context(), r, root)
	require.NoError(t, err)
	require.True(t, modified)

	path := filepath.Join(t.TempDir(), "main.go")
	require.NoError(t, os.WriteFile(path, []byte(renderFile(t, root)), 0o600))
	cmd := exec.CommandContext(t.Context(), "go", "run", "-race", path)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	want := "got=\"atraced\" spare=[a <nil> <nil> <nil>]\nafter_append=[a b]\nshared_spare=[x <nil> <nil> <nil>]\n"
	assert.Equal(t, want, strings.ReplaceAll(string(output), "\r\n", "\n"))
}

func TestApplyIgnoredCallSites_SucceedsWithoutResolvingExistingImports(t *testing.T) {
	const missing = "go.opentelemetry.io/otelc/tool/internal/instrument/doesnotexist"
	root := parseFile(t, `package main

import "`+missing+`"

func Run() {
	//otelc:ignore
	println("ignored")
}
`)

	changed, err := newTestPhase().applyIgnoredCallSites(root)

	require.NoError(t, err)
	assert.True(t, changed)
	src := renderFile(t, root)
	assert.Contains(t, src, "otelc_SuppressHooks()")
	assert.NotContains(t, src, `"runtime"`)
}

func TestApplyCallRule_UnrelatedFileAliasesAndTargetNamesExcluded(t *testing.T) {
	t.Run("unused rule alias ignored despite matching import or local in file", func(t *testing.T) {
		root := parseFile(t, `package main

import (
	"net/http"
	traced "strings"
)

func helper() string {
	local := traced.TrimSpace("a")
	return local
}

func run() {
	_, _ = http.Get("url")
}
`)
		r := httpGetRule(`wrapper({{ . }})`)
		r.Imports = map[string]string{"traced": "fmt"}

		modified, err := newTestPhase().applyCallRule(t.Context(), r, root)

		require.NoError(t, err)
		require.True(t, modified)
		assert.Equal(t, 2, countImportSpecs(root))
	})

	t.Run("enclosing FuncArgument naming rule alias does not trigger conflict or import", func(t *testing.T) {
		root := parseFile(t, `package main

import "net/http"

type sink struct{}

func (sink) Wrap(v any) any { return v }

func Run(traced sink) {
	_, _ = http.Get("url")
}
`)
		r := httpGetRule(`{{ .FuncArgument 0 }}.Wrap({{ . }})`)
		r.Imports = map[string]string{"traced": "fmt"}

		modified, err := newTestPhase().applyCallRule(t.Context(), r, root)

		require.NoError(t, err)
		require.True(t, modified)
		assert.Equal(t, 1, countImportSpecs(root))
		assert.Contains(t, renderFile(t, root), `traced.Wrap(http.Get("url"))`)
	})

	t.Run("append_args variadic_type alias skipped when no ellipsis call matches", func(t *testing.T) {
		root := parseFile(t, `package main

import "net/http"

func run() {
	_, _ = http.Get("url")
}
`)
		r := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    "append_plain",
				Imports: map[string]string{"traced": "fmt"},
			},
			FunctionCall: "net/http.Get",
			ImportPath:   "net/http",
			FuncName:     "Get",
			AppendArgs:   []string{"extra"},
			VariadicType: "traced.Stringer",
		}

		modified, err := newTestPhase().applyCallRule(t.Context(), r, root)

		require.NoError(t, err)
		require.True(t, modified)
		assert.Equal(t, 1, countImportSpecs(root))
	})

	t.Run("append_args variadic_type alias shadow does not block non-ellipsis call", func(t *testing.T) {
		root := parseFile(t, `package main

import "net/http"

func run(traced string) {
	_, _ = http.Get("url")
}
`)
		r := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    "append_plain_shadow",
				Imports: map[string]string{"traced": "fmt"},
			},
			FunctionCall: "net/http.Get",
			ImportPath:   "net/http",
			FuncName:     "Get",
			AppendArgs:   []string{"extra"},
			VariadicType: "traced.Stringer",
		}

		modified, err := newTestPhase().applyCallRule(t.Context(), r, root)

		require.NoError(t, err)
		require.True(t, modified)
		assert.Equal(t, 1, countImportSpecs(root))
	})

	t.Run("append_args variadic_type alias shadow blocks ellipsis call", func(t *testing.T) {
		root := parseFile(t, `package main

import "fmt"

func run(traced string) {
	slice := []any{"hello"}
	fmt.Println(slice...)
}
`)
		r := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    "append_ellipsis_shadow",
				Imports: map[string]string{"traced": "example.com/traced"},
			},
			FunctionCall: "fmt.Println",
			ImportPath:   "fmt",
			FuncName:     "Println",
			AppendArgs:   []string{"extra"},
			VariadicType: "traced.Stringer",
		}

		_, err := newTestPhase().applyCallRule(t.Context(), r, root)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "rule import alias conflict")
	})

	t.Run("append_args alias skipped when replace drops appended argument", func(t *testing.T) {
		root := parseFile(t, `package main

import (
	"net/http"
	"strings"
)

func run() {
	_, _ = http.Get("url")
	_ = strings.Clone("x")
}
`)
		r := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    "append_then_drop",
				Imports: map[string]string{"extra": "io"},
			},
			FunctionCall: "net/http.Get",
			ImportPath:   "net/http",
			FuncName:     "Get",
			AppendArgs:   []string{"extra.EOF"},
			Replace:      `strings.Clone({{ .CallArgument 0 }})`,
		}

		modified, err := newTestPhase().applyCallRule(t.Context(), r, root)

		require.NoError(t, err)
		require.True(t, modified)
		assert.Equal(t, 2, countImportSpecs(root))
		assert.Contains(t, renderFile(t, root), `strings.Clone("url")`)
	})

	t.Run("append_args alias kept when replace preserves call or appended argument", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			replace string
		}{
			{name: "full call", replace: `wrapper({{ . }})`},
			{name: "call arguments", replace: `wrapper({{ .CallArguments }})`},
			{name: "appended arg by index", replace: `wrapper({{ .CallArgument 1 }})`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := parseFile(t, `package main

import "net/http"

func wrapper(...any) (*http.Response, error) { return nil, nil }

func run() {
	_, _ = http.Get("url")
}
`)
				r := &rule.InstCallRule{
					InstBaseRule: rule.InstBaseRule{
						Name:    "append_then_keep",
						Imports: map[string]string{"extra": "io"},
					},
					FunctionCall: "net/http.Get",
					ImportPath:   "net/http",
					FuncName:     "Get",
					AppendArgs:   []string{"extra.EOF"},
					Replace:      tc.replace,
				}

				modified, err := newTestPhase().applyCallRule(t.Context(), r, root)

				require.NoError(t, err)
				require.True(t, modified)
				assert.Equal(t, 2, countImportSpecs(root))
				assert.Contains(t, renderFile(t, root), "extra.EOF")
			})
		}
	})

	t.Run("nested append_args alias dropped when outer replace drops inner call", func(t *testing.T) {
		root := parseFile(t, `package main

import (
	"fmt"
	"strings"
)

func run() {
	_ = fmt.Sprint("keep", fmt.Sprint("inner"))
	_ = strings.Clone("x")
}
`)
		r := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    "nested_outer_drops_inner",
				Imports: map[string]string{"extra": "io"},
			},
			FunctionCall: "fmt.Sprint",
			ImportPath:   "fmt",
			FuncName:     "Sprint",
			AppendArgs:   []string{"extra.EOF"},
			Replace:      `{{- if eq .CallArgumentCount 2 -}}({{ .CallArgument 0 }}){{- else -}}strings.Clone({{ .CallArgument 0 }}){{- end -}}`,
		}

		modified, err := newTestPhase().applyCallRule(t.Context(), r, root)

		require.NoError(t, err)
		require.True(t, modified)
		assert.Equal(t, 2, countImportSpecs(root))
		rendered := renderFile(t, root)
		assert.Contains(t, rendered, `strings.Clone("keep")`)
		assert.NotContains(t, rendered, "extra.")
	})

	t.Run("collectAndPruneCallAliases drops child replacement aliases omitted by outer replace", func(t *testing.T) {
		keptArg := &dst.BasicLit{Value: `"keep"`}
		droppedChild := &dst.CallExpr{Fun: dst.NewIdent("innerWrap")}
		outerCall := &dst.CallExpr{
			Fun:  dst.NewIdent("outer"),
			Args: []dst.Expr{keptArg, droppedChild},
		}
		subtreeAliases := map[dst.Node]map[string]bool{
			droppedChild: {"extra": true},
		}

		surviving := collectAndPruneCallAliases(
			subtreeAliases,
			outerCall,
			compiledCallExpr{
				usedAliases: map[string]bool{"outerAlias": true},
				keptArgs:    map[int]bool{0: true},
			},
		)

		assert.Equal(t, map[string]bool{"outerAlias": true}, surviving)
		assert.Empty(t, subtreeAliases)
	})

	t.Run("nested inner alias preserved when outer replace keeps inner call", func(t *testing.T) {
		root := parseFile(t, `package main

import (
	"fmt"
	"strings"
)

func keep(v ...any) string { return "" }

func run() {
	_ = fmt.Sprint("drop", fmt.Sprint("inner"))
	_ = strings.Clone("x")
}
`)
		r := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    "nested_outer_keeps_inner",
				Imports: map[string]string{"extra": "io"},
			},
			FunctionCall: "fmt.Sprint",
			ImportPath:   "fmt",
			FuncName:     "Sprint",
			AppendArgs:   []string{"extra.EOF"},
			Replace:      `{{- if eq .CallArgumentCount 2 -}}extra.Wrap({{ . }}){{- else -}}keep({{ .CallArgument 1 }}){{- end -}}`,
		}

		modified, err := newTestPhase().applyCallRule(t.Context(), r, root)

		require.NoError(t, err)
		require.True(t, modified)
		assert.Equal(t, 3, countImportSpecs(root))
		rendered := renderFile(t, root)
		assert.Contains(t, rendered, "extra.Wrap")
		assert.Contains(t, rendered, "extra.EOF")
		assert.Contains(t, rendered, `"io"`)
	})
}

// dotImportCloneRule models a function_call rule matching an unqualified
// call reachable only through a dot import.
func dotImportCloneRule(replace string) *rule.InstCallRule {
	return &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "clone_to_string"},
		FunctionCall: "strings.Clone",
		ImportPath:   "strings",
		FuncName:     "Clone",
		Replace:      replace,
	}
}

func TestApplyCallRule_DotImportReplaceDroppingCallBlanksTheImport(t *testing.T) {
	root := parseFile(t, `package main

import . "strings"

func main() {
	_ = Clone("x")
}
`)

	// A template that keeps only the call's own argument, discarding the
	// matched call (and its "Clone" identifier) entirely.
	modified, err := newTestPhase().applyCallRule(t.Context(), dotImportCloneRule(`string({{ .CallArgument 0 }})`), root)

	require.NoError(t, err)
	assert.True(t, modified)
	out := renderFile(t, root)
	assert.Contains(t, out, `import _ "strings"`)
	assert.NotContains(t, out, "Clone")
}

func TestApplyCallRule_DotImportReplaceDroppingCallBlanksTheImportDespiteASelectorOfTheSameName(t *testing.T) {
	root := parseFile(t, `package main

import . "strings"

type builder struct{}

func (builder) Clone() builder { return builder{} }

func main() {
	_ = Clone("x")
	var b builder
	_ = b.Clone()
}
`)

	// b.Clone() is a method selector on the local builder type, not a use
	// of the dot-imported strings.Clone, so it must not keep the import
	// dotted.
	modified, err := newTestPhase().applyCallRule(t.Context(), dotImportCloneRule(`string({{ .CallArgument 0 }})`), root)

	require.NoError(t, err)
	assert.True(t, modified)
	out := renderFile(t, root)
	assert.Contains(t, out, `import _ "strings"`)
}

func TestApplyCallRule_DotImportReplaceDroppingCallKeepsImportWhenNameIsUsedAsAValue(t *testing.T) {
	root := parseFile(t, `package main

import . "strings"

var fn = Clone

func main() {
	_ = Clone("x")
}
`)

	// Clone is used as a bare value (not a call) in the package-level var,
	// which the rule never touches, so the dot import is still needed even
	// after the matched call is replaced away.
	modified, err := newTestPhase().applyCallRule(t.Context(), dotImportCloneRule(`string({{ .CallArgument 0 }})`), root)

	require.NoError(t, err)
	assert.True(t, modified)
	out := renderFile(t, root)
	assert.Contains(t, out, `import . "strings"`)
	assert.Contains(t, out, "var fn = Clone")
}

func TestApplyCallRule_DotImportReplaceDroppingCallKeepsImportWhenASiblingSymbolSurvives(t *testing.T) {
	root := parseFile(t, `package main

import . "strings"

func main() {
	_ = Clone("x")
	_ = ToUpper("y")
}
`)

	// Same dropping template as the blanking test above, but another
	// function from the same dot-imported package, ToUpper, is still
	// called unqualified elsewhere in the file. Blanking the import here
	// would break that other call.
	modified, err := newTestPhase().applyCallRule(t.Context(), dotImportCloneRule(`string({{ .CallArgument 0 }})`), root)

	require.NoError(t, err)
	assert.True(t, modified)
	out := renderFile(t, root)
	assert.Contains(t, out, `import . "strings"`)
	assert.Contains(t, out, "ToUpper")
}

func TestApplyCallRule_DotImportReplaceDroppingCallBlanksTheImportDespiteAnUnrelatedQualifiedCall(t *testing.T) {
	root := parseFile(t, `package main

import (
	Fmt "fmt"
	. "strings"
)

func main() {
	Fmt.Println(Clone("x"))
}
`)

	// Dropping the matched call leaves Fmt.Println as the file's only other
	// call. The resolver leaves a package qualifier with a nil Obj just
	// like an unresolved dot-imported name, and the alias here is exported,
	// so it must be excluded by name (as a key of importAliases) rather
	// than merely by case, or it is mistaken for a surviving reference to
	// the dot-imported package.
	modified, err := newTestPhase().applyCallRule(t.Context(), dotImportCloneRule(`string({{ .CallArgument 0 }})`), root)

	require.NoError(t, err)
	assert.True(t, modified)
	out := renderFile(t, root)
	assert.Contains(t, out, `_ "strings"`)
	assert.NotContains(t, out, `. "strings"`)
}

func TestApplyCallRule_DotImportReplaceKeepingCallLeavesTheImportDotted(t *testing.T) {
	root := parseFile(t, `package main

import . "strings"

func main() {
	_ = Clone("x")
}
`)

	// A template that wraps the original call, so "Clone" still appears in
	// the output and the dot import is still genuinely needed.
	modified, err := newTestPhase().applyCallRule(t.Context(), dotImportCloneRule(`traced.Wrap({{ . }})`), root)

	require.NoError(t, err)
	assert.True(t, modified)
	out := renderFile(t, root)
	assert.Contains(t, out, `import . "strings"`)
	assert.Contains(t, out, "Clone")
}

const callsInIgnoredFuncSource = `package main

import "net/http"

//otelc:ignore
func ignored() {
	http.Get("direct")
	func() {
		http.Get("literal")
	}()
	go func() {
		http.Get("goroutine")
	}()
}

func kept() {
	//otelc:ignore
	http.Get("statement")
	http.Get("kept")
}
`

func TestApplyCallRule_ReplaceSkipsCallsInIgnoredFunction(t *testing.T) {
	root := parseFile(t, callsInIgnoredFuncSource)

	modified, err := newTestPhase().applyCallRule(t.Context(), httpGetRule("traced({{ . }})"), root)

	require.NoError(t, err)
	assert.True(t, modified)
	src := renderFile(t, root)
	for _, url := range []string{"direct", "literal", "goroutine", "statement"} {
		assert.Contains(t, src, `http.Get("`+url+`")`)
		assert.NotContains(t, src, `traced(http.Get("`+url+`"))`)
	}
	assert.Contains(t, src, `traced(http.Get("kept"))`)
}

func TestApplyCallRule_AppendArgsSkipsCallsInIgnoredFunction(t *testing.T) {
	root := parseFile(t, callsInIgnoredFuncSource)
	r := httpGetRule("")
	r.AppendArgs = []string{"extra"}

	modified, err := newTestPhase().applyCallRule(t.Context(), r, root)

	require.NoError(t, err)
	assert.True(t, modified)
	src := renderFile(t, root)
	for _, url := range []string{"direct", "literal", "goroutine", "statement"} {
		assert.Contains(t, src, `http.Get("`+url+`")`)
	}
	assert.Contains(t, src, `http.Get("kept", extra)`)
}

func TestApplyCallRule_AllCallsInIgnoredFunctionAddsNoImport(t *testing.T) {
	const source = `package main

import "net/http"

//otelc:ignore
func ignored() {
	http.Get("direct")
}
`
	replace := httpGetRule("fmt.Sprint({{ . }})")
	appendArgs := httpGetRule("")
	appendArgs.AppendArgs = []string{"fmt.Sprint()"}
	for name, r := range map[string]*rule.InstCallRule{"replace": replace, "append_args": appendArgs} {
		t.Run(name, func(t *testing.T) {
			r.Imports = map[string]string{"fmt": "fmt"}
			root := parseFile(t, source)

			ip := newTestPhase()
			modified, err := ip.applyCallRule(t.Context(), r, root)

			require.NoError(t, err)
			assert.False(t, modified)
			assert.Equal(t, 1, countImportSpecs(root), "the rule's import must not be added")
			assert.Equal(t, renderFile(t, parseFile(t, source)), renderFile(t, root))
			assert.Equal(t, 1, ip.ignoredMatches)
		})
	}
}

func TestApplyCallRule_WhereOneOfMethodCallWithCallMethodName(t *testing.T) {
	const source = `package sample

type Field struct{}
type Logger struct{}

func (l *Logger) With(fields ...Field) *Logger     { return l }
func (l *Logger) Debug(msg string, fields ...Field) {}
func (l *Logger) Info(msg string, fields ...Field)  {}
func (l *Logger) Warn(msg string, fields ...Field)  {}
func (l *Logger) Sync() error                       { return nil }

func traceFields() []Field { return nil }
func getLogger() *Logger   { return &Logger{} }
func field(s string) Field { return Field{} }

type base struct{ *Logger }

func handle(log *Logger, b base, fields []Field) {
	log.Debug("d", field("a"))
	getLogger().Info("i", fields...)
	b.Warn("w")
	defer log.Info("deferred")
	go log.Warn("async", fields...)
	_ = log.Sync()
}
`
	doc, err := rule.ParseFile([]byte(`wrap_logger_methods:
  target: main
  where:
    one-of:
      - method_call: ` + testMethodCallPkgPath + `.*Logger.Debug
      - method_call: ` + testMethodCallPkgPath + `.*Logger.Info
      - method_call: ` + testMethodCallPkgPath + `.*Logger.Warn
  do:
    - wrap_call:
        replace: "{{ .CallReceiver }}.With(traceFields()...).{{ .CallMethodName }}({{ .CallArguments }})"
`))
	require.NoError(t, err)
	rules, err := doc.Rules()
	require.NoError(t, err)
	require.Len(t, rules, 3)

	ip, root := setupMethodCallPhase(t, source)
	for _, r := range rules {
		callRule, ok := r.(*rule.InstCallRule)
		require.True(t, ok)
		_, applyErr := ip.applyCallRule(t.Context(), callRule, root)
		require.NoError(t, applyErr)
	}

	out := renderFile(t, root)
	for _, want := range []string{
		`log.With(traceFields()...).Debug("d", field("a"))`,
		`getLogger().With(traceFields()...).Info("i", fields...)`,
		`b.With(traceFields()...).Warn("w")`,
		`defer log.With(traceFields()...).Info("deferred")`,
		`go log.With(traceFields()...).Warn("async", fields...)`,
		`_ = log.Sync()`,
	} {
		assert.Contains(t, out, want)
	}
	requireTypeChecks(t, strings.Replace(out, "package sample", "package main", 1))
}

func TestApplyCallRule_WhereOneOfFunctionCallWithCallFuncName(t *testing.T) {
	root := parseFile(t, `package main

import "net/http"

func main() {
	_, _ = http.Get("https://example.com/a")
	_, _ = http.Head("https://example.com/b")
	_, _ = http.Post("https://example.com/c", "text/plain", nil)
}
`)
	doc, err := rule.ParseFile([]byte(`wrap_http_reads:
  target: main
  where:
    one-of:
      - function_call: net/http.Get
      - function_call: net/http.Head
  do:
    - wrap_call:
        replace: "wrapped{{ .CallFuncName }}({{ .CallArguments }})"
`))
	require.NoError(t, err)
	rules, err := doc.Rules()
	require.NoError(t, err)
	require.Len(t, rules, 2)

	ip := newTestPhase()
	for _, r := range rules {
		callRule, ok := r.(*rule.InstCallRule)
		require.True(t, ok)
		_, applyErr := ip.applyCallRule(t.Context(), callRule, root)
		require.NoError(t, applyErr)
	}

	out := renderFile(t, root)
	assert.Contains(t, out, `wrappedGet("https://example.com/a")`)
	assert.Contains(t, out, `wrappedHead("https://example.com/b")`)
	assert.Contains(t, out, `http.Post("https://example.com/c", "text/plain", nil)`)
}
