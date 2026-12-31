// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"fmt"
	"go/token"
	"strings"
	"testing"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/rule"
)

// makeLitFile builds a minimal *dst.File whose single function returns the
// given composite literal.
func makeLitFile(lit *dst.CompositeLit) *dst.File {
	return &dst.File{
		Name: &dst.Ident{Name: "main"},
		Decls: []dst.Decl{
			&dst.FuncDecl{
				Name: &dst.Ident{Name: "f"},
				Type: &dst.FuncType{Params: &dst.FieldList{}},
				Body: &dst.BlockStmt{
					List: []dst.Stmt{
						&dst.ReturnStmt{Results: []dst.Expr{lit}},
					},
				},
			},
		},
	}
}

func transportLit(elts ...dst.Expr) *dst.CompositeLit {
	return &dst.CompositeLit{
		Type: &dst.SelectorExpr{
			X:   &dst.Ident{Name: "http", Path: "net/http"},
			Sel: &dst.Ident{Name: "Transport"},
		},
		Elts: elts,
	}
}

func keyed(name, value string) *dst.KeyValueExpr {
	return &dst.KeyValueExpr{
		Key:   &dst.Ident{Name: name},
		Value: &dst.Ident{Name: value},
	}
}

func transportRule(fields ...*rule.InstLitField) *rule.InstLitRule {
	return &rule.InstLitRule{
		InstBaseRule:  rule.InstBaseRule{Name: "mark_internal"},
		StructLiteral: "net/http.Transport",
		ImportPath:    "net/http",
		TypeName:      "Transport",
		Field:         fields,
	}
}

// litKeys returns the literal's keyed elements as name/value pairs, so tests
// can assert on both content and order.
func litKeys(t *testing.T, lit *dst.CompositeLit) [][2]string {
	t.Helper()
	pairs := make([][2]string, 0, len(lit.Elts))
	for _, elt := range lit.Elts {
		kv, ok := elt.(*dst.KeyValueExpr)
		require.True(t, ok, "element is not keyed")
		key, ok := kv.Key.(*dst.Ident)
		require.True(t, ok, "key is not an identifier")
		pairs = append(pairs, [2]string{key.Name, exprString(t, kv.Value)})
	}
	return pairs
}

func exprString(t *testing.T, expr dst.Expr) string {
	t.Helper()
	switch e := expr.(type) {
	case *dst.Ident:
		return e.Name
	case *dst.BasicLit:
		return e.Value
	default:
		t.Fatalf("unexpected expression type %T", expr)
		return ""
	}
}

// --- walkLiteralsWithEnclosingFunc tests ---

// requireModified takes an apply function's results and requires that it
// changed the file without error.
func requireModified(t *testing.T) func(bool, error) {
	t.Helper()
	return func(modified bool, err error) {
		t.Helper()
		require.NoError(t, err)
		require.True(t, modified, "the rule should have changed the file")
	}
}

// requireUnmodified takes an apply function's results and requires that it
// left the file unchanged without error.
func requireUnmodified(t *testing.T) func(bool, error) {
	t.Helper()
	return func(modified bool, err error) {
		t.Helper()
		require.NoError(t, err)
		require.False(t, modified, "the rule should have left the file unchanged")
	}
}

func TestWalkLiteralsWithEnclosingFunc_TracksEnclosingFunc(t *testing.T) {
	root := parseFile(t, `package main

type T struct{}

var v1 = T{}

func A() {
	_ = T{}
	_ = T{}
}

func B() {
	_ = T{}
}
`)

	var enclosingNames []string
	walkLiteralsWithEnclosingFunc(root, func(_ *dst.CompositeLit, enclosing litEnclosure) bool {
		name := "<none>"
		if enclosing.funcDecl != nil {
			name = enclosing.funcDecl.Name.Name
		}
		enclosingNames = append(enclosingNames, name)
		return true
	})

	assert.Equal(t, []string{"<none>", "A", "A", "B"}, enclosingNames)
}

func TestWalkLiteralsWithEnclosingFunc_StopsOnFirstDecline(t *testing.T) {
	root := parseFile(t, `package main

type T struct{}

var v1 = T{}

func A() {
	_ = T{}
	_ = T{}
}

func B() {
	_ = T{}
}
`)

	visited := 0
	walkLiteralsWithEnclosingFunc(root, func(_ *dst.CompositeLit, _ litEnclosure) bool {
		visited++
		return false
	})

	assert.Equal(t, 1, visited, "must stop visiting literals in the same and later decls once fn returns false")
}

// --- MatchesLitRule tests ---

func TestMatchesLitRule(t *testing.T) {
	r := transportRule(&rule.InstLitField{Name: "Internal", Value: "true"})

	tests := []struct {
		name    string
		lit     *dst.CompositeLit
		aliases map[string]string
		want    bool
	}{
		{
			name: "qualified literal with resolved path",
			lit:  transportLit(),
			want: true,
		},
		{
			name: "qualified literal resolved through import alias",
			lit: &dst.CompositeLit{Type: &dst.SelectorExpr{
				X:   &dst.Ident{Name: "nethttp"},
				Sel: &dst.Ident{Name: "Transport"},
			}},
			aliases: map[string]string{"nethttp": "net/http"},
			want:    true,
		},
		{
			name: "alias resolving to a different package",
			lit: &dst.CompositeLit{Type: &dst.SelectorExpr{
				X:   &dst.Ident{Name: "http"},
				Sel: &dst.Ident{Name: "Transport"},
			}},
			aliases: map[string]string{"http": "example.com/http"},
			want:    false,
		},
		{
			name: "unresolvable alias",
			lit: &dst.CompositeLit{Type: &dst.SelectorExpr{
				X:   &dst.Ident{Name: "unknown"},
				Sel: &dst.Ident{Name: "Transport"},
			}},
			want: false,
		},
		{
			name: "same package name, different type",
			lit: &dst.CompositeLit{Type: &dst.SelectorExpr{
				X:   &dst.Ident{Name: "http", Path: "net/http"},
				Sel: &dst.Ident{Name: "Server"},
			}},
			want: false,
		},
		{
			name: "unqualified literal is not matched",
			lit:  &dst.CompositeLit{Type: &dst.Ident{Name: "Transport"}},
			want: false,
		},
		{
			name: "elided type is not matched",
			lit:  &dst.CompositeLit{},
			want: false,
		},
		{
			name: "chained selector qualifier is not matched",
			lit: &dst.CompositeLit{Type: &dst.SelectorExpr{
				X: &dst.SelectorExpr{
					X:   &dst.Ident{Name: "outer"},
					Sel: &dst.Ident{Name: "http"},
				},
				Sel: &dst.Ident{Name: "Transport"},
			}},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			aliases := tt.aliases
			if aliases == nil {
				aliases = map[string]string{}
			}
			assert.Equal(t, tt.want, MatchesLitRule(tt.lit, r, aliases))
		})
	}
}

// --- applyLitRule tests ---

func TestApplyLitRule_SetsFieldOnEmptyLiteral(t *testing.T) {
	lit := transportLit()
	file := makeLitFile(lit)
	r := transportRule(&rule.InstLitField{Name: "Internal", Value: "true"})

	ip := newTestPhase()
	requireModified(t)(ip.applyLitRule(t.Context(), r, file))

	assert.Equal(t, [][2]string{{"Internal", "true"}}, litKeys(t, lit))
}

func TestApplyLitRule_PreservesExistingElements(t *testing.T) {
	lit := transportLit(keyed("MaxIdleConns", "100"))
	file := makeLitFile(lit)
	r := transportRule(&rule.InstLitField{Name: "Internal", Value: "true"})

	ip := newTestPhase()
	requireModified(t)(ip.applyLitRule(t.Context(), r, file))

	// The new field is prepended; the literal's own element is untouched.
	assert.Equal(t, [][2]string{{"Internal", "true"}, {"MaxIdleConns", "100"}}, litKeys(t, lit))
}

func TestApplyLitRule_OverridesExistingFieldInPlace(t *testing.T) {
	lit := transportLit(keyed("MaxIdleConns", "100"), keyed("Internal", "false"))
	file := makeLitFile(lit)
	r := transportRule(&rule.InstLitField{Name: "Internal", Value: "true"})

	ip := newTestPhase()
	requireModified(t)(ip.applyLitRule(t.Context(), r, file))

	// Overriding keeps the field where it was rather than moving it to the front.
	assert.Equal(t, [][2]string{{"MaxIdleConns", "100"}, {"Internal", "true"}}, litKeys(t, lit))
}

func TestApplyLitRule_SetsMultipleFields(t *testing.T) {
	lit := transportLit()
	file := makeLitFile(lit)
	r := transportRule(
		&rule.InstLitField{Name: "Internal", Value: "true"},
		&rule.InstLitField{Name: "MaxIdleConns", Value: "50"},
	)

	ip := newTestPhase()
	requireModified(t)(ip.applyLitRule(t.Context(), r, file))

	assert.Equal(t, [][2]string{{"Internal", "true"}, {"MaxIdleConns", "50"}}, litKeys(t, lit))
}

func TestApplyLitRule_SkipsPositionalLiteral(t *testing.T) {
	// A literal mixing keyed and positional elements is invalid Go, so a
	// positional literal must be left exactly as written.
	lit := transportLit(&dst.BasicLit{Kind: token.INT, Value: "1"})
	file := makeLitFile(lit)
	r := transportRule(&rule.InstLitField{Name: "Internal", Value: "true"})

	ip := newTestPhase()
	requireUnmodified(t)(ip.applyLitRule(t.Context(), r, file))

	require.Len(t, lit.Elts, 1)
	assert.IsType(t, &dst.BasicLit{}, lit.Elts[0])
}

func TestApplyLitRule_NoMatchIsNoOp(t *testing.T) {
	lit := &dst.CompositeLit{
		Type: &dst.SelectorExpr{
			X:   &dst.Ident{Name: "http", Path: "net/http"},
			Sel: &dst.Ident{Name: "Server"},
		},
	}
	file := makeLitFile(lit)
	r := transportRule(&rule.InstLitField{Name: "Internal", Value: "true"})

	ip := newTestPhase()
	requireUnmodified(t)(ip.applyLitRule(t.Context(), r, file))

	assert.Empty(t, lit.Elts)
}

// --- per-field wrap tests ---

// wrapExprString renders a wrapped value, which is a call expression rather
// than the bare identifiers exprString handles.
func wrapExprString(t *testing.T, expr dst.Expr) string {
	t.Helper()
	call, ok := expr.(*dst.CallExpr)
	require.True(t, ok, "expected a call expression, got %T", expr)
	fun, ok := call.Fun.(*dst.Ident)
	require.True(t, ok, "expected a plain function identifier, got %T", call.Fun)
	require.Len(t, call.Args, 1)
	return fun.Name + "(" + exprString(t, call.Args[0]) + ")"
}

func TestApplyLitRule_WrapsExistingFieldValue(t *testing.T) {
	lit := transportLit(keyed("Proxy", "myProxy"))
	file := makeLitFile(lit)
	r := transportRule(&rule.InstLitField{Name: "Proxy", Wrap: "wrapProxy({{ . }})"})

	ip := newTestPhase()
	requireModified(t)(ip.applyLitRule(t.Context(), r, file))

	require.Len(t, lit.Elts, 1)
	kv, ok := lit.Elts[0].(*dst.KeyValueExpr)
	require.True(t, ok)
	assert.Equal(t, "wrapProxy(myProxy)", wrapExprString(t, kv.Value))
}

func TestApplyLitRule_WrapOnlySkipsAbsentField(t *testing.T) {
	// wrap has nothing to substitute when the literal omits the field, so the
	// literal is left alone rather than wrapping an invented value.
	lit := transportLit()
	file := makeLitFile(lit)
	r := transportRule(&rule.InstLitField{Name: "Proxy", Wrap: "wrapProxy({{ . }})"})

	ip := newTestPhase()
	requireUnmodified(t)(ip.applyLitRule(t.Context(), r, file))

	assert.Empty(t, lit.Elts)
}

func TestApplyLitRule_ValueFillsAbsentFieldAlongsideWrap(t *testing.T) {
	lit := transportLit()
	file := makeLitFile(lit)
	r := transportRule(&rule.InstLitField{
		Name:  "Proxy",
		Wrap:  "wrapProxy({{ . }})",
		Value: "defaultProxy",
	})

	ip := newTestPhase()
	requireModified(t)(ip.applyLitRule(t.Context(), r, file))

	assert.Equal(t, [][2]string{{"Proxy", "defaultProxy"}}, litKeys(t, lit))
}

func TestApplyLitRule_WrapTakesPrecedenceOverValueWhenPresent(t *testing.T) {
	lit := transportLit(keyed("Proxy", "myProxy"))
	file := makeLitFile(lit)
	r := transportRule(&rule.InstLitField{
		Name:  "Proxy",
		Wrap:  "wrapProxy({{ . }})",
		Value: "defaultProxy",
	})

	ip := newTestPhase()
	requireModified(t)(ip.applyLitRule(t.Context(), r, file))

	require.Len(t, lit.Elts, 1)
	kv, ok := lit.Elts[0].(*dst.KeyValueExpr)
	require.True(t, ok)
	assert.Equal(t, "wrapProxy(myProxy)", wrapExprString(t, kv.Value))
}

// A literal of the rule's own type can sit inside the value another matched
// literal wraps. Both must come out instrumented, and the nested one must stay
// attached to the file rather than being replaced by an untouched copy.
func TestApplyLitRule_WrapInstrumentsNestedMatchedLiteral(t *testing.T) {
	inner := transportLit(keyed("MaxIdleConns", "100"))
	outer := transportLit(&dst.KeyValueExpr{
		Key:   &dst.Ident{Name: "Proxy"},
		Value: &dst.CallExpr{Fun: &dst.Ident{Name: "identity"}, Args: []dst.Expr{inner}},
	})
	file := makeLitFile(outer)
	r := transportRule(
		&rule.InstLitField{Name: "Proxy", Wrap: "wrapProxy({{ . }})"},
		&rule.InstLitField{Name: "Internal", Value: "true"},
	)

	ip := newTestPhase()
	requireModified(t)(ip.applyLitRule(t.Context(), r, file))

	// Read the literals back out of the file, not through the nodes handed in,
	// so a nested literal detached from the tree cannot pass this test.
	var inTree []*dst.CompositeLit
	dst.Inspect(file, func(node dst.Node) bool {
		if lit, ok := node.(*dst.CompositeLit); ok {
			inTree = append(inTree, lit)
		}
		return true
	})
	require.Len(t, inTree, 2)

	assert.Equal(t, []string{"Internal", "Proxy"}, keyNames(t, inTree[0]))
	assert.Equal(t, [][2]string{{"Internal", "true"}, {"MaxIdleConns", "100"}}, litKeys(t, inTree[1]))

	// The nested literal reached through the wrapped value is the same node, so
	// wrapping did not leave a stale copy behind.
	outerProxy := findKeyedElement(inTree[0], "Proxy")
	require.NotNil(t, outerProxy)
	wrapCall, ok := outerProxy.Value.(*dst.CallExpr)
	require.True(t, ok, "expected Proxy to be wrapped, got %T", outerProxy.Value)
	assert.Equal(t, "wrapProxy", wrapCall.Fun.(*dst.Ident).Name)
	identityCall, ok := wrapCall.Args[0].(*dst.CallExpr)
	require.True(t, ok, "expected the original identity call inside the wrap, got %T", wrapCall.Args[0])
	assert.Same(t, inTree[1], identityCall.Args[0])
}

// keyNames returns the names of the literal's keyed elements, ignoring values.
// Unlike litKeys it tolerates values that are not plain identifiers.
func keyNames(t *testing.T, lit *dst.CompositeLit) []string {
	t.Helper()
	names := make([]string, 0, len(lit.Elts))
	for _, elt := range lit.Elts {
		kv, ok := elt.(*dst.KeyValueExpr)
		require.True(t, ok, "element is not keyed")
		key, ok := kv.Key.(*dst.Ident)
		require.True(t, ok, "key is not an identifier")
		names = append(names, key.Name)
	}
	return names
}

func TestApplyLitRule_InvalidWrapTemplate(t *testing.T) {
	file := makeLitFile(transportLit(keyed("Proxy", "myProxy")))
	r := transportRule(&rule.InstLitField{Name: "Proxy", Wrap: "wrapProxy({{ . }}"})

	ip := newTestPhase()
	modified, err := ip.applyLitRule(t.Context(), r, file)
	require.Error(t, err)
	require.False(t, modified, "a rule that matched nothing or failed must not report a change")
}

func TestApplyLitRule_InvalidValueExpression(t *testing.T) {
	file := makeLitFile(transportLit())
	r := transportRule(&rule.InstLitField{Name: "Internal", Value: "func("})

	ip := newTestPhase()
	modified, err := ip.applyLitRule(t.Context(), r, file)
	require.Error(t, err)
	require.False(t, modified, "a rule that matched nothing or failed must not report a change")
	assert.Contains(t, err.Error(), "failed to parse value")
}

// --- rule import alias tests ---

func TestApplyLitRule_ValueAliasMismatchImportsRuleAlias(t *testing.T) {
	// The rule's field value is written against the alias "traced" for
	// "fmt". The file already imports "fmt" under its own alias "f". The
	// injected value must use "f", not fail the build.
	root := parseFile(t, `package main

import (
	f "fmt"
	"net/http"
)

func f2() *http.Transport {
	return &http.Transport{}
}
`)
	r := transportRule(&rule.InstLitField{Name: "Internal", Value: `traced.Sprintf("x")`})
	r.Imports = map[string]string{"traced": "fmt"}

	_, err := newTestPhase().applyLitRule(t.Context(), r, root)

	require.NoError(t, err)
	lit := litFromReturn(t, root, "f2")
	require.Len(t, lit.Elts, 1)
	kv := lit.Elts[0].(*dst.KeyValueExpr)
	assert.Equal(t, "Internal", kv.Key.(*dst.Ident).Name)
	call, ok := kv.Value.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", kv.Value)
	sel, ok := call.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", ident.Name, "injected value must keep the rule's alias")
	assert.Equal(t, "Sprintf", sel.Sel.Name)
}

func TestApplyLitRule_WrapAliasMismatchImportsRuleAlias(t *testing.T) {
	// Same mismatch as above, but exercised through the wrap path instead
	// of value, since the two are rewritten at different points.
	root := parseFile(t, `package main

import (
	f "fmt"
	"net/http"
)

func f2() *http.Transport {
	return &http.Transport{Proxy: myProxy}
}
`)
	r := transportRule(&rule.InstLitField{Name: "Proxy", Wrap: "traced.Sprint({{ . }})"})
	r.Imports = map[string]string{"traced": "fmt"}

	_, err := newTestPhase().applyLitRule(t.Context(), r, root)

	require.NoError(t, err)
	lit := litFromReturn(t, root, "f2")
	require.Len(t, lit.Elts, 1)
	kv := lit.Elts[0].(*dst.KeyValueExpr)
	call, ok := kv.Value.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", kv.Value)
	sel, ok := call.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", ident.Name, "wrapped value must keep the rule's alias")
	assert.Equal(t, "Sprint", sel.Sel.Name)
	require.Len(t, call.Args, 1)
	assert.Equal(t, "myProxy", call.Args[0].(*dst.Ident).Name)
}

func TestApplyLitRule_RuleAliasForUnaliasedImportedPath(t *testing.T) {
	// The target file imports a divergent-name dependency unaliased. Its name
	// comes from ip.importNames, not a live package lookup, and the rule's
	// alias is imported next to it.
	const importPath = "github.com/redis/go-redis/v9"
	root := parseFile(t, `package main

import (
	"net/http"
	"`+importPath+`"
)

var _ = redis.Nil

func f2() *http.Transport {
	return &http.Transport{}
}
`)
	r := transportRule(&rule.InstLitField{Name: "Internal", Value: "traced.NewClient()"})
	r.Imports = map[string]string{"traced": importPath}

	ip := newTestPhase()
	ip.importNames = map[string]string{importPath: "redis"}

	_, err := ip.applyLitRule(t.Context(), r, root)

	require.NoError(t, err)
	lit := litFromReturn(t, root, "f2")
	kv := lit.Elts[0].(*dst.KeyValueExpr)
	call := kv.Value.(*dst.CallExpr)
	sel, ok := call.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", ident.Name, "injected code must keep the rule's alias")
	assert.Equal(t, "NewClient", sel.Sel.Name)
	assert.Equal(t, 3, countImportSpecs(root), "the rule's alias must be imported next to the file's imports")
}

func TestApplyLitRule_DotImportConflictSurfacesAsAnError(t *testing.T) {
	root := parseFile(t, `package main

import (
	rt "runtime"
	"net/http"
)

func f2() *http.Transport {
	return &http.Transport{}
}
`)
	r := transportRule(&rule.InstLitField{Name: "Internal", Value: "true"})
	r.Imports = map[string]string{".": "runtime"}

	_, err := newTestPhase().applyLitRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "dot-import conflict")
}

func TestApplyLitRule_RuleAliasShadowedByParameterReportsConflict(t *testing.T) {
	// The rule writes its injected code against alias "traced" for "fmt".
	// The enclosing function's parameter is also named "traced", so the
	// injected code would resolve to the parameter instead of the import.
	root := parseFile(t, `package main

import (
	f "fmt"
	"net/http"
)

func run(traced sink) *http.Transport {
	return &http.Transport{Proxy: myProxy}
}
`)
	r := transportRule(&rule.InstLitField{Name: "Proxy", Wrap: "traced.Sprint({{ . }})"})
	r.Imports = map[string]string{"traced": "fmt"}

	_, err := newTestPhase().applyLitRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rule import alias conflict")
	assert.Contains(t, err.Error(), "run", "the error names the offending function")
}

func TestApplyLitRule_RuleAliasShadowedByNestedLocalReportsConflict(t *testing.T) {
	// The matched composite literal sits inside a nested block that binds the
	// rule's alias, so the wrapped field value would resolve to that local
	// instead of the import.
	root := parseFile(t, `package main

import (
	f "fmt"
	"net/http"
)

func run() *http.Transport {
	if myCond {
		traced := sink{}
		_ = traced
		return &http.Transport{Proxy: myProxy}
	}
	return nil
}
`)
	r := transportRule(&rule.InstLitField{Name: "Proxy", Wrap: "traced.Sprint({{ . }})"})
	r.Imports = map[string]string{"traced": "fmt"}

	_, err := newTestPhase().applyLitRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rule import alias conflict")
	assert.Contains(t, err.Error(), "run", "the error names the offending function")
}

func TestApplyLitRule_WrapLiteralShadowCheckOnlyForWrappedForm(t *testing.T) {
	// The parameter "traced" shadows the rule's alias for "fmt". Only a
	// literal whose form has a template receives the rule's code, so only that
	// one is a conflict.
	const src = `package main

import (
	f "fmt"
	"net/http"
)

func run(traced sink) any {
	return %s
}
`
	tests := []struct {
		name         string
		lit          string
		pointer      string
		value        string
		wantConflict bool
	}{
		{"pointer-only skips value form", "http.Transport{}", "traced.Sprint({{ . }})", "", false},
		{"pointer-only checks pointer form", "&http.Transport{}", "traced.Sprint({{ . }})", "", true},
		{"value-only skips pointer form", "&http.Transport{}", "", "traced.Sprint({{ . }})", false},
		{"value-only checks value form", "http.Transport{}", "", "traced.Sprint({{ . }})", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := parseFile(t, fmt.Sprintf(src, tt.lit))
			r := transportRule()
			r.Pointer, r.Value = tt.pointer, tt.value
			r.Imports = map[string]string{"traced": "fmt"}

			modified, err := newTestPhase().applyLitRule(t.Context(), r, root)

			if tt.wantConflict {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "rule import alias conflict")
				return
			}
			require.NoError(t, err)
			assert.False(t, modified, "a form without a template is left alone")
		})
	}
}

func TestApplyLitRule_RuleAliasNonShadowingSignatureAppliesRule(t *testing.T) {
	// Same rule and file aliases as the shadowing test above, but the
	// enclosing function's signature does not name "traced", so the rule
	// applies and the wrapped value keeps the rule's alias.
	root := parseFile(t, `package main

import (
	f "fmt"
	"net/http"
)

func run(s sink) *http.Transport {
	return &http.Transport{Proxy: myProxy}
}
`)
	r := transportRule(&rule.InstLitField{Name: "Proxy", Wrap: "traced.Sprint({{ . }})"})
	r.Imports = map[string]string{"traced": "fmt"}

	_, err := newTestPhase().applyLitRule(t.Context(), r, root)

	require.NoError(t, err)
	lit := litFromReturn(t, root, "run")
	kv, ok := lit.Elts[0].(*dst.KeyValueExpr)
	require.True(t, ok)
	call, ok := kv.Value.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", kv.Value)
	sel, ok := call.Fun.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", call.Fun)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", ident.Name, "wrapped value must keep the rule's alias")
	assert.Equal(t, "Sprint", sel.Sel.Name)
	require.Len(t, call.Args, 1)
	assert.Equal(t, "myProxy", call.Args[0].(*dst.Ident).Name)
}

func TestApplyLitRule_WrapResolvesEnclosingFunctionVariables(t *testing.T) {
	// A literal inside a function body has an enclosing function, so the
	// wrap template can use the shared function variables alongside {{ . }}.
	root := parseFile(t, `package main

import "net/http"

func run(name string) *http.Transport {
	return &http.Transport{Proxy: myProxy}
}
`)
	r := transportRule(&rule.InstLitField{Name: "Proxy", Wrap: "wrapProxy({{ .FuncArgument 0 }}, {{ . }})"})

	_, err := newTestPhase().applyLitRule(t.Context(), r, root)

	require.NoError(t, err)
	lit := litFromReturn(t, root, "run")
	kv, ok := lit.Elts[0].(*dst.KeyValueExpr)
	require.True(t, ok)
	call, ok := kv.Value.(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr, got %T", kv.Value)
	assert.Equal(t, "wrapProxy", call.Fun.(*dst.Ident).Name)
	require.Len(t, call.Args, 2)
	assert.Equal(t, "name", call.Args[0].(*dst.Ident).Name,
		"{{ .FuncArgument 0 }} must resolve to the enclosing function's parameter")
	assert.Equal(t, "myProxy", call.Args[1].(*dst.Ident).Name)
}

func TestApplyLitRule_UnrelatedSelectorsAndTargetNamesExcluded(t *testing.T) {
	root := parseFile(t, `package main

import "net/http"

func helper() string {
	return traced.TrimSpace("x")
}

func run(traced sink) *http.Transport {
	return &http.Transport{Proxy: myProxy}
}
`)
	r := transportRule(&rule.InstLitField{Name: "Proxy", Wrap: "{{ .FuncArgument 0 }}.Wrap({{ . }})"})
	r.Pointer = "wraplog.Transport({{ . }})"
	r.Imports = map[string]string{
		"traced":  "strings",
		"wraplog": "log",
	}

	modified, err := newTestPhase().applyLitRule(t.Context(), r, root)

	require.NoError(t, err)
	assert.True(t, modified)
	var paths []string
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.IMPORT {
			continue
		}
		for _, spec := range genDecl.Specs {
			if imp, isImp := spec.(*dst.ImportSpec); isImp {
				paths = append(paths, imp.Path.Value)
			}
		}
	}
	assert.Equal(t, []string{`"net/http"`, `"log"`}, paths)
}

func TestApplyLitRule_WhereOneOfStructLiteral(t *testing.T) {
	root := parseFile(t, `package main

import "io"

func wrapAny[T any](v T) T { return v }

func build() (*io.LimitedReader, io.SectionReader) {
	return &io.LimitedReader{N: 10}, io.SectionReader{}
}
`)
	doc, err := rule.ParseFile([]byte(`wrap_readers:
  target: main
  where:
    one-of:
      - struct_literal: io.LimitedReader
      - struct_literal: io.SectionReader
  do:
    - wrap_literal:
        pointer: "wrapAny({{ . }})"
        value: "wrapAny({{ . }})"
`))
	require.NoError(t, err)
	rules, err := doc.Rules()
	require.NoError(t, err)
	require.Len(t, rules, 2)

	ip := newTestPhase()
	for _, r := range rules {
		litRule, ok := r.(*rule.InstLitRule)
		require.True(t, ok)
		_, applyErr := ip.applyLitRule(t.Context(), litRule, root)
		require.NoError(t, applyErr)
	}

	out := renderFile(t, root)
	assert.Contains(t, out, `wrapAny(&io.LimitedReader{N: 10})`)
	assert.Contains(t, out, `wrapAny(io.SectionReader{})`)
	requireTypeChecks(t, out)
}

// litFromReturn returns the composite literal returned by the named
// function's first (and only) return statement, unwrapping the leading "&".
func litFromReturn(t *testing.T, root *dst.File, funcName string) *dst.CompositeLit {
	t.Helper()
	fn := findFuncDeclInFile(t, root, funcName)
	ret, ok := fn.Body.List[0].(*dst.ReturnStmt)
	require.True(t, ok, "expected *dst.ReturnStmt, got %T", fn.Body.List[0])
	require.Len(t, ret.Results, 1)
	unary, ok := ret.Results[0].(*dst.UnaryExpr)
	require.True(t, ok, "expected *dst.UnaryExpr (&T{...}), got %T", ret.Results[0])
	lit, ok := unary.X.(*dst.CompositeLit)
	require.True(t, ok, "expected *dst.CompositeLit, got %T", unary.X)
	return lit
}

const literalsInIgnoredFuncSource = `package main

import "net/http"

//otelc:ignore
func ignored() []*http.Transport {
	direct := &http.Transport{}
	inner := func() *http.Transport {
		return &http.Transport{}
	}
	return []*http.Transport{direct, inner()}
}

func kept() *http.Transport {
	return &http.Transport{}
}
`

func TestApplyLitRule_SkipsLiteralsInIgnoredFunction(t *testing.T) {
	setFields := transportRule(&rule.InstLitField{Name: "MaxIdleConns", Value: "50"})
	wrap := transportRule()
	wrap.Pointer = "wrapTransport({{ . }})"
	tests := []struct {
		name string
		r    *rule.InstLitRule
		kept string
	}{
		{"set_fields", setFields, "return &http.Transport{MaxIdleConns: 50}"},
		{"wrap_literal", wrap, "return wrapTransport(&http.Transport{})"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := parseFile(t, literalsInIgnoredFuncSource)

			ip := newTestPhase()
			modified, err := ip.applyLitRule(t.Context(), tt.r, root)

			require.NoError(t, err)
			assert.True(t, modified)
			ignored, kept, found := strings.Cut(renderFile(t, root), "func kept()")
			require.True(t, found)
			assert.Equal(t, 2, strings.Count(ignored, "&http.Transport{}"),
				"the literals in the ignored function and in its literal stay unchanged")
			assert.NotContains(t, ignored, "MaxIdleConns")
			assert.NotContains(t, ignored, "wrapTransport")
			assert.Contains(t, kept, tt.kept)
			assert.Equal(t, 2, ip.ignoredMatches)
		})
	}
}

func TestApplyLitRule_AllLiteralsInIgnoredFunctionAddsNoImport(t *testing.T) {
	const source = `package main

import "net/http"

//otelc:ignore
func ignored() *http.Transport {
	return &http.Transport{}
}
`
	root := parseFile(t, source)
	r := transportRule(&rule.InstLitField{Name: "Proxy", Value: "fmt.Sprint"})
	r.Imports = map[string]string{"fmt": "fmt"}

	modified, err := newTestPhase().applyLitRule(t.Context(), r, root)

	require.NoError(t, err)
	assert.False(t, modified)
	assert.Equal(t, 1, countImportSpecs(root), "the rule's import must not be added")
	assert.Equal(t, renderFile(t, parseFile(t, source)), renderFile(t, root))
}

func TestApplyLitRule_WrapSkipsShadowingCheckForUnusedValueAlias(t *testing.T) {
	// When a field already exists in the literal and the rule sets both wrap and
	// value, wrap wins and value is never injected. A local shadowing an alias
	// used only by value must not trigger a rule import alias conflict.
	root := parseFile(t, `package main

import "net/http"

func run(traced sink) *http.Transport {
	return &http.Transport{Proxy: myProxy}
}
`)
	r := transportRule(&rule.InstLitField{
		Name:  "Proxy",
		Value: "traced.Default",
		Wrap:  "wrapProxy({{ . }})",
	})
	r.Imports = map[string]string{"traced": "fmt"}

	modified, err := newTestPhase().applyLitRule(t.Context(), r, root)

	require.NoError(t, err)
	assert.True(t, modified)
	lit := litFromReturn(t, root, "run")
	kv, ok := lit.Elts[0].(*dst.KeyValueExpr)
	require.True(t, ok)
	assert.Equal(t, "wrapProxy(myProxy)", wrapExprString(t, kv.Value))
	assert.Equal(t, 1, countImportSpecs(root), "unused value import must not be added")
}

func TestApplyLitRule_ValueAliasShadowedWhenFieldAbsentReportsConflict(t *testing.T) {
	// When the field is absent from the literal, value is injected and its
	// alias must still be checked for shadowing.
	root := parseFile(t, `package main

import "net/http"

func run(traced sink) *http.Transport {
	return &http.Transport{}
}
`)
	r := transportRule(&rule.InstLitField{
		Name:  "Proxy",
		Value: "traced.Default",
		Wrap:  "wrapProxy({{ . }})",
	})
	r.Imports = map[string]string{"traced": "fmt"}

	_, err := newTestPhase().applyLitRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "rule import alias conflict")
	assert.Contains(t, err.Error(), "run")
}

func TestApplyLitRule_RuleAliasShadowedInPackageVarClosure(t *testing.T) {
	tests := []struct {
		name  string
		src   string
		setup func() *rule.InstLitRule
	}{
		{
			name: "set_fields value",
			src: `package main

import "net/http"

var makeTransport = func(traced sink) *http.Transport {
	return &http.Transport{}
}
`,
			setup: func() *rule.InstLitRule {
				r := transportRule(&rule.InstLitField{Name: "Proxy", Value: "traced.Default"})
				r.Imports = map[string]string{"traced": "fmt"}
				return r
			},
		},
		{
			name: "set_fields wrap",
			src: `package main

import "net/http"

var makeTransport = func(traced sink) *http.Transport {
	return &http.Transport{Proxy: myProxy}
}
`,
			setup: func() *rule.InstLitRule {
				r := transportRule(&rule.InstLitField{Name: "Proxy", Wrap: "traced.Sprint({{ . }})"})
				r.Imports = map[string]string{"traced": "fmt"}
				return r
			},
		},
		{
			name: "wrap_literal",
			src: `package main

import "net/http"

var makeTransport = func(traced sink) *http.Transport {
	return &http.Transport{}
}
`,
			setup: func() *rule.InstLitRule {
				r := transportRule()
				r.Pointer = "traced.Sprint({{ . }})"
				r.Imports = map[string]string{"traced": "fmt"}
				return r
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := parseFile(t, tt.src)

			_, err := newTestPhase().applyLitRule(t.Context(), tt.setup(), root)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "rule import alias conflict")
			assert.Contains(t, err.Error(), "a package-level declaration")
		})
	}
}
