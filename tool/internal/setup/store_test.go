// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

func TestSetupPhaseStore(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	sp := newTestSetupPhase()

	// An empty rule set resolves no paths and writes an empty JSON array to the
	// matched-rule file.
	err := sp.store(context.Background(), []*rule.InstRuleSet{}, map[string]bool{})
	require.NoError(t, err)

	matchedFile := util.GetMatchedRuleFile()
	assert.Equal(t, filepath.Join(util.GetBuildTempDir(), "matched.json"), matchedFile)

	data, err := os.ReadFile(matchedFile)
	require.NoError(t, err)
	assert.Equal(t, "[]", string(data))
}

func TestSetupPhaseStoreCreateError(t *testing.T) {
	// Point the work dir at a location whose .otelc-build path does not exist,
	// so os.Create fails and store returns a wrapped error.
	workDir := filepath.Join(t.TempDir(), "missing")
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	sp := newTestSetupPhase()
	err := sp.store(context.Background(), []*rule.InstRuleSet{}, map[string]bool{})
	require.Error(t, err)
}

func TestResolveRulePaths(t *testing.T) {
	dir := t.TempDir()

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte("module example.com/test\n\ngo 1.25\n"),
		0o644,
	))

	hooksDir := filepath.Join(dir, "hooks")
	require.NoError(t, os.MkdirAll(hooksDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(hooksDir, "hook.go"),
		[]byte("package hooks\n"),
		0o644,
	))

	rs := &rule.InstRuleSet{
		FuncRules: map[string][]*rule.InstFuncRule{
			"foo": {{
				Path: "example.com/test/hooks",
			}},
		},
		FileRules: []*rule.InstFileRule{{
			Path: "example.com/test/hooks",
		}},
	}

	err := resolveRulePaths(
		t.Context(),
		[]*rule.InstRuleSet{rs},
		map[string]bool{dir: true},
	)
	require.NoError(t, err)

	require.Equal(t, hooksDir, rs.AllFuncRules()[0].ResolvedPath)
	require.Equal(t, hooksDir, rs.FileRules[0].ResolvedPath)
}

func TestResolveRulePaths_Candidates(t *testing.T) {
	dir := t.TempDir()

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte("module example.com/test\n\ngo 1.25\n"),
		0o644,
	))

	hooksDir := filepath.Join(dir, "hooks")
	require.NoError(t, os.MkdirAll(hooksDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(hooksDir, "hook.go"),
		[]byte("package hooks\n"),
		0o644,
	))

	funcRule := &rule.InstFuncRule{Path: "example.com/test/hooks"}
	fileRule := &rule.InstFileRule{Path: "example.com/test/hooks"}
	rs := &rule.InstRuleSet{
		Version: "v0.1.0",
		Candidates: &rule.InstRuleCandidates{
			FuncRules: []*rule.InstFuncRule{funcRule},
			FileRules: []*rule.InstFileRule{fileRule},
		},
	}

	err := resolveRulePaths(
		t.Context(),
		[]*rule.InstRuleSet{rs},
		map[string]bool{dir: true},
	)
	require.NoError(t, err)

	require.Equal(t, hooksDir, rs.Candidates.FuncRules[0].ResolvedPath)
	require.Equal(t, hooksDir, rs.Candidates.FileRules[0].ResolvedPath)
}

func TestResolveRulePaths_MultipleDistinctPaths(t *testing.T) {
	dir := t.TempDir()

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte("module example.com/test\n\ngo 1.25\n"),
		0o644,
	))

	for _, name := range []string{"hooksa", "hooksb"} {
		pkgDir := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(pkgDir, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(pkgDir, "hook.go"),
			[]byte("package "+name+"\n"),
			0o644,
		))
	}

	rs := &rule.InstRuleSet{
		FuncRules: map[string][]*rule.InstFuncRule{
			"foo": {{Path: "example.com/test/hooksa"}},
			"bar": {{Path: "example.com/test/hooksb"}},
		},
	}

	err := resolveRulePaths(
		t.Context(),
		[]*rule.InstRuleSet{rs},
		map[string]bool{dir: true},
	)
	require.NoError(t, err)

	rules := rs.AllFuncRules()
	byPath := map[string]string{}
	for _, r := range rules {
		byPath[r.Path] = r.ResolvedPath
	}
	assert.Equal(t, filepath.Join(dir, "hooksa"), byPath["example.com/test/hooksa"])
	assert.Equal(t, filepath.Join(dir, "hooksb"), byPath["example.com/test/hooksb"])
}

func TestResolveRulePaths_LoadError(t *testing.T) {
	// A module dir that doesn't exist on disk makes packages.Load itself
	// fail (not just fail to find the package), exercising the loadErr
	// branch in resolveRulePaths rather than the per-package one.
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")

	rs := &rule.InstRuleSet{
		FuncRules: map[string][]*rule.InstFuncRule{
			"foo": {{Path: "example.com/test/hooks"}},
		},
	}

	err := resolveRulePaths(
		t.Context(),
		[]*rule.InstRuleSet{rs},
		map[string]bool{missingDir: true},
	)
	require.Error(t, err)
	assert.ErrorContains(t, err, "failed to resolve import path")
}

func TestResolveRulePaths_NotFound(t *testing.T) {
	dir := t.TempDir()

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte("module example.com/test\n\ngo 1.25\n"),
		0o644,
	))

	rs := &rule.InstRuleSet{
		FuncRules: map[string][]*rule.InstFuncRule{
			"foo": {{
				Path: "example.com/test/doesnotexist",
			}},
		},
	}

	err := resolveRulePaths(
		t.Context(),
		[]*rule.InstRuleSet{rs},
		map[string]bool{dir: true},
	)

	require.Error(t, err)
	require.ErrorContains(t, err, "failed to resolve import path")
}

func TestResolveRulePaths_UnresolvedCandidateDoesNotFail(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module example.com/test\n\ngo 1.25\n"), 0o644))

	hooksDir := filepath.Join(dir, "hooks")
	require.NoError(t, os.MkdirAll(hooksDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(hooksDir, "hook.go"),
		[]byte("package hooks\n"), 0o644))

	matchedRule := &rule.InstFuncRule{Path: "example.com/test/hooks"}
	candidateRule := &rule.InstFuncRule{Path: "example.com/test/unavailable"}

	rs := &rule.InstRuleSet{
		FuncRules: map[string][]*rule.InstFuncRule{
			"foo": {matchedRule},
		},
		Candidates: &rule.InstRuleCandidates{
			FuncRules: []*rule.InstFuncRule{candidateRule},
		},
	}

	err := resolveRulePaths(t.Context(), []*rule.InstRuleSet{rs}, map[string]bool{dir: true})

	require.NoError(t, err)
	assert.Equal(t, hooksDir, matchedRule.ResolvedPath)
	assert.Empty(t, candidateRule.ResolvedPath)
}

func TestResolveRulePaths_CandidateDoesNotModifyGoMod(t *testing.T) {
	dir := t.TempDir()
	goMod := filepath.Join(dir, "go.mod")
	original := []byte("module example.com/test\n\ngo 1.25\n\nreplace example.com/hook => ./hook\n")
	require.NoError(t, os.WriteFile(goMod, original, 0o644))

	hookDir := filepath.Join(dir, "hook")
	require.NoError(t, os.MkdirAll(hookDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(hookDir, "go.mod"),
		[]byte("module example.com/hook\n\ngo 1.25\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(hookDir, "hook.go"),
		[]byte("package hook\n"),
		0o644,
	))

	t.Setenv("GOFLAGS", "-mod=mod")

	candidate := &rule.InstFuncRule{Path: "example.com/hook"}
	rs := &rule.InstRuleSet{
		Candidates: &rule.InstRuleCandidates{
			FuncRules: []*rule.InstFuncRule{candidate},
		},
	}

	require.NoError(t, resolveRulePaths(
		t.Context(),
		[]*rule.InstRuleSet{rs},
		map[string]bool{dir: true},
	))

	updated, err := os.ReadFile(goMod)
	require.NoError(t, err)
	assert.Equal(t, original, updated)
}
