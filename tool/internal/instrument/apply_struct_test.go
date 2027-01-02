// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"bytes"
	"go/token"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/imports"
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
		Struct:       rule.NewStructSelector("Foo"),
		NewField:     []*rule.InstStructField{{Name: "Traced", Type: "bool"}},
	}

	_, err := newTestPhase().applyStructRule(t.Context(), r, file)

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
		Struct:       rule.NewStructSelector("Target"),
		NewField:     []*rule.InstStructField{{Name: "Existing", Type: "bool"}},
	}

	_, err := newTestPhase().applyStructRule(t.Context(), r, file)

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
		Struct:       rule.NewStructSelector("Target"),
		NewField:     []*rule.InstStructField{{Name: "_", Type: "bool"}, {Name: "_", Type: "string"}},
	}

	_, err := newTestPhase().applyStructRule(t.Context(), r, file)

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
				Struct:       rule.NewStructSelector("Target"),
				NewField:     []*rule.InstStructField{{Name: c.newField, Type: "bool"}},
			}

			_, err := newTestPhase().applyStructRule(t.Context(), r, file)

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
		Struct:       rule.NewStructSelector("Second"),
		NewField:     []*rule.InstStructField{{Name: "X", Type: "int"}},
	}

	_, err := newTestPhase().applyStructRule(t.Context(), r, file)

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
		Struct:       rule.NewStructSelector("S"),
		NewField:     []*rule.InstStructField{{Name: "Ctx", Type: "context.Context"}},
	}

	_, err := newTestPhase().applyStructRule(t.Context(), r, root)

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
		Struct:       rule.NewStructSelector("S"),
		NewField:     []*rule.InstStructField{{Name: "Bad", Type: "func("}},
	}

	_, err := newTestPhase().applyStructRule(t.Context(), r, file)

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
		Struct:   rule.NewStructSelector("S"),
		NewField: []*rule.InstStructField{{Name: "Ctx", Type: "context.Context"}},
	}

	_, err := newTestPhase().applyStructRule(t.Context(), r, root)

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
		Struct:   rule.NewStructSelector("S"),
		NewField: []*rule.InstStructField{{Name: "Client", Type: "*traced.Client"}},
	}

	ip := newTestPhase()
	ip.importNames = map[string]string{importPath: "redis"}

	_, err := ip.applyStructRule(t.Context(), r, root)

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
		Struct:   rule.NewStructSelector("S"),
		NewField: []*rule.InstStructField{{Name: "X", Type: "int"}},
	}

	_, err := newTestPhase().applyStructRule(t.Context(), r, root)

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
		Struct:   rule.NewStructSelector("S"),
		NewField: []*rule.InstStructField{{Name: "Traced", Type: "bool"}},
	}

	_, err := newTestPhase().applyStructRule(t.Context(), r, root)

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
		Struct:       rule.NewStructSelector("Conn"),
		NewField: []*rule.InstStructField{
			{Name: "otelState", Type: "any", Accessors: true},
			{Name: "plain", Type: "int"},
		},
	}

	_, err := newTestPhase().applyStructRule(t.Context(), r, root)
	require.NoError(t, err)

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
		Struct:       rule.NewStructSelector("Conn"),
		NewField:     []*rule.InstStructField{{Name: "otelOnce", Type: "*sync.Once", Accessors: true}},
	}

	_, err := newTestPhase().applyStructRule(t.Context(), r, root)
	require.NoError(t, err)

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
		Struct:       rule.NewStructSelector("Conn"),
		NewField:     []*rule.InstStructField{{Name: "state", Type: "any"}},
	}

	_, err := newTestPhase().applyStructRule(t.Context(), r, root)
	require.NoError(t, err)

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
		Struct:       rule.NewStructSelector("Box"),
		NewField:     []*rule.InstStructField{{Name: "otelState", Type: "any", Accessors: true}},
	}

	_, err := newTestPhase().applyStructRule(t.Context(), r, root)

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
		Struct:       rule.NewStructSelector("Conn"),
		NewField:     []*rule.InstStructField{{Name: "otelState", Type: "any", Accessors: true}},
	}

	_, err := newTestPhase().applyStructRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "otelcGet_Conn_otelState is already declared")
}

func TestApplyStructRule_PatternExportedWithAccessors(t *testing.T) {
	const srcText = `package lib

type Conn struct {
	Addr string
}

type hidden struct {
	id int
}

type Iface interface {
	Close() error
}

type Box[T any] struct {
	V T
}

type (
	Pool struct {
		Size int
	}
	internalPool struct{}
)
`

	t.Run("exported true adds fields and accessors to all non-generic exported structs", func(t *testing.T) {
		root := parseFile(t, srcText)
		var logs bytes.Buffer
		ip := &instrumentPhase{
			logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		}
		r := &rule.InstStructRule{
			InstBaseRule: rule.InstBaseRule{Name: "tag_exported"},
			Struct:       rule.StructSelector{Exported: new(true)},
			NewField:     []*rule.InstStructField{{Name: "otelState", Type: "any", Accessors: true}},
		}

		matched, err := ip.applyStructRule(t.Context(), r, root)
		require.NoError(t, err)
		assert.Equal(t, []string{"Conn", "Pool"}, matched)
		assert.Contains(t, logs.String(), `structs="[Conn Pool]"`)
		assert.Contains(t, logs.String(), "Skip generic struct for pattern rule")
		assert.Contains(t, logs.String(), "struct=Box")

		src := renderFile(t, root)
		assert.Contains(t, src, "otelcGet_Conn_otelState")
		assert.Contains(t, src, "otelcSet_Conn_otelState")
		assert.Contains(t, src, "otelcGet_Pool_otelState")
		assert.Contains(t, src, "otelcSet_Pool_otelState")
		assert.NotContains(t, src, "otelcGet_Box_otelState")
		assert.NotContains(t, src, "otelcGet_hidden_otelState")
		assert.NotContains(t, src, "otelcGet_internalPool_otelState")
		assert.Len(t, findStructTypeInFile(t, root, "Box").Fields.List, 1)
		assert.Len(t, findStructTypeInFile(t, root, "hidden").Fields.List, 1)
		assert.Empty(t, findStructTypeInFile(t, root, "internalPool").Fields.List)
		requireTypeChecks(t, src)
	})

	t.Run("exported false adds fields and accessors only to unexported structs", func(t *testing.T) {
		root := parseFile(t, srcText)
		r := &rule.InstStructRule{
			InstBaseRule: rule.InstBaseRule{Name: "tag_unexported"},
			Struct:       rule.StructSelector{Exported: new(false)},
			NewField:     []*rule.InstStructField{{Name: "otelState", Type: "any", Accessors: true}},
		}

		matched, err := newTestPhase().applyStructRule(t.Context(), r, root)
		require.NoError(t, err)
		assert.Equal(t, []string{"hidden", "internalPool"}, matched)

		src := renderFile(t, root)
		assert.Contains(t, src, "otelcGet_hidden_otelState")
		assert.Contains(t, src, "otelcSet_hidden_otelState")
		assert.Contains(t, src, "otelcGet_internalPool_otelState")
		assert.Contains(t, src, "otelcSet_internalPool_otelState")
		assert.NotContains(t, src, "otelcGet_Conn_otelState")
		assert.NotContains(t, src, "otelcGet_Pool_otelState")
		requireTypeChecks(t, src)
	})
}

func setupStructImplementsPhase(
	t *testing.T,
	files map[string]string,
	targetFile string,
) (*instrumentPhase, *dst.File) {
	t.Helper()
	dir := t.TempDir()
	archives := stdlibArchives(t, "io", "net/http")

	compileArgs := make([]string, 0, 3+len(files))
	compileArgs = append(compileArgs, "compile", "-p", "example.com/lib")
	var targetPath string
	for name, content := range files {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
		compileArgs = append(compileArgs, p)
		if name == targetFile {
			targetPath = p
		}
	}
	require.NotEmpty(t, targetPath)

	ip := &instrumentPhase{
		logger:       slog.New(slog.DiscardHandler),
		compileArgs:  compileArgs,
		importConfig: imports.ImportConfig{PackageFile: archives},
	}
	require.NotNil(t, ip.ensureMethodCallInfo(t.Context()))
	require.NoError(t, ip.methodCallInfo.firstTypeError)
	root, err := ip.parseFile(targetPath)
	require.NoError(t, err)
	return ip, root
}

func TestApplyStructRule_ImplementsAndCombinedSelectors(t *testing.T) {
	pkgFiles := map[string]string{
		"types.go": `package lib

import "io"

type ValCloser struct{}
type PtrCloser struct{}
type EmbedIface struct{ io.Closer }
type EmbedPtrMethod struct{ PtrCloser }
type Plain struct{}
type WrongClose struct{}
type GenericCloser[T any] struct{ V T }
type unexportedCloser struct{}
`,
		"methods.go": `package lib

func (ValCloser) Close() error          { return nil }
func (*PtrCloser) Close() error         { return nil }
func (*WrongClose) Close(int) error     { return nil }
func (*GenericCloser[T]) Close() error  { return nil }
func (*unexportedCloser) Close() error  { return nil }
`,
	}

	t.Run("implements io.Closer matches value, pointer, embedded, and unexported structs", func(t *testing.T) {
		ip, root := setupStructImplementsPhase(t, pkgFiles, "types.go")
		r := &rule.InstStructRule{
			InstBaseRule: rule.InstBaseRule{Name: "tag_closers"},
			Struct:       rule.StructSelector{Implements: "io.Closer"},
			NewField:     []*rule.InstStructField{{Name: "otelState", Type: "any", Accessors: true}},
		}

		matched, err := ip.applyStructRule(t.Context(), r, root)
		require.NoError(t, err)
		assert.Equal(t, []string{"ValCloser", "PtrCloser", "EmbedIface", "EmbedPtrMethod", "unexportedCloser"}, matched)

		src := renderFile(t, root)
		for _, name := range matched {
			assert.Contains(t, src, "otelcGet_"+name+"_otelState")
			assert.Contains(t, src, "otelcSet_"+name+"_otelState")
		}
		assert.NotContains(t, src, "otelcGet_Plain_otelState")
		assert.NotContains(t, src, "otelcGet_WrongClose_otelState")
		assert.NotContains(t, src, "otelcGet_GenericCloser_otelState")
		assert.Len(t, findStructTypeInFile(t, root, "GenericCloser").Fields.List, 1)
		assert.Empty(t, findStructTypeInFile(t, root, "Plain").Fields.List)
		assert.Empty(t, findStructTypeInFile(t, root, "WrongClose").Fields.List)
	})

	t.Run("filterStructsImplementing skips uninstantiated generic named types", func(t *testing.T) {
		ip, root := setupStructImplementsPhase(t, pkgFiles, "types.go")
		allDecls := ast.FindStructTypeSpecs(root, nil)
		matched, err := ip.fileTypes().filterStructsImplementing(allDecls, "io.Closer")
		require.NoError(t, err)
		names := make([]string, 0, len(matched))
		for _, d := range matched {
			names = append(names, d.Spec.Name.Name)
		}
		assert.Equal(t, []string{"ValCloser", "PtrCloser", "EmbedIface", "EmbedPtrMethod", "unexportedCloser"}, names)
	})

	t.Run("exported true combined with implements io.Closer skips unexported structs", func(t *testing.T) {
		ip, root := setupStructImplementsPhase(t, pkgFiles, "types.go")
		r := &rule.InstStructRule{
			InstBaseRule: rule.InstBaseRule{Name: "tag_exported_closers"},
			Struct:       rule.StructSelector{Exported: new(true), Implements: "io.Closer"},
			NewField:     []*rule.InstStructField{{Name: "otelState", Type: "any", Accessors: true}},
		}

		matched, err := ip.applyStructRule(t.Context(), r, root)
		require.NoError(t, err)
		assert.Equal(t, []string{"ValCloser", "PtrCloser", "EmbedIface", "EmbedPtrMethod"}, matched)

		src := renderFile(t, root)
		assert.NotContains(t, src, "otelcGet_unexportedCloser_otelState")
		assert.Empty(t, findStructTypeInFile(t, root, "unexportedCloser").Fields.List)
	})

	t.Run("implements non-interface returns error", func(t *testing.T) {
		ip, root := setupStructImplementsPhase(t, map[string]string{
			"types.go": `package lib

import "net/http"

var _ *http.Request
type Conn struct{}
`,
		}, "types.go")
		r := &rule.InstStructRule{
			InstBaseRule: rule.InstBaseRule{Name: "bad_iface"},
			Struct:       rule.StructSelector{Implements: "net/http.Request"},
			NewField:     []*rule.InstStructField{{Name: "otelState", Type: "any"}},
		}

		_, err := ip.applyStructRule(t.Context(), r, root)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not an interface type")
	})

	t.Run("implements interface from invisible package skips without error", func(t *testing.T) {
		ip, root := setupStructImplementsPhase(t, map[string]string{
			"types.go": `package lib

type Conn struct{}
func (*Conn) Close() error { return nil }
`,
		}, "types.go")
		r := &rule.InstStructRule{
			InstBaseRule: rule.InstBaseRule{Name: "invisible_iface"},
			Struct:       rule.StructSelector{Implements: "io.Closer"},
			NewField:     []*rule.InstStructField{{Name: "otelState", Type: "any"}},
		}

		matched, err := ip.applyStructRule(t.Context(), r, root)
		require.NoError(t, err)
		assert.Empty(t, matched)
	})
}

func TestApplyStructFields_NilFieldListIsInitialized(t *testing.T) {
	// dst only leaves Fields nil for hand-built nodes, so build one directly.
	typeSpec := &dst.TypeSpec{Name: dst.NewIdent("Conn")}
	structType := &dst.StructType{Fields: nil}
	root := parseFile(t, "package lib\n")
	ip := newTestPhase()
	r := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{Name: "add_state"},
		Struct:       rule.NewStructSelector("Conn"),
		NewField:     []*rule.InstStructField{{Name: "otelState", Type: "any"}},
	}

	_, err := ip.applyStructFields(r, typeSpec, structType, root, map[string]bool{})
	require.NoError(t, err)
	require.NotNil(t, structType.Fields)
	require.Len(t, structType.Fields.List, 1)
}
