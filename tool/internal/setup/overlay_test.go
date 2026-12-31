// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"go.opentelemetry.io/otelc/tool/internal/pkgload"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

func TestStripOverlayFlags(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		subcommand string
		args       []string
		want       []string
	}{
		{
			name:       "joined single dash",
			subcommand: subcmdBuild,
			args:       []string{"-v", "-overlay=user.json", "."},
			want:       []string{"-v", "."},
		},
		{
			name:       "separate value and double dash",
			subcommand: subcmdTest,
			args:       []string{"-overlay", "first.json", "--overlay=second.json", "./pkg"},
			want:       []string{"./pkg"},
		},
		{
			name:       "preserves output flag value resembling overlay",
			subcommand: subcmdBuild,
			args:       []string{"-o", "-overlay=app", "-overlay=user.json", "."},
			want:       []string{"-o", "-overlay=app", "."},
		},
		{
			name:       "preserves overlay after test binary delimiter",
			subcommand: subcmdTest,
			args:       []string{"-overlay=user.json", "./pkg", "--", "-overlay=keep"},
			want:       []string{"./pkg", "--", "-overlay=keep"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, stripOverlayFlags(tt.subcommand, tt.args))
		})
	}
}

func TestEffectiveOverlayFlag(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	sub := filepath.Join(base, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))

	tests := []struct {
		name       string
		subcommand string
		args       []string
		goflags    string
		wantPath   string
		wantBase   string
	}{
		{
			name:       "none",
			subcommand: subcmdBuild,
			args:       []string{"."},
		},
		{
			name:       "from goflags only",
			subcommand: subcmdBuild,
			args:       []string{"."},
			goflags:    "-overlay=from_goflags.json",
			wantPath:   "from_goflags.json",
		},
		{
			name:       "cli beats goflags and resolves against -C",
			subcommand: subcmdBuild,
			args:       []string{"-C", sub, "-overlay", "cli.json", "."},
			goflags:    "-overlay=from_goflags.json",
			wantPath:   filepath.Join(sub, "cli.json"),
			wantBase:   sub,
		},
		{
			name:       "empty cli overlay clears goflags overlay",
			subcommand: subcmdBuild,
			args:       []string{"-overlay=", "."},
			goflags:    "-overlay=from_goflags.json",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := effectiveOverlayFlag(tt.subcommand, tt.args, tt.goflags)
			assert.Equal(t, tt.wantPath, got.path)
			assert.Equal(t, tt.wantBase, got.baseDir)
		})
	}
}

func TestPlanRuleAddedImportsRejectsModCache(t *testing.T) {
	modCache := t.TempDir()
	t.Setenv("GOMODCACHE", modCache)

	depDir := filepath.Join(modCache, "example.com", "cached@v1.0.0")
	depFile := filepath.Join(depDir, "cached.go")
	mustWriteFile(t, depFile, "package cached\n\nimport \"fmt\"\n\nfunc Work() { fmt.Println() }\n")

	t.Run("rejects new inject_code import in GOMODCACHE", func(t *testing.T) {
		rset := rule.NewInstRuleSet("example.com/cached")
		rset.PackageName = "cached"
		rset.PackageDir = depDir
		rset.RawRules[depFile] = []*rule.InstRawRule{{
			InstBaseRule: rule.InstBaseRule{
				Name:    "inject_extra",
				Imports: map[string]string{"extra": "example.com/extra"},
			},
			Raw: "_ = extra.Val",
		}}

		sp := &setupPhase{
			pkgImports: map[pkgImportKey]map[string]struct{}{
				{importPath: "example.com/cached", dir: depDir}: {"fmt": {}},
			},
		}
		_, err := sp.planRuleAddedImports(t.Context(), nil, nil, []*rule.InstRuleSet{rset})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "inject_extra")
		assert.Contains(t, err.Error(), "example.com/extra")
		assert.Contains(t, err.Error(), "example.com/cached")
		assert.Contains(t, err.Error(), "//go:linkname")
	})

	t.Run("rejects new add_file import in GOMODCACHE", func(t *testing.T) {
		ruleDir := t.TempDir()
		mustWriteFile(t, filepath.Join(ruleDir, "added.go"),
			"package ignored\n\nimport _ \"example.com/extra\"\n")

		rset := rule.NewInstRuleSet("example.com/cached")
		rset.PackageName = "cached"
		rset.PackageDir = depDir
		rset.FileRules = []*rule.InstFileRule{{
			InstBaseRule: rule.InstBaseRule{Name: "add_extra_file"},
			File:         "added.go",
			Path:         "example.com/rules",
			ResolvedPath: ruleDir,
		}}

		sp := &setupPhase{
			pkgImports: map[pkgImportKey]map[string]struct{}{
				{importPath: "example.com/cached", dir: depDir}: {"fmt": {}},
			},
		}
		_, err := sp.planRuleAddedImports(t.Context(), nil, nil, []*rule.InstRuleSet{rset})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "add_extra_file")
		assert.Contains(t, err.Error(), "example.com/extra")
		assert.Contains(t, err.Error(), "example.com/cached")
	})

	t.Run("allows extra alias for existing import in GOMODCACHE", func(t *testing.T) {
		rset := rule.NewInstRuleSet("example.com/cached")
		rset.PackageName = "cached"
		rset.PackageDir = depDir
		rset.RawRules[depFile] = []*rule.InstRawRule{{
			InstBaseRule: rule.InstBaseRule{
				Name:    "alias_fmt",
				Imports: map[string]string{"f2": "fmt"},
			},
			Raw: "f2.Println()",
		}}

		sp := &setupPhase{
			pkgImports: map[pkgImportKey]map[string]struct{}{
				{importPath: "example.com/cached", dir: depDir}: {"fmt": {}},
			},
		}
		plan, err := sp.planRuleAddedImports(t.Context(), nil, nil, []*rule.InstRuleSet{rset})
		require.NoError(t, err)
		assert.Empty(t, plan.overlayTargets)
		assert.Empty(t, plan.fileTargetImports)
	})

	t.Run("allows func rule hooks on GOMODCACHE package", func(t *testing.T) {
		rset := rule.NewInstRuleSet("example.com/cached")
		rset.PackageName = "cached"
		rset.PackageDir = depDir
		rset.FuncRules[depFile] = []*rule.InstFuncRule{{
			InstBaseRule: rule.InstBaseRule{Name: "hook_work"},
			Path:         "example.com/hooks/cachedhook",
			Before:       "BeforeWork",
		}}

		sp := &setupPhase{
			pkgImports: map[pkgImportKey]map[string]struct{}{
				{importPath: "example.com/cached", dir: depDir}: {"fmt": {}},
			},
		}
		plan, err := sp.planRuleAddedImports(t.Context(), nil, nil, []*rule.InstRuleSet{rset})
		require.NoError(t, err)
		assert.Empty(t, plan.overlayTargets)
	})
}

func TestPlanAndWriteImportOverlayVariantsAndComposition(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	t.Setenv("GOMODCACHE", filepath.Join(t.TempDir(), "modcache"))

	appDir := t.TempDir()
	depDir := filepath.Join(appDir, "dep")
	fileTargetDir := filepath.Join(appDir, "single")
	depFile := filepath.Join(depDir, "dep.go")
	depTestFile := filepath.Join(depDir, "dep_test.go")
	depExtTestFile := filepath.Join(depDir, "dep_ext_test.go")
	singleFile := filepath.Join(fileTargetDir, "main.go")
	mustWriteFile(t, depFile, "package dep\n")
	mustWriteFile(t, depTestFile, "package dep\n")
	mustWriteFile(t, depExtTestFile, "package dep_test\n")
	mustWriteFile(t, singleFile, "package main\n")

	userOverlayFile := filepath.Join(appDir, "user-overlay.json")
	userTarget := filepath.Join(appDir, "override.go")
	mustWriteFile(t, userTarget, "package dep\n")
	userOverlayJSON, err := json.Marshal(goOverlay{
		Replace: map[string]string{
			"dep/original.go": "override.go",
			"dep/removed.go":  "",
		},
	})
	require.NoError(t, err)
	mustWriteFile(t, userOverlayFile, string(userOverlayJSON))

	normalSet := rule.NewInstRuleSet("example.com/app/dep")
	normalSet.PackageName = "dep"
	normalSet.PackageDir = depDir
	normalSet.RawRules[depFile] = []*rule.InstRawRule{{
		InstBaseRule: rule.InstBaseRule{Name: "r_norm", Imports: map[string]string{"e1": "example.com/extra1"}},
		Raw:          "_ = e1.X",
	}}

	intTestSet := rule.NewInstRuleSet("example.com/app/dep")
	intTestSet.PackageName = "dep"
	intTestSet.PackageDir = depDir
	intTestSet.IsTest = true
	intTestSet.RawRules[depTestFile] = []*rule.InstRawRule{{
		InstBaseRule: rule.InstBaseRule{
			Name:    "r_int_test",
			Imports: map[string]string{"e1": "example.com/extra1", "e2": "example.com/extra2"},
		},
		Raw: "_ = e1.X; _ = e2.X",
	}}

	extTestSet := rule.NewInstRuleSet("example.com/app/dep_test")
	extTestSet.PackageName = "dep_test"
	extTestSet.PackageDir = depDir
	extTestSet.IsTest = true
	extTestSet.RawRules[depExtTestFile] = []*rule.InstRawRule{{
		InstBaseRule: rule.InstBaseRule{Name: "r_ext_test", Imports: map[string]string{"e3": "example.com/extra3"}},
		Raw:          "_ = e3.X",
	}}

	fileSet := rule.NewInstRuleSet("main")
	fileSet.PackageName = "main"
	fileSet.PackageDir = fileTargetDir
	fileSet.RawRules[singleFile] = []*rule.InstRawRule{{
		InstBaseRule: rule.InstBaseRule{Name: "r_file", Imports: map[string]string{"e4": "example.com/extra4"}},
		Raw:          "_ = e4.X",
	}}

	allPkgs := []*packages.Package{
		{PkgPath: "example.com/extra1", Name: "extra1"},
		{PkgPath: "example.com/extra2", Name: "extra2"},
		{PkgPath: "example.com/extra3", Name: "extra3"},
		{PkgPath: "example.com/extra4", Name: "extra4"},
	}
	buildPkgs := []*packages.Package{
		{PkgPath: pkgload.CommandLineArgumentsPackage, Name: "main", GoFiles: []string{singleFile}},
	}

	sp := &setupPhase{
		buildFlags: []string{"-C", appDir, "-overlay=user-overlay.json"},
	}
	plan, err := sp.planRuleAddedImports(t.Context(), buildPkgs, allPkgs,
		[]*rule.InstRuleSet{normalSet, intTestSet, extTestSet, fileSet})
	require.NoError(t, err)

	assert.Equal(t, []string{"example.com/extra4"}, plan.fileTargetImports[fileTargetDir])

	overlayPath, err := writeImportOverlay(plan)
	require.NoError(t, err)
	require.NotEmpty(t, overlayPath)

	raw, err := os.ReadFile(overlayPath)
	require.NoError(t, err)
	var ov goOverlay
	require.NoError(t, json.Unmarshal(raw, &ov))

	assert.Equal(
		t,
		"override.go",
		ov.Replace["dep/original.go"],
	)
	assert.Empty(t, ov.Replace["dep/removed.go"])
	assert.Contains(t, ov.Replace, "dep/removed.go")

	normTarget := ov.Replace[filepath.Join("dep", otelcImportsFile)]
	require.NotEmpty(t, normTarget)
	normSrc, err := os.ReadFile(normTarget)
	require.NoError(t, err)
	assert.Contains(t, string(normSrc), "package dep")
	assert.Contains(t, string(normSrc), `_ "example.com/extra1"`)

	intTarget := ov.Replace[filepath.Join("dep", otelcImportsTestFile)]
	require.NotEmpty(t, intTarget)
	intSrc, err := os.ReadFile(intTarget)
	require.NoError(t, err)
	assert.Contains(t, string(intSrc), "package dep")
	assert.Contains(t, string(intSrc), `_ "example.com/extra2"`)
	assert.NotContains(t, string(intSrc), "example.com/extra1")

	extTarget := ov.Replace[filepath.Join("dep", otelcImportsExtTestFile)]
	require.NotEmpty(t, extTarget)
	extSrc, err := os.ReadFile(extTarget)
	require.NoError(t, err)
	assert.Contains(t, string(extSrc), "package dep_test")
	assert.Contains(t, string(extSrc), `_ "example.com/extra3"`)
}

func TestWriteImportOverlayRejectsUserCollision(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	appDir := t.TempDir()
	depDir := filepath.Join(appDir, "dep")
	conflictKey := filepath.Join(depDir, otelcImportsFile)
	userOverlayFile := filepath.Join(appDir, "user.json")
	data, err := json.Marshal(goOverlay{Replace: map[string]string{conflictKey: filepath.Join(appDir, "custom.go")}})
	require.NoError(t, err)
	mustWriteFile(t, userOverlayFile, string(data))

	plan := &importOverlayPlan{
		overlayTargets: map[overlayTargetKey][]string{
			{dir: depDir, pkgName: "dep", fileName: otelcImportsFile}: {"example.com/extra"},
		},
		userOverlayPath: userOverlayFile,
		changeDir:       appDir,
	}
	_, err = writeImportOverlay(plan)
	require.Error(t, err)
	assert.Contains(t, err.Error(), conflictKey)
}

func TestSnapshotWriteOverlayMergesImportOverlay(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	tracked := filepath.Join(root, "go.mod")
	mustWriteFile(t, tracked, "module example.com/test\n")

	state := newStateManager()
	require.NoError(t, state.Track(tracked))

	genSrc := filepath.Join(root, "work", "imports", "otelc.imports.go")
	mustWriteFile(t, genSrc, "package dep\n\nimport _ \"example.com/extra\"\n")
	genKey := filepath.Join(root, "dep", otelcImportsFile)
	importOverlayFile := filepath.Join(root, "work", otelcOverlayFile)
	raw, err := json.Marshal(goOverlay{Replace: map[string]string{genKey: genSrc}})
	require.NoError(t, err)
	mustWriteFile(t, importOverlayFile, string(raw))

	snapshot, err := newSetupSnapshot()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(snapshot.invocationDir) })

	require.NoError(t, snapshot.writeOverlay(state, importOverlayFile))
	require.NoError(t, os.Remove(genSrc))

	content, err := os.ReadFile(snapshot.overlayFile)
	require.NoError(t, err)
	var ov goOverlay
	require.NoError(t, json.Unmarshal(content, &ov))
	assert.Contains(t, ov.Replace, tracked)
	require.Contains(t, ov.Replace, genKey)
	copied, err := os.ReadFile(ov.Replace[genKey])
	require.NoError(t, err)
	assert.Contains(t, string(copied), `_ "example.com/extra"`)
}

func TestWriteImportOverlay_SymlinkCollisionRejected(t *testing.T) {
	realRoot := t.TempDir()
	realDep := filepath.Join(realRoot, "dep")
	require.NoError(t, os.MkdirAll(realDep, 0o750))
	linkRoot := filepath.Join(t.TempDir(), "linkroot")
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	workDir := filepath.Join(realRoot, "work")
	t.Setenv("OTELC_WORK_DIR", workDir)

	userFile := filepath.Join(realRoot, "custom.go")
	require.NoError(t, os.WriteFile(userFile, []byte("package dep\n"), 0o600))
	userOverlayPath := filepath.Join(realRoot, "user.overlay.json")
	raw, err := json.Marshal(goOverlay{
		Replace: map[string]string{
			filepath.Join(linkRoot, "dep", otelcImportsFile): userFile,
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(userOverlayPath, raw, 0o600))

	plan := &importOverlayPlan{
		overlayTargets: map[overlayTargetKey][]string{
			{dir: realDep, pkgName: "dep", fileName: otelcImportsFile}: {"example.com/extra"},
		},
		userOverlayPath: userOverlayPath,
	}
	_, err = writeImportOverlay(plan)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "conflicts with generated rule imports")
}

func TestOverlayHelperBranchesAndCleanup(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	assert.Empty(t, generatedOverlayPath())

	overlayPath := util.GetBuildTemp(otelcOverlayFile)
	importsRoot := util.GetBuildTemp(otelcImportsDir)
	mustWriteFile(t, overlayPath, `{"Replace":{}}`)
	mustWriteFile(t, filepath.Join(importsRoot, "stale", otelcImportsFile), "package stale\n")
	assert.Equal(t, overlayPath, generatedOverlayPath())

	gotPath, err := writeImportOverlay(&importOverlayPlan{})
	require.NoError(t, err)
	assert.Empty(t, gotPath)
	assert.NoFileExists(t, overlayPath)
	assert.NoDirExists(t, importsRoot)

	_, err = loadUserOverlay(filepath.Join(workDir, "does-not-exist.json"))
	require.Error(t, err)

	badJSON := filepath.Join(workDir, "bad.json")
	mustWriteFile(t, badJSON, "{not-json")
	_, err = loadUserOverlay(badJSON)
	require.Error(t, err)

	assert.Equal(t, filepath.Join(workDir, otelcImportsFile), overlayVirtualPath(workDir, otelcImportsFile, ""))
	assert.True(t, filepath.IsAbs(resolveOverlayEntryPath("relative.go", "")))

	depDir := filepath.Join(workDir, "dep")
	depFile := filepath.Join(depDir, "dep.go")
	pkgs := []*packages.Package{{
		PkgPath: "example.com/app/dep",
		Name:    "dep",
		GoFiles: []string{depFile},
		Imports: map[string]*packages.Package{
			"strings": {PkgPath: "strings"},
		},
	}}
	dirImps := indexDirImports(pkgs)
	assert.Contains(t, dirImps[pkgDirVariantKey{dir: depDir, pkgName: "dep"}], "strings")
	assert.Equal(t, "dep", resolveRuleSetPkgName(&rule.InstRuleSet{}, pkgs, depDir))
	assert.Empty(t, resolveRuleSetPkgName(&rule.InstRuleSet{}, pkgs, filepath.Join(workDir, "other")))

	assert.Equal(t, "f.go", sampleRuleSetFile(&rule.InstRuleSet{
		FuncRules: map[string][]*rule.InstFuncRule{"f.go": {{}}},
	}))
	assert.Equal(t, "s.go", sampleRuleSetFile(&rule.InstRuleSet{
		StructRules: map[string][]*rule.InstStructRule{"s.go": {{}}},
	}))
	assert.Equal(t, "r.go", sampleRuleSetFile(&rule.InstRuleSet{
		RawRules: map[string][]*rule.InstRawRule{"r.go": {{}}},
	}))
	assert.Equal(t, "c.go", sampleRuleSetFile(&rule.InstRuleSet{
		CallRules: map[string][]*rule.InstCallRule{"c.go": {{}}},
	}))
	assert.Equal(t, "l.go", sampleRuleSetFile(&rule.InstRuleSet{
		LitRules: map[string][]*rule.InstLitRule{"l.go": {{}}},
	}))
	assert.Equal(t, "d.go", sampleRuleSetFile(&rule.InstRuleSet{
		DirectiveRules: map[string][]*rule.InstDirectiveRule{"d.go": {{}}},
	}))
	assert.Equal(t, "x.go", sampleRuleSetFile(&rule.InstRuleSet{
		DeclRules: map[string][]*rule.InstDeclRule{"x.go": {{}}},
	}))
	assert.Empty(t, sampleRuleSetFile(&rule.InstRuleSet{}))

	assert.Equal(t, []string{"a", "b"}, appendUniqueSorted([]string{"a", "b"}, "a"))

	extraDecls := genImportDecl(nil, nil, []string{"example.com/extra"})
	require.Len(t, extraDecls, 1)

	relPath := resolveOverlayEntryPath("rel.go", "")
	assert.True(t, filepath.IsAbs(relPath))

	lazyOverlay := filepath.Join(workDir, "lazy-user-overlay.json")
	mustWriteFile(t, lazyOverlay, `{"Replace":{"a/b.go":"c.go"}}`)
	lazyOut, err := writeImportOverlay(&importOverlayPlan{
		userOverlayPath: lazyOverlay,
		overlayTargets: map[overlayTargetKey][]string{
			{dir: workDir, pkgName: "demo", fileName: otelcImportsFile}: {"example.com/added"},
		},
	})
	require.NoError(t, err)
	require.FileExists(t, lazyOut)

	_, err = writeImportOverlay(&importOverlayPlan{
		userOverlayPath: filepath.Join(workDir, "does-not-exist.json"),
		overlayTargets: map[overlayTargetKey][]string{
			{dir: workDir, pkgName: "demo", fileName: otelcImportsFile}: {"example.com/added"},
		},
	})
	require.Error(t, err)

	addFileSrc := filepath.Join(workDir, "extra.go")
	mustWriteFile(t, addFileSrc, "package demo\nimport _ \"example.com/fromfile\"\n")
	sp := &setupPhase{}
	fileRecs, err := sp.collectTargetNewImports(
		t.Context(),
		ruleSetTarget{
			set: &rule.InstRuleSet{
				PackageName: "demo",
				ModulePath:  "example.com/demo",
				FileRules: []*rule.InstFileRule{
					{
						InstBaseRule: rule.InstBaseRule{Name: "internal_skip"},
						Path:         util.InternalPath,
					},
					{
						InstBaseRule: rule.InstBaseRule{Name: "add_file_rule"},
						Path:         "example.com/ext",
						ResolvedPath: workDir,
						File:         "extra.go",
					},
				},
			},
			pkgDir:   workDir,
			pkgName:  "demo",
			existing: map[string]struct{}{},
		},
		&importCollectState{},
	)
	require.NoError(t, err)
	require.Len(t, fileRecs, 1)
	assert.Equal(t, "example.com/fromfile", fileRecs[0].importPath)

	_, err = sp.collectTargetNewImports(
		t.Context(),
		ruleSetTarget{
			set: &rule.InstRuleSet{
				PackageName: "demo",
				ModulePath:  "example.com/demo",
				FileRules: []*rule.InstFileRule{
					{
						InstBaseRule: rule.InstBaseRule{Name: "missing_file_rule"},
						Path:         "example.com/ext",
						ResolvedPath: workDir,
						File:         "missing.go",
					},
				},
			},
			pkgDir:   workDir,
			pkgName:  "demo",
			existing: map[string]struct{}{},
		},
		&importCollectState{},
	)
	require.Error(t, err)

	t.Setenv("GOMODCACHE", "")
	cacheDir, err := resolveGoModCache(t.Context(), workDir)
	require.NoError(t, err)
	assert.NotEmpty(t, cacheDir)
}

func TestCheckUnresolvedAddedImportsRejectsMissingPackage(t *testing.T) {
	appDir := t.TempDir()
	mustWriteFile(t, filepath.Join(appDir, "go.mod"), "module example.com/unresolvedtest\n\ngo 1.25.0\n")
	mustWriteFile(t, filepath.Join(appDir, "main.go"), "package main\nfunc main() {}\n")

	sp := &setupPhase{
		buildFlags: []string{"-C", appDir},
		pkgImports: make(map[pkgImportKey]map[string]struct{}),
	}
	err := sp.checkUnresolvedAddedImports(t.Context(), nil, []newImportRecord{{
		ruleName:   "missing_rule",
		targetPkg:  "main",
		targetDir:  appDir,
		pkgName:    "main",
		importPath: "example.com/unresolvedtest/doesnotexist",
	}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing_rule")
	assert.Contains(t, err.Error(), "example.com/unresolvedtest/doesnotexist")

	t.Run("known import skips package load", func(t *testing.T) {
		sp.pkgImports[pkgImportKey{importPath: "example.com/known"}] = map[string]struct{}{}
		require.NoError(t, sp.checkUnresolvedAddedImports(t.Context(), nil, []newImportRecord{{
			ruleName:   "known_rule",
			targetPkg:  "main",
			targetDir:  appDir,
			pkgName:    "main",
			importPath: "example.com/known",
		}}))
	})

	t.Run("resolvable stdlib import succeeds", func(t *testing.T) {
		require.NoError(t, sp.checkUnresolvedAddedImports(t.Context(), nil, []newImportRecord{{
			ruleName:   "stdlib_rule",
			targetPkg:  "main",
			targetDir:  appDir,
			pkgName:    "main",
			importPath: "fmt",
		}}))
	})

	t.Run("invalid build chdir surfaces LoadPackages error", func(t *testing.T) {
		badSP := &setupPhase{
			buildFlags: []string{"-C", filepath.Join(appDir, "nonexistent-chdir")},
			pkgImports: make(map[pkgImportKey]map[string]struct{}),
		}
		loadErr := badSP.checkUnresolvedAddedImports(t.Context(), nil, []newImportRecord{{
			ruleName:   "bad_chdir_rule",
			targetPkg:  "main",
			targetDir:  appDir,
			pkgName:    "main",
			importPath: "fmt",
		}})
		require.ErrorContains(t, loadErr, "bad_chdir_rule")
	})
}

func TestOverlayResolutionHelpersAndPlanErrors(t *testing.T) {
	workDir := t.TempDir()
	pkgDir := filepath.Join(workDir, "dep")
	srcFile := filepath.Join(pkgDir, "dep.go")
	mustWriteFile(t, srcFile, "package dep\n")
	overlayCopy := filepath.Join(workDir, "copy", "dep.go")

	allPkgs := []*packages.Package{{
		PkgPath: "example.com/app/dep",
		Name:    "dep",
		GoFiles: []string{srcFile},
	}}

	t.Run("resolveRuleSetDir checks loaded packages and reverse overlay", func(t *testing.T) {
		assert.Equal(t, pkgDir, resolveRuleSetDir(&rule.InstRuleSet{
			ModulePath: "example.com/app/dep",
		}, allPkgs, nil))
		assert.Equal(t, pkgDir, resolveRuleSetDir(&rule.InstRuleSet{
			ModulePath: mainPackagePath,
			FuncRules:  map[string][]*rule.InstFuncRule{overlayCopy: {{}}},
		}, nil, map[string]string{overlayCopy: srcFile}))
		assert.Empty(t, resolveRuleSetDir(&rule.InstRuleSet{ModulePath: mainPackagePath}, nil, nil))
	})

	t.Run("existingDirectImports merges pkgImports and dirImports", func(t *testing.T) {
		merged := existingDirectImports(
			map[pkgImportKey]map[string]struct{}{
				{importPath: "example.com/app/dep", dir: pkgDir}: {"strings": {}},
			},
			map[pkgDirVariantKey]map[string]struct{}{
				{dir: pkgDir, pkgName: "dep"}: {"fmt": {}},
			},
			&rule.InstRuleSet{ModulePath: "example.com/app/dep", PackageName: "dep"},
			pkgDir,
		)
		assert.Contains(t, merged, "strings")
		assert.Contains(t, merged, "fmt")
	})

	t.Run("ruleImportApplies allows match rules with empty call graph", func(t *testing.T) {
		sp := &setupPhase{}
		applies, err := sp.ruleImportApplies(
			t.Context(),
			&importCollectState{graph: map[string][]string{}},
			"example.com/app/dep",
			&addedImport{match: &fileMatch{}},
		)
		require.NoError(t, err)
		assert.True(t, applies)
	})

	t.Run("planRuleAddedImports handles empty, modcache, and unresolved paths", func(t *testing.T) {
		sp := &setupPhase{}
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		plan, err := sp.planRuleAddedImports(t.Context(), nil, nil, nil)
		require.NoError(t, err)
		assert.Empty(t, plan.overlayTargets)
		assert.Empty(t, plan.fileTargetImports)

		modCache := filepath.Join(workDir, "modcache")
		cachedDir := filepath.Join(modCache, "example.com", "cached@v1.0.0")
		mustWriteFile(t, filepath.Join(cachedDir, "c.go"), "package cached\n")
		t.Setenv("GOMODCACHE", modCache)

		cachedSet := &rule.InstRuleSet{
			ModulePath:  "example.com/cached",
			PackageName: "cached",
			PackageDir:  cachedDir,
			FuncRules: map[string][]*rule.InstFuncRule{
				filepath.Join(cachedDir, "c.go"): {{
					InstBaseRule: rule.InstBaseRule{
						Name:    "cached_rule",
						Imports: map[string]string{"_": "fmt"},
					},
				}},
			},
		}
		_, err = sp.planRuleAddedImports(t.Context(), nil, nil, []*rule.InstRuleSet{cachedSet})
		require.ErrorContains(t, err, "module cache")

		appDir := t.TempDir()
		mustWriteFile(t, filepath.Join(appDir, "go.mod"), "module example.com/planerr\n\ngo 1.25.0\n")
		mustWriteFile(t, filepath.Join(appDir, "main.go"), "package main\nfunc main() {}\n")
		spUnresolved := &setupPhase{
			buildFlags: []string{"-C", appDir},
			pkgImports: make(map[pkgImportKey]map[string]struct{}),
		}
		unresolvedSet := &rule.InstRuleSet{
			ModulePath:  mainPackagePath,
			PackageName: "main",
			PackageDir:  appDir,
			FuncRules: map[string][]*rule.InstFuncRule{
				filepath.Join(appDir, "main.go"): {{
					InstBaseRule: rule.InstBaseRule{
						Name:    "unresolved_plan_rule",
						Imports: map[string]string{"_": "example.com/planerr/missing"},
					},
				}},
			},
		}
		_, err = spUnresolved.planRuleAddedImports(t.Context(), nil, nil, []*rule.InstRuleSet{unresolvedSet})
		require.ErrorContains(t, err, "unresolved_plan_rule")
	})
}
