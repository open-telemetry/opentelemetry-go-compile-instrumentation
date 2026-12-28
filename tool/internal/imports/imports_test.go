// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package imports

import (
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"

	"github.com/dave/dst"
	"github.com/dave/dst/decorator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetExisting(t *testing.T) {
	tests := []struct {
		name     string
		root     *dst.File
		expected map[string]string
	}{
		{
			name:     "no imports",
			root:     &dst.File{},
			expected: map[string]string{},
		},
		{
			name: "standard imports",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{Path: &dst.BasicLit{Value: `"fmt"`}},
							&dst.ImportSpec{Path: &dst.BasicLit{Value: `"context"`}},
						},
					},
				},
			},
			expected: map[string]string{"fmt": "fmt", "context": "context"},
		},
		{
			name: "aliased imports",
			root: &dst.File{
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
				},
			},
			expected: map[string]string{"ctx": "context"},
		},
		{
			name: "blank import",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{
								Name: dst.NewIdent("_"),
								Path: &dst.BasicLit{Value: `"unsafe"`},
							},
						},
					},
				},
			},
			expected: map[string]string{"_": "unsafe"},
		},
		{
			name: "multiple import groups",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{Path: &dst.BasicLit{Value: `"fmt"`}},
						},
					},
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{Path: &dst.BasicLit{Value: `"strings"`}},
						},
					},
				},
			},
			expected: map[string]string{"fmt": "fmt", "strings": "strings"},
		},
		{
			name: "path with package name",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{Path: &dst.BasicLit{Value: `"net/http"`}},
						},
					},
				},
			},
			expected: map[string]string{"http": "net/http"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Existing(t.Context(), tt.root, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestCreateSpec(t *testing.T) {
	tests := []struct {
		name        string
		alias       string
		importPath  string
		expectName  bool
		expectAlias string
	}{
		{
			name:       "standard import no alias",
			alias:      "fmt",
			importPath: "fmt",
			expectName: false,
		},
		{
			name:        "explicit alias",
			alias:       "ctx",
			importPath:  "context",
			expectName:  true,
			expectAlias: "ctx",
		},
		{
			name:        "blank import",
			alias:       "_",
			importPath:  "unsafe",
			expectName:  true,
			expectAlias: "_",
		},
		{
			name:       "package name matches path base - http",
			alias:      "http",
			importPath: "net/http",
			expectName: false,
		},
		{
			name:       "package name matches path base - json",
			alias:      "json",
			importPath: "encoding/json",
			expectName: false,
		},
		{
			name:        "explicit alias different from path base",
			alias:       "myjson",
			importPath:  "encoding/json",
			expectName:  true,
			expectAlias: "myjson",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := createSpec(t.Context(), tt.alias, tt.importPath, nil)
			require.NoError(t, err)
			require.NotNil(t, spec)
			require.NotNil(t, spec.Path)

			if tt.expectName {
				require.NotNil(t, spec.Name, "expected Name to be set")
				assert.Equal(t, tt.expectAlias, spec.Name.Name)
			} else {
				assert.Nil(t, spec.Name, "expected Name to be nil")
			}
		})
	}
}

func TestFindFirstDecl(t *testing.T) {
	tests := []struct {
		name     string
		root     *dst.File
		expected bool
	}{
		{
			name:     "no imports",
			root:     &dst.File{},
			expected: false,
		},
		{
			name: "has import",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{Path: &dst.BasicLit{Value: `"fmt"`}},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "import after other decls",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.FuncDecl{Name: &dst.Ident{Name: "main"}},
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{Path: &dst.BasicLit{Value: `"fmt"`}},
						},
					},
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := findFirstDecl(tt.root)
			if tt.expected {
				assert.NotNil(t, result)
			} else {
				assert.Nil(t, result)
			}
		})
	}
}

func TestAddToFile(t *testing.T) {
	tests := []struct {
		name        string
		root        *dst.File
		newImports  map[string]string
		expectError bool
		errorMsg    string
		checkResult func(*testing.T, *dst.File)
	}{
		{
			name:       "add to empty file",
			root:       &dst.File{},
			newImports: map[string]string{"fmt": "fmt"},
			checkResult: func(t *testing.T, root *dst.File) {
				require.Len(t, root.Decls, 1)
				genDecl, ok := root.Decls[0].(*dst.GenDecl)
				require.True(t, ok)
				assert.Equal(t, token.IMPORT, genDecl.Tok)
				require.Len(t, genDecl.Specs, 1)
			},
		},
		{
			name: "import conflict",
			root: &dst.File{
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
				},
			},
			newImports:  map[string]string{"ctx": "other/context"},
			expectError: true,
			errorMsg:    "import conflict",
		},
		{
			name: "alias already declared in the file",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok:   token.VAR,
						Specs: []dst.Spec{&dst.ValueSpec{Names: []*dst.Ident{dst.NewIdent("traced")}}},
					},
				},
			},
			newImports:  map[string]string{"traced": "fmt"},
			expectError: true,
			errorMsg:    "is already declared in the file",
		},
		{
			name: "method name does not block the alias",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.FuncDecl{
						Recv: &dst.FieldList{List: []*dst.Field{{Type: dst.NewIdent("T")}}},
						Name: dst.NewIdent("traced"),
						Type: &dst.FuncType{},
					},
				},
			},
			newImports: map[string]string{"traced": "fmt"},
			checkResult: func(t *testing.T, root *dst.File) {
				genDecl, ok := root.Decls[0].(*dst.GenDecl)
				require.True(t, ok, "the import declaration must come first")
				require.Len(t, genDecl.Specs, 1)
			},
		},
		{
			name: "duplicate import ignored",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{Path: &dst.BasicLit{Value: `"fmt"`}},
						},
					},
				},
			},
			newImports: map[string]string{"fmt": "fmt"},
			checkResult: func(t *testing.T, root *dst.File) {
				require.Len(t, root.Decls, 1)
				genDecl := root.Decls[0].(*dst.GenDecl)
				assert.Len(t, genDecl.Specs, 1)
			},
		},
		{
			name: "add to existing import block",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{Path: &dst.BasicLit{Value: `"fmt"`}},
						},
					},
				},
			},
			newImports: map[string]string{"strings": "strings"},
			checkResult: func(t *testing.T, root *dst.File) {
				require.Len(t, root.Decls, 1)
				genDecl := root.Decls[0].(*dst.GenDecl)
				assert.Len(t, genDecl.Specs, 2)
			},
		},
		{
			name:       "empty imports map",
			root:       &dst.File{},
			newImports: map[string]string{},
			checkResult: func(t *testing.T, root *dst.File) {
				assert.Empty(t, root.Decls)
			},
		},
		{
			name: "same path different alias - adds a second import",
			root: &dst.File{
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
					useIdent("ctx"),
				},
			},
			newImports: map[string]string{"c": "context"},
			checkResult: func(t *testing.T, root *dst.File) {
				genDecl := root.Decls[0].(*dst.GenDecl)
				require.Len(t, genDecl.Specs, 2)
				for i, alias := range []string{"ctx", "c"} {
					spec := genDecl.Specs[i].(*dst.ImportSpec)
					require.NotNil(t, spec.Name)
					assert.Equal(t, alias, spec.Name.Name)
					assert.Equal(t, `"context"`, spec.Path.Value)
				}
			},
		},
		{
			name: "same path, file's import unused - renamed to the rule's alias",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{Name: dst.NewIdent("ctx"), Path: &dst.BasicLit{Value: `"context"`}},
						},
					},
				},
			},
			newImports: map[string]string{"c": "context"},
			checkResult: func(t *testing.T, root *dst.File) {
				assert.Equal(t, []string{"c context"}, specsOf(root))
			},
		},
		{
			name: "same path, unaliased import unused - renamed to the rule's alias",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok:   token.IMPORT,
						Specs: []dst.Spec{&dst.ImportSpec{Path: &dst.BasicLit{Value: `"context"`}}},
					},
				},
			},
			newImports: map[string]string{"c": "context"},
			checkResult: func(t *testing.T, root *dst.File) {
				assert.Equal(t, []string{"c context"}, specsOf(root))
			},
		},
		{
			name: "same path, used import kept and unused import renamed",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{Name: dst.NewIdent("x"), Path: &dst.BasicLit{Value: `"context"`}},
							&dst.ImportSpec{Name: dst.NewIdent("y"), Path: &dst.BasicLit{Value: `"context"`}},
						},
					},
					useIdent("x"),
				},
			},
			newImports: map[string]string{"c": "context"},
			checkResult: func(t *testing.T, root *dst.File) {
				assert.Equal(t, []string{"x context", "c context"}, specsOf(root))
			},
		},
		{
			name: "same path, one unused import and two rule aliases - renames once",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{Name: dst.NewIdent("ctx"), Path: &dst.BasicLit{Value: `"context"`}},
						},
					},
				},
			},
			newImports: map[string]string{"a": "context", "b": "context"},
			checkResult: func(t *testing.T, root *dst.File) {
				assert.Equal(t, []string{"a context", "b context"}, specsOf(root))
			},
		},
		{
			name: "unused blank import of the same path is never renamed",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{Name: dst.NewIdent("_"), Path: &dst.BasicLit{Value: `"context"`}},
						},
					},
				},
			},
			newImports: map[string]string{"c": "context"},
			checkResult: func(t *testing.T, root *dst.File) {
				assert.Equal(t, []string{"_ context", "c context"}, specsOf(root))
			},
		},
		{
			name: "allow multiple blank imports",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{
								Name: dst.NewIdent("_"),
								Path: &dst.BasicLit{Value: `"net/http/pprof"`},
							},
						},
					},
				},
			},
			newImports: map[string]string{"_": "github.com/dave/dst"},
			checkResult: func(t *testing.T, root *dst.File) {
				require.Len(t, root.Decls, 1)
				genDecl := root.Decls[0].(*dst.GenDecl)
				assert.Len(t, genDecl.Specs, 2)
			},
		},
		{
			name: "allow multiple dot imports",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{
								Name: dst.NewIdent("."),
								Path: &dst.BasicLit{Value: `"runtime"`},
							},
						},
					},
				},
			},
			newImports: map[string]string{".": "runtime"},
			checkResult: func(t *testing.T, root *dst.File) {
				require.Len(t, root.Decls, 1)
				genDecl := root.Decls[0].(*dst.GenDecl)
				assert.Len(t, genDecl.Specs, 2)
			},
		},
		{
			name: "same path as a raw string import, unrelated import skipped",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{Name: dst.NewIdent("o"), Path: &dst.BasicLit{Value: `"os"`}},
							&dst.ImportSpec{Path: &dst.BasicLit{Value: "`context`"}},
						},
					},
					useIdent("o"),
				},
			},
			newImports: map[string]string{"c": "context"},
			checkResult: func(t *testing.T, root *dst.File) {
				assert.Equal(t, []string{"o os", "c `context`"}, specsOf(root))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := AddToFile(t.Context(), tt.root, tt.newImports, nil)
			if tt.expectError {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errorMsg)
			} else {
				require.NoError(t, err)
				if tt.checkResult != nil {
					tt.checkResult(t, tt.root)
				}
			}
		})
	}
}

func TestFindNew(t *testing.T) {
	tests := []struct {
		name             string
		root             *dst.File
		ruleImports      map[string]string
		expectedNew      map[string]string
		expectedAliases  map[string]string
		expectedExplicit map[string]bool
	}{
		{
			name:             "nil rule imports",
			root:             &dst.File{},
			ruleImports:      nil,
			expectedNew:      map[string]string{},
			expectedAliases:  map[string]string{},
			expectedExplicit: map[string]bool{},
		},
		{
			name:             "empty rule imports",
			root:             &dst.File{},
			ruleImports:      map[string]string{},
			expectedNew:      map[string]string{},
			expectedAliases:  map[string]string{},
			expectedExplicit: map[string]bool{},
		},
		{
			name:             "no existing imports returns all rule imports",
			root:             &dst.File{},
			ruleImports:      map[string]string{"fmt": "fmt", "strings": "strings"},
			expectedNew:      map[string]string{"fmt": "fmt", "strings": "strings"},
			expectedAliases:  map[string]string{},
			expectedExplicit: map[string]bool{},
		},
		{
			name: "all imports already exist - implicit aliases",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{Path: &dst.BasicLit{Value: `"fmt"`}},
							&dst.ImportSpec{Path: &dst.BasicLit{Value: `"strings"`}},
						},
					},
				},
			},
			ruleImports:      map[string]string{"fmt": "fmt", "strings": "strings"},
			expectedNew:      map[string]string{},
			expectedAliases:  map[string]string{"fmt": "fmt", "strings": "strings"},
			expectedExplicit: map[string]bool{},
		},
		{
			name: "some imports are new",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{Path: &dst.BasicLit{Value: `"fmt"`}},
						},
					},
				},
			},
			ruleImports:      map[string]string{"fmt": "fmt", "strings": "strings", "io": "io"},
			expectedNew:      map[string]string{"strings": "strings", "io": "io"},
			expectedAliases:  map[string]string{"fmt": "fmt"},
			expectedExplicit: map[string]bool{},
		},
		{
			name: "explicit alias - should track as explicit",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{
								Name: &dst.Ident{Name: "ctx"},
								Path: &dst.BasicLit{Value: `"context"`},
							},
						},
					},
				},
			},
			ruleImports:      map[string]string{"c": "context"},
			expectedNew:      map[string]string{"c": "context"},
			expectedAliases:  map[string]string{"context": "ctx"},
			expectedExplicit: map[string]bool{"context": true},
		},
		{
			name: "implicit alias - no explicit flag",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{
								Path: &dst.BasicLit{Value: `"context"`},
							},
						},
					},
				},
			},
			ruleImports:      map[string]string{"ctx": "context"},
			expectedNew:      map[string]string{"ctx": "context"},
			expectedAliases:  map[string]string{"context": "context"},
			expectedExplicit: map[string]bool{},
		},
		{
			name: "blank import - explicit alias",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{
								Name: &dst.Ident{Name: "_"},
								Path: &dst.BasicLit{Value: `"net/http/pprof"`},
							},
						},
					},
				},
			},
			ruleImports:      map[string]string{"_": "go.opentelemetry.io/otel"},
			expectedNew:      map[string]string{"_": "go.opentelemetry.io/otel"},
			expectedAliases:  map[string]string{"net/http/pprof": "_"},
			expectedExplicit: map[string]bool{"net/http/pprof": true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := FindNew(t.Context(), tt.root, tt.ruleImports, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.expectedNew, result.NewImports)
			assert.Equal(t, tt.expectedAliases, result.ExistingAliases)
			assert.Equal(t, tt.expectedExplicit, result.ExplicitAliases)
		})
	}
}

func TestFindNew_MultiAliasSets(t *testing.T) {
	// A file may import one path under several aliases. ExistingAliasSets
	// keeps every alias, sorted. ExistingAliases keeps one alias, and the
	// last spec wins there.
	root := &dst.File{
		Decls: []dst.Decl{
			&dst.GenDecl{
				Tok: token.IMPORT,
				Specs: []dst.Spec{
					&dst.ImportSpec{Name: dst.NewIdent("a"), Path: &dst.BasicLit{Value: `"fmt"`}},
					&dst.ImportSpec{Name: dst.NewIdent("b"), Path: &dst.BasicLit{Value: `"fmt"`}},
				},
			},
		},
	}

	result, err := FindNew(t.Context(), root, map[string]string{"a": "fmt"}, nil)
	require.NoError(t, err)

	assert.Equal(t, map[string][]string{"fmt": {"a", "b"}}, result.ExistingAliasSets)
	assert.Equal(t, "b", result.ExistingAliases["fmt"], "the last spec wins in the single-alias view")
	assert.Empty(t, result.NewImports, "alias a already names fmt in the file")
}

func TestCollectImportPaths(t *testing.T) {
	tests := []struct {
		name     string
		root     *dst.File
		expected map[string]string
	}{
		{
			name:     "nil file",
			root:     nil,
			expected: nil,
		},
		{
			name:     "empty file",
			root:     &dst.File{},
			expected: map[string]string{},
		},
		{
			name: "various import styles",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ImportSpec{Path: &dst.BasicLit{Value: `"fmt"`}},
							&dst.ImportSpec{Name: dst.NewIdent("ctx"), Path: &dst.BasicLit{Value: `"context"`}},
							&dst.ImportSpec{Name: dst.NewIdent("_"), Path: &dst.BasicLit{Value: `"net/http/pprof"`}},
							&dst.ImportSpec{Name: dst.NewIdent("."), Path: &dst.BasicLit{Value: `"testing"`}},
						},
					},
				},
			},
			expected: map[string]string{
				"fmt":            "fmt",
				"context":        "context",
				"net/http/pprof": "net/http/pprof",
				"testing":        "testing",
			},
		},
		{
			name: "non-import decls and edge-case specs",
			root: &dst.File{
				Decls: []dst.Decl{
					&dst.FuncDecl{Name: dst.NewIdent("main")},
					&dst.GenDecl{Tok: token.VAR, Specs: []dst.Spec{&dst.ValueSpec{}}},
					&dst.GenDecl{
						Tok: token.IMPORT,
						Specs: []dst.Spec{
							&dst.ValueSpec{},
							&dst.ImportSpec{Path: nil},
							&dst.ImportSpec{Path: &dst.BasicLit{Value: "invalid_unquoted"}},
							&dst.ImportSpec{Path: &dst.BasicLit{Value: `""`}},
						},
					},
				},
			},
			expected: map[string]string{
				"invalid_unquoted": "invalid_unquoted",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := CollectImportPaths(tt.root)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestQualifierNames(t *testing.T) {
	root := parseSource(t, `package p

import "fmt"

var cfg struct{ Name string }

func f(s fmt.Stringer) {
	local := s
	_ = local.String()
	_ = cfg.Name
	_ = other.Value
}
`)

	// cfg and local are declared in the file. other is declared in another
	// file of the package, so the parser leaves it unresolved.
	assert.Equal(t, map[string]bool{"fmt": true, "other": true}, QualifierNames(root))
}

func TestQualifierNamesScopes(t *testing.T) {
	tests := []struct {
		name string
		body string
		// want is whether lib, the import, is a qualifier.
		want bool
	}{
		{
			"param type uses import while body shadows it",
			`func g(lib *lib.Client) *lib.Client { _ = lib.String(); return lib }`,
			true,
		},
		{"result type uses import", `func g() (lib *lib.Client) { return lib }`, true},
		{"param shadows import", `func g(lib fmt.Stringer) { _ = lib.String() }`, false},
		{"short var decl rhs uses import", `func g() { lib := lib.Get(); _ = lib.X }`, true},
		{"short var decl shadows later use", `func g() { lib := get(); _ = lib.X }`, false},
		{"var rhs uses import", `func g() { var lib = lib.Get(); _ = lib.X }`, true},
		{"var type uses import", `func g() { var lib lib.T; _ = lib.X }`, true},
		{"var shadows later use", `func g() { var lib T; _ = lib.X }`, false},
		{"use before local declaration", `func g() { _ = lib.X; lib := 1; _ = lib }`, true},
		{"local scope ends with block", `func g() { { lib := 1; _ = lib }; _ = lib.X }`, true},
		{
			"type switch case list uses import",
			`func g(v any) { switch lib := v.(type) { case *strings.Builder, *lib.Client: _ = lib } }`,
			true,
		},
		{
			"type switch case list keeps strings import",
			`func g(v any) { switch lib := v.(type) { case *strings.Builder: _ = lib } }`,
			false,
		},
		{
			"type switch guard shadows in body",
			`func g(v any) { switch lib := v.(type) { case fmt.Stringer: _ = lib.String() } }`,
			false,
		},
		{
			"type switch guard is not in scope after switch",
			`func g(v any) { switch lib := v.(type) { default: _ = lib }; _ = lib.X }`,
			true,
		},
		{"expression switch case uses import", `func g(v int) { switch v { case lib.A: } }`, true},
		{"range define shadows", `func g(xs []T) { for _, lib := range xs { _ = lib.X } }`, false},
		{"range expression uses import", `func g() { for lib := range lib.Items() { _ = lib } }`, true},
		{"range assign uses import", `func g(xs []T) { var k T; for lib.K = range xs { _ = k } }`, true},
		{"if init shadows in else", `func g() { if lib := get(); lib.OK() {} else { lib.Err() } }`, false},
		{"if init scope ends", `func g() { if lib := get(); lib != nil {}; lib.X() }`, true},
		{"for init shadows", `func g() { for lib := get(); lib.OK(); lib.Next() {} }`, false},
		{"select comm shadows", `func g(ch chan T) { select { case lib := <-ch: lib.Do() } }`, false},
		{"method receiver shadows", `func (lib *T) M() { lib.Do() }`, false},
		{"method receiver with import param type", `func (lib *T) M(c *lib.Client) { lib.Do() }`, true},
		{"func literal param shadows", `var _ = func(lib fmt.Stringer) { lib.String() }`, false},
		{"func literal param type uses import", `var _ = func(lib *lib.Client) { lib.String() }`, true},
		{"func literal sees outer shadow", `func g(lib fmt.Stringer) { _ = func() { lib.String() } }`, false},
		{"labeled define binds in enclosing block", `func g() { L: lib := get(); _ = lib.X; goto L }`, false},
		{"local type shadows", `func g() { type lib struct{ Base }; _ = lib.M }`, false},
		{"generic function type param shadows", `func g[lib fmt.Stringer](x lib) { _ = x; _ = lib.M }`, false},
		{"generic constraint uses import", `func g[T lib.Constraint](x T) {}`, true},
		{"generic receiver type param shadows", `func (r *Box[lib]) M(x lib.T) {}`, false},
		{"composite literal key is a selector", `var _ = map[int]int{lib.Const: 1}`, true},
		{"composite literal field name is not a qualifier", `var _ = T{lib: 1}`, false},
		{"blank param is not a declaration", `func g(_ int) { _ = lib.X }`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := "package p\n\nimport \"example.com/lib\"\n\n" + tt.body + "\n"
			for _, parse := range []func() (*dst.File, error){
				func() (*dst.File, error) { return decorator.Parse(src) },
				func() (*dst.File, error) {
					return decorator.ParseFile(token.NewFileSet(), "p.go", src, parser.SkipObjectResolution)
				},
			} {
				root, err := parse()
				require.NoError(t, err)
				assert.Equal(t, tt.want, QualifierNames(root)["lib"])
			}
		})
	}
}

func TestBlankUnused(t *testing.T) {
	resolvedNames := map[string]string{
		"example.com/go-lib": "lib",
		"example.com/lib":    "lib",
		"example.com/wrap":   "wrap",
	}
	tests := []struct {
		name string
		// before is the file before the rules changed it, and after is the
		// file the rules wrote.
		before, after string
		wantSpecs     []string
		wantBlanked   []string
	}{
		{
			name: "aliased import whose only use was removed is blanked",
			before: `package p

import l "example.com/lib"

var _ = l.New()
`,
			after: `package p

import (
	l "example.com/lib"
	"example.com/wrap"
)

var _ = wrap.New()
`,
			wantSpecs:   []string{"_ example.com/lib", " example.com/wrap"},
			wantBlanked: []string{"example.com/lib"},
		},
		{
			name: "unaliased import is blanked under its package name",
			before: `package p

import "example.com/go-lib"

var _ = lib.New()
`,
			after: `package p

import "example.com/go-lib"

var _ = 1
`,
			wantSpecs:   []string{"_ example.com/go-lib"},
			wantBlanked: []string{"example.com/go-lib"},
		},
		{
			name: "import used elsewhere in the file is kept",
			before: `package p

import "example.com/lib"

var _ = lib.New()

var _ lib.Client
`,
			after: `package p

import "example.com/lib"

var _ = 1

var _ lib.Client
`,
			wantSpecs: []string{" example.com/lib"},
		},
		{
			name: "import the file did not use is kept so the compiler still reports it",
			before: `package p

import (
	"example.com/lib"
	"example.com/wrap"
)

// lib.New is only mentioned in a comment.
var _ = wrap.New()
`,
			after: `package p

import (
	"example.com/lib"
	"example.com/wrap"
)

// lib.New is only mentioned in a comment.
var _ = 1
`,
			wantSpecs:   []string{" example.com/lib", "_ example.com/wrap"},
			wantBlanked: []string{"example.com/wrap"},
		},
		{
			name: "import is blanked when only a local named like it is still used",
			before: `package p

import "example.com/lib"

func f() { lib.New() }

func g(lib fmt.Stringer) { lib.String() }
`,
			after: `package p

import "example.com/lib"

func f() { wrap.New() }

func g(lib fmt.Stringer) { lib.String() }
`,
			wantSpecs:   []string{"_ example.com/lib"},
			wantBlanked: []string{"example.com/lib"},
		},
		{
			// The guard variable is not in scope in the case list.
			name: "import used in the case list of a type switch with a guard of its name is kept",
			before: `package p

import "example.com/lib"

var _ = lib.New()

func f(v any) {
	switch lib := v.(type) {
	case *lib.Client:
		_ = lib
	}
}
`,
			after: `package p

import "example.com/lib"

var _ = 1

func f(v any) {
	switch lib := v.(type) {
	case *lib.Client:
		_ = lib
	}
}
`,
			wantSpecs: []string{" example.com/lib"},
		},
		{
			name: "import used in a type switch case list is kept while its body guard shadows it",
			before: `package p

import "example.com/lib"

var _ = lib.New()

func f(v any) {
	switch lib := v.(type) {
	case fmt.Stringer:
		_ = lib.String()
	case *lib.Client:
	}
}
`,
			after: `package p

import "example.com/lib"

var _ = 1

func f(v any) {
	switch lib := v.(type) {
	case fmt.Stringer:
		_ = lib.String()
	case *lib.Client:
	}
}
`,
			wantSpecs: []string{" example.com/lib"},
		},
		{
			name: "import is blanked when a type switch guard shadows the remaining uses",
			before: `package p

import "example.com/lib"

var _ = lib.New()

func f(v any) {
	switch lib := v.(type) {
	case *strings.Builder:
		_ = lib
	}
}
`,
			after: `package p

import "example.com/lib"

var _ = 1

func f(v any) {
	switch lib := v.(type) {
	case fmt.Stringer:
		_ = lib.String()
	}
}
`,
			wantSpecs:   []string{"_ example.com/lib"},
			wantBlanked: []string{"example.com/lib"},
		},
		{
			name: "import used by a parameter type is kept while the body shadows it",
			before: `package p

import "example.com/lib"

var _ = lib.New()
`,
			after: `package p

import "example.com/lib"

func g(lib *lib.Client) *lib.Client { _ = lib.String(); return lib }
`,
			wantSpecs: []string{" example.com/lib"},
		},
		{
			name: "blank, dot and cgo imports are not changed",
			before: `package p

import (
	"C"
	. "example.com/dot"
	l "example.com/lib"
	_ "example.com/side"
)

var _ = C.int(l.New())
`,
			after: `package p

import (
	"C"
	. "example.com/dot"
	l "example.com/lib"
	_ "example.com/side"
)

var _ = 1
`,
			wantSpecs:   []string{" C", ". example.com/dot", "_ example.com/lib", "_ example.com/side"},
			wantBlanked: []string{"example.com/lib"},
		},
		{
			name: "of two imports of one path only the one that lost its use is blanked",
			before: `package p

import (
	a "example.com/lib"
	b "example.com/lib"
)

var _, _ = a.New(), b.New()
`,
			after: `package p

import (
	a "example.com/lib"
	b "example.com/lib"
)

var _, _ = 1, b.New()
`,
			wantSpecs:   []string{"_ example.com/lib", "b example.com/lib"},
			wantBlanked: []string{"example.com/lib"},
		},
		{
			name: "no name lost leaves the file as it is",
			before: `package p

import "example.com/lib"

var _ = lib.New()
`,
			after: `package p

import "example.com/lib"

var _ = lib.New(lib.Option())
`,
			wantSpecs: []string{" example.com/lib"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usedBefore := QualifierNames(parseSource(t, tt.before))
			after := parseSource(t, tt.after)

			blanked, err := BlankUnused(t.Context(), after, usedBefore, resolvedNames)
			require.NoError(t, err)

			assert.Equal(t, tt.wantBlanked, blanked)
			assert.Equal(t, tt.wantSpecs, specsOf(after))
		})
	}
}

// parseSource parses src with object resolution, as otelc parses the files
// it instruments. QualifierNames does not depend on the resolution.
func parseSource(t *testing.T, src string) *dst.File {
	t.Helper()
	root, err := decorator.Parse(src)
	require.NoError(t, err)
	return root
}

// useIdent returns `var _ = name.X`, a declaration that uses name as the
// qualifier of a selector.
func useIdent(name string) dst.Decl {
	return &dst.GenDecl{
		Tok: token.VAR,
		Specs: []dst.Spec{&dst.ValueSpec{
			Names:  []*dst.Ident{dst.NewIdent("_")},
			Values: []dst.Expr{&dst.SelectorExpr{X: dst.NewIdent(name), Sel: dst.NewIdent("X")}},
		}},
	}
}

// specsOf returns every import spec of root as "name path", where name is
// empty for an unaliased import.
func specsOf(root *dst.File) []string {
	var specs []string
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.IMPORT {
			continue
		}
		for _, spec := range genDecl.Specs {
			importSpec := spec.(*dst.ImportSpec)
			name := ""
			if importSpec.Name != nil {
				name = importSpec.Name.Name
			}
			specs = append(specs, name+" "+strings.Trim(importSpec.Path.Value, `"`))
		}
	}
	return specs
}

// missingImport is a package inside this module that does not exist, so go
// list rejects it without a network lookup.
const missingImport = "go.opentelemetry.io/otelc/tool/internal/imports/doesnotexist"

func TestCreateSpec_UnresolvablePath(t *testing.T) {
	spec, err := createSpec(t.Context(), "ghost", missingImport, nil)
	require.Error(t, err)
	assert.Nil(t, spec)
	assert.Contains(t, err.Error(), missingImport)
	assert.Contains(t, err.Error(), "ghost")
}

func TestAddToFile_UnresolvablePath(t *testing.T) {
	root := &dst.File{
		Decls: []dst.Decl{
			&dst.GenDecl{
				Tok: token.IMPORT,
				Specs: []dst.Spec{
					&dst.ImportSpec{Path: &dst.BasicLit{Value: `"fmt"`}},
				},
			},
		},
	}

	newImports := map[string]string{"ghost": missingImport, "strs": "strings"}
	err := AddToFile(t.Context(), root, newImports, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), missingImport)
	genDecl, ok := root.Decls[0].(*dst.GenDecl)
	require.True(t, ok)
	assert.Len(t, genDecl.Specs, 1, "no import is added when one of them cannot be resolved")
}

func TestAddToFile_UnresolvablePathWithoutImportDecl(t *testing.T) {
	root := &dst.File{}

	err := AddToFile(t.Context(), root, map[string]string{"ghost": missingImport}, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), missingImport)
	assert.Empty(t, root.Decls, "no import declaration is created")
}

func TestParseFile_UnresolvableExistingImport(t *testing.T) {
	// The table has no entry for the file's own import, so its name has to
	// be looked up, and the lookup fails.
	root := &dst.File{
		Decls: []dst.Decl{
			&dst.GenDecl{
				Tok: token.IMPORT,
				Specs: []dst.Spec{
					&dst.ImportSpec{Path: &dst.BasicLit{Value: `"` + missingImport + `"`}},
				},
			},
		},
	}

	_, err := Existing(t.Context(), root, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), missingImport)

	_, err = FindNew(t.Context(), root, map[string]string{"f": "fmt"}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), missingImport)

	err = AddToFile(t.Context(), root, map[string]string{"f": "fmt"}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), missingImport)
}

func TestParseFile_ResolvedNamesSkipLookup(t *testing.T) {
	// A name in the table is used as it is, so the same file resolves
	// without a lookup.
	root := &dst.File{
		Decls: []dst.Decl{
			&dst.GenDecl{
				Tok: token.IMPORT,
				Specs: []dst.Spec{
					&dst.ImportSpec{Path: &dst.BasicLit{Value: `"` + missingImport + `"`}},
				},
			},
		},
	}

	result, err := FindNew(t.Context(), root, map[string]string{"f": "fmt"},
		map[string]string{missingImport: "ghost"})

	require.NoError(t, err)
	assert.Equal(t, map[string]string{"f": "fmt"}, result.NewImports)
	assert.Equal(t, "ghost", result.ExistingAliases[missingImport])
}

func TestExisting_ResolvedNamesSkipLookup(t *testing.T) {
	root := &dst.File{
		Decls: []dst.Decl{
			&dst.GenDecl{
				Tok: token.IMPORT,
				Specs: []dst.Spec{
					&dst.ImportSpec{Path: &dst.BasicLit{Value: `"` + missingImport + `"`}},
				},
			},
		},
	}

	got, err := Existing(t.Context(), root, map[string]string{missingImport: "ghost"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"ghost": missingImport}, got)
}

func TestExisting_StdVendoredImport(t *testing.T) {
	root := &dst.File{
		Decls: []dst.Decl{
			&dst.GenDecl{
				Tok: token.IMPORT,
				Specs: []dst.Spec{
					&dst.ImportSpec{Path: &dst.BasicLit{Value: `"` + missingImport + `"`}},
				},
			},
		},
	}
	vendored := stdVendorPrefix + missingImport

	got, err := Existing(t.Context(), root, map[string]string{vendored: "ghost"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"ghost": missingImport}, got)

	// The package of the build wins over the vendored copy.
	got, err = Existing(t.Context(), root, map[string]string{vendored: "ghost", missingImport: "myghost"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"myghost": missingImport}, got)
}

// An import that a rule adds never resolves to a package vendored in the
// standard library, so the vendored name must not be used for it.
func TestCreateSpec_IgnoresStdVendoredName(t *testing.T) {
	resolved := map[string]string{stdVendorPrefix + missingImport: "ghost"}

	_, err := createSpec(t.Context(), "ghost", missingImport, resolved)
	require.Error(t, err)
}

func TestCreateSpec_ResolvedNamesSkipLookup(t *testing.T) {
	resolved := map[string]string{missingImport: "ghost"}

	for _, tc := range []struct {
		name     string
		alias    string
		wantName string
		wantNil  bool
	}{
		{name: "matching package name omits alias", alias: "ghost", wantNil: true},
		{name: "different alias is kept", alias: "g", wantName: "g"},
		{name: "blank import keeps underscore", alias: "_", wantName: "_"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := createSpec(t.Context(), tc.alias, missingImport, resolved)
			require.NoError(t, err)
			if tc.wantNil {
				assert.Nil(t, spec.Name)
			} else {
				require.NotNil(t, spec.Name)
				assert.Equal(t, tc.wantName, spec.Name.Name)
			}
		})
	}

	t.Run("empty resolved name falls back to lookup", func(t *testing.T) {
		spec, err := createSpec(t.Context(), "ghost", missingImport, map[string]string{missingImport: ""})
		require.Error(t, err)
		assert.Nil(t, spec)
		assert.Contains(t, err.Error(), missingImport)
	})
}

func TestAddToFile_ResolvedNamesSkipLookup(t *testing.T) {
	root := &dst.File{}
	err := AddToFile(
		t.Context(),
		root,
		map[string]string{"ghost": missingImport},
		map[string]string{missingImport: "ghost"},
	)
	require.NoError(t, err)
	require.Len(t, root.Decls, 1)
	decl, ok := root.Decls[0].(*dst.GenDecl)
	require.True(t, ok)
	require.Len(t, decl.Specs, 1)
	spec, ok := decl.Specs[0].(*dst.ImportSpec)
	require.True(t, ok)
	assert.Nil(t, spec.Name)
	assert.Equal(t, strconv.Quote(missingImport), spec.Path.Value)
}

func TestFindNew_RawStringImportPath(t *testing.T) {
	root := &dst.File{
		Decls: []dst.Decl{
			&dst.GenDecl{
				Tok: token.IMPORT,
				Specs: []dst.Spec{
					&dst.ImportSpec{Path: &dst.BasicLit{Value: "`fmt`"}},
				},
			},
		},
	}

	result, err := FindNew(t.Context(), root, map[string]string{"fmt": "fmt", "f": "fmt"}, nil)

	require.NoError(t, err)
	assert.Equal(t, map[string]string{"f": "fmt"}, result.NewImports)
	assert.Equal(t, map[string]string{"fmt": "fmt"}, result.ExistingAliases)
}

func TestAddToFile_RawStringImportPath(t *testing.T) {
	root := &dst.File{
		Decls: []dst.Decl{
			&dst.GenDecl{
				Tok: token.IMPORT,
				Specs: []dst.Spec{
					&dst.ImportSpec{Path: &dst.BasicLit{Value: "`context`"}},
				},
			},
		},
	}

	err := AddToFile(t.Context(), root, map[string]string{"f": "fmt"}, nil)

	require.NoError(t, err)
	decl, ok := root.Decls[0].(*dst.GenDecl)
	require.True(t, ok)
	require.Len(t, decl.Specs, 2)
}

func TestSpecPath(t *testing.T) {
	tests := map[string]string{
		`"fmt"`:                "fmt",
		"`fmt`":                "fmt",
		`"example.com/a/b"`:    "example.com/a/b",
		"`example.com/a/b/v2`": "example.com/a/b/v2",
		// Not a valid Go string literal, so the old quote trimming is kept.
		`"fmt`: "fmt",
	}
	for literal, want := range tests {
		t.Run(literal, func(t *testing.T) {
			assert.Equal(t, want, SpecPath(&dst.ImportSpec{Path: &dst.BasicLit{Value: literal}}))
		})
	}
}
