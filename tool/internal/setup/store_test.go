// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	gobuild "go/build"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"go.opentelemetry.io/otelc/tool/internal/buildserver"
	"go.opentelemetry.io/otelc/tool/internal/compileindex"
	"go.opentelemetry.io/otelc/tool/internal/configuration"
	"go.opentelemetry.io/otelc/tool/internal/instrument"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	toolruntime "go.opentelemetry.io/otelc/tool/internal/runtime"
	"go.opentelemetry.io/otelc/tool/util"
)

func TestSetupPhaseStore(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	require.NoError(t, os.WriteFile(util.GetRulesDigestFile(), []byte("stale-digest"), 0o644))
	require.NoError(t, os.WriteFile(util.GetInjectedHashFile(), []byte("stale-injected"), 0o644))

	sp := newTestSetupPhase()

	// An empty rule set resolves no paths and writes an empty JSON array to the
	// matched-rule file.
	err := sp.store([]*rule.InstRuleSet{})
	require.NoError(t, err)

	assert.NoFileExists(t, util.GetRulesDigestFile())
	assert.NoFileExists(t, util.GetInjectedHashFile())

	matchedFile := util.GetMatchedRuleFile()
	assert.Equal(t, filepath.Join(util.GetBuildTempDir(), "matched.json"), matchedFile)

	data, err := os.ReadFile(matchedFile)
	require.NoError(t, err)
	assert.Equal(t, "[]", string(data))
	assert.True(t, compileindex.Excludes("example.com/unmatched"))
}

func TestSetupPhaseStoreApplicationSnapshotAndClearsStaleSnapshot(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	sp := newTestSetupPhase()
	sp.validatedApplicationConfig.Snapshot = []byte(`{"version":1,"values":{"go.sample.enabled":true}}`)
	require.NoError(t, sp.store([]*rule.InstRuleSet{}))

	stored, err := os.ReadFile(util.GetApplicationConfigurationFile())
	require.NoError(t, err)
	assert.Equal(t, sp.validatedApplicationConfig.Snapshot, stored)
	state, err := os.ReadFile(util.GetApplicationConfigurationStateFile())
	require.NoError(t, err)
	present, err := configuration.VerifyApplicationSnapshotState(state, stored)
	require.NoError(t, err)
	assert.True(t, present)
	info, err := os.Stat(util.GetApplicationConfigurationFile())
	require.NoError(t, err)
	if !util.IsWindows() {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	sp.validatedApplicationConfig.Snapshot = nil
	require.NoError(t, sp.store([]*rule.InstRuleSet{}))
	assert.NoFileExists(t, util.GetApplicationConfigurationFile())
	state, err = os.ReadFile(util.GetApplicationConfigurationStateFile())
	require.NoError(t, err)
	present, err = configuration.VerifyApplicationSnapshotState(state, nil)
	require.NoError(t, err)
	assert.False(t, present)
}

func TestSetupPhaseStoreRejectsInvalidApplicationSnapshot(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	sp := newTestSetupPhase()
	sp.validatedApplicationConfig.Snapshot = []byte("not JSON")
	require.ErrorContains(t, sp.store([]*rule.InstRuleSet{}), "decode application configuration snapshot")
}

func TestStoreApplicationConfigurationWriteErrors(t *testing.T) {
	newStore := func(t *testing.T) *setupPhase {
		t.Helper()
		t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
		require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
		return newTestSetupPhase()
	}

	t.Run("stale snapshot cannot be removed", func(t *testing.T) {
		sp := newStore(t)
		stalePath := util.GetApplicationConfigurationFile()
		require.NoError(t, os.Mkdir(stalePath, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(stalePath, "keep"), nil, 0o600))

		err := sp.storeApplicationConfiguration()

		require.ErrorContains(t, err, "removing stale application configuration snapshot")
		assert.FileExists(t, filepath.Join(stalePath, "keep"))
		assert.NoFileExists(t, util.GetApplicationConfigurationStateFile())
	})

	t.Run("snapshot cannot be written", func(t *testing.T) {
		sp := newStore(t)
		sp.validatedApplicationConfig.Snapshot = []byte(`{"version":1,"values":{"go.sample.enabled":true}}`)
		snapshotPath := util.GetApplicationConfigurationFile()
		require.NoError(t, os.Mkdir(snapshotPath, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(snapshotPath, "keep"), nil, 0o600))

		err := sp.storeApplicationConfiguration()

		require.ErrorContains(t, err, "writing application configuration snapshot")
		assert.FileExists(t, filepath.Join(snapshotPath, "keep"))
		assert.NoFileExists(t, util.GetApplicationConfigurationStateFile())
	})

	t.Run("state cannot be written after snapshot", func(t *testing.T) {
		sp := newStore(t)
		sp.validatedApplicationConfig.Snapshot = []byte(`{"version":1,"values":{"go.sample.enabled":true}}`)
		statePath := util.GetApplicationConfigurationStateFile()
		require.NoError(t, os.Mkdir(statePath, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(statePath, "keep"), nil, 0o600))

		err := sp.storeApplicationConfiguration()

		require.ErrorContains(t, err, "writing application configuration snapshot state")
		stored, readErr := os.ReadFile(util.GetApplicationConfigurationFile())
		require.NoError(t, readErr)
		assert.Equal(t, sp.validatedApplicationConfig.Snapshot, stored)
		assert.FileExists(t, filepath.Join(statePath, "keep"))
	})
}

func TestSetupPhaseStoreIndexErrorIsNonfatal(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetInvocationTemp("compile_index.json"), 0o755))
	sp := newTestSetupPhase()
	require.NoError(t, sp.store([]*rule.InstRuleSet{}))
	assert.False(t, compileindex.Excludes("example.com/unmatched"))
	data, err := os.ReadFile(util.GetMatchedRuleFile())
	require.NoError(t, err)
	assert.JSONEq(t, "[]", string(data))
}

func TestSetupPhaseStoreCreateError(t *testing.T) {
	// Point the work dir at a location whose .otelc-build path does not exist,
	// so os.Create fails and store returns a wrapped error.
	workDir := filepath.Join(t.TempDir(), "missing")
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	sp := newTestSetupPhase()
	err := sp.store([]*rule.InstRuleSet{})
	require.Error(t, err)
}

func TestSetupPhaseStore_AllowsIgnoredCallFiles(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	other := rule.NewInstRuleSet("example.com/other")
	other.AddIgnoredCallFile(fakeSrcFile("other.go"))

	sp := newTestSetupPhase()
	err := sp.store([]*rule.InstRuleSet{other})
	require.NoError(t, err)
	assert.False(t, compileindex.Excludes("example.com/other"))
	assert.True(t, compileindex.Excludes("example.com/unmatched"))
}

func TestSetupPhaseStorePGOProfile(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	sp := newTestSetupPhase()
	for _, tt := range []struct{ pgo, want string }{
		{pgo: "profile.pgo", want: "profile.pgo"},
		// A later setup without a profile clears the one recorded before.
		{pgo: "off", want: ""},
	} {
		sp.pgo = tt.pgo
		require.NoError(t, sp.store([]*rule.InstRuleSet{}))
		data, err := os.ReadFile(util.GetPGOProfileFile())
		require.NoError(t, err)
		assert.Equal(t, tt.want, string(data))
	}
}

func TestSetupPhaseStorePGOProfileAmbiguous(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	sp := newTestSetupPhase()
	sp.pgo = "auto"
	for range 2 {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "default.pgo"), nil, 0o644))
		sp.buildPackages = append(sp.buildPackages, &packages.Package{
			Name:    "main",
			GoFiles: []string{filepath.Join(dir, "main.go")},
		})
	}

	require.NoError(t, sp.store([]*rule.InstRuleSet{}))
	data, err := os.ReadFile(util.GetPGOProfileFile())
	require.NoError(t, err)
	assert.Empty(t, string(data))
}

func TestSetupPhaseStorePGOProfileMixedMainPackages(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	sp := newTestSetupPhase()
	sp.pgo = "auto"

	withProfile := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(withProfile, "default.pgo"), nil, 0o644))
	withoutProfile := t.TempDir()

	sp.buildPackages = []*packages.Package{
		{Name: "main", GoFiles: []string{filepath.Join(withProfile, "main.go")}},
		{Name: "main", GoFiles: []string{filepath.Join(withoutProfile, "main.go")}},
	}

	require.NoError(t, sp.store([]*rule.InstRuleSet{}))
	data, err := os.ReadFile(util.GetPGOProfileFile())
	require.NoError(t, err)
	assert.Empty(t, string(data))
}

func TestSetupPhaseStorePGOProfileWriteError(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetPGOProfileFile(), 0o755))
	err := newTestSetupPhase().store([]*rule.InstRuleSet{})
	require.ErrorContains(t, err, "failed to write PGO profile")
}

func TestSetupPhaseStoreResolvedNamesWriteError(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetImportNamesFile(), 0o755))
	sp := newTestSetupPhase()
	sp.resolvedNames = map[string]string{"example.com/a": "a"}

	err := sp.store([]*rule.InstRuleSet{})
	require.ErrorContains(t, err, "failed to write import names")
}

func TestStoreResolvedNames_WriteError(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	require.NoError(t, os.MkdirAll(util.GetImportNamesFile(), 0o755))

	sp := newTestSetupPhase()
	sp.resolvedNames = map[string]string{"example.com/a": "a"}

	_, err := sp.storeResolvedNames()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to write import names")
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
		[]string{dir},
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
		[]string{dir},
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
		[]string{dir},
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
		[]string{missingDir},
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
		[]string{dir},
	)

	require.Error(t, err)
	require.ErrorContains(t, err, "failed to resolve import path")
}

func TestResolveRulePaths_DuplicateAndUnsortedModuleDirs(t *testing.T) {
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
	}

	callerDirs := []string{dir, dir}
	callerOrig := append([]string(nil), callerDirs...)

	err := resolveRulePaths(
		t.Context(),
		[]*rule.InstRuleSet{rs},
		callerDirs,
	)
	require.NoError(t, err)
	require.Equal(t, hooksDir, rs.AllFuncRules()[0].ResolvedPath)
	assert.Equal(t, callerOrig, callerDirs, "caller slice must not be mutated")
}

func TestSetupPhaseInjectedHash(t *testing.T) {
	modDir := t.TempDir()
	writeFile := func(name, content string) {
		t.Helper()
		path := filepath.Join(modDir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	writeFile("go.mod", "module example.com/m\n\ngo 1.25.0\n")
	writeFile("extra/extra.go",
		"package extra\n\nimport \"example.com/m/extra2\"\n\nfunc Marker() string { return extra2.Tag }\n")
	writeFile("extra2/extra2.go", "package extra2\n\nconst Tag = \"v1\"\n")
	writeFile("hooks/added.go", "//go:build ignore\n\npackage hooks\n")
	t.Chdir(modDir)

	callRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Imports: map[string]string{"extra": "example.com/m/extra"}},
	}
	fileRule := &rule.InstFileRule{File: "added.go", ResolvedPath: filepath.Join(modDir, "hooks")}
	matchedSet := rule.NewInstRuleSet("example.com/m/target")
	matchedSet.AddCallRule(fakeSrcFile("target.go"), callRule)
	matchedSet.AddFileRule(fileRule)
	matched := []*rule.InstRuleSet{matchedSet}

	sp := newTestSetupPhaseWithRules(callRule, fileRule)
	hash := func() string {
		t.Helper()
		h, err := sp.injectedHashForLoadedRules(t.Context(), matched, []string{modDir})
		require.NoError(t, err)
		return h
	}

	first := hash()
	assert.Equal(t, first, hash(), "an unchanged build must keep its hash")

	// extra2 is only a dependency of the package the rule imports.
	writeFile("extra2/extra2.go", "package extra2\n\nconst Tag = \"v2\"\n")
	second := hash()
	assert.NotEqual(t, first, second)

	writeFile("hooks/added.go", "//go:build ignore\n\npackage hooks\n\nvar _ = 1\n")
	third := hash()
	assert.NotEqual(t, second, third)

	writeFile("go.mod", "module example.com/m\n\ngo 1.24.0\n")
	assert.NotEqual(t, third, hash(), "a change of the go directive alone must change the hash")

	require.NoError(t, os.Remove(filepath.Join(modDir, "hooks", "added.go")))
	_, err := sp.injectedHashForLoadedRules(t.Context(), matched, []string{modDir})
	require.ErrorContains(t, err, "added.go", "a missing add_file source must fail the hash")
}

func TestSetupPhaseInjectedHashFuncRulePath(t *testing.T) {
	modDir := t.TempDir()
	writeFile := func(name, content string) {
		t.Helper()
		path := filepath.Join(modDir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	writeFile("go.mod", "module example.com/m\n\ngo 1.25.0\n")
	writeFile("hooks/hook.go",
		"package hooks\n\nimport \"example.com/m/helper\"\n\nfunc Before() string { return helper.Tag }\n")
	writeFile("hooks/ignored.go", "//go:build otelc_hash_probe\n\npackage hooks\n\nfunc IgnoredBefore() {}\n")
	writeFile("hooks/default.go", "//go:build !otelc_hash_probe\n\npackage hooks\n\nconst defaultMode = true\n")
	writeFile("helper/helper.go", "package helper\n\nconst Tag = \"v1\"\n")
	t.Chdir(modDir)

	sp := newTestSetupPhase()
	sp.loadedRules = []rule.InstRule{
		&rule.InstFuncRule{
			Func:   "Work",
			Before: "Before",
			Path:   "example.com/m/hooks",
		},
		&rule.InstFuncRule{
			Func:   "InternalWork",
			Before: "InternalBefore",
			Path:   util.InternalPath,
		},
	}
	hash := func() string {
		t.Helper()
		h, err := sp.injectedHashForLoadedRules(t.Context(), nil, nil)
		require.NoError(t, err)
		return h
	}

	first := hash()
	writeFile(
		"hooks/hook.go",
		"package hooks\n\nimport \"example.com/m/helper\"\n\nfunc Before() string { return helper.Tag + \"-edited\" }\n",
	)
	second := hash()
	assert.NotEqual(t, first, second, "editing a func_rule hook package must change the injected hash")

	writeFile("helper/helper.go", "package helper\n\nconst Tag = \"v2\"\n")
	third := hash()
	assert.NotEqual(t, second, third, "editing a dependency of a func_rule hook package must change the injected hash")

	writeFile("hooks/ignored.go", "//go:build otelc_hash_probe\n\npackage hooks\n\nfunc IgnoredBefore(_ any) {}\n")
	assert.NotEqual(t, third, hash(), "editing an excluded hook file must change the hash")

	untagged := hash()
	sp.buildFlags = []string{"-tags=otelc_hash_probe"}
	assert.NotEqual(t, untagged, hash(), "selecting a previously ignored file must change the injected hash")
}

func TestComputeRulesDigestFileLinks(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	write := func(name, content string) {
		t.Helper()
		mustWriteFile(t, filepath.Join(dir, name), content)
	}
	write("go.mod", "module example.com/m\n\ngo 1.25.0\n")
	write("rules/bridge.go", "//go:build ignore\n\npackage rules\n")
	write("helper/helper.go", "package helper\nconst Tag = 1\n")
	const hook = "package hooks\nimport \"example.com/m/helper\"\nconst Tag = helper.Tag\n"
	write("hooks/hook.go", hook)
	const excluded = "//go:build otelc_hash_probe\n\npackage hooks\n"
	write("hooks/ignored.go", excluded)

	fr := &rule.InstFileRule{
		Path: "example.com/m/rules", File: "bridge.go", ResolvedPath: filepath.Join(dir, "rules"),
		Links: []string{"example.com/m/hooks"},
	}
	matched := []*rule.InstRuleSet{newTestRuleSet("example.com/m", nil, []*rule.InstFileRule{fr})}
	info := collectMatchedRuleInfo(matched)
	assert.True(t, info.imports["example.com/m/hooks"])
	assert.False(t, info.imports[fr.Path])

	sp := newTestSetupPhase()
	sp.loadedRules = []rule.InstRule{fr}
	compute := func() rulesDigestResult {
		t.Helper()
		result, err := sp.computeRulesDigest(t.Context(), matched, []string{dir}, nil)
		require.NoError(t, err)
		return result
	}
	before := compute()
	for _, change := range []struct{ file, content string }{
		{"hooks/hook.go", hook + "const Extra = true\n"},
		{"helper/helper.go", "package helper\nconst Tag = 2\n"},
		{"hooks/ignored.go", excluded + "const Ignored = true\n"},
	} {
		write(change.file, change.content)
		after := compute()
		assert.NotEqual(t, before.injected, after.injected, change.file)
		assert.NotEqual(t, before.digest, after.digest, change.file)
		before = after
	}
}

// TestStoreInjectedHashSkipsUnloadableImports covers rule imports that do not
// load from the main module: a package that does not exist, a package that
// imports one that does not exist, and a package of a module that is in the
// module graph but not in go.mod, which makes go list fail the whole load.
// None can reach a compile, so the hash leaves them out instead of failing the
// build.
func TestStoreInjectedHashSkipsUnloadableImports(t *testing.T) {
	root := t.TempDir()
	writeFile := func(name, content string) {
		t.Helper()
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	// example.com/b is in the module graph through example.com/a only.
	writeFile("b/go.mod", "module example.com/b\n\ngo 1.25.0\n")
	writeFile("b/bp/bp.go", "package bp\n")
	writeFile("a/go.mod", "module example.com/a\n\ngo 1.25.0\n\nrequire example.com/b v0.0.0\n")
	writeFile("a/a.go", "package a\n")
	writeFile("m/go.mod", "module example.com/m\n\ngo 1.25.0\n\nrequire example.com/a v0.0.0\n\n"+
		"replace example.com/a => ../a\n\nreplace example.com/b => ../b\n")
	writeFile("m/m.go", "package m\n\nimport _ \"example.com/a\"\n")
	writeFile("m/extra/extra.go", "package extra\n\nconst Tag = \"v1\"\n")
	writeFile("m/uses/uses.go", "package uses\n\nimport _ \"example.com/m/gone\"\n")
	t.Chdir(filepath.Join(root, "m"))
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	require.NoError(t, os.MkdirAll(filepath.Join(workDir, util.BuildTempDir), 0o755))

	sp := newTestSetupPhaseWithRules(&rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Imports: map[string]string{
			"extra":   "example.com/m/extra",
			"missing": "example.com/m/missing",
			"uses":    "example.com/m/uses",
			"bp":      "example.com/b/bp",
		}},
	})
	modDir := filepath.Join(root, "m")
	res, err := sp.computeRulesDigest(t.Context(), nil, []string{modDir}, toolruntime.RuntimeGLSSource)
	require.NoError(t, err)
	require.NoError(t, sp.writeRulesDigest(res))
	stored, err := os.ReadFile(util.GetInjectedHashFile())
	require.NoError(t, err)
	first := string(stored)

	hash := func() string {
		t.Helper()
		h, hashErr := sp.injectedHashForLoadedRules(t.Context(), nil, []string{modDir})
		require.NoError(t, hashErr)
		return h
	}
	assert.Equal(t, first, hash(), "an unchanged build must keep its hash")

	writeFile("m/extra/extra.go", "package extra\n\nconst Tag = \"v2\"\n")
	second := hash()
	assert.NotEqual(t, first, second, "the imports that load must still be hashed")

	writeFile("m/missing/missing.go", "package missing\n")
	third := hash()
	assert.NotEqual(t, second, third, "an import that starts to load must change the hash")

	writeFile("m/gone/gone.go", "package gone\n")
	assert.NotEqual(t, third, hash(), "an import whose dependency starts to load must change the hash")
}

func TestInjectedHashIncludesApplicationConfigurationIdentity(t *testing.T) {
	sp := newTestSetupPhase()

	first, err := sp.injectedHashForLoadedRules(t.Context(), nil, nil)
	require.NoError(t, err)

	sp.validatedApplicationConfig.Identity = []byte(`{"values":{"go.sample.enabled":true}}`)
	second, err := sp.injectedHashForLoadedRules(t.Context(), nil, nil)
	require.NoError(t, err)
	assert.NotEqual(t, first, second)

	sp.validatedApplicationConfig.Identity = []byte(`{"values":{"go.sample.enabled":false}}`)
	third, err := sp.injectedHashForLoadedRules(t.Context(), nil, nil)
	require.NoError(t, err)
	assert.NotEqual(t, second, third)

	before, err := sp.computeRulesDigest(t.Context(), nil, nil, toolruntime.RuntimeGLSSource)
	require.NoError(t, err)
	sp.validatedApplicationConfig.Snapshot = []byte(`{"version":1,"values":{"go.sample.enabled":false}}`)
	after, err := sp.computeRulesDigest(t.Context(), nil, nil, toolruntime.RuntimeGLSSource)
	require.NoError(t, err)
	assert.NotEqual(t, before.injected, after.injected)
	assert.NotEqual(t, before.digest, after.digest)
}

// TestLoadInjectedPackagesReturnsOtherErrors covers a load that fails for a
// reason other than a package that does not load: the error is returned.
func TestLoadInjectedPackagesReturnsOtherErrors(t *testing.T) {
	sp := newTestSetupPhase()
	sp.buildFlags = []string{"-C", filepath.Join(t.TempDir(), "missing")}

	_, _, err := sp.loadInjectedPackages(t.Context(), []string{"example.com/a", "example.com/b"}, sp.buildFlags, false)
	require.Error(t, err)
}

func TestIsLoadFailureChecksKind(t *testing.T) {
	msg := "no Go files in /tmp/p"
	assert.True(t, isLoadFailure(packages.Error{Msg: msg, Kind: packages.ListError}))
	assert.True(t, isLoadFailure(packages.Error{Msg: msg, Kind: packages.UnknownError}))
	assert.False(t, isLoadFailure(packages.Error{Msg: msg, Kind: packages.ParseError}))
	assert.False(t, isLoadFailure(packages.Error{Msg: msg, Kind: packages.TypeError}))
	assert.False(t, isLoadFailure(packages.Error{Msg: "expected 'IDENT', found 'EOF'", Kind: packages.ListError}))
}

func TestInjectedHashFailsOnBrokenImport(t *testing.T) {
	modDir := t.TempDir()
	goMod := []byte("module example.com/m\n\ngo 1.25.0\n")
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "go.mod"), goMod, 0o644))
	brokenDir := filepath.Join(modDir, "broken")
	require.NoError(t, os.MkdirAll(brokenDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(brokenDir, "broken.go"), []byte("package\n"), 0o644))
	t.Chdir(modDir)

	brokenRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Imports: map[string]string{"broken": "example.com/m/broken"}},
	}
	sp := newTestSetupPhaseWithRules(brokenRule)
	matchedSet := rule.NewInstRuleSet("example.com/m/target")
	matchedSet.AddCallRule(fakeSrcFile("target.go"), brokenRule)

	_, err := sp.injectedHashForLoadedRules(t.Context(), []*rule.InstRuleSet{matchedSet}, []string{modDir})
	require.ErrorContains(t, err, "example.com/m/broken",
		"an import that exists but does not parse must fail the hash")

	unmatchedHash, err := sp.injectedHashForLoadedRules(t.Context(), nil, []string{modDir})
	require.NoError(t, err, "an unmatched broken import must not fail setup")
	assert.Regexp(t, `^[0-9a-f]{16}$`, unmatchedHash)
}

func TestHashPackagesInvocationIndependent(t *testing.T) {
	goroot := t.TempDir()
	hashIn := func(directory, name, content string) string {
		t.Helper()
		t.Setenv(util.EnvOtelcInvocationDir, directory)
		file := filepath.Join(directory, "pkg", "hooks", name)
		mustWriteFile(t, file, content)
		pkg := &packages.Package{
			PkgPath: "example.com/hooks",
			Module:  &packages.Module{Path: "example.com/hooks", GoVersion: "1.26"},
			GoFiles: []string{file},
		}
		var result strings.Builder
		require.NoError(t, hashPackages(&result, goroot, []*packages.Package{pkg}, nil))
		return result.String()
	}
	first := hashIn(t.TempDir(), "hook.go", "package hooks\n")
	assert.Equal(t, first, hashIn(t.TempDir(), "hook.go", "package hooks\n"))
	assert.NotEqual(t, first, hashIn(t.TempDir(), "hook.go", "package hooks\nconst Version = 2\n"))
	assert.NotEqual(t, first, hashIn(t.TempDir(), "other.go", "package hooks\n"))
}

func TestHashPackages(t *testing.T) {
	goroot := t.TempDir()
	hashOf := func(pkgs ...*packages.Package) string {
		t.Helper()
		var b strings.Builder
		require.NoError(t, hashPackages(&b, goroot, pkgs, nil))
		return b.String()
	}

	// A versioned module in the module cache is identified by its version, so its files are not read.
	modCache := t.TempDir()
	versioned := &packages.Package{
		PkgPath: "example.com/v/p",
		Module:  &packages.Module{Path: "example.com/v", Version: "v1.2.3", Dir: modCache},
		GoFiles: []string{filepath.Join(modCache, "missing.go")},
	}
	assert.Equal(t, "example.com/v/p example.com/v@v1.2.3\n", hashOf(versioned))

	replaced := &packages.Package{
		PkgPath: "example.com/v/p",
		Module: &packages.Module{
			Path: "example.com/v", Version: "v1.2.3",
			Replace: &packages.Module{Path: "example.com/fork", Version: "v1.2.4", Dir: modCache},
		},
	}
	assert.Equal(t, "example.com/v/p example.com/fork@v1.2.4\n", hashOf(replaced))

	// Under -mod=vendor the version comes from vendor/modules.txt but Dir is empty,
	// and the vendored files can change without a version bump.
	vendorFile := filepath.Join(t.TempDir(), "vendor", "example.com", "v", "p", "p.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(vendorFile), 0o755))
	require.NoError(t, os.WriteFile(vendorFile, []byte("package p\n"), 0o644))
	vendored := &packages.Package{
		PkgPath: "example.com/v/p",
		Module:  &packages.Module{Path: "example.com/v", Version: "v1.2.3"},
		GoFiles: []string{vendorFile},
	}
	vendoredBefore := hashOf(vendored)
	assert.Contains(t, vendoredBefore, vendorFile)
	require.NoError(t, os.WriteFile(vendorFile, []byte("package p\n\nconst X = 1\n"), 0o644))
	assert.NotEqual(t, vendoredBefore, hashOf(vendored))

	// The standard library is covered by the toolchain version, so its files are not read.
	std := &packages.Package{PkgPath: "fmt", GoFiles: []string{filepath.Join(goroot, "src", "fmt", "missing.go")}}
	assert.Empty(t, hashOf(std))

	// A package with no module outside GOROOT, as from GOPATH, is hashed by content.
	gopathFile := filepath.Join(t.TempDir(), "src", "fmtx", "fmtx.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(gopathFile), 0o755))
	require.NoError(t, os.WriteFile(gopathFile, []byte("package fmtx\n"), 0o644))
	gopath := &packages.Package{PkgPath: "fmtx", GoFiles: []string{gopathFile}}
	gopathBefore := hashOf(gopath)
	assert.Contains(t, gopathBefore, gopathFile)
	assert.Equal(t, gopathBefore, hashOf(std, gopath), "the standard library must stay skipped beside it")
	require.NoError(t, os.WriteFile(gopathFile, []byte("package fmtx\n\nconst X = 1\n"), 0o644))
	assert.NotEqual(t, gopathBefore, hashOf(gopath))

	// A GOROOT that is only a prefix of the directory name does not make a package standard.
	lookalike := filepath.Join(goroot+"x", "src", "fmt", "print.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(lookalike), 0o755))
	require.NoError(t, os.WriteFile(lookalike, []byte("package fmt\n"), 0o644))
	t.Cleanup(func() { _ = os.RemoveAll(goroot + "x") })
	assert.Contains(t, hashOf(&packages.Package{PkgPath: "fmt", GoFiles: []string{lookalike}}), lookalike)

	// A local replace has no version, so its file content is what counts.
	file := filepath.Join(t.TempDir(), "local.go")
	require.NoError(t, os.WriteFile(file, []byte("package local\n"), 0o644))
	local := &packages.Package{
		PkgPath: "example.com/local",
		Module: &packages.Module{
			Path: "example.com/local", Version: "v0.0.0",
			Replace: &packages.Module{Path: filepath.Dir(file)},
		},
		GoFiles: []string{file},
	}
	before := hashOf(local)
	require.NoError(t, os.WriteFile(file, []byte("package local\n\nconst X = 1\n"), 0o644))
	assert.NotEqual(t, before, hashOf(local))

	// The go directive of a local module can change behavior with the same files.
	before = hashOf(local)
	local.Module.Replace.GoVersion = "1.21"
	assert.NotEqual(t, before, hashOf(local))

	// A dependency that failed to load may be missing files, so it fails the hash.
	broken := &packages.Package{PkgPath: "example.com/broken", Errors: []packages.Error{{Msg: "no Go files"}}}
	withBroken := &packages.Package{
		PkgPath: "example.com/top",
		Imports: map[string]*packages.Package{"example.com/broken": broken},
	}
	require.ErrorContains(
		t,
		hashPackages(io.Discard, goroot, []*packages.Package{withBroken}, nil),
		"example.com/broken",
	)

	// A file hashed by content must be readable.
	gone := &packages.Package{PkgPath: "example.com/gone", GoFiles: []string{filepath.Join(t.TempDir(), "gone.go")}}
	require.ErrorContains(t, hashPackages(io.Discard, goroot, []*packages.Package{gone}, nil), "gone.go")
}

func TestStoreRulesDigest_TargetIndependent(t *testing.T) {
	modDir := t.TempDir()
	mustWriteFile(t, filepath.Join(modDir, "go.mod"), "module example.com/app\n\ngo 1.25.0\n")
	mustWriteFile(t, filepath.Join(modDir, "depa", "depa.go"), "package depa\n\nfunc Foo() {}\n")
	mustWriteFile(t, filepath.Join(modDir, "depb", "depb.go"), "package depb\n\nfunc Bar() {}\n")
	mustWriteFile(t, filepath.Join(modDir, "extra", "extra.go"), "package extra\n\nconst Tag = \"v1\"\n")
	mustWriteFile(t, filepath.Join(modDir, "hooks", "hooks.go"), "package hooks\n\nfunc Before() {}\n")
	mustWriteFile(t, filepath.Join(modDir, "hooks", "added.go"),
		"//go:build ignore\n\npackage hooks\n\nimport _ \"example.com/app/extra\"\n")

	ruleFile := filepath.Join(modDir, "rules.yaml")
	mustWriteFile(t, ruleFile, `depaRule:
  target: example.com/app/depa
  func: Foo
  before: Before
  path: example.com/app/hooks
  imports:
    extra: example.com/app/extra
depbFileRule:
  target: example.com/app/depb
  file: added.go
  path: example.com/app/hooks
`)
	t.Chdir(modDir)
	t.Setenv("GOFLAGS", "")
	t.Setenv(util.EnvOtelcBuildFlags, "")

	runTarget := func(dep *Dependency) (string, []byte) {
		t.Helper()
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

		sp := newTestSetupPhase()
		sp.ruleConfig = ruleFile
		matched, err := sp.matchAllDeps(t.Context(), []*Dependency{dep}, []string{modDir}, nil)
		require.NoError(t, err)
		require.NotEmpty(t, sp.loadedRules)
		require.NoError(t, sp.store(matched))
		res, err := sp.computeRulesDigest(t.Context(), matched, []string{modDir}, toolruntime.RuntimeGLSSource)
		require.NoError(t, err)
		require.NoError(t, sp.writeRulesDigest(res))

		matchedBytes, err := os.ReadFile(util.GetMatchedRuleFile())
		require.NoError(t, err)
		storedDigest, err := os.ReadFile(util.GetRulesDigestFile())
		require.NoError(t, err)
		assert.Regexp(t, `^[0-9a-f]{16} [0-9a-f]{16}$`, string(storedDigest))
		fields := strings.Fields(string(storedDigest))
		assert.Equal(t, fields[0], instrument.RulesDigest())
		return instrument.RulesDigest(), matchedBytes
	}

	digestA, matchedA := runTarget(&Dependency{
		ImportPath: "example.com/app/depa",
		Sources:    []string{filepath.Join(modDir, "depa", "depa.go")},
	})
	digestB, matchedB := runTarget(&Dependency{
		ImportPath: "example.com/app/depb",
		Sources:    []string{filepath.Join(modDir, "depb", "depb.go")},
	})

	assert.NotEqual(t, string(matchedA), string(matchedB), "targets must match different rule sets")
	assert.Equal(t, digestA, digestB, "different targets with identical loaded rules must share RulesDigest")
}

func TestComputeRulesDigest_Sensitivity(t *testing.T) {
	modDir := t.TempDir()
	mustWriteFile(t, filepath.Join(modDir, "go.mod"), "module example.com/app\n\ngo 1.25.0\n")
	mustWriteFile(t, filepath.Join(modDir, "extra", "extra.go"), "package extra\n\nconst Tag = \"v1\"\n")
	mustWriteFile(t, filepath.Join(modDir, "hooks", "hooks.go"), "package hooks\n")
	mustWriteFile(t, filepath.Join(modDir, "hooks", "added.go"), "//go:build ignore\n\npackage hooks\n")
	t.Chdir(modDir)
	t.Setenv("GOFLAGS", "")
	t.Setenv(util.EnvOtelcBuildFlags, "")

	callRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "callRule",
			Target:  rule.NewTarget("example.com/app/depa"),
			Imports: map[string]string{"extra": "example.com/app/extra"},
		},
		FunctionCall: "Foo",
	}
	fileRule := &rule.InstFileRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "fileRule",
			Target: rule.NewTarget("example.com/app/depb"),
		},
		File: "added.go",
		Path: "example.com/app/hooks",
	}

	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "funcRule",
			Target: rule.NewTarget("example.com/app/depa"),
		},
		Func:   "Foo",
		Before: "Before",
		Path:   "example.com/app/hooks",
	}

	compute := func(sp *setupPhase, matched []*rule.InstRuleSet, gls []byte) string {
		t.Helper()
		res, err := sp.computeRulesDigest(t.Context(), matched, []string{modDir}, gls)
		require.NoError(t, err)
		assert.Regexp(t, `^[0-9a-f]{16}$`, res.digest)
		return res.digest
	}

	baseSP := newTestSetupPhase()
	baseSP.loadedRules = []rule.InstRule{callRule, fileRule, funcRule}
	baseSP.rootModulePaths = []string{"example.com/app"}
	base := compute(baseSP, nil, []byte("gls-v1"))

	rawA := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "rawA", Target: rule.NewTarget("example.com/app/depa")},
		Func:         "Foo",
		Raw:          "x := 1; _ = x",
	}
	rawB := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "rawB", Target: rule.NewTarget("example.com/app/depa")},
		Func:         "Foo",
		Raw:          "y := 2; _ = y",
	}
	orderFirstSecond := newTestSetupPhaseWithRules(rawA, rawB)
	orderSecondFirst := newTestSetupPhaseWithRules(rawB, rawA)
	assert.NotEqual(
		t,
		compute(orderFirstSecond, nil, []byte("gls-v1")),
		compute(orderSecondFirst, nil, []byte("gls-v1")),
		"reversing equal-order InstRawRule rules must change computeRulesDigest",
	)

	// rootModulePaths does not affect digest when no loaded rule uses $root.
	diffRootSP := newTestSetupPhase()
	diffRootSP.loadedRules = []rule.InstRule{callRule, fileRule, funcRule}
	diffRootSP.rootModulePaths = []string{"example.com/other"}
	assert.Equal(t, base, compute(diffRootSP, nil, []byte("gls-v1")))

	// Changing a loaded rule changes the digest.
	modifiedRule := *callRule
	modifiedRule.FunctionCall = "Bar"
	diffRuleSP := newTestSetupPhase()
	diffRuleSP.loadedRules = []rule.InstRule{&modifiedRule, fileRule, funcRule}
	assert.NotEqual(t, base, compute(diffRuleSP, nil, []byte("gls-v1")))

	// Changing build tags changes the digest.
	taggedSP := newTestSetupPhase()
	taggedSP.loadedRules = []rule.InstRule{callRule, fileRule, funcRule}
	taggedSP.buildFlags = []string{"-tags=enterprise"}
	assert.NotEqual(t, base, compute(taggedSP, nil, []byte("gls-v1")))

	// Changing RuntimeGLSSource changes the digest.
	assert.NotEqual(t, base, compute(baseSP, nil, []byte("gls-v2")))

	// Changing buildUsesIgnoreDirective changes the digest.
	ignoredSet := rule.NewInstRuleSet("example.com/app/depa")
	ignoredSet.AddIgnoredCallFile(fakeSrcFile("depa.go"))
	assert.NotEqual(t, base, compute(baseSP, []*rule.InstRuleSet{ignoredSet}, []byte("gls-v1")))

	// Changing a $root rule's rootModulePaths changes the digest.
	rootRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "rootRule",
			Target: rule.NewTarget(rule.TargetRoot),
		},
		FunctionCall: "Baz",
	}
	rootA := newTestSetupPhase()
	rootA.loadedRules = []rule.InstRule{rootRule}
	rootA.rootModulePaths = []string{"example.com/a"}
	rootB := newTestSetupPhase()
	rootB.loadedRules = []rule.InstRule{rootRule}
	rootB.rootModulePaths = []string{"example.com/b"}
	assert.NotEqual(t, compute(rootA, nil, []byte("gls-v1")), compute(rootB, nil, []byte("gls-v1")))

	// Changing a local injected package file changes the digest even when matched is nil.
	mustWriteFile(t, filepath.Join(modDir, "extra", "extra.go"), "package extra\n\nconst Tag = \"v2\"\n")
	afterExtra := compute(newTestSetupPhaseWithRules(callRule, fileRule, funcRule), nil, []byte("gls-v1"))
	assert.NotEqual(t, base, afterExtra)

	// Changing an add_file source file changes the digest even when matched is nil.
	mustWriteFile(t, filepath.Join(modDir, "hooks", "added.go"), "//go:build ignore\n\npackage hooks\n\nvar _ = 1\n")
	afterAddFile := compute(newTestSetupPhaseWithRules(callRule, fileRule, funcRule), nil, []byte("gls-v1"))
	assert.NotEqual(t, afterExtra, afterAddFile)

	mustWriteFile(t, filepath.Join(modDir, "hooks", "hooks.go"), "package hooks\n\nfunc Before() { _ = 1 }\n")
	afterHookEdit := compute(newTestSetupPhaseWithRules(callRule, fileRule, funcRule), nil, []byte("gls-v1"))
	assert.NotEqual(t, afterAddFile, afterHookEdit,
		"changing a local hook package referenced by InstFuncRule.Path must change the digest")
}

func newTestSetupPhaseWithRules(rules ...rule.InstRule) *setupPhase {
	sp := newTestSetupPhase()
	sp.loadedRules = rules
	return sp
}

func TestComputeRulesDigest_UnmatchedAddFileResilience(t *testing.T) {
	modDir := t.TempDir()
	mustWriteFile(t, filepath.Join(modDir, "go.mod"), "module example.com/app\n\ngo 1.25.0\n")
	mustWriteFile(t, filepath.Join(modDir, "hooks", "hooks.go"), "package hooks\n")
	t.Chdir(modDir)
	t.Setenv("GOFLAGS", "")
	t.Setenv(util.EnvOtelcBuildFlags, "")

	missingFileRule := &rule.InstFileRule{
		InstBaseRule: rule.InstBaseRule{Name: "missingFile", Target: rule.NewTarget("example.com/app/unused")},
		File:         "missing.go",
		Path:         "example.com/app/hooks",
	}
	sp := newTestSetupPhaseWithRules(missingFileRule)
	res1, err := sp.computeRulesDigest(t.Context(), nil, []string{modDir}, []byte("gls"))
	require.NoError(t, err)
	res2, err := sp.computeRulesDigest(t.Context(), nil, []string{modDir}, []byte("gls"))
	require.NoError(t, err)
	assert.Equal(t, res1.digest, res2.digest)

	mustWriteFile(t, filepath.Join(modDir, "hooks", "missing.go"), "//go:build ignore\n\npackage hooks\n")
	res3, err := newTestSetupPhaseWithRules(missingFileRule).computeRulesDigest(
		t.Context(), nil, []string{modDir}, []byte("gls"),
	)
	require.NoError(t, err)
	assert.NotEqual(t, res1.digest, res3.digest)
}

func TestComputeRulesDigest_WithChangeDirFlag(t *testing.T) {
	t.Setenv("GOFLAGS", "")
	t.Setenv(util.EnvOtelcBuildFlags, "")
	for _, flag := range []string{"-C", "-C=", "--C", "--C="} {
		t.Run(flag, func(t *testing.T) {
			modDir := t.TempDir()
			buildFlags := []string{flag, modDir}
			if strings.HasSuffix(flag, "=") {
				buildFlags = []string{flag + modDir}
			}
			mustWriteFile(t, filepath.Join(modDir, "go.mod"), "module example.com/app\n\ngo 1.25.0\n")
			mustWriteFile(t, filepath.Join(modDir, "hooks", "hooks.go"), "package hooks\n")
			mustWriteFile(t, filepath.Join(modDir, "hooks", "added.go"), "//go:build ignore\n\npackage hooks\n")

			fileRule := &rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "fileRule", Target: rule.NewTarget("example.com/app/dep")},
				File:         "added.go",
				Path:         "example.com/app/hooks",
			}
			sp := newTestSetupPhaseWithRules(fileRule)
			sp.buildFlags = buildFlags

			res1, err := sp.computeRulesDigest(t.Context(), nil, []string{modDir}, []byte("gls"))
			require.NoError(t, err)

			mustWriteFile(t,
				filepath.Join(modDir, "hooks", "added.go"),
				"//go:build ignore\n\npackage hooks\n\nvar _ = 1\n",
			)
			sp2 := newTestSetupPhaseWithRules(fileRule)
			sp2.buildFlags = buildFlags
			res2, err := sp2.computeRulesDigest(t.Context(), nil, []string{modDir}, []byte("gls"))
			require.NoError(t, err)
			assert.NotEqual(t, res1.digest, res2.digest)
		})
	}
}

func TestComputeRulesDigest_UnmatchedImportDoesNotMutateGoMod(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "b", "go.mod"), "module example.com/b\n\ngo 1.25.0\n")
	mustWriteFile(t, filepath.Join(root, "b", "bp", "bp.go"), "package bp\n")
	mustWriteFile(
		t,
		filepath.Join(root, "a", "go.mod"),
		"module example.com/a\n\ngo 1.25.0\n\nrequire example.com/b v0.0.0\n",
	)
	mustWriteFile(t, filepath.Join(root, "a", "a.go"), "package a\n")
	origGoMod := "module example.com/m\n\ngo 1.25.0\n\nrequire example.com/a v0.0.0\n\n" +
		"replace example.com/a => ../a\n\nreplace example.com/b => ../b\n"
	modDir := filepath.Join(root, "m")
	mustWriteFile(t, filepath.Join(modDir, "go.mod"), origGoMod)
	mustWriteFile(t, filepath.Join(modDir, "m.go"), "package m\n\nimport _ \"example.com/a\"\n")
	t.Chdir(modDir)
	t.Setenv("GOFLAGS", "-mod=mod")
	t.Setenv(util.EnvOtelcBuildFlags, "")

	sp := newTestSetupPhaseWithRules(&rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Imports: map[string]string{"bp": "example.com/b/bp"}},
	})
	sp.buildFlags = []string{"-mod=mod"}

	_, err := sp.computeRulesDigest(t.Context(), nil, []string{modDir}, []byte("gls"))
	require.NoError(t, err)

	afterGoMod, err := os.ReadFile(filepath.Join(modDir, "go.mod"))
	require.NoError(t, err)
	assert.Equal(t, origGoMod, string(afterGoMod))
}

func TestHashPackages_LocalHookAllGoFilesAndSkipsRuntimeFile(t *testing.T) {
	goroot := t.TempDir()
	hookDir := t.TempDir()
	hookFile := filepath.Join(hookDir, "hook.go")
	excludedFile := filepath.Join(hookDir, "excluded.go")
	runtimeFile := filepath.Join(hookDir, otelcRuntimeFile)
	mustWriteFile(t, hookFile, "package hooks\n")
	mustWriteFile(t, excludedFile, "//go:build ignore\n\npackage hooks\n\nfunc Extra() {}\n")
	mustWriteFile(t, runtimeFile, "package hooks\n\nimport _ \"fmt\"\n")

	pkg := &packages.Package{
		PkgPath: "example.com/hooks",
		Dir:     hookDir,
		Module:  &packages.Module{Path: "example.com/hooks", GoVersion: "1.26"},
		GoFiles: []string{hookFile, runtimeFile},
	}
	hookPkgs := map[string]bool{"example.com/hooks": true}

	hashNow := func() string {
		t.Helper()
		var b strings.Builder
		require.NoError(t, hashPackages(&b, goroot, []*packages.Package{pkg}, hookPkgs))
		return b.String()
	}

	first := hashNow()
	assert.Contains(t, first, excludedFile)
	assert.NotContains(t, first, otelcRuntimeFile)

	mustWriteFile(t, runtimeFile, "package hooks\n\nimport _ \"strings\"\n")
	assert.Equal(t, first, hashNow())

	mustWriteFile(t, excludedFile, "//go:build ignore\n\npackage hooks\n\nfunc Extra() { _ = 1 }\n")
	assert.NotEqual(t, first, hashNow())
}

func TestStoreRulesDigestHelpers(t *testing.T) {
	t.Run("readonlyBuildFlags and goflagsHasModMod", func(t *testing.T) {
		t.Setenv("GOFLAGS", "")
		assert.Equal(t, []string{"-v"}, readonlyBuildFlags([]string{"-v"}))
		assert.Equal(t, []string{"-mod=readonly"}, readonlyBuildFlags([]string{"-mod=vendor", "-mod=mod"}))
		assert.Equal(t, []string{"-mod=vendor"}, readonlyBuildFlags([]string{"-mod=mod", "-mod=vendor"}))
		assert.Equal(t, []string{"-mod=readonly"}, readonlyBuildFlags([]string{"-mod", "vendor", "-mod", "mod"}))
		assert.Equal(t, []string{"-mod=vendor"}, readonlyBuildFlags([]string{"-mod", "mod", "-mod", "vendor"}))
		assert.Equal(t, []string{"-tags=foo", "-mod=readonly"}, readonlyBuildFlags([]string{"-mod=mod", "-tags=foo"}))
		assert.Equal(t, []string{"-mod=vendor"}, readonlyBuildFlags([]string{"-mod", "vendor"}))
		assert.Equal(t, []string{"-mod=readonly"}, readonlyBuildFlags([]string{"-mod", "mod"}))
		assert.Equal(t, []string{"-mod=vendor"}, readonlyBuildFlags([]string{"-mod=vendor"}))

		t.Setenv("GOFLAGS", "-tags=a -mod=mod")
		assert.Equal(t, []string{"-v", "-mod=readonly"}, readonlyBuildFlags([]string{"-v"}))
		assert.True(t, goflagsHasModMod("-mod=mod"))
		assert.True(t, goflagsHasModMod("--mod=mod"))
		assert.False(t, goflagsHasModMod("-mod=mod -mod=readonly"))
	})

	t.Run("dedupeAddFileEntries removes duplicates and sorts", func(t *testing.T) {
		in := []addFileEntry{
			{normalized: "b/2.go", path: "/b/2.go"},
			{normalized: "a/1.go", path: "/a/1.go", unavailable: true},
			{normalized: "a/1.go", path: "/a/1.go", matched: true},
		}
		got := dedupeAddFileEntries(in)
		require.Len(t, got, 2)
		assert.Equal(t, "a/1.go", got[0].normalized)
		assert.True(t, got[0].matched)
		assert.False(t, got[0].unavailable)
		assert.Equal(t, "b/2.go", got[1].normalized)
	})

	t.Run("allNonTestGoFiles filters tests, dirs, and non-go files", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dir, "sub.go"), 0o755))
		mustWriteFile(t, filepath.Join(dir, "a.go"), "package p\n")
		mustWriteFile(t, filepath.Join(dir, "a_test.go"), "package p\n")
		mustWriteFile(t, filepath.Join(dir, "readme.txt"), "hi")

		got, err := allNonTestGoFiles(&packages.Package{Dir: dir})
		require.NoError(t, err)
		assert.Equal(t, []string{filepath.Join(dir, "a.go")}, got)

		mustWriteFile(t, filepath.Join(dir, "b.go"), "package p\n")
		got, err = allNonTestGoFiles(&packages.Package{GoFiles: []string{filepath.Join(dir, "a.go")}})
		require.NoError(t, err)
		assert.Equal(t, []string{filepath.Join(dir, "a.go"), filepath.Join(dir, "b.go")}, got)

		got, err = allNonTestGoFiles(&packages.Package{})
		require.NoError(t, err)
		assert.Nil(t, got)

		_, err = allNonTestGoFiles(&packages.Package{Dir: filepath.Join(dir, "missing")})
		require.Error(t, err)
	})

	t.Run(
		"resolveDirsInModule splits failing loads and resolveFileRuleDirs checks multiple modules",
		func(t *testing.T) {
			root := t.TempDir()
			mustWriteFile(t, filepath.Join(root, "b", "go.mod"), "module example.com/b\n\ngo 1.24\n")
			mustWriteFile(t, filepath.Join(root, "b", "bp", "bp.go"), "package bp\n")
			mustWriteFile(
				t,
				filepath.Join(root, "a", "go.mod"),
				"module example.com/a\n\ngo 1.24\n\nrequire example.com/b v0.0.0\n",
			)
			mustWriteFile(t, filepath.Join(root, "a", "a.go"), "package a\n")
			modM := filepath.Join(root, "m")
			mustWriteFile(
				t,
				filepath.Join(modM, "go.mod"),
				"module example.com/m\n\ngo 1.24\n\nrequire example.com/a v0.0.0\n\n"+
					"replace example.com/a => ../a\n\nreplace example.com/b => ../b\n",
			)
			mustWriteFile(t, filepath.Join(modM, "m.go"), "package m\n\nimport _ \"example.com/a\"\n")
			goodDir := filepath.Join(modM, "good")
			mustWriteFile(t, filepath.Join(goodDir, "good.go"), "package good\n")
			good2Dir := filepath.Join(modM, "good2")
			mustWriteFile(t, filepath.Join(good2Dir, "good2.go"), "package good2\n")

			sp := newTestSetupPhase()
			got, err := sp.resolveDirsInModule(t.Context(), modM, []string{
				"example.com/m/good",
				"example.com/b/bp",
				"example.com/m/good2",
			})
			require.NoError(t, err)
			assert.Equal(t, goodDir, got["example.com/m/good"])
			assert.Equal(t, good2Dir, got["example.com/m/good2"])
			assert.Empty(t, got["example.com/b/bp"])

			otherMod := filepath.Join(root, "other")
			mustWriteFile(t, filepath.Join(otherMod, "go.mod"), "module example.com/other\n\ngo 1.24\n")
			mustWriteFile(t, filepath.Join(otherMod, "hooks", "extra.go"), "package hooks\n")

			rules := []rule.InstRule{
				&rule.InstFileRule{
					InstBaseRule: rule.InstBaseRule{Name: "add"},
					Path:         "example.com/other/hooks",
					File:         "extra.go",
				},
			}
			resolved, err := sp.resolveFileRuleDirs(t.Context(), rules, []string{modM, otherMod})
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(otherMod, "hooks"), resolved["example.com/other/hooks"])
		},
	)

	t.Run("collectLoadedFileEntry and collectMatchedRuleInfo handle matched entries", func(t *testing.T) {
		sp := newTestSetupPhase()
		set := rule.NewInstRuleSet("example.com/app")
		set.AddFuncRule(fakeSrcFile("app.go"), &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "f", Imports: map[string]string{"h": "example.com/hook"}},
			Func:         "Run",
			Path:         "example.com/hookpkg",
		})
		set.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "add"},
			Path:         "example.com/hooks",
			File:         "extra.go",
		})
		matchedInfo := collectMatchedRuleInfo([]*rule.InstRuleSet{set})
		assert.True(t, matchedInfo.imports["example.com/hook"])
		assert.True(t, matchedInfo.imports["example.com/hookpkg"])

		fr := &rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "add"},
			Path:         "example.com/hooks",
			File:         "extra.go",
		}
		allImports := map[string]bool{}
		_, ok, err := sp.collectLoadedFileEntry(fr, nil, matchedInfo, allImports)
		require.NoError(t, err)
		assert.False(t, ok)

		missingDir := t.TempDir()
		resolved := map[string]string{"example.com/hooks": missingDir}
		_, _, err = sp.collectLoadedFileEntry(fr, resolved, matchedInfo, allImports)
		require.Error(t, err)

		unmatchedInfo := matchedRuleInfo{
			declaredFiles:     map[fileRuleKey]bool{},
			resolvedFilePaths: map[string]bool{},
			imports:           map[string]bool{},
		}
		entry, ok, err := sp.collectLoadedFileEntry(fr, nil, unmatchedInfo, allImports)
		require.NoError(t, err)
		require.True(t, ok)
		assert.True(t, entry.unavailable)

		entry, ok, err = sp.collectLoadedFileEntry(fr, resolved, unmatchedInfo, allImports)
		require.NoError(t, err)
		require.True(t, ok)
		assert.True(t, entry.unavailable)
		assert.Equal(t, missingDir, resolvedFileRuleDir(fr, resolved))
		assert.Empty(t, resolvedFileRuleDir(fr, nil))

		var buf strings.Builder
		require.NoError(t, hashAddFileEntries(&buf, []addFileEntry{
			{normalized: "missing.go", path: filepath.Join(missingDir, "missing.go")},
		}))
		assert.Contains(t, buf.String(), "unavailable:missing.go")
	})

	t.Run(
		"writeRulesDigest handles injected_hash, unreadable matched.json, and rules_digest errors",
		func(t *testing.T) {
			workDir := t.TempDir()
			t.Setenv(util.EnvOtelcWorkDir, workDir)
			t.Setenv(util.EnvOtelcInvocationDir, "")
			require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

			sp := newTestSetupPhase()
			require.NoError(t, os.MkdirAll(util.GetInjectedHashFile(), 0o755))
			require.ErrorContains(
				t,
				sp.writeRulesDigest(rulesDigestResult{digest: "d", injected: "h"}),
				"failed to write injected package hash",
			)
			require.NoError(t, os.Remove(util.GetInjectedHashFile()))

			require.NoError(t, os.MkdirAll(util.GetMatchedRuleFile(), 0o755))
			require.ErrorContains(t, sp.writeRulesDigest(rulesDigestResult{digest: "d"}), "reading matched rules file")
			require.NoError(t, os.Remove(util.GetMatchedRuleFile()))

			require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), []byte("[]"), 0o644))
			require.NoError(t, os.MkdirAll(util.GetRulesDigestFile(), 0o755))
			require.ErrorContains(
				t,
				sp.writeRulesDigest(rulesDigestResult{digest: "d"}),
				"failed to write rules digest",
			)

			require.NoError(t, os.WriteFile(filepath.Join(util.GetRulesDigestFile(), "child"), []byte("x"), 0o644))
			require.ErrorContains(t, sp.store(nil), "removing stale")
		},
	)
}

func TestDedupeAddFileEntriesMergesAvailability(t *testing.T) {
	for _, entries := range [][]addFileEntry{
		{{normalized: "a", matched: true}, {normalized: "a", unavailable: true}},
		{{normalized: "a", unavailable: true}, {normalized: "a", matched: true}},
	} {
		assert.Equal(t, []addFileEntry{{normalized: "a", matched: true}}, dedupeAddFileEntries(entries))
	}
}

func TestResolveFileRuleDirsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sp := newTestSetupPhase()
	_, err := sp.resolveFileRuleDirs(ctx, nil, nil)
	require.ErrorIs(t, err, context.Canceled)
	_, err = sp.resolveDirsInModule(ctx, t.TempDir(), []string{"example.com/hooks"})
	require.ErrorIs(t, err, context.Canceled)
}

func TestWriteRulesDigestIncompleteInjectedDeps(t *testing.T) {
	t.Setenv(util.EnvOtelcBuildServer, "")
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcInvocationDir, "")
	t.Setenv(util.EnvOtelcBuildFlags, "")
	t.Setenv("GOFLAGS", "")
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	mustWriteFile(t, util.GetMatchedRuleFile(), "[]")
	mustWriteFile(t, util.GetRulesDigestFile(), "0123456789abcdef")
	sp := newTestSetupPhase()
	sp.injectedDepsIncomplete = true
	require.NoError(t, sp.writeRulesDigest(rulesDigestResult{digest: "0123456789abcdef", injected: "hash"}))
	_, err := os.Stat(util.GetRulesDigestFile())
	require.ErrorIs(t, err, os.ErrNotExist)
	first := instrument.RulesDigest()
	require.NotEmpty(t, first)
	mustWriteFile(t, util.GetMatchedRuleFile(), "[{}]")
	assert.NotEqual(t, first, instrument.RulesDigest())
	flags := []string{"-tags=z,a,z"}
	want := instrument.RulesDigestFromDiskForFlags(flags)
	require.NotEmpty(t, want)
	execPath, err := os.Executable()
	require.NoError(t, err)
	env, closeServer := startBuildServerForBuild(t.Context(), os.Environ(), execPath, flags)
	defer closeServer()
	var addr, token string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, util.EnvOtelcBuildServer+"="); ok {
			addr = v
		}
		if v, ok := strings.CutPrefix(kv, util.EnvOtelcBuildServerAuth+"="); ok {
			token = v
		}
	}
	require.NotEmpty(t, addr)
	client, err := buildserver.NewClient(addr, token)
	require.NoError(t, err)
	got, err := client.ToolID(t.Context())
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestResolveDirsInModule_RelativeChangeDirWithoutWorkingDir(t *testing.T) {
	moduleDir := t.TempDir()
	sp := newTestSetupPhase()
	sp.buildFlags = []string{"-C", "sub"}
	chdirRemovedDir(t)

	dirs, err := sp.resolveDirsInModule(t.Context(), moduleDir, []string{"example.com/hooks"})
	require.ErrorContains(t, err, "resolving -C directory sub")
	assert.Nil(t, dirs)
}

func TestResolveDirsInModuleReadonly(t *testing.T) {
	t.Setenv("GOFLAGS", "-mod=mod")
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOWORK", "off")
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "b", "go.mod"), "module example.com/b\n\ngo 1.26\n")
	mustWriteFile(t, filepath.Join(root, "b", "b.go"), "package b\n")
	mod := filepath.Join(root, "m")
	goMod := "module example.com/m\n\ngo 1.26\n\nreplace example.com/b => ../b\n"
	mustWriteFile(t, filepath.Join(mod, "go.mod"), goMod)
	mustWriteFile(t, filepath.Join(mod, "m.go"), "package m\n")
	goSum := ""
	mustWriteFile(t, filepath.Join(mod, "go.sum"), goSum)
	sp := newTestSetupPhase()
	got, err := sp.resolveDirsInModule(t.Context(), mod, []string{"example.com/m", "example.com/b"})
	require.NoError(t, err)
	assert.Equal(t, mod, got["example.com/m"])
	assert.Empty(t, got["example.com/b"])
	for name, want := range map[string]string{"go.mod": goMod, "go.sum": goSum} {
		data, readErr := os.ReadFile(filepath.Join(mod, name))
		require.NoError(t, readErr)
		assert.Equal(t, want, string(data), name)
	}
}

func TestComputeRulesDigestIncludesCgoSetting(t *testing.T) {
	original := gobuild.Default.CgoEnabled
	t.Cleanup(func() { gobuild.Default.CgoEnabled = original })
	sp := newTestSetupPhase()
	gobuild.Default.CgoEnabled = true
	withCgo, err := sp.computeRulesDigest(t.Context(), nil, nil, []byte("gls"))
	require.NoError(t, err)
	gobuild.Default.CgoEnabled = false
	withoutCgo, err := sp.computeRulesDigest(t.Context(), nil, nil, []byte("gls"))
	require.NoError(t, err)
	assert.NotEqual(t, withCgo.digest, withoutCgo.digest)
}

func TestResolveRulePaths_RelativeOverlayAndModfileWithChangeDir(t *testing.T) {
	root := resolveAbsDir(t.TempDir())
	appDir := filepath.Join(root, "app")
	cmdDir := filepath.Join(appDir, "cmd")
	hooksDir := filepath.Join(appDir, "hooks")
	require.NoError(t, os.MkdirAll(cmdDir, 0o755))
	require.NoError(t, os.MkdirAll(hooksDir, 0o755))

	// Put a mismatched module name in app/go.mod so resolution succeeds only
	// when -modfile=alt.mod resolves relative to app/cmd.
	require.NoError(t, os.WriteFile(
		filepath.Join(appDir, "go.mod"),
		[]byte("module example.com/wrong\n\ngo 1.25.0\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(cmdDir, "alt.mod"),
		[]byte("module example.com/app\n\ngo 1.25.0\n"),
		0o644,
	))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(cmdDir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644),
	)
	// Supply hooks/hook.go solely through the overlay relative to app/cmd.
	require.NoError(t, os.WriteFile(filepath.Join(cmdDir, "overlay_hook.go"), []byte("package hooks\n"), 0o644))
	overlayJSON := `{"Replace":{` +
		strconv.Quote(filepath.Join(hooksDir, "hook.go")) + `:` +
		strconv.Quote(filepath.Join(cmdDir, "overlay_hook.go")) + `}}`
	require.NoError(t, os.WriteFile(filepath.Join(cmdDir, "overlay.json"), []byte(overlayJSON), 0o644))

	rs := &rule.InstRuleSet{
		FuncRules: map[string][]*rule.InstFuncRule{
			"f": {{Path: "example.com/app/hooks"}},
		},
	}

	t.Chdir(root)
	buildFlags := []string{
		"-C",
		filepath.Join("app", "cmd"),
		"-overlay",
		"overlay.json",
		"-modfile=alt.mod",
	}
	err := resolveRulePaths(
		t.Context(),
		[]*rule.InstRuleSet{rs},
		[]string{appDir},
		buildFlags...,
	)
	require.NoError(t, err)
	assert.Equal(t, hooksDir, rs.AllFuncRules()[0].ResolvedPath)

	sp := newTestSetupPhase()
	sp.buildFlags = buildFlags
	dirs, dirErr := sp.resolveDirsInModule(t.Context(), appDir, []string{"example.com/app/hooks"})
	require.NoError(t, dirErr)
	assert.Equal(t, map[string]string{"example.com/app/hooks": hooksDir}, dirs)
}

func TestResolveRulePaths_MissingWorkingDir(t *testing.T) {
	chdirRemovedDir(t)

	rs := &rule.InstRuleSet{
		FuncRules: map[string][]*rule.InstFuncRule{
			"f": {{Path: "example.com/app/hooks"}},
		},
	}
	err := resolveRulePaths(t.Context(), []*rule.InstRuleSet{rs}, []string{t.TempDir()}, "-overlay", "overlay.json")
	require.Error(t, err)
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

	err := resolveRulePaths(t.Context(), []*rule.InstRuleSet{rs}, []string{dir})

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
		[]string{dir},
	))

	updated, err := os.ReadFile(goMod)
	require.NoError(t, err)
	assert.Equal(t, original, updated)
}

func TestResolveRulePaths_CandidatePreservesModVendor(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte("module example.com/test\n\ngo 1.25\n\nrequire example.com/hook v1.0.0\n"),
		0o644,
	))

	vendorHookDir := filepath.Join(dir, "vendor", "example.com", "hook")
	require.NoError(t, os.MkdirAll(vendorHookDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "vendor", "modules.txt"),
		[]byte("# example.com/hook v1.0.0\n## explicit; go 1.25\nexample.com/hook\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(vendorHookDir, "hook.go"),
		[]byte("package hook\n"),
		0o644,
	))

	t.Setenv("GOPROXY", "off")

	candidate := &rule.InstFuncRule{Path: "example.com/hook"}
	rs := &rule.InstRuleSet{
		Candidates: &rule.InstRuleCandidates{
			FuncRules: []*rule.InstFuncRule{candidate},
		},
	}

	require.NoError(t, resolveRulePaths(
		t.Context(),
		[]*rule.InstRuleSet{rs},
		[]string{dir},
		"-mod=vendor",
	))

	assert.Equal(t, vendorHookDir, candidate.ResolvedPath)
}

func TestResolveRulePaths_CandidateBatchSplitResolvable(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "b", "go.mod"), "module example.com/b\n\ngo 1.24\n")
	mustWriteFile(t, filepath.Join(root, "b", "bp", "bp.go"), "package bp\n")
	mustWriteFile(
		t,
		filepath.Join(root, "a", "go.mod"),
		"module example.com/a\n\ngo 1.24\n\nrequire example.com/b v0.0.0\n",
	)
	mustWriteFile(t, filepath.Join(root, "a", "a.go"), "package a\n")

	modM := filepath.Join(root, "m")
	mustWriteFile(
		t,
		filepath.Join(modM, "go.mod"),
		"module example.com/m\n\ngo 1.24\n\nrequire example.com/a v0.0.0\n\n"+
			"replace example.com/a => ../a\n\nreplace example.com/b => ../b\n",
	)
	mustWriteFile(t, filepath.Join(modM, "m.go"), "package m\n\nimport _ \"example.com/a\"\n")
	goodDir := filepath.Join(modM, "good")
	mustWriteFile(t, filepath.Join(goodDir, "good.go"), "package good\n")
	good2Dir := filepath.Join(modM, "good2")
	mustWriteFile(t, filepath.Join(good2Dir, "good2.go"), "package good2\n")

	cGood := &rule.InstFuncRule{Path: "example.com/m/good"}
	cBad := &rule.InstFuncRule{Path: "example.com/b/bp"}
	cGood2 := &rule.InstFuncRule{Path: "example.com/m/good2"}
	rs := &rule.InstRuleSet{
		Candidates: &rule.InstRuleCandidates{
			FuncRules: []*rule.InstFuncRule{cGood, cBad, cGood2},
		},
	}

	require.NoError(t, resolveRulePaths(t.Context(), []*rule.InstRuleSet{rs}, []string{modM}))
	assert.Equal(t, goodDir, cGood.ResolvedPath)
	assert.Equal(t, good2Dir, cGood2.ResolvedPath)
	assert.Empty(t, cBad.ResolvedPath)
}
