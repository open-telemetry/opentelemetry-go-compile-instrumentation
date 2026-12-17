// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
)

func TestValidateHookGateVar(t *testing.T) {
	tests := []struct {
		name      string
		files     map[string]string
		enableVar string
		wantErr   string
	}{
		{
			name: "explicit bool var",
			files: map[string]string{
				"hooks.go": "package hooks\n\nvar Enabled bool\n",
			},
			enableVar: "Enabled",
		},
		{
			name: "grouped bool var",
			files: map[string]string{
				"hooks.go": "package hooks\n\nvar ready, Enabled bool\n",
			},
			enableVar: "Enabled",
		},
		{
			name: "inferred bool literal var",
			files: map[string]string{
				"hooks.go": "package hooks\n\nvar Enabled = false\n",
			},
			enableVar: "Enabled",
		},
		{
			name: "bool var in second file of hook package",
			files: map[string]string{
				"hooks.go": "package hooks\n\nfunc Before() {}\n",
				"gate.go":  "package hooks\n\nvar Enabled bool\n",
			},
			enableVar: "Enabled",
		},
		{
			name: "missing var",
			files: map[string]string{
				"hooks.go": "package hooks\n\nfunc Before() {}\n",
			},
			enableVar: "Missing",
			wantErr:   `enable_var "Missing" not found`,
		},
		{
			name: "names a func instead of var",
			files: map[string]string{
				"hooks.go": "package hooks\n\nfunc Enabled() bool { return true }\n",
			},
			enableVar: "Enabled",
			wantErr:   "found func",
		},
		{
			name: "names a const instead of var",
			files: map[string]string{
				"hooks.go": "package hooks\n\nconst Enabled = true\n",
			},
			enableVar: "Enabled",
			wantErr:   "found const",
		},
		{
			name: "names a non-bool var",
			files: map[string]string{
				"hooks.go": "package hooks\n\nvar Enabled int\n",
			},
			enableVar: "Enabled",
			wantErr:   "must have type bool, got int",
		},
		{
			name: "names an atomic.Bool var",
			files: map[string]string{
				"hooks.go": "package hooks\n\nimport \"sync/atomic\"\n\nvar Enabled atomic.Bool\n",
			},
			enableVar: "Enabled",
			wantErr:   "must have type bool, got atomic.Bool",
		},
		{
			name: "inferred non-bool expression",
			files: map[string]string{
				"hooks.go": "package hooks\n\nvar Enabled = 1\n",
			},
			enableVar: "Enabled",
			wantErr:   "must have type bool",
		},
		{
			name: "pointer to bool var",
			files: map[string]string{
				"hooks.go": "package hooks\n\nvar Enabled *bool\n",
			},
			enableVar: "Enabled",
			wantErr:   "must have type bool, got *bool",
		},
		{
			name: "slice of bool var",
			files: map[string]string{
				"hooks.go": "package hooks\n\nvar Enabled []bool\n",
			},
			enableVar: "Enabled",
			wantErr:   "must have type bool, got []bool",
		},
		{
			name: "struct var",
			files: map[string]string{
				"hooks.go": "package hooks\n\nvar Enabled struct{}\n",
			},
			enableVar: "Enabled",
			wantErr:   "must have type bool, got non-bool type",
		},
		{
			name: "names a type instead of var",
			files: map[string]string{
				"hooks.go": "package hooks\n\ntype Enabled bool\n",
			},
			enableVar: "Enabled",
			wantErr:   "found type",
		},
		{
			name: "shadowed predeclared bool type",
			files: map[string]string{
				"types.go": "package hooks\n\ntype bool int64\n",
				"hooks.go": "package hooks\n\nvar Enabled bool\n",
			},
			enableVar: "Enabled",
			wantErr:   "must have type bool, got shadowed bool type",
		},
		{
			name: "syntax error in hook file",
			files: map[string]string{
				"hooks.go": "package hooks\n\nvar Enabled =\n",
			},
			enableVar: "Enabled",
			wantErr:   "expected operand",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeHookFiles(t, dir, tt.files)
			ip := newTestPhase()
			err := ip.validateHookGateVar(context.Background(), &rule.InstFuncRule{
				EnableVar:    tt.enableVar,
				ResolvedPath: dir,
			})
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}

	t.Run("missing hook directory", func(t *testing.T) {
		ip := newTestPhase()
		err := ip.validateHookGateVar(context.Background(), &rule.InstFuncRule{
			EnableVar:    "Enabled",
			ResolvedPath: filepath.Join(t.TempDir(), "does-not-exist"),
		})
		require.Error(t, err)
	})
}

func TestValidateHookGateVar_GoTypes(t *testing.T) {
	tests := []struct {
		name      string
		hookSrc   string
		enableVar string
		wantErr   string
	}{
		{
			name:      "inferred bool from helper function",
			hookSrc:   "package hooks\n\nfunc isReady() bool { return true }\n\nvar Enabled = isReady()\n",
			enableVar: "Enabled",
		},
		{
			name:      "shadowed bool type rejected via go/types",
			hookSrc:   "package hooks\n\ntype bool int64\n\nvar Enabled bool\n",
			enableVar: "Enabled",
			wantErr:   "must have type bool, got hooks.bool",
		},
		{
			name:      "defined named bool type rejected via go/types",
			hookSrc:   "package hooks\n\ntype MyBool bool\n\nvar Enabled MyBool\n",
			enableVar: "Enabled",
			wantErr:   "must have type bool, got hooks.MyBool",
		},
		{
			name:      "func declaration rejected via go/types",
			hookSrc:   "package hooks\n\nfunc Enabled() bool { return true }\n",
			enableVar: "Enabled",
			wantErr:   "found func",
		},
		{
			name:      "const declaration rejected via go/types",
			hookSrc:   "package hooks\n\nconst Enabled = true\n",
			enableVar: "Enabled",
			wantErr:   "found const",
		},
		{
			name:      "type declaration rejected via go/types",
			hookSrc:   "package hooks\n\ntype Enabled bool\n",
			enableVar: "Enabled",
			wantErr:   "found type",
		},
		{
			name:      "missing symbol rejected via go/types",
			hookSrc:   "package hooks\n\nvar Other bool\n",
			enableVar: "Enabled",
			wantErr:   `enable_var "Enabled" not found`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			modDir := t.TempDir()
			hookDir := filepath.Join(modDir, "hooks")
			writeHookFiles(t, modDir, map[string]string{
				"go.mod": "module example.com/hooktest\n\ngo 1.25.0\n",
			})
			writeHookFiles(t, hookDir, map[string]string{
				"hooks.go": tt.hookSrc,
			})
			ip := newTestPhase()
			err := ip.validateHookGateVar(context.Background(), &rule.InstFuncRule{
				Path:         "example.com/hooktest/hooks",
				EnableVar:    tt.enableVar,
				ResolvedPath: hookDir,
			})
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestAddHookGateDecl_DeduplicatesAcrossFilesAndPackages(t *testing.T) {
	hookDirA := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(hookDirA, "hook.go"),
		[]byte("package hooksa\n\nvar Enabled bool\n\nfunc BeforeA(ctx HookContext) {}\n"),
		0o600,
	))
	hookDirB := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(hookDirB, "hook.go"),
		[]byte("package hooksb\n\nvar Enabled bool\n\nfunc BeforeB(ctx HookContext) {}\n"),
		0o600,
	))

	ip := newTestPhase()
	ruleA1 := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook_a1"},
		Func:         "A",
		Before:       "BeforeA",
		Path:         "example.com/app/hooksa",
		EnableVar:    "Enabled",
		ResolvedPath: hookDirA,
	}
	ruleA2 := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook_a2"},
		Func:         "B",
		Before:       "BeforeA",
		Path:         "example.com/app/hooksa",
		EnableVar:    "Enabled",
		ResolvedPath: hookDirA,
	}
	ruleB := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook_b"},
		Func:         "A",
		Before:       "BeforeB",
		Path:         "example.com/app/hooksb",
		EnableVar:    "Enabled",
		ResolvedPath: hookDirB,
	}

	// File 1 gets linkname declarations for both hooksa.Enabled and hooksb.Enabled.
	root1 := parseFile(t, "package lib\n\nfunc A() {}\n")
	applyHookRule(t, ip, root1, "A", ruleA1)
	applyHookRule(t, ip, root1, "A", ruleB)
	require.NoError(t, ip.optimizeTJumps())

	src1 := renderFile(t, root1)
	gateA := gateLinkName(ruleA1.Path, "Enabled")
	gateB := gateLinkName(ruleB.Path, "Enabled")
	assert.NotEqual(t, gateA, gateB)
	assert.Contains(t, src1, "//go:linkname "+gateA+" example.com/app/hooksa.Enabled\nvar "+gateA+" bool")
	assert.Contains(t, src1, "//go:linkname "+gateB+" example.com/app/hooksb.Enabled\nvar "+gateB+" bool")
	_, parseErr := parser.ParseFile(token.NewFileSet(), "file1.go", src1, 0)
	require.NoError(t, parseErr)

	// File 2 in the same package reuses gateA without emitting a second var decl.
	// Reset tjumps per file the same way finishParseFile does in production.
	ip.tjumps = nil
	root2 := parseFile(t, "package lib\n\nfunc B() {}\n")
	applyHookRule(t, ip, root2, "B", ruleA2)
	require.NoError(t, ip.optimizeTJumps())

	src2 := renderFile(t, root2)
	assert.NotContains(t, src2, "var "+gateA+" bool")
	assert.Contains(t, src2, "if "+gateA+" {")
}

func TestAddHookGateDecl_SelfPackageUsesUnqualifiedVar(t *testing.T) {
	hookDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(hookDir, "hook.go"),
		[]byte("package selfhooks\n\nvar Enabled bool\n\nfunc Target() {}\nfunc BeforeTarget(ctx HookContext) {}\n"),
		0o600,
	))

	ip := newTestPhase()
	ip.compileArgs = []string{"compile", "-p", "example.com/app/selfhooks", "hook.go"}
	root := parseFile(t, "package selfhooks\n\nvar Enabled bool\n\nfunc Target() {}\n")
	applyHookRule(t, ip, root, "Target", &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "self_hook"},
		Func:         "Target",
		Before:       "BeforeTarget",
		Path:         "example.com/app/selfhooks",
		EnableVar:    "Enabled",
		ResolvedPath: hookDir,
	})
	require.NoError(t, ip.optimizeTJumps())

	src := renderFile(t, root)
	assert.Contains(t, src, "if Enabled {")
	assert.NotContains(t, src, "//go:linkname otelc_gate_")
}

func TestApplyHookGates_MultiRuleIndependentHoisting(t *testing.T) {
	hookDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(hookDir, "hook.go"),
		[]byte(`package hooks

var GateOne bool
var GateThree bool

func BeforeOne(ctx HookContext) { ctx.SetSkipCall(true) }
func AfterOne(ctx HookContext) {}
func BeforeTwo(ctx HookContext) {}
func AfterThree(ctx HookContext) {}
`),
		0o600,
	))

	ip := newTestPhase()
	root := parseFile(t, "package lib\n\nfunc Target() {\n\tprintln(\"body\")\n}\n")

	r1 := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "r1"},
		Func:         "Target",
		Before:       "BeforeOne",
		After:        "AfterOne",
		Path:         "example.com/hooks",
		EnableVar:    "GateOne",
		ResolvedPath: hookDir,
	}
	r2 := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "r2"},
		Func:         "Target",
		Before:       "BeforeTwo",
		Path:         "example.com/hooks",
		ResolvedPath: hookDir,
	}
	r3 := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "r3"},
		Func:         "Target",
		After:        "AfterThree",
		Path:         "example.com/hooks",
		EnableVar:    "GateThree",
		ResolvedPath: hookDir,
	}

	applyHookRule(t, ip, root, "Target", r1)
	applyHookRule(t, ip, root, "Target", r2)
	applyHookRule(t, ip, root, "Target", r3)
	require.NoError(t, ip.optimizeTJumps())

	fn := ast.FindFuncDeclWithoutRecv(root, "Target")
	require.NotNil(t, fn)
	// Expected top-level statements: gate1 wrapper, ungated r2 tjump, gate3 wrapper, println("body").
	require.Len(t, fn.Body.List, 4)

	gate1If, ok := fn.Body.List[0].(*dst.IfStmt)
	require.True(t, ok)
	assert.Equal(t, gateLinkName(r1.Path, "GateOne"), gate1If.Cond.(*dst.Ident).Name)
	assert.Nil(t, gate1If.Else)

	// R2 sits at top level outside R1's Else so GateOne == false never skips R2.
	r2If, ok := fn.Body.List[1].(*dst.IfStmt)
	require.True(t, ok)
	assert.NotNil(t, r2If.Init)

	gate3If, ok := fn.Body.List[2].(*dst.IfStmt)
	require.True(t, ok)
	assert.Equal(t, gateLinkName(r3.Path, "GateThree"), gate3If.Cond.(*dst.Ident).Name)
	assert.Nil(t, gate3If.Else)

	src := renderFile(t, root)
	assert.Equal(t, 1, strings.Count(src, "func OtelBeforeTrampoline_Target"+r1.Identity()))
	assert.Equal(t, 1, strings.Count(src, "func OtelBeforeTrampoline_Target"+r2.Identity()))
	assert.Equal(t, 1, strings.Count(src, "func OtelAfterTrampoline_Target"+r3.Identity()))
	_, parseErr := parser.ParseFile(token.NewFileSet(), "target.go", src, 0)
	require.NoError(t, parseErr)
}

func TestApplyHookRule_InvalidGateFailsEarlyWithoutMutatingTarget(t *testing.T) {
	hookDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(hookDir, "hook.go"),
		[]byte("package hooks\n\nfunc Before() {}\n"),
		0o600,
	))

	ip := newTestPhase()
	root := parseFile(t, "package lib\n\nfunc Target() {}\n")
	ip.target = root
	ip.parser = ast.NewAstParser()

	fn := ast.FindFuncDeclWithoutRecv(root, "Target")
	require.NotNil(t, fn)
	modified, err := ip.applyFuncRule(context.Background(), &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "bad_gate"},
		Func:         "Target",
		Before:       "Before",
		Path:         "example.com/hooks",
		EnableVar:    "NoSuchGate",
		ResolvedPath: hookDir,
	}, root, fn, true)
	require.Error(t, err)
	assert.False(t, modified)
	assert.Contains(t, err.Error(), `enable_var "NoSuchGate" not found`)
	assert.Empty(t, fn.Body.List, "target function body must remain untouched on validation failure")
}

func TestApplyHookGates_LineDirectivesPreserved(t *testing.T) {
	hookDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(hookDir, "hook.go"),
		[]byte("package hooks\n\nvar Enabled bool\n\nfunc Before(ctx HookContext) {}\n"),
		0o600,
	))

	srcDir := t.TempDir()
	targetPath := filepath.Join(srcDir, "target.go")
	require.NoError(t, os.WriteFile(
		targetPath,
		[]byte("package lib\n\nfunc Work() {\n\tprintln(\"original line\")\n}\n"),
		0o600,
	))

	ip := newTestPhase()
	root, err := ip.parseFile(targetPath)
	require.NoError(t, err)

	r := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "line_gate"},
		Func:         "Work",
		Before:       "Before",
		Path:         "example.com/hooks",
		EnableVar:    "Enabled",
		ResolvedPath: hookDir,
	}
	fn := ast.FindFuncDeclWithoutRecv(root, "Work")
	require.NotNil(t, fn)
	modified, err := ip.applyFuncRule(context.Background(), r, root, fn, true)
	require.NoError(t, err)
	require.True(t, modified)
	require.NoError(t, ip.optimizeTJumps())

	markLineDirectives(ip.parser, root, targetPath)
	rendered := renderFile(t, root)

	gateName := gateLinkName(r.Path, "Enabled")
	// //go:linkname must sit directly above its var decl with no intervening //line directive.
	assert.Contains(t, rendered, "//go:linkname "+gateName+" example.com/hooks.Enabled\nvar "+gateName+" bool")
	// Gated wrapper receives generated line directive and original body line 4 is restored.
	assert.Contains(t, rendered, "/*line "+generatedFile(targetPath)+":1*/ if "+gateName+" {")
	assert.Contains(t, rendered, "/*line "+targetPath+":4*/ println(\"original line\")")
}

func TestApplyHookGates_GenericTargetAndMultipleInits(t *testing.T) {
	hookDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(hookDir, "hook.go"),
		[]byte("package hooks\n\nvar Enabled bool\n\n"+
			"func BeforeGeneric(ctx HookContext, v any) {}\nfunc BeforeInit(ctx HookContext) {}\n"),
		0o600,
	))

	ip := newTestPhase()
	root := parseFile(t, `package lib

func init() { println("init1") }
func init() { println("init2") }
func Identity[T any](v T) T { return v }
`)
	ip.target = root
	ip.parser = ast.NewAstParser()

	initRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "init_gate"},
		Func:         "init",
		Before:       "BeforeInit",
		Path:         "example.com/hooks",
		EnableVar:    "Enabled",
		ResolvedPath: hookDir,
	}
	for _, decl := range root.Decls {
		fn, ok := decl.(*dst.FuncDecl)
		if ok && fn.Name.Name == "init" {
			modified, err := ip.applyFuncRule(context.Background(), initRule, root, fn, true)
			require.NoError(t, err)
			require.True(t, modified)
		}
	}

	genericRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "generic_gate"},
		Func:         "Identity",
		Before:       "BeforeGeneric",
		Path:         "example.com/hooks",
		EnableVar:    "Enabled",
		ResolvedPath: hookDir,
	}
	applyHookRule(t, ip, root, "Identity", genericRule)
	require.NoError(t, ip.optimizeTJumps())

	src := renderFile(t, root)
	gateName := gateLinkName(initRule.Path, "Enabled")
	assert.Equal(t, 1, strings.Count(src, "var "+gateName+" bool"))
	assert.Equal(t, 3, strings.Count(src, "if "+gateName+" {"))
	_, parseErr := parser.ParseFile(token.NewFileSet(), "multi.go", src, 0)
	require.NoError(t, parseErr)
}

func TestAddHookGateDecl_EdgeGuards(t *testing.T) {
	ip := newTestPhase()
	gateName := gateLinkName("example.com/hooks", "Enabled")
	ip.target = parseFile(t, "package lib\n\nvar "+gateName+" bool\n\nfunc A() {}\n")

	// Empty enable_var is a no-op.
	require.NoError(t, ip.addHookGateDecl(&rule.InstFuncRule{Path: "example.com/hooks"}))
	// Pre-existing gate var declaration in target is recorded without duplicating.
	require.NoError(t, ip.addHookGateDecl(&rule.InstFuncRule{Path: "example.com/hooks", EnableVar: "Enabled"}))
	_, seen := ip.emittedHookDecls[gateName]
	assert.True(t, seen)
	assert.Equal(t, 1, strings.Count(renderFile(t, ip.target), "var "+gateName+" bool"))
}

func TestApplyHookGates_MixedTargetsAndFallbacks(t *testing.T) {
	hookDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(hookDir, "hook.go"),
		[]byte("package hooks\n\nvar Enabled bool\n\n"+
			"func BeforeA(ctx HookContext) {}\nfunc BeforeB(ctx HookContext) {}\n"),
		0o600,
	))

	ip := newTestPhase()
	root := parseFile(t, "package lib\n\nfunc Ungated() {}\nfunc Gated() {}\n")
	ungatedRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "ungated"},
		Func:         "Ungated",
		Before:       "BeforeA",
		Path:         "example.com/hooks",
		ResolvedPath: hookDir,
	}
	gatedRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "gated"},
		Func:         "Gated",
		Before:       "BeforeB",
		Path:         "example.com/hooks",
		EnableVar:    "Enabled",
		ResolvedPath: hookDir,
	}
	applyHookRule(t, ip, root, "Ungated", ungatedRule)
	applyHookRule(t, ip, root, "Gated", gatedRule)
	require.NoError(t, ip.optimizeTJumps())

	src := renderFile(t, root)
	gateName := gateLinkName(gatedRule.Path, "Enabled")
	assert.Equal(t, 1, strings.Count(src, "if "+gateName+" {"))

	// Exercise non-nested sibling fallback and helper edge paths.
	stmt1 := &dst.IfStmt{Cond: ast.Ident("a"), Body: ast.Block(&dst.EmptyStmt{})}
	stmt2 := &dst.IfStmt{Cond: ast.Ident("b"), Body: ast.Block(&dst.EmptyStmt{})}
	fn := &dst.FuncDecl{Name: ast.Ident("Detached"), Body: &dst.BlockStmt{List: []dst.Stmt{stmt1, stmt2}}}
	ip2 := newTestPhase()
	ip2.rewriteTargetFunctionGates(fn, []*tJump{
		{target: fn, ifStmt: stmt1, rule: gatedRule},
		{target: fn, ifStmt: stmt2, rule: gatedRule},
	})
	assert.Len(t, fn.Body.List, 2)
	assert.False(t, detachChildTJump(&dst.IfStmt{Else: nil}, stmt2))
	assert.False(t, detachChildTJump(&dst.IfStmt{Else: ast.Block(stmt1)}, stmt2))
	replaceStmtWithSliceInBlock(fn.Body, &dst.EmptyStmt{}, []dst.Stmt{&dst.EmptyStmt{}})
	ip2.rewriteTargetFunctionGates(&dst.FuncDecl{Name: ast.Ident("DeclOnly")}, []*tJump{{ifStmt: stmt1}})
	assert.Equal(t, "Sel", exprTypeDesc(&dst.SelectorExpr{
		X:   &dst.CallExpr{Fun: ast.Ident("f")},
		Sel: ast.Ident("Sel"),
	}))
}

func TestApplyHookGates_ScopesArgsAndReturnsInsideGate(t *testing.T) {
	hookDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(hookDir, "hook.go"),
		[]byte("package hooks\n\nvar Enabled bool\n\n"+
			"func BeforeVal(ctx HookContext, x int) {\n"+
			"\tctx.SetParam(0, x+1)\n"+
			"\tif x < 0 { ctx.SetSkipCall(true) }\n"+
			"}\n"+
			"func AfterVal(ctx HookContext, r int) { ctx.SetReturnVal(0, r+1) }\n"),
		0o600,
	))

	ip := newTestPhase()
	root := parseFile(
		t,
		"package lib\n\nfunc Pair(x int) int {\n\treturn x\n}\n"+
			"func AfterOnly(x int) int {\n\treturn x\n}\n",
	)
	applyHookRule(t, ip, root, "Pair", &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "pair"},
		Func:         "Pair",
		Before:       "BeforeVal",
		After:        "AfterVal",
		Path:         "example.com/hooks",
		EnableVar:    "Enabled",
		ResolvedPath: hookDir,
	})
	applyHookRule(t, ip, root, "AfterOnly", &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "after_only"},
		Func:         "AfterOnly",
		After:        "AfterVal",
		Path:         "example.com/hooks",
		EnableVar:    "Enabled",
		ResolvedPath: hookDir,
	})
	require.NoError(t, ip.optimizeTJumps())

	src := renderFile(t, root)
	assert.Contains(t, src, "_otelcGateArg_")
	assert.Contains(t, src, "_otelcGateSkipRet_")
	assert.Contains(t, src, "_otelcGateRet_")
	assert.Contains(t, src, "_otelcGateCtxArg_")
	assert.Contains(t, src, "defer func() {")
	_, parseErr := parser.ParseFile(token.NewFileSet(), "scoped.go", src, 0)
	require.NoError(t, parseErr)
}

func BenchmarkApplyHookGates(b *testing.B) {
	gateRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "bench_gate"},
		Path:         "example.com/hooks",
		EnableVar:    "Enabled",
	}
	for b.Loop() {
		ip := newTestPhase()
		stmt1 := &dst.IfStmt{Cond: ast.Ident("ok1"), Body: ast.Block(&dst.EmptyStmt{})}
		stmt2 := &dst.IfStmt{Cond: ast.Ident("ok2"), Body: ast.Block(&dst.EmptyStmt{})}
		stmt1.Else = ast.Block(stmt2)
		fn := &dst.FuncDecl{Name: ast.Ident("Hot"), Body: ast.Block(stmt1)}
		ip.tjumps = []*tJump{
			{target: fn, ifStmt: stmt1, rule: gateRule},
			{target: fn, ifStmt: stmt2, rule: &rule.InstFuncRule{Path: "example.com/hooks"}},
		}
		ip.applyHookGates()
	}
}
