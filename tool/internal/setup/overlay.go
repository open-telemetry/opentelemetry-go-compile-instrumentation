// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/pkgload"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	otelcImportsFile        = "otelc.imports.go"
	otelcImportsTestFile    = "otelc_imports_test.go"
	otelcImportsExtTestFile = "otelc_imports_ext_test.go"
	otelcOverlayFile        = "overlay.json"
	otelcImportsDir         = "imports"
	overlayHashPrefixBytes  = 8
	overlayDirPerm          = 0o750
	overlayTemplateLines    = 7
)

type importCollectState struct {
	graph   map[string][]string
	methods *methodCheck
}

type overlayTargetKey struct {
	dir      string
	pkgName  string
	fileName string
}

type importOverlayPlan struct {
	overlayTargets     map[overlayTargetKey][]string
	fileTargetImports  map[string][]string
	userOverlayReplace map[string]string
	userOverlayPath    string
	changeDir          string
}

type newImportRecord struct {
	ruleName   string
	targetPkg  string
	targetDir  string
	pkgName    string
	importPath string
	isTest     bool
}

type pkgDirVariantKey struct {
	dir     string
	pkgName string
	isTest  bool
}

func generatedOverlayPath() string {
	path := util.GetBuildTemp(otelcOverlayFile)
	if !util.PathExists(path) {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return abs
}

func (sp *setupPhase) planRuleAddedImports(
	ctx context.Context,
	buildPkgs []*packages.Package,
	allPkgs []*packages.Package,
	matched []*rule.InstRuleSet,
) (*importOverlayPlan, error) {
	userFlag := effectiveOverlayFlag(subcmdBuild, sp.buildFlags, os.Getenv("GOFLAGS"))
	changeDir := buildDir(subcmdBuild, sp.buildFlags)
	plan := &importOverlayPlan{
		overlayTargets:    make(map[overlayTargetKey][]string),
		fileTargetImports: make(map[string][]string),
		userOverlayPath:   userFlag.path,
		changeDir:         changeDir,
	}
	if len(matched) == 0 {
		return plan, nil
	}

	userReplace, err := loadUserOverlay(userFlag.path)
	if err != nil {
		return nil, err
	}
	plan.userOverlayReplace = userReplace
	reverseOverlay := reverseOverlayMap(userReplace, changeDir)

	records, err := sp.collectNewImportRecords(ctx, allPkgs, matched, reverseOverlay)
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return plan, nil
	}

	if err = sp.rejectModCacheAddedImports(ctx, records); err != nil {
		return nil, err
	}
	if err = sp.checkUnresolvedAddedImports(ctx, allPkgs, records); err != nil {
		return nil, err
	}

	populateImportPlan(plan, buildPkgs, records)
	return plan, nil
}

func (sp *setupPhase) collectNewImportRecords(
	ctx context.Context,
	allPkgs []*packages.Package,
	matched []*rule.InstRuleSet,
	reverseOverlay map[string]string,
) ([]newImportRecord, error) {
	dirImports := indexDirImports(allPkgs)
	graph := make(map[string][]string)
	addImportGraph(graph, allPkgs)
	addedByPkg := collectRuleImports(matched)
	state := &importCollectState{
		graph:   graph,
		methods: newMethodCheck(sp, graph, addedByPkg, allPkgs),
	}

	var records []newImportRecord
	for _, set := range matched {
		pkgDir := resolveRuleSetDir(set, allPkgs, reverseOverlay)
		if pkgDir == "" {
			continue
		}
		pkgName := resolveRuleSetPkgName(set, allPkgs, pkgDir)
		if pkgName == "" {
			continue
		}
		existing := existingDirectImports(sp.pkgImports, dirImports, set, pkgDir)
		setRecords, err := sp.collectTargetNewImports(ctx, ruleSetTarget{
			set:      set,
			pkgDir:   pkgDir,
			pkgName:  pkgName,
			existing: existing,
		}, state)
		if err != nil {
			return nil, err
		}
		records = append(records, setRecords...)
	}
	return records, nil
}

type ruleSetTarget struct {
	set      *rule.InstRuleSet
	pkgDir   string
	pkgName  string
	existing map[string]struct{}
}

func (sp *setupPhase) collectTargetNewImports(
	ctx context.Context,
	target ruleSetTarget,
	state *importCollectState,
) ([]newImportRecord, error) {
	set := target.set
	var records []newImportRecord
	seen := make(map[string]struct{})
	addRecord := func(ruleName, impPath string) {
		if impPath == "" || impPath == "C" || impPath == unsafePackageName || impPath == set.ModulePath {
			return
		}
		if _, already := target.existing[impPath]; already {
			return
		}
		if _, dup := seen[impPath]; dup {
			return
		}
		seen[impPath] = struct{}{}
		records = append(records, newImportRecord{
			ruleName:   ruleName,
			targetPkg:  set.ModulePath,
			targetDir:  target.pkgDir,
			pkgName:    target.pkgName,
			importPath: impPath,
			isTest:     set.IsTest,
		})
	}

	singleAdded := collectRuleImports([]*rule.InstRuleSet{set})
	for _, ri := range singleAdded[set.ModulePath] {
		applies, err := sp.ruleImportApplies(ctx, state, set.ModulePath, ri)
		if err != nil {
			return nil, err
		}
		if applies {
			addRecord(ri.rule, ri.path)
		}
	}

	for _, fr := range set.FileRules {
		if fr.Path == util.InternalPath {
			continue
		}
		imps, err := sp.fileRuleSourceImports(fr)
		if err != nil {
			return nil, err
		}
		for _, imp := range imps {
			addRecord(fr.Name, imp)
		}
	}
	return records, nil
}

func (sp *setupPhase) ruleImportApplies(
	ctx context.Context,
	state *importCollectState,
	pkg string,
	ri *addedImport,
) (bool, error) {
	if ri.method != nil {
		return state.methods.adds(ctx, pkg, ri)
	}
	if ri.match != nil && len(state.graph[pkg]) == 0 {
		return true, nil
	}
	return sp.addsImport(state.graph, pkg, ri)
}

func (sp *setupPhase) rejectModCacheAddedImports(ctx context.Context, records []newImportRecord) error {
	modCache, err := resolveGoModCache(ctx, buildDir(subcmdBuild, sp.buildFlags))
	if err != nil || modCache == "" {
		return err
	}
	for _, rec := range records {
		if isUnderDir(rec.targetDir, modCache) {
			return ex.Newf(
				"rule %q adds compile-time import %q to package %q in module cache (%s): "+
					"rules cannot add compile-time imports to module cache or GOTOOLCHAIN packages. "+
					"Use //go:linkname instead",
				rec.ruleName, rec.importPath, rec.targetPkg, rec.targetDir,
			)
		}
	}
	return nil
}

func (sp *setupPhase) checkUnresolvedAddedImports(
	ctx context.Context,
	allPkgs []*packages.Package,
	records []newImportRecord,
) error {
	known := make(map[string]struct{})
	packages.Visit(allPkgs, nil, func(pkg *packages.Package) {
		if pkg.PkgPath != "" {
			known[pkg.PkgPath] = struct{}{}
		}
	})
	for key := range sp.pkgImports {
		if key.importPath != "" {
			known[key.importPath] = struct{}{}
		}
	}

	missingByPath := make(map[string]newImportRecord)
	for _, rec := range records {
		if _, ok := known[rec.importPath]; ok {
			continue
		}
		if _, seen := missingByPath[rec.importPath]; !seen {
			missingByPath[rec.importPath] = rec
		}
	}
	if len(missingByPath) == 0 {
		return nil
	}

	missing := slices.Sorted(maps.Keys(missingByPath))
	loaded, err := pkgload.LoadPackages(ctx, packages.NeedName, sp.buildFlags, false, missing...)
	if err != nil {
		rec := missingByPath[missing[0]]
		return ex.Wrapf(err, "rule %q adds unresolved import %q to package %q",
			rec.ruleName, rec.importPath, rec.targetPkg)
	}
	for _, pkg := range loaded {
		if len(pkg.Errors) == 0 {
			continue
		}
		rec, ok := missingByPath[pkg.PkgPath]
		if !ok {
			rec = missingByPath[missing[0]]
		}
		return ex.Newf("rule %q adds unresolved import %q to package %q: %v",
			rec.ruleName, rec.importPath, rec.targetPkg, pkg.Errors[0])
	}
	return nil
}

func populateImportPlan(
	plan *importOverlayPlan,
	buildPkgs []*packages.Package,
	records []newImportRecord,
) {
	fileTargetDirs := make(map[string]struct{})
	for _, pkg := range buildPkgs {
		if pkg.PkgPath == pkgload.CommandLineArgumentsPackage {
			if dir := pkgload.PackageDir(pkg); dir != "" {
				fileTargetDirs[filepath.Clean(dir)] = struct{}{}
			}
		}
	}

	normalByDir := make(map[string]map[string]struct{})
	for _, rec := range records {
		if _, isFileTarget := fileTargetDirs[rec.targetDir]; isFileTarget {
			plan.fileTargetImports[rec.targetDir] = appendUniqueSorted(
				plan.fileTargetImports[rec.targetDir],
				rec.importPath,
			)
			continue
		}
		if !rec.isTest {
			key := overlayTargetKey{dir: rec.targetDir, pkgName: rec.pkgName, fileName: otelcImportsFile}
			plan.overlayTargets[key] = appendUniqueSorted(plan.overlayTargets[key], rec.importPath)
			if normalByDir[rec.targetDir] == nil {
				normalByDir[rec.targetDir] = make(map[string]struct{})
			}
			normalByDir[rec.targetDir][rec.importPath] = struct{}{}
		}
	}

	for _, rec := range records {
		if !rec.isTest {
			continue
		}
		if _, isFileTarget := fileTargetDirs[rec.targetDir]; isFileTarget {
			continue
		}
		fileName := otelcImportsTestFile
		if strings.HasSuffix(rec.pkgName, "_test") {
			fileName = otelcImportsExtTestFile
		} else if _, covered := normalByDir[rec.targetDir][rec.importPath]; covered {
			continue
		}
		key := overlayTargetKey{dir: rec.targetDir, pkgName: rec.pkgName, fileName: fileName}
		plan.overlayTargets[key] = appendUniqueSorted(plan.overlayTargets[key], rec.importPath)
	}
}

func writeImportOverlay(plan *importOverlayPlan) (string, error) {
	overlayPath := util.GetBuildTemp(otelcOverlayFile)
	importsRoot := util.GetBuildTemp(otelcImportsDir)

	if plan == nil || len(plan.overlayTargets) == 0 {
		if err := os.Remove(overlayPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", ex.Wrapf(err, "removing stale overlay %s", overlayPath)
		}
		if err := os.RemoveAll(importsRoot); err != nil {
			return "", ex.Wrapf(err, "removing stale overlay imports %s", importsRoot)
		}
		return "", nil
	}

	replace := maps.Clone(plan.userOverlayReplace)
	if replace == nil {
		var loadErr error
		replace, loadErr = loadUserOverlay(plan.userOverlayPath)
		if loadErr != nil {
			return "", loadErr
		}
	}

	if err := os.RemoveAll(importsRoot); err != nil {
		return "", ex.Wrapf(err, "cleaning overlay imports %s", importsRoot)
	}

	canonicalUserKeys := make(map[string]string, len(replace))
	for k := range replace {
		canonicalUserKeys[resolveCanonicalPath(resolveOverlayEntryPath(k, plan.changeDir))] = k
	}

	keys := slices.SortedFunc(maps.Keys(plan.overlayTargets), compareOverlayTargetKey)
	for _, key := range keys {
		absVirtual := filepath.Join(key.dir, key.fileName)
		if existingKey, conflict := canonicalUserKeys[resolveCanonicalPath(absVirtual)]; conflict {
			return "", ex.Newf(
				"user overlay already defines %s, which conflicts with generated rule imports (%s)",
				existingKey, absVirtual,
			)
		}
		virtualPath := overlayVirtualPath(key.dir, key.fileName, plan.changeDir)
		genPath, writeErr := writeOverlayImportsFile(importsRoot, key, plan.overlayTargets[key])
		if writeErr != nil {
			return "", writeErr
		}
		replace[virtualPath] = genPath
	}

	content, err := json.Marshal(goOverlay{Replace: replace})
	if err != nil {
		return "", ex.Wrapf(err, "marshaling overlay %s", overlayPath)
	}
	if err = os.MkdirAll(filepath.Dir(overlayPath), overlayDirPerm); err != nil {
		return "", ex.Wrapf(err, "creating overlay directory for %s", overlayPath)
	}
	if err = util.WriteFileAtomic(overlayPath, content); err != nil {
		return "", ex.Wrapf(err, "writing overlay %s", overlayPath)
	}
	absPath, err := filepath.Abs(overlayPath)
	if err != nil {
		return "", ex.Wrapf(err, "resolving absolute overlay path %s", overlayPath)
	}
	return absPath, nil
}

func writeOverlayImportsFile(importsRoot string, key overlayTargetKey, importPaths []string) (string, error) {
	sum := sha256.Sum256([]byte(key.dir + "\x00" + key.fileName))
	dirHash := hex.EncodeToString(sum[:overlayHashPrefixBytes])
	dst := filepath.Join(importsRoot, dirHash, key.fileName)

	lines := make([]string, 0, len(importPaths)+overlayTemplateLines)
	lines = append(lines,
		"// Code generated by otelc. DO NOT EDIT.",
		"",
		"package "+key.pkgName,
		"",
		"import (",
	)
	for _, imp := range importPaths {
		lines = append(lines, "\t_ "+strconv.Quote(imp))
	}
	lines = append(lines, ")", "")

	if err := os.MkdirAll(filepath.Dir(dst), overlayDirPerm); err != nil {
		return "", ex.Wrapf(err, "creating overlay imports directory %s", filepath.Dir(dst))
	}
	if err := util.WriteFileAtomic(dst, []byte(strings.Join(lines, "\n"))); err != nil {
		return "", ex.Wrapf(err, "writing overlay imports file %s", dst)
	}
	absDst, err := filepath.Abs(dst)
	if err != nil {
		return "", ex.Wrapf(err, "resolving absolute overlay imports path %s", dst)
	}
	return absDst, nil
}

func loadUserOverlay(overlayPath string) (map[string]string, error) {
	replace := make(map[string]string)
	if overlayPath == "" {
		return replace, nil
	}
	absOverlay, err := filepath.Abs(filepath.Clean(overlayPath))
	if err != nil {
		return nil, ex.Wrapf(err, "resolving user overlay %s", overlayPath)
	}
	root, err := os.OpenRoot(filepath.Dir(absOverlay))
	if err != nil {
		return nil, ex.Wrapf(err, "opening user overlay directory for %s", overlayPath)
	}
	defer func() { _ = root.Close() }()

	data, err := root.ReadFile(filepath.Base(absOverlay))
	if err != nil {
		return nil, ex.Wrapf(err, "reading user overlay %s", overlayPath)
	}
	var ov goOverlay
	if err = json.Unmarshal(data, &ov); err != nil {
		return nil, ex.Wrapf(err, "parsing user overlay %s", overlayPath)
	}
	maps.Copy(replace, ov.Replace)
	return replace, nil
}

func reverseOverlayMap(replace map[string]string, baseDir string) map[string]string {
	rev := make(map[string]string, len(replace))
	for from, to := range replace {
		if to == "" {
			continue
		}
		absFrom := resolveOverlayEntryPath(from, baseDir)
		absTo := resolveOverlayEntryPath(to, baseDir)
		rev[absTo] = absFrom
		rev[resolveCanonicalPath(absTo)] = absFrom
	}
	return rev
}

func overlayVirtualPath(dir, fileName, changeDir string) string {
	if changeDir != "" {
		if rel, err := filepath.Rel(resolveCanonicalPath(changeDir), resolveCanonicalPath(dir)); err == nil {
			return filepath.Join(rel, fileName)
		}
	}
	return filepath.Join(dir, fileName)
}

func resolveOverlayEntryPath(path, baseDir string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	if baseDir != "" {
		baseAbs, err := filepath.Abs(baseDir)
		if err == nil {
			return filepath.Clean(filepath.Join(baseAbs, path))
		}
		return filepath.Clean(filepath.Join(baseDir, path))
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return abs
}

func indexDirImports(pkgs []*packages.Package) map[pkgDirVariantKey]map[string]struct{} {
	result := make(map[pkgDirVariantKey]map[string]struct{})
	packages.Visit(pkgs, nil, func(pkg *packages.Package) {
		if len(pkg.Errors) > 0 || len(pkg.GoFiles) == 0 {
			return
		}
		key := pkgDirVariantKey{
			dir:     filepath.Clean(filepath.Dir(pkg.GoFiles[0])),
			pkgName: pkg.Name,
			isTest:  pkg.ForTest != "",
		}
		imps := result[key]
		if imps == nil {
			imps = make(map[string]struct{}, len(pkg.Imports))
			result[key] = imps
		}
		for impPath, impPkg := range pkg.Imports {
			imps[impPath] = struct{}{}
			if impPkg != nil && impPkg.PkgPath != "" {
				imps[impPkg.PkgPath] = struct{}{}
			}
		}
	})
	return result
}

func existingDirectImports(
	pkgImports map[pkgImportKey]map[string]struct{},
	dirImports map[pkgDirVariantKey]map[string]struct{},
	set *rule.InstRuleSet,
	pkgDir string,
) map[string]struct{} {
	merged := make(map[string]struct{})
	if imps, ok := pkgImports[pkgImportKey{
		importPath: set.ModulePath,
		isTest:     set.IsTest,
		dir:        pkgDir,
	}]; ok {
		maps.Copy(merged, imps)
	}
	if imps, ok := dirImports[pkgDirVariantKey{
		dir:     pkgDir,
		pkgName: set.PackageName,
		isTest:  set.IsTest,
	}]; ok {
		maps.Copy(merged, imps)
	}
	return merged
}

func resolveRuleSetDir(
	set *rule.InstRuleSet,
	allPkgs []*packages.Package,
	reverseOverlay map[string]string,
) string {
	if set.ModulePath != mainPackagePath {
		var found string
		packages.Visit(allPkgs, nil, func(pkg *packages.Package) {
			if found != "" || pkg.PkgPath != set.ModulePath || (pkg.ForTest != "") != set.IsTest {
				return
			}
			if dir := pkgload.PackageDir(pkg); dir != "" {
				found = filepath.Clean(dir)
			}
		})
		if found != "" {
			return found
		}
	}
	if sample := sampleRuleSetFile(set); sample != "" {
		if orig, ok := reverseOverlay[filepath.Clean(sample)]; ok {
			return filepath.Clean(filepath.Dir(orig))
		}
		return filepath.Clean(filepath.Dir(sample))
	}
	if set.PackageDir != "" {
		return filepath.Clean(set.PackageDir)
	}
	return ""
}

func resolveRuleSetPkgName(set *rule.InstRuleSet, allPkgs []*packages.Package, pkgDir string) string {
	if set.PackageName != "" {
		return set.PackageName
	}
	var found string
	packages.Visit(allPkgs, nil, func(pkg *packages.Package) {
		if found != "" || (pkg.ForTest != "") != set.IsTest {
			return
		}
		if dir := pkgload.PackageDir(pkg); dir != "" && filepath.Clean(dir) == pkgDir && pkg.Name != "" {
			found = pkg.Name
		}
	})
	return found
}

func sampleRuleSetFile(set *rule.InstRuleSet) string {
	for file := range set.RawRules {
		return file
	}
	for file := range set.FuncRules {
		return file
	}
	for file := range set.StructRules {
		return file
	}
	for file := range set.CallRules {
		return file
	}
	for file := range set.LitRules {
		return file
	}
	for file := range set.DirectiveRules {
		return file
	}
	for file := range set.DeclRules {
		return file
	}
	return ""
}

func resolveGoModCache(ctx context.Context, dir string) (string, error) {
	if env := strings.TrimSpace(os.Getenv("GOMODCACHE")); env != "" {
		return filepath.Clean(env), nil
	}
	cmd := exec.CommandContext(ctx, "go", "env", "-json=false", "GOMODCACHE")
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		return "", ex.Wrapf(err, "running go env GOMODCACHE")
	}
	return filepath.Clean(strings.TrimSpace(string(out))), nil
}

func appendUniqueSorted(items []string, value string) []string {
	if slices.Contains(items, value) {
		return items
	}
	items = append(items, value)
	slices.Sort(items)
	return items
}

func compareOverlayTargetKey(a, b overlayTargetKey) int {
	return cmp.Or(
		cmp.Compare(a.dir, b.dir),
		cmp.Compare(a.fileName, b.fileName),
		cmp.Compare(a.pkgName, b.pkgName),
	)
}
