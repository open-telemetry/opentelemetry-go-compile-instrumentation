// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"bytes"
	"context"
	"errors"
	"go/token"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	originalSource     = "package main\n\nfunc main() {}\n"
	instrumentedSource = "package main\n\nfunc main() { println(\"hi\") }\n"
)

type sourceFiles struct {
	oldFile string
	newFile string
}

// sourcePair writes an original and an instrumented copy of the same file
// name into sibling directories, mirroring how the instrument phase leaves
// the original in place and writes its rewrite into the work directory.
func sourcePair(t *testing.T, instrumented string) sourceFiles {
	t.Helper()
	oldDir, newDir := t.TempDir(), t.TempDir()
	oldFile := filepath.Join(oldDir, "source.go")
	newFile := filepath.Join(newDir, "source.go")
	require.NoError(t, os.WriteFile(oldFile, []byte(originalSource), 0o644))
	require.NoError(t, os.WriteFile(newFile, []byte(instrumented), 0o644))
	return sourceFiles{oldFile: oldFile, newFile: newFile}
}

func TestWriteDiffForDebugWritesDiffUnderPackageDir(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcDebug, "1")
	files := sourcePair(t, instrumentedSource)

	ip := newTestPhase()
	ip.compileArgs = []string{"-p", "github.com/redis/go-redis/v9"}
	ip.writeDiffForDebug(files.oldFile, files.newFile, nil)

	dest := filepath.Join(ip.debugArtifactDir(), "source.go.diff")
	assert.Contains(t, dest, "github_com_redis_go-redis_v9")
	content, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Contains(t, string(content), "-func main() {}")
	assert.Contains(t, string(content), "+func main() { println(\"hi\") }")
	// No per-rule changes were passed, so the file is just the plain diff,
	// not a labeled section.
	assert.NotContains(t, string(content), "=== rule")
}

func TestWriteDiffForDebugIncludesPerRuleSections(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcDebug, "1")
	files := sourcePair(t, instrumentedSource)
	changes := []ruleChange{
		{name: "add-hook-before", before: []byte("a\n"), after: []byte("a\nb\n")},
		{name: "add-hook-after", before: []byte("a\nb\n"), after: []byte("a\nb\nc\n")},
	}

	ip := newTestPhase()
	ip.writeDiffForDebug(files.oldFile, files.newFile, changes)

	dest := filepath.Join(ip.debugArtifactDir(), "source.go.diff")
	content, err := os.ReadFile(dest)
	require.NoError(t, err)
	text := string(content)

	// Both rules appear, in application order, ahead of the full-diff summary.
	beforeIdx := strings.Index(text, "=== rule 1/2: add-hook-before ===")
	afterIdx := strings.Index(text, "=== rule 2/2: add-hook-after ===")
	fullIdx := strings.Index(text, "=== full diff:")
	require.NotEqual(t, -1, beforeIdx)
	require.NotEqual(t, -1, afterIdx)
	require.NotEqual(t, -1, fullIdx)
	assert.Less(t, beforeIdx, afterIdx, "rule 1 section should precede rule 2")
	assert.Less(t, afterIdx, fullIdx, "per-rule sections should precede the full-diff summary")
	assert.Contains(t, text, "+func main() { println(\"hi\") }")
}

func TestWriteInstrumentedCgoSourceDiffUsesOriginalContent(t *testing.T) {
	const before = "package main\n\nvar X = 1\n"
	const after = "package main\n\nvar X = 2\n"
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcDebug, "1")
	tests := []struct {
		name    string
		changes []ruleChange
	}{
		{name: "with rule snapshots", changes: []ruleChange{
			{name: "replace_x", before: []byte(before), after: []byte(after)},
		}},
		{name: "without rule snapshots"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ip := newTestPhase()
			ip.workDir = t.TempDir()
			source := filepath.Join(ip.workDir, "source.cgo1.go")
			ip.compileArgs = []string{"compile", "-p", "example.com/main", source}
			require.NoError(t, os.WriteFile(source, []byte(before), 0o600))
			root, err := ast.NewAstParser().ParseSource(after)
			require.NoError(t, err)

			require.NoError(t, ip.writeInstrumented(root, source, test.changes))

			content, err := os.ReadFile(filepath.Join(ip.debugArtifactDir(), "source.cgo1.go.diff"))
			require.NoError(t, err)
			fullDiff := string(content)
			if len(test.changes) > 0 {
				_, fullDiff, _ = strings.Cut(fullDiff, "=== full diff:")
			}
			assert.Contains(t, fullDiff, "--- "+source+"\n+++ "+source+"\n")
			assert.Contains(t, fullDiff, "-var X = 1\n+var X = 2\n")
			preserved, err := os.ReadFile(cgoVetSourcePath(source))
			require.NoError(t, err)
			assert.Equal(t, before, string(preserved))
			compiled, err := os.ReadFile(source)
			require.NoError(t, err)
			assert.Equal(t, after, string(compiled))
		})
	}
}

func TestWriteDiffForDebugSkips(t *testing.T) {
	tests := []struct {
		name         string
		debug        string
		instrumented string
	}{
		{name: "debug unset", debug: "", instrumented: instrumentedSource},
		{name: "debug explicitly off", debug: "0", instrumented: instrumentedSource},
		{name: "content unchanged", debug: "1", instrumented: originalSource},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			t.Setenv(util.EnvOtelcDebug, test.debug)
			files := sourcePair(t, test.instrumented)

			ip := newTestPhase()
			ip.writeDiffForDebug(files.oldFile, files.newFile, nil)

			_, err := os.Stat(filepath.Join(ip.debugArtifactDir(), "source.go.diff"))
			assert.True(t, os.IsNotExist(err), "expected no diff file, stat returned %v", err)
		})
	}
}

// wrapVarDeclFile builds a two-declaration file (var X int = 1; var Y int =
// 2) so a test can apply one rule per variable and check each rule's
// contribution is captured independently.
func wrapVarDeclFile() *dst.File {
	decl := func(name, value string) dst.Decl {
		return &dst.GenDecl{
			Tok: token.VAR,
			Specs: []dst.Spec{&dst.ValueSpec{
				Names:  []*dst.Ident{{Name: name}},
				Type:   &dst.Ident{Name: "int"},
				Values: []dst.Expr{&dst.BasicLit{Kind: token.INT, Value: value}},
			}},
		}
	}
	return &dst.File{
		Name: &dst.Ident{Name: "main"},
		Decls: []dst.Decl{
			decl("X", "1"),
			decl("Y", "2"),
		},
	}
}

func TestApplyRulesCapturingDiffsAttributesEachRuleInOrder(t *testing.T) {
	t.Setenv(util.EnvOtelcDebug, "1")
	ruleX := &rule.InstDeclRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_x"},
		Kind:         "var",
		Identifier:   "X",
		Wrap:         "double({{ . }})",
	}
	ruleY := &rule.InstDeclRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_y"},
		Kind:         "var",
		Identifier:   "Y",
		Wrap:         "triple({{ . }})",
	}

	result, changes, err := newTestPhase().applyRulesCapturingDiffs(
		context.Background(), []rule.InstRule{ruleX, ruleY}, wrapVarDeclFile())

	require.NoError(t, err)
	assert.Equal(t, ruleResult{modified: true}, result)
	require.Len(t, changes, 2)

	assert.Equal(t, "wrap_x", changes[0].name)
	assert.NotContains(t, string(changes[0].before), "double(1)")
	assert.Contains(t, string(changes[0].after), "double(1)")

	assert.Equal(t, "wrap_y", changes[1].name)
	assert.NotContains(t, string(changes[1].before), "triple(2)")
	assert.Contains(t, string(changes[1].after), "triple(2)")
}

func TestApplyRulesCapturingDiffsSkipsCaptureWhenDebugOff(t *testing.T) {
	t.Setenv(util.EnvOtelcDebug, "")
	ruleX := &rule.InstDeclRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_x"},
		Kind:         "var",
		Identifier:   "X",
		Wrap:         "double({{ . }})",
	}
	root := wrapVarDeclFile()

	_, changes, err := newTestPhase().applyRulesCapturingDiffs(
		context.Background(), []rule.InstRule{ruleX}, root)

	require.NoError(t, err)
	assert.Nil(t, changes, "no snapshots should be captured with debug off")

	// The rule itself must still have been applied: debug only gates the
	// diff capture, never the actual instrumentation.
	spec := root.Decls[0].(*dst.GenDecl).Specs[0].(*dst.ValueSpec)
	call, ok := spec.Values[0].(*dst.CallExpr)
	require.True(t, ok, "expected *dst.CallExpr after wrap, got %T", spec.Values[0])
	fn, ok := call.Fun.(*dst.Ident)
	require.True(t, ok)
	assert.Equal(t, "double", fn.Name)
}

func TestInstrumentUnmatchedCallRuleRemovesStaleDiff(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcDebug, "1")
	source := filepath.Join(t.TempDir(), "source.go")
	require.NoError(t, os.WriteFile(source, []byte(originalSource), 0o600))
	rset := rule.NewInstRuleSet("example.com/main")
	rset.PackageName = "main"
	rset.AddCallRule(source, &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_get"},
		FunctionCall: "net/http.Get",
		ImportPath:   "net/http",
		FuncName:     "Get",
		Replace:      "({{ . }})",
	})
	ip := newTestPhase()
	ip.workDir = t.TempDir()
	ip.compileArgs = []string{"compile", "-p", "example.com/main", source}
	dest := filepath.Join(ip.debugArtifactDir(), "source.go.diff")
	require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o755))
	require.NoError(t, os.WriteFile(dest, []byte("stale diff"), 0o600))

	require.NoError(t, ip.instrument(t.Context(), rset))

	assert.Equal(t, []string{"compile", "-p", "example.com/main", source}, ip.compileArgs)
	assert.NoFileExists(t, filepath.Join(ip.workDir, "source.go"))
	assert.NoFileExists(t, dest)
}

func TestWriteDiffForDebugMissingFiles(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcDebug, "1")

	// Missing oldFile
	newTestPhase().writeDiffForDebug("/non/existent/old.go", "/non/existent/new.go", nil)

	// Missing newFile
	files := sourcePair(t, instrumentedSource)
	newTestPhase().writeDiffForDebug(files.oldFile, "/non/existent/new.go", nil)

	_, err := os.Stat(util.GetBuildTemp(filepath.Join("debug", "source.go.diff")))
	assert.True(t, os.IsNotExist(err), "expected no diff file, stat returned %v", err)
}

func TestApplyRulesCapturingDiffsRuleError(t *testing.T) {
	t.Setenv(util.EnvOtelcDebug, "1")
	failingRule := &rule.InstDeclRule{
		InstBaseRule: rule.InstBaseRule{Name: "bad_rule"},
		Kind:         "var",
		Identifier:   "X",
		Wrap:         "{{ invalid template",
	}

	_, _, err := newTestPhase().applyRulesCapturingDiffs(
		context.Background(), []rule.InstRule{failingRule}, wrapVarDeclFile())
	require.Error(t, err)
}

func TestWriteDiffForDebugWriteFailure(t *testing.T) {
	t.Setenv(util.EnvOtelcDebug, "1")

	// MkdirAll failure: work dir has a regular file at ".otelc-build"
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	require.NoError(t, os.WriteFile(filepath.Join(workDir, util.BuildTempDir), []byte("not a dir"), 0o600))

	files := sourcePair(t, instrumentedSource)
	newTestPhase().writeDiffForDebug(files.oldFile, files.newFile, nil)

	// WriteFile failure: destination is an existing directory
	workDir2 := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir2)
	dest := filepath.Join(workDir2, util.BuildTempDir, "debug", filepath.Base(files.oldFile)+".diff")
	require.NoError(t, os.MkdirAll(dest, 0o755))
	newTestPhase().writeDiffForDebug(files.oldFile, files.newFile, nil)
}

func TestWriteDiffForDebugEmptyRuleDiffSkipped(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcDebug, "1")

	files := sourcePair(t, instrumentedSource)
	changes := []ruleChange{
		{name: "empty_diff", before: []byte("same\n"), after: []byte("same\n")},
	}
	ip := newTestPhase()
	ip.writeDiffForDebug(files.oldFile, files.newFile, changes)

	dest := filepath.Join(ip.debugArtifactDir(), "source.go.diff")
	content, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.NotContains(t, string(content), "=== rule 1/1: empty_diff ===")
}

func TestWriteDiffForDebugUnchangedOverallWithRuleChanges(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcDebug, "1")

	files := sourcePair(t, originalSource) // both are originalSource
	changes := []ruleChange{
		{name: "temporary-edit", before: []byte("a\n"), after: []byte("b\n")},
	}
	ip := newTestPhase()
	ip.writeDiffForDebug(files.oldFile, files.newFile, changes)

	dest := filepath.Join(ip.debugArtifactDir(), "source.go.diff")
	content, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Contains(t, string(content), "=== rule 1/1: temporary-edit ===")
}

func TestApplyRulesCapturingDiffsInitialRenderError(t *testing.T) {
	t.Setenv(util.EnvOtelcDebug, "1")
	render := func(*dst.File) ([]byte, error) {
		return nil, errors.New("simulated initial render failure")
	}

	ruleX := &rule.InstDeclRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_x"},
		Kind:         "var",
		Identifier:   "X",
		Wrap:         "double({{ . }})",
	}
	root := wrapVarDeclFile()
	result, changes, err := newTestPhase().applyRulesCapturingDiffsWithRenderer(
		context.Background(), []rule.InstRule{ruleX}, root, render)
	require.NoError(t, err)
	assert.Equal(t, ruleResult{modified: true}, result)
	assert.Nil(t, changes)
	final, err := ast.RenderFile(root)
	require.NoError(t, err)
	assert.Contains(t, string(final), "double")
}

func TestApplyRulesCapturingDiffsPostRuleRenderError(t *testing.T) {
	t.Setenv(util.EnvOtelcDebug, "1")
	ruleX := &rule.InstDeclRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_x"},
		Kind:         "var",
		Identifier:   "X",
		Wrap:         "double({{ . }})",
	}
	ruleY := &rule.InstDeclRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_y"},
		Kind:         "var",
		Identifier:   "Y",
		Wrap:         "triple({{ . }})",
	}

	callCount := 0
	render := func(f *dst.File) ([]byte, error) {
		callCount++
		// 1: initial render, 2: post ruleX render, 3: post ruleY render (fails)
		if callCount <= 2 {
			return ast.RenderFile(f)
		}
		return nil, errors.New("simulated post-rule render failure")
	}

	root := wrapVarDeclFile()
	result, changes, err := newTestPhase().applyRulesCapturingDiffsWithRenderer(
		context.Background(), []rule.InstRule{ruleX, ruleY}, root, render)
	require.NoError(t, err)
	assert.Equal(t, ruleResult{modified: true}, result)
	require.Len(t, changes, 1)
	assert.Equal(t, "wrap_x", changes[0].name)
	final, err := ast.RenderFile(root)
	require.NoError(t, err)
	assert.Contains(t, string(final), "double")
	assert.Contains(t, string(final), "triple")
}

func TestApplyRulesCapturingDiffsRenderErrorSkippedWhenDebugOff(t *testing.T) {
	t.Setenv(util.EnvOtelcDebug, "")
	render := func(*dst.File) ([]byte, error) {
		t.Fatal("render should not be called when debug is disabled")
		return nil, errors.New("should not be called")
	}

	ruleX := &rule.InstDeclRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_x"},
		Kind:         "var",
		Identifier:   "X",
		Wrap:         "double({{ . }})",
	}

	result, changes, err := newTestPhase().applyRulesCapturingDiffsWithRenderer(
		context.Background(), []rule.InstRule{ruleX}, wrapVarDeclFile(), render)
	require.NoError(t, err)
	assert.Equal(t, ruleResult{modified: true}, result)
	assert.Nil(t, changes)
}

func wrapFuncFile() *dst.File {
	return &dst.File{
		Name: &dst.Ident{Name: "main"},
		Decls: []dst.Decl{
			&dst.GenDecl{
				Tok: token.VAR,
				Specs: []dst.Spec{&dst.ValueSpec{
					Names:  []*dst.Ident{{Name: "X"}},
					Type:   &dst.Ident{Name: "int"},
					Values: []dst.Expr{&dst.BasicLit{Kind: token.INT, Value: "1"}},
				}},
			},
			&dst.FuncDecl{
				Name: &dst.Ident{Name: "main"},
				Type: &dst.FuncType{Params: &dst.FieldList{}},
				Body: &dst.BlockStmt{},
			},
		},
	}
}

func TestWriteFileRuleDiffForDebug(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	t.Setenv(util.EnvOtelcDebug, "1")

	filePath := filepath.Join(workDir, "otelc.helper.go")
	content := "package main\n\nfunc Helper() string { return \"ok\" }\n"
	require.NoError(t, os.WriteFile(filePath, []byte(content), 0o644))

	ip := newTestPhase()
	ip.compileArgs = []string{"-p", "example.com/mypkg"}
	ip.writeFileRuleDiffForDebug(filePath, "inject_helper")

	dest := filepath.Join(ip.debugArtifactDir(), "otelc.helper.go.diff")
	diffBytes, err := os.ReadFile(dest)
	require.NoError(t, err)
	diffText := string(diffBytes)

	assert.Contains(t, diffText, "=== rule: inject_helper ===")
	assert.Contains(t, diffText, "--- /dev/null")
	assert.Contains(t, diffText, "+++ "+filePath)
	assert.Contains(t, diffText, "+package main")
	assert.Contains(t, diffText, "+func Helper() string { return \"ok\" }")
}

func TestWriteGlobalsDiffForDebug(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	t.Setenv(util.EnvOtelcDebug, "1")

	filePath := filepath.Join(workDir, "otelc.globals.go")
	content := "package main\n\nvar GlobalVal = 42\n"
	require.NoError(t, os.WriteFile(filePath, []byte(content), 0o644))

	ip := newTestPhase()
	ip.compileArgs = []string{"-p", "example.com/mypkg"}
	ip.writeGlobalsDiffForDebug(filePath, []string{"rule_one", "rule_two"})

	dest := filepath.Join(ip.debugArtifactDir(), "otelc.globals.go.diff")
	diffBytes, err := os.ReadFile(dest)
	require.NoError(t, err)
	diffText := string(diffBytes)

	assert.Contains(t, diffText, "=== generated instrumentation file: otelc.globals.go ===")
	assert.Contains(t, diffText, "rules:\n  - rule_one\n  - rule_two")
	assert.Contains(t, diffText, "--- /dev/null")
	assert.Contains(t, diffText, "+++ "+filePath)
	assert.Contains(t, diffText, "+var GlobalVal = 42")
}

func TestWriteGlobalsDiffForDebug_NoRules(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	t.Setenv(util.EnvOtelcDebug, "1")

	filePath := filepath.Join(workDir, "otelc.globals.go")
	content := "package main\n\nvar GlobalVal = 42\n"
	require.NoError(t, os.WriteFile(filePath, []byte(content), 0o644))

	ip := newTestPhase()
	ip.writeGlobalsDiffForDebug(filePath, nil)

	dest := filepath.Join(ip.debugArtifactDir(), "otelc.globals.go.diff")
	diffBytes, err := os.ReadFile(dest)
	require.NoError(t, err)
	diffText := string(diffBytes)

	assert.Contains(t, diffText, "=== generated instrumentation file: otelc.globals.go ===")
	assert.NotContains(t, diffText, "rules:")
	assert.Contains(t, diffText, "--- /dev/null")
}

func TestWriteDiffForDebugRemovesStaleDiffOnNoOp(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	t.Setenv(util.EnvOtelcDebug, "1")

	files := sourcePair(t, originalSource) // both are originalSource
	ip := newTestPhase()
	dest := filepath.Join(ip.debugArtifactDir(), "source.go.diff")
	require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o755))
	require.NoError(t, os.WriteFile(dest, []byte("stale diff content from build 1"), 0o644))

	ip.writeDiffForDebug(files.oldFile, files.newFile, nil)

	_, err := os.Stat(dest)
	assert.True(t, os.IsNotExist(err), "expected stale diff to be removed on no-op, stat returned %v", err)
}

func TestDebugArtifactDir(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	ip := newTestPhase()
	ip.compileArgs = []string{"-p", "example.com/pkg"}

	expected := util.GetBuildTemp(filepath.Join("debug", "example_com_pkg"))
	assert.Equal(t, expected, ip.debugArtifactDir())
}

func TestWriteDiffForDebugRemovesStaleDiffOnFileReadError(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	t.Setenv(util.EnvOtelcDebug, "1")

	files := sourcePair(t, instrumentedSource)
	ip := newTestPhase()
	dest := filepath.Join(ip.debugArtifactDir(), filepath.Base(files.oldFile)+".diff")
	require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o755))

	// Pre-create stale diff
	require.NoError(t, os.WriteFile(dest, []byte("stale diff"), 0o644))
	// Missing oldFile with matching basename
	missingOld := filepath.Join(t.TempDir(), filepath.Base(files.oldFile))
	ip.writeDiffForDebug(missingOld, files.newFile, nil)
	_, err := os.Stat(dest)
	assert.True(t, os.IsNotExist(err), "expected stale diff to be removed when oldFile read fails")

	// Pre-create stale diff again
	require.NoError(t, os.WriteFile(dest, []byte("stale diff"), 0o644))
	// Missing newFile
	ip.writeDiffForDebug(files.oldFile, "/non/existent/new.go", nil)
	_, err = os.Stat(dest)
	assert.True(t, os.IsNotExist(err), "expected stale diff to be removed when newFile read fails")
}

func TestWriteAddedSourceDiffForDebugRemovesStaleDiffOnReadError(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	t.Setenv(util.EnvOtelcDebug, "1")

	ip := newTestPhase()
	dest := filepath.Join(ip.debugArtifactDir(), "otelc.missing.go.diff")
	require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o755))
	require.NoError(t, os.WriteFile(dest, []byte("stale diff"), 0o644))

	ip.writeAddedSourceDiffForDebug("/non/existent/otelc.missing.go", "header")
	_, err := os.Stat(dest)
	assert.True(t, os.IsNotExist(err), "expected stale diff to be removed when added file read fails")
}

func TestWriteAddedSourceDiffForDebugSkipsWhenDebugOff(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	for _, debugVal := range []string{"", "0"} {
		t.Run("debug="+debugVal, func(t *testing.T) {
			t.Setenv(util.EnvOtelcDebug, debugVal)
			filePath := filepath.Join(workDir, "otelc.helper.go")
			require.NoError(t, os.WriteFile(filePath, []byte("package main\n"), 0o644))

			ip := newTestPhase()
			ip.writeFileRuleDiffForDebug(filePath, "my_rule")
			ip.writeGlobalsDiffForDebug(filePath, []string{"r1"})

			dest := util.GetBuildTemp(filepath.Join("debug", "otelc.helper.go.diff"))
			_, err := os.Stat(dest)
			assert.True(t, os.IsNotExist(err))
		})
	}
}

func TestCleanupDebugArtifacts(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	debugDir := util.GetBuildTemp("debug")
	pkgDir := filepath.Join(debugDir, "some_pkg")
	require.NoError(t, os.MkdirAll(pkgDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "file.go.diff"), []byte("diff content"), 0o644))

	require.DirExists(t, debugDir)
	require.NoError(t, CleanupDebugArtifacts())
	assert.NoDirExists(t, debugDir)
}

func TestApplyRulesCapturingDiffsTracksGlobalsContributors(t *testing.T) {
	t.Setenv(util.EnvOtelcDebug, "1")
	ruleX := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "raw_rule_x"},
		Func:         "main",
		Raw:          "println(1)",
	}
	ruleY := &rule.InstDeclRule{
		InstBaseRule: rule.InstBaseRule{Name: "decl_rule_y"},
		Kind:         "var",
		Identifier:   "X",
		Wrap:         "double({{ . }})",
	}

	ip := newTestPhase()
	result, _, err := ip.applyRulesCapturingDiffs(
		context.Background(), []rule.InstRule{ruleX, ruleY}, wrapFuncFile())
	require.NoError(t, err)
	assert.Equal(t, ruleResult{needsGlobals: true, modified: true}, result)
	assert.Equal(t, []string{"raw_rule_x"}, ip.globalsContributors)

	// Now check with debug off: contributors list is untouched
	t.Setenv(util.EnvOtelcDebug, "")
	ip2 := newTestPhase()
	result2, _, err := ip2.applyRulesCapturingDiffs(
		context.Background(), []rule.InstRule{ruleX}, wrapFuncFile())
	require.NoError(t, err)
	assert.Equal(t, ruleResult{needsGlobals: true, modified: true}, result2)
	assert.Nil(t, ip2.globalsContributors)
}

func TestRemoveStaleDiff(t *testing.T) {
	t.Run("missing destination causes no warning or error", func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
		dest := filepath.Join(t.TempDir(), "nonexistent.diff")

		removeStaleDiff(dest, logger)
		assert.Empty(t, logs.String())
	})

	t.Run("successful stale diff removal", func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
		dest := filepath.Join(t.TempDir(), "stale.diff")
		require.NoError(t, os.WriteFile(dest, []byte("old diff"), 0o600))

		removeStaleDiff(dest, logger)
		assert.NoFileExists(t, dest)
		assert.Empty(t, logs.String())
	})

	t.Run("removal failure logs warning without build failure", func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
		dest := filepath.Join(t.TempDir(), "not-a-file.diff")
		// Create non-empty directory at dest so os.Remove fails portably.
		require.NoError(t, os.MkdirAll(filepath.Join(dest, "child"), 0o755))

		removeStaleDiff(dest, logger)
		assert.DirExists(t, dest)
		assert.Contains(t, logs.String(), "failed to remove stale instrumentation diff")
		assert.Contains(t, logs.String(), dest)
	})

	t.Run("instrumentPhase removeStaleDiff delegates to logger", func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
		ip := &instrumentPhase{logger: logger}
		dest := filepath.Join(t.TempDir(), "not-a-file.diff")
		require.NoError(t, os.MkdirAll(filepath.Join(dest, "child"), 0o755))

		ip.removeStaleDiff(dest)
		assert.DirExists(t, dest)
		assert.Contains(t, logs.String(), "failed to remove stale instrumentation diff")
		assert.Contains(t, logs.String(), dest)
	})
}

func TestWriteAddedSourceDiff_MissingFile(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	t.Setenv(util.EnvOtelcDebug, "1")

	dest := filepath.Join(workDir, "stale.diff")
	require.NoError(t, os.WriteFile(dest, []byte("stale diff content"), 0o644))

	WriteAddedSourceDiff(dest, filepath.Join(workDir, "nonexistent.go"), "header", nil)
	assert.NoFileExists(t, dest, "expected stale diff to be removed if added source cannot be read")
}

func TestUnifiedDiff_PreservesSourceLines(t *testing.T) {
	tests := []struct {
		name   string
		before string
		after  string
		want   string
	}{
		{name: "empty files produce no diff"},
		{
			name:  "added file has no blank context",
			after: "package main\n",
			want:  "@@ -0,0 +1 @@\n+package main\n",
		},
		{
			name:  "added file preserves blank lines",
			after: "package main\n\n",
			want:  "@@ -0,0 +1,2 @@\n+package main\n+\n",
		},
		{
			name:   "deleted file has no blank context",
			before: "package main\n",
			want:   "@@ -1 +0,0 @@\n-package main\n",
		},
		{
			name:  "added file marks missing final newline",
			after: "package main",
			want:  "@@ -0,0 +1 @@\n+package main\n\\ No newline at end of file\n",
		},
		{
			name:   "deleted file marks missing final newline",
			before: "package main",
			want:   "@@ -1 +0,0 @@\n-package main\n\\ No newline at end of file\n",
		},
		{
			name:   "modified file has no phantom trailing line",
			before: "var X = 1\n",
			after:  "var X = 2\n",
			want:   "@@ -1 +1 @@\n-var X = 1\n+var X = 2\n",
		},
		{
			name:   "adding final newline is a change",
			before: "package main",
			after:  "package main\n",
			want:   "@@ -1 +1 @@\n-package main\n\\ No newline at end of file\n+package main\n",
		},
		{
			name:   "removing final newline is a change",
			before: "package main\n",
			after:  "package main",
			want:   "@@ -1 +1 @@\n-package main\n+package main\n\\ No newline at end of file\n",
		},
		{
			name:   "unchanged unterminated files produce no diff",
			before: "package main",
			after:  "package main",
		},
		{
			name:   "unterminated context line keeps its marker",
			before: "var X = 1\n// end",
			after:  "var X = 2\n// end",
			want:   "@@ -1,2 +1,2 @@\n-var X = 1\n+var X = 2\n // end\n\\ No newline at end of file\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := unifiedDiff([]byte(test.before), []byte(test.after), "before.go", "after.go")
			require.NoError(t, err)
			want := test.want
			if want != "" {
				want = "--- before.go\n+++ after.go\n" + want
			}
			assert.Equal(t, want, got)
		})
	}
}

func TestWriteAddedSourceDiff_HeaderWithoutNewline(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	t.Setenv(util.EnvOtelcDebug, "1")

	srcFile := filepath.Join(workDir, "added.go")
	require.NoError(t, os.WriteFile(srcFile, []byte("package test\n"), 0o644))

	dest := filepath.Join(workDir, "added.go.diff")
	WriteAddedSourceDiff(dest, srcFile, "# header line", nil)

	require.FileExists(t, dest)
	content, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, "# header line\n--- /dev/null\n+++ "+srcFile+"\n@@ -0,0 +1 @@\n+package test\n", string(content))
}

func TestWriteInstrumentedCoverSourceKeepsVetCopy(t *testing.T) {
	const before = "package main\n\nvar X = 1\n"
	const after = "package main\n\nvar X = 2\n"
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcDebug, "1")

	ip := newTestPhase()
	ip.workDir = t.TempDir()
	source := filepath.Join(ip.workDir, "source.cover.go")
	ip.compileArgs = []string{"compile", "-p", "example.com/main", source}
	require.NoError(t, os.WriteFile(source, []byte(before), 0o600))
	root, err := ast.NewAstParser().ParseSource(after)
	require.NoError(t, err)

	require.NoError(t, ip.writeInstrumented(root, source, nil))

	preserved, err := os.ReadFile(filepath.Join(ip.workDir, "source.cover.otelc.vet.go"))
	require.NoError(t, err)
	assert.Equal(t, before, string(preserved))
	compiled, err := os.ReadFile(source)
	require.NoError(t, err)
	assert.Equal(t, after, string(compiled))
	content, err := os.ReadFile(filepath.Join(ip.debugArtifactDir(), "source.cover.go.diff"))
	require.NoError(t, err)
	assert.Contains(t, string(content), "-var X = 1\n+var X = 2\n")
}

func TestWriteInstrumentedReportsVetCopyFailure(t *testing.T) {
	ip := newTestPhase()
	ip.workDir = t.TempDir()
	source := filepath.Join(ip.workDir, "missing.cover.go")
	root, err := ast.NewAstParser().ParseSource("package main\n")
	require.NoError(t, err)

	err = ip.writeInstrumented(root, source, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "preserving generated source for vet")
}

func TestWriteInstrumentedUserSourceNamedLikeGeneratedHasNoVetCopy(t *testing.T) {
	const before = "package main\n\nvar X = 1\n"
	const after = "package main\n\nvar X = 2\n"
	for _, name := range []string{"foo.cover.go", "foo.cgo1.go"} {
		t.Run(name, func(t *testing.T) {
			sourceDir := t.TempDir()
			source := filepath.Join(sourceDir, name)
			require.NoError(t, os.WriteFile(source, []byte(before), 0o600))
			ip := newTestPhase()
			ip.workDir = t.TempDir()
			ip.compileArgs = []string{"compile", "-p", "example.com/main", source}
			root, err := ast.NewAstParser().ParseSource(after)
			require.NoError(t, err)

			require.NoError(t, ip.writeInstrumented(root, source, nil))

			entries, err := os.ReadDir(sourceDir)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			assert.Equal(t, name, entries[0].Name())
			original, err := os.ReadFile(source)
			require.NoError(t, err)
			assert.Equal(t, before, string(original))
			newFile := filepath.Join(ip.workDir, name)
			compiled, err := os.ReadFile(newFile)
			require.NoError(t, err)
			assert.Equal(t, after, string(compiled))
			assert.Equal(t, newFile, ip.compileArgs[3])
		})
	}
}
