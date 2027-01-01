// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"bytes"
	goast "go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

func TestGLSEmbeddedSource(t *testing.T) {
	require.NotEmpty(t, RuntimeGLSSource)

	// Verify that the embedded file parses as valid Go after stripping build tags
	stripped := ast.StripBuildIgnoreTag(string(RuntimeGLSSource))
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, GLSFileName, stripped, 0)
	require.NoError(t, err)
	assert.Equal(t, "runtime", file.Name.Name)

	// API Stability Policy Enforcement:
	// Verify that all required function signatures are declared and preserved.
	expectedFuncs := map[string]bool{
		"GetTraceContextFromGLS":     false,
		"GetBaggageContainerFromGLS": false,
		"SetTraceContextToGLS":       false,
		"SetBaggageContainerToGLS":   false,
		"SuppressHooks":              false,
		"UnsuppressHooks":            false,
		"HooksSuppressed":            false,
		"propagateGoroutineContext":  false,
	}

	for _, decl := range file.Decls {
		if fn, ok := decl.(*goast.FuncDecl); ok {
			if _, expected := expectedFuncs[fn.Name.Name]; expected {
				expectedFuncs[fn.Name.Name] = true
			}
		}
	}

	for name, found := range expectedFuncs {
		assert.Truef(t, found, "API Stability violation: required function %q is missing from runtime_gls.go", name)
	}

	// Verify OtelContextCloner interface is present
	assert.Contains(t, stripped, "type OtelContextCloner interface")
}

func TestInitDoneEmbeddedSources(t *testing.T) {
	// Neither variant carries a go1.27 constraint: setup picks between them
	// by checking the real runtime/proc.go source being compiled (see
	// SupportsInitDoneAtomic), not otelc's own build Go version.
	for _, tc := range []struct {
		name   string
		source []byte
	}{
		{"atomic", RuntimeInitDoneAtomicSource},
		{"legacy", RuntimeInitDoneLegacySource},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotEmpty(t, tc.source)
			assert.Contains(t, string(tc.source), "//go:build ignore")

			stripped := ast.StripBuildIgnoreTag(string(tc.source))
			assert.NotContains(t, stripped, "//go:build", "stripping the sole ignore tag must leave no build line")

			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "runtime_initdone.go", stripped, 0)
			require.NoError(t, err)
			assert.Equal(t, "runtime", file.Name.Name)

			var foundOtelcInitDone bool
			for _, decl := range file.Decls {
				if fn, ok := decl.(*goast.FuncDecl); ok && fn.Name.Name == "OtelcInitDone" {
					foundOtelcInitDone = true
				}
			}
			assert.True(t, foundOtelcInitDone, "OtelcInitDone must be declared")
			assert.Contains(t, stripped, "//go:linkname OtelcInitDone")
		})
	}
}

func TestSupportsInitDoneAtomic(t *testing.T) {
	assert.True(t, SupportsInitDoneAtomic([]byte("var mainInitDone atomic.Bool")),
		"Go 1.27+ proc.go declares mainInitDone")
	assert.False(t, SupportsInitDoneAtomic([]byte("var main_init_done chan bool")),
		"pre-1.27 proc.go only declares main_init_done, not mainInitDone")
	assert.False(t, SupportsInitDoneAtomic(nil))
}

func TestAllEmbeddedSources(t *testing.T) {
	all := AllEmbeddedSources()
	wantLen := len(RuntimeGLSSource) + len(RuntimeInitDoneAtomicSource) + len(RuntimeInitDoneLegacySource)
	require.Len(t, all, wantLen, "must concatenate every embedded source BuildRuleSet can add, "+
		"so an edit to any of them changes the rules digest built from it")
	assert.True(t, bytes.HasPrefix(all, RuntimeGLSSource))
	assert.Contains(t, string(all), string(RuntimeInitDoneAtomicSource))
	assert.True(t, bytes.HasSuffix(all, RuntimeInitDoneLegacySource))
}

func TestRules(t *testing.T) {
	sr := StructRule()
	require.NotNil(t, sr)
	assert.Equal(t, "add_gls_field", sr.Name)
	assert.Equal(t, rule.NewStructSelector("g"), sr.Struct)
	assert.Len(t, sr.NewField, 3)

	fields := make(map[string]string)
	for _, f := range sr.NewField {
		fields[f.Name] = f.Type
	}
	assert.Equal(t, "interface{}", fields["otel_trace_context"])
	assert.Equal(t, "interface{}", fields["otel_baggage_container"])
	assert.Equal(t, "int", fields["otel_ignored_call_count"])

	rr := RawRule()
	require.NotNil(t, rr)
	assert.Equal(t, "goroutine_propagate", rr.Name)
	assert.Equal(t, "newproc1", rr.Func)
	assert.Contains(t, rr.Raw, "propagateGoroutineContext")
	assert.Contains(t, rr.Raw, "{{.FuncReturn 0}}")

	cr := CleanupRawRule()
	require.NotNil(t, cr)
	assert.Equal(t, "goroutine_cleanup", cr.Name)
	assert.Equal(t, "gfput", cr.Func)
	assert.Contains(t, cr.Raw, "gp.otel_trace_context = nil")
	assert.Contains(t, cr.Raw, "gp.otel_baggage_container = nil")
	assert.Contains(t, cr.Raw, "gp.otel_ignored_call_count = 0")

	fr := FileRule()
	require.NotNil(t, fr)
	assert.Equal(t, "gls_linker", fr.Name)
	assert.Equal(t, GLSFileName, fr.File)
	assert.Equal(t, util.InternalPath, fr.Path)
	assert.Empty(t, fr.ResolvedPath)

	afr := InitDoneAtomicFileRule()
	require.NotNil(t, afr)
	assert.Equal(t, "gls_initdone_atomic", afr.Name)
	assert.Equal(t, InitDoneAtomicFileName, afr.File)
	assert.Equal(t, util.InternalPath, afr.Path)
	assert.Empty(t, afr.ResolvedPath)

	lfr := InitDoneLegacyFileRule()
	require.NotNil(t, lfr)
	assert.Equal(t, "gls_initdone_legacy", lfr.Name)
	assert.Equal(t, InitDoneLegacyFileName, lfr.File)
	assert.Equal(t, util.InternalPath, lfr.Path)
	assert.Empty(t, lfr.ResolvedPath)
}

func TestRawRuleGatesDeferOnNilCheckAndClonesBeforeDefer(t *testing.T) {
	body := strings.ReplaceAll(RawRule().Raw, "{{.FuncReturn 0}}", "newg")
	file, err := parser.ParseFile(token.NewFileSet(), "proc.go", "package runtime\nfunc newproc1() {\n"+body+"\n}", 0)
	require.NoError(t, err)

	topStmts := file.Decls[0].(*goast.FuncDecl).Body.List
	require.Len(t, topStmts, 1, "newproc1 propagation must be gated by a single top-level if statement")

	gate, ok := topStmts[0].(*goast.IfStmt)
	require.True(t, ok, "top-level statement must be a nil-check if gate")
	assert.Nil(t, gate.Init)
	assert.Nil(t, gate.Else)

	condBin, ok := gate.Cond.(*goast.BinaryExpr)
	require.True(t, ok)
	assert.Equal(t, token.LOR, condBin.Op)
	wantGateFields := []string{"otel_trace_context", "otel_baggage_container"}
	for i, operand := range []goast.Expr{condBin.X, condBin.Y} {
		cmp, isCmp := operand.(*goast.BinaryExpr)
		require.True(t, isCmp, "gate operand %d must compare a field with nil", i)
		assert.Equal(t, token.NEQ, cmp.Op)
		field, isField := cmp.X.(*goast.SelectorExpr)
		require.True(t, isField)
		caller, isCaller := field.X.(*goast.Ident)
		require.True(t, isCaller)
		assert.Equal(t, "callergp", caller.Name)
		assert.Equal(t, wantGateFields[i], field.Sel.Name)
		nilValue, isNil := cmp.Y.(*goast.Ident)
		require.True(t, isNil)
		assert.Equal(t, "nil", nilValue.Name)
	}

	stmts := gate.Body.List
	require.GreaterOrEqual(t, len(stmts), 2)
	countClones := func(stmt goast.Stmt) int {
		clones := 0
		goast.Inspect(stmt, func(n goast.Node) bool {
			if ident, isIdent := n.(*goast.Ident); isIdent && ident.Name == "propagateGoroutineContext" {
				clones++
			}
			return true
		})
		return clones
	}

	deferIdx := -1
	totalClonesBeforeDefer := 0
	for i, stmt := range stmts {
		if _, isDefer := stmt.(*goast.DeferStmt); isDefer {
			require.Equal(t, -1, deferIdx, "expected exactly one defer inside gate")
			deferIdx = i
			assert.Zero(t, countClones(stmt), "defer body must not call propagateGoroutineContext")
			continue
		}
		if deferIdx == -1 {
			totalClonesBeforeDefer += countClones(stmt)
		}
	}
	assert.Equal(t, len(stmts)-1, deferIdx, "defer must be the last statement inside the nil-check gate")
	assert.Equal(t, 2, totalClonesBeforeDefer, "both trace and baggage contexts must clone before defer")
}

func TestCleanupRawRuleParsesAndGuardsWrites(t *testing.T) {
	file, err := parser.ParseFile(
		token.NewFileSet(),
		"proc.go",
		"package runtime\nfunc gfput(pp *p, gp *g) {\n"+CleanupRawRule().Raw+"\n}",
		0,
	)
	require.NoError(t, err)

	stmts := file.Decls[0].(*goast.FuncDecl).Body.List
	wantFields := make([]string, 0, len(StructRule().NewField))
	for _, field := range StructRule().NewField {
		wantFields = append(wantFields, field.Name)
	}
	require.Len(t, stmts, len(wantFields))
	for i, stmt := range stmts {
		ifStmt, ok := stmt.(*goast.IfStmt)
		require.True(t, ok, "each cleanup write must be guarded by a non-zero check")
		assert.Nil(t, ifStmt.Else)
		require.Len(t, ifStmt.Body.List, 1)
		cond, isCond := ifStmt.Cond.(*goast.BinaryExpr)
		require.True(t, isCond)
		guarded, isGuarded := cond.X.(*goast.SelectorExpr)
		require.True(t, isGuarded)
		assign, isAssign := ifStmt.Body.List[0].(*goast.AssignStmt)
		require.True(t, isAssign)
		require.Len(t, assign.Lhs, 1)
		cleared, isCleared := assign.Lhs[0].(*goast.SelectorExpr)
		require.True(t, isCleared)
		assert.Equal(t, wantFields[i], guarded.Sel.Name)
		assert.Equal(t, guarded.Sel.Name, cleared.Sel.Name)
	}
}

func TestGLSRules(t *testing.T) {
	assert.Equal(t, []rule.InstRule{
		StructRule(), RawRule(), CleanupRawRule(),
		FileRule(), InitDoneAtomicFileRule(), InitDoneLegacyFileRule(),
	}, Rules())
}

func TestReadInternalFile(t *testing.T) {
	content, err := ReadInternalFile(GLSFileName)
	require.NoError(t, err)
	assert.Equal(t, RuntimeGLSSource, content)

	atomicContent, err := ReadInternalFile(InitDoneAtomicFileName)
	require.NoError(t, err)
	assert.Equal(t, RuntimeInitDoneAtomicSource, atomicContent)

	legacyContent, err := ReadInternalFile(InitDoneLegacyFileName)
	require.NoError(t, err)
	assert.Equal(t, RuntimeInitDoneLegacySource, legacyContent)

	_, err = ReadInternalFile("unknown.go")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown internal runtime file")
}

func TestBuildRuleSet_NoProcFile(t *testing.T) {
	// procFile is empty, so there is no proc.go source to check at all: both
	// InitDone variants are conservatively added, same as before setup could
	// check the real proc.go source.
	runtime2File := filepath.Join(t.TempDir(), "runtime2.go")

	rset, err := BuildRuleSet(runtime2File, "")
	require.NoError(t, err)
	require.NotNil(t, rset)
	assert.Equal(t, TargetRuntime, rset.ModulePath)
	assert.Equal(t, TargetRuntime, rset.PackageName)
	assert.False(t, rset.IsTest)
	assert.Len(t, rset.StructRules[runtime2File], 1)
	assert.Empty(t, rset.RawRules)
	require.Len(t, rset.FileRules, 3)
	names := make([]string, len(rset.FileRules))
	for i, fr := range rset.FileRules {
		names[i] = fr.Name
		assert.Empty(t, fr.ResolvedPath)
	}
	assert.Equal(t, []string{"gls_linker", "gls_initdone_atomic", "gls_initdone_legacy"}, names)
}

func TestBuildRuleSet_ProcFileUnreadable(t *testing.T) {
	// procFile is set but does not exist, so its content was expected to
	// settle which InitDone variant applies but cannot be read: adding both
	// variants here, instead of erroring, would declare OtelcInitDone and
	// otelcInitWarned twice and fail compilation.
	procFile := filepath.Join(t.TempDir(), "proc.go")

	rset, err := BuildRuleSet("", procFile)
	require.Error(t, err)
	assert.Nil(t, rset)
	assert.Contains(t, err.Error(), "reading runtime proc.go source")
}

func TestBuildRuleSet_PicksInitDoneVariantFromRealProcSource(t *testing.T) {
	for _, tc := range []struct {
		name       string
		procSource string
		want       string
	}{
		{"atomic", "package runtime\n\nvar mainInitDone atomic.Bool\n", "gls_initdone_atomic"},
		{"legacy", "package runtime\n\nvar main_init_done chan bool\n", "gls_initdone_legacy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			procFile := filepath.Join(t.TempDir(), "proc.go")
			require.NoError(t, os.WriteFile(procFile, []byte(tc.procSource), 0o600))

			rset, err := BuildRuleSet("", procFile)
			require.NoError(t, err)

			require.Len(t, rset.RawRules[procFile], 2)
			assert.Equal(t, "goroutine_propagate", rset.RawRules[procFile][0].Name)
			assert.Equal(t, "goroutine_cleanup", rset.RawRules[procFile][1].Name)

			names := make([]string, len(rset.FileRules))
			for i, fr := range rset.FileRules {
				names[i] = fr.Name
			}
			assert.Equal(t, []string{"gls_linker", tc.want}, names)
		})
	}
}
