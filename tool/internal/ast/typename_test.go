// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ast

import (
	goast "go/ast"
	goparser "go/parser"
	"go/token"
	"testing"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTypeName(t *testing.T) {
	tests := []struct {
		input      string
		wantErr    bool
		wantImport string
		wantName   string
		wantPtr    bool
	}{
		{input: "error", wantName: "error"},
		{input: "int", wantName: "int"},
		{input: "float32", wantName: "float32"},
		{input: "any", wantName: "any"},
		{input: "context.Context", wantImport: "context", wantName: "Context"},
		{input: "io.Reader", wantImport: "io", wantName: "Reader"},
		{input: "*http.Request", wantImport: "http", wantName: "Request", wantPtr: true},
		{input: "*T", wantName: "T", wantPtr: true},
		{input: "example.com/pkg.Type", wantImport: "example.com/pkg", wantName: "Type"},
		{input: "", wantErr: true},
		{input: "[]", wantErr: true},
		{input: "map", wantErr: true},
		{input: "chan", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := parseTypeName(tt.input)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantImport, got.importPath)
			assert.Equal(t, tt.wantName, got.name)
			assert.Equal(t, tt.wantPtr, got.pointer)
		})
	}
}

func TestParseInterfaceName(t *testing.T) {
	tests := []struct {
		input      string
		wantErr    bool
		wantImport string
		wantName   string
	}{
		{input: "error", wantName: "error"},
		{input: "context.Context", wantImport: "context", wantName: "Context"},
		{input: "net/http.Handler", wantImport: "net/http", wantName: "Handler"},
		{input: "*context.Context", wantErr: true},
		{input: "[]error", wantErr: true},
		{input: "", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			importPath, name, err := ParseInterfaceName(tt.input)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantImport, importPath)
			assert.Equal(t, tt.wantName, name)
		})
	}
}

func TestTypeNameMatches(t *testing.T) {
	tests := []struct {
		name    string
		typeStr string
		node    dst.Expr
		want    bool
	}{
		{
			name:    "builtin ident matches",
			typeStr: "error",
			node:    &dst.Ident{Name: "error", Path: ""},
			want:    true,
		},
		{
			name:    "builtin ident mismatch",
			typeStr: "error",
			node:    &dst.Ident{Name: "string", Path: ""},
			want:    false,
		},
		{
			name:    "selector matches",
			typeStr: "context.Context",
			node: &dst.SelectorExpr{
				X:   &dst.Ident{Name: "context", Path: ""},
				Sel: &dst.Ident{Name: "Context"},
			},
			want: true,
		},
		{
			name:    "selector package mismatch",
			typeStr: "io.Reader",
			node: &dst.SelectorExpr{
				X:   &dst.Ident{Name: "context", Path: ""},
				Sel: &dst.Ident{Name: "Reader"},
			},
			want: false,
		},
		{
			name:    "pointer matches",
			typeStr: "*http.Request",
			node: &dst.StarExpr{
				X: &dst.SelectorExpr{
					X:   &dst.Ident{Name: "http", Path: ""},
					Sel: &dst.Ident{Name: "Request"},
				},
			},
			want: true,
		},
		{
			name:    "pointer type does not match non-pointer",
			typeStr: "*T",
			node:    &dst.Ident{Name: "T", Path: ""},
			want:    false,
		},
		{
			name:    "non-pointer does not match pointer",
			typeStr: "T",
			node:    &dst.StarExpr{X: &dst.Ident{Name: "T", Path: ""}},
			want:    false,
		},
		{
			name:    "any matches empty interface",
			typeStr: "any",
			node:    &dst.InterfaceType{Methods: &dst.FieldList{}},
			want:    true,
		},
		{
			name:    "single type param matches",
			typeStr: "context.Context",
			node: &dst.IndexExpr{
				X:     &dst.SelectorExpr{X: &dst.Ident{Name: "context"}, Sel: &dst.Ident{Name: "Context"}},
				Index: &dst.Ident{Name: "T"},
			},
			want: true,
		},
		{
			name:    "multiple type params matches",
			typeStr: "Map",
			node: &dst.IndexListExpr{
				X:       &dst.Ident{Name: "Map"},
				Indices: []dst.Expr{&dst.Ident{Name: "K"}, &dst.Ident{Name: "V"}},
			},
			want: true,
		},
		{
			name:    "unsupported array type node returns false without panic",
			typeStr: "string",
			node:    &dst.ArrayType{Elt: &dst.Ident{Name: "string"}},
			want:    false,
		},
		{
			name:    "unsupported map type node returns false without panic",
			typeStr: "string",
			node:    &dst.MapType{Key: &dst.Ident{Name: "string"}, Value: &dst.Ident{Name: "int"}},
			want:    false,
		},
		{
			name:    "unsupported chan type node returns false without panic",
			typeStr: "int",
			node:    &dst.ChanType{Value: &dst.Ident{Name: "int"}},
			want:    false,
		},
		{
			name:    "unsupported func type node returns false without panic",
			typeStr: "error",
			node:    &dst.FuncType{},
			want:    false,
		},
		{
			name:    "variadic type does not match element type",
			typeStr: "string",
			node:    &dst.Ellipsis{Elt: &dst.Ident{Name: "string"}},
			want:    false,
		},
		{
			name:    "pointer to slice does not match element type",
			typeStr: "byte",
			node:    &dst.StarExpr{X: &dst.ArrayType{Elt: &dst.Ident{Name: "byte"}}},
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tn, err := parseTypeName(tt.typeStr)
			require.NoError(t, err)
			assert.Equal(t, tt.want, tn.matches(tt.node, nil))
		})
	}
}

// If ident.Path is populated, it should be used to match the type instead
// of the import path map.
func TestTypeNameMatches_PreResolvedIdentPath(t *testing.T) {
	node := &dst.SelectorExpr{
		X:   &dst.Ident{Name: "http", Path: "net/http"},
		Sel: &dst.Ident{Name: "Request"},
	}
	tn, err := parseTypeName("net/http.Request")
	require.NoError(t, err)

	t.Run("matches via ident.Path", func(t *testing.T) {
		imports := map[string]string{"http": "example.com/other/http"}
		assert.True(t, tn.matches(node, imports))
	})

	t.Run("mismatched import path does not match", func(t *testing.T) {
		other, parseErr := parseTypeName("example.com/other/http.Request")
		require.NoError(t, parseErr)
		assert.False(t, other.matches(node, nil))
	})
}

func TestTypeNameMatches_FullyQualifiedMultiSegmentImport(t *testing.T) {
	node := &dst.StarExpr{
		X: &dst.SelectorExpr{
			X:   &dst.Ident{Name: "http"},
			Sel: &dst.Ident{Name: "Request"},
		},
	}

	tn, err := parseTypeName("*net/http.Request")
	require.NoError(t, err)

	t.Run("no import context falls back to path-tail match", func(t *testing.T) {
		assert.True(t, tn.matches(node, nil))
	})

	t.Run("resolved import context matches", func(t *testing.T) {
		imports := map[string]string{"http": "net/http"}
		assert.True(t, tn.matches(node, imports))
	})

	t.Run("import context resolving to a different package does not match", func(t *testing.T) {
		// "http" is aliased to an unrelated package in this (contrived) file;
		// the real import path wins over the bare identifier text.
		imports := map[string]string{"http": "example.com/other/http"}
		assert.False(t, tn.matches(node, imports))
	})
}

// TestTypeNameMatches_ImportAliasResolution covers cases the path-tail
// fallback cannot handle correctly on its own: an explicit import alias, and
// two distinct import paths that share a last path segment.
func TestTypeNameMatches_ImportAliasResolution(t *testing.T) {
	t.Run("explicit alias resolves correctly", func(t *testing.T) {
		// import althttp "net/http"; func f(r *althttp.Request)
		node := &dst.StarExpr{
			X: &dst.SelectorExpr{X: &dst.Ident{Name: "althttp"}, Sel: &dst.Ident{Name: "Request"}},
		}
		tn, err := parseTypeName("*net/http.Request")
		require.NoError(t, err)

		imports := map[string]string{"althttp": "net/http"}
		assert.True(t, tn.matches(node, imports))

		// Without import context, the tail fallback can't know "althttp" means
		// net/http, so it correctly declines to match rather than guessing.
		assert.False(t, tn.matches(node, nil))
	})

	t.Run("colliding last path segments are disambiguated", func(t *testing.T) {
		// Both html/template and text/template default to the local name
		// "template"; only the file's actual import decides which one a
		// "template.Template" reference in that file means.
		node := &dst.SelectorExpr{X: &dst.Ident{Name: "template"}, Sel: &dst.Ident{Name: "Template"}}

		textTemplate, err := parseTypeName("text/template.Template")
		require.NoError(t, err)
		htmlTemplate, err := parseTypeName("html/template.Template")
		require.NoError(t, err)

		importsText := map[string]string{"template": "text/template"}
		assert.True(t, textTemplate.matches(node, importsText))
		assert.False(t, htmlTemplate.matches(node, importsText))

		importsHTML := map[string]string{"template": "html/template"}
		assert.False(t, textTemplate.matches(node, importsHTML))
		assert.True(t, htmlTemplate.matches(node, importsHTML))
	})
}

// TestTypeNameMatches_StrictImportContext covers the case where the file's
// imports are known but the qualifying identifier isn't one of them. The
// path-tail fallback must not run there: it would match an identifier the file
// never imported under that path (#1271).
func TestTypeNameMatches_StrictImportContext(t *testing.T) {
	t.Run("same-tail import of a different path does not match", func(t *testing.T) {
		// ResolvedImportAliasMap drops this unaliased import because nothing
		// resolves its package name, so "http" is absent from the map even
		// though the file does import a package whose tail is "http".
		p := NewAstParser()
		file, err := p.ParseSource(`package main

import "example.com/legacy/http"

func f(r *http.Request) {}
`)
		require.NoError(t, err)

		imports := ResolvedImportAliasMap(file, nil)
		require.NotNil(t, imports)
		require.Empty(t, imports)

		matched, err := MatchesTypeName(firstParamType(t, file), "*net/http.Request", imports)
		require.NoError(t, err)
		assert.False(t, matched, "net/http.Request must not match example.com/legacy/http.Request")
	})

	t.Run("identifier absent from a known import map does not match", func(t *testing.T) {
		node := &dst.SelectorExpr{X: &dst.Ident{Name: "http"}, Sel: &dst.Ident{Name: "Request"}}
		tn, err := parseTypeName("net/http.Request")
		require.NoError(t, err)

		// Non-nil but without "http": the file's imports are known, and "http"
		// isn't one of them.
		assert.False(t, tn.matches(node, map[string]string{"fmt": "fmt"}))
		assert.False(t, tn.matches(node, map[string]string{}))
	})

	t.Run("nil import map still falls back to the path tail", func(t *testing.T) {
		node := &dst.SelectorExpr{X: &dst.Ident{Name: "http"}, Sel: &dst.Ident{Name: "Request"}}
		tn, err := parseTypeName("net/http.Request")
		require.NoError(t, err)

		assert.True(t, tn.matches(node, nil))
	})
}

// firstParamType returns the type expression of the first parameter of the
// first function declared in file.
func firstParamType(t *testing.T, file *dst.File) dst.Expr {
	t.Helper()
	for _, decl := range file.Decls {
		fn, ok := decl.(*dst.FuncDecl)
		if !ok || fn.Type.Params == nil || len(fn.Type.Params.List) == 0 {
			continue
		}
		return fn.Type.Params.List[0].Type
	}
	t.Fatal("no function with parameters in file")
	return nil
}

func TestFileImports(t *testing.T) {
	t.Run("nil file imports nothing", func(t *testing.T) {
		assert.False(t, FileImports(nil, "net/http"))
	})

	t.Run("finds an import with any import name", func(t *testing.T) {
		file, err := NewAstParser().ParseSource(`package main

import (
	"net/http"
	tpl "text/template"
	_ "unsafe"
	. "fmt"
)
`)
		require.NoError(t, err)

		for _, path := range []string{"net/http", "text/template", "unsafe", "fmt"} {
			assert.True(t, FileImports(file, path), path)
		}
		assert.False(t, FileImports(file, "net"))
		assert.False(t, FileImports(file, "html/template"))
	})

	t.Run("reads the import declarations of a file without file.Imports", func(t *testing.T) {
		file := &dst.File{
			Name: dst.NewIdent("main"),
			Decls: []dst.Decl{
				ImportDecl("", "net/http"),
			},
		}
		assert.True(t, FileImports(file, "net/http"))
		assert.False(t, FileImports(file, "fmt"))
	})
}

func TestFileDotImports(t *testing.T) {
	t.Run("nil file dot-imports nothing", func(t *testing.T) {
		assert.False(t, FileDotImports(nil, "net/http"))
	})

	t.Run("only a dot import of the exact path matches", func(t *testing.T) {
		file, err := NewAstParser().ParseSource(`package main

import (
	"net/http"
	tpl "text/template"
	_ "unsafe"
	. "fmt"
)
`)
		require.NoError(t, err)

		assert.True(t, FileDotImports(file, "fmt"))
		assert.False(t, FileDotImports(file, "net/http"), "a plain import does not dot-import its path")
		assert.False(t, FileDotImports(file, "text/template"), "an aliased import does not dot-import its path")
		assert.False(t, FileDotImports(file, "unsafe"), "a blank import does not dot-import its path")
		assert.False(t, FileDotImports(file, "html/template"))
	})

	t.Run("reads the import declarations of a file without file.Imports", func(t *testing.T) {
		file := &dst.File{
			Name: dst.NewIdent("main"),
			Decls: []dst.Decl{
				ImportDecl(".", "fmt"),
			},
		}
		assert.True(t, FileDotImports(file, "fmt"))
		assert.False(t, FileDotImports(file, "net/http"))
	})
}

func TestDotImportedPaths(t *testing.T) {
	t.Run("nil file dot-imports nothing", func(t *testing.T) {
		assert.Empty(t, DotImportedPaths(nil))
	})

	t.Run("collects every dot-imported path, skipping plain, aliased, and blank imports", func(t *testing.T) {
		file, err := NewAstParser().ParseSource(`package main

import (
	"net/http"
	tpl "text/template"
	_ "unsafe"
	. "fmt"
	. "io"
)
`)
		require.NoError(t, err)

		assert.Equal(t, map[string]bool{"fmt": true, "io": true}, DotImportedPaths(file))
	})
}

func TestImportAliasMap(t *testing.T) {
	t.Run("nil file returns nil", func(t *testing.T) {
		assert.Nil(t, ImportAliasMap(nil, nil))
	})

	t.Run("resolves default and aliased imports, skips blank and dot imports", func(t *testing.T) {
		p := NewAstParser()
		file, err := p.ParseSource(`package main

import (
	"net/http"
	althttp "net/http"
	_ "unsafe"
	. "fmt"
)

func f(r *http.Request, r2 *althttp.Request) {}
`)
		require.NoError(t, err)

		imports := ImportAliasMap(file, nil)
		assert.Len(t, imports, 2)
		assert.Equal(t, "net/http", imports["http"])
		assert.Equal(t, "net/http", imports["althttp"])
		assert.NotContains(t, imports, "_")
		assert.NotContains(t, imports, ".")
	})

	t.Run("module version suffix is not the package name", func(t *testing.T) {
		p := NewAstParser()
		file, err := p.ParseSource(`package main

import (
	"github.com/golang-jwt/jwt/v5"
	"gopkg.in/yaml.v3"
)

func f(t *jwt.Token, n *yaml.Node) {}
`)
		require.NoError(t, err)

		imports := ImportAliasMap(file, nil)
		assert.Equal(t, "github.com/golang-jwt/jwt/v5", imports["jwt"])
		assert.Equal(t, "gopkg.in/yaml.v3", imports["yaml"])
	})

	t.Run("distinct modules sharing a version suffix do not collide", func(t *testing.T) {
		p := NewAstParser()
		file, err := p.ParseSource(`package main

import (
	"github.com/a/foo/v2"
	"github.com/b/bar/v2"
)

func f(x *foo.T, y *bar.T) {}
`)
		require.NoError(t, err)

		imports := ImportAliasMap(file, nil)
		assert.Len(t, imports, 2)
		assert.Equal(t, "github.com/a/foo/v2", imports["foo"])
		assert.Equal(t, "github.com/b/bar/v2", imports["bar"])
	})

	t.Run("package name unrelated to import path is not resolved by convention", func(t *testing.T) {
		// github.com/redis/go-redis/v9 declares package "redis", not "go-redis".
		p := NewAstParser()
		file, err := p.ParseSource(`package main

import "github.com/redis/go-redis/v9"

func f(c *redis.Client) {}
`)
		require.NoError(t, err)

		imports := ImportAliasMap(file, nil)
		assert.NotContains(t, imports, "redis")
		assert.Equal(t, "github.com/redis/go-redis/v9", imports["go-redis"])
	})

	t.Run("resolvedNames resolves a package name unrelated to its import path", func(t *testing.T) {
		// This test uses the same fixture, with the real name supplied.
		// The import must be keyed by "redis", not the guessed
		// "go-redis".
		p := NewAstParser()
		file, err := p.ParseSource(`package main

import "github.com/redis/go-redis/v9"

func f(c *redis.Client) {}
`)
		require.NoError(t, err)

		resolvedNames := map[string]string{"github.com/redis/go-redis/v9": "redis"}
		imports := ImportAliasMap(file, resolvedNames)
		assert.Equal(t, "github.com/redis/go-redis/v9", imports["redis"])
		assert.NotContains(t, imports, "go-redis")
	})

	t.Run("resolvedNames miss falls back to the guess", func(t *testing.T) {
		p := NewAstParser()
		file, err := p.ParseSource(`package main

import "github.com/redis/go-redis/v9"

func f(c *redis.Client) {}
`)
		require.NoError(t, err)

		resolvedNames := map[string]string{"example.com/unrelated": "whatever"}
		imports := ImportAliasMap(file, resolvedNames)
		assert.Equal(t, "github.com/redis/go-redis/v9", imports["go-redis"])
	})

	t.Run("explicit alias in the file always wins over resolvedNames", func(t *testing.T) {
		p := NewAstParser()
		file, err := p.ParseSource(`package main

import goredis "github.com/redis/go-redis/v9"

func f(c *goredis.Client) {}
`)
		require.NoError(t, err)

		resolvedNames := map[string]string{"github.com/redis/go-redis/v9": "redis"}
		imports := ImportAliasMap(file, resolvedNames)
		assert.Equal(t, "github.com/redis/go-redis/v9", imports["goredis"])
		assert.NotContains(t, imports, "redis")
	})

	t.Run("v-prefixed last segment that is not a version suffix is preserved", func(t *testing.T) {
		// "vault" starts with 'v' like a version suffix, but the rest isn't
		// digits, so it must be treated as the package name, not stripped.
		p := NewAstParser()
		file, err := p.ParseSource(`package main

import "github.com/hashicorp/vault"

func f(c *vault.Client) {}
`)
		require.NoError(t, err)

		imports := ImportAliasMap(file, nil)
		assert.Equal(t, "github.com/hashicorp/vault", imports["vault"])
	})

	t.Run("import spec with a nil path is skipped", func(t *testing.T) {
		file := &dst.File{Imports: []*dst.ImportSpec{
			{Path: nil},
			{Path: &dst.BasicLit{Value: `"net/http"`}},
		}}

		imports := ImportAliasMap(file, nil)
		assert.Len(t, imports, 1)
		assert.Equal(t, "net/http", imports["http"])
	})

	t.Run("import spec with an unquotable path is skipped", func(t *testing.T) {
		file := &dst.File{Imports: []*dst.ImportSpec{
			{Path: &dst.BasicLit{Value: "not-a-quoted-string"}},
			{Path: &dst.BasicLit{Value: `"net/http"`}},
		}}

		imports := ImportAliasMap(file, nil)
		assert.Len(t, imports, 1)
		assert.Equal(t, "net/http", imports["http"])
	})

	t.Run("resolves imports from Decls when Imports slice is empty", func(t *testing.T) {
		file := &dst.File{
			Decls: []dst.Decl{
				&dst.GenDecl{
					Tok: token.IMPORT,
					Specs: []dst.Spec{
						&dst.ImportSpec{
							Path: &dst.BasicLit{Value: `"net/http"`},
						},
						&dst.ImportSpec{
							Name: &dst.Ident{Name: "althttp"},
							Path: &dst.BasicLit{Value: `"net/http"`},
						},
					},
				},
				&dst.GenDecl{
					Tok: token.VAR,
				},
			},
		}

		imports := ImportAliasMap(file, nil)
		assert.Len(t, imports, 2)
		assert.Equal(t, "net/http", imports["http"])
		assert.Equal(t, "net/http", imports["althttp"])
	})

	t.Run("Imports takes precedence when both Imports and Decls contain specs", func(t *testing.T) {
		file := &dst.File{
			Imports: []*dst.ImportSpec{
				{Path: &dst.BasicLit{Value: `"net/http"`}},
			},
			Decls: []dst.Decl{
				&dst.GenDecl{
					Tok: token.IMPORT,
					Specs: []dst.Spec{
						&dst.ImportSpec{
							Name: &dst.Ident{Name: "ignored"},
							Path: &dst.BasicLit{Value: `"other/pkg"`},
						},
					},
				},
			},
		}

		imports := ImportAliasMap(file, nil)
		assert.Len(t, imports, 1)
		assert.Equal(t, "net/http", imports["http"])
		assert.NotContains(t, imports, "ignored")
	})

	t.Run("empty resolvedNames value falls back to guess", func(t *testing.T) {
		file := &dst.File{Imports: []*dst.ImportSpec{{Path: &dst.BasicLit{Value: `"net/http"`}}}}
		assert.Equal(t, map[string]string{"http": "net/http"},
			ImportAliasMap(file, map[string]string{"net/http": ""}))
		assert.Empty(t, ResolvedImportAliasMap(file, map[string]string{"net/http": ""}))
	})

	t.Run("two unaliased imports colliding on default alias are omitted", func(t *testing.T) {
		file := &dst.File{
			Imports: []*dst.ImportSpec{
				{Path: &dst.BasicLit{Value: `"text/template"`}},
				{Path: &dst.BasicLit{Value: `"html/template"`}},
				{Path: &dst.BasicLit{Value: `"net/http"`}},
			},
		}

		imports := ImportAliasMap(file, nil)
		assert.Equal(t, map[string]string{"http": "net/http"}, imports)
	})

	t.Run("three unaliased imports colliding on default alias stay omitted", func(t *testing.T) {
		file := &dst.File{
			Imports: []*dst.ImportSpec{
				{Path: &dst.BasicLit{Value: `"example.com/a/foo"`}},
				{Path: &dst.BasicLit{Value: `"example.com/b/foo"`}},
				{Path: &dst.BasicLit{Value: `"example.com/c/foo"`}},
			},
		}

		imports := ImportAliasMap(file, nil)
		assert.NotNil(t, imports)
		assert.Empty(t, imports)
	})

	t.Run("duplicate unaliased import of the same path is preserved", func(t *testing.T) {
		file := &dst.File{
			Imports: []*dst.ImportSpec{
				{Path: &dst.BasicLit{Value: `"net/http"`}},
				{Path: &dst.BasicLit{Value: `"net/http"`}},
			},
		}

		imports := ImportAliasMap(file, nil)
		assert.Equal(t, map[string]string{"http": "net/http"}, imports)
	})

	t.Run("explicit alias wins over colliding guessed default alias in either order", func(t *testing.T) {
		explicitFirst := &dst.File{
			Imports: []*dst.ImportSpec{
				{Name: &dst.Ident{Name: "foo"}, Path: &dst.BasicLit{Value: `"example.com/x"`}},
				{Path: &dst.BasicLit{Value: `"example.com/y/foo"`}},
			},
		}
		assert.Equal(t, map[string]string{"foo": "example.com/x"}, ImportAliasMap(explicitFirst, nil))

		guessedFirst := &dst.File{
			Imports: []*dst.ImportSpec{
				{Path: &dst.BasicLit{Value: `"example.com/y/foo"`}},
				{Name: &dst.Ident{Name: "foo"}, Path: &dst.BasicLit{Value: `"example.com/x"`}},
			},
		}
		assert.Equal(t, map[string]string{"foo": "example.com/x"}, ImportAliasMap(guessedFirst, nil))

		twoGuessedThenExplicit := &dst.File{
			Imports: []*dst.ImportSpec{
				{Path: &dst.BasicLit{Value: `"example.com/a/foo"`}},
				{Path: &dst.BasicLit{Value: `"example.com/b/foo"`}},
				{Name: &dst.Ident{Name: "foo"}, Path: &dst.BasicLit{Value: `"example.com/x"`}},
			},
		}
		assert.Equal(t, map[string]string{"foo": "example.com/x"}, ImportAliasMap(twoGuessedThenExplicit, nil))
	})

	t.Run("two colliding explicit aliases are omitted and stay poisoned", func(t *testing.T) {
		file := &dst.File{
			Imports: []*dst.ImportSpec{
				{Name: &dst.Ident{Name: "foo"}, Path: &dst.BasicLit{Value: `"example.com/a"`}},
				{Name: &dst.Ident{Name: "foo"}, Path: &dst.BasicLit{Value: `"example.com/b"`}},
				{Name: &dst.Ident{Name: "foo"}, Path: &dst.BasicLit{Value: `"example.com/c"`}},
			},
		}

		imports := ImportAliasMap(file, nil)
		assert.NotNil(t, imports)
		assert.Empty(t, imports)
	})

	t.Run("guessed entry after resolved conflict does not repopulate alias", func(t *testing.T) {
		file := &dst.File{
			Imports: []*dst.ImportSpec{
				{Name: &dst.Ident{Name: "foo"}, Path: &dst.BasicLit{Value: `"example.com/a"`}},
				{Name: &dst.Ident{Name: "foo"}, Path: &dst.BasicLit{Value: `"example.com/b"`}},
				{Path: &dst.BasicLit{Value: `"example.com/c/foo"`}},
			},
		}

		imports := ImportAliasMap(file, nil)
		assert.NotNil(t, imports)
		assert.Empty(t, imports)
	})

	t.Run("resolvedNames disambiguates imports with identical path tails", func(t *testing.T) {
		file := &dst.File{
			Imports: []*dst.ImportSpec{
				{Path: &dst.BasicLit{Value: `"example.com/a/foo"`}},
				{Path: &dst.BasicLit{Value: `"example.com/b/foo"`}},
			},
		}
		resolvedNames := map[string]string{
			"example.com/a/foo": "afoo",
			"example.com/b/foo": "foo",
		}

		imports := ImportAliasMap(file, resolvedNames)
		assert.Equal(t, map[string]string{
			"afoo": "example.com/a/foo",
			"foo":  "example.com/b/foo",
		}, imports)
	})

	t.Run("resolvedNames wins over colliding guessed default alias in either order", func(t *testing.T) {
		resolvedNames := map[string]string{
			"example.com/a/foo": "foo",
		}
		resolvedFirst := &dst.File{
			Imports: []*dst.ImportSpec{
				{Path: &dst.BasicLit{Value: `"example.com/a/foo"`}},
				{Path: &dst.BasicLit{Value: `"example.com/b/foo"`}},
			},
		}
		assert.Equal(t, map[string]string{"foo": "example.com/a/foo"}, ImportAliasMap(resolvedFirst, resolvedNames))

		guessedFirst := &dst.File{
			Imports: []*dst.ImportSpec{
				{Path: &dst.BasicLit{Value: `"example.com/b/foo"`}},
				{Path: &dst.BasicLit{Value: `"example.com/a/foo"`}},
			},
		}
		assert.Equal(t, map[string]string{"foo": "example.com/a/foo"}, ImportAliasMap(guessedFirst, resolvedNames))
	})

	t.Run("parsed source colliding guesses do not match", func(t *testing.T) {
		file, err := NewAstParser().ParseSource(`package main

import (
	"text/template"
	"html/template"
)

func f(t template.Template) {}
`)
		require.NoError(t, err)
		assert.NotContains(t, ImportAliasMap(file, nil), "template")
	})

	t.Run("colliding guessed aliases in synthetic AST do not match", func(t *testing.T) {
		file := &dst.File{
			Imports: []*dst.ImportSpec{
				{Path: &dst.BasicLit{Value: `"text/template"`}},
				{Path: &dst.BasicLit{Value: `"html/template"`}},
			},
		}
		node := &dst.SelectorExpr{X: &dst.Ident{Name: "template"}, Sel: &dst.Ident{Name: "Template"}}
		imports := ImportAliasMap(file, nil)

		textMatched, err := MatchesTypeName(node, "text/template.Template", imports)
		require.NoError(t, err)
		assert.False(t, textMatched)

		htmlMatched, err := MatchesTypeName(node, "html/template.Template", imports)
		require.NoError(t, err)
		assert.False(t, htmlMatched)
	})
}

func TestResolvedImportAliasMap(t *testing.T) {
	t.Run("nil file returns nil", func(t *testing.T) {
		assert.Nil(t, ResolvedImportAliasMap(nil, nil))
	})

	t.Run("unaliased import with no resolvedNames entry is omitted, not guessed", func(t *testing.T) {
		p := NewAstParser()
		file, err := p.ParseSource(`package main

import "github.com/redis/go-redis/v9"

func f(c *redis.Client) {}
`)
		require.NoError(t, err)

		imports := ResolvedImportAliasMap(file, nil)
		assert.Empty(t, imports)
	})

	t.Run("resolvedNames hit is kept", func(t *testing.T) {
		p := NewAstParser()
		file, err := p.ParseSource(`package main

import "github.com/redis/go-redis/v9"

func f(c *redis.Client) {}
`)
		require.NoError(t, err)

		resolvedNames := map[string]string{"github.com/redis/go-redis/v9": "redis"}
		imports := ResolvedImportAliasMap(file, resolvedNames)
		assert.Equal(t, "github.com/redis/go-redis/v9", imports["redis"])
	})

	t.Run("explicit alias in the file is kept even without resolvedNames", func(t *testing.T) {
		p := NewAstParser()
		file, err := p.ParseSource(`package main

import goredis "github.com/redis/go-redis/v9"

func f(c *goredis.Client) {}
`)
		require.NoError(t, err)

		imports := ResolvedImportAliasMap(file, nil)
		assert.Equal(t, "github.com/redis/go-redis/v9", imports["goredis"])
	})

	t.Run("unaliased import matching guess is kept via resolvedNames", func(t *testing.T) {
		p := NewAstParser()
		file, err := p.ParseSource(`package main

import "net/http"

func f(r *http.Request) {}
`)
		require.NoError(t, err)

		resolvedNames := map[string]string{"net/http": "http"}
		imports := ResolvedImportAliasMap(file, resolvedNames)
		assert.Equal(t, "net/http", imports["http"])
	})

	t.Run("unaliased import with no resolvedNames table at all is omitted", func(t *testing.T) {
		p := NewAstParser()
		file, err := p.ParseSource(`package main

import "net/http"

func f(r *http.Request) {}
`)
		require.NoError(t, err)

		assert.Empty(t, ResolvedImportAliasMap(file, nil))
	})

	t.Run("colliding resolvedNames entries are omitted and stay poisoned", func(t *testing.T) {
		file := &dst.File{
			Imports: []*dst.ImportSpec{
				{Path: &dst.BasicLit{Value: `"example.com/a"`}},
				{Path: &dst.BasicLit{Value: `"example.com/b"`}},
				{Path: &dst.BasicLit{Value: `"example.com/c"`}},
				{Path: &dst.BasicLit{Value: `"net/http"`}},
			},
		}
		resolvedNames := map[string]string{
			"example.com/a": "foo",
			"example.com/b": "foo",
			"example.com/c": "foo",
			"net/http":      "http",
		}

		imports := ResolvedImportAliasMap(file, resolvedNames)
		assert.Equal(t, map[string]string{"http": "net/http"}, imports)
	})

	t.Run("explicit alias colliding with resolvedNames on different path is omitted", func(t *testing.T) {
		resolvedNames := map[string]string{"example.com/b": "foo"}

		explicitFirst := &dst.File{
			Imports: []*dst.ImportSpec{
				{Name: &dst.Ident{Name: "foo"}, Path: &dst.BasicLit{Value: `"example.com/a"`}},
				{Path: &dst.BasicLit{Value: `"example.com/b"`}},
			},
		}
		assert.Empty(t, ResolvedImportAliasMap(explicitFirst, resolvedNames))

		resolvedFirst := &dst.File{
			Imports: []*dst.ImportSpec{
				{Path: &dst.BasicLit{Value: `"example.com/b"`}},
				{Name: &dst.Ident{Name: "foo"}, Path: &dst.BasicLit{Value: `"example.com/a"`}},
			},
		}
		assert.Empty(t, ResolvedImportAliasMap(resolvedFirst, resolvedNames))
	})

	t.Run("duplicate resolved import of the same path is preserved", func(t *testing.T) {
		file := &dst.File{
			Imports: []*dst.ImportSpec{
				{Path: &dst.BasicLit{Value: `"example.com/a"`}},
				{Path: &dst.BasicLit{Value: `"example.com/a"`}},
			},
		}
		resolvedNames := map[string]string{"example.com/a": "foo"}

		assert.Equal(t, map[string]string{"foo": "example.com/a"}, ResolvedImportAliasMap(file, resolvedNames))
	})
}

func TestDefaultImportAlias(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{input: "net/http", want: "http"},
		{input: "fmt", want: "fmt"},
		{input: "github.com/golang-jwt/jwt/v5", want: "jwt"},
		{input: "github.com/example/pkg/v2", want: "pkg"},
		{input: "gopkg.in/yaml.v3", want: "yaml"},
		{input: "gopkg.in/go-playground/validator.v9", want: "validator"},
		{input: "github.com/hashicorp/vault", want: "vault"},
		{input: "github.com/redis/go-redis/v9", want: "go-redis"},
		{input: "example.com/foo/v10", want: "foo"},
		{input: "yaml.v2", want: "yaml"},
		{input: "v2", want: "v2"},
		{input: "./v2", want: ""},
		{input: "/v2", want: ""},
		{input: "", want: ""},
		{input: ".", want: ""},
		{input: "/", want: ""},
		{input: "   ", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := defaultImportAlias(tt.input)
			assert.Equal(t, tt.want, got)
		})
	}
}

func mustContains(t *testing.T, fields *dst.FieldList, typeStr string) bool {
	t.Helper()
	ok, err := fieldListContainsType(fields, typeStr, nil)
	require.NoError(t, err)
	return ok
}

func TestFieldListContainsType(t *testing.T) {
	fields := &dst.FieldList{
		List: []*dst.Field{
			{Type: &dst.Ident{Name: "string"}},
			{
				Type: &dst.SelectorExpr{
					X:   &dst.Ident{Name: "context"},
					Sel: &dst.Ident{Name: "Context"},
				},
			},
			{Type: &dst.Ident{Name: "error"}},
			{Type: &dst.ArrayType{Elt: &dst.Ident{Name: "byte"}}},
			{Type: &dst.MapType{Key: &dst.Ident{Name: "string"}, Value: &dst.Ident{Name: "string"}}},
		},
	}

	assert.True(t, mustContains(t, fields, "string"))
	assert.True(t, mustContains(t, fields, "context.Context"))
	assert.True(t, mustContains(t, fields, "error"))
	assert.False(t, mustContains(t, fields, "int"))
	assert.False(t, mustContains(t, fields, "io.Reader"))
	// "Contains" is list-level: []byte is not byte, and map[string]string is
	// not matched by looking inside the map.
	assert.False(t, mustContains(t, fields, "byte"))
	assert.False(t, mustContains(t, nil, "error"))
	assert.False(t, mustContains(t, &dst.FieldList{}, "error"))

	_, err := fieldListContainsType(fields, "[]", nil)
	assert.Error(t, err)
}

func TestMatchesTypeName(t *testing.T) {
	ctxType := &dst.SelectorExpr{
		X:   &dst.Ident{Name: "context"},
		Sel: &dst.Ident{Name: "Context"},
	}

	matched, err := MatchesTypeName(ctxType, "context.Context", nil)
	require.NoError(t, err)
	assert.True(t, matched)

	matched, err = MatchesTypeName(ctxType, "io.Reader", nil)
	require.NoError(t, err)
	assert.False(t, matched)

	_, err = MatchesTypeName(ctxType, "[]", nil)
	assert.Error(t, err)
}

func TestMatchesTypeName_UnsupportedNodeDoesNotMatch(t *testing.T) {
	sliceType := &dst.ArrayType{Elt: &dst.Ident{Name: "byte"}}

	matched, err := MatchesTypeName(sliceType, "context.Context", nil)
	require.NoError(t, err)
	assert.False(t, matched)
}

func TestGoASTImportAliasMap(t *testing.T) {
	aliases, imported, dotImported := GoASTImportAliasMap(nil, nil)
	assert.Nil(t, aliases)
	assert.Nil(t, imported)
	assert.Nil(t, dotImported)

	src := `package p

import (
	"fmt"
	h "net/http"
	_ "database/sql"
	. "strings"
	"example.com/custom/v2"
)
`
	fset := token.NewFileSet()
	file, err := goparser.ParseFile(fset, "p.go", src, goparser.ImportsOnly)
	require.NoError(t, err)
	file.Imports = append(file.Imports, &goast.ImportSpec{})

	aliases, imported, dotImported = GoASTImportAliasMap(file, map[string]string{
		"example.com/custom/v2": "custom",
	})
	assert.Equal(t, map[string]string{
		"fmt":    "fmt",
		"h":      "net/http",
		"custom": "example.com/custom/v2",
	}, aliases)
	assert.True(t, imported["fmt"])
	assert.True(t, imported["net/http"])
	assert.True(t, imported["database/sql"])
	assert.True(t, imported["strings"])
	assert.True(t, imported["example.com/custom/v2"])
	assert.Equal(t, map[string]bool{"strings": true}, dotImported)

	t.Run("colliding resolvedNames entries omit alias on go/ast path", func(t *testing.T) {
		resolvedFile := &goast.File{Imports: []*goast.ImportSpec{
			{Path: &goast.BasicLit{Value: `"example.com/a"`}},
			{Path: &goast.BasicLit{Value: `"example.com/b"`}},
		}}
		gotAliases, gotImported, _ := GoASTImportAliasMap(resolvedFile,
			map[string]string{"example.com/a": "foo", "example.com/b": "foo"})
		assert.Empty(t, gotAliases)
		assert.Len(t, gotImported, 2)
	})

	t.Run("colliding unaliased imports omit alias but keep imported set", func(t *testing.T) {
		collidingFile := &goast.File{
			Imports: []*goast.ImportSpec{
				{Path: &goast.BasicLit{Value: `"text/template"`}},
				{Path: &goast.BasicLit{Value: `"html/template"`}},
				{Path: &goast.BasicLit{Value: `"example.com/other/template"`}},
				{Name: &goast.Ident{Name: "."}, Path: &goast.BasicLit{Value: `"fmt"`}},
				{Path: &goast.BasicLit{Value: `"net/http"`}},
			},
		}

		gotAliases, gotImported, gotDotImported := GoASTImportAliasMap(collidingFile, nil)
		assert.Equal(t, map[string]string{"http": "net/http"}, gotAliases)
		assert.Equal(t, map[string]bool{
			"text/template":              true,
			"html/template":              true,
			"example.com/other/template": true,
			"fmt":                        true,
			"net/http":                   true,
		}, gotImported)
		assert.Equal(t, map[string]bool{"fmt": true}, gotDotImported)
	})

	t.Run("explicit alias wins over colliding guessed default alias in either order", func(t *testing.T) {
		explicitFirst := &goast.File{
			Imports: []*goast.ImportSpec{
				{Name: &goast.Ident{Name: "foo"}, Path: &goast.BasicLit{Value: `"example.com/x"`}},
				{Path: &goast.BasicLit{Value: `"example.com/y/foo"`}},
			},
		}
		gotAliases, gotImported, _ := GoASTImportAliasMap(explicitFirst, nil)
		assert.Equal(t, map[string]string{"foo": "example.com/x"}, gotAliases)
		assert.Equal(t, map[string]bool{"example.com/x": true, "example.com/y/foo": true}, gotImported)

		guessedFirst := &goast.File{
			Imports: []*goast.ImportSpec{
				{Path: &goast.BasicLit{Value: `"example.com/y/foo"`}},
				{Name: &goast.Ident{Name: "foo"}, Path: &goast.BasicLit{Value: `"example.com/x"`}},
			},
		}
		gotAliases, gotImported, _ = GoASTImportAliasMap(guessedFirst, nil)
		assert.Equal(t, map[string]string{"foo": "example.com/x"}, gotAliases)
		assert.Equal(t, map[string]bool{"example.com/x": true, "example.com/y/foo": true}, gotImported)
	})

	t.Run("duplicate import of same path is preserved", func(t *testing.T) {
		dupFile := &goast.File{
			Imports: []*goast.ImportSpec{
				{Path: &goast.BasicLit{Value: `"net/http"`}},
				{Path: &goast.BasicLit{Value: `"net/http"`}},
			},
		}
		gotAliases, gotImported, _ := GoASTImportAliasMap(dupFile, nil)
		assert.Equal(t, map[string]string{"http": "net/http"}, gotAliases)
		assert.Equal(t, map[string]bool{"net/http": true}, gotImported)
	})
}

func TestMatchesTypeName_Parenthesized(t *testing.T) {
	imports := map[string]string{"http": "net/http"}
	tests := []struct {
		name   string
		filter string
		source string
		want   bool
	}{
		{
			name:   "parenthesized builtin",
			filter: "byte",
			source: "(byte)",
			want:   true,
		},
		{
			name:   "parenthesized pointer",
			filter: "*net/http.Request",
			source: "(*http.Request)",
			want:   true,
		},
		{
			name:   "pointer to parenthesized selector",
			filter: "*net/http.Request",
			source: "*(http.Request)",
			want:   true,
		},
		{
			name:   "parenthesized non-pointer does not match pointer filter",
			filter: "*net/http.Request",
			source: "(http.Request)",
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			matched, err := MatchesTypeName(typeOf(t, tt.source), tt.filter, imports)
			require.NoError(t, err)
			assert.Equal(t, tt.want, matched)
		})
	}
}

func TestMatchesTypeName_EmptyInterfacePointer(t *testing.T) {
	tests := []struct {
		name   string
		filter string
		source string
		want   bool
	}{
		{
			name:   "pointer any filter does not match non-pointer empty interface",
			filter: "*any",
			source: "interface{}",
			want:   false,
		},
		{
			name:   "pointer any filter matches pointer to empty interface",
			filter: "*any",
			source: "*interface{}",
			want:   true,
		},
		{
			name:   "pointer any filter does not match non-pointer any",
			filter: "*any",
			source: "any",
			want:   false,
		},
		{
			name:   "pointer empty interface filter does not match non-pointer empty interface",
			filter: "*interface{}",
			source: "interface{}",
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			matched, err := MatchesTypeName(typeOf(t, tt.source), tt.filter, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.want, matched)
		})
	}

	t.Run("nil interface Methods does not panic", func(t *testing.T) {
		node := &dst.InterfaceType{}
		matched, err := MatchesTypeName(node, "any", nil)
		require.NoError(t, err)
		assert.True(t, matched)

		matched, err = MatchesTypeName(node, "*any", nil)
		require.NoError(t, err)
		assert.False(t, matched)
	})
}

func BenchmarkImportAliasMap_CollidingImports(b *testing.B) {
	file := &dst.File{
		Imports: []*dst.ImportSpec{
			{Path: &dst.BasicLit{Value: `"context"`}},
			{Path: &dst.BasicLit{Value: `"fmt"`}},
			{Path: &dst.BasicLit{Value: `"net/http"`}},
			{Path: &dst.BasicLit{Value: `"text/template"`}},
			{Path: &dst.BasicLit{Value: `"html/template"`}},
			{Path: &dst.BasicLit{Value: `"example.com/a/foo"`}},
			{Path: &dst.BasicLit{Value: `"example.com/b/foo"`}},
			{Name: &dst.Ident{Name: "foo"}, Path: &dst.BasicLit{Value: `"example.com/x"`}},
			{Path: &dst.BasicLit{Value: `"example.com/r1"`}},
			{Path: &dst.BasicLit{Value: `"example.com/r2"`}},
		},
	}
	resolvedNames := map[string]string{
		"example.com/r1": "bar",
		"example.com/r2": "bar",
	}

	b.ReportAllocs()
	for b.Loop() {
		got := ImportAliasMap(file, resolvedNames)
		if len(got) != 4 {
			b.Fatalf("unexpected alias map size: %d", len(got))
		}
	}
}
