// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"fmt"
	goast "go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"log/slog"
	"os"
	"path/filepath"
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

func TestApplyFuncRuleSignatureFilterMismatchIsLookupMiss(t *testing.T) {
	parser := ast.NewAstParser()
	root, err := parser.ParseSource(`package main

func Target(value string) error { return nil }
`)
	require.NoError(t, err)

	sig := rule.FuncSignature{Args: []string{"int"}, Returns: []string{"error"}}
	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "mismatch"},
		Func:         "Target",
		Before:       "BeforeTarget",
		Signature:    &sig,
	}

	funcDecl, found, err := ast.FindFuncDecl(root, funcRule, map[string]string{})
	require.NoError(t, err)
	require.False(t, found)

	_, err = newTestPhase().applyFuncRule(t.Context(), funcRule, root, funcDecl, found)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "can not find function Target")
}

func TestApplyFuncRule_ImportAliasMismatchDoesNotError(t *testing.T) {
	root := parseFile(t, `package main

import (
	f "fmt"
)

func Target(value string) error { return nil }
`)
	r := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "mismatch",
			Imports: map[string]string{"traced": "fmt"},
		},
		Func:   "Target",
		Before: "BeforeTarget",
		Path:   "example.com/hook",
	}

	ip := newTestPhase()

	funcDecl, found, err := ast.FindFuncDecl(root, r, ip.importNames)
	require.NoError(t, err)
	ip.appliedFuncIdentities = map[string][]*dst.FuncDecl{r.Identity(): {funcDecl}}

	_, err = ip.applyFuncRule(t.Context(), r, root, funcDecl, found)

	require.NoError(t, err)
	assert.Equal(t, 1, countImportSpecs(root),
		"must not add a redundant import for an alias never referenced by generated code")
}

func TestApplyFuncRule_BlankImportKept(t *testing.T) {
	root := parseFile(t, `package main

func Target(value string) error { return nil }
`)
	r := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "side-effect-driver",
			Imports: map[string]string{"_": "net/http/pprof"},
		},
		Func:   "Target",
		Before: "BeforeTarget",
		Path:   "example.com/hook",
	}

	ip := newTestPhase()

	funcDecl, found, err := ast.FindFuncDecl(root, r, ip.importNames)
	require.NoError(t, err)
	ip.appliedFuncIdentities = map[string][]*dst.FuncDecl{r.Identity(): {funcDecl}}

	_, err = ip.applyFuncRule(t.Context(), r, root, funcDecl, found)

	require.NoError(t, err)
	assert.True(t, fileImportsPath(root, "net/http/pprof"),
		"blank import must still be added for a de-duplicated rule")
}

func TestApplyFuncRule_DotImportConflictStillErrors(t *testing.T) {
	root := parseFile(t, `package main

import rt "runtime"

func Target(value string) error { return nil }
`)
	r := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "dot-conflict",
			Imports: map[string]string{".": "runtime"},
		},
		Func:   "Target",
		Before: "BeforeTarget",
		Path:   "example.com/hook",
	}

	ip := newTestPhase()
	funcDecl, found, err := ast.FindFuncDecl(root, r, ip.importNames)
	require.NoError(t, err)

	_, err = ip.applyFuncRule(t.Context(), r, root, funcDecl, found)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "dot-import conflict")
}

func TestApplyFuncRule_UnusedImportWithFileSelectorDoesNotError(t *testing.T) {
	root := parseFile(t, `package main

import traced "strings"

func Target(value string) error {
	_ = traced.TrimSpace(value)
	return nil
}
`)
	r := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "unused_alias",
			Imports: map[string]string{"traced": "fmt"},
		},
		Func:   "Target",
		Before: "BeforeTarget",
		Path:   "example.com/hook",
	}

	ip := newTestPhase()
	funcDecl, found, err := ast.FindFuncDecl(root, r, ip.importNames)
	require.NoError(t, err)
	ip.appliedFuncIdentities = map[string][]*dst.FuncDecl{r.Identity(): {funcDecl}}

	_, err = ip.applyFuncRule(t.Context(), r, root, funcDecl, found)

	require.NoError(t, err)
	assert.Equal(t, 1, countImportSpecs(root))
}

// testHash stands in for InstFuncRule.Identity() in these unit tests, since
// they exercise collectArguments/collectReturnValues without a real rule.
const testHash = "42"

func syntheticParam(idx int) string {
	return fmt.Sprintf("%s_%s_%d", ignoredParam, testHash, idx)
}

func syntheticUnnamedRetVal(idx int) string {
	return fmt.Sprintf("%s_%s_%d", unnamedRetValName, testHash, idx)
}

func syntheticIgnoredRetVal(idx int) string {
	return fmt.Sprintf("%s_%s_%d", ignoredRetValName, testHash, idx)
}

func TestCollectArguments(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		expected []string
	}{
		{
			name:     "no params no receiver",
			src:      "package main\nfunc F() {}",
			expected: []string{},
		},
		{
			name:     "named params",
			src:      "package main\nfunc F(a int, b string) {}",
			expected: []string{"a", "b"},
		},
		{
			name:     "unnamed params (len(Names) == 0)",
			src:      "package main\nfunc F(int, string) {}",
			expected: []string{syntheticParam(0), syntheticParam(1)},
		},
		{
			name:     "mixed named and unnamed params via group",
			src:      "package main\nfunc F(a, b int) {}",
			expected: []string{"a", "b"},
		},
		{
			name:     "underscore params",
			src:      "package main\nfunc F(_ int, _ string) {}",
			expected: []string{syntheticParam(0), syntheticParam(1)},
		},
		{
			name:     "named receiver",
			src:      "package main\ntype T struct{}\nfunc (t T) F() {}",
			expected: []string{"t"},
		},
		{
			name:     "unnamed receiver",
			src:      "package main\ntype T struct{}\nfunc (T) F() {}",
			expected: []string{syntheticParam(0)},
		},
		{
			name:     "underscore receiver",
			src:      "package main\ntype T struct{}\nfunc (_ T) F() {}",
			expected: []string{syntheticParam(0)},
		},
		{
			name:     "named receiver with params",
			src:      "package main\ntype T struct{}\nfunc (t T) F(a int, b string) {}",
			expected: []string{"t", "a", "b"},
		},
		{
			name:     "unnamed receiver with unnamed params",
			src:      "package main\ntype T struct{}\nfunc (T) F(int, string) {}",
			expected: []string{syntheticParam(0), syntheticParam(1), syntheticParam(2)},
		},
		{
			name:     "underscore param collides with existing synthetic-looking param name",
			src:      fmt.Sprintf("package main\nfunc F(%s int, _ string) {}", syntheticParam(0)),
			expected: []string{syntheticParam(0), syntheticParam(1)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			funcDecl := parseFunc(t, tt.src)
			args := collectArguments(funcDecl, testHash)
			assert.Equal(t, tt.expected, args)
		})
	}
}

func TestCollectReturnValues(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		expected []string
	}{
		{
			name:     "no return values",
			src:      "package main\nfunc F() {}",
			expected: nil,
		},
		{
			name:     "named return values",
			src:      "package main\nfunc F() (a int, b string) { return }",
			expected: []string{"a", "b"},
		},
		{
			name:     "unnamed return values",
			src:      "package main\nfunc F() (int, string) { return 0, \"\" }",
			expected: []string{syntheticUnnamedRetVal(0), syntheticUnnamedRetVal(1)},
		},
		{
			name:     "underscore return values",
			src:      "package main\nfunc F() (_ int, _ string) { return }",
			expected: []string{syntheticIgnoredRetVal(0), syntheticIgnoredRetVal(1)},
		},
		{
			name: "underscore return collides with existing synthetic-looking return name",
			src: fmt.Sprintf(
				"package main\nfunc F() (%s error, _ bool) { return nil, false }",
				syntheticIgnoredRetVal(0),
			),
			expected: []string{syntheticIgnoredRetVal(0), syntheticIgnoredRetVal(1)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			funcDecl := parseFunc(t, tt.src)
			retVals := collectReturnValues(funcDecl, testHash)
			assert.Equal(t, tt.expected, retVals)
		})
	}
}

// Regression for #736: a blank param/receiver and a blank named return share
// one scope, so the two collectors must not rename them to the same identifier.
func TestCollectNamesNoCollision(t *testing.T) {
	tests := []struct {
		name string
		src  string
	}{
		{
			name: "blank param and blank named return",
			src:  "package main\nfunc F(_ int) (_ error) { return nil }",
		},
		{
			name: "unnamed param and blank named return",
			src:  "package main\nfunc F(int) (_ error) { return nil }",
		},
		{
			name: "unnamed receiver and blank named return",
			src:  "package main\ntype T struct{}\nfunc (T) M() (_ error) { return nil }",
		},
		{
			name: "blank receiver and blank named return",
			src:  "package main\ntype T struct{}\nfunc (_ T) M() (_ error) { return nil }",
		},
		{
			name: "unnamed param and unnamed return (control)",
			src:  "package main\nfunc F(int) (int) { return 0 }",
		},
		{
			name: "multiple blanks on both sides",
			src:  "package main\nfunc F(_ int, _ string) (_ error, _ bool) { return nil, false }",
		},
		{
			name: "blank param collides with existing synthetic-looking param name",
			src:  fmt.Sprintf("package main\nfunc F(%s int, _ string) {}", syntheticParam(0)),
		},
		{
			name: "blank return collides with existing synthetic-looking return name",
			src: fmt.Sprintf(
				"package main\nfunc F() (%s error, _ bool) { return nil, false }",
				syntheticIgnoredRetVal(0),
			),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file, funcDecl := parseFileFunc(t, tt.src)

			// Mirror insertTJump: returns are collected first, then arguments.
			retVals := collectReturnValues(funcDecl, testHash)
			args := collectArguments(funcDecl, testHash)

			seen := make(map[string]struct{})
			for _, name := range append(append([]string{}, retVals...), args...) {
				require.NotEqual(t, ast.IdentIgnore, name, "blank binding was left unnamed")
				_, dup := seen[name]
				require.Falsef(t, dup, "binding %q generated in two positions", name)
				seen[name] = struct{}{}
			}

			requireTypeChecks(t, renderFile(t, file))
		})
	}
}

// Regression for #1014: syntheticNamer previously only checked names against
// the function's own signature, so a blank param/return could still be
// renamed to something that shadows a package-level identifier written in
// the bare "prefixN" style the old scheme produced. Salting every generated
// name with the rule's identity hash means it can never collide with that
// bare form, so the global is never shadowed - without having to resolve
// every identifier visible in the function's scope.
func TestSyntheticNamesDoNotShadowBareStyleGlobal(t *testing.T) {
	src := "package main\n" +
		"var _ignoredParam0 = \"important\"\n" +
		"func foo(_ int, _ignoredParam1 string) string { return _ignoredParam0 }"
	funcDecl := parseFunc(t, src)

	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "foo-rule"},
		Func:         "foo",
		Before:       "BeforeFoo",
		Path:         "example.com/hook",
	}

	args := collectArguments(funcDecl, funcRule.Identity())
	assert.NotContains(t, args, "_ignoredParam0", "synthetic name must not shadow the package-level global")
	assert.Equal(t, "_ignoredParam1", args[1], "named param must be left untouched")
}

// parseFileFunc parses source into a file and returns it alongside the first
// function declaration it contains.
func parseFileFunc(t *testing.T, source string) (*dst.File, *dst.FuncDecl) {
	t.Helper()
	file := parseFile(t, source)
	for _, decl := range file.Decls {
		if funcDecl, ok := decl.(*dst.FuncDecl); ok {
			return file, funcDecl
		}
	}
	require.Fail(t, "no function declaration found in source")
	return nil, nil
}

// renderFile restores a dst.File back to Go source code.
func renderFile(t *testing.T, file *dst.File) string {
	t.Helper()
	var buf strings.Builder
	require.NoError(t, decorator.Fprint(&buf, file))
	return buf.String()
}

// requireTypeChecks fails the test unless src is valid, type-correct Go.
func requireTypeChecks(t *testing.T, src string) {
	t.Helper()
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, "src.go", src, parser.AllErrors)
	require.NoErrorf(t, err, "generated code does not parse:\n%s", src)
	conf := types.Config{Importer: importer.Default()}
	_, err = conf.Check("main", fset, []*goast.File{parsed}, nil)
	require.NoErrorf(t, err, "generated code does not type-check:\n%s", src)
}

// newTrampolineJump builds an if statement shaped like the one buildTJump
// produces: a labelled if whose else block holds the deferred after-call. The
// label is what findJumpPoint keys on, so a jump without it is just an
// ordinary if as far as this function is concerned.
func newTrampolineJump(labelled bool) *dst.IfStmt {
	// Mirrors buildTJump: the init defines the hook context and skip flag from
	// the before-call, and the else block defers the after-call.
	init := ast.DefineStmts(
		ast.Exprs(ast.Ident("hookCtx"), ast.Ident("skip")),
		ast.Exprs(ast.CallTo("beforeCall", nil, nil)),
	)
	elseBlock := ast.Block(ast.DeferStmt(ast.CallTo("afterCall", nil, nil)))

	jump := ast.IfStmt(init, ast.Ident("skip"), ast.Block(ast.EmptyStmt()), elseBlock)
	if labelled {
		jump.Decs.If.Append(tJumpLabel)
	}
	return jump
}

// chainJump nests inner inside outer's else block the way insertToFunc does,
// separating the existing statement from the new jump with an empty statement.
// That leaves the else block with more than one statement, which is the
// condition findJumpPoint recurses on.
func chainJump(t *testing.T, outer, inner *dst.IfStmt) {
	t.Helper()

	elseBlock, ok := outer.Else.(*dst.BlockStmt)
	require.True(t, ok, "a trampoline jump should always carry a block else")
	elseBlock.List = append(elseBlock.List, ast.EmptyStmt(), inner)
}

func TestFindJumpPointIgnoresUnlabelledIf(t *testing.T) {
	// Without the trampoline label this is an ordinary if statement that
	// happened to be first in the function body. Returning a block here would
	// splice a trampoline into unrelated user code.
	jump := newTrampolineJump(false)

	assert.Nil(t, findJumpPoint(jump))
}

func TestFindJumpPointReturnsElseBlockOfLoneJump(t *testing.T) {
	jump := newTrampolineJump(true)

	point := findJumpPoint(jump)

	require.NotNil(t, point)
	assert.Equal(t, jump.Else, point, "the only jump present is the insertion point")
}

func TestFindJumpPointDescendsToLastJumpInChain(t *testing.T) {
	// Two rules already applied to the same function, so the second jump lives
	// inside the first one's else block. A third has to land inside the second,
	// not the first, or the rules stop nesting in the order they were applied.
	first := newTrampolineJump(true)
	second := newTrampolineJump(true)
	chainJump(t, first, second)

	point := findJumpPoint(first)

	require.NotNil(t, point)
	assert.Equal(t, second.Else, point, "insertion belongs in the innermost jump")
	assert.NotEqual(t, first.Else, point)
}

func TestFindJumpPointDescendsThroughSeveralJumps(t *testing.T) {
	// The descent is recursive, so a longer chain must still reach the end
	// rather than stopping one level in.
	first := newTrampolineJump(true)
	second := newTrampolineJump(true)
	third := newTrampolineJump(true)
	chainJump(t, first, second)
	chainJump(t, second, third)

	point := findJumpPoint(first)

	require.NotNil(t, point)
	assert.Equal(t, third.Else, point, "insertion belongs at the end of the chain")
}

func TestFindJumpPointStopsAtUnlabelledTail(t *testing.T) {
	// A chain whose last statement is not a labelled jump has no further
	// insertion point beneath it, so the descent reports nothing rather than
	// guessing at a block.
	first := newTrampolineJump(true)
	tail := newTrampolineJump(false)
	chainJump(t, first, tail)

	assert.Nil(t, findJumpPoint(first))
}

// context.go is the source of truth that api.tmpl mirrors; it lives in the
// sibling pkg/ module, so the path is relative to this package dir.
const hookContextSource = "../../../pkg/hook/context.go"

// TestAPITemplateMatchesHookContext keeps api.tmpl byte-identical to
// pkg/hook/context.go (issue #899). api.tmpl is embedded and parsed for its
// HookContext decls, so any drift silently desyncs the generated interface.
// We compare the embedded templateAPI, i.e. the exact bytes the tool builds in.
func TestAPITemplateMatchesHookContext(t *testing.T) {
	source, err := os.ReadFile(hookContextSource)
	require.NoError(t, err)

	require.Equal(t, string(source), templateAPI,
		"%s and api.tmpl have drifted; re-sync with `make build` "+
			"(or `cp %s tool/internal/instrument/api.tmpl`)",
		hookContextSource, hookContextSource)
}

func TestParseFileMissingFile(t *testing.T) {
	ip := &instrumentPhase{}
	_, err := ip.parseFile("/nonexistent/path/source.go")
	require.Error(t, err)
}

func TestInstrumentParseFileError(t *testing.T) {
	ip := &instrumentPhase{}

	rset := rule.NewInstRuleSet("example.com/pkg")
	rset.FuncRules["/nonexistent/does-not-exist.go"] = []*rule.InstFuncRule{
		{
			InstBaseRule: rule.InstBaseRule{Name: "test-rule"},
			Func:         "Foo",
			Before:       "BeforeFoo",
			Path:         "example.com/hook",
		},
	}

	err := ip.instrument(t.Context(), rset)
	require.Error(t, err)
}

func TestInstrument_WriteInstrumentedError(t *testing.T) {
	// A valid source file whose path does not match compileArgs causes writeInstrumented to fail.
	tmp := t.TempDir()
	src := filepath.Join(tmp, "source.go")
	require.NoError(t, os.WriteFile(src, []byte("package main\nvar X = 1\n"), 0o644))

	ip := &instrumentPhase{
		logger:      slog.New(slog.DiscardHandler),
		workDir:     tmp,
		compileArgs: []string{"other.go"}, // doesn't match src, causing writeInstrumented to error
	}

	rset := rule.NewInstRuleSet("main")
	rset.DeclRules[src] = []*rule.InstDeclRule{
		{
			InstBaseRule: rule.InstBaseRule{Name: "test-rule"},
			Identifier:   "X",
			Replace:      "2",
		},
	}

	err := ip.instrument(t.Context(), rset)
	require.Error(t, err)
}

func TestCreateTJumpIfGenericReceiverTypeArgs(t *testing.T) {
	file, funcDecl := parseFileFunc(t, `package main
type GenStruct[T any] struct{}
func (g *GenStruct[T]) Reset() error { return nil }
`)

	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "reset-rule"},
		Func:         "Reset",
		Before:       "BeforeReset",
		After:        "AfterReset",
		Path:         "example.com/hook",
	}

	retVals := collectReturnValues(funcDecl, funcRule.Identity())
	args := collectArguments(funcDecl, funcRule.Identity())
	tjump := createTJumpIf(file, funcRule, funcDecl, args, retVals)
	require.NotNil(t, tjump)

	// Verify beforeCall contains type argument [T]
	assignStmt, ok := tjump.Init.(*dst.AssignStmt)
	require.True(t, ok)
	require.Len(t, assignStmt.Rhs, 1)
	beforeCall, ok := assignStmt.Rhs[0].(*dst.CallExpr)
	require.True(t, ok)
	beforeIndex, ok := beforeCall.Fun.(*dst.IndexExpr)
	require.True(t, ok, "beforeCall should be an IndexExpr with type argument")
	assert.Equal(t, "T", beforeIndex.Index.(*dst.Ident).Name)

	// Verify afterCall contains type argument [T]
	elseBlock, ok := tjump.Else.(*dst.BlockStmt)
	require.True(t, ok)
	require.Len(t, elseBlock.List, 1)
	deferStmt, ok := elseBlock.List[0].(*dst.DeferStmt)
	require.True(t, ok)
	afterCall := deferStmt.Call
	afterIndex, ok := afterCall.Fun.(*dst.IndexExpr)
	require.True(t, ok, "afterCall should be an IndexExpr with type argument")
	assert.Equal(t, "T", afterIndex.Index.(*dst.Ident).Name)
}

func TestCollectArgumentsNamesBlankReceiverTypeParams(t *testing.T) {
	typeParam := func(idx int) string { return fmt.Sprintf("%s_%s_%d", ignoredTypeParam, testHash, idx) }
	tests := []struct {
		name     string
		src      string
		recvType string
		args     []string
	}{
		{
			name:     "pointer receiver with one blank type parameter",
			src:      "package main\ntype S[T any] struct{}\nfunc (s *S[_]) F() {}",
			recvType: "*S[" + typeParam(0) + "]",
			args:     []string{"s"},
		},
		{
			name:     "unnamed receiver with a blank type parameter",
			src:      "package main\ntype S[T any] struct{}\nfunc (S[_]) F() {}",
			recvType: "S[" + typeParam(0) + "]",
			args:     []string{syntheticParam(1)},
		},
		{
			name:     "named and blank type parameters",
			src:      "package main\ntype M[K comparable, V any] struct{}\nfunc (m M[K, _]) F() {}",
			recvType: "M[K, " + typeParam(0) + "]",
			args:     []string{"m"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			funcDecl := parseFunc(t, tt.src)
			args := collectArguments(funcDecl, testHash)
			assert.Equal(t, tt.args, args)
			recvType, err := ast.RenderExpr(funcDecl.Recv.List[0].Type)
			require.NoError(t, err)
			assert.Equal(t, tt.recvType, recvType)
		})
	}
}

func TestCollectArgumentsNamesBlankFuncTypeParams(t *testing.T) {
	typeParam := func(idx int) string { return fmt.Sprintf("%s_%s_%d", ignoredTypeParam, testHash, idx) }
	tests := []struct {
		name           string
		src            string
		wantTypeParams []string
		wantArgs       []string
	}{
		{
			name:           "single blank type parameter",
			src:            "package main\nfunc F[_ any](x int) int { return x }",
			wantTypeParams: []string{typeParam(0)},
			wantArgs:       []string{"x"},
		},
		{
			name:           "named and blank type parameters",
			src:            "package main\nfunc First[T any, _ comparable](x T) T { return x }",
			wantTypeParams: []string{"T", typeParam(0)},
			wantArgs:       []string{"x"},
		},
		{
			name:           "multiple blank type parameters in one field",
			src:            "package main\nfunc IgnoreAll[_, _ any](v int) int { return v }",
			wantTypeParams: []string{typeParam(0), typeParam(1)},
			wantArgs:       []string{"v"},
		},
		{
			name: "avoids colliding with existing type parameter name",
			src: fmt.Sprintf(
				"package main\nfunc Collide[%s any, _ any]() {}",
				typeParam(0),
			),
			wantTypeParams: []string{typeParam(0), typeParam(1)},
			wantArgs:       []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			funcDecl := parseFunc(t, tt.src)
			args := collectArguments(funcDecl, testHash)
			assert.Equal(t, tt.wantArgs, args)

			var gotTypeParams []string
			for _, field := range funcDecl.Type.TypeParams.List {
				for _, ident := range field.Names {
					gotTypeParams = append(gotTypeParams, ident.Name)
				}
			}
			assert.Equal(t, tt.wantTypeParams, gotTypeParams)
		})
	}
}

func TestCreateTJumpIfMultipleGenericReceiverTypeArgs(t *testing.T) {
	file, funcDecl := parseFileFunc(t, `package main
type GenStruct[K comparable, V any] struct{}
func (g *GenStruct[K, V]) Clear() error { return nil }
`)

	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "clear-rule"},
		Func:         "Clear",
		Before:       "BeforeClear",
		After:        "AfterClear",
		Path:         "example.com/hook",
	}

	retVals := collectReturnValues(funcDecl, funcRule.Identity())
	args := collectArguments(funcDecl, funcRule.Identity())
	tjump := createTJumpIf(file, funcRule, funcDecl, args, retVals)
	require.NotNil(t, tjump)

	elseBlock, ok := tjump.Else.(*dst.BlockStmt)
	require.True(t, ok)
	deferStmt, ok := elseBlock.List[0].(*dst.DeferStmt)
	require.True(t, ok)
	afterCall := deferStmt.Call
	afterIndexList, ok := afterCall.Fun.(*dst.IndexListExpr)
	require.True(t, ok, "afterCall should be an IndexListExpr with type arguments")
	require.Len(t, afterIndexList.Indices, 2)
	assert.Equal(t, "K", afterIndexList.Indices[0].(*dst.Ident).Name)
	assert.Equal(t, "V", afterIndexList.Indices[1].(*dst.Ident).Name)
}

func TestApplyFuncRule_RuntimeImportFollowsBuildWideIgnoreUsage(t *testing.T) {
	hookDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(hookDir, "hook.go"),
		[]byte("package hook\n\nfunc HBefore(ctx HookContext, p1 string) {}\n"),
		0o600,
	))

	newTargetRoot := func(t *testing.T) (*dst.File, *dst.FuncDecl) {
		t.Helper()
		root := parseFile(t, `package main

func HookedFunc(p1 string) {}
`)
		return root, findFuncDeclInFile(t, root, "HookedFunc")
	}

	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook-rule"},
		Func:         "HookedFunc",
		Before:       "HBefore",
		ResolvedPath: hookDir,
	}

	t.Run("build never uses //otelc:ignore", func(t *testing.T) {
		root, funcDecl := newTargetRoot(t)
		ip := newTestPhase()
		ip.target = root
		ip.parser = ast.NewAstParser()

		_, err := ip.applyFuncRule(t.Context(), funcRule, root, funcDecl, true)
		require.NoError(t, err)

		src := renderFile(t, root)
		assert.NotContains(
			t,
			src,
			`"runtime"`,
			"no otelc:ignore anywhere in the build means no reason to import runtime",
		)
		assert.NotContains(t, src, "HooksSuppressed")
	})

	t.Run("build uses //otelc:ignore somewhere", func(t *testing.T) {
		root, funcDecl := newTargetRoot(t)
		ip := newTestPhase()
		ip.target = root
		ip.parser = ast.NewAstParser()
		ip.buildUsesIgnoreDirective = true

		_, err := ip.applyFuncRule(t.Context(), funcRule, root, funcDecl, true)
		require.NoError(t, err)

		src := renderFile(t, root)
		assert.NotContains(t, src, `"runtime"`)
		assert.Contains(t, src, `_ "unsafe"`)
		assert.Contains(t, src, "//go:linkname otelc_HooksSuppressed runtime.HooksSuppressed")
		assert.Contains(t, src, "otelc_HooksSuppressed()")
	})

	t.Run("file already uses the name runtime for another package", func(t *testing.T) {
		root := parseFile(t, `package main

import runtime "example.com/app/runtime"

var _ = runtime.Start

func HookedFunc(p1 string) {}
`)
		ip := newTestPhase()
		ip.target = root
		ip.parser = ast.NewAstParser()
		ip.buildUsesIgnoreDirective = true

		funcDecl := findFuncDeclInFile(t, root, "HookedFunc")
		_, err := ip.applyFuncRule(t.Context(), funcRule, root, funcDecl, true)
		require.NoError(t, err)

		src := renderFile(t, root)
		assert.NotContains(t, src, "otelcRuntime")
		assert.Contains(t, src, "otelc_HooksSuppressed()")
		assert.Contains(t, src, "//go:linkname otelc_HooksSuppressed runtime.HooksSuppressed")
		assert.Contains(t, src, `runtime "example.com/app/runtime"`)
	})
}

func TestInstrumentFile_FindFuncDeclErrorIsWrapped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.go")
	require.NoError(t, os.WriteFile(path, []byte("package main\n\nfunc Target(x int) {}\n"), 0o600))

	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "bad-filter"},
		Func:         "Target",
		Param:        "[]",
	}

	ip := newTestPhase()
	_, err := ip.instrumentFile(t.Context(), path, []rule.InstRule{funcRule})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "finding function Target")
}

func TestInstrumentFile_ApplyIgnoredCallSitesErrorIsWrapped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.go")
	src := "package main\n\nfunc Run() error {\n\t//otelc:ignore\n\treturn hooked()\n}\n\nfunc hooked() error { return nil }\n"
	require.NoError(t, os.WriteFile(path, []byte(src), 0o600))

	ip := newTestPhase()
	_, err := ip.instrumentFile(t.Context(), path, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "applying //otelc:ignore call sites")
}

func TestWriteInstrumentedDebugCopiesSourceWithDiff(t *testing.T) {
	buildDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, buildDir)
	t.Setenv(util.EnvOtelcDebug, "1")
	original := filepath.Join(t.TempDir(), "source.go")
	require.NoError(t, os.WriteFile(original, []byte("package main\n\nvar X = 1\n"), 0o644))
	root, err := ast.NewAstParser().ParseSource("package main\n\nvar X = 2\n")
	require.NoError(t, err)
	ip := newTestPhase()
	ip.workDir = t.TempDir()
	ip.compileArgs = []string{"-p", "example.com/app", original}
	require.NoError(t, ip.writeInstrumented(root, original, nil))
	debugFile := util.GetBuildTemp(filepath.Join("debug", "example_com_app", "source.go"))
	content, err := os.ReadFile(debugFile)
	require.NoError(t, err)
	assert.Contains(t, string(content), "var X = 2")
	content, err = os.ReadFile(debugFile + ".diff")
	require.NoError(t, err)
	assert.Contains(t, string(content), "-var X = 1")
	assert.Contains(t, string(content), "+var X = 2")
}

// TestWriteGlobalsPrefixesHookContextToPreventUserPackageClash verifies that the
// HookContext interface injected into package scope is renamed to OtelHookContext
// so it does not collide with a user-defined HookContext type in the same package (issue #1820).
func TestWriteGlobalsPrefixesHookContextToPreventUserPackageClash(t *testing.T) {
	workDir := t.TempDir()
	ip := newTestPhase()
	ip.workDir = workDir

	require.NoError(t, ip.writeGlobals("mypkg"))

	globalsPath := filepath.Join(workDir, otelcGlobalsFile)
	data, err := os.ReadFile(globalsPath)
	require.NoError(t, err)

	content := string(data)
	assert.Contains(t, content, "type OtelHookContext interface")
	assert.NotContains(t, content, "type HookContext interface")

	// Parse both the generated globals and a user source file that defines a HookContext type.
	fset := token.NewFileSet()
	userSrc := "package mypkg\n\ntype HookContext struct { ID string }\n"
	userFile, err := parser.ParseFile(fset, "user.go", userSrc, 0)
	require.NoError(t, err)

	globalsFile, err := parser.ParseFile(fset, "otelc.globals.go", content, 0)
	require.NoError(t, err)

	// Typecheck the package containing both files. Before the fix, this failed with:
	// "HookContext redeclared in this block".
	conf := types.Config{
		Importer: importer.Default(),
	}
	info := &types.Info{}
	pkg, err := conf.Check("mypkg", fset, []*goast.File{userFile, globalsFile}, info)
	require.NoError(t, err, "user HookContext should not collide with injected OtelHookContext")
	assert.NotNil(t, pkg)
}

func TestWriteGlobalsSkipsStackHelpersWhenDeclaredInRuntimeFile(t *testing.T) {
	t.Run("declares_linkname_vars_without_runtime_file", func(t *testing.T) {
		workDir := t.TempDir()
		ip := newTestPhase()
		ip.workDir = workDir
		ip.target = &dst.File{}
		require.NoError(t, ip.materializeTemplate())

		require.NoError(t, ip.writeGlobals("mypkg"))

		data, err := os.ReadFile(filepath.Join(workDir, otelcGlobalsFile))
		require.NoError(t, err)
		content := string(data)
		assert.Contains(t, content, `import _ "unsafe"`)
		assert.Contains(t, content, "//go:linkname OtelGetStackImpl "+util.StackHelperGetSymbol)
		assert.Contains(t, content, "//go:linkname OtelPrintStackImpl "+util.StackHelperPrintSymbol)
	})

	t.Run("declares_linkname_vars_when_runtime_file_only_has_imports", func(t *testing.T) {
		workDir := t.TempDir()
		runtimePath := filepath.Join(workDir, util.OtelcRuntimeFile)
		fileOnlySrc := []byte("package mypkg\n\nimport _ \"example.com/filehook\"\n")
		require.NoError(t, os.WriteFile(runtimePath, fileOnlySrc, 0o600))

		ip := newTestPhase()
		ip.workDir = workDir
		ip.target = &dst.File{}
		ip.compileArgs = []string{"compile", runtimePath}
		require.NoError(t, ip.materializeTemplate())

		require.NoError(t, ip.writeGlobals("mypkg"))

		data, err := os.ReadFile(filepath.Join(workDir, otelcGlobalsFile))
		require.NoError(t, err)
		content := string(data)
		assert.Contains(t, content, `import _ "unsafe"`)
		assert.Contains(t, content, "//go:linkname OtelGetStackImpl "+util.StackHelperGetSymbol)
		assert.Contains(t, content, "//go:linkname OtelPrintStackImpl "+util.StackHelperPrintSymbol)
	})

	t.Run("omits_duplicate_vars_when_runtime_file_declares_them", func(t *testing.T) {
		workDir := t.TempDir()
		runtimeSrc := "package mypkg\n\nimport _ \"unsafe\"\n\n" +
			"//go:linkname OtelGetStackImpl " + util.StackHelperGetSymbol + "\n" +
			"var OtelGetStackImpl func() []byte\n\n" +
			"//go:linkname OtelPrintStackImpl " + util.StackHelperPrintSymbol + "\n" +
			"var OtelPrintStackImpl func([]byte)\n"
		runtimePath := filepath.Join(workDir, util.OtelcRuntimeFile)
		require.NoError(t, os.WriteFile(runtimePath, []byte(runtimeSrc), 0o600))

		ip := newTestPhase()
		ip.workDir = workDir
		ip.target = &dst.File{}
		ip.compileArgs = []string{"compile", runtimePath}
		require.NoError(t, ip.materializeTemplate())

		require.NoError(t, ip.writeGlobals("mypkg"))

		data, err := os.ReadFile(filepath.Join(workDir, otelcGlobalsFile))
		require.NoError(t, err)
		content := string(data)
		assert.NotContains(t, content, `import _ "unsafe"`)
		assert.NotContains(t, content, "OtelGetStackImpl")
		assert.NotContains(t, content, "OtelPrintStackImpl")
		assert.Contains(t, content, "type OtelHookContext interface")

		fset := token.NewFileSet()
		runtimeAST, err := parser.ParseFile(fset, util.OtelcRuntimeFile, runtimeSrc, 0)
		require.NoError(t, err)
		globalsAST, err := parser.ParseFile(fset, otelcGlobalsFile, content, 0)
		require.NoError(t, err)

		conf := types.Config{Importer: importer.Default()}
		_, err = conf.Check("mypkg", fset, []*goast.File{runtimeAST, globalsAST}, &types.Info{})
		require.NoError(t, err)
	})
}

func TestRenameHookContextDecl(t *testing.T) {
	p := ast.NewAstParser()
	f, err := p.ParseSource(`package test

func F() {}

var V int

type Other struct{}

type HookContext interface{}
`)
	require.NoError(t, err)
	renameHookContextDecl(f.Decls)

	typeOther := f.Decls[2].(*dst.GenDecl).Specs[0].(*dst.TypeSpec)
	assert.Equal(t, "Other", typeOther.Name.Name)

	typeHookContext := f.Decls[3].(*dst.GenDecl).Specs[0].(*dst.TypeSpec)
	assert.Equal(t, "OtelHookContext", typeHookContext.Name.Name)
}

// bodylessSource declares Asm the way a package does for a routine written in
// assembly: a signature and no body.
const bodylessSource = `package main

//otelc:span
func Asm(x int) int

func Plain() {}
`

func TestApplyFuncRule_BodylessFunctionIsAnError(t *testing.T) {
	root, err := ast.NewAstParser().ParseSource(bodylessSource)
	require.NoError(t, err)

	r := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook_asm"},
		Func:         "Asm",
		Before:       "BeforeAsm",
		After:        "AfterAsm",
		Path:         "example.com/hooks",
	}
	funcDecl, found, err := ast.FindFuncDecl(root, r, map[string]string{})
	require.NoError(t, err)
	require.True(t, found)

	modified, err := newTestPhase().applyFuncRule(t.Context(), r, root, funcDecl, found)

	require.Error(t, err)
	assert.False(t, modified)
	assert.Contains(t, err.Error(), `rule "hook_asm" cannot instrument function Asm`)
	assert.Contains(t, err.Error(), "without a body")
}

func TestApplyFuncRule_BodylessFunctionWithIgnoreDirectiveIsSkipped(t *testing.T) {
	root, err := ast.NewAstParser().ParseSource(`package main

//otelc:ignore
func Asm(x int) int
`)
	require.NoError(t, err)

	r := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook_asm"},
		Func:         "Asm",
		Before:       "BeforeAsm",
		Path:         "example.com/hooks",
	}
	funcDecl, found, err := ast.FindFuncDecl(root, r, map[string]string{})
	require.NoError(t, err)
	require.True(t, found)

	modified, err := newTestPhase().applyFuncRule(t.Context(), r, root, funcDecl, found)

	require.NoError(t, err)
	assert.False(t, modified)
}

func TestApplyFuncRule_NosplitSafety(t *testing.T) {
	tests := []struct {
		name string
		src  string
	}{
		{
			name: "direct directive",
			src: `package main

//go:nosplit
func Fast(x int) int { return x }
`,
		},
		{
			name: "directive with doc comment",
			src: `package main

// Fast does work without splitting the stack.
//go:nosplit
func Fast(x int) int { return x }
`,
		},
		{
			name: "blank-line-separated directive",
			src: `package main

//go:nosplit

func Fast(x int) int { return x }
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, err := ast.NewAstParser().ParseSource(tt.src)
			require.NoError(t, err)

			r := &rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{
					Name:    "hook_fast",
					Imports: map[string]string{"_": "example.com/sideeffect"},
				},
				Func:   "Fast",
				Before: "BeforeFast",
				Path:   "example.com/hooks",
			}
			funcDecl, found, err := ast.FindFuncDecl(root, r, map[string]string{})
			require.NoError(t, err)
			require.True(t, found)

			ip := newTestPhase()
			modified, err := ip.applyFuncRule(t.Context(), r, root, funcDecl, found)

			require.Error(t, err)
			assert.False(t, modified)
			assert.Contains(
				t,
				err.Error(),
				`inject_hooks rule "hook_fast" cannot instrument //go:nosplit function Fast`,
			)
			assert.Empty(t, root.Imports)
			assert.Empty(t, ip.appliedFuncIdentities)
		})
	}

	t.Run("skips nosplit function with //otelc:ignore", func(t *testing.T) {
		root, err := ast.NewAstParser().ParseSource(`package main

//go:nosplit
//otelc:ignore
func Fast(x int) int { return x }
`)
		require.NoError(t, err)

		r := &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "hook_fast"},
			Func:         "Fast",
			Before:       "BeforeFast",
			Path:         "example.com/hooks",
		}
		funcDecl, found, err := ast.FindFuncDecl(root, r, map[string]string{})
		require.NoError(t, err)
		require.True(t, found)

		modified, err := newTestPhase().applyFuncRule(t.Context(), r, root, funcDecl, found)

		require.NoError(t, err)
		assert.False(t, modified)
	})

	t.Run("allows function without //go:nosplit", func(t *testing.T) {
		root, err := ast.NewAstParser().ParseSource(`package main

func Plain(x int) int { return x }
`)
		require.NoError(t, err)

		r := &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "hook_plain"},
			Func:         "Plain",
			Before:       "BeforePlain",
			Path:         "example.com/hooks",
		}
		funcDecl, found, err := ast.FindFuncDecl(root, r, map[string]string{})
		require.NoError(t, err)
		require.True(t, found)

		require.NoError(t, checkFuncNosplitSafety(r, funcDecl))
	})

	t.Run("includes receiver for nosplit method target", func(t *testing.T) {
		root, err := ast.NewAstParser().ParseSource(`package main

type S struct{}

//go:nosplit
func (s *S) Fast(x int) int { return x }
`)
		require.NoError(t, err)

		r := &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "hook_method"},
			Recv:         "*S",
			Func:         "Fast",
			Before:       "BeforeFast",
			Path:         "example.com/hooks",
		}
		funcDecl, found, err := ast.FindFuncDecl(root, r, map[string]string{})
		require.NoError(t, err)
		require.True(t, found)

		modified, err := newTestPhase().applyFuncRule(t.Context(), r, root, funcDecl, found)

		require.Error(t, err)
		assert.False(t, modified)
		assert.Contains(
			t,
			err.Error(),
			`inject_hooks rule "hook_method" cannot instrument //go:nosplit function (*S).Fast`,
		)
	})
}

func TestApplyRawRule_BodylessFunctionIsAnError(t *testing.T) {
	root, err := ast.NewAstParser().ParseSource(bodylessSource)
	require.NoError(t, err)

	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "raw_asm"},
		Func:         "Asm",
		Raw:          `println("enter")`,
	}

	_, err = newTestPhase().applyRawRule(t.Context(), r, root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), `rule "raw_asm" cannot instrument function Asm`)
}

func TestApplyDirectiveRule_BodylessFunctionIsAnError(t *testing.T) {
	root, err := ast.NewAstParser().ParseSource(bodylessSource)
	require.NoError(t, err)

	r := &rule.InstDirectiveRule{
		InstBaseRule: rule.InstBaseRule{Name: "span_directive"},
		Directive:    "otelc:span",
		Template:     `println("span start: {{.FuncName}}")`,
	}

	modified, err := newTestPhase().applyDirectiveRule(t.Context(), r, root)

	require.Error(t, err)
	assert.False(t, modified)
	assert.Contains(t, err.Error(), `rule "span_directive" cannot instrument function Asm`)
}

func TestWriteGlobalsSkipsStackHelpersWhenDeclaredInRuntimeCoverFile(t *testing.T) {
	runtimeSrc := "//line /src/lib/otelc.runtime.go:1:1\npackage mypkg\n\nimport _ \"unsafe\"\n\n" +
		"//go:linkname OtelGetStackImpl " + util.StackHelperGetSymbol + "\n" +
		"var OtelGetStackImpl func() []byte\n\n" +
		"//go:linkname OtelPrintStackImpl " + util.StackHelperPrintSymbol + "\n" +
		"var OtelPrintStackImpl func([]byte)\n"
	tests := []struct {
		name         string
		file         string
		wantHelpers  bool
		wantDeclared bool
	}{
		{name: "cover output of runtime file", file: otelcRuntimeCoverFile, wantDeclared: true},
		{name: "other cover output", file: "lib.cover.go", wantHelpers: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workDir := t.TempDir()
			runtimePath := filepath.Join(workDir, tt.file)
			require.NoError(t, os.WriteFile(runtimePath, []byte(runtimeSrc), 0o600))

			ip := newTestPhase()
			ip.workDir = workDir
			ip.target = &dst.File{}
			ip.compileArgs = []string{"compile", runtimePath}
			require.NoError(t, ip.materializeTemplate())
			assert.Equal(t, tt.wantDeclared, ip.runtimeFileDeclaresStackHelpers())

			require.NoError(t, ip.writeGlobals("mypkg"))

			data, err := os.ReadFile(filepath.Join(workDir, otelcGlobalsFile))
			require.NoError(t, err)
			content := string(data)
			assert.Equal(t, tt.wantHelpers, strings.Contains(content, "OtelGetStackImpl"))
			assert.Equal(t, tt.wantHelpers, strings.Contains(content, "OtelPrintStackImpl"))
			assert.Contains(t, content, "type OtelHookContext interface")
		})
	}
}
