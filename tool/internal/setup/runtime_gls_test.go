// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otelc/tool/internal/instrument"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	toolruntime "go.opentelemetry.io/otelc/tool/internal/runtime"
	"go.opentelemetry.io/otelc/tool/util"
)

func TestMatchRuntimeGLS_NoRuntimeDep(t *testing.T) {
	deps := []*Dependency{
		{ImportPath: "example.com/other"},
	}

	sets, err := matchRuntimeGLS(deps)
	require.NoError(t, err)
	assert.Nil(t, sets)
}

func TestMatchRuntimeGLS_WithRuntimeDep(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	mockRuntimeDir := t.TempDir()
	runtime2File := filepath.Join(mockRuntimeDir, "runtime2.go")
	procFile := filepath.Join(mockRuntimeDir, "proc.go")
	otherFile := filepath.Join(mockRuntimeDir, "other.go")

	require.NoError(t, os.WriteFile(runtime2File, []byte("package runtime\n"), 0o644))
	require.NoError(t, os.WriteFile(procFile, []byte("package runtime\n\nvar mainInitDone bool\n"), 0o644))
	require.NoError(t, os.WriteFile(otherFile, []byte("package runtime\n"), 0o644))

	deps := []*Dependency{
		{
			ImportPath: toolruntime.TargetRuntime,
			Sources:    []string{runtime2File, procFile, otherFile},
		},
	}

	sets, err := matchRuntimeGLS(deps)
	require.NoError(t, err)
	require.Len(t, sets, 1)

	rset := sets[0]
	assert.Equal(t, toolruntime.TargetRuntime, rset.ModulePath)
	assert.Equal(t, toolruntime.TargetRuntime, rset.PackageName)

	assert.Len(t, rset.StructRules[runtime2File], 1)
	assert.Equal(t, "add_gls_field", rset.StructRules[runtime2File][0].Name)

	require.Len(t, rset.RawRules[procFile], 2)
	assert.Equal(t, "goroutine_propagate", rset.RawRules[procFile][0].Name)
	assert.Equal(t, "goroutine_cleanup", rset.RawRules[procFile][1].Name)

	// procFile's mock content declares mainInitDone, so only the atomic
	// variant is added: setup picks between the two by checking the real
	// proc.go source being compiled, not a go1.27 build constraint.
	require.Len(t, rset.FileRules, 2)
	wantFiles := []string{toolruntime.GLSFileName, toolruntime.InitDoneAtomicFileName}
	for i, fr := range rset.FileRules {
		assert.Equal(t, wantFiles[i], fr.File)
		assert.Equal(t, util.InternalPath, fr.Path)
		assert.Empty(t, fr.ResolvedPath)
	}
}

// TestMatchRuntimeGLS_PropagatesBuildRuleSetError covers the case where
// proc.go is present in deps but unreadable: matchRuntimeGLS must propagate
// BuildRuleSet's error instead of returning a rule set built with both
// InitDone variants, which would declare duplicate OtelcInitDone symbols.
func TestMatchRuntimeGLS_PropagatesBuildRuleSetError(t *testing.T) {
	mockRuntimeDir := t.TempDir()
	procFile := filepath.Join(mockRuntimeDir, "proc.go")
	require.NoError(t, os.Mkdir(procFile, 0o755), "a directory where proc.go is expected makes it unreadable")

	deps := []*Dependency{{
		ImportPath: toolruntime.TargetRuntime,
		Sources:    []string{procFile},
	}}

	sets, err := matchRuntimeGLS(deps)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading runtime proc.go source")
	assert.Nil(t, sets)
}

func TestMatchRuntimeGLS_StoreIsWorkDirIndependent(t *testing.T) {
	mockRuntimeDir := t.TempDir()
	runtime2File := filepath.Join(mockRuntimeDir, "runtime2.go")
	procFile := filepath.Join(mockRuntimeDir, "proc.go")
	require.NoError(t, os.WriteFile(procFile, []byte("package runtime\n"), 0o644))
	deps := []*Dependency{{
		ImportPath: toolruntime.TargetRuntime,
		Sources:    []string{runtime2File, procFile},
	}}

	storeInWorkDir := func(wd string) []byte {
		t.Helper()
		t.Setenv(util.EnvOtelcWorkDir, wd)
		require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
		sets, err := matchRuntimeGLS(deps)
		require.NoError(t, err)
		require.NoError(t, resolveRulePaths(t.Context(), sets, nil))
		require.NoError(t, newTestSetupPhase().store(sets))
		data, err := os.ReadFile(util.GetMatchedRuleFile())
		require.NoError(t, err)
		return data
	}

	matchedA := storeInWorkDir(t.TempDir())
	matchedB := storeInWorkDir(t.TempDir())
	assert.Equal(t, matchedA, matchedB)
}

// testRuntimeProcFile writes a minimal proc.go so BuildRuleSet has a real
// source to read, rather than the genuinely-unresolvable empty-procFile case.
func testRuntimeProcFile(t *testing.T) string {
	t.Helper()
	procFile := filepath.Join(t.TempDir(), "proc.go")
	require.NoError(t, os.WriteFile(procFile, []byte("package runtime\n"), 0o644))
	return procFile
}

func TestWarnIfNoInstrumentationMatched_RuntimeOnly(t *testing.T) {
	var logs bytes.Buffer
	sp := &setupPhase{logger: slog.New(slog.NewTextHandler(&logs, nil))}

	runtimeSet, err := toolruntime.BuildRuleSet("", testRuntimeProcFile(t))
	require.NoError(t, err)
	sp.warnIfNoInstrumentationMatched([]*rule.InstRuleSet{runtimeSet})

	assert.Contains(t, logs.String(), "no instrumentation rules matched any dependencies")
}

func TestWarnIfNoInstrumentationMatched_WithLibraryRules(t *testing.T) {
	var logs bytes.Buffer
	sp := &setupPhase{logger: slog.New(slog.NewTextHandler(&logs, nil))}

	runtimeSet, err := toolruntime.BuildRuleSet("", testRuntimeProcFile(t))
	require.NoError(t, err)
	libSet := rule.NewInstRuleSet("example.com/lib")
	libSet.AddFileRule(&rule.InstFileRule{Path: "example.com/lib/hooks", File: "hook.go"})
	sp.warnIfNoInstrumentationMatched([]*rule.InstRuleSet{runtimeSet, libSet})

	assert.NotContains(t, logs.String(), "no instrumentation rules matched any dependencies")
}

// TestRuntimeGLSDigestIsWorkDirIndependent covers builds that run the same
// setup with different --work-dir values over one GOCACHE. The runtime GLS
// source is embedded in otelc and identical in each work dir, and the rules
// digest that feeds otelc's tool ID must not depend on the work dir,
// so builds in different work dirs can reuse each other's cached compiles.
func TestRuntimeGLSDigestIsWorkDirIndependent(t *testing.T) {
	runtimeSrc := t.TempDir()
	procFile := filepath.Join(runtimeSrc, "proc.go")
	require.NoError(t, os.WriteFile(procFile, []byte("package runtime\n"), 0o644))
	deps := []*Dependency{{
		ImportPath: toolruntime.TargetRuntime,
		Sources: []string{
			filepath.Join(runtimeSrc, "runtime2.go"),
			procFile,
		},
	}}

	type result struct {
		source []byte
		digest string
		dir    string
	}
	setupIn := func(workDir string) result {
		t.Helper()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
		sets, err := matchRuntimeGLS(deps)
		require.NoError(t, err)
		require.NotEmpty(t, sets)
		matched, err := json.Marshal(sets)
		require.NoError(t, err)
		require.NotContains(t, string(matched), workDir,
			"matched rules must not contain the temporary work dir")
		require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), matched, 0o644))
		return result{source: toolruntime.RuntimeGLSSource, digest: instrument.RulesDigest(), dir: workDir}
	}

	first := setupIn(t.TempDir())
	second := setupIn(t.TempDir())

	require.NotEqual(t, first.dir, second.dir)
	assert.Equal(t, first.source, second.source,
		"the generated runtime GLS source must be identical in every work dir")
	assert.NotEmpty(t, first.digest)
	assert.Equal(t, first.digest, second.digest,
		"builds in different work dirs must report the same tool ID")
}

// TestRuntimeGLSInjectedHashIsWorkDirIndependent covers the injected package
// hash, the other input of otelc's tool ID: the internal runtime GLS source
// does not depend on the work dir, so builds with different work dirs must
// receive the identical injected hash.
func TestRuntimeGLSInjectedHashIsWorkDirIndependent(t *testing.T) {
	runtimeSrc := t.TempDir()
	procFile := filepath.Join(runtimeSrc, "proc.go")
	require.NoError(t, os.WriteFile(procFile, []byte("package runtime\n"), 0o644))
	deps := []*Dependency{{
		ImportPath: toolruntime.TargetRuntime,
		Sources: []string{
			filepath.Join(runtimeSrc, "runtime2.go"),
			procFile,
		},
	}}
	hashIn := func(workDir string) string {
		t.Helper()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		sets, err := matchRuntimeGLS(deps)
		require.NoError(t, err)
		var loaded []rule.InstRule
		for _, s := range sets {
			loaded = slices.AppendSeq(loaded, s.AllRules())
		}
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), loadedRules: loaded}
		res, err := sp.computeRulesDigest(t.Context(), sets, nil, toolruntime.RuntimeGLSSource)
		require.NoError(t, err)
		return res.injected
	}

	firstHash := hashIn(t.TempDir())
	secondHash := hashIn(t.TempDir())
	assert.Equal(t, firstHash, secondHash, "builds in different work dirs must get the same injected hash")
}
