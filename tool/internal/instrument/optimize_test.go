// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"fmt"
	"testing"

	"github.com/dave/dst"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
)

// Helper function to parse Go source code into a function decl
func parseFunc(t *testing.T, source string) *dst.FuncDecl {
	funcDecl, _ := parseFuncWithImports(t, source)
	return funcDecl
}

// Helper function to parse Go source code into a function decl, alongside
// its enclosing file's import alias map (see ast.ImportAliasMap).
func parseFuncWithImports(t *testing.T, source string) (*dst.FuncDecl, map[string]string) {
	file := parseFile(t, source)
	for _, decl := range file.Decls {
		if funcDecl, ok := decl.(*dst.FuncDecl); ok {
			return funcDecl, ast.ImportAliasMap(file, nil)
		}
	}
	require.Fail(t, "no function declaration found in source")
	return nil, nil
}

// Helper function to parse Go snippet into statements
func parseSnippet(t *testing.T, source string) []dst.Stmt {
	parser := ast.NewAstParser()
	stmts, err := parser.ParseSnippet(source)
	require.NoError(t, err)
	return stmts
}

// Helper function to create an if statement with trampoline-jump-if from source
func parseIfStmt(t *testing.T, source string) *dst.IfStmt {
	stmts := parseSnippet(t, source)
	require.Len(t, stmts, 1)
	ifStmt, ok := stmts[0].(*dst.IfStmt)
	require.True(t, ok)
	// Add the trampoline label
	ifStmt.Decs.If = []string{tJumpLabel}
	return ifStmt
}

func TestMustTJump(t *testing.T) {
	tests := []struct {
		name        string
		source      string
		decorations []string
		valid       bool
	}{
		{
			name: "valid trampoline-jump-if with label",
			source: `if condition {
				// valid trampoline-jump-if
			}`,
			decorations: []string{tJumpLabel},
			valid:       true,
		},
		{
			name: "no decorations should be invalid",
			source: `if condition {
				// no decorations
			}`,
			decorations: []string{},
			valid:       false,
		},
		{
			name: "wrong label should be invalid",
			source: `if condition {
				// wrong label
			}`,
			decorations: []string{"wrong-label"},
			valid:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Parse the if statement but don't add automatic label
			stmts := parseSnippet(t, tt.source)
			require.Len(t, stmts, 1)
			ifStmt, ok := stmts[0].(*dst.IfStmt)
			require.True(t, ok)

			// Set the decorations manually to test different scenarios
			ifStmt.Decs.If = tt.decorations

			// Test the validation logic directly
			hasLabel := len(ifStmt.Decs.If) == 1 && ifStmt.Decs.If[0] == tJumpLabel
			if tt.valid {
				assert.True(t, hasLabel, "expected valid trampoline-jump-if")
				// Only call mustTJump for valid cases since it uses ex.Fatalf
				assert.NotPanics(t, func() {
					mustTJump(ifStmt)
				})
			} else {
				assert.False(t, hasLabel, "expected invalid trampoline-jump-if")
			}
		})
	}
}

func TestRemoveAfterTrampolineCall(t *testing.T) {
	tests := []struct {
		name        string
		source      string
		expectError bool
	}{
		{
			name: "removes defer statement successfully",
			source: `if ctx, skip := otel_trampoline_before(&arg); skip {
				otel_trampoline_after(ctx, &retval)
				return
			} else {
				defer otel_trampoline_after(ctx, &retval)
				if nested {
					// nested logic
				}
			}`,
			expectError: false,
		},
		{
			name: "handles multiple defer statements",
			source: `if ctx, skip := otel_trampoline_before(&arg); skip {
				otel_trampoline_after(ctx, &retval)
				return
			} else {
				defer otel_trampoline_after(ctx, &retval)
				defer cleanup()
				if nested {
					// nested logic
				}
			}`,
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ifStmt := parseIfStmt(t, tt.source)
			tjump := &tJump{ifStmt: ifStmt}

			err := removeAfterTrampolineCall(tjump)
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				// Verify defer statements were replaced with empty statements
				elseBlock := tjump.ifStmt.Else.(*dst.BlockStmt)
				for _, stmt := range elseBlock.List {
					switch stmt.(type) {
					case *dst.DeferStmt:
						t.Error("defer statement should have been replaced")
					case *dst.EmptyStmt:
						// Expected replacement
						continue
					case *dst.IfStmt:
						// Expected nested statements
						continue
					}
				}
			}
		})
	}
}

func TestNewHookContextImpl(t *testing.T) {
	tests := []struct {
		name         string
		funcSrc      string
		typedContext bool
		wantErr      bool
		validate     func(*testing.T, dst.Expr)
	}{
		{
			name: "creates context for function with parameters",
			funcSrc: `package main
			func testFunc(param1 string, param2 int) {}`,
			wantErr: false,
			validate: func(t *testing.T, expr dst.Expr) {
				unaryExpr, ok := expr.(*dst.UnaryExpr)
				require.True(t, ok, "expression should be unary expression")
				compositeLit, ok := unaryExpr.X.(*dst.CompositeLit)
				require.True(t, ok, "expression should contain composite literal")
				assert.Len(t, compositeLit.Elts, 4, "should have params, return values and both names")

				// Verify params field has correct number of parameter addresses
				paramsKV, ok := compositeLit.Elts[0].(*dst.KeyValueExpr)
				require.True(t, ok, "first element should be KeyValueExpr")
				assert.Equal(t, "params", paramsKV.Key.(*dst.Ident).Name)
				paramsLit, ok := paramsKV.Value.(*dst.CompositeLit)
				require.True(t, ok, "params value should be CompositeLit")
				assert.Len(t, paramsLit.Elts, 2, "should have 2 parameter addresses")
			},
		},
		{
			name: "creates context for function with return values",
			funcSrc: `package main
			func testFunc(param1 string) (result1 string) { return "" }`,
			wantErr: false,
			validate: func(t *testing.T, expr dst.Expr) {
				assert.NotNil(t, expr, "expression should not be nil")

				// Verify returnVals field has correct number of return value addresses
				unaryExpr, ok := expr.(*dst.UnaryExpr)
				require.True(t, ok, "expression should be unary expression")
				compositeLit, ok := unaryExpr.X.(*dst.CompositeLit)
				require.True(t, ok, "expression should contain composite literal")

				returnsKV, ok := compositeLit.Elts[1].(*dst.KeyValueExpr)
				require.True(t, ok, "second element should be KeyValueExpr")
				assert.Equal(t, "returnVals", returnsKV.Key.(*dst.Ident).Name)
				returnsLit, ok := returnsKV.Value.(*dst.CompositeLit)
				require.True(t, ok, "returnVals value should be CompositeLit")
				assert.Len(t, returnsLit.Elts, 1, "should have 1 return value address")
			},
		},
		{
			name: "creates context with both params and return values",
			funcSrc: `package main
			func testFunc(param1 string, param2 int) (result1 string) { return "" }`,
			wantErr: false,
			validate: func(t *testing.T, expr dst.Expr) {
				unaryExpr, ok := expr.(*dst.UnaryExpr)
				require.True(t, ok, "expression should be unary expression")
				compositeLit, ok := unaryExpr.X.(*dst.CompositeLit)
				require.True(t, ok, "expression should contain composite literal")

				// Verify struct type name
				typeIdent, ok := compositeLit.Type.(*dst.Ident)
				require.True(t, ok, "type should be an Ident")
				assert.Contains(t, typeIdent.Name, "HookContextImpl", "struct name should contain HookContextImpl")

				// Verify params field
				paramsKV, ok := compositeLit.Elts[0].(*dst.KeyValueExpr)
				require.True(t, ok, "first element should be KeyValueExpr")
				assert.Equal(t, "params", paramsKV.Key.(*dst.Ident).Name)
				paramsLit, ok := paramsKV.Value.(*dst.CompositeLit)
				require.True(t, ok, "params value should be CompositeLit")
				assert.Len(t, paramsLit.Elts, 2, "should have 2 parameter addresses")

				// Verify returnVals field
				returnsKV, ok := compositeLit.Elts[1].(*dst.KeyValueExpr)
				require.True(t, ok, "second element should be KeyValueExpr")
				assert.Equal(t, "returnVals", returnsKV.Key.(*dst.Ident).Name)
				returnsLit, ok := returnsKV.Value.(*dst.CompositeLit)
				require.True(t, ok, "returnVals value should be CompositeLit")
				assert.Len(t, returnsLit.Elts, 1, "should have 1 return value address")
			},
		},
		{
			name: "names a generic function and its package",
			funcSrc: `package store
			func Load[T any](key T) (result T) { return key }`,
			validate: func(t *testing.T, expr dst.Expr) {
				assert.Equal(t, `"Load"`, contextLitString(t, expr, trampolineFuncNameIdentifier))
				assert.Equal(t, `"store"`, contextLitString(t, expr, trampolinePackageNameIdentifier))
			},
		},
		{
			name: "names a method of a generic type and its package",
			funcSrc: `package store
			func (c *Cache[T]) Get(key string) (result T) { return c.zero }`,
			validate: func(t *testing.T, expr dst.Expr) {
				assert.Equal(t, `"Get"`, contextLitString(t, expr, trampolineFuncNameIdentifier))
				assert.Equal(t, `"store"`, contextLitString(t, expr, trampolinePackageNameIdentifier))
			},
		},
		{
			name: "leaves a typed context empty",
			funcSrc: `package store
			func Load(key string) (result string) { return key }`,
			typedContext: true,
			validate: func(t *testing.T, expr dst.Expr) {
				unaryExpr, ok := expr.(*dst.UnaryExpr)
				require.True(t, ok, "expression should be unary expression")
				compositeLit, ok := unaryExpr.X.(*dst.CompositeLit)
				require.True(t, ok, "expression should contain composite literal")
				assert.Empty(t, compositeLit.Elts, "a typed context has none of these fields")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			targetFile, targetFunc := parseFileFunc(t, tt.funcSrc)
			tjump := &tJump{
				target: targetFunc,
				rule: &rule.InstFuncRule{
					Func: targetFunc.Name.Name,
				},
				typedContext: tt.typedContext,
			}

			expr := newHookContextImpl(targetFile, tjump)
			assert.NotNil(t, expr)
			if tt.validate != nil {
				tt.validate(t, expr)
			}
		})
	}
}

// contextLitString returns the string literal that a &HookContextImpl{...}
// expression gives to field.
func contextLitString(t *testing.T, expr dst.Expr, field string) string {
	t.Helper()
	unaryExpr, ok := expr.(*dst.UnaryExpr)
	require.True(t, ok, "expression should be unary expression")
	compositeLit, ok := unaryExpr.X.(*dst.CompositeLit)
	require.True(t, ok, "expression should contain composite literal")
	for _, elt := range compositeLit.Elts {
		kv, isKeyValue := elt.(*dst.KeyValueExpr)
		require.True(t, isKeyValue, "element should be KeyValueExpr")
		if kv.Key.(*dst.Ident).Name == field {
			return kv.Value.(*dst.BasicLit).Value
		}
	}
	require.Fail(t, "field is not set", field)
	return ""
}

func TestStripTJumpLabel(t *testing.T) {
	tests := []struct {
		name             string
		source           string
		extraDecorations []string
	}{
		{
			name: "strips single label",
			source: `if condition {
				// do something
			}`,
			extraDecorations: []string{"other-decoration"},
		},
		{
			name: "strips label from multiple decorations",
			source: `if condition {
				// do something
			}`,
			extraDecorations: []string{"decoration1", "decoration2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ifStmt := parseIfStmt(t, tt.source)
			// parseIfStmt already adds tJumpLabel, so we add extra decorations
			ifStmt.Decs.If = append(ifStmt.Decs.If, tt.extraDecorations...)

			tjump := &tJump{ifStmt: ifStmt}

			stripTJumpLabel(tjump)
			assert.Empty(t, ifStmt.Decs.If)
		})
	}
}

func TestOptimizeTJumps_NoAfterHook(t *testing.T) {
	// Test case based on comment: "No After hook present? Simply remove defer call to After trampoline"
	source := `if ctx, skip := otel_trampoline_before(&arg); skip {
		otel_trampoline_after(ctx, &retval)
		return
	} else {
		defer otel_trampoline_after(ctx, &retval)
	}`

	ifStmt := parseIfStmt(t, source)
	tjump := &tJump{
		ifStmt: ifStmt,
		rule: &rule.InstFuncRule{
			After: "", // No After hook
		},
	}

	err := removeAfterTrampolineCall(tjump)
	require.NoError(t, err)

	// Verify defer statement was replaced with empty statement
	elseBlock := tjump.ifStmt.Else.(*dst.BlockStmt)
	for _, stmt := range elseBlock.List {
		_, isDeferStmt := stmt.(*dst.DeferStmt)
		assert.False(t, isDeferStmt, "defer statement should have been removed")
	}
}

func TestRemoveBeforeTrampolineCall(t *testing.T) {
	// Test case based on comment: "No Before hook present? Construct HookContext on the fly"
	funcSrc := `package main
	func testFunc(param1 string) {}`

	ifSrc := `if ctx, skip := otel_trampoline_before(&arg); skip {
		otel_trampoline_after(ctx, &retval)
		return
	} else {
		defer otel_trampoline_after(ctx, &retval)
	}`

	targetFunc := parseFunc(t, funcSrc)
	ifStmt := parseIfStmt(t, ifSrc)

	tjump := &tJump{
		target: targetFunc,
		ifStmt: ifStmt,
		rule: &rule.InstFuncRule{
			Before: "", // No Before hook
			After:  "afterHook",
		},
	}

	// Create target file with the original function and a dummy before trampoline function
	beforeFuncName := makeName(tjump.rule, tjump.target, true)
	fileSrc := fmt.Sprintf(`package main
	func testFunc(param1 string) {}
	func %s() {}`, beforeFuncName)
	targetFile, err := ast.NewAstParser().ParseSource(fileSrc)
	require.NoError(t, err)

	err = removeBeforeTrampolineCall(targetFile, tjump)
	require.NoError(t, err)

	// Verify condition was set to false
	boolLit, ok := tjump.ifStmt.Cond.(*dst.BasicLit)
	assert.True(t, ok)
	assert.Equal(t, "false", boolLit.Value)

	// Verify init statement was nulled out
	assert.Nil(t, tjump.ifStmt.Init)

	// Verify body contains empty statement
	assert.Len(t, tjump.ifStmt.Body.List, 1)
}

func TestRemoveAfterTrampolineDecl(t *testing.T) {
	funcSrc := `package main
	func testFunc(param1 string) {}`

	targetFunc := parseFunc(t, funcSrc)
	tjump := &tJump{
		target: targetFunc,
		rule: &rule.InstFuncRule{
			Func:   targetFunc.Name.Name,
			Before: "beforeHook",
		},
	}
	afterFuncName := makeName(tjump.rule, tjump.target, false)
	fileSrc := fmt.Sprintf(`package main
	func testFunc(param1 string) {}
	func %s() {}`, afterFuncName)
	targetFile, err := ast.NewAstParser().ParseSource(fileSrc)
	require.NoError(t, err)
	require.NotNil(t, ast.FindFuncDeclWithoutRecv(targetFile, afterFuncName))

	err = removeAfterTrampolineDecl(targetFile, tjump)
	require.NoError(t, err)
	assert.Nil(t, ast.FindFuncDeclWithoutRecv(targetFile, afterFuncName))
}

func TestEmptyUnusedHookContextMethods(t *testing.T) {
	funcSrc := `package main
	func testFunc(param1 string) {}`
	targetFunc := parseFunc(t, funcSrc)
	tjump := &tJump{
		target: targetFunc,
		rule: &rule.InstFuncRule{
			Func:   targetFunc.Name.Name,
			Before: "beforeHook",
		},
	}
	structName := trampolineHookContextImplType + tjump.rule.Identity()
	fileSrc := fmt.Sprintf(`package main
	type %[1]s struct{}
	func (c *%[1]s) GetReturnVal(idx int) interface{} {
		switch idx {
		}
		return nil
	}
	func (c *%[1]s) SetReturnVal(idx int, val interface{}) {
		switch idx {
		}
	}
	func (c *%[1]s) GetReturnValCount() int { return len(c.returnVals) }
	func (c *%[1]s) GetParamCount() int     { return len(c.params) }`, structName)
	targetFile, err := ast.NewAstParser().ParseSource(fileSrc)
	require.NoError(t, err)

	err = emptyUnusedHookContextMethods(targetFile, tjump)
	require.NoError(t, err)

	// The three return-value methods keep satisfying HookContext but no
	// longer reference returnVals, since it's never populated without an
	// After hook. For a target with return values, an in-range idx into the
	// unoptimized GetReturnVal/SetReturnVal indexes into the nil returnVals
	// slice and panics with "index out of range"; this empties the bodies to
	// nil/no-op/0 instead, fixing that crash rather than preserving any
	// pre-existing behavior.
	getReturnVal := findMethodDecl(t, targetFile, structName, "GetReturnVal")
	retStmt, ok := getReturnVal.Body.List[0].(*dst.ReturnStmt)
	require.True(t, ok, "GetReturnVal body should be a single return statement")
	require.Len(t, retStmt.Results, 1)
	ident, isNil := retStmt.Results[0].(*dst.Ident)
	assert.True(t, isNil, "GetReturnVal should return nil")
	assert.Equal(t, ast.IdentNil, ident.Name)

	setReturnVal := findMethodDecl(t, targetFile, structName, "SetReturnVal")
	assert.Empty(t, setReturnVal.Body.List, "SetReturnVal should be a no-op")

	getReturnValCount := findMethodDecl(t, targetFile, structName, "GetReturnValCount")
	countRetStmt, ok := getReturnValCount.Body.List[0].(*dst.ReturnStmt)
	require.True(t, ok, "GetReturnValCount body should be a single return statement")
	require.Len(t, countRetStmt.Results, 1)
	countLit, isLit := countRetStmt.Results[0].(*dst.BasicLit)
	require.True(t, isLit)
	assert.Equal(t, "0", countLit.Value)

	// GetParamCount is unrelated to the After-hook removal and must be left
	// untouched.
	getParamCount := findMethodDecl(t, targetFile, structName, "GetParamCount")
	_, stillAReturn := getParamCount.Body.List[0].(*dst.ReturnStmt)
	assert.True(t, stillAReturn)
}

// findMethodDecl locates the method named methodName on a pointer receiver of
// type structName within root, failing the test if it's not found.
func findMethodDecl(t *testing.T, root *dst.File, structName, methodName string) *dst.FuncDecl {
	t.Helper()
	for _, decl := range root.Decls {
		funcDecl, ok := decl.(*dst.FuncDecl)
		if !ok || !ast.HasReceiver(funcDecl) {
			continue
		}
		starExpr, ok := funcDecl.Recv.List[0].Type.(*dst.StarExpr)
		if !ok {
			continue
		}
		recvIdent, ok := starExpr.X.(*dst.Ident)
		if !ok || recvIdent.Name != structName || funcDecl.Name.Name != methodName {
			continue
		}
		return funcDecl
	}
	require.Fail(t, fmt.Sprintf("method %s on %s not found", methodName, structName))
	return nil
}

func TestEmptyUnusedHookContextMethods_MissingMethod(t *testing.T) {
	funcSrc := `package main
	func testFunc(param1 string) {}`
	targetFunc := parseFunc(t, funcSrc)
	tjump := &tJump{
		target: targetFunc,
		rule: &rule.InstFuncRule{
			Func:   targetFunc.Name.Name,
			Before: "beforeHook",
		},
	}
	structName := trampolineHookContextImplType + tjump.rule.Identity()
	// Only two of the three expected methods are present.
	fileSrc := fmt.Sprintf(`package main
	type %[1]s struct{}
	func (c *%[1]s) GetReturnVal(idx int) interface{} { return nil }
	func (c *%[1]s) SetReturnVal(idx int, val interface{}) {}`, structName)
	targetFile, err := ast.NewAstParser().ParseSource(fileSrc)
	require.NoError(t, err)

	err = emptyUnusedHookContextMethods(targetFile, tjump)
	require.Error(t, err)
	assert.Contains(t, err.Error(), structName)
	assert.Contains(t, err.Error(), "found 2, expected 3")
}

func TestEmptyUnusedHookContextMethods_GenericTarget(t *testing.T) {
	funcSrc := `package main
	func testFunc[T any](param1 T) (T, error) {}`
	targetFunc := parseFunc(t, funcSrc)
	tjump := &tJump{
		target: targetFunc,
		rule: &rule.InstFuncRule{
			Func:   targetFunc.Name.Name,
			Before: "beforeHook",
		},
	}
	structName := trampolineHookContextImplType + tjump.rule.Identity()
	// Real generic output keeps all three methods, mirroring what
	// rewriteHookContextMethods generates for a (T, error) result list: the
	// type-parameter slot panics, the concrete slot reads/writes
	// c.returnVals, and GetReturnValCount keeps its template body.
	fileSrc := fmt.Sprintf(`package main
	func testFunc[T any](param1 T) (T, error) {}
	type %[1]s struct{}
	func (c *%[1]s) GetReturnVal(idx int) interface{} {
		switch idx {
		case 0:
			panic("GetReturnVal is unsupported for generic return value at index 0")
		case 1:
			return *(c.returnVals[1].(*error))
		}
		return nil
	}
	func (c *%[1]s) SetReturnVal(idx int, val interface{}) {
		switch idx {
		case 0:
			panic("SetReturnVal is unsupported for generic return value at index 0")
		case 1:
			*(c.returnVals[1].(*error)) = val.(error)
		}
	}
	func (c *%[1]s) GetReturnValCount() int { return len(c.returnVals) }
	func (c *%[1]s) GetParamCount() int     { return len(c.params) }`, structName)
	targetFile, err := ast.NewAstParser().ParseSource(fileSrc)
	require.NoError(t, err)

	err = emptyUnusedHookContextMethods(targetFile, tjump)
	require.NoError(t, err)

	// GetReturnVal keeps the type-parameter panic clause, drops the
	// concrete-slot clause that would index into the never-populated nil
	// returnVals slice, and keeps the trailing return nil so the remaining
	// non-generic slots return nil instead of panicking.
	getReturnVal := findMethodDecl(t, targetFile, structName, "GetReturnVal")
	getRetValSwitch, ok := getReturnVal.Body.List[0].(*dst.SwitchStmt)
	require.True(t, ok, "GetReturnVal body should still start with the type switch")
	require.Len(t, getRetValSwitch.Body.List, 1, "only the panic case clause should remain")
	assertCasePanics(t, getRetValSwitch.Body.List[0])
	retStmt, ok := getReturnVal.Body.List[1].(*dst.ReturnStmt)
	require.True(t, ok, "GetReturnVal should keep the trailing return nil")
	require.Len(t, retStmt.Results, 1)
	ident, isNil := retStmt.Results[0].(*dst.Ident)
	assert.True(t, isNil, "trailing statement should return nil")
	assert.Equal(t, ast.IdentNil, ident.Name)

	// SetReturnVal keeps the type-parameter panic clause and drops the
	// concrete-slot clause: a non-matching idx now falls through the switch,
	// making it a no-op.
	setReturnVal := findMethodDecl(t, targetFile, structName, "SetReturnVal")
	setRetValSwitch, ok := setReturnVal.Body.List[0].(*dst.SwitchStmt)
	require.True(t, ok, "SetReturnVal body should still start with the type switch")
	require.Len(t, setRetValSwitch.Body.List, 1, "only the panic case clause should remain")
	assertCasePanics(t, setRetValSwitch.Body.List[0])

	// GetReturnValCount returns 0 for generic targets too, since returnVals
	// is never populated without an After hook.
	getReturnValCount := findMethodDecl(t, targetFile, structName, "GetReturnValCount")
	countRetStmt, ok := getReturnValCount.Body.List[0].(*dst.ReturnStmt)
	require.True(t, ok, "GetReturnValCount body should be a single return statement")
	require.Len(t, countRetStmt.Results, 1)
	countLit, isLit := countRetStmt.Results[0].(*dst.BasicLit)
	require.True(t, isLit)
	assert.Equal(t, "0", countLit.Value)

	// GetParamCount is unrelated to the After-hook removal and must be left
	// untouched.
	getParamCount := findMethodDecl(t, targetFile, structName, "GetParamCount")
	_, stillAReturn := getParamCount.Body.List[0].(*dst.ReturnStmt)
	assert.True(t, stillAReturn)
}

// assertCasePanics asserts that stmt is a switch case clause whose body is
// exactly one panic call, the shape rewriteReturnValMethods emits for
// type-parameter slots.
func assertCasePanics(t *testing.T, stmt dst.Stmt) {
	t.Helper()
	caseClause, ok := stmt.(*dst.CaseClause)
	require.True(t, ok, "expected a case clause")
	require.Len(t, caseClause.Body, 1, "panic case clause should have a single statement")
	exprStmt, ok := caseClause.Body[0].(*dst.ExprStmt)
	require.True(t, ok, "panic case clause body should be an expression statement")
	call, ok := exprStmt.X.(*dst.CallExpr)
	require.True(t, ok, "panic case clause body should be a call")
	callIdent, ok := call.Fun.(*dst.Ident)
	require.True(t, ok, "panic case clause should call panic")
	assert.Equal(t, "panic", callIdent.Name)
}

// TestIsPanicClause exercises isPanicClause directly against the clause
// shapes dropConcreteSlotClauses can encounter in a generic target's
// GetReturnVal/SetReturnVal switch: the type-parameter panic clause kept as
// is; a bare return, the shape GetReturnVal's concrete-slot clauses take;
// an expression statement that isn't a call (a channel receive stands in
// for SetReturnVal's assignment-shaped concrete-slot clauses, since a bare
// assignment doesn't parse as an *dst.ExprStmt at all and would otherwise
// exercise the same branch as the bare return above); and a clause with
// more than one statement, which no current codegen path produces but
// which the body-length guard must still reject correctly.
func TestIsPanicClause(t *testing.T) {
	funcDecl := parseFunc(t, `
		package main

		func f(idx int, ch chan int) {
			switch idx {
			case 0:
				panic("unsupported")
			case 1:
				return
			case 2:
				<-ch
			case 3:
				foo()
				bar()
			}
		}
	`)
	switchStmt, ok := funcDecl.Body.List[0].(*dst.SwitchStmt)
	require.True(t, ok, "test fixture should parse to a switch statement")
	require.Len(t, switchStmt.Body.List, 4)

	caseClause := func(i int) *dst.CaseClause {
		clause, isClause := switchStmt.Body.List[i].(*dst.CaseClause)
		require.True(t, isClause)
		return clause
	}

	assert.True(t, isPanicClause(caseClause(0)), "a single panic call is a panic clause")
	assert.False(t, isPanicClause(caseClause(1)), "a bare return is not a panic clause")
	assert.False(t, isPanicClause(caseClause(2)), "a non-call expression statement is not a panic clause")
	assert.False(t, isPanicClause(caseClause(3)), "more than one statement is not a panic clause")
}

func TestFlattenTJump(t *testing.T) {
	tests := []struct {
		name          string
		hookSrc       string
		canFlatten    bool
		removedOnExit bool
		validate      func(*testing.T, *dst.IfStmt)
	}{
		{
			name: "always false condition",
			hookSrc: `package main
			func hookFunc(ctx HookContext, arg1 string) {
			}`,
			canFlatten:    true,
			removedOnExit: false,
			validate: func(t *testing.T, ifStmt *dst.IfStmt) {
				cond := ifStmt.Cond
				body := ifStmt.Body
				assert.Equal(t, "false", cond.(*dst.BasicLit).Value)
				assert.Len(t, body.List, 1)
				assert.IsType(t, &dst.EmptyStmt{}, body.List[0])
				lhs1, ok := ifStmt.Init.(*dst.AssignStmt).Lhs[1].(*dst.Ident)
				require.True(t, ok)
				assert.True(t, ast.IsUnusedIdent(lhs1))
			},
		},
		{
			name: "removed on exit",
			hookSrc: `package main
			func hookFunc(ctx HookContext, arg1 string) {
			}`,
			canFlatten:    true,
			removedOnExit: true,
			validate: func(t *testing.T, ifStmt *dst.IfStmt) {
				cond := ifStmt.Cond
				body := ifStmt.Body
				assert.Equal(t, "false", cond.(*dst.BasicLit).Value)
				assert.Len(t, body.List, 1)
				assert.IsType(t, &dst.EmptyStmt{}, body.List[0])
				init := ifStmt.Init
				assert.IsType(t, &dst.ExprStmt{}, init)
			},
		},
		{
			name: "can not flatten",
			hookSrc: `package main
			func hookFunc(ctx HookContext, arg1 string) {
				_ = ctx
			}`,
			canFlatten:    false,
			removedOnExit: false,
			validate:      nil,
		},
		{
			name: "can not flatten1",
			hookSrc: `package main
			func hookFunc(ctx HookContext, arg1 string) {
				ctx.SetSkipCall("false")
			}`,
			canFlatten:    false,
			removedOnExit: false,
			validate:      nil,
		},
		{
			name: "can not flatten2",
			hookSrc: `package main
			func hookFunc(ctx HookContext, arg1 string) {
				passTo(ctx)
			}`,
			canFlatten:    false,
			removedOnExit: false,
			validate:      nil,
		},
		{
			name: "can not flatten3",
			hookSrc: `package main
			func hookFunc(ctx HookContext, arg1 string) {
				var escape interface{} = ctx
			}`,
			canFlatten:    false,
			removedOnExit: false,
			validate:      nil,
		},
		{
			name: "can flatten",
			hookSrc: `package main
			func hookFunc(_ HookContext, arg1 string) {
			}`,
			canFlatten:    true,
			removedOnExit: false,
			validate:      nil,
		},
		{
			name: "can flatten with unnamed HookContext param",
			hookSrc: `package main
			func hookFunc(HookContext, string) {
			}`,
			canFlatten:    true,
			removedOnExit: false,
			validate:      nil,
		},
		{
			name: "can flatten with no parameters",
			hookSrc: `package main
			func hookFunc() {
			}`,
			canFlatten:    true,
			removedOnExit: false,
			validate:      nil,
		},
		{
			name: "flatten despite unrelated identifier substring",
			hookSrc: `package main
			func hookFunc(ctx HookContext, arg1 string) {
				var mySetSkipCall string
				_ = mySetSkipCall
			}`,
			canFlatten:    true,
			removedOnExit: false,
			validate:      nil,
		},
		{
			name: "flatten despite unrelated receiver call",
			hookSrc: `package main
			func hookFunc(ctx HookContext, arg1 string) {
				req.Header.SetSkipCall()
			}`,
			canFlatten:    true,
			removedOnExit: false,
			validate:      nil,
		},
		{
			name: "flatten with differently named context param",
			hookSrc: `package main
			func hookFunc(ictx HookContext, arg1 string) {
				req.Header.SetSkipCall()
			}`,
			canFlatten:    true,
			removedOnExit: false,
			validate:      nil,
		},
		{
			name: "do not flatten when method value of SetSkipCall is used",
			hookSrc: `package main
			func hookFunc(ctx HookContext, arg1 string) {
				f := ctx.SetSkipCall
				f(true)
			}`,
			canFlatten:    false,
			removedOnExit: false,
			validate:      nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ifSrc := `if ctx, skip := otel_trampoline_before(&arg); skip {
				otel_trampoline_after(ctx, &retval)
				return
			} else {
				defer otel_trampoline_after(ctx, &retval)
			}`

			hookFunc := parseFunc(t, tt.hookSrc)
			ifStmt := parseIfStmt(t, ifSrc)

			tjump := &tJump{
				target: nil, // Not used in this optimization scenario
				ifStmt: ifStmt,
				rule: &rule.InstFuncRule{
					Before: "beforeHook",
					After:  "", // Optimization only happens if After hook is not present
				},
			}
			canFlatten := canFlattenTJump(hookFunc)
			require.Equal(t, tt.canFlatten, canFlatten)
			if canFlatten {
				require.NoError(t, flattenTJump(tjump, tt.removedOnExit))
				if tt.validate != nil {
					tt.validate(t, tjump.ifStmt)
				}
			}
		})
	}
}
