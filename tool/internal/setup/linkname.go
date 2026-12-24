// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	goast "go/ast"
	gobuild "go/build"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/imports"
	"go.opentelemetry.io/otelc/tool/internal/pkgload"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	// linknameArgCount is the argument count of a two-argument //go:linkname
	// directive: //go:linkname localname importpath.name.
	linknameArgCount = 2

	linknameDirectivePrefix = "//go:linkname"
	noescapeDirective       = "//go:noescape"
	linknameCImport         = "C"
	linknameFuncLabel       = "func"

	linknameLoadMode = packages.NeedName |
		packages.NeedFiles |
		packages.NeedModule |
		packages.NeedTypes |
		packages.NeedTypesSizes |
		packages.NeedSyntax |
		packages.NeedImports |
		packages.NeedDeps

	// linknameCmdLineSyntaxMode loads command-line file targets without NeedTypes
	// so they can be type-checked against the same loaded package map (byPath)
	// as bridge imports and target packages.
	linknameCmdLineSyntaxMode = packages.NeedName |
		packages.NeedFiles |
		packages.NeedModule |
		packages.NeedTypesSizes |
		packages.NeedSyntax |
		packages.NeedImports |
		packages.NeedDeps
)

type linknameKind uint8

const (
	linknameFunc linknameKind = iota
	linknameVar
)

type linknameHostKey struct {
	importPath string
	isTest     bool
	mainDir    string
}

func (k linknameHostKey) isTestHost() bool {
	return k.isTest || strings.HasSuffix(k.importPath, "_test")
}

type linknameTarget struct {
	pkg string
	sym string
}

type linknameCheck struct {
	ruleName    string
	sourceFile  string
	line        int
	localName   string
	target      linknameTarget
	kind        linknameKind
	hasNoescape bool
	declIdent   *goast.Ident
}

type linknameHostBundle struct {
	host    linknameHostKey
	pkgName string
	fset    *token.FileSet
	files   []*goast.File
	imports []string
	checks  []*linknameCheck
}

type linknameDeclInfo struct {
	kind        linknameKind
	hasNoescape bool
	declIdent   *goast.Ident
	pos         token.Pos
}

type linknameDirective struct {
	localName string
	target    linknameTarget
}

type linknameLoadedPackages struct {
	byPath   map[string]*packages.Package
	hostPkgs map[linknameHostKey]*packages.Package
}

type parsedAddFile struct {
	host     linknameHostKey
	pkgName  string
	srcPath  string
	data     []byte
	fr       *rule.InstFileRule
	parsed   *goast.File
	checks   []*linknameCheck
	deferred bool
}

func (sp *setupPhase) resolveAndValidateLinknames(
	ctx context.Context,
	matched []*rule.InstRuleSet,
	allPkgs []*packages.Package,
) error {
	bundles, err := sp.collectLinknameBundles(matched)
	if err != nil {
		return err
	}
	varSets := collectExposeVarSets(matched)
	if len(bundles) == 0 && len(varSets) == 0 {
		return nil
	}

	var hookPkgPaths []string
	if len(varSets) > 0 {
		hookPkgPaths = collectHookPackagesForExposeVars(matched, allPkgs)
	}

	typeCtx := types.NewContext()
	mainTargets := resolveMainPackageTargets(allPkgs)
	loaded, err := sp.loadLinknamePackages(ctx, linknameLoadRequest{
		bundles:      bundles,
		varSets:      varSets,
		hookPkgPaths: hookPkgPaths,
		allPkgs:      allPkgs,
		mainTargets:  mainTargets,
	}, typeCtx)
	if err != nil {
		return err
	}

	synthetic, err := resolveExposeVars(varSets, loaded, typeCtx)
	if err != nil {
		return err
	}

	for _, bundle := range bundles {
		if err = validateBundleLinknames(bundle, loaded, typeCtx, synthetic); err != nil {
			return err
		}
	}
	return sp.validateHookPkgExposeVarLinknames(hookPkgPaths, loaded, synthetic)
}

// validateAddFileLinknames is a test helper for resolveAndValidateLinknames. It
// validates add_file bridges and hook stubs, and fills expose_vars ResolvedVars.
func (sp *setupPhase) validateAddFileLinknames(
	ctx context.Context,
	matched []*rule.InstRuleSet,
	allPkgs []*packages.Package,
) error {
	return sp.resolveAndValidateLinknames(ctx, matched, allPkgs)
}

func (sp *setupPhase) collectLinknameBundles(matched []*rule.InstRuleSet) ([]*linknameHostBundle, error) {
	bctx := sp.getBuildContext()
	sharedFset := token.NewFileSet()
	seenRules := make(map[string]struct{})
	var candidates []parsedAddFile
	hostsWithChecks := make(map[linknameHostKey]bool)

	for _, rs := range matched {
		if rs == nil || len(rs.FileRules) == 0 {
			continue
		}
		host := ruleSetHostKey(rs)
		for _, fr := range rs.FileRules {
			if fr == nil || fr.Path == util.InternalPath {
				continue
			}
			dedupKey := dedupRuleFileKey(host, fr)
			if _, ok := seenRules[dedupKey]; ok {
				continue
			}
			seenRules[dedupKey] = struct{}{}

			af, keep, err := inspectCandidateAddFile(bctx, sharedFset, host, fr)
			if err != nil {
				return nil, err
			}
			if !keep {
				continue
			}
			af.pkgName = rs.PackageName
			if len(af.checks) > 0 {
				hostsWithChecks[host] = true
			}
			candidates = append(candidates, af)
		}
	}

	if len(hostsWithChecks) == 0 {
		return nil, nil
	}
	return assembleHostBundles(bctx, sharedFset, candidates, hostsWithChecks)
}

func dedupRuleFileKey(host linknameHostKey, fr *rule.InstFileRule) string {
	testFlag := "0"
	if host.isTest {
		testFlag = "1"
	}
	return host.importPath + "\x00" + testFlag + "\x00" + host.mainDir + "\x00" + fr.ResolvedPath + "\x00" + fr.File
}

func inspectCandidateAddFile(
	bctx *gobuild.Context,
	fset *token.FileSet,
	host linknameHostKey,
	fr *rule.InstFileRule,
) (parsedAddFile, bool, error) {
	srcPath, data, err := imports.ReadFileRuleSource(fr)
	if err != nil {
		return parsedAddFile{}, false, err
	}
	// Defer constraint checks and AST parsing unless at least one matching
	// add_file declares a //go:linkname directive for that host package.
	if !bytes.Contains(data, []byte(linknameDirectivePrefix)) {
		return parsedAddFile{
			host:     host,
			srcPath:  srcPath,
			data:     data,
			fr:       fr,
			deferred: true,
		}, true, nil
	}

	match, err := ast.MatchFileConstraints(bctx, fr.ResolvedPath, fr.File, data)
	if err != nil {
		return parsedAddFile{}, false, ex.Wrapf(err, "matching build constraints for %s", srcPath)
	}
	if !match {
		return parsedAddFile{}, false, nil
	}

	stripped := ast.StripBuildIgnoreTag(string(data))
	parsed, err := parser.ParseFile(fset, srcPath, stripped, parser.ParseComments)
	if err != nil {
		return parsedAddFile{}, false, ex.Wrapf(err, "parsing rule source file %s", srcPath)
	}
	af := parsedAddFile{
		host:    host,
		srcPath: srcPath,
		data:    data,
		fr:      fr,
		parsed:  parsed,
	}

	decls := collectTopLevelBodylessDecls(parsed)
	if len(decls) == 0 {
		return af, true, nil
	}
	ruleName := fr.Name
	if ruleName == "" {
		ruleName = fr.File
	}
	for _, dir := range parseFileLinknameDirectives(parsed) {
		decl, ok := decls[dir.localName]
		if !ok {
			continue
		}
		af.checks = append(af.checks, &linknameCheck{
			ruleName:    ruleName,
			sourceFile:  srcPath,
			line:        fset.Position(decl.pos).Line,
			localName:   dir.localName,
			target:      dir.target,
			kind:        decl.kind,
			hasNoescape: decl.hasNoescape,
			declIdent:   decl.declIdent,
		})
	}
	return af, true, nil
}

func assembleHostBundles(
	bctx *gobuild.Context,
	sharedFset *token.FileSet,
	candidates []parsedAddFile,
	hostsWithChecks map[linknameHostKey]bool,
) ([]*linknameHostBundle, error) {
	bundleMap := make(map[linknameHostKey]*linknameHostBundle, len(hostsWithChecks))
	bundleOrder := make([]linknameHostKey, 0, len(hostsWithChecks))
	for _, af := range candidates {
		if !hostsWithChecks[af.host] {
			continue
		}
		if af.deferred {
			parsed, active, err := parseDeferredSiblingFile(bctx, sharedFset, af)
			if err != nil {
				return nil, err
			}
			if !active {
				continue
			}
			af.parsed = parsed
		}

		bundle, ok := bundleMap[af.host]
		if !ok {
			bundle = &linknameHostBundle{
				host:    af.host,
				pkgName: af.pkgName,
				fset:    sharedFset,
			}
			bundleMap[af.host] = bundle
			bundleOrder = append(bundleOrder, af.host)
		}
		if bundle.pkgName == "" && af.pkgName != "" {
			bundle.pkgName = af.pkgName
		}

		sanitized := sanitizeFileForSignatureCheck(af.parsed)
		bundle.files = append(bundle.files, sanitized)
		for _, imp := range sanitized.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if impPath != "" && impPath != linknameCImport && impPath != unsafePackageName {
				bundle.imports = append(bundle.imports, impPath)
			}
		}
		bundle.checks = append(bundle.checks, af.checks...)
	}

	result := make([]*linknameHostBundle, 0, len(bundleOrder))
	for _, key := range bundleOrder {
		result = append(result, bundleMap[key])
	}
	return result, nil
}

func parseDeferredSiblingFile(
	bctx *gobuild.Context,
	fset *token.FileSet,
	af parsedAddFile,
) (*goast.File, bool, error) {
	match, err := ast.MatchFileConstraints(bctx, af.fr.ResolvedPath, af.fr.File, af.data)
	if err != nil {
		return nil, false, ex.Wrapf(err, "matching build constraints for %s", af.srcPath)
	}
	if !match {
		return nil, false, nil
	}
	stripped := ast.StripBuildIgnoreTag(string(af.data))
	parsed, err := parser.ParseFile(fset, af.srcPath, stripped, parser.ParseComments)
	if err != nil {
		return nil, false, ex.Wrapf(err, "parsing rule source file %s", af.srcPath)
	}
	return parsed, true, nil
}

func collectTopLevelBodylessDecls(file *goast.File) map[string]linknameDeclInfo {
	decls := make(map[string]linknameDeclInfo)
	for _, d := range file.Decls {
		switch decl := d.(type) {
		case *goast.FuncDecl:
			if decl.Recv != nil || decl.Body != nil || decl.Name == nil || decl.Name.Name == "_" {
				continue
			}
			decls[decl.Name.Name] = linknameDeclInfo{
				kind:        linknameFunc,
				hasNoescape: hasNoescapeDirective(decl.Doc),
				declIdent:   decl.Name,
				pos:         decl.Pos(),
			}
		case *goast.GenDecl:
			if decl.Tok != token.VAR {
				continue
			}
			for _, spec := range decl.Specs {
				vs, ok := spec.(*goast.ValueSpec)
				if !ok || len(vs.Values) > 0 {
					continue
				}
				for _, name := range vs.Names {
					if name == nil || name.Name == "_" {
						continue
					}
					decls[name.Name] = linknameDeclInfo{
						kind:      linknameVar,
						declIdent: name,
						pos:       name.Pos(),
					}
				}
			}
		}
	}
	return decls
}

func sanitizeFileForSignatureCheck(file *goast.File) *goast.File {
	decls := make([]goast.Decl, 0, len(file.Decls))
	for _, d := range file.Decls {
		switch decl := d.(type) {
		case *goast.FuncDecl:
			// Omit methods cleanly so helpers defined on host-package structs do not
			// trigger non-local receiver errors when checking against synthPkg.
			if decl.Recv != nil {
				continue
			}
			declCopy := *decl
			declCopy.Body = nil
			decls = append(decls, &declCopy)
		case *goast.GenDecl:
			if sanitized := sanitizeGenDecl(decl); sanitized != nil {
				decls = append(decls, sanitized)
			}
		default:
			decls = append(decls, decl)
		}
	}

	fileCopy := *file
	fileCopy.Decls = decls
	return &fileCopy
}

func sanitizeGenDecl(decl *goast.GenDecl) goast.Decl {
	if decl.Tok != token.VAR {
		return decl
	}
	filteredSpecs := make([]goast.Spec, 0, len(decl.Specs))
	for _, spec := range decl.Specs {
		vs, ok := spec.(*goast.ValueSpec)
		if !ok {
			continue
		}
		if len(vs.Values) == 0 {
			filteredSpecs = append(filteredSpecs, vs)
			continue
		}
		if vs.Type != nil {
			vsCopy := *vs
			vsCopy.Values = nil
			filteredSpecs = append(filteredSpecs, &vsCopy)
		}
	}
	if len(filteredSpecs) == 0 {
		return nil
	}
	declCopy := *decl
	declCopy.Specs = filteredSpecs
	return &declCopy
}

func parseFileLinknameDirectives(file *goast.File) []linknameDirective {
	bodyRanges := collectFuncBodyRanges(file)
	directives := make([]linknameDirective, 0)
	for _, cg := range file.Comments {
		if cg == nil || insideFuncBody(cg.Pos(), bodyRanges) {
			continue
		}
		for _, comment := range cg.List {
			if dir, ok := parseLinknameComment(comment.Text); ok {
				directives = append(directives, dir)
			}
		}
	}
	return directives
}

type posRange struct {
	start token.Pos
	end   token.Pos
}

func collectFuncBodyRanges(file *goast.File) []posRange {
	var ranges []posRange
	for _, d := range file.Decls {
		if fd, ok := d.(*goast.FuncDecl); ok && fd.Body != nil {
			ranges = append(ranges, posRange{start: fd.Body.Pos(), end: fd.Body.End()})
		}
	}
	return ranges
}

func insideFuncBody(pos token.Pos, ranges []posRange) bool {
	for _, r := range ranges {
		if pos >= r.start && pos <= r.end {
			return true
		}
	}
	return false
}

func parseLinknameComment(text string) (linknameDirective, bool) {
	rest, ok := strings.CutPrefix(text, linknameDirectivePrefix)
	if !ok || rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
		return linknameDirective{}, false
	}
	fields := strings.Fields(rest)
	if len(fields) != linknameArgCount {
		return linknameDirective{}, false
	}
	localName := fields[0]
	extName := fields[1]
	if !token.IsIdentifier(localName) || localName == "_" {
		return linknameDirective{}, false
	}
	target, ok := splitLinknameTarget(extName)
	if !ok {
		return linknameDirective{}, false
	}
	return linknameDirective{
		localName: localName,
		target:    target,
	}, true
}

func splitLinknameTarget(extName string) (linknameTarget, bool) {
	if strings.ContainsAny(extName, "()*[]") {
		return linknameTarget{}, false
	}
	dot := strings.LastIndexByte(extName, '.')
	if dot <= 0 || dot == len(extName)-1 {
		return linknameTarget{}, false
	}
	rawPkg := extName[:dot]
	symName := extName[dot+1:]
	if !token.IsIdentifier(symName) || symName == "init" || symName == "_" {
		return linknameTarget{}, false
	}
	// An unescaped '.' in the final path segment may denote a value-receiver
	// method symbol (pkg.Type.Method) rather than a dotted import path; canonical
	// dotted package prefixes encode '.' as %2e (see util.LinknameSymbolPrefix).
	lastSlash := strings.LastIndexByte(rawPkg, '/')
	if strings.Contains(rawPkg[lastSlash+1:], ".") {
		return linknameTarget{}, false
	}
	targetPkg, err := url.PathUnescape(rawPkg)
	if err != nil || targetPkg == "" || targetPkg == linknameCImport || targetPkg == unsafePackageName {
		return linknameTarget{}, false
	}
	return linknameTarget{pkg: targetPkg, sym: symName}, true
}

func hasNoescapeDirective(doc *goast.CommentGroup) bool {
	if doc == nil {
		return false
	}
	for _, comment := range doc.List {
		if strings.TrimRight(comment.Text, " \t\r") == noescapeDirective {
			return true
		}
	}
	return false
}

type linknameLoadRequest struct {
	bundles      []*linknameHostBundle
	varSets      []*rule.InstRuleSet
	hookPkgPaths []string
	allPkgs      []*packages.Package
	mainTargets  mainPackageTargets
}

func (sp *setupPhase) loadLinknamePackages(
	ctx context.Context,
	req linknameLoadRequest,
	typeCtx *types.Context,
) (*linknameLoadedPackages, error) {
	mainTargets := req.mainTargets
	patterns, testTargets, needCmdLine := collectLinknameLoadPlan(
		req.bundles, req.varSets, req.hookPkgPaths, mainTargets,
	)

	var cmdPkg *packages.Package
	if needCmdLine {
		var found bool
		var err error
		cmdPkg, found, err = sp.loadCmdLineHostSyntax(ctx, mainTargets.cmdLineFiles, req.allPkgs)
		if err != nil {
			return nil, err
		}
		if found {
			patterns = mergeCmdLineImports(patterns, cmdPkg)
		}
	}

	var testHostSyntax *testHostSyntaxSet
	if len(testTargets) > 0 {
		var err error
		testHostSyntax, err = sp.loadTestHostSyntax(ctx, testTargets)
		if err != nil {
			return nil, err
		}
		patterns = mergeTestHostPatterns(patterns, testTargets, testHostSyntax)
	}

	byPath := make(map[string]*packages.Package)
	if len(patterns) > 0 {
		loaded, err := pkgload.LoadPackages(ctx, linknameLoadMode, sp.buildFlags, false, patterns...)
		if err != nil {
			return nil, ex.Wrapf(err, "loading packages for //go:linkname validation")
		}
		recordLoadedPackagesByPath(loaded, byPath)
	}

	if cmdPkg != nil {
		typeCheckCmdLineHostPackage(cmdPkg, byPath, typeCtx)
		if _, exists := byPath[pkgload.CommandLineArgumentsPackage]; !exists {
			byPath[pkgload.CommandLineArgumentsPackage] = cmdPkg
		}
	}

	hostPkgs := resolveBundleHostPackages(req.bundles, req.varSets, byPath, mainTargets)
	if len(testTargets) > 0 {
		resolveTestHostPackages(testTargets, testHostSyntax, byPath, hostPkgs, typeCtx)
	}

	return &linknameLoadedPackages{byPath: byPath, hostPkgs: hostPkgs}, nil
}

type mainPackageTargets struct {
	pkgPaths     []string
	cmdLineFiles []string
}

func resolveMainPackageTargets(allPkgs []*packages.Package) mainPackageTargets {
	var targets mainPackageTargets
	seen := make(map[string]struct{})
	for _, pkg := range allPkgs {
		if pkg == nil || pkg.Name != mainPackagePath {
			continue
		}
		if pkg.PkgPath == pkgload.CommandLineArgumentsPackage {
			if len(targets.cmdLineFiles) == 0 && len(pkg.GoFiles) > 0 {
				targets.cmdLineFiles = pkg.GoFiles
			}
			continue
		}
		if pkg.PkgPath == "" || pkg.PkgPath == mainPackagePath {
			continue
		}
		if _, ok := seen[pkg.PkgPath]; !ok {
			seen[pkg.PkgPath] = struct{}{}
			targets.pkgPaths = append(targets.pkgPaths, pkg.PkgPath)
		}
	}
	return targets
}

func collectLinknameLoadPlan(
	bundles []*linknameHostBundle,
	varSets []*rule.InstRuleSet,
	hookPkgPaths []string,
	mainTargets mainPackageTargets,
) ([]string, []linknameHostKey, bool) {
	patternSet := make(map[string]struct{})
	seenTestTargets := make(map[linknameHostKey]struct{})
	var testTargets []linknameHostKey
	needCmdLine := false
	needMain := false

	addHost := func(host linknameHostKey) {
		switch {
		case host.importPath == pkgload.CommandLineArgumentsPackage:
			needCmdLine = true
		case host.importPath == mainPackagePath:
			needMain = true
		case host.isTestHost():
			if _, ok := seenTestTargets[host]; !ok {
				seenTestTargets[host] = struct{}{}
				testTargets = append(testTargets, host)
			}
		case host.importPath != "":
			patternSet[host.importPath] = struct{}{}
		}
	}

	for _, bundle := range bundles {
		for _, imp := range bundle.imports {
			patternSet[imp] = struct{}{}
		}
		for _, ch := range bundle.checks {
			if ch.target.pkg == mainPackagePath {
				needMain = true
			} else {
				patternSet[ch.target.pkg] = struct{}{}
			}
		}
		addHost(bundle.host)
	}
	for _, rs := range varSets {
		addHost(ruleSetHostKey(rs))
	}
	for _, p := range hookPkgPaths {
		patternSet[p] = struct{}{}
	}

	if needMain {
		for _, p := range mainTargets.pkgPaths {
			patternSet[p] = struct{}{}
		}
		if len(mainTargets.cmdLineFiles) > 0 {
			needCmdLine = true
		}
	}

	patterns := make([]string, 0, len(patternSet))
	for p := range patternSet {
		patterns = append(patterns, p)
	}
	slices.Sort(patterns)
	return patterns, testTargets, needCmdLine
}

func resolveBundleHostPackages(
	bundles []*linknameHostBundle,
	varSets []*rule.InstRuleSet,
	byPath map[string]*packages.Package,
	mainTargets mainPackageTargets,
) map[linknameHostKey]*packages.Package {
	if len(mainTargets.pkgPaths) == 1 {
		if mainPkg, ok := byPath[mainTargets.pkgPaths[0]]; ok {
			byPath[mainPackagePath] = mainPkg
		}
	} else if len(mainTargets.pkgPaths) == 0 {
		if cmdPkg, ok := byPath[pkgload.CommandLineArgumentsPackage]; ok {
			byPath[mainPackagePath] = cmdPkg
		}
	}

	hostPkgs := make(map[linknameHostKey]*packages.Package, len(bundles)+len(varSets))
	recordHost := func(host linknameHostKey) {
		if host.isTestHost() {
			return
		}
		if host.importPath == mainPackagePath && host.mainDir != "" {
			if pkg := matchMainPkgByDir(host.mainDir, byPath, mainTargets); pkg != nil {
				hostPkgs[host] = pkg
				return
			}
		}
		if pkg, ok := byPath[host.importPath]; ok {
			hostPkgs[host] = pkg
		}
	}
	for _, bundle := range bundles {
		recordHost(bundle.host)
	}
	for _, rs := range varSets {
		recordHost(ruleSetHostKey(rs))
	}
	return hostPkgs
}

func recordLoadedPackagesByPath(loaded []*packages.Package, byPath map[string]*packages.Package) {
	packages.Visit(loaded, nil, func(pkg *packages.Package) {
		if pkg == nil || pkg.PkgPath == "" {
			return
		}
		// Prefer error-free packages with Types populated when variants coexist.
		prev, exists := byPath[pkg.PkgPath]
		if !exists || (prev.Types == nil && pkg.Types != nil) || (len(prev.Errors) > 0 && len(pkg.Errors) == 0) {
			byPath[pkg.PkgPath] = pkg
		}
	})
}

func (sp *setupPhase) loadCmdLineHostSyntax(
	ctx context.Context,
	cmdLineFiles []string,
	allPkgs []*packages.Package,
) (*packages.Package, bool, error) {
	goFiles := cmdLineFiles
	if len(goFiles) == 0 {
		for _, pkg := range allPkgs {
			if pkg != nil && pkg.PkgPath == pkgload.CommandLineArgumentsPackage && len(pkg.GoFiles) > 0 {
				goFiles = pkg.GoFiles
				break
			}
		}
	}
	if len(goFiles) == 0 {
		return nil, false, nil
	}
	loaded, err := pkgload.LoadPackages(ctx, linknameCmdLineSyntaxMode, sp.buildFlags, false, goFiles...)
	if err != nil {
		return nil, false, ex.Wrapf(err, "loading file target package for //go:linkname validation")
	}
	for _, pkg := range loaded {
		if pkg != nil && pkg.PkgPath == pkgload.CommandLineArgumentsPackage {
			return pkg, true, nil
		}
	}
	return nil, false, nil
}

func mergeCmdLineImports(patterns []string, cmdPkg *packages.Package) []string {
	if cmdPkg == nil || len(cmdPkg.Imports) == 0 {
		return patterns
	}
	seen := make(map[string]struct{}, len(patterns)+len(cmdPkg.Imports))
	merged := make([]string, 0, len(patterns)+len(cmdPkg.Imports))
	for _, p := range patterns {
		seen[p] = struct{}{}
		merged = append(merged, p)
	}
	for _, impPkg := range cmdPkg.Imports {
		if impPkg == nil || impPkg.PkgPath == "" ||
			impPkg.PkgPath == unsafePackageName || impPkg.PkgPath == linknameCImport {
			continue
		}
		if _, ok := seen[impPkg.PkgPath]; !ok {
			seen[impPkg.PkgPath] = struct{}{}
			merged = append(merged, impPkg.PkgPath)
		}
	}
	slices.Sort(merged)
	return merged
}

func typeCheckCmdLineHostPackage(
	cmdPkg *packages.Package,
	byPath map[string]*packages.Package,
	typeCtx *types.Context,
) {
	if cmdPkg == nil || len(cmdPkg.Syntax) == 0 {
		return
	}
	pkgName := cmdPkg.Name
	if pkgName == "" {
		pkgName = mainPackagePath
	}
	importAliases := make(map[string]string)
	for impPath, impPkg := range cmdPkg.Imports {
		if impPkg != nil && impPkg.PkgPath != "" && impPath != impPkg.PkgPath {
			importAliases[impPath] = impPkg.PkgPath
		}
	}
	pkg := types.NewPackage(pkgload.CommandLineArgumentsPackage, pkgName)
	var checkErrors []packages.Error
	cfg := newLinknameTypesConfig(
		typeCtx,
		cmdPkg,
		byPath,
		importAliases,
		func(err error) {
			if typeErr, ok := errors.AsType[types.Error](err); ok {
				checkErrors = append(checkErrors, packages.Error{
					Pos:  cmdPkg.Fset.Position(typeErr.Pos).String(),
					Msg:  typeErr.Msg,
					Kind: packages.TypeError,
				})
			}
		},
	)
	_ = types.NewChecker(cfg, cmdPkg.Fset, pkg, nil).Files(cmdPkg.Syntax)
	cmdPkg.Types = pkg
	if len(cmdPkg.Errors) == 0 && len(checkErrors) > 0 {
		cmdPkg.Errors = checkErrors
	}
}

type testHostSyntaxSet struct {
	hosts         map[linknameHostKey]*packages.Package
	augmentedBase map[string]*packages.Package
}

func (sp *setupPhase) loadTestHostSyntax(
	ctx context.Context,
	targets []linknameHostKey,
) (*testHostSyntaxSet, error) {
	basePatterns := collectTestBasePatterns(targets)
	loaded, err := pkgload.LoadPackages(ctx, linknameCmdLineSyntaxMode, sp.buildFlags, true, basePatterns...)
	if err != nil {
		return nil, ex.Wrapf(err, "loading test packages for //go:linkname validation")
	}
	res := &testHostSyntaxSet{
		hosts:         make(map[linknameHostKey]*packages.Package, len(targets)),
		augmentedBase: make(map[string]*packages.Package),
	}
	for _, pkg := range loaded {
		if pkg == nil || pkg.PkgPath == "" || strings.HasSuffix(pkg.PkgPath, "_test") {
			continue
		}
		if strings.HasSuffix(pkg.ID, ".test]") {
			res.augmentedBase[pkg.PkgPath] = pkg
		}
	}
	for _, h := range targets {
		if pkg := matchTestHostPackage(h, loaded); pkg != nil {
			res.hosts[h] = pkg
		}
	}
	return res, nil
}

func collectTestBasePatterns(targets []linknameHostKey) []string {
	basePatterns := make([]string, 0, len(targets))
	seenBase := make(map[string]struct{})
	for _, h := range targets {
		base := strings.TrimSuffix(h.importPath, "_test")
		if base == "" {
			continue
		}
		if _, ok := seenBase[base]; !ok {
			seenBase[base] = struct{}{}
			basePatterns = append(basePatterns, base)
		}
	}
	slices.Sort(basePatterns)
	return basePatterns
}

func matchTestHostPackage(h linknameHostKey, loaded []*packages.Package) *packages.Package {
	isExternalTest := strings.HasSuffix(h.importPath, "_test")
	for _, pkg := range loaded {
		if pkg.PkgPath != h.importPath {
			continue
		}
		if !isExternalTest && !strings.HasSuffix(pkg.ID, ".test]") {
			continue
		}
		return pkg
	}
	return nil
}

func mergeTestHostPatterns(
	patterns []string,
	targets []linknameHostKey,
	syntaxSet *testHostSyntaxSet,
) []string {
	if syntaxSet == nil {
		return patterns
	}
	seen := make(map[string]struct{}, len(patterns))
	for _, p := range patterns {
		seen[p] = struct{}{}
	}
	addPkg := func(importPath string, pkg *packages.Package) {
		if pkg == nil {
			return
		}
		if !strings.HasSuffix(importPath, "_test") && hasNonTestGoFile(pkg) {
			if _, ok := seen[importPath]; !ok {
				seen[importPath] = struct{}{}
				patterns = append(patterns, importPath)
			}
		}
		patterns = mergeCmdLineImports(patterns, pkg)
		for _, p := range patterns {
			seen[p] = struct{}{}
		}
	}
	for base, augPkg := range syntaxSet.augmentedBase {
		addPkg(base, augPkg)
	}
	for _, h := range targets {
		addPkg(h.importPath, syntaxSet.hosts[h])
	}
	slices.Sort(patterns)
	return patterns
}

func hasNonTestGoFile(pkg *packages.Package) bool {
	for _, f := range pkg.GoFiles {
		if !strings.HasSuffix(f, "_test.go") {
			return true
		}
	}
	return false
}

func resolveTestHostPackages(
	targets []linknameHostKey,
	syntaxSet *testHostSyntaxSet,
	byPath map[string]*packages.Package,
	hostPkgs map[linknameHostKey]*packages.Package,
	typeCtx *types.Context,
) {
	extByPath := byPath
	if syntaxSet != nil && len(syntaxSet.augmentedBase) > 0 {
		extByPath = make(map[string]*packages.Package, len(byPath)+len(syntaxSet.augmentedBase))
		maps.Copy(extByPath, byPath)
		for base, augPkg := range syntaxSet.augmentedBase {
			typeCheckTestHostPackage(augPkg, byPath[base], byPath, typeCtx)
			extByPath[base] = augPkg
		}
	}
	for _, h := range targets {
		var testPkg *packages.Package
		if syntaxSet != nil {
			testPkg = syntaxSet.hosts[h]
		}
		if testPkg == nil {
			if fallback, exists := byPath[h.importPath]; exists {
				hostPkgs[h] = fallback
			}
			continue
		}
		if strings.HasSuffix(h.importPath, "_test") {
			typeCheckTestHostPackage(testPkg, nil, extByPath, typeCtx)
		} else if testPkg.Types == nil {
			typeCheckTestHostPackage(testPkg, byPath[testPkg.PkgPath], byPath, typeCtx)
		}
		hostPkgs[h] = testPkg
	}
}

func typeCheckTestHostPackage(
	testPkg *packages.Package,
	basePkg *packages.Package,
	byPath map[string]*packages.Package,
	typeCtx *types.Context,
) {
	if testPkg == nil || len(testPkg.Syntax) == 0 {
		return
	}
	pkgName := testPkg.Name
	if pkgName == "" && basePkg != nil {
		pkgName = basePkg.Name
	}
	importAliases := make(map[string]string)
	for impPath, impPkg := range testPkg.Imports {
		if impPkg != nil && impPkg.PkgPath != "" && impPath != impPkg.PkgPath {
			importAliases[impPath] = impPkg.PkgPath
		}
	}
	synth := types.NewPackage(testPkg.PkgPath, pkgName)
	var checkErrors []packages.Error
	cfg := newLinknameTypesConfig(
		typeCtx,
		testPkg,
		byPath,
		importAliases,
		func(err error) {
			if typeErr, ok := errors.AsType[types.Error](err); ok {
				checkErrors = append(checkErrors, packages.Error{
					Pos:  testPkg.Fset.Position(typeErr.Pos).String(),
					Msg:  typeErr.Msg,
					Kind: packages.TypeError,
				})
			}
		},
	)
	_ = types.NewChecker(cfg, testPkg.Fset, synth, nil).Files(testPkg.Syntax)
	if len(testPkg.Errors) == 0 && len(checkErrors) > 0 {
		testPkg.Errors = checkErrors
	}
	if basePkg != nil && basePkg.Types != nil {
		merged := types.NewPackage(testPkg.PkgPath, pkgName)
		populateScopeFromHostPkg(merged, basePkg)
		for _, name := range synth.Scope().Names() {
			if merged.Scope().Lookup(name) == nil {
				merged.Scope().Insert(synth.Scope().Lookup(name))
			}
		}
		merged.MarkComplete()
		testPkg.Types = merged
	} else {
		testPkg.Types = synth
	}
}

func validateBundleLinknames(
	bundle *linknameHostBundle,
	loaded *linknameLoadedPackages,
	typeCtx *types.Context,
	synthetic *exposeVarSymbols,
) error {
	basePkg := loaded.hostPkgs[bundle.host]
	pkgName := resolveBundlePkgName(bundle, basePkg)
	for _, f := range bundle.files {
		f.Name.Name = pkgName
	}

	synthPkg := types.NewPackage(bundle.host.importPath, pkgName)
	populateScopeFromHostPkg(synthPkg, basePkg)

	info := &types.Info{
		Defs: make(map[*goast.Ident]types.Object),
	}
	var checkErrors []error
	cfg := newLinknameTypesConfig(
		typeCtx,
		basePkg,
		loaded.byPath,
		nil,
		func(err error) {
			checkErrors = append(checkErrors, err)
		},
	)

	checker := types.NewChecker(cfg, bundle.fset, synthPkg, info)
	if typeErr := checker.Files(bundle.files); typeErr != nil && len(checkErrors) == 0 {
		checkErrors = append(checkErrors, typeErr)
	}

	scope := linknameConsumerScope{
		testOwner: linknameTestOwner(bundle.host),
		mainDir:   bundle.host.mainDir,
	}
	if scope.mainDir == "" && basePkg != nil && basePkg.Name == mainPackagePath {
		scope.mainDir = normalizedPkgDir(basePkg)
	}

	for _, ch := range bundle.checks {
		bridgeObj := info.Defs[ch.declIdent]
		if bridgeObj == nil || containsInvalidType(bridgeObj.Type(), make(map[types.Type]bool)) {
			if checkErr := pickCheckError(bundle.fset, checkErrors, ch); checkErr != nil {
				return ex.Wrapf(
					checkErr,
					"type-checking //go:linkname declaration %s in rule %q (%s:%d)",
					ch.localName, ch.ruleName, ch.sourceFile, ch.line,
				)
			}
			return ex.Newf(
				"rule %q (%s:%d): failed to resolve type of //go:linkname declaration %s",
				ch.ruleName, ch.sourceFile, ch.line, ch.localName,
			)
		}
		if err := checkTargetMatch(ch, bridgeObj, loaded.byPath, synthetic, scope); err != nil {
			return err
		}
	}
	return nil
}

func resolveBundlePkgName(bundle *linknameHostBundle, basePkg *packages.Package) string {
	if basePkg != nil && basePkg.Name != "" {
		return basePkg.Name
	}
	if bundle.pkgName != "" {
		return bundle.pkgName
	}
	return mainPackagePath
}

func populateScopeFromHostPkg(synthPkg *types.Package, basePkg *packages.Package) {
	if basePkg == nil || basePkg.Types == nil {
		return
	}
	scope := basePkg.Types.Scope()
	targetScope := synthPkg.Scope()
	for _, name := range scope.Names() {
		if obj := scope.Lookup(name); obj != nil {
			targetScope.Insert(obj)
		}
	}
}

func pickCheckError(fset *token.FileSet, checkErrors []error, ch *linknameCheck) error {
	for _, err := range checkErrors {
		var typeErr types.Error
		if !errors.As(err, &typeErr) {
			continue
		}
		pos := fset.Position(typeErr.Pos)
		if pos.Filename == ch.sourceFile && pos.Line == ch.line {
			return err
		}
	}
	for _, err := range checkErrors {
		var typeErr types.Error
		if !errors.As(err, &typeErr) {
			continue
		}
		if fset.Position(typeErr.Pos).Filename == ch.sourceFile {
			return err
		}
	}
	if len(checkErrors) > 0 {
		return checkErrors[0]
	}
	return nil
}

func containsInvalidType(t types.Type, seen map[types.Type]bool) bool {
	if t == nil || seen[t] {
		return false
	}
	seen[t] = true

	switch typ := t.(type) {
	case *types.Basic:
		return typ.Kind() == types.Invalid
	case *types.Alias:
		return containsInvalidType(types.Unalias(typ), seen)
	case *types.Pointer:
		return containsInvalidType(typ.Elem(), seen)
	case *types.Slice:
		return containsInvalidType(typ.Elem(), seen)
	case *types.Array:
		return containsInvalidType(typ.Elem(), seen)
	case *types.Chan:
		return containsInvalidType(typ.Elem(), seen)
	case *types.Map:
		return containsInvalidType(typ.Key(), seen) || containsInvalidType(typ.Elem(), seen)
	case *types.Tuple:
		for v := range typ.Variables() {
			if containsInvalidType(v.Type(), seen) {
				return true
			}
		}
		return false
	case *types.Signature:
		return containsInvalidType(typ.Params(), seen) || containsInvalidType(typ.Results(), seen)
	default:
		return containsInvalidStructuredType(t, seen)
	}
}

func containsInvalidStructuredType(t types.Type, seen map[types.Type]bool) bool {
	switch typ := t.(type) {
	case *types.Struct:
		for f := range typ.Fields() {
			if containsInvalidType(f.Type(), seen) {
				return true
			}
		}
	case *types.Interface:
		for m := range typ.ExplicitMethods() {
			if containsInvalidType(m.Type(), seen) {
				return true
			}
		}
		for e := range typ.EmbeddedTypes() {
			if containsInvalidType(e, seen) {
				return true
			}
		}
	case *types.Named:
		for ta := range typ.TypeArgs().Types() {
			if containsInvalidType(ta, seen) {
				return true
			}
		}
	}
	return false
}

func newLinknameTypesConfig(
	typeCtx *types.Context,
	basePkg *packages.Package,
	byPath map[string]*packages.Package,
	importAliases map[string]string,
	onErr func(error),
) *types.Config {
	cfg := &types.Config{
		Context:                  typeCtx,
		IgnoreFuncBodies:         true,
		FakeImportC:              true,
		DisableUnusedImportCheck: true,
		Importer:                 linknameImporterFuncWithAliases(byPath, importAliases),
		Error:                    onErr,
	}
	if basePkg != nil {
		cfg.Sizes = basePkg.TypesSizes
		if basePkg.Module != nil && basePkg.Module.GoVersion != "" {
			cfg.GoVersion = "go" + strings.TrimPrefix(basePkg.Module.GoVersion, "go")
		}
	}
	return cfg
}

func linknameImporterFunc(byPath map[string]*packages.Package) importerFunc {
	return linknameImporterFuncWithAliases(byPath, nil)
}

func linknameImporterFuncWithAliases(
	byPath map[string]*packages.Package,
	importAliases map[string]string,
) importerFunc {
	return func(path string) (*types.Package, error) {
		if mapped, ok := importAliases[path]; ok {
			path = mapped
		}
		if path == unsafePackageName {
			return types.Unsafe, nil
		}
		if pkg, ok := byPath[path]; ok && pkg.Types != nil {
			return pkg.Types, nil
		}
		return nil, ex.Newf("package %q not loaded", path)
	}
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) {
	return f(path)
}

func (f importerFunc) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	return f(path)
}

type linknameConsumerScope struct {
	testOwner string
	mainDir   string
}

func checkTargetMatch(
	ch *linknameCheck,
	bridgeObj types.Object,
	byPath map[string]*packages.Package,
	synthetic *exposeVarSymbols,
	scope linknameConsumerScope,
) error {
	if synObjs := synthetic.lookup(ch.target, scope.testOwner, scope.mainDir); len(synObjs) > 0 {
		for _, synObj := range synObjs {
			if err := checkObjectKindAndType(ch, bridgeObj, synObj); err != nil {
				return err
			}
		}
		if ch.hasNoescape {
			return generatedFuncNoescapeError(fmt.Sprintf("rule %q", ch.ruleName), ch)
		}
		return nil
	}

	extPkg := byPath[ch.target.pkg]
	if extPkg == nil || extPkg.Types == nil {
		return ex.Newf(
			"rule %q (%s:%d): //go:linkname %s target package %q could not be loaded",
			ch.ruleName, ch.sourceFile, ch.line, ch.localName, ch.target.pkg,
		)
	}
	if len(extPkg.Errors) > 0 {
		return ex.Wrapf(
			extPkg.Errors[0],
			"rule %q (%s:%d): loading //go:linkname %s target package %q",
			ch.ruleName, ch.sourceFile, ch.line, ch.localName, ch.target.pkg,
		)
	}

	targetObj := extPkg.Types.Scope().Lookup(ch.target.sym)
	if targetObj == nil {
		return ex.Newf(
			"rule %q (%s:%d): //go:linkname %s target symbol %q not found in package %q",
			ch.ruleName, ch.sourceFile, ch.line, ch.localName, ch.target.sym, ch.target.pkg,
		)
	}

	if err := checkObjectKindAndType(ch, bridgeObj, targetObj); err != nil {
		return err
	}

	if ch.hasNoescape {
		return checkNoescapeCompatibility(ch, extPkg)
	}
	return nil
}

func generatedFuncNoescapeError(owner string, ch *linknameCheck) error {
	return ex.Newf(
		"%s (%s:%d): //go:noescape on //go:linkname %s targets generated Go function %s.%s "+
			"which has a body (escape analysis is not checked across //go:linkname)",
		owner, ch.sourceFile, ch.line, ch.localName, ch.target.pkg, ch.target.sym,
	)
}

func checkObjectKindAndType(ch *linknameCheck, bridgeObj, targetObj types.Object) error {
	return checkLinknameObjectMatch(fmt.Sprintf("rule %q", ch.ruleName), ch, bridgeObj, targetObj)
}

func checkLinknameObjectMatch(owner string, ch *linknameCheck, bridgeObj, targetObj types.Object) error {
	targetKind := describeTargetKind(targetObj)
	switch ch.kind {
	case linknameFunc:
		if _, ok := targetObj.(*types.Func); !ok {
			return ex.Newf(
				"%s (%s:%d): //go:linkname %s declares a func, but %s.%s is a %s",
				owner, ch.sourceFile, ch.line, ch.localName, ch.target.pkg, ch.target.sym, targetKind,
			)
		}
	case linknameVar:
		if _, ok := targetObj.(*types.Var); !ok {
			return ex.Newf(
				"%s (%s:%d): //go:linkname %s declares a var, but %s.%s is a %s",
				owner, ch.sourceFile, ch.line, ch.localName, ch.target.pkg, ch.target.sym, targetKind,
			)
		}
	}

	if !typesIdenticalAcrossUniverses(bridgeObj.Type(), targetObj.Type()) {
		return ex.Newf(
			"%s (%s:%d): //go:linkname %s signature mismatch with %s.%s: got %s, want %s",
			owner, ch.sourceFile, ch.line, ch.localName, ch.target.pkg, ch.target.sym,
			types.TypeString(bridgeObj.Type(), nil),
			types.TypeString(targetObj.Type(), nil),
		)
	}
	return nil
}

type typePair struct {
	a, b types.Type
}

func typesIdenticalAcrossUniverses(a, b types.Type) bool {
	return typesIdenticalRec(a, b, make(map[typePair]bool))
}

func typesIdenticalRec(a, b types.Type, seen map[typePair]bool) bool {
	if types.Identical(a, b) {
		return true
	}
	a = types.Unalias(a)
	b = types.Unalias(b)
	if types.Identical(a, b) {
		return true
	}
	pair := typePair{a: a, b: b}
	if seen[pair] {
		return true
	}
	seen[pair] = true

	switch ta := a.(type) {
	case *types.Basic:
		tb, ok := b.(*types.Basic)
		return ok && ta.Kind() == tb.Kind()
	case *types.Pointer:
		tb, ok := b.(*types.Pointer)
		return ok && typesIdenticalRec(ta.Elem(), tb.Elem(), seen)
	case *types.Slice:
		tb, ok := b.(*types.Slice)
		return ok && typesIdenticalRec(ta.Elem(), tb.Elem(), seen)
	case *types.Array:
		tb, ok := b.(*types.Array)
		return ok && ta.Len() == tb.Len() && typesIdenticalRec(ta.Elem(), tb.Elem(), seen)
	case *types.Map:
		tb, ok := b.(*types.Map)
		return ok && typesIdenticalRec(ta.Key(), tb.Key(), seen) && typesIdenticalRec(ta.Elem(), tb.Elem(), seen)
	case *types.Chan:
		tb, ok := b.(*types.Chan)
		return ok && ta.Dir() == tb.Dir() && typesIdenticalRec(ta.Elem(), tb.Elem(), seen)
	default:
		return compositeTypesIdenticalRec(a, b, seen)
	}
}

func compositeTypesIdenticalRec(a, b types.Type, seen map[typePair]bool) bool {
	switch ta := a.(type) {
	case *types.Tuple:
		tb, ok := b.(*types.Tuple)
		return ok && tuplesIdenticalRec(ta, tb, seen)
	case *types.Signature:
		tb, ok := b.(*types.Signature)
		return ok && signaturesIdenticalRec(ta, tb, seen)
	case *types.Named:
		tb, ok := b.(*types.Named)
		return ok && namedTypesIdenticalRec(ta, tb, seen)
	case *types.Struct:
		tb, ok := b.(*types.Struct)
		return ok && structsIdenticalRec(ta, tb, seen)
	case *types.Interface:
		tb, ok := b.(*types.Interface)
		return ok && interfacesIdenticalRec(ta, tb, seen)
	case *types.Union:
		tb, ok := b.(*types.Union)
		return ok && unionsIdenticalRec(ta, tb, seen)
	case *types.TypeParam:
		tb, ok := b.(*types.TypeParam)
		return ok && ta.Index() == tb.Index() && typesIdenticalRec(ta.Constraint(), tb.Constraint(), seen)
	default:
		return false
	}
}

func samePkgPath(a, b *types.Package) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Path() == b.Path()
}

func namedTypesIdenticalRec(a, b *types.Named, seen map[typePair]bool) bool {
	if a.Obj().Name() != b.Obj().Name() || !samePkgPath(a.Obj().Pkg(), b.Obj().Pkg()) {
		return false
	}
	aArgs, bArgs := a.TypeArgs(), b.TypeArgs()
	if aArgs.Len() != bArgs.Len() {
		return false
	}
	for i := range aArgs.Len() {
		if !typesIdenticalRec(aArgs.At(i), bArgs.At(i), seen) {
			return false
		}
	}
	return true
}

func tuplesIdenticalRec(a, b *types.Tuple, seen map[typePair]bool) bool {
	if a.Len() != b.Len() {
		return false
	}
	for i := range a.Len() {
		if !typesIdenticalRec(a.At(i).Type(), b.At(i).Type(), seen) {
			return false
		}
	}
	return true
}

func signaturesIdenticalRec(a, b *types.Signature, seen map[typePair]bool) bool {
	if a.Variadic() != b.Variadic() || a.TypeParams().Len() != b.TypeParams().Len() {
		return false
	}
	return tuplesIdenticalRec(a.Params(), b.Params(), seen) &&
		tuplesIdenticalRec(a.Results(), b.Results(), seen)
}

func structsIdenticalRec(a, b *types.Struct, seen map[typePair]bool) bool {
	if a.NumFields() != b.NumFields() {
		return false
	}
	for i := range a.NumFields() {
		fa, fb := a.Field(i), b.Field(i)
		if fa.Name() != fb.Name() || fa.Embedded() != fb.Embedded() || a.Tag(i) != b.Tag(i) {
			return false
		}
		if !fa.Exported() && !samePkgPath(fa.Pkg(), fb.Pkg()) {
			return false
		}
		if !typesIdenticalRec(fa.Type(), fb.Type(), seen) {
			return false
		}
	}
	return true
}

func interfacesIdenticalRec(a, b *types.Interface, seen map[typePair]bool) bool {
	if a.NumMethods() != b.NumMethods() || a.IsComparable() != b.IsComparable() {
		return false
	}
	for i := range a.NumMethods() {
		ma, mb := a.Method(i), b.Method(i)
		if ma.Name() != mb.Name() {
			return false
		}
		if !ma.Exported() && !samePkgPath(ma.Pkg(), mb.Pkg()) {
			return false
		}
		if !typesIdenticalRec(ma.Type(), mb.Type(), seen) {
			return false
		}
	}
	return interfaceTermsIdenticalRec(a, b, seen)
}

func interfaceTermsIdenticalRec(a, b *types.Interface, seen map[typePair]bool) bool {
	if a.IsMethodSet() && b.IsMethodSet() {
		return true
	}
	if a.IsMethodSet() != b.IsMethodSet() || a.NumEmbeddeds() != b.NumEmbeddeds() {
		return false
	}
	for i := range a.NumEmbeddeds() {
		if !typesIdenticalRec(a.EmbeddedType(i), b.EmbeddedType(i), seen) {
			return false
		}
	}
	return true
}

func unionsIdenticalRec(a, b *types.Union, seen map[typePair]bool) bool {
	if a.Len() != b.Len() {
		return false
	}
	for i := range a.Len() {
		ta, tb := a.Term(i), b.Term(i)
		if ta.Tilde() != tb.Tilde() || !typesIdenticalRec(ta.Type(), tb.Type(), seen) {
			return false
		}
	}
	return true
}

func describeTargetKind(obj types.Object) string {
	switch obj.(type) {
	case *types.Func:
		return linknameFuncLabel
	case *types.Var:
		return "var"
	case *types.Const:
		return "const"
	case *types.TypeName:
		return "type"
	default:
		return "symbol"
	}
}

func checkNoescapeCompatibility(ch *linknameCheck, extPkg *packages.Package) error {
	targetFD := findTopLevelFuncDecl(extPkg.Syntax, ch.target.sym)
	if targetFD == nil {
		return nil
	}
	if targetFD.Body != nil {
		return ex.Newf(
			"rule %q (%s:%d): //go:noescape on //go:linkname %s targets Go function %s.%s "+
				"which has a body (escape analysis is not checked across //go:linkname)",
			ch.ruleName, ch.sourceFile, ch.line, ch.localName, ch.target.pkg, ch.target.sym,
		)
	}
	if !hasNoescapeDirective(targetFD.Doc) {
		return ex.Newf(
			"rule %q (%s:%d): //go:noescape on //go:linkname %s requires matching //go:noescape on %s.%s",
			ch.ruleName, ch.sourceFile, ch.line, ch.localName, ch.target.pkg, ch.target.sym,
		)
	}
	return nil
}

func findTopLevelFuncDecl(files []*goast.File, sym string) *goast.FuncDecl {
	for _, f := range files {
		for _, d := range f.Decls {
			fd, ok := d.(*goast.FuncDecl)
			if ok && fd.Recv == nil && fd.Name != nil && fd.Name.Name == sym {
				return fd
			}
		}
	}
	return nil
}
