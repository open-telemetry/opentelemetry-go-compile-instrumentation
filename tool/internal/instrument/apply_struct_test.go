// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"
	"go/token"
	"testing"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/rule"
)

// typeDeclFile builds a *dst.File whose single grouped `type (...)` declaration
// holds the given specs, in order.
func typeDeclFile(specs ...dst.Spec) *dst.File {
	return &dst.File{
		Name:  &dst.Ident{Name: "main"},
		Decls: []dst.Decl{&dst.GenDecl{Tok: token.TYPE, Specs: specs}},
	}
}

func TestApplyStructRule_NonStructType_ReturnsError(t *testing.T) {
	// A struct rule whose target names a non-struct type (here an interface) must
	// return a descriptive error, not fatally exit on the *dst.StructType assertion.
	file := typeDeclFile(
		&dst.TypeSpec{Name: &dst.Ident{Name: "Foo"}, Type: &dst.InterfaceType{Methods: &dst.FieldList{}}},
	)
	r := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{Name: "add_field"},
		Struct:       "Foo",
		NewField:     []*rule.InstStructField{{Name: "Traced", Type: "bool"}},
	}

	err := newTestPhase().applyStructRule(context.Background(), r, file)

	require.Error(t, err)
	assert.Contains(t, err.Error(), `can not find struct "Foo"`)
	assert.Contains(t, err.Error(), "not a struct type")
}

func TestApplyStructRule_CollidesWithExistingField_ReturnsError(t *testing.T) {
	// A new_field entry that duplicates a field already declared on the target
	// struct must be rejected here, not silently appended into invalid Go that
	// only fails later at `go build`.
	target := &dst.StructType{Fields: &dst.FieldList{
		List: []*dst.Field{
			{Names: []*dst.Ident{{Name: "Existing"}}, Type: &dst.Ident{Name: "string"}},
		},
	}}
	file := typeDeclFile(&dst.TypeSpec{Name: &dst.Ident{Name: "Target"}, Type: target})
	r := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{Name: "add_field"},
		Struct:       "Target",
		NewField:     []*rule.InstStructField{{Name: "Existing", Type: "bool"}},
	}

	err := newTestPhase().applyStructRule(context.Background(), r, file)

	require.Error(t, err)
	assert.Contains(t, err.Error(), `struct "Target" already has a field named "Existing"`)
	require.Len(t, target.Fields.List, 1)
}

func TestApplyStructRule_BlankFieldDoesNotCollide(t *testing.T) {
	// Go allows any number of fields named "_" on one struct; the collision
	// check must not treat it like a real name.
	target := &dst.StructType{Fields: &dst.FieldList{
		List: []*dst.Field{
			{Names: []*dst.Ident{{Name: "_"}}, Type: &dst.Ident{Name: "int"}},
		},
	}}
	file := typeDeclFile(&dst.TypeSpec{Name: &dst.Ident{Name: "Target"}, Type: target})
	r := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{Name: "add_field"},
		Struct:       "Target",
		NewField:     []*rule.InstStructField{{Name: "_", Type: "bool"}, {Name: "_", Type: "string"}},
	}

	err := newTestPhase().applyStructRule(context.Background(), r, file)

	require.NoError(t, err)
	require.Len(t, target.Fields.List, 3)
}

func TestApplyStructRule_CollidesWithEmbeddedField_ReturnsError(t *testing.T) {
	// An embedded field has no Names; its effective field name is the type
	// name with any pointer, package qualifier and type arguments removed.
	// new_field must be checked against that derived name too, not just
	// against named fields.
	cases := []struct {
		name     string
		embedded dst.Expr
		newField string
	}{
		{"plain", &dst.Ident{Name: "Mutex"}, "Mutex"},
		{"pointer", &dst.StarExpr{X: &dst.Ident{Name: "Inner"}}, "Inner"},
		{"qualified", &dst.SelectorExpr{X: &dst.Ident{Name: "sync"}, Sel: &dst.Ident{Name: "Mutex"}}, "Mutex"},
		{
			"pointer to qualified generic",
			&dst.StarExpr{X: &dst.IndexExpr{
				X:     &dst.SelectorExpr{X: &dst.Ident{Name: "pkg"}, Sel: &dst.Ident{Name: "Box"}},
				Index: &dst.Ident{Name: "T"},
			}},
			"Box",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			target := &dst.StructType{Fields: &dst.FieldList{
				List: []*dst.Field{{Type: c.embedded}},
			}}
			file := typeDeclFile(&dst.TypeSpec{Name: &dst.Ident{Name: "Target"}, Type: target})
			r := &rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{Name: "add_field"},
				Struct:       "Target",
				NewField:     []*rule.InstStructField{{Name: c.newField, Type: "bool"}},
			}

			err := newTestPhase().applyStructRule(context.Background(), r, file)

			require.Error(t, err)
			assert.Contains(t, err.Error(), `already has a field named "`+c.newField+`"`)
			require.Len(t, target.Fields.List, 1)
		})
	}
}

func TestEmbeddedFieldName(t *testing.T) {
	cases := []struct {
		name string
		expr dst.Expr
		want string
	}{
		{
			"generic with multiple type parameters",
			&dst.IndexListExpr{
				X:       &dst.Ident{Name: "Box"},
				Indices: []dst.Expr{&dst.Ident{Name: "K"}, &dst.Ident{Name: "V"}},
			},
			"Box",
		},
		{"unrecognized expression", &dst.ArrayType{Elt: &dst.Ident{Name: "int"}}, ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, embeddedFieldName(c.expr))
		})
	}
}

func TestApplyStructRule_GroupedTypeBlock_TargetsNamedStruct(t *testing.T) {
	// In a grouped type block the field must land in the NAMED struct, not the
	// first spec (here a non-struct that used to be asserted via Specs[0]).
	target := &dst.StructType{Fields: &dst.FieldList{}}
	file := typeDeclFile(
		&dst.TypeSpec{Name: &dst.Ident{Name: "First"}, Type: &dst.Ident{Name: "int"}},
		&dst.TypeSpec{Name: &dst.Ident{Name: "Second"}, Type: target},
	)
	r := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{Name: "add_field"},
		Struct:       "Second",
		NewField:     []*rule.InstStructField{{Name: "X", Type: "int"}},
	}

	err := newTestPhase().applyStructRule(context.Background(), r, file)

	require.NoError(t, err)
	require.Len(t, target.Fields.List, 1)
	assert.Equal(t, "X", target.Fields.List[0].Names[0].Name)
}

func TestApplyStructRule_QualifiedFieldType(t *testing.T) {
	// A field type referencing a package (e.g. "context.Context") must be
	// added as a real qualified selector, not spliced in as raw text.
	root := parseFile(t, `package main

import "context"

type S struct{}
`)
	r := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{Name: "add_field"},
		Struct:       "S",
		NewField:     []*rule.InstStructField{{Name: "Ctx", Type: "context.Context"}},
	}

	err := newTestPhase().applyStructRule(context.Background(), r, root)

	require.NoError(t, err)
	structType := findStructTypeInFile(t, root, "S")
	require.Len(t, structType.Fields.List, 1)
	field := structType.Fields.List[0]
	assert.Equal(t, "Ctx", field.Names[0].Name)
	sel, ok := field.Type.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", field.Type)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "context", ident.Name)
	assert.Equal(t, "Context", sel.Sel.Name)
}

func TestApplyStructRule_InvalidFieldType(t *testing.T) {
	file := typeDeclFile(
		&dst.TypeSpec{Name: &dst.Ident{Name: "S"}, Type: &dst.StructType{Fields: &dst.FieldList{}}},
	)
	r := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{Name: "add_field"},
		Struct:       "S",
		NewField:     []*rule.InstStructField{{Name: "Bad", Type: "func("}},
	}

	err := newTestPhase().applyStructRule(context.Background(), r, file)

	require.Error(t, err)
	assert.Contains(t, err.Error(), `failed to parse type "func("`)
}

// --- rule import alias tests ---

func TestApplyStructRule_ImportAliasMismatchImportsRuleAlias(t *testing.T) {
	// The rule's field type is written against the alias "context" for
	// "context". The file already imports "context" under its own alias
	// "stdctx". The field type keeps "context", and "context" is imported
	// again under that alias.
	root := parseFile(t, `package main

import stdctx "context"

var _ = stdctx.Background

type S struct{}
`)
	r := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "add_field",
			Imports: map[string]string{"context": "context"},
		},
		Struct:   "S",
		NewField: []*rule.InstStructField{{Name: "Ctx", Type: "context.Context"}},
	}

	err := newTestPhase().applyStructRule(context.Background(), r, root)

	require.NoError(t, err)
	structType := findStructTypeInFile(t, root, "S")
	require.Len(t, structType.Fields.List, 1)
	field := structType.Fields.List[0]
	sel, ok := field.Type.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", field.Type)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "context", ident.Name, "injected field type must keep the rule's alias")
	assert.Equal(t, "Context", sel.Sel.Name)
	assert.Equal(t, 2, countImportSpecs(root), "the rule's alias must be imported next to the file's import")
}

func TestApplyStructRule_RuleAliasForUnaliasedImportedPath(t *testing.T) {
	// The target file imports a divergent-name dependency unaliased. Its name
	// comes from ip.importNames, not a live package lookup, and the rule's
	// alias is imported next to it.
	const importPath = "github.com/redis/go-redis/v9"
	root := parseFile(t, `package main

import "`+importPath+`"

var _ = redis.Nil

type S struct{}
`)
	r := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "add_field",
			Imports: map[string]string{"traced": importPath},
		},
		Struct:   "S",
		NewField: []*rule.InstStructField{{Name: "Client", Type: "*traced.Client"}},
	}

	ip := newTestPhase()
	ip.importNames = map[string]string{importPath: "redis"}

	err := ip.applyStructRule(context.Background(), r, root)

	require.NoError(t, err)
	structType := findStructTypeInFile(t, root, "S")
	require.Len(t, structType.Fields.List, 1)
	field := structType.Fields.List[0]
	star, ok := field.Type.(*dst.StarExpr)
	require.True(t, ok, "expected *dst.StarExpr, got %T", field.Type)
	sel, ok := star.X.(*dst.SelectorExpr)
	require.True(t, ok, "expected *dst.SelectorExpr, got %T", star.X)
	ident, ok := sel.X.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "traced", ident.Name, "injected code must keep the rule's alias")
	assert.Equal(t, "Client", sel.Sel.Name)
	assert.Equal(t, 2, countImportSpecs(root), "the rule's alias must be imported next to the file's import")
}

func TestApplyStructRule_DotImportConflictSurfacesAsAnError(t *testing.T) {
	root := parseFile(t, `package main

import rt "runtime"

type S struct{}
`)
	r := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "add_field",
			Imports: map[string]string{".": "runtime"},
		},
		Struct:   "S",
		NewField: []*rule.InstStructField{{Name: "X", Type: "int"}},
	}

	err := newTestPhase().applyStructRule(context.Background(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "dot-import conflict")
}

func TestApplyStructRule_UnrelatedSelectorsDoNotSelectUnusedImport(t *testing.T) {
	root := parseFile(t, `package main

import traced "strings"

var _ = traced.TrimSpace("a")

type S struct{}
`)
	r := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "add_field",
			Imports: map[string]string{"traced": "fmt"},
		},
		Struct:   "S",
		NewField: []*rule.InstStructField{{Name: "Traced", Type: "bool"}},
	}

	err := newTestPhase().applyStructRule(context.Background(), r, root)

	require.NoError(t, err)
	assert.Equal(t, 1, countImportSpecs(root))
}

// findStructTypeInFile returns the named struct type declared at file scope.
func findStructTypeInFile(t *testing.T, root *dst.File, name string) *dst.StructType {
	t.Helper()
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.TYPE {
			continue
		}
		for _, spec := range genDecl.Specs {
			typeSpec, specOk := spec.(*dst.TypeSpec)
			if !specOk || typeSpec.Name.Name != name {
				continue
			}
			if st, structOk := typeSpec.Type.(*dst.StructType); structOk {
				return st
			}
		}
	}
	require.Fail(t, "struct type not found", "name: %s", name)
	return nil
}

func TestApplyStructRule_AccessorsAddLinknamedGetterAndSetter(t *testing.T) {
	root := parseFile(t, `package lib

type Conn struct {
	Addr string
}
`)
	r := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{Name: "conn_slot"},
		Struct:       "Conn",
		NewField: []*rule.InstStructField{
			{Name: "otelState", Type: "any", Accessors: true},
			{Name: "plain", Type: "int"},
		},
	}

	require.NoError(t, newTestPhase().applyStructRule(context.Background(), r, root))

	src := renderFile(t, root)
	assert.Contains(t, src, `import _ "unsafe"`, "//go:linkname needs the file to import unsafe")
	assert.Contains(t, src, "//go:linkname otelcGet_Conn_otelState\n"+
		"func otelcGet_Conn_otelState(otelcRecv *Conn) any { return otelcRecv.otelState }")
	assert.Contains(t, src, "//go:linkname otelcSet_Conn_otelState\n"+
		"func otelcSet_Conn_otelState(otelcRecv *Conn, otelcVal any) { otelcRecv.otelState = otelcVal }")
	assert.NotContains(t, src, "otelcGet_Conn_plain", "a field without accessors gets none")
	requireTypeChecks(t, src)
}

// A field type from a package the file already imports needs no new import,
// so the accessors can use it as well as a predeclared type.
func TestApplyStructRule_AccessorsWithAlreadyImportedType(t *testing.T) {
	root := parseFile(t, `package lib

import "sync"

type Conn struct {
	mu sync.Mutex
}
`)
	r := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{Name: "conn_slot"},
		Struct:       "Conn",
		NewField:     []*rule.InstStructField{{Name: "otelOnce", Type: "*sync.Once", Accessors: true}},
	}

	require.NoError(t, newTestPhase().applyStructRule(context.Background(), r, root))

	src := renderFile(t, root)
	assert.Contains(t, src, "func otelcGet_Conn_otelOnce(otelcRecv *Conn) *sync.Once { return otelcRecv.otelOnce }")
	assert.Contains(t, src,
		"func otelcSet_Conn_otelOnce(otelcRecv *Conn, otelcVal *sync.Once) { otelcRecv.otelOnce = otelcVal }")
	assert.Equal(t, 2, countImportSpecs(root), "only unsafe is added next to sync")
	requireTypeChecks(t, src)
}

func TestApplyStructRule_NoAccessorsLeavesImportsAlone(t *testing.T) {
	root := parseFile(t, `package lib

type Conn struct{}
`)
	r := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{Name: "conn_field"},
		Struct:       "Conn",
		NewField:     []*rule.InstStructField{{Name: "state", Type: "any"}},
	}

	require.NoError(t, newTestPhase().applyStructRule(context.Background(), r, root))

	assert.NotContains(t, renderFile(t, root), "unsafe")
}

func TestApplyStructRule_AccessorsOnGenericStructIsAnError(t *testing.T) {
	root := parseFile(t, `package lib

type Box[T any] struct {
	v T
}
`)
	r := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{Name: "box_slot"},
		Struct:       "Box",
		NewField:     []*rule.InstStructField{{Name: "otelState", Type: "any", Accessors: true}},
	}

	err := newTestPhase().applyStructRule(context.Background(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), `struct "Box" is generic`)
}

func TestApplyStructRule_AccessorNameAlreadyDeclaredIsAnError(t *testing.T) {
	root := parseFile(t, `package lib

type Conn struct{}

func otelcGet_Conn_otelState() {}
`)
	r := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{Name: "conn_slot"},
		Struct:       "Conn",
		NewField:     []*rule.InstStructField{{Name: "otelState", Type: "any", Accessors: true}},
	}

	err := newTestPhase().applyStructRule(context.Background(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "otelcGet_Conn_otelState is already declared")
}
