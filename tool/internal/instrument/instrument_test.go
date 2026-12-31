// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

// Package instrument tests verify that the instrumentation process generates
// the expected output by comparing against golden files.
//
// To update golden files after intentional changes:
//
//		go test -update ./tool/internal/instrument/...
//	 or
//		make test-unit/update-golden

package instrument

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dave/dst"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
	"gotest.tools/v3/golden"
)

// helperPkg holds a compiled helper package for use in golden tests.
type helperPkg struct {
	importPath string
	archive    string
}

const (
	testdataDir        = "testdata"
	goldenDir          = "golden"
	sourceFileName     = "source.go"
	sourceTestFileName = "source_test.go"
	rulesFileName      = "rules.yml"
	importPathFileName = "importpath"
	mainGoFileName     = "main.go"
	mainTestFileName   = "main_test.go"
	otherGoFileName    = "other.go"
	runtimeStubName    = "runtime_stub.go"
	mainPackage        = "main"
	buildID            = "foo/bar"
	compiledOutput     = "_pkg_.a"
	goldenExt          = ".golden"
	// goldenWorkDir replaces the temporary directory in golden files.
	goldenWorkDir      = "/golden/work"
	invalidReceiver    = "invalid-receiver"
	invalidReceiverMsg = "can not find function"
)

func TestInstrumentation_Integration(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join(testdataDir, goldenDir))
	require.NoError(t, err)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		t.Run(entry.Name(), func(t *testing.T) {
			runTest(t, entry.Name())
		})
	}
}

func runTest(t *testing.T, testName string) {
	tempDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, tempDir)
	ctx := util.ContextWithLogger(
		t.Context(),
		slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug})),
	)

	// Each test case provides its source as source.go (a normal build) or
	// source_test.go (a test build — a file the Go toolchain only compiles
	// under `go test`). The chosen name is preserved into the temp dir so the
	// compiled unit is genuinely a _test.go file, which is what is_test gates
	// on. This mirrors util.IsTestBuild: test-ness is a source-set property,
	// not an import-path suffix.
	srcName, compiledName := sourceFileName, mainGoFileName
	if testSrc := filepath.Join(testdataDir, goldenDir, testName, sourceTestFileName); util.PathExists(testSrc) {
		srcName, compiledName = sourceTestFileName, mainTestFileName
	}
	isTest := strings.HasSuffix(compiledName, "_test.go")

	sourceFile := filepath.Join(tempDir, compiledName)
	testSpecificSource := filepath.Join(testdataDir, goldenDir, testName, srcName)
	require.NoError(t, util.CopyFile(testSpecificSource, sourceFile),
		"missing %s for test %q at %s", srcName, testName, testSpecificSource)

	packageFiles := copyExtraPackageFiles(t, testName, tempDir, sourceFile)

	importPath := testImportPath(t, testName)
	ruleSet := loadRulesYAML(t, loadRulesParams{
		testName:     testName,
		sourceFile:   sourceFile,
		packageFiles: packageFiles,
		importPath:   importPath,
		isTest:       isTest,
	})
	writeMatchedJSON(ruleSet, testName)

	testcaseDir := filepath.Join(testdataDir, goldenDir, testName)
	helpers := buildTestcaseHelpers(ctx, t, testcaseDir)
	if stub := buildRuntimeStub(ctx, t, testcaseDir, tempDir); stub != nil {
		helpers = append(helpers, *stub)
	}

	args := compileArgs(ctx, tempDir, helpers, importPath, packageFiles...)
	err := Toolexec(ctx, args, false)

	if testName == invalidReceiver {
		require.Error(t, err)
		require.Contains(t, err.Error(), invalidReceiverMsg)
		return
	}

	require.NoError(t, err)
	verifyGoldenFiles(t, tempDir, testName)
}

func copyExtraPackageFiles(t *testing.T, testName, tempDir, primaryFile string) []string {
	t.Helper()
	files := make([]string, 1, 2)
	files[0] = primaryFile
	otherSrc := filepath.Join(testdataDir, goldenDir, testName, otherGoFileName)
	if !util.PathExists(otherSrc) {
		return files
	}
	otherFile := filepath.Join(tempDir, otherGoFileName)
	require.NoError(t, util.CopyFile(otherSrc, otherFile))
	return append(files, otherFile)
}

type loadRulesParams struct {
	testName     string
	sourceFile   string
	packageFiles []string
	importPath   string
	isTest       bool
}

func loadRulesYAML(t *testing.T, p loadRulesParams) *rule.InstRuleSet {
	data, err := os.ReadFile(filepath.Join(testdataDir, goldenDir, p.testName, rulesFileName))
	require.NoError(t, err)

	doc, parseErr := rule.ParseFile(data)
	require.NoError(t, parseErr)
	rules, rulesErr := doc.Rules()
	require.NoError(t, rulesErr)

	// Parse the source AST once and reuse it for every rule's where.file gating
	// below. The gating is per-rule, but the tree is shared, so N rules do not
	// trigger N reparses of the same file.
	sourceTree, sourceParseErr := ast.ParseFileFast(p.sourceFile)
	require.NoError(t, sourceParseErr)

	ruleSet := &rule.InstRuleSet{
		// PackageName is the Go package identifier (from the source clause);
		// ModulePath is the compile-time import path, which Toolexec equality-
		// checks against the -p flag before applying the set. They coincide for
		// the default "main" fixtures but differ for a deep-path glob fixture.
		PackageName:    sourceTree.Name.Name,
		ModulePath:     p.importPath,
		IsTest:         p.isTest,
		FuncRules:      make(map[string][]*rule.InstFuncRule),
		StructRules:    make(map[string][]*rule.InstStructRule),
		RawRules:       make(map[string][]*rule.InstRawRule),
		CallRules:      make(map[string][]*rule.InstCallRule),
		LitRules:       make(map[string][]*rule.InstLitRule),
		DirectiveRules: make(map[string][]*rule.InstDirectiveRule),
		DeclRules:      make(map[string][]*rule.InstDeclRule),
		FileRules:      make([]*rule.InstFileRule, 0),
	}

	for _, instRule := range rules {
		// The golden harness has no setup phase, so the where.file filter
		// that setup.preciseMatching would evaluate is applied inline here.
		// A rule whose file predicate does not match the source is skipped,
		// exactly as it would be gated out during matching.
		if !whereFileMatchesRule(t, instRule, p.isTest, sourceTree) {
			continue
		}

		// Mirror the setup-phase package gate: a rule applies only when its
		// target selects this fixture's import path. This lets golden fixtures
		// prove match vs no-match against realistic deep import paths, not
		// just "main".
		if !instRule.GetTarget().Matches(p.importPath, nil) {
			continue
		}

		switch r := instRule.(type) {
		case *rule.InstStructRule:
			ruleSet.StructRules[p.sourceFile] = append(ruleSet.StructRules[p.sourceFile], r)
		case *rule.InstFileRule:
			ruleSet.FileRules = append(ruleSet.FileRules, r)
		case *rule.InstDirectiveRule:
			ruleSet.DirectiveRules[p.sourceFile] = append(ruleSet.DirectiveRules[p.sourceFile], r)
		case *rule.InstRawRule:
			ruleSet.RawRules[p.sourceFile] = append(ruleSet.RawRules[p.sourceFile], r)
		case *rule.InstFuncRule:
			ruleSet.FuncRules[p.sourceFile] = append(ruleSet.FuncRules[p.sourceFile], r)
		case *rule.InstCallRule:
			for _, file := range p.packageFiles {
				ruleSet.CallRules[file] = append(ruleSet.CallRules[file], r)
			}
		case *rule.InstLitRule:
			for _, file := range p.packageFiles {
				ruleSet.LitRules[file] = append(ruleSet.LitRules[file], r)
			}
		case *rule.InstDeclRule:
			ruleSet.DeclRules[p.sourceFile] = append(ruleSet.DeclRules[p.sourceFile], r)
		}
	}

	return ruleSet
}

func whereFileMatchesRule(t *testing.T, instRule rule.InstRule, isTest bool, tree *dst.File) bool {
	t.Helper()

	where := instRule.GetWhere()
	if where == nil || where.File == nil {
		return true
	}
	return fileFilterMatches(t, where.File, isTest, tree)
}

// fileFilterMatches reports whether a where.file predicate matches the parsed
// source. It covers the predicates exercised by golden fixtures: all-of, one-of
// and not composition, the has_func / has_struct leaves, and is_test. Filter
// compilation and match semantics are unit-tested in tool/internal/setup; this
// is a lightweight stand-in for the golden harness only.
//
// isTest reports whether the fixture is a test build, against which the is_test
// predicate is evaluated (mirrors setup.MatchContext.IsTest).
//
// Any predicate this evaluator does not model is rejected with t.Fatalf rather
// than silently treated as a match: setup.buildFile errors on such predicates,
// so silently matching here would let a fixture certify instrumentation output
// that production could never produce.
func fileFilterMatches(t *testing.T, def *rule.FilterDef, isTest bool, tree *dst.File) bool {
	t.Helper()
	// Mirror setup.buildFile's exclusivity rule: a combinator owns the node, so
	// combining it with a sibling leaf or another combinator is a build-time
	// error in production. Reject it loudly here too, so an invalid fixture
	// cannot pass the golden harness when production would refuse the rule.
	combinators := 0
	for _, present := range []bool{def.AllOf != nil, def.OneOf != nil, def.Not != nil} {
		if present {
			combinators++
		}
	}
	leaf := def.HasFunc != "" || def.HasRecv != "" || def.HasStruct != "" ||
		def.HasDirective != "" || strings.TrimSpace(def.HasPackage) != "" || def.IsTest != nil
	if combinators > 1 || (combinators == 1 && leaf) {
		t.Fatalf("golden fixture combines a where.file combinator with sibling "+
			"predicates (%+v); setup.buildFile rejects this at build time", def)
	}
	// Mirror setup.buildFile's has_recv-requires-has_func rule: has_recv on its
	// own is a build-time error in production, so reject it here too rather than
	// letting it fall through to a less specific failure.
	if def.HasRecv != "" && def.HasFunc == "" {
		t.Fatalf("golden fixture sets where.file.has_recv without has_func (%+v); "+
			"setup.buildFile rejects this at build time", def)
	}
	// Mirror setup.buildFile's presence semantics: a non-nil combinator slice
	// (including an explicit empty one-of: [] / all-of: []) is present and owns
	// the node. An empty one-of matches nothing (vacuous false); an empty all-of
	// matches vacuously true — the loop is skipped in each case.
	if def.OneOf != nil {
		for i := range def.OneOf {
			if fileFilterMatches(t, &def.OneOf[i], isTest, tree) {
				return true
			}
		}
		return false
	}
	if def.AllOf != nil {
		for i := range def.AllOf {
			if !fileFilterMatches(t, &def.AllOf[i], isTest, tree) {
				return false
			}
		}
		return true
	}
	// not is unary: it negates its single inner predicate (mirrors setup.Not).
	if def.Not != nil {
		return !fileFilterMatches(t, def.Not, isTest, tree)
	}
	switch {
	case def.HasFunc != "":
		_, ok, _ := ast.FindFuncDecl(tree, def, nil)
		return ok
	case def.HasStruct != "":
		return ast.FindStructType(tree, def.HasStruct) != nil
	case strings.TrimSpace(def.HasPackage) != "":
		// Mirror setup.PackageNameFilter: compare the declared package clause,
		// not the import path (target) and not the build's test-ness (is_test).
		// TrimSpace mirrors the production guard so whitespace-only values are
		// treated as absent, consistent with setup.buildFile.
		return tree.Name.Name == strings.TrimSpace(def.HasPackage)
	case def.IsTest != nil:
		return *def.IsTest == isTest
	default:
		t.Fatalf("golden fixture uses a where.file predicate the harness cannot "+
			"evaluate (%+v); extend fileFilterMatches to mirror setup.buildFile", def)
		return false
	}
}

func writeMatchedJSON(ruleSet *rule.InstRuleSet, testName string) {
	// Before writing we want to ensure r.ResolvedPath is set
	// otherwise ip.instrument() would not know where to look for files.
	for _, r := range ruleSet.AllFuncRules() {
		switch r.Path {
		case "":
		case testdataDir:
			// A func rule with the shared testdata path keeps its hooks in the
			// test case's own hook.go. Hooks are only looked up in the files of
			// the resolved directory, so resolve to that directory.
			r.ResolvedPath = filepath.Join(testdataDir, goldenDir, testName)
		default:
			r.ResolvedPath = r.Path
		}
	}

	for _, r := range ruleSet.FileRules {
		if r.Path != "" {
			r.ResolvedPath = r.Path
		}
	}

	matchedJSON, _ := json.Marshal([]*rule.InstRuleSet{ruleSet})
	matchedFile := util.GetMatchedRuleFile()
	os.MkdirAll(filepath.Dir(matchedFile), 0o755)
	_ = os.WriteFile(matchedFile, matchedJSON, 0o644)
}

func compileArgs(
	ctx context.Context, tempDir string, helpers []helperPkg, importPath string, sourceFiles ...string,
) []string {
	output, _ := exec.Command("go", "env", "GOTOOLDIR").Output()

	// Create importcfg file for the test
	importCfgPath := filepath.Join(tempDir, "importcfg")
	createImportCfg(ctx, importCfgPath, helpers)

	args := make([]string, 0, 11+len(sourceFiles))
	args = append(
		args,
		filepath.Join(strings.TrimSpace(string(output)), "compile"),
		"-o", filepath.Join(tempDir, compiledOutput),
		"-p", importPath,
		"-complete",
		"-buildid", buildID,
		"-importcfg", importCfgPath,
		"-pack",
	)
	return append(args, sourceFiles...)
}

// createImportCfg creates an importcfg file with standard library packages
// and any additional helper packages built for the testcase.
func createImportCfg(ctx context.Context, path string, helpers []helperPkg) {
	// Get standard library package locations
	// We'll use go list to populate common packages

	// Start with an empty config
	cfg := struct {
		PackageFile map[string]string
	}{
		PackageFile: make(map[string]string),
	}

	// Resolve common standard library packages that might be needed
	commonPkgs := []string{"fmt", "unsafe", "runtime", "strings", "io", "context"}
	for _, pkg := range commonPkgs {
		cmd := exec.CommandContext(ctx, "go", "list", "-export", "-json", pkg)
		output, err := cmd.Output()
		if err != nil {
			continue // Skip if package not found
		}

		var info struct {
			ImportPath string `json:"ImportPath"`
			Export     string `json:"Export"`
		}
		if err2 := json.Unmarshal(output, &info); err2 == nil && info.Export != "" {
			cfg.PackageFile[info.ImportPath] = info.Export
		}
	}

	// Register testcase-local helper packages
	for _, h := range helpers {
		cfg.PackageFile[h.importPath] = h.archive
	}

	// Write the importcfg file
	f, err := os.Create(path)
	if err != nil {
		return
	}
	defer f.Close()

	for importPath, archive := range cfg.PackageFile {
		fmt.Fprintf(f, "packagefile %s=%s\n", importPath, archive)
	}
}

// buildTestcaseHelpers discovers Go helper packages under <testcaseDir>/helpers/,
// compiles each one via "go list -export -json" and returns the resulting
// (importPath, archivePath) pairs so they can be added to the importcfg.
func buildTestcaseHelpers(ctx context.Context, t *testing.T, testcaseDir string) []helperPkg {
	helpersDir := filepath.Join(testcaseDir, "helpers")
	entries, readErr := os.ReadDir(helpersDir)
	if os.IsNotExist(readErr) {
		return nil
	}
	require.NoError(t, readErr, "reading helpers dir %s", helpersDir)

	var out []helperPkg
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pkgPath := "./" + filepath.ToSlash(filepath.Join(helpersDir, e.Name()))

		var stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, "go", "list", "-export", "-json", pkgPath)
		cmd.Stderr = &stderr
		listOut, listErr := cmd.Output()
		require.NoError(t, listErr, "go list -export -json %s: %s", pkgPath, stderr.String())

		var info struct {
			ImportPath string `json:"ImportPath"`
			Export     string `json:"Export"`
		}
		require.NoError(t, json.Unmarshal(listOut, &info))

		out = append(out, helperPkg{importPath: info.ImportPath, archive: info.Export})
	}
	return out
}

// buildRuntimeStub compiles testcaseDir's runtime_stub.go, if present, as a
// stand-in for the real "runtime" package, whose SuppressHooks and
// UnsuppressHooks otelc's real build adds at compile time.
func buildRuntimeStub(ctx context.Context, t *testing.T, testcaseDir, tempDir string) *helperPkg {
	t.Helper()
	stubFile := filepath.Join(testcaseDir, runtimeStubName)
	if !util.PathExists(stubFile) {
		return nil
	}

	gotooldir, err := exec.Command("go", "env", "GOTOOLDIR").Output()
	require.NoError(t, err)

	stubArchive := filepath.Join(tempDir, "runtime_stub.a")
	cmd := exec.CommandContext(
		ctx,
		filepath.Join(strings.TrimSpace(string(gotooldir)), "compile"),
		"-p", suppressHooksPackage,
		"-o", stubArchive,
		stubFile,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run(), "compiling %s: %s", stubFile, stderr.String())

	return &helperPkg{importPath: suppressHooksPackage, archive: stubArchive}
}

func verifyGoldenFiles(t *testing.T, tempDir, testName string) {
	entries, _ := os.ReadDir(filepath.Join(testdataDir, goldenDir, testName))
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), goldenExt) {
			continue
		}
		actualFile := actualFileFromGolden(t, entry.Name())
		actualBytes, err := os.ReadFile(filepath.Join(tempDir, actualFile))
		require.NoError(t, err, "read actual file %s", filepath.Join(tempDir, actualFile))

		goldenPath := filepath.Join(goldenDir, testName, entry.Name())

		// The dave/dst stringifier occasionally introduces CRLF on Windows.
		// We normalize the generated string to LF before comparing to the .gitattributes LF golden file.
		actualNorm := strings.ReplaceAll(string(actualBytes), "\r\n", "\n")
		// Line directives hold the absolute path of the original file, which
		// is in the temporary directory. Replace it so the golden files are
		// the same on all machines.
		actualNorm = strings.ReplaceAll(actualNorm, tempDir, goldenWorkDir)
		golden.Assert(t, actualNorm, goldenPath)
	}
}

// testImportPath returns the compile-time import path for a fixture. A fixture
// overrides the default "main" by placing a single-line "importpath" file in its
// golden directory, letting glob fixtures exercise realistic deep import paths
// (e.g. "example.com/acme/svc/users" matched by target "example.com/acme/**")
// instead of the trivial single-segment "main".
func testImportPath(t *testing.T, testName string) string {
	data, err := os.ReadFile(filepath.Join(testdataDir, goldenDir, testName, importPathFileName))
	if os.IsNotExist(err) {
		return mainPackage
	}
	require.NoError(t, err)
	p := strings.TrimSpace(string(data))
	require.NotEmpty(t, p, "importpath file for %q must not be empty", testName)
	return p
}

func actualFileFromGolden(t *testing.T, goldenName string) string {
	// Golden files are named: <prefix>.<actual_file_name>.golden
	// Example: func_rule_only.main.go.golden -> main.go
	nameWithoutExt := strings.TrimSuffix(goldenName, goldenExt)
	parts := strings.SplitN(nameWithoutExt, ".", 2)
	if len(parts) != 2 {
		t.Fatalf("invalid golden file name format: %s (expected: <prefix>.<filename>.golden)", goldenName)
	}
	return parts[1]
}

func TestGroupRules(t *testing.T) {
	tests := []struct {
		name          string
		ruleSet       *rule.InstRuleSet
		expectedFiles []string
		validate      func(*testing.T, map[string][]rule.InstRule)
	}{
		{
			name: "empty ruleset",
			ruleSet: &rule.InstRuleSet{
				FuncRules:   make(map[string][]*rule.InstFuncRule),
				StructRules: make(map[string][]*rule.InstStructRule),
				RawRules:    make(map[string][]*rule.InstRawRule),
			},
			expectedFiles: []string{},
		},
		{
			name: "func rules only",
			ruleSet: &rule.InstRuleSet{
				FuncRules: map[string][]*rule.InstFuncRule{
					"file1.go": {
						{InstBaseRule: rule.InstBaseRule{Name: "rule1"}},
						{InstBaseRule: rule.InstBaseRule{Name: "rule2"}},
					},
				},
				StructRules: make(map[string][]*rule.InstStructRule),
				RawRules:    make(map[string][]*rule.InstRawRule),
			},
			expectedFiles: []string{"file1.go"},
			validate: func(t *testing.T, grouped map[string][]rule.InstRule) {
				assert.Len(t, grouped["file1.go"], 2)
			},
		},
		{
			name: "struct rules only",
			ruleSet: &rule.InstRuleSet{
				FuncRules: make(map[string][]*rule.InstFuncRule),
				StructRules: map[string][]*rule.InstStructRule{
					"file2.go": {
						{InstBaseRule: rule.InstBaseRule{Name: "struct1"}},
					},
				},
				RawRules: make(map[string][]*rule.InstRawRule),
			},
			expectedFiles: []string{"file2.go"},
			validate: func(t *testing.T, grouped map[string][]rule.InstRule) {
				assert.Len(t, grouped["file2.go"], 1)
			},
		},
		{
			name: "raw rules only",
			ruleSet: &rule.InstRuleSet{
				FuncRules:   make(map[string][]*rule.InstFuncRule),
				StructRules: make(map[string][]*rule.InstStructRule),
				RawRules: map[string][]*rule.InstRawRule{
					"file3.go": {
						{InstBaseRule: rule.InstBaseRule{Name: "raw1"}},
					},
				},
			},
			expectedFiles: []string{"file3.go"},
			validate: func(t *testing.T, grouped map[string][]rule.InstRule) {
				assert.Len(t, grouped["file3.go"], 1)
			},
		},
		{
			name: "mixed rules across multiple files",
			ruleSet: &rule.InstRuleSet{
				FuncRules: map[string][]*rule.InstFuncRule{
					"file1.go": {
						{InstBaseRule: rule.InstBaseRule{Name: "func1"}},
					},
					"file2.go": {
						{InstBaseRule: rule.InstBaseRule{Name: "func2"}},
					},
				},
				StructRules: map[string][]*rule.InstStructRule{
					"file1.go": {
						{InstBaseRule: rule.InstBaseRule{Name: "struct1"}},
					},
				},
				RawRules: map[string][]*rule.InstRawRule{
					"file2.go": {
						{InstBaseRule: rule.InstBaseRule{Name: "raw1"}},
					},
				},
			},
			expectedFiles: []string{"file1.go", "file2.go"},
			validate: func(t *testing.T, grouped map[string][]rule.InstRule) {
				assert.Len(t, grouped["file1.go"], 2) // func1 + struct1
				assert.Len(t, grouped["file2.go"], 2) // func2 + raw1
			},
		},
		{
			name: "decl rules only",
			ruleSet: &rule.InstRuleSet{
				FuncRules:   make(map[string][]*rule.InstFuncRule),
				StructRules: make(map[string][]*rule.InstStructRule),
				RawRules:    make(map[string][]*rule.InstRawRule),
				DeclRules: map[string][]*rule.InstDeclRule{
					"file1.go": {
						{InstBaseRule: rule.InstBaseRule{Name: "decl1"}, Identifier: "GlobalVar"},
					},
				},
			},
			expectedFiles: []string{"file1.go"},
			validate: func(t *testing.T, grouped map[string][]rule.InstRule) {
				assert.Len(t, grouped["file1.go"], 1)
			},
		},
		{
			name: "multiple rules of same type in same file",
			ruleSet: &rule.InstRuleSet{
				FuncRules: map[string][]*rule.InstFuncRule{
					"file1.go": {
						{InstBaseRule: rule.InstBaseRule{Name: "func1"}},
						{InstBaseRule: rule.InstBaseRule{Name: "func2"}},
						{InstBaseRule: rule.InstBaseRule{Name: "func3"}},
					},
				},
				StructRules: make(map[string][]*rule.InstStructRule),
				RawRules:    make(map[string][]*rule.InstRawRule),
			},
			expectedFiles: []string{"file1.go"},
			validate: func(t *testing.T, grouped map[string][]rule.InstRule) {
				assert.Len(t, grouped["file1.go"], 3)
			},
		},
		{
			name: "call rules only",
			ruleSet: &rule.InstRuleSet{
				FuncRules:   make(map[string][]*rule.InstFuncRule),
				StructRules: make(map[string][]*rule.InstStructRule),
				RawRules:    make(map[string][]*rule.InstRawRule),
				CallRules: map[string][]*rule.InstCallRule{
					"file1.go": {
						{InstBaseRule: rule.InstBaseRule{Name: "call1"}},
					},
				},
			},
			expectedFiles: []string{"file1.go"},
			validate: func(t *testing.T, grouped map[string][]rule.InstRule) {
				assert.Len(t, grouped["file1.go"], 1)
			},
		},
		{
			name: "directive rules included in grouping",
			ruleSet: &rule.InstRuleSet{
				FuncRules:   make(map[string][]*rule.InstFuncRule),
				StructRules: make(map[string][]*rule.InstStructRule),
				RawRules:    make(map[string][]*rule.InstRawRule),
				CallRules:   make(map[string][]*rule.InstCallRule),
				DirectiveRules: map[string][]*rule.InstDirectiveRule{
					"file1.go": {
						{
							InstBaseRule: rule.InstBaseRule{Name: "directive1"},
							Directive:    "otelc:span",
							Template:     "_ = 0",
						},
					},
				},
			},
			expectedFiles: []string{"file1.go"},
		},
		{
			// Insertion order (both in the map literal below and, more
			// importantly, in Go's own randomized map iteration at runtime)
			// deliberately does not match sorted order, so this only passes
			// if groupRules actually sorts rather than happening to agree.
			name: "returned files are sorted, not insertion order",
			ruleSet: &rule.InstRuleSet{
				FuncRules:   make(map[string][]*rule.InstFuncRule),
				StructRules: make(map[string][]*rule.InstStructRule),
				RawRules:    make(map[string][]*rule.InstRawRule),
				DeclRules: map[string][]*rule.InstDeclRule{
					"zzz.go": {{InstBaseRule: rule.InstBaseRule{Name: "r_zzz"}, Identifier: "X"}},
					"aaa.go": {{InstBaseRule: rule.InstBaseRule{Name: "r_aaa"}, Identifier: "X"}},
					"mmm.go": {{InstBaseRule: rule.InstBaseRule{Name: "r_mmm"}, Identifier: "X"}},
				},
			},
			expectedFiles: []string{"aaa.go", "mmm.go", "zzz.go"},
		},
		{
			name: "rules are sorted by order, then by kind and match order",
			ruleSet: &rule.InstRuleSet{
				FuncRules: map[string][]*rule.InstFuncRule{
					"file1.go": {{InstBaseRule: rule.InstBaseRule{Name: "hook"}}},
				},
				RawRules: map[string][]*rule.InstRawRule{
					"file1.go": {
						{InstBaseRule: rule.InstBaseRule{Name: "raw_100", Order: 100}},
						{InstBaseRule: rule.InstBaseRule{Name: "raw_0_first"}},
						{InstBaseRule: rule.InstBaseRule{Name: "raw_minus_1", Order: -1}},
						{InstBaseRule: rule.InstBaseRule{Name: "raw_50", Order: 50}},
						{InstBaseRule: rule.InstBaseRule{Name: "raw_0_second"}},
					},
				},
				DirectiveRules: map[string][]*rule.InstDirectiveRule{
					"file1.go": {{InstBaseRule: rule.InstBaseRule{Name: "directive"}}},
				},
			},
			expectedFiles: []string{"file1.go"},
			validate: func(t *testing.T, grouped map[string][]rule.InstRule) {
				names := make([]string, 0, len(grouped["file1.go"]))
				for _, r := range grouped["file1.go"] {
					names = append(names, r.GetName())
				}
				assert.Equal(t, []string{
					"raw_minus_1", "hook", "raw_0_first", "raw_0_second", "directive", "raw_50", "raw_100",
				}, names)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			grouped, files := groupRules("", tt.ruleSet)

			// Check expected files are present
			for _, file := range tt.expectedFiles {
				_, found := grouped[file]
				assert.True(t, found, "expected file %s not found in grouped rules", file)
			}

			// Check no unexpected files
			assert.Len(t, grouped, len(tt.expectedFiles))

			// The second return value must be expectedFiles in sorted order.
			// expectedFiles is written in sorted order in every case above,
			// but sort a clone rather than relying on that by convention.
			wantFiles := slices.Clone(tt.expectedFiles)
			slices.Sort(wantFiles)
			if len(wantFiles) == 0 {
				assert.Empty(t, files)
			} else {
				assert.Equal(t, wantFiles, files)
			}

			if tt.validate != nil {
				tt.validate(t, grouped)
			}
		})
	}
}

func TestRsetHasMethodCallRule(t *testing.T) {
	t.Run("no call rules", func(t *testing.T) {
		rset := rule.NewInstRuleSet("example.com/p")
		assert.False(t, rsetHasMethodCallRule(rset))
	})

	t.Run("function_call rule only", func(t *testing.T) {
		rset := rule.NewInstRuleSet("example.com/p")
		rset.AddCallRule("/f.go", &rule.InstCallRule{FunctionCall: "net/http.Get"})
		assert.False(t, rsetHasMethodCallRule(rset))
	})

	t.Run("method_call rule present", func(t *testing.T) {
		rset := rule.NewInstRuleSet("example.com/p")
		rset.AddCallRule("/f.go", &rule.InstCallRule{FunctionCall: "net/http.Get"})
		rset.AddCallRule("/g.go", &rule.InstCallRule{MethodCall: "example.com/p.*Buffer.Write"})
		assert.True(t, rsetHasMethodCallRule(rset))
	})
}

func TestMethodCallMayMatch(t *testing.T) {
	t.Run("no method_call rules", func(t *testing.T) {
		assert.False(t, methodCallMayMatch(map[string][]rule.InstRule{
			"/f.go": {&rule.InstCallRule{FunctionCall: "net/http.Get", FuncName: "Get"}},
		}))
	})

	t.Run("method name absent from every file", func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "f.go")
		require.NoError(t, os.WriteFile(file, []byte("package p\n\nfunc F() {}\n"), 0o600))
		assert.False(t, methodCallMayMatch(map[string][]rule.InstRule{
			file: {&rule.InstCallRule{MethodCall: "example.com/p.*Buffer.Write", FuncName: "Write"}},
		}))
	})

	t.Run("method name present in one file", func(t *testing.T) {
		dir := t.TempDir()
		noMatch := filepath.Join(dir, "no_match.go")
		match := filepath.Join(dir, "match.go")
		require.NoError(t, os.WriteFile(noMatch, []byte("package p\n\nfunc F() {}\n"), 0o600))
		require.NoError(
			t,
			os.WriteFile(match, []byte("package p\n\nfunc G(b *bytes.Buffer) { b.Write(nil) }\n"), 0o600),
		)
		assert.True(t, methodCallMayMatch(map[string][]rule.InstRule{
			noMatch: {&rule.InstCallRule{MethodCall: "example.com/p.*Buffer.Write", FuncName: "Write"}},
			match:   {&rule.InstCallRule{MethodCall: "example.com/p.*Buffer.Write", FuncName: "Write"}},
		}))
	})

	t.Run("unreadable file falls back to true", func(t *testing.T) {
		assert.True(t, methodCallMayMatch(map[string][]rule.InstRule{
			filepath.Join(t.TempDir(), "missing.go"): {
				&rule.InstCallRule{MethodCall: "example.com/p.*Buffer.Write", FuncName: "Write"},
			},
		}))
	})
}

// TestInstrumentDefersMethodCallTypeCheck checks that instrument() skips the
// eager type-check ensureMethodCallInfo runs when no file in the package can
// match any method_call rule, and still runs it once a file plausibly can.
func TestInstrumentDefersMethodCallTypeCheck(t *testing.T) {
	methodRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "buffer_write"},
		MethodCall:   "bytes.Buffer.Write",
		ImportPath:   "bytes",
		FuncName:     "Write",
	}

	t.Run("no file can match: type-check is skipped", func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "f.go")
		require.NoError(t, os.WriteFile(file, []byte("package p\n\nfunc F() {}\n"), 0o600))

		rset := rule.NewInstRuleSet("example.com/p")
		rset.PackageName = "p"
		rset.AddCallRule(file, methodRule)

		ip := newTestPhase()
		ip.workDir = t.TempDir()
		ip.compileArgs = []string{"compile", "-p", "example.com/p", file}
		require.NoError(t, ip.instrument(t.Context(), rset))

		assert.False(t, ip.methodCallInfoLoaded, "the type-check must not run when no file can match")
	})

	t.Run("a file can match: type-check still runs", func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "f.go")
		require.NoError(t, os.WriteFile(
			file, []byte("package p\n\nimport \"bytes\"\n\nfunc F(b *bytes.Buffer) { b.Write(nil) }\n"), 0o600,
		))

		rset := rule.NewInstRuleSet("example.com/p")
		rset.PackageName = "p"
		rset.AddCallRule(file, methodRule)

		ip := newTestPhase()
		ip.workDir = t.TempDir()
		ip.compileArgs = []string{"compile", "-p", "example.com/p", file}
		require.NoError(t, ip.instrument(t.Context(), rset))

		assert.True(t, ip.methodCallInfoLoaded, "the type-check must run when a file can match")
		assert.True(t, ip.methodCallInfoSkipExprTypes,
			"a plain method_call rule with no implements/embedded-hook/append_args rule in the "+
				"rule set does not need types.Info.Types, so the type-check can skip it")
	})

	t.Run("a method_call rule alongside an append_args rule: expr types are not skipped", func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "f.go")
		require.NoError(t, os.WriteFile(file, []byte(`package p

import "bytes"

func G() []byte { return nil }

func F(b *bytes.Buffer) { b.Write(nil) }

func H() { bytes.NewBuffer(G()) }
`), 0o600))

		appendArgsRule := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "wrap_newbuffer"},
			FunctionCall: "bytes.NewBuffer",
			ImportPath:   "bytes",
			FuncName:     "NewBuffer",
			AppendArgs:   []string{"nil"},
		}
		rset := rule.NewInstRuleSet("example.com/p")
		rset.PackageName = "p"
		rset.AddCallRule(file, methodRule)
		rset.AddCallRule(file, appendArgsRule)

		ip := newTestPhase()
		ip.workDir = t.TempDir()
		ip.compileArgs = []string{"compile", "-p", "example.com/p", file}
		require.NoError(t, ip.instrument(t.Context(), rset))

		assert.True(t, ip.methodCallInfoLoaded)
		assert.False(t, ip.methodCallInfoSkipExprTypes,
			"an append_args rule in the same rule set still needs types.Info.Types")
	})
}

// TestInstrumentSkipsFilesNoRuleChanged checks that a file a call rule is
// attached to, but that has no matching call, stays in the compile command as
// it is. Setup attaches call rules to every file of a target package, so with
// a glob target that is most files of the build.
func TestInstrumentSkipsFilesNoRuleChanged(t *testing.T) {
	src := t.TempDir()
	matched := filepath.Join(src, "matched.go")
	unmatched := filepath.Join(src, "unmatched.go")
	require.NoError(t, os.WriteFile(matched, []byte(`package p

import "net/http"

func F() { _, _ = http.Get("http://example.com") }
`), 0o600))
	require.NoError(t, os.WriteFile(unmatched, []byte(`package p

func G() int { return 1 }
`), 0o600))

	r := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_get"},
		FunctionCall: "net/http.Get",
		ImportPath:   "net/http",
		FuncName:     "Get",
		Replace:      "({{ . }})",
	}
	rset := rule.NewInstRuleSet("example.com/p")
	rset.PackageName = "p"
	rset.AddCallRule(matched, r)
	rset.AddCallRule(unmatched, r)

	ip := newTestPhase()
	ip.workDir = t.TempDir()
	ip.compileArgs = []string{"compile", "-p", "example.com/p", matched, unmatched}
	require.NoError(t, ip.instrument(t.Context(), rset))

	assert.Equal(t, filepath.Join(ip.workDir, "matched.go"), ip.compileArgs[3],
		"the file with a matching call must be replaced by its instrumented copy")
	assert.Equal(t, unmatched, ip.compileArgs[4],
		"a file no rule changed must stay in the compile command as it is")
	assert.NoFileExists(t, filepath.Join(ip.workDir, "unmatched.go"))
}

func TestInstrumentMethodCallMatchesRegardlessOfFileOrder(t *testing.T) {
	src := t.TempDir()
	setup := filepath.Join(src, "a_setup.go")
	call := filepath.Join(src, "b_call.go")
	require.NoError(t, os.WriteFile(setup, []byte(`package p

import "net/http"

type Buffer struct{}

func (b *Buffer) Write(p []byte) (int, error) { return len(p), nil }

func F() { _, _ = http.Get("http://example.com") }
`), 0o600))
	require.NoError(t, os.WriteFile(call, []byte(`package p

func G(b *Buffer) { _, _ = b.Write(nil) }
`), 0o600))

	unrelatedRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_get"},
		FunctionCall: "net/http.Get",
		ImportPath:   "net/http",
		FuncName:     "Get",
		Replace:      "({{ . }})",
	}
	methodRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap_write"},
		MethodCall:   "example.com/p.*Buffer.Write",
		ImportPath:   "example.com/p",
		RecvType:     "*Buffer",
		FuncName:     "Write",
		Replace:      "({{ . }})",
	}
	rset := rule.NewInstRuleSet("example.com/p")
	rset.PackageName = "p"
	rset.AddCallRule(setup, unrelatedRule)
	rset.AddCallRule(call, methodRule)

	ip := newTestPhase()
	ip.workDir = t.TempDir()
	ip.compileArgs = []string{"compile", "-p", "example.com/p", setup, call}
	require.NoError(t, ip.instrument(t.Context(), rset))

	assert.True(t, ip.methodCallInfoLoaded)
	assert.Equal(t, filepath.Join(ip.workDir, "a_setup.go"), ip.compileArgs[3],
		"a_setup.go's own rule must still rewrite it")
	assert.Equal(t, filepath.Join(ip.workDir, "b_call.go"), ip.compileArgs[4],
		"the method_call rule must still match b_call.go even though a_setup.go was rewritten first")

	written, err := os.ReadFile(filepath.Join(ip.workDir, "b_call.go"))
	require.NoError(t, err)
	assert.Contains(t, string(written), "(b.Write(nil))")
}

func TestInstrumentFileFastSkip(t *testing.T) {
	writeSrc := func(t *testing.T, dir, name, content string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
		return p
	}

	newIP := func(t *testing.T, workDir string) *instrumentPhase {
		t.Helper()
		return &instrumentPhase{
			logger:      slog.Default(),
			workDir:     workDir,
			compileArgs: []string{"compile", "-p", "example.com/pkg", "-o", filepath.Join(workDir, "_pkg_.a")},
		}
	}

	callRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap-get"},
		FunctionCall: "net/http.Get",
		ImportPath:   "net/http",
		FuncName:     "Get",
		Replace:      "wrap({{ . }})",
	}
	litRule := &rule.InstLitRule{
		InstBaseRule:  rule.InstBaseRule{Name: "mark-transport"},
		StructLiteral: "net/http.Transport",
		ImportPath:    "net/http",
		TypeName:      "Transport",
	}

	t.Run("fast-skips non-matching call and literal rules", func(t *testing.T) {
		workDir := t.TempDir()
		src := writeSrc(t, workDir, "plain.go", "package pkg\n\nfunc Hello() int { return 1 }\n")
		ip := newIP(t, workDir)

		needsGlobals, err := ip.instrumentFile(t.Context(), src, []rule.InstRule{callRule, litRule})
		require.NoError(t, err)
		assert.False(t, needsGlobals)
		assert.Nil(t, ip.target, "fast-skipped file must not be parsed")
	})

	t.Run("does not fast-skip when OTELC_DEBUG=1", func(t *testing.T) {
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		t.Setenv(util.EnvOtelcDebug, "1")
		require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

		src := writeSrc(t, workDir, "plain.go", "package pkg\n\nfunc Hello() int { return 1 }\n")
		ip := newIP(t, workDir)

		diffDir := ip.debugArtifactDir()
		require.NoError(t, os.MkdirAll(diffDir, 0o755))
		staleDiff := filepath.Join(diffDir, "plain.go.diff")
		require.NoError(t, os.WriteFile(staleDiff, []byte("stale"), 0o644))

		needsGlobals, err := ip.instrumentFile(t.Context(), src, []rule.InstRule{callRule, litRule})
		require.NoError(t, err)
		assert.False(t, needsGlobals)
		assert.NotNil(t, ip.target, "debug mode must parse file to record no_joinpoint")
		assert.NoFileExists(t, staleDiff)
		decisions, err := os.ReadFile(filepath.Join(diffDir, "plain.go.matches.jsonl"))
		require.NoError(t, err)
		assert.Contains(t, string(decisions), `"no_joinpoint"`)
	})

	t.Run("does not skip when FuncName appears", func(t *testing.T) {
		workDir := t.TempDir()
		src := writeSrc(t, workDir, "has_get.go", "package pkg\n\nfunc Get() int { return 1 }\n")
		ip := newIP(t, workDir)

		needsGlobals, err := ip.instrumentFile(t.Context(), src, []rule.InstRule{callRule})
		require.NoError(t, err)
		assert.False(t, needsGlobals)
		assert.NotNil(t, ip.target)
	})

	t.Run("does not skip when TypeName appears", func(t *testing.T) {
		workDir := t.TempDir()
		src := writeSrc(t, workDir, "has_type.go", "package pkg\n\ntype Transport struct{}\n")
		ip := newIP(t, workDir)

		needsGlobals, err := ip.instrumentFile(t.Context(), src, []rule.InstRule{litRule})
		require.NoError(t, err)
		assert.False(t, needsGlobals)
		assert.NotNil(t, ip.target)
	})

	t.Run("does not skip when otelc directive appears", func(t *testing.T) {
		workDir := t.TempDir()
		src := writeSrc(t, workDir, "directive.go", "//otelc:ignore\npackage pkg\n\nfunc Hello() {}\n")
		ip := newIP(t, workDir)

		needsGlobals, err := ip.instrumentFile(t.Context(), src, []rule.InstRule{callRule})
		require.NoError(t, err)
		assert.False(t, needsGlobals)
		assert.NotNil(t, ip.target)
	})

	t.Run("fast-skips method_call rule when method name is absent", func(t *testing.T) {
		workDir := t.TempDir()
		src := writeSrc(t, workDir, "method.go", "package pkg\n\nfunc Hello() {}\n")
		ip := newIP(t, workDir)
		methodRule := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "method-rule"},
			MethodCall:   "database/sql.*DB.Query",
			ImportPath:   "database/sql",
			FuncName:     "Query",
			RecvType:     "*DB",
			Replace:      "wrap({{ . }})",
		}

		needsGlobals, err := ip.instrumentFile(t.Context(), src, []rule.InstRule{methodRule})
		require.NoError(t, err)
		assert.False(t, needsGlobals)
		assert.Nil(t, ip.target, "method_call rule without FuncName in source must fast-skip")
	})

	t.Run("does not skip method_call rule when method name appears", func(t *testing.T) {
		workDir := t.TempDir()
		src := writeSrc(t, workDir, "method_present.go", "package pkg\n\nfunc Query() {}\n")
		ip := newIP(t, workDir)
		methodRule := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "method-rule"},
			MethodCall:   "database/sql.*DB.Query",
			ImportPath:   "database/sql",
			FuncName:     "Query",
			RecvType:     "*DB",
			Replace:      "wrap({{ . }})",
		}

		needsGlobals, err := ip.instrumentFile(t.Context(), src, []rule.InstRule{methodRule})
		require.NoError(t, err)
		assert.False(t, needsGlobals)
		assert.NotNil(t, ip.target)
	})

	t.Run("validates invalid method_call template even when method name is absent", func(t *testing.T) {
		workDir := t.TempDir()
		src := writeSrc(t, workDir, "method_bad.go", "package pkg\n\nfunc Hello() {}\n")
		ip := newIP(t, workDir)
		methodRule := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "bad-method-rule"},
			MethodCall:   "database/sql.*DB.Query",
			ImportPath:   "database/sql",
			FuncName:     "Query",
			RecvType:     "*DB",
			Replace:      "wrap({{ . )",
		}

		needsGlobals, err := ip.instrumentFile(t.Context(), src, []rule.InstRule{methodRule})
		require.ErrorContains(t, err, "applying rule bad-method-rule")
		assert.False(t, needsGlobals)
		assert.Nil(t, ip.target)
	})

	t.Run("does not skip dot-imported function_call when FuncName appears", func(t *testing.T) {
		workDir := t.TempDir()
		src := writeSrc(
			t, workDir, "dot_import.go",
			"package pkg\n\nimport . \"net/http\"\n\nfunc F() { _, _ = Get(\"\") }\n",
		)
		ip := newIP(t, workDir)
		ip.compileArgs = append(ip.compileArgs, src)

		needsGlobals, err := ip.instrumentFile(t.Context(), src, []rule.InstRule{callRule})
		require.NoError(t, err)
		assert.False(t, needsGlobals)
		assert.NotNil(t, ip.target)
	})

	t.Run("does not skip call or lit rule with empty symbol name", func(t *testing.T) {
		workDir := t.TempDir()
		src := writeSrc(t, workDir, "empty_name.go", "package pkg\n\nfunc Hello() {}\n")
		for _, r := range []rule.InstRule{
			&rule.InstCallRule{InstBaseRule: rule.InstBaseRule{Name: "empty-call"}, ImportPath: "net/http"},
			&rule.InstLitRule{InstBaseRule: rule.InstBaseRule{Name: "empty-lit"}, ImportPath: "net/http"},
		} {
			ip := newIP(t, workDir)
			needsGlobals, err := ip.instrumentFile(t.Context(), src, []rule.InstRule{r})
			require.NoError(t, err)
			assert.False(t, needsGlobals)
			assert.NotNil(t, ip.target)
		}
	})

	t.Run("does not skip func rule", func(t *testing.T) {
		workDir := t.TempDir()
		src := writeSrc(t, workDir, "funcrule.go", "package pkg\n\nfunc Other() {}\n")
		ip := newIP(t, workDir)
		funcRule := &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "func-rule"},
			Func:         "Missing",
		}

		needsGlobals, err := ip.instrumentFile(t.Context(), src, []rule.InstRule{funcRule})
		require.ErrorContains(t, err, "can not find function Missing")
		assert.False(t, needsGlobals)
		assert.NotNil(t, ip.target)
	})

	t.Run("does not skip struct, decl, raw, or directive rules", func(t *testing.T) {
		workDir := t.TempDir()
		src := writeSrc(t, workDir, "non_skippable.go", "package pkg\n\nfunc Other() {}\n")

		for _, tc := range []struct {
			name    string
			r       rule.InstRule
			wantErr string
		}{
			{
				name:    "struct rule",
				r:       &rule.InstStructRule{InstBaseRule: rule.InstBaseRule{Name: "s"}, Struct: rule.NewStructSelector("Missing")},
				wantErr: `can not find struct "Missing"`,
			},
			{
				name:    "decl rule",
				r:       &rule.InstDeclRule{InstBaseRule: rule.InstBaseRule{Name: "d"}, Identifier: "Missing", Replace: "1"},
				wantErr: `can not find declaration "Missing"`,
			},
			{
				name:    "raw rule",
				r:       &rule.InstRawRule{InstBaseRule: rule.InstBaseRule{Name: "r"}, Func: "Missing", Raw: "_ = 1"},
				wantErr: "can not find function Missing",
			},
			{
				name: "directive rule",
				r:    &rule.InstDirectiveRule{InstBaseRule: rule.InstBaseRule{Name: "dir"}, Directive: "custom:tag", Template: "_ = 1"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ip := newIP(t, workDir)
				ip.compileArgs = append(ip.compileArgs, src)
				_, err := ip.instrumentFile(t.Context(), src, []rule.InstRule{tc.r})
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
				} else {
					require.NoError(t, err)
				}
				assert.NotNil(t, ip.target)
			})
		}
	})

	t.Run("validates invalid append_args even when target symbol is absent", func(t *testing.T) {
		workDir := t.TempDir()
		src := writeSrc(t, workDir, "plain.go", "package pkg\n\nfunc Hello() int { return 1 }\n")
		ip := newIP(t, workDir)
		invalidAppendRule := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "bad-append"},
			FunctionCall: "net/http.Get",
			ImportPath:   "net/http",
			FuncName:     "Get",
			AppendArgs:   []string{"func("},
		}

		needsGlobals, err := ip.instrumentFile(t.Context(), src, []rule.InstRule{invalidAppendRule})
		require.ErrorContains(t, err, "failed to parse append_args entry")
		require.ErrorContains(t, err, "applying rule bad-append")
		assert.Nil(t, ip.target, "fast-skipped file must not be parsed")
		assert.False(t, needsGlobals)
	})

	t.Run("validates invalid replace template even when target symbol is absent", func(t *testing.T) {
		workDir := t.TempDir()
		src := writeSrc(t, workDir, "plain.go", "package pkg\n\nfunc Hello() int { return 1 }\n")
		ip := newIP(t, workDir)
		invalidReplaceRule := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "bad-replace"},
			FunctionCall: "net/http.Get",
			ImportPath:   "net/http",
			FuncName:     "Get",
			Replace:      "wrap({{ . )",
		}

		needsGlobals, err := ip.instrumentFile(t.Context(), src, []rule.InstRule{invalidReplaceRule})
		require.Error(t, err)
		assert.False(t, needsGlobals)
	})

	t.Run("validates invalid lit rule even when target symbol is absent", func(t *testing.T) {
		workDir := t.TempDir()
		src := writeSrc(t, workDir, "plain.go", "package pkg\n\nfunc Hello() int { return 1 }\n")
		ip := newIP(t, workDir)
		invalidLitRule := &rule.InstLitRule{
			InstBaseRule:  rule.InstBaseRule{Name: "bad-lit"},
			StructLiteral: "net/http.Transport",
			ImportPath:    "net/http",
			TypeName:      "Transport",
			Field: []*rule.InstLitField{
				{Name: "Timeout", Value: "func("},
			},
		}

		needsGlobals, err := ip.instrumentFile(t.Context(), src, []rule.InstRule{invalidLitRule})
		require.ErrorContains(t, err, "failed to parse value")
		assert.False(t, needsGlobals)

		invalidPtrLit := &rule.InstLitRule{
			InstBaseRule:  rule.InstBaseRule{Name: "bad-lit-ptr"},
			StructLiteral: "net/http.Transport",
			ImportPath:    "net/http",
			TypeName:      "Transport",
			Pointer:       "wrap({{ . )",
		}
		_, err = ip.instrumentFile(t.Context(), src, []rule.InstRule{invalidPtrLit})
		require.ErrorContains(t, err, "failed to compile pointer template")

		invalidValLit := &rule.InstLitRule{
			InstBaseRule:  rule.InstBaseRule{Name: "bad-lit-val"},
			StructLiteral: "net/http.Transport",
			ImportPath:    "net/http",
			TypeName:      "Transport",
			Value:         "wrap({{ . )",
		}
		_, err = ip.instrumentFile(t.Context(), src, []rule.InstRule{invalidValLit})
		require.ErrorContains(t, err, "failed to compile value template")
	})
}

func TestCanFastSkipCallLitMatchers(t *testing.T) {
	callRule := &rule.InstCallRule{ImportPath: "net/http", FuncName: "Get"}
	methodRule := &rule.InstCallRule{
		MethodCall: "database/sql.*DB.Query",
		ImportPath: "database/sql",
		RecvType:   "*DB",
		FuncName:   "Query",
	}
	litRule := &rule.InstLitRule{ImportPath: "net/http", TypeName: "Transport"}
	for _, tt := range []struct {
		name   string
		source string
	}{
		{"qualified", `package p; import "net/http"; func f() { http.Head(""); _ = http.Client{} }`},
		{"aliased", `package p; import h "net/http"; func f() { h.Head(""); _ = &h.Client{} }`},
		{"dot import", `package p; import . "net/http"; func f() { Head(""); _ = Client{} }`},
		{"generic", `package p; import h "net/http"; func f() { h.Other[int](); _ = h.Other[int]{} }`},
		{"unqualified", `package p; func f() { Head(); _ = Client{} }`},
		{"wrong package", `package p; import "other"; func f() { other.Head(); _ = other.Client{} }`},
		{"chained", `package p; func f() { x.h.Head(); _ = x.h.Client{} }`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "source.go")
			require.NoError(t, os.WriteFile(file, []byte(tt.source), 0o600))
			skipped, _ := canFastSkipCallLit(file, []rule.InstRule{callRule, methodRule, litRule})
			require.True(t, skipped)
			root, err := ast.NewAstParser().Parse(file, 0)
			require.NoError(t, err)
			aliases := map[string]string{"http": "net/http", "h": "net/http", "other": "other"}
			dotImports := ast.DotImportedPaths(root)
			var calls, literals int
			dst.Inspect(root, func(n dst.Node) bool {
				switch node := n.(type) {
				case *dst.CallExpr:
					calls++
					assert.False(t, MatchesCallRule(node, callRule, aliases, dotImports))
					assert.False(t, (&instrumentPhase{}).matchesMethodCallRule(t.Context(), node, methodRule))
				case *dst.CompositeLit:
					literals++
					assert.False(t, MatchesLitRule(node, litRule, aliases))
				}
				return true
			})
			assert.Positive(t, calls)
			assert.Positive(t, literals)
		})
	}
}

func BenchmarkInstrumentFile_CallRuleNoMatch(b *testing.B) {
	workDir := b.TempDir()
	var sb strings.Builder
	sb.WriteString("package pkg\n\n")
	for range 100 {
		sb.WriteString("func Helper() int { return 42 }\n")
	}
	src := filepath.Join(workDir, "no_match.go")
	if err := os.WriteFile(src, []byte(sb.String()), 0o644); err != nil {
		b.Fatal(err)
	}

	rules := []rule.InstRule{
		&rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "wrap-get"},
			FunctionCall: "net/http.Get",
			ImportPath:   "net/http",
			FuncName:     "Get",
			Replace:      "wrap({{ . }})",
		},
		&rule.InstLitRule{
			InstBaseRule:  rule.InstBaseRule{Name: "mark-transport"},
			StructLiteral: "net/http.Transport",
			ImportPath:    "net/http",
			TypeName:      "Transport",
		},
	}

	ip := &instrumentPhase{
		logger:      slog.Default(),
		workDir:     workDir,
		compileArgs: []string{"compile", "-p", "example.com/pkg", "-o", filepath.Join(workDir, "_pkg_.a")},
	}

	for b.Loop() {
		ip.target = nil
		ip.parser = nil
		if _, err := ip.instrumentFile(b.Context(), src, rules); err != nil {
			b.Fatal(err)
		}
	}
}

func TestCanFastSkipCallLit_DirectiveWithCarriageReturn(t *testing.T) {
	callRule := &rule.InstCallRule{ImportPath: "net/http", FuncName: "Get"}
	for _, tt := range []struct {
		name     string
		source   string
		wantSkip bool
	}{
		{"no directive", "package p\n\nfunc f() {\n\tother()\n}\n", true},
		{"directive without cr", "package p\n\nfunc f() {\n\t//otelc:ignore\n\tother()\n}\n", false},
		{"directive with cr", "package p\n\nfunc f() {\n\t//otel\rc:ignore\n\tother()\n}\n", false},
		{"crlf without directive", "package p\r\n\r\nfunc f() {\r\n\tother()\r\n}\r\n", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "source.go")
			require.NoError(t, os.WriteFile(file, []byte(tt.source), 0o600))
			skipped, _ := canFastSkipCallLit(file, []rule.InstRule{callRule})
			require.Equal(t, tt.wantSkip, skipped)
		})
	}
}

func BenchmarkInstrumentFile_MethodCallRuleNoMatch(b *testing.B) {
	workDir := b.TempDir()
	var sb strings.Builder
	sb.WriteString("package pkg\n\n")
	for i := range 40 {
		fmt.Fprintf(&sb, "func Helper%d(x int) int { return x + %d }\n", i, i)
	}
	src := filepath.Join(workDir, "no_match.go")
	if err := os.WriteFile(src, []byte(sb.String()), 0o600); err != nil {
		b.Fatal(err)
	}

	rules := []rule.InstRule{
		&rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "wrap-zap-debug"},
			MethodCall:   "go.uber.org/zap.(*Logger).Debug",
			ImportPath:   "go.uber.org/zap",
			RecvType:     "*Logger",
			FuncName:     "Debug",
			Replace:      "wrap({{ .Call }})",
		},
	}

	ip := &instrumentPhase{
		logger:      slog.Default(),
		workDir:     workDir,
		compileArgs: []string{"compile", "-p", "example.com/pkg", "-o", filepath.Join(workDir, "_pkg_.a")},
	}

	b.ReportAllocs()
	for b.Loop() {
		ip.target = nil
		ip.parser = nil
		if _, err := ip.instrumentFile(b.Context(), src, rules); err != nil {
			b.Fatal(err)
		}
	}
}
