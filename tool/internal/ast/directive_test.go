// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ast

import (
	"fmt"
	goast "go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMatchDirective(t *testing.T) {
	tests := []struct {
		name      string
		dec       string
		directive string
		expected  bool
	}{
		{
			name:      "exact match",
			dec:       "//otelc:span",
			directive: "otelc:span",
			expected:  true,
		},
		{
			name:      "leading whitespace",
			dec:       "\t//otelc:span",
			directive: "otelc:span",
			expected:  true,
		},
		{
			name:      "with args",
			dec:       "//otelc:span key:val",
			directive: "otelc:span",
			expected:  true,
		},
		{
			name:      "space after slashes",
			dec:       "// otelc:span",
			directive: "otelc:span",
			expected:  false,
		},
		{
			name:      "prefix match rejected",
			dec:       "//otelc:span2",
			directive: "otelc:span",
			expected:  false,
		},
		{
			name:      "block comment",
			dec:       "/*otelc:span*/",
			directive: "otelc:span",
			expected:  false,
		},
		{
			name:      "empty decoration",
			dec:       "",
			directive: "otelc:span",
			expected:  false,
		},
		{
			name:      "just slashes",
			dec:       "//",
			directive: "otelc:span",
			expected:  false,
		},
		{
			name:      "different directive",
			dec:       "//otelc:trace",
			directive: "otelc:span",
			expected:  false,
		},
		{
			name:      "tab after directive",
			dec:       "//otelc:span\tkey:val",
			directive: "otelc:span",
			expected:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, ok := matchDirective(tt.dec, tt.directive)
			assert.Equal(t, tt.expected, ok)
		})
	}
}

func TestScanArgs(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		expected    []DirectiveArg
		errContains string // non-empty pins the error to the expected branch
	}{
		{
			name:     "simple key:value",
			input:    "key:value",
			expected: []DirectiveArg{{Key: "key", Value: "value"}},
		},
		{
			name:  "quoted value with spaces",
			input: `span.name:"my operation" tag:simple`,
			expected: []DirectiveArg{
				{Key: "span.name", Value: "my operation"},
				{Key: "tag", Value: "simple"},
			},
		},
		{
			name:  "go escape in quoted value",
			input: `key:"hello\nworld"`,
			expected: []DirectiveArg{
				{Key: "key", Value: "hello\nworld"},
			},
		},
		{
			name:        "single quotes rejected",
			input:       "key:'single'",
			errContains: "single-quoted values are not supported",
		},
		{
			name:        "unclosed quote",
			input:       `key:"unclosed`,
			errContains: "unclosed double quote",
		},
		{
			name:     "empty input",
			input:    "",
			expected: nil,
		},
		{
			name:  "extra whitespace",
			input: "  key1:v1   key2:v2  ",
			expected: []DirectiveArg{
				{Key: "key1", Value: "v1"},
				{Key: "key2", Value: "v2"},
			},
		},
		{
			name:        "missing colon",
			input:       "nocolon",
			errContains: "has no unquoted colon separator",
		},
		{
			name:  "empty value",
			input: "key:",
			expected: []DirectiveArg{
				{Key: "key", Value: ""},
			},
		},
		{
			name:        "empty key rejected",
			input:       ":value",
			errContains: "has an empty key",
		},
		{
			name:        "bare colon rejected",
			input:       ":",
			errContains: "has an empty key",
		},
		{
			name:        "fully quoted token has no unquoted colon separator",
			input:       `"key:value"`,
			errContains: "has no unquoted colon separator",
		},
		{
			name:        "quoted key rejected",
			input:       `"k":v`,
			errContains: "has a quoted or malformed key",
		},
		{
			name:        "escaped quote inside quoted key does not end the quote early",
			input:       `"a\"b":value`,
			errContains: "has a quoted or malformed key",
		},
		{
			name:  "quoted value containing colon",
			input: `url:"https://example.com/path"`,
			expected: []DirectiveArg{
				{Key: "url", Value: "https://example.com/path"},
			},
		},
		{
			name:  "bare value containing colon splits at first colon only",
			input: "key:a:b:c",
			expected: []DirectiveArg{
				{Key: "key", Value: "a:b:c"},
			},
		},
		{
			name:  "multiple args one with quoted colon value",
			input: `op:"http:post" tag:foo`,
			expected: []DirectiveArg{
				{Key: "op", Value: "http:post"},
				{Key: "tag", Value: "foo"},
			},
		},
		{
			// Backslash outside a quoted region is not an escape in either
			// tokenize or cutUnquoted. This is a characterization test: it
			// records today's behaviour so the change is visible if someone
			// later adds bare-backslash escaping.
			name:  "backslash in a bare key is not an escape",
			input: `k\:v`,
			expected: []DirectiveArg{
				{Key: `k\`, Value: "v"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := scanArgs(tt.input)
			if tt.errContains != "" {
				require.ErrorContains(t, err, tt.errContains)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestParseDirectiveArgs(t *testing.T) {
	tests := []struct {
		name      string
		dec       string
		directive string
		expected  []DirectiveArg
		hasError  bool
	}{
		{
			name:      "directive with args",
			dec:       `//otelc:span span.name:"my op" tag:foo`,
			directive: "otelc:span",
			expected: []DirectiveArg{
				{Key: "span.name", Value: "my op"},
				{Key: "tag", Value: "foo"},
			},
		},
		{
			name:      "directive without args",
			dec:       "//otelc:span",
			directive: "otelc:span",
			expected:  nil,
		},
		{
			name:      "non-matching decoration",
			dec:       "// regular comment",
			directive: "otelc:span",
			hasError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseDirectiveArgs(tt.dec, tt.directive)
			if tt.hasError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestFindFuncsByDirective(t *testing.T) {
	src := `package p
//otelc:span span.name:"custom-op" tag:foo
func Foo() {}

//otelc:span
func Bar() {}

func Baz() {}
`
	path := writeGoTempFile(t, src)
	tree, err := ParseFileFast(path)
	require.NoError(t, err)

	matches, err := FindFuncsByDirective(tree, "otelc:span")
	require.NoError(t, err)
	require.Len(t, matches, 2)

	assert.Equal(t, "Foo", matches[0].Func.Name.Name)
	assert.Equal(t, []DirectiveArg{{Key: "span.name", Value: "custom-op"}, {Key: "tag", Value: "foo"}}, matches[0].Args)

	assert.Equal(t, "Bar", matches[1].Func.Name.Name)
	assert.Empty(t, matches[1].Args)
}

func TestFindFuncsByDirective_NoMatches(t *testing.T) {
	src := `package p
func Foo() {}
`
	path := writeGoTempFile(t, src)
	tree, err := ParseFileFast(path)
	require.NoError(t, err)

	matches, err := FindFuncsByDirective(tree, "otelc:span")
	require.NoError(t, err)
	assert.Empty(t, matches)
}

func TestFindFuncsByDirective_SkipsNonFuncDecls(t *testing.T) {
	src := `package p
//otelc:span
type T struct{}

//otelc:span
func Foo() {}
`
	path := writeGoTempFile(t, src)
	tree, err := ParseFileFast(path)
	require.NoError(t, err)

	matches, err := FindFuncsByDirective(tree, "otelc:span")
	require.NoError(t, err)
	require.Len(t, matches, 1)
	assert.Equal(t, "Foo", matches[0].Func.Name.Name)
}

func TestFindFuncsByDirective_ParseArgsError(t *testing.T) {
	src := `package p
//otelc:span nocolon
func Foo() {}
`
	path := writeGoTempFile(t, src)
	tree, err := ParseFileFast(path)
	require.NoError(t, err)

	matches, err := FindFuncsByDirective(tree, "otelc:span")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Foo")
	assert.Nil(t, matches)
}

func TestFindFuncsByDirective_FirstMatchingDecorationWins(t *testing.T) {
	src := `package p
// a regular doc comment
//otelc:span tag:first
//otelc:span tag:second
func Foo() {}
`
	path := writeGoTempFile(t, src)
	tree, err := ParseFileFast(path)
	require.NoError(t, err)

	matches, err := FindFuncsByDirective(tree, "otelc:span")
	require.NoError(t, err)
	require.Len(t, matches, 1)
	assert.Equal(t, []DirectiveArg{{Key: "tag", Value: "first"}}, matches[0].Args)
}

func TestFindFuncsByDirective_FuncLiterals(t *testing.T) {
	src := `package p

type T struct{ F func() }

//otelc:span tag:var
var a = func() {}

var (
	//otelc:span tag:spec
	b = func() {}
)

var c =
	//otelc:span tag:value
	func() {}

func run(f func()) { f() }

func r() func() {
	//otelc:span tag:return
	return func() {}
}

func main() {
	//otelc:span tag:define
	d := func() {}
	//otelc:span tag:local-var
	var e = func() {}
	//otelc:span tag:assign
	d = func() {}
	run(
		//otelc:span tag:argument
		func() {},
	)
	//otelc:span tag:go
	go func() {}()
	//otelc:span tag:defer
	defer func() {}()
	//otelc:span tag:call
	func() {}()
	//otelc:span tag:call-result
	n := func() int { return 1 }()
	_ = T{
		//otelc:span tag:field
		F: func() {},
	}
	_ = []func(){
		//otelc:span tag:element
		func() {},
	}
	ch := make(chan func(), 1)
	//otelc:span tag:send
	ch <- func() {}
	//otelc:span tag:paren
	p := (func() {})
	//otelc:span tag:paren-call
	defer (func() {})()
	_, _, _, _ = d, e, n, p
}
`
	path := writeGoTempFile(t, src)
	tree, err := ParseFileFast(path)
	require.NoError(t, err)

	matches, err := FindFuncsByDirective(tree, "otelc:span")
	require.NoError(t, err)

	tags := make([]string, 0, len(matches))
	for _, m := range matches {
		assert.Nil(t, m.Func)
		require.NotNil(t, m.Lit)
		require.Len(t, m.Args, 1)
		tags = append(tags, m.Args[0].Value)
	}
	assert.Equal(t, []string{
		"var", "spec", "value", "return", "define", "local-var", "assign", "argument",
		"go", "defer", "call", "call-result", "field", "element", "send",
		"paren", "paren-call",
	}, tags)
	assert.Empty(t, FindStrayDirectives(tree, "otelc:span"))
}

func TestFindFuncsByDirective_NestedFuncLiterals(t *testing.T) {
	src := `package p

//otelc:span tag:outer
func outer() {
	//otelc:span tag:inner
	inner := func() {
		plain := func() {}
		plain()
	}
	inner()

	//otelc:span tag:statement
	twice :=
		//otelc:span tag:literal
		func() {}
	twice()
}
`
	path := writeGoTempFile(t, src)
	tree, err := ParseFileFast(path)
	require.NoError(t, err)

	matches, err := FindFuncsByDirective(tree, "otelc:span")
	require.NoError(t, err)
	require.Len(t, matches, 3)

	assert.Equal(t, "outer", matches[0].Func.Name.Name)
	assert.Nil(t, matches[0].Lit)
	assert.Nil(t, matches[0].Enclosing)
	assert.Equal(t, []DirectiveArg{{Key: "tag", Value: "outer"}}, matches[0].Args)

	require.NotNil(t, matches[1].Lit)
	assert.Same(t, matches[0].Func, matches[1].Enclosing)
	assert.Equal(t, []DirectiveArg{{Key: "tag", Value: "inner"}}, matches[1].Args)

	// The literal is annotated twice and returned once, with the arguments of
	// the first directive.
	require.NotNil(t, matches[2].Lit)
	assert.Same(t, matches[0].Func, matches[2].Enclosing)
	assert.Equal(t, []DirectiveArg{{Key: "tag", Value: "statement"}}, matches[2].Args)
	assert.NotSame(t, matches[1].Lit, matches[2].Lit)
}

func TestFindFuncsByDirective_PackageLevelFuncLitEnclosingIsDecl(t *testing.T) {
	src := `package p

//otelc:span
var handler = func() {}
`
	path := writeGoTempFile(t, src)
	tree, err := ParseFileFast(path)
	require.NoError(t, err)

	matches, err := FindFuncsByDirective(tree, "otelc:span")
	require.NoError(t, err)
	require.Len(t, matches, 1)
	require.NotNil(t, matches[0].Lit)
	assert.IsType(t, &dst.GenDecl{}, matches[0].Enclosing)
	assert.Same(t, tree.Decls[0], matches[0].Enclosing)
}

func TestFindFuncsByDirective_FuncLitParseArgsError(t *testing.T) {
	src := `package p

func main() {
	//otelc:span nocolon
	f := func() {}
	f()
}
`
	path := writeGoTempFile(t, src)
	tree, err := ParseFileFast(path)
	require.NoError(t, err)

	matches, err := FindFuncsByDirective(tree, "otelc:span")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "func literal")
	assert.Nil(t, matches)
}

func TestFindStrayDirectives(t *testing.T) {
	src := `//otelc:span
package p

//otelc:span
type T struct{}

//otelc:span
var v = 1

func run(f func()) { f() }

//otelc:span
func Foo() {
	//otelc:span
	run(func() {})

	f := func() {} //otelc:span
	f()

	//otelc:span
	value := 1
	println(value)

	//otelc:span
	g := func() {}
	g()
}
`
	path := writeGoTempFile(t, src)
	tree, err := ParseFileFast(path)
	require.NoError(t, err)

	stray := FindStrayDirectives(tree, "otelc:span")
	kinds := make([]string, 0, len(stray))
	for _, n := range stray {
		kinds = append(kinds, fmt.Sprintf("%T", n))
	}
	assert.Equal(t, []string{
		"*dst.GenDecl",    // type T
		"*dst.GenDecl",    // var v = 1
		"*dst.ExprStmt",   // run(func() {})
		"*dst.AssignStmt", // trailing directive
		"*dst.AssignStmt", // value := 1
	}, kinds)
}

func writeGoTempFile(t *testing.T, src string) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "*.go")
	require.NoError(t, err)
	_, err = f.WriteString(src)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	return f.Name()
}

func TestFileHasDirective(t *testing.T) {
	tests := []struct {
		name      string
		src       string
		directive string
		expected  bool
	}{
		{
			name: "directive on function",
			src: `package p
//otelc:span
func Foo() {}
`,
			directive: "otelc:span",
			expected:  true,
		},
		{
			name: "directive with args",
			src: `package p
//otelc:span span.name:"op"
func Foo() {}
`,
			directive: "otelc:span",
			expected:  true,
		},
		{
			name: "no directive",
			src: `package p
// just a regular comment
func Foo() {}
`,
			directive: "otelc:span",
			expected:  false,
		},
		{
			name: "different directive",
			src: `package p
//otelc:trace
func Foo() {}
`,
			directive: "otelc:span",
			expected:  false,
		},
		{
			name: "prefix match rejected",
			src: `package p
//otelc:span2
func Foo() {}
`,
			directive: "otelc:span",
			expected:  false,
		},
		{
			name: "space after slashes rejected",
			src: `package p
// otelc:span
func Foo() {}
`,
			directive: "otelc:span",
			expected:  false,
		},
		{
			name: "directive on method",
			src: `package p
type T struct{}
//otelc:span
func (T) Bar() {}
`,
			directive: "otelc:span",
			expected:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeGoTempFile(t, tt.src)
			tree, err := ParseFileFast(path)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, FileHasDirective(tree, tt.directive))
		})
	}
}

func TestNodeHasDirective(t *testing.T) {
	withDecs := func(start, end []string) dst.Node {
		ident := dst.NewIdent("x")
		ident.Decs.Start = start
		ident.Decs.End = end
		return ident
	}
	tests := []struct {
		name     string
		node     dst.Node
		expected bool
	}{
		{name: "before the node", node: withDecs([]string{"// doc", "//otelc:span"}, nil), expected: true},
		{name: "after the node", node: withDecs(nil, []string{"\n", "//otelc:span"}), expected: true},
		{name: "another directive", node: withDecs([]string{"//otelc:ignore"}, []string{"// doc"})},
		{name: "no comments", node: withDecs(nil, nil)},
		{name: "nil node", node: nil},
		{name: "node that cannot hold comments", node: &dst.Package{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, NodeHasDirective(tt.node, "otelc:span"))
		})
	}
}

func TestFileHasLeadingDirective(t *testing.T) {
	tests := []struct {
		name      string
		src       string
		directive string
		expected  bool
	}{
		{
			name: "directive on function",
			src: `package p
//otelc:span
func Foo() {}
`,
			directive: "otelc:span",
			expected:  false,
		},
		{
			name: "file level directive, no blank line before package",
			src: `//otelc:span
package p
func Foo() {}
`,
			directive: "otelc:span",
			expected:  true,
		},
		{
			name: "file level directive, blank line before package",
			src: `//otelc:span

package p
func Foo() {}
`,
			directive: "otelc:span",
			expected:  true,
		},
		{
			name: "different file level directive",
			src: `//otelc:ignore

package p
func Foo() {}
`,
			directive: "otelc:span",
			expected:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeGoTempFile(t, tt.src)
			tree, err := ParseFileFast(path)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, FileHasLeadingDirective(tree, tt.directive))
		})
	}
}

// lastFuncDecl returns the last top-level function declaration in the file,
// which is the target function in the single-function test sources below.
func lastFuncDecl(t *testing.T, file *dst.File) *dst.FuncDecl {
	t.Helper()
	var fn *dst.FuncDecl
	for _, d := range file.Decls {
		if f, ok := d.(*dst.FuncDecl); ok {
			fn = f
		}
	}
	require.NotNil(t, fn, "test source must contain a function declaration")
	return fn
}

func TestFuncLeadHasDirective(t *testing.T) {
	tests := []struct {
		name      string
		src       string
		directive string
		expected  bool
	}{
		{
			name: "directive on function",
			src: `package p
//otelc:ignore
func Foo() {}
`,
			directive: "otelc:ignore",
			expected:  true,
		},
		{
			name: "no directive",
			src: `package p
func Foo() {}
`,
			directive: "otelc:ignore",
			expected:  false,
		},
		{
			name: "different directive",
			src: `package p
//otelc:instrument
func Foo() {}
`,
			directive: "otelc:ignore",
			expected:  false,
		},
		{
			name: "directive on method with receiver",
			src: `package p
type T struct{}
//otelc:ignore
func (T) Bar() {}
`,
			directive: "otelc:ignore",
			expected:  true,
		},
		{
			name: "multiple leading comments, one matches",
			src: `package p
// a plain doc comment
//otelc:ignore
func Foo() {}
`,
			directive: "otelc:ignore",
			expected:  true,
		},
		{
			name: "space after slashes rejected",
			src: `package p
// otelc:ignore
func Foo() {}
`,
			directive: "otelc:ignore",
			expected:  false,
		},
		{
			// When both directives are present, each is independently detectable;
			// the ignore-wins precedence is resolved by the instrument phase.
			name: "both instrument and ignore present, ignore is found",
			src: `package p
//otelc:instrument
//otelc:ignore
func Foo() {}
`,
			directive: "otelc:ignore",
			expected:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeGoTempFile(t, tt.src)
			tree, err := ParseFileFast(path)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, FuncLeadHasDirective(lastFuncDecl(t, tree), tt.directive))
		})
	}
}

func lastStmt(t *testing.T, file *dst.File) dst.Stmt {
	t.Helper()
	fn := lastFuncDecl(t, file)
	require.NotEmpty(t, fn.Body.List, "test source must contain a statement")
	return fn.Body.List[len(fn.Body.List)-1]
}

func TestStmtHasLeadingDirective(t *testing.T) {
	tests := []struct {
		name      string
		src       string
		directive string
		expected  bool
	}{
		{
			name: "directive on statement",
			src: `package p
func Foo() {
	//otelc:ignore
	Bar()
}
`,
			directive: "otelc:ignore",
			expected:  true,
		},
		{
			name: "no directive",
			src: `package p
func Foo() {
	Bar()
}
`,
			directive: "otelc:ignore",
			expected:  false,
		},
		{
			name: "different directive",
			src: `package p
func Foo() {
	//otelc:instrument
	Bar()
}
`,
			directive: "otelc:ignore",
			expected:  false,
		},
		{
			name: "directive on assignment statement",
			src: `package p
func Foo() {
	//otelc:ignore
	v := Bar()
}
`,
			directive: "otelc:ignore",
			expected:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeGoTempFile(t, tt.src)
			tree, err := ParseFileFast(path)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, HasLeadingDirective(lastStmt(t, tree), tt.directive))
		})
	}
}

func TestStmtHasLeadingDirective_NilStmt(t *testing.T) {
	assert.False(t, HasLeadingDirective(nil, "otelc:ignore"))
}

func TestFileHasIgnoredCall(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		expected bool
	}{
		{
			name: "directive above a call",
			src: `package p
func Foo() {
	//otelc:ignore
	Bar()
}
`,
			expected: true,
		},
		{
			name: "no directive",
			src: `package p
func Foo() {
	Bar()
}
`,
			expected: false,
		},
		{
			name: "directive above a function, not a call",
			src: `package p
//otelc:ignore
func Foo() {
	Bar()
}
`,
			expected: false,
		},
		{
			name: "directive above the package clause, not a call",
			src: `//otelc:ignore

package p
func Foo() {
	Bar()
}
`,
			expected: false,
		},
		{
			name: "directive above a call nested inside an if",
			src: `package p
func Foo() {
	if true {
		//otelc:ignore
		Bar()
	}
}
`,
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeGoTempFile(t, tt.src)
			tree, err := ParseFileFast(path)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, FileHasIgnoredCall(tree, "otelc:ignore"))
		})
	}
}

func TestFileHasIgnoredFunc(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		expected bool
	}{
		{
			name: "directive above a function with a call",
			src: `package p
//otelc:ignore
func Foo() {
	Bar()
}
`,
			expected: true,
		},
		{
			name: "directive above a method whose only call is the call of a literal",
			src: `package p
type T struct{}
//otelc:ignore
func (T) Foo() {
	func() {}()
}
`,
			expected: true,
		},
		{
			name: "directive above a function whose only call is inside a literal",
			src: `package p
//otelc:ignore
func Foo() func() {
	return func() { Bar() }
}
`,
			expected: false,
		},
		{
			name: "directive above a function without a call",
			src: `package p
//otelc:ignore
func Foo() int { return 1 }
`,
			expected: false,
		},
		{
			name: "directive above a function without a body",
			src: `package p
//otelc:ignore
func Foo() int
`,
			expected: false,
		},
		{
			name: "directive above a call, not a function",
			src: `package p
func Foo() {
	//otelc:ignore
	Bar()
}
`,
			expected: false,
		},
		{
			name: "directive above the package clause",
			src: `//otelc:ignore

package p
func Foo() {
	Bar()
}
`,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeGoTempFile(t, tt.src)
			tree, err := ParseFileFast(path)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, FileHasIgnoredFunc(tree, "otelc:ignore"))
		})
	}
}

func TestUnknownDirectiveNames(t *testing.T) {
	knownIgnore := map[string]bool{"otelc:ignore": true}

	tests := []struct {
		name     string
		src      string
		known    map[string]bool
		expected []string
	}{
		{
			name: "known directive is not reported",
			src: `package p
//otelc:ignore
func Foo() {}
`,
			known:    knownIgnore,
			expected: []string{},
		},
		{
			name: "typo of a known directive is reported",
			src: `package p
//otelc:ignoer
func Foo() {}
`,
			known:    knownIgnore,
			expected: []string{"otelc:ignoer"},
		},
		{
			name: "non-otelc comment is not reported",
			src: `package p
// a plain doc comment
func Foo() {}
`,
			known:    knownIgnore,
			expected: []string{},
		},
		{
			name: "space after slashes is not directive syntax",
			src: `package p
// otelc:ignore
func Foo() {}
`,
			known:    knownIgnore,
			expected: []string{},
		},
		{
			name: "file-level directive is reported",
			src: `//otelc:custom

package p
func Foo() {}
`,
			known:    knownIgnore,
			expected: []string{"otelc:custom"},
		},
		{
			name: "duplicate unknown directives collapse to one entry",
			src: `package p
//otelc:custom
func Foo() {}

//otelc:custom
func Bar() {}
`,
			known:    knownIgnore,
			expected: []string{"otelc:custom"},
		},
		{
			name: "distinct unknown directives are sorted",
			src: `package p
//otelc:zzz
func Foo() {}

//otelc:aaa
func Bar() {}
`,
			known:    knownIgnore,
			expected: []string{"otelc:aaa", "otelc:zzz"},
		},
		{
			name: "unknown directive name stops at trailing whitespace",
			src: `package p
//otelc:custom key:val
func Foo() {}
`,
			known:    knownIgnore,
			expected: []string{"otelc:custom"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeGoTempFile(t, tt.src)
			tree, err := ParseFileFast(path)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, UnknownDirectiveNames(tree, tt.known))
		})
	}
}

func TestFileContainsDirectiveText(t *testing.T) {
	t.Run("directive text present", func(t *testing.T) {
		path := writeGoTempFile(t, "package p\n//otelc:ignore\nfunc Foo() {}\n")
		found, err := FileContainsDirectiveText(path, "otelc:ignore")
		require.NoError(t, err)
		assert.True(t, found)
	})

	t.Run("directive text absent", func(t *testing.T) {
		path := writeGoTempFile(t, "package p\nfunc Foo() {}\n")
		found, err := FileContainsDirectiveText(path, "otelc:ignore")
		require.NoError(t, err)
		assert.False(t, found)
	})

	t.Run("read error on a missing file", func(t *testing.T) {
		_, err := FileContainsDirectiveText(filepath.Join(t.TempDir(), "missing.go"), "otelc:ignore")
		require.Error(t, err)
	})

	t.Run("empty file and small file", func(t *testing.T) {
		empty := writeGoTempFile(t, "")
		found, err := FileContainsDirectiveText(empty, "otelc:ignore")
		require.NoError(t, err)
		assert.False(t, found)

		tiny := writeGoTempFile(t, "//otelc")
		found, err = FileContainsDirectiveText(tiny, "otelc:ignore")
		require.NoError(t, err)
		assert.False(t, found)
	})

	t.Run("directive spanning chunk boundary", func(t *testing.T) {
		const (
			chunkPrefixPad      = 5
			chunkStraddleOffset = 6
		)
		prefix := strings.Repeat("a", directiveScanBufSize-chunkPrefixPad)
		path := writeGoTempFile(t, "package p\n//"+prefix+"\n//otelc:ignore\nfunc Foo() {}\n")
		found, err := FileContainsDirectiveText(path, "otelc:ignore")
		require.NoError(t, err)
		assert.True(t, found)

		// Place //otelc:ignore directly straddling the 16 KiB buffer boundary.
		straddle := strings.Repeat(" ", directiveScanBufSize-chunkStraddleOffset) + "//otelc:ignore\n"
		straddlePath := writeGoTempFile(t, straddle)
		found, err = FileContainsDirectiveText(straddlePath, "otelc:ignore")
		require.NoError(t, err)
		assert.True(t, found)
	})

	t.Run("directive longer than scan buffer", func(t *testing.T) {
		longDirective := "otelc:" + strings.Repeat("x", directiveScanBufSize)
		presentPath := writeGoTempFile(t, "package p\n//"+longDirective+"\nfunc Foo() {}\n")
		found, err := FileContainsDirectiveText(presentPath, longDirective)
		require.NoError(t, err)
		assert.True(t, found)

		absentPath := writeGoTempFile(t, "package p\nfunc Foo() {}\n")
		found, err = FileContainsDirectiveText(absentPath, longDirective)
		require.NoError(t, err)
		assert.False(t, found)
	})
}

func BenchmarkFileContainsDirectiveText(b *testing.B) {
	const benchFuncCount = 200
	var sb strings.Builder
	sb.WriteString("package bench\n\nimport \"fmt\"\n\n")
	for i := range benchFuncCount {
		fmt.Fprintf(&sb,
			"// Comment line %d explaining helper behavior.\n"+
				"func fn%d(x int) int {\n\tfmt.Sprintf(\"%%d\", x)\n\treturn x + %d\n}\n\n",
			i, i, i)
	}
	path := filepath.Join(b.TempDir(), "large.go")
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		found, err := FileContainsDirectiveText(path, "otelc:ignore")
		if err != nil {
			b.Fatal(err)
		}
		if found {
			b.Fatal("unexpected directive match")
		}
	}
}

func TestFuncHasCall(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		expected bool
	}{
		{name: "call", body: `Bar()`, expected: true},
		{name: "deferred call", body: `defer Bar()`, expected: true},
		{name: "range over a function", body: `for v := range seq { _ = v }`, expected: true},
		{name: "builtin counts, since a declaration can shadow it", body: `_ = len(s)`, expected: true},
		{name: "local function named like a builtin", body: `close := func() { Bar() }; close()`, expected: true},
		{name: "conversion to a named type counts", body: `_ = string(b)`, expected: true},
		{name: "conversion to a literal type", body: `_ = []byte(s)`, expected: false},
		{name: "call in the argument of a conversion", body: `_ = []byte(Bar())`, expected: true},
		{name: "conversion to a pointer type counts", body: `_ = (*T)(p)`, expected: true},
		{name: "call started by a go statement", body: `go Bar()`, expected: false},
		{name: "argument of a go statement", body: `go Bar(Baz())`, expected: true},
		{name: "goroutine running a literal", body: `go func() { Bar() }()`, expected: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeGoTempFile(t, "package p\nfunc Foo() {\n\t"+tt.body+"\n}\n")
			tree, err := ParseFileFast(path)
			require.NoError(t, err)
			funcDecl, ok := tree.Decls[0].(*dst.FuncDecl)
			require.True(t, ok)
			assert.Equal(t, tt.expected, FuncHasCall(funcDecl))
		})
	}
}

func TestContainsIgnoringCR(t *testing.T) {
	for _, tt := range []struct {
		name   string
		src    string
		needle string
		want   bool
	}{
		{"plain match", "package p\n//custom:trace\n", "//custom:trace", true},
		{"plain miss", "package p\n", "//custom:trace", false},
		{"cr inside directive", "package p\n//custom:\rtrace\n", "//custom:trace", true},
		{"cr inside prefix", "package p\n//otel\rc:ignore\n", "otelc:", true},
		{"crlf line endings without directive", "package p\r\nfunc f() {}\r\n", "//custom:trace", false},
		{"cr present but directive absent", "package p\n//custom:\rother\n", "//custom:trace", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ContainsIgnoringCR([]byte(tt.src), tt.needle))
		})
	}
}

func TestFileContainsDirectiveText_CarriageReturn(t *testing.T) {
	t.Run("cr inside directive", func(t *testing.T) {
		path := writeGoTempFile(t, "package p\n\nfunc Foo() {\n\t//otelc:\rignore\n\tBar()\n}\n")
		found, err := FileContainsDirectiveText(path, "otelc:ignore")
		require.NoError(t, err)
		assert.True(t, found)
	})

	t.Run("control without cr", func(t *testing.T) {
		path := writeGoTempFile(t, "package p\n\nfunc Foo() {\n\t//otelc:ignore\n\tBar()\n}\n")
		found, err := FileContainsDirectiveText(path, "otelc:ignore")
		require.NoError(t, err)
		assert.True(t, found)
	})

	t.Run("cr present but directive absent", func(t *testing.T) {
		path := writeGoTempFile(t, "package p\r\n\r\nfunc Foo() {}\r\n")
		found, err := FileContainsDirectiveText(path, "otelc:ignore")
		require.NoError(t, err)
		assert.False(t, found)
	})

	t.Run("cr inside directive straddling chunk boundary", func(t *testing.T) {
		const straddleOffset = 6
		src := strings.Repeat(" ", directiveScanBufSize-straddleOffset) + "//otel\rc:ignore\n"
		path := writeGoTempFile(t, src)
		found, err := FileContainsDirectiveText(path, "otelc:ignore")
		require.NoError(t, err)
		assert.True(t, found)
	})

	t.Run("cr inside directive longer than scan buffer", func(t *testing.T) {
		longDirective := "otelc:" + strings.Repeat("x", directiveScanBufSize)
		path := writeGoTempFile(t, "package p\n//otelc:\r"+longDirective[len("otelc:"):]+"\nfunc Foo() {}\n")
		found, err := FileContainsDirectiveText(path, longDirective)
		require.NoError(t, err)
		assert.True(t, found)
	})
}

func TestFuncLeadAndGoCommentsDirective(t *testing.T) {
	const src = `package p

//go:nosplit
func Direct() {}

// Documented explains behavior.
//
//go:nosplit
func Documented() {}

//go:nosplit

func BlankLineSeparated() {}

func Plain() {}
`
	root, err := NewAstParser().ParseSource(src)
	require.NoError(t, err)

	byName := make(map[string]*dst.FuncDecl)
	for _, decl := range root.Decls {
		if fn, ok := decl.(*dst.FuncDecl); ok {
			byName[fn.Name.Name] = fn
		}
	}

	assert.True(t, FuncLeadHasDirective(byName["Direct"], "go:nosplit"))
	assert.True(t, FuncLeadHasDirective(byName["Documented"], "go:nosplit"))
	assert.True(t, FuncLeadHasDirective(byName["BlankLineSeparated"], "go:nosplit"))
	assert.False(t, FuncLeadHasDirective(byName["Plain"], "go:nosplit"))
	assert.False(t, FuncLeadHasDirective(nil, "go:nosplit"))

	gf, parseErr := parser.ParseFile(token.NewFileSet(), "p.go", src, parser.ParseComments)
	require.NoError(t, parseErr)
	assert.False(t, CommentGroupHasDirective(nil, "go:nosplit"))
	assert.False(t, GoFuncCommentsHaveDirective(gf, token.NoPos, nil, "go:nosplit"))

	prevEnd := gf.Name.End()
	found := make(map[string]bool)
	for _, decl := range gf.Decls {
		fn, ok := decl.(*goast.FuncDecl)
		if !ok {
			prevEnd = decl.End()
			continue
		}
		found[fn.Name.Name] = GoFuncCommentsHaveDirective(gf, prevEnd, fn, "go:nosplit")
		prevEnd = decl.End()
	}

	assert.True(t, found["Direct"])
	assert.True(t, found["Documented"])
	assert.True(t, found["BlankLineSeparated"])
	assert.False(t, found["Plain"])
	assert.False(t, GoFuncCommentsHaveDirective(nil, token.NoPos, gf.Decls[3].(*goast.FuncDecl), "go:nosplit"))
}
