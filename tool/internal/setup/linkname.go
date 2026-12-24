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
	"path/filepath"
	"slices"
	"strings"

	"github.com/dave/dst"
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
	linknameVarLabel        = "var"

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

func (k linknameKind) label() string {
	if k == linknameFunc {
		return linknameFuncLabel
	}
	return linknameVarLabel
}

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
	byPath       map[string]*packages.Package
	hostPkgs     map[linknameHostKey]*packages.Package
	testBasePkgs map[string]*packages.Package
}

func (l *linknameLoadedPackages) packageForRuleSet(rs *rule.InstRuleSet) *packages.Package {
	if l == nil || rs == nil {
		return nil
	}
	if rs.IsTest || strings.HasSuffix(rs.ModulePath, "_test") {
		if pkg := l.hostPkgs[linknameHostKey{importPath: rs.ModulePath, isTest: true}]; pkg != nil {
			return pkg
		}
		if pkg := l.testBasePkgs[rs.ModulePath]; pkg != nil {
			return pkg
		}
	}
	if pkg := l.byPath[rs.ModulePath]; pkg != nil {
		return pkg
	}
	if !rs.IsTest && rs.PackageName == mainPackagePath {
		return l.byPath[mainPackagePath]
	}
	return nil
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
	excluded bool
}

type linknameRuleSymbolKey struct {
	pkgPath   string
	testOwner string
}

type linknameAddedDecl struct {
	marked        bool
	kind          linknameKind
	localName     string
	fset          *token.FileSet
	file          *goast.File
	srcPkgPath    string
	srcPkgName    string
	srcIsTest     bool
	isAccessor    bool
	structName    string
	fieldType     string
	structFile    string
	structImports map[string]string
	isSetter      bool
}

type linknameRuleSymbols struct {
	decls map[linknameRuleSymbolKey]map[string]linknameAddedDecl
	files map[linknameRuleSymbolKey][]*goast.File
}

func linknameTestOwner(importPath string, isTest bool) string {
	if isTest {
		return strings.TrimSuffix(importPath, "_test")
	}
	return ""
}

func (s *linknameRuleSymbols) add(pkgPath, testOwner, sym string, decl linknameAddedDecl) {
	if pkgPath == "" || sym == "" {
		return
	}
	if s.decls == nil {
		s.decls = make(map[linknameRuleSymbolKey]map[string]linknameAddedDecl)
	}
	key := linknameRuleSymbolKey{pkgPath: pkgPath, testOwner: testOwner}
	if s.decls[key] == nil {
		s.decls[key] = make(map[string]linknameAddedDecl)
	}
	if prev, exists := s.decls[key][sym]; exists {
		if prev.marked && !decl.marked {
			return
		}
		decl.marked = prev.marked || decl.marked
	}
	s.decls[key][sym] = decl
}

func (s *linknameRuleSymbols) addFile(rs *rule.InstRuleSet, file *goast.File) {
	if rs == nil || file == nil || rs.ModulePath == "" {
		return
	}
	if s.files == nil {
		s.files = make(map[linknameRuleSymbolKey][]*goast.File)
	}
	owner := linknameTestOwner(rs.ModulePath, rs.IsTest)
	key := linknameRuleSymbolKey{pkgPath: rs.ModulePath, testOwner: owner}
	s.files[key] = append(s.files[key], file)
	if !rs.IsTest && rs.PackageName == mainPackagePath && rs.ModulePath != mainPackagePath {
		mainKey := linknameRuleSymbolKey{pkgPath: mainPackagePath}
		s.files[mainKey] = append(s.files[mainKey], file)
	}
}

func (s *linknameRuleSymbols) filesForDecl(decl linknameAddedDecl) []*goast.File {
	if s != nil && decl.srcPkgPath != "" {
		owner := linknameTestOwner(decl.srcPkgPath, decl.srcIsTest)
		if files := s.files[linknameRuleSymbolKey{pkgPath: decl.srcPkgPath, testOwner: owner}]; len(files) > 0 {
			return files
		}
	}
	if decl.file != nil {
		return []*goast.File{decl.file}
	}
	return nil
}

func (s *linknameRuleSymbols) addForRuleSet(rs *rule.InstRuleSet, sym string, decl linknameAddedDecl) {
	owner := linknameTestOwner(rs.ModulePath, rs.IsTest)
	s.add(rs.ModulePath, owner, sym, decl)
	if !rs.IsTest && rs.PackageName == mainPackagePath && rs.ModulePath != mainPackagePath {
		s.add(mainPackagePath, "", sym, decl)
	}
}

func (s *linknameRuleSymbols) lookupKey(
	key linknameRuleSymbolKey,
	sym string,
	requirePush bool,
) (linknameAddedDecl, bool) {
	if s == nil {
		return linknameAddedDecl{}, false
	}
	decl, ok := s.decls[key][sym]
	if !ok || (requirePush && !decl.marked) {
		return linknameAddedDecl{}, false
	}
	return decl, true
}

func (s *linknameRuleSymbols) lookup(
	pkgPath, hostTestOwner, sym string,
	requirePush bool,
) (linknameAddedDecl, bool) {
	if decl, ok := s.lookupKey(linknameRuleSymbolKey{pkgPath: pkgPath}, sym, requirePush); ok {
		return decl, true
	}
	if hostTestOwner == "" {
		return linknameAddedDecl{}, false
	}
	if decl, ok := s.lookupKey(
		linknameRuleSymbolKey{pkgPath: pkgPath, testOwner: hostTestOwner},
		sym,
		requirePush,
	); ok {
		return decl, true
	}
	if pkgPath == mainPackagePath {
		return s.lookupKey(
			linknameRuleSymbolKey{pkgPath: mainPackagePath, testOwner: mainPackagePath},
			sym,
			requirePush,
		)
	}
	return linknameAddedDecl{}, false
}

func (s *linknameRuleSymbols) allows(pkgPath, hostTestOwner, sym string, requirePush bool) bool {
	_, ok := s.lookup(pkgPath, hostTestOwner, sym, requirePush)
	return ok
}

type linknameFileDirectives struct {
	twoArg       []linknameDirective
	twoArgByName map[string][]linknameTarget
	oneArg       map[string]struct{}
}

func (sp *setupPhase) resolveAndValidateLinknames(
	ctx context.Context,
	matched []*rule.InstRuleSet,
	allPkgs []*packages.Package,
) error {
	bundles, sharedFset, cachedFiles, err := sp.collectLinknameBundlesWithCache(matched)
	if err != nil {
		return err
	}
	varSets := collectExposeVarSets(matched)
	if len(bundles) == 0 && len(varSets) == 0 {
		return nil
	}

	var ruleAdded *linknameRuleSymbols
	if len(bundles) > 0 {
		ruleAdded, err = sp.collectRuleAddedSymbolsWithCache(matched, sharedFset, cachedFiles)
		if err != nil {
			return err
		}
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
		ruleAdded:    ruleAdded,
	}, typeCtx)
	if err != nil {
		return err
	}

	synthetic, err := resolveExposeVars(varSets, loaded, typeCtx)
	if err != nil {
		return err
	}

	if err = refineStructAccessorSymbols(matched, ruleAdded, loaded); err != nil {
		return err
	}

	for _, bundle := range bundles {
		if err = validateBundleLinknames(bundle, loaded, typeCtx, ruleAdded, synthetic); err != nil {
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

func (sp *setupPhase) collectRuleAddedSymbols(matched []*rule.InstRuleSet) (*linknameRuleSymbols, error) {
	return sp.collectRuleAddedSymbolsWithCache(matched, nil, nil)
}

func (sp *setupPhase) collectRuleAddedSymbolsWithCache(
	matched []*rule.InstRuleSet,
	fset *token.FileSet,
	cached map[string]parsedAddFile,
) (*linknameRuleSymbols, error) {
	type seenRuleFileKey struct {
		importPath   string
		isTest       bool
		path         string
		resolvedPath string
		file         string
	}
	bctx := sp.getBuildContext()
	if fset == nil {
		fset = token.NewFileSet()
	}
	seenFiles := make(map[seenRuleFileKey]struct{})
	added := &linknameRuleSymbols{}

	for _, rs := range matched {
		if rs == nil {
			continue
		}
		if err := collectStructAccessorSymbols(rs, added, nil); err != nil {
			return nil, err
		}
		for _, fr := range rs.FileRules {
			if fr == nil {
				continue
			}
			key := seenRuleFileKey{
				importPath:   rs.ModulePath,
				isTest:       rs.IsTest,
				path:         fr.Path,
				resolvedPath: fr.ResolvedPath,
				file:         fr.File,
			}
			if _, ok := seenFiles[key]; ok {
				continue
			}
			seenFiles[key] = struct{}{}

			parsed, active, err := parseOrReuseRuleFile(bctx, fset, rs, fr, cached)
			if err != nil {
				return nil, err
			}
			if active {
				added.addFile(rs, parsed)
				recordAddedFileDecls(rs, fset, parsed, added)
			}
		}
	}
	return added, nil
}

func refineStructAccessorSymbols(
	matched []*rule.InstRuleSet,
	added *linknameRuleSymbols,
	loaded *linknameLoadedPackages,
) error {
	if !hasImplementsStructRule(matched) {
		return nil
	}
	for key, syms := range added.decls {
		for sym, decl := range syms {
			if decl.isAccessor {
				delete(syms, sym)
			}
		}
		if len(syms) == 0 {
			delete(added.decls, key)
		}
	}
	for _, rs := range matched {
		if rs == nil {
			continue
		}
		if err := collectStructAccessorSymbols(rs, added, loaded); err != nil {
			return err
		}
	}
	return nil
}

func hasImplementsStructRule(matched []*rule.InstRuleSet) bool {
	for _, rs := range matched {
		if rs == nil {
			continue
		}
		for _, rules := range rs.StructRules {
			for _, sr := range rules {
				if sr != nil && sr.Struct.HasImplements() {
					return true
				}
			}
		}
	}
	return false
}

func collectStructAccessorSymbols(
	rs *rule.InstRuleSet,
	added *linknameRuleSymbols,
	loaded *linknameLoadedPackages,
) error {
	for _, filePath := range slices.Sorted(maps.Keys(rs.StructRules)) {
		var parsedFile *dst.File
		for _, sr := range rs.StructRules[filePath] {
			if sr == nil || !hasStructAccessorFields(sr) {
				continue
			}
			if !sr.Struct.IsPattern() {
				addStructAccessorsForName(rs, added, sr, sr.Struct.Name, filePath)
				continue
			}
			if parsedFile == nil {
				root, err := ast.ParseFileFast(filePath)
				if err != nil {
					return ex.Wrapf(err, "parsing target source file %s for struct pattern accessors", filePath)
				}
				parsedFile = root
			}
			names, err := patternStructNames(parsedFile, rs, sr, loaded)
			if err != nil {
				return err
			}
			for _, structName := range names {
				addStructAccessorsForName(rs, added, sr, structName, filePath)
			}
		}
	}
	return nil
}

func patternStructNames(
	parsedFile *dst.File,
	rs *rule.InstRuleSet,
	sr *rule.InstStructRule,
	loaded *linknameLoadedPackages,
) ([]string, error) {
	decls := nonGenericStructDecls(ast.FindStructTypeSpecs(parsedFile, sr.Struct.Exported))
	if sr.Struct.HasImplements() && len(rs.FileRules) == 0 && loaded != nil {
		var err error
		decls, err = filterLinknameStructsImplementing(loaded, rs, decls, sr.Struct.Implements)
		if err != nil {
			return nil, ex.Wrapf(err, "struct rule %q: resolving implements %q", sr.Name, sr.Struct.Implements)
		}
	}
	names := make([]string, 0, len(decls))
	for _, decl := range decls {
		names = append(names, decl.Spec.Name.Name)
	}
	return names, nil
}

func nonGenericStructDecls(decls []ast.StructDecl) []ast.StructDecl {
	out := make([]ast.StructDecl, 0, len(decls))
	for _, decl := range decls {
		if ast.IsGenericTypeSpec(decl.Spec) {
			continue
		}
		out = append(out, decl)
	}
	return out
}

func filterLinknameStructsImplementing(
	loaded *linknameLoadedPackages,
	rs *rule.InstRuleSet,
	decls []ast.StructDecl,
	ifaceName string,
) ([]ast.StructDecl, error) {
	pkg := loaded.packageForRuleSet(rs)
	if pkg == nil || pkg.Types == nil {
		return nil, nil
	}
	iface, found, err := lookupLinknameInterface(pkg, loaded.byPath, ifaceName)
	if err != nil || !found {
		return nil, err
	}
	return ast.FilterStructsImplementing(pkg.Types.Scope(), decls, iface), nil
}

func lookupLinknameInterface(
	pkg *packages.Package,
	byPath map[string]*packages.Package,
	name string,
) (*types.Interface, bool, error) {
	path, typeName, err := ast.ParseInterfaceName(name)
	if err != nil {
		return nil, false, err
	}
	var obj types.Object
	if path == "" {
		obj = types.Universe.Lookup(typeName)
	}
	if obj == nil {
		obj = lookupLoadedObject(pkg, byPath, path, typeName)
	}
	if obj == nil {
		return nil, false, nil
	}
	if _, isTypeName := obj.(*types.TypeName); !isTypeName {
		return nil, false, ex.Newf("%q is not a type", name)
	}
	iface, isInterface := obj.Type().Underlying().(*types.Interface)
	if !isInterface {
		return nil, false, ex.Newf("%q is not an interface type", name)
	}
	return iface, true, nil
}

func lookupLoadedObject(
	pkg *packages.Package,
	byPath map[string]*packages.Package,
	targetPath string,
	typeName string,
) types.Object {
	if pkg == nil || pkg.Types == nil {
		return nil
	}
	if targetPath == "" || targetPath == pkg.Types.Path() {
		return pkg.Types.Scope().Lookup(typeName)
	}
	direct := collectDirectImportPackages(pkg, byPath)
	for _, imp := range direct {
		if imp.Path() == targetPath {
			return imp.Scope().Lookup(typeName)
		}
	}
	finder := exportedTypeFinder{
		pkgPath:  targetPath,
		typeName: typeName,
		visited:  make(map[types.Type]bool),
	}
	for _, imp := range direct {
		if found := finder.inExportedAPI(imp); found != nil {
			return found
		}
	}
	return nil
}

func collectDirectImportPackages(
	pkg *packages.Package,
	byPath map[string]*packages.Package,
) []*types.Package {
	seen := make(map[*types.Package]bool)
	out := make([]*types.Package, 0, len(pkg.Types.Imports())+len(pkg.Imports))
	add := func(p *types.Package) {
		if p != nil && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, imp := range pkg.Types.Imports() {
		add(imp)
	}
	for _, imp := range pkg.Imports {
		if imp == nil {
			continue
		}
		if imp.Types != nil {
			add(imp.Types)
		} else if loaded := byPath[imp.PkgPath]; loaded != nil {
			add(loaded.Types)
		}
	}
	return out
}

type exportedTypeFinder struct {
	pkgPath  string
	typeName string
	visited  map[types.Type]bool
}

func (f *exportedTypeFinder) matchObj(obj *types.TypeName) types.Object {
	if obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == f.pkgPath && obj.Name() == f.typeName {
		return obj
	}
	return nil
}

func (f *exportedTypeFinder) inExportedAPI(imp *types.Package) types.Object {
	scope := imp.Scope()
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		if obj == nil || !obj.Exported() {
			continue
		}
		if found := f.inType(obj.Type()); found != nil {
			return found
		}
	}
	return nil
}

func (f *exportedTypeFinder) inType(t types.Type) types.Object {
	if t == nil || f.visited[t] {
		return nil
	}
	f.visited[t] = true
	switch typ := t.(type) {
	case *types.Named:
		return f.inNamed(typ)
	case *types.Alias:
		return f.inAlias(typ)
	case *types.Pointer:
		return f.inType(typ.Elem())
	case *types.Slice:
		return f.inType(typ.Elem())
	case *types.Array:
		return f.inType(typ.Elem())
	case *types.Chan:
		return f.inType(typ.Elem())
	case *types.Map:
		return f.inTypes(typ.Key(), typ.Elem())
	case *types.Struct:
		return f.inStruct(typ)
	case *types.Interface:
		return f.inInterface(typ)
	case *types.Signature:
		return f.inSignature(typ)
	case *types.Tuple:
		return f.inTuple(typ)
	case *types.TypeParam:
		return f.inType(typ.Constraint())
	case *types.Union:
		return f.inUnion(typ)
	default:
		return nil
	}
}

func (f *exportedTypeFinder) inTypes(ts ...types.Type) types.Object {
	for _, t := range ts {
		if found := f.inType(t); found != nil {
			return found
		}
	}
	return nil
}

func (f *exportedTypeFinder) inNamed(named *types.Named) types.Object {
	if found := f.matchObj(named.Obj()); found != nil {
		return found
	}
	if found := f.inTypeParams(named.TypeParams()); found != nil {
		return found
	}
	if found := f.inTypeList(named.TypeArgs()); found != nil {
		return found
	}
	if found := f.inType(named.Underlying()); found != nil {
		return found
	}
	for m := range named.Methods() {
		if found := f.inType(m.Type()); found != nil {
			return found
		}
	}
	return nil
}

func (f *exportedTypeFinder) inAlias(alias *types.Alias) types.Object {
	if found := f.matchObj(alias.Obj()); found != nil {
		return found
	}
	if found := f.inTypeParams(alias.TypeParams()); found != nil {
		return found
	}
	if found := f.inTypeList(alias.TypeArgs()); found != nil {
		return found
	}
	return f.inType(alias.Rhs())
}

func (f *exportedTypeFinder) inStruct(st *types.Struct) types.Object {
	for field := range st.Fields() {
		if found := f.inType(field.Type()); found != nil {
			return found
		}
	}
	return nil
}

func (f *exportedTypeFinder) inInterface(iface *types.Interface) types.Object {
	for emb := range iface.EmbeddedTypes() {
		if found := f.inType(emb); found != nil {
			return found
		}
	}
	for m := range iface.ExplicitMethods() {
		if found := f.inType(m.Type()); found != nil {
			return found
		}
	}
	return nil
}

func (f *exportedTypeFinder) inSignature(sig *types.Signature) types.Object {
	if found := f.inTypeParams(sig.TypeParams()); found != nil {
		return found
	}
	if found := f.inTypeParams(sig.RecvTypeParams()); found != nil {
		return found
	}
	if found := f.inTuple(sig.Params()); found != nil {
		return found
	}
	return f.inTuple(sig.Results())
}

func (f *exportedTypeFinder) inTuple(tuple *types.Tuple) types.Object {
	if tuple == nil {
		return nil
	}
	for v := range tuple.Variables() {
		if found := f.inType(v.Type()); found != nil {
			return found
		}
	}
	return nil
}

func (f *exportedTypeFinder) inTypeParams(params *types.TypeParamList) types.Object {
	if params == nil {
		return nil
	}
	for tp := range params.TypeParams() {
		if found := f.inType(tp.Constraint()); found != nil {
			return found
		}
	}
	return nil
}

func (f *exportedTypeFinder) inTypeList(list *types.TypeList) types.Object {
	if list == nil {
		return nil
	}
	for t := range list.Types() {
		if found := f.inType(t); found != nil {
			return found
		}
	}
	return nil
}

func (f *exportedTypeFinder) inUnion(union *types.Union) types.Object {
	for term := range union.Terms() {
		if found := f.inType(term.Type()); found != nil {
			return found
		}
	}
	return nil
}

func hasStructAccessorFields(sr *rule.InstStructRule) bool {
	for _, f := range sr.NewField {
		if f != nil && f.Accessors {
			return true
		}
	}
	return false
}

func addStructAccessorsForName(
	rs *rule.InstRuleSet,
	added *linknameRuleSymbols,
	sr *rule.InstStructRule,
	structName string,
	structFile string,
) {
	for _, f := range sr.NewField {
		if f == nil || !f.Accessors {
			continue
		}
		base := linknameAddedDecl{
			marked:        true,
			kind:          linknameFunc,
			isAccessor:    true,
			structName:    structName,
			fieldType:     f.Type,
			structFile:    structFile,
			structImports: sr.Imports,
		}
		added.addForRuleSet(rs, rule.StructFieldGetterName(structName, f.Name), base)
		setter := base
		setter.isSetter = true
		added.addForRuleSet(rs, rule.StructFieldSetterName(structName, f.Name), setter)
	}
}

func parseOrReuseRuleFile(
	bctx *gobuild.Context,
	fset *token.FileSet,
	rs *rule.InstRuleSet,
	fr *rule.InstFileRule,
	cached map[string]parsedAddFile,
) (*goast.File, bool, error) {
	var af parsedAddFile
	var ok bool
	if fr.Path != util.InternalPath && cached != nil {
		host := linknameHostKey{importPath: rs.ModulePath, isTest: rs.IsTest}
		af, ok = cached[dedupRuleFileKey(host, fr)]
	}
	if ok {
		if af.excluded {
			return nil, false, nil
		}
		if af.parsed != nil {
			return af.parsed, true, nil
		}
		return parseDeferredSiblingFile(bctx, fset, af)
	}
	srcPath, data, err := imports.ReadFileRuleSource(fr)
	if err != nil {
		return nil, false, err
	}
	return parseDeferredSiblingFile(bctx, fset, parsedAddFile{fr: fr, srcPath: srcPath, data: data})
}

func recordAddedFileDecls(
	rs *rule.InstRuleSet,
	fset *token.FileSet,
	file *goast.File,
	added *linknameRuleSymbols,
) {
	dirs := parseFileLinknameDirectives(file)
	base := linknameAddedDecl{
		fset:       fset,
		file:       file,
		srcPkgPath: rs.ModulePath,
		srcPkgName: rs.PackageName,
		srcIsTest:  rs.IsTest,
	}
	for _, d := range file.Decls {
		switch decl := d.(type) {
		case *goast.FuncDecl:
			if decl.Recv != nil || decl.Body == nil || decl.Name == nil ||
				decl.Name.Name == "_" || decl.Name.Name == "init" {
				continue
			}
			entry := base
			entry.kind = linknameFunc
			entry.localName = decl.Name.Name
			recordRuleAddedDecl(rs, entry, dirs, added)
		case *goast.GenDecl:
			if decl.Tok != token.VAR {
				continue
			}
			recordAddedVarDecls(rs, decl, dirs, base, added)
		}
	}
}

func recordAddedVarDecls(
	rs *rule.InstRuleSet,
	decl *goast.GenDecl,
	dirs linknameFileDirectives,
	base linknameAddedDecl,
	added *linknameRuleSymbols,
) {
	for _, spec := range decl.Specs {
		vs, ok := spec.(*goast.ValueSpec)
		if !ok {
			continue
		}
		for _, name := range vs.Names {
			if name == nil || name.Name == "_" {
				continue
			}
			isLinknamePullVar := len(vs.Values) == 0 && len(dirs.twoArgByName[name.Name]) > 0
			if isLinknamePullVar {
				continue
			}
			entry := base
			entry.kind = linknameVar
			entry.localName = name.Name
			recordRuleAddedDecl(rs, entry, dirs, added)
		}
	}
}

func recordRuleAddedDecl(
	rs *rule.InstRuleSet,
	decl linknameAddedDecl,
	dirs linknameFileDirectives,
	added *linknameRuleSymbols,
) {
	if targets := dirs.twoArgByName[decl.localName]; len(targets) > 0 {
		owner := linknameTestOwner(rs.ModulePath, rs.IsTest)
		decl.marked = true
		for _, target := range targets {
			added.add(target.pkg, owner, target.sym, decl)
		}
		return
	}
	_, decl.marked = dirs.oneArg[decl.localName]
	added.addForRuleSet(rs, decl.localName, decl)
}

func (sp *setupPhase) collectLinknameBundles(matched []*rule.InstRuleSet) ([]*linknameHostBundle, error) {
	bundles, _, _, err := sp.collectLinknameBundlesWithCache(matched)
	return bundles, err
}

func (sp *setupPhase) collectLinknameBundlesWithCache(
	matched []*rule.InstRuleSet,
) ([]*linknameHostBundle, *token.FileSet, map[string]parsedAddFile, error) {
	bctx := sp.getBuildContext()
	sharedFset := token.NewFileSet()
	seenRules := make(map[string]struct{})
	cached := make(map[string]parsedAddFile)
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
				return nil, nil, nil, err
			}
			if !keep {
				cached[dedupKey] = parsedAddFile{excluded: true}
				continue
			}
			af.pkgName = rs.PackageName
			if len(af.checks) > 0 {
				hostsWithChecks[host] = true
			}
			cached[dedupKey] = af
			candidates = append(candidates, af)
		}
	}

	if len(hostsWithChecks) == 0 {
		return nil, nil, nil, nil
	}
	bundles, err := assembleHostBundles(bctx, sharedFset, candidates, hostsWithChecks, cached)
	if err != nil {
		return nil, nil, nil, err
	}
	return bundles, sharedFset, cached, nil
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
	for _, dir := range parseFileLinknameDirectives(parsed).twoArg {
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
	cached map[string]parsedAddFile,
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
				af.excluded = true
				af.deferred = false
				cached[dedupRuleFileKey(af.host, af.fr)] = af
				continue
			}
			af.parsed = parsed
			af.deferred = false
			cached[dedupRuleFileKey(af.host, af.fr)] = af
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
	return sanitizeFileForTypeCheck(file, "", false)
}

func sanitizeFileForTypeCheck(file *goast.File, pkgName string, keepUntypedVarInits bool) *goast.File {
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
			if sanitized := sanitizeGenDecl(decl, keepUntypedVarInits); sanitized != nil {
				decls = append(decls, sanitized)
			}
		default:
			decls = append(decls, decl)
		}
	}

	fileCopy := *file
	if pkgName != "" && file.Name != nil {
		nameCopy := *file.Name
		nameCopy.Name = pkgName
		fileCopy.Name = &nameCopy
	}
	fileCopy.Decls = decls
	return &fileCopy
}

func sanitizeGenDecl(decl *goast.GenDecl, keepUntypedVarInits bool) goast.Decl {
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
			continue
		}
		if keepUntypedVarInits {
			filteredSpecs = append(filteredSpecs, vs)
		}
	}
	if len(filteredSpecs) == 0 {
		return nil
	}
	declCopy := *decl
	declCopy.Specs = filteredSpecs
	return &declCopy
}

func parseFileLinknameDirectives(file *goast.File) linknameFileDirectives {
	bodyRanges := collectFuncBodyRanges(file)
	dirs := linknameFileDirectives{
		twoArgByName: make(map[string][]linknameTarget),
		oneArg:       make(map[string]struct{}),
	}
	for _, cg := range file.Comments {
		if cg == nil || insideFuncBody(cg.Pos(), bodyRanges) {
			continue
		}
		for _, comment := range cg.List {
			if dir, ok := parseLinknameComment(comment.Text); ok {
				dirs.twoArg = append(dirs.twoArg, dir)
				dirs.twoArgByName[dir.localName] = append(dirs.twoArgByName[dir.localName], dir.target)
				continue
			}
			if localName, ok := parseOneArgLinknameComment(comment.Text); ok {
				dirs.oneArg[localName] = struct{}{}
			}
		}
	}
	return dirs
}

func linknameFields(text string) ([]string, bool) {
	rest, ok := strings.CutPrefix(text, linknameDirectivePrefix)
	if !ok || rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
		return nil, false
	}
	return strings.Fields(rest), true
}

func parseOneArgLinknameComment(text string) (string, bool) {
	fields, ok := linknameFields(text)
	if !ok || len(fields) != 1 {
		return "", false
	}
	localName := fields[0]
	if !token.IsIdentifier(localName) || localName == "_" {
		return "", false
	}
	return localName, true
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
	fields, ok := linknameFields(text)
	if !ok || len(fields) != linknameArgCount {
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
	ruleAdded    *linknameRuleSymbols
}

func (sp *setupPhase) loadLinknamePackages(
	ctx context.Context,
	req linknameLoadRequest,
	typeCtx *types.Context,
) (*linknameLoadedPackages, error) {
	mainTargets := req.mainTargets
	patterns, testTargets, needCmdLine := collectLinknameLoadPlan(
		req.bundles, req.varSets, req.hookPkgPaths, mainTargets, req.ruleAdded,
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
	var testBasePkgs map[string]*packages.Package
	if len(testTargets) > 0 {
		resolveTestHostPackages(testTargets, testHostSyntax, byPath, hostPkgs, typeCtx)
		if testHostSyntax != nil {
			testBasePkgs = testHostSyntax.augmentedBase
		}
	}

	return &linknameLoadedPackages{byPath: byPath, hostPkgs: hostPkgs, testBasePkgs: testBasePkgs}, nil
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
	ruleAdded *linknameRuleSymbols,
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
		hostTestOwner := linknameTestOwner(bundle.host.importPath, bundle.host.isTest)
		for _, imp := range bundle.imports {
			patternSet[imp] = struct{}{}
		}
		for _, ch := range bundle.checks {
			if ch.target.pkg == mainPackagePath {
				needMain = true
			} else {
				patternSet[ch.target.pkg] = struct{}{}
			}
			collectRuleAddedTargetImports(ch, hostTestOwner, ruleAdded, patternSet)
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

func collectRuleAddedTargetImports(
	ch *linknameCheck,
	hostTestOwner string,
	ruleAdded *linknameRuleSymbols,
	patternSet map[string]struct{},
) {
	decl, ok := ruleAdded.lookup(ch.target.pkg, hostTestOwner, ch.target.sym, false)
	if !ok {
		return
	}
	if decl.isAccessor {
		for _, impPath := range decl.structImports {
			if impPath != "" && impPath != linknameCImport && impPath != unsafePackageName {
				patternSet[impPath] = struct{}{}
			}
		}
		return
	}
	for _, f := range ruleAdded.filesForDecl(decl) {
		for _, imp := range f.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if impPath != "" && impPath != linknameCImport && impPath != unsafePackageName {
				patternSet[impPath] = struct{}{}
			}
		}
	}
	if !decl.srcIsTest && decl.srcPkgPath != "" &&
		decl.srcPkgPath != ch.target.pkg &&
		decl.srcPkgPath != mainPackagePath &&
		decl.srcPkgPath != pkgload.CommandLineArgumentsPackage {
		patternSet[decl.srcPkgPath] = struct{}{}
	}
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
	ruleAdded *linknameRuleSymbols,
	synthetic *exposeVarSymbols,
) error {
	basePkg := loaded.hostPkgs[bundle.host]
	pkgName := resolveBundlePkgName(bundle, basePkg)
	for _, f := range bundle.files {
		name := *f.Name
		name.Name = pkgName
		f.Name = &name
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
		testOwner: linknameTestOwner(bundle.host.importPath, bundle.host.isTest),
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
		targetEnv := linknameTargetEnv{
			byPath:        loaded.byPath,
			typeCtx:       typeCtx,
			ruleAdded:     ruleAdded,
			synthetic:     synthetic,
			scope:         scope,
			hostTestOwner: linknameTestOwner(bundle.host.importPath, bundle.host.isTest),
		}
		if err := checkTargetMatch(ch, bridgeObj, targetEnv); err != nil {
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

type linknameTargetEnv struct {
	byPath        map[string]*packages.Package
	typeCtx       *types.Context
	ruleAdded     *linknameRuleSymbols
	synthetic     *exposeVarSymbols
	scope         linknameConsumerScope
	hostTestOwner string
}

func checkTargetMatch(ch *linknameCheck, bridgeObj types.Object, env linknameTargetEnv) error {
	if synObjs := env.synthetic.lookup(ch.target, env.scope.testOwner, env.scope.mainDir); len(synObjs) > 0 {
		sizes := linknameTypesSizes(env.byPath[ch.target.pkg])
		for _, synObj := range synObjs {
			if err := checkObjectKindAndType(ch, bridgeObj, synObj, sizes); err != nil {
				return err
			}
		}
		if ch.hasNoescape {
			return generatedFuncNoescapeError(fmt.Sprintf("rule %q", ch.ruleName), ch)
		}
		return nil
	}

	extPkg := env.byPath[ch.target.pkg]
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
		requirePush := extPkg.Module == nil && extPkg.PkgPath != pkgload.CommandLineArgumentsPackage
		if decl, ok := env.ruleAdded.lookup(ch.target.pkg, env.hostTestOwner, ch.target.sym, requirePush); ok {
			return checkRuleAddedTargetMatch(ch, bridgeObj, extPkg, env, decl)
		}
		return ex.Newf(
			"rule %q (%s:%d): //go:linkname %s target symbol %q not found in package %q",
			ch.ruleName, ch.sourceFile, ch.line, ch.localName, ch.target.sym, ch.target.pkg,
		)
	}

	if err := checkObjectKindAndType(ch, bridgeObj, targetObj, linknameTypesSizes(extPkg)); err != nil {
		return err
	}

	if ch.hasNoescape {
		return checkNoescapeCompatibility(ch, extPkg)
	}
	return nil
}

func checkRuleAddedTargetMatch(
	ch *linknameCheck,
	bridgeObj types.Object,
	extPkg *packages.Package,
	env linknameTargetEnv,
	decl linknameAddedDecl,
) error {
	targetObj, checkErr := typeCheckRuleAddedDecl(ch, extPkg, env, decl)
	if targetObj == nil || containsInvalidType(targetObj.Type(), make(map[types.Type]bool)) {
		if err := checkTargetKind(ch, decl.kind.label()); err != nil {
			return err
		}
		if checkErr != nil {
			return ex.Wrapf(
				checkErr,
				"rule %q (%s:%d): type-checking rule-added //go:linkname target %s.%s",
				ch.ruleName, ch.sourceFile, ch.line, ch.target.pkg, ch.target.sym,
			)
		}
		return ex.Newf(
			"rule %q (%s:%d): failed to resolve type of rule-added //go:linkname target %s.%s",
			ch.ruleName, ch.sourceFile, ch.line, ch.target.pkg, ch.target.sym,
		)
	}

	hostPkg := resolveRuleAddedHostPkg(ch, extPkg, env.byPath, decl)
	if err := checkObjectKindAndType(ch, bridgeObj, targetObj, linknameTypesSizes(hostPkg)); err != nil {
		return err
	}

	if ch.hasNoescape {
		return checkNoescapeForFunc(ch, true, false)
	}
	return nil
}

func typeCheckRuleAddedDecl(
	ch *linknameCheck,
	extPkg *packages.Package,
	env linknameTargetEnv,
	decl linknameAddedDecl,
) (types.Object, error) {
	hostPkg := resolveRuleAddedHostPkg(ch, extPkg, env.byPath, decl)
	pkgName := resolveRuleAddedPkgName(hostPkg, decl)

	var (
		fset        *token.FileSet
		targetFiles []*goast.File
		lookupName  string
	)
	if decl.isAccessor {
		fset = token.NewFileSet()
		targetFile, err := synthesizeAccessorFile(fset, pkgName, ch.target.sym, decl, extPkg)
		if err != nil {
			return nil, err
		}
		targetFiles = []*goast.File{targetFile}
		lookupName = ch.target.sym
	} else {
		rawFiles := env.ruleAdded.filesForDecl(decl)
		if len(rawFiles) == 0 {
			return nil, ex.Newf("missing rule-added source file for %s.%s", ch.target.pkg, ch.target.sym)
		}
		fset = decl.fset
		targetFiles = make([]*goast.File, 0, len(rawFiles))
		for _, f := range rawFiles {
			targetFiles = append(targetFiles, sanitizeFileForTypeCheck(f, pkgName, true))
		}
		lookupName = decl.localName
	}

	synthTarget := types.NewPackage(hostPkg.PkgPath, pkgName)
	populateScopeFromHostPkg(synthTarget, hostPkg)

	var firstErr error
	cfg := newLinknameTypesConfig(
		env.typeCtx,
		hostPkg,
		env.byPath,
		nil,
		func(err error) {
			if firstErr == nil {
				firstErr = err
			}
		},
	)
	if err := types.NewChecker(cfg, fset, synthTarget, nil).Files(targetFiles); err != nil &&
		firstErr == nil {
		firstErr = err
	}
	return synthTarget.Scope().Lookup(lookupName), firstErr
}

func resolveRuleAddedHostPkg(
	ch *linknameCheck,
	extPkg *packages.Package,
	byPath map[string]*packages.Package,
	decl linknameAddedDecl,
) *packages.Package {
	if !decl.isAccessor && decl.srcPkgPath != "" && decl.srcPkgPath != ch.target.pkg {
		if srcPkg, ok := byPath[decl.srcPkgPath]; ok && srcPkg != nil && srcPkg.Types != nil {
			return srcPkg
		}
	}
	return extPkg
}

func resolveRuleAddedPkgName(hostPkg *packages.Package, decl linknameAddedDecl) string {
	if hostPkg != nil && hostPkg.Name != "" {
		return hostPkg.Name
	}
	if decl.srcPkgName != "" {
		return decl.srcPkgName
	}
	return mainPackagePath
}

func synthesizeAccessorFile(
	fset *token.FileSet,
	pkgName string,
	sym string,
	decl linknameAddedDecl,
	extPkg *packages.Package,
) (*goast.File, error) {
	importBlock := buildAccessorImports(extPkg, decl)
	sig := "(*" + decl.structName + ") " + decl.fieldType
	if decl.isSetter {
		sig = "(*" + decl.structName + ", " + decl.fieldType + ")"
	}
	src := "package " + pkgName + "\n" + importBlock + "func " + sym + sig + "\n"
	return parser.ParseFile(fset, "<struct-accessor>", src, 0)
}

func buildAccessorImports(extPkg *packages.Package, decl linknameAddedDecl) string {
	seenAliases := make(map[string]struct{})
	seenPaths := make(map[string]struct{})
	var lines []string
	hasUnsafe := false

	addImport := func(alias, impPath string) {
		if impPath == "" {
			return
		}
		if impPath == unsafePackageName {
			hasUnsafe = true
		}
		if alias != "" && alias != "_" {
			if _, ok := seenAliases[alias]; ok {
				return
			}
		}
		if _, ok := seenPaths[impPath]; ok && alias == "" {
			return
		}
		if alias != "" && alias != "_" {
			seenAliases[alias] = struct{}{}
		}
		seenPaths[impPath] = struct{}{}
		if alias != "" {
			lines = append(lines, "\t"+alias+` "`+impPath+`"`)
		} else {
			lines = append(lines, "\t"+`"`+impPath+`"`)
		}
	}

	if f := findStructSyntaxFile(extPkg, decl.structFile); f != nil {
		for _, imp := range f.Imports {
			alias := ""
			if imp.Name != nil {
				alias = imp.Name.Name
			}
			addImport(alias, strings.Trim(imp.Path.Value, `"`))
		}
	}

	if len(decl.structImports) > 0 {
		aliases := slices.Sorted(maps.Keys(decl.structImports))
		for _, alias := range aliases {
			addImport(alias, decl.structImports[alias])
		}
	}

	if !hasUnsafe {
		lines = append(lines, "\t"+`"`+unsafePackageName+`"`)
	}
	if len(lines) == 0 {
		return ""
	}
	return "import (\n" + strings.Join(lines, "\n") + "\n)\n"
}

func findStructSyntaxFile(extPkg *packages.Package, structFile string) *goast.File {
	if extPkg == nil || extPkg.Fset == nil || structFile == "" {
		return nil
	}
	cleanTarget := filepath.Clean(structFile)
	for _, f := range extPkg.Syntax {
		if filepath.Clean(extPkg.Fset.Position(f.Pos()).Filename) == cleanTarget {
			return f
		}
	}
	baseTarget := filepath.Base(cleanTarget)
	for _, f := range extPkg.Syntax {
		if filepath.Base(extPkg.Fset.Position(f.Pos()).Filename) == baseTarget {
			return f
		}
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

func checkObjectKindAndType(ch *linknameCheck, bridgeObj, targetObj types.Object, sizes types.Sizes) error {
	return checkLinknameObjectMatch(fmt.Sprintf("rule %q", ch.ruleName), ch, bridgeObj, targetObj, sizes)
}

func checkLinknameObjectMatch(
	owner string, ch *linknameCheck, bridgeObj, targetObj types.Object, sizes types.Sizes,
) error {
	if err := checkTargetKindForOwner(owner, ch, describeTargetKind(targetObj)); err != nil {
		return err
	}

	if !linknameTypesMatch(bridgeObj.Type(), targetObj.Type(), sizes) {
		return ex.Newf(
			"%s (%s:%d): //go:linkname %s signature mismatch with %s.%s: got %s, want %s",
			owner, ch.sourceFile, ch.line, ch.localName, ch.target.pkg, ch.target.sym,
			types.TypeString(bridgeObj.Type(), nil),
			types.TypeString(targetObj.Type(), nil),
		)
	}
	return nil
}

func checkTargetKind(ch *linknameCheck, targetKind string) error {
	return checkTargetKindForOwner(fmt.Sprintf("rule %q", ch.ruleName), ch, targetKind)
}

func checkTargetKindForOwner(owner string, ch *linknameCheck, targetKind string) error {
	switch ch.kind {
	case linknameFunc:
		if targetKind != linknameFuncLabel {
			return ex.Newf(
				"%s (%s:%d): //go:linkname %s declares a func, but %s.%s is a %s",
				owner, ch.sourceFile, ch.line, ch.localName, ch.target.pkg, ch.target.sym, targetKind,
			)
		}
	case linknameVar:
		if targetKind != linknameVarLabel {
			return ex.Newf(
				"%s (%s:%d): //go:linkname %s declares a var, but %s.%s is a %s",
				owner, ch.sourceFile, ch.line, ch.localName, ch.target.pkg, ch.target.sym, targetKind,
			)
		}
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
		return linknameVarLabel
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
	return checkNoescapeForFunc(ch, targetFD.Body != nil, hasNoescapeDirective(targetFD.Doc))
}

func checkNoescapeForFunc(ch *linknameCheck, hasBody, targetHasNoescape bool) error {
	if hasBody {
		return ex.Newf(
			"rule %q (%s:%d): //go:noescape on //go:linkname %s targets Go function %s.%s "+
				"which has a body (escape analysis is not checked across //go:linkname)",
			ch.ruleName, ch.sourceFile, ch.line, ch.localName, ch.target.pkg, ch.target.sym,
		)
	}
	if !targetHasNoescape {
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
