// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"context"
	"errors"
	goast "go/ast"
	gobuild "go/build"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"net/url"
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
}

type linknameRuleSymbolKey struct {
	pkgPath   string
	testOwner string
}

type linknameRuleSymbols map[linknameRuleSymbolKey]map[string]bool

func linknameTestOwner(importPath string, isTest bool) string {
	if isTest || strings.HasSuffix(importPath, "_test") {
		return strings.TrimSuffix(importPath, "_test")
	}
	return ""
}

func (s linknameRuleSymbols) add(pkgPath, testOwner, sym string, marked bool) {
	if pkgPath == "" || sym == "" {
		return
	}
	key := linknameRuleSymbolKey{pkgPath: pkgPath, testOwner: testOwner}
	if s[key] == nil {
		s[key] = make(map[string]bool)
	}
	s[key][sym] = s[key][sym] || marked
}

func (s linknameRuleSymbols) addForRuleSet(rs *rule.InstRuleSet, sym string, marked bool) {
	owner := linknameTestOwner(rs.ModulePath, rs.IsTest)
	s.add(rs.ModulePath, owner, sym, marked)
	if !rs.IsTest && rs.PackageName == mainPackagePath && rs.ModulePath != mainPackagePath {
		s.add(mainPackagePath, "", sym, marked)
	}
}

func (s linknameRuleSymbols) allows(pkgPath, hostTestOwner, sym string, requirePush bool) bool {
	if marked, ok := s[linknameRuleSymbolKey{pkgPath: pkgPath}][sym]; ok && (!requirePush || marked) {
		return true
	}
	if hostTestOwner == "" {
		return false
	}
	if marked, ok := s[linknameRuleSymbolKey{pkgPath: pkgPath, testOwner: hostTestOwner}][sym]; ok &&
		(!requirePush || marked) {
		return true
	}
	if pkgPath == mainPackagePath {
		marked, ok := s[linknameRuleSymbolKey{pkgPath: mainPackagePath, testOwner: mainPackagePath}][sym]
		return ok && (!requirePush || marked)
	}
	return false
}

type linknameFileDirectives struct {
	twoArg       []linknameDirective
	twoArgByName map[string][]linknameTarget
	oneArg       map[string]struct{}
}

// validateAddFileLinknames checks active add_file rules for bodyless
// //go:linkname declarations against their target symbols during setup.
func (sp *setupPhase) validateAddFileLinknames(
	ctx context.Context,
	matched []*rule.InstRuleSet,
	allPkgs []*packages.Package,
) error {
	bundles, err := sp.collectLinknameBundles(matched)
	if err != nil {
		return err
	}
	if len(bundles) == 0 {
		return nil
	}

	typeCtx := types.NewContext()
	loaded, err := sp.loadLinknamePackages(ctx, bundles, allPkgs, typeCtx)
	if err != nil {
		return err
	}

	ruleAdded, err := sp.collectRuleAddedSymbols(matched, loaded)
	if err != nil {
		return err
	}

	for _, bundle := range bundles {
		if err = sp.validateBundleLinknames(bundle, loaded, typeCtx, ruleAdded); err != nil {
			return err
		}
	}
	return nil
}

func (sp *setupPhase) collectRuleAddedSymbols(
	matched []*rule.InstRuleSet,
	loaded *linknameLoadedPackages,
) (linknameRuleSymbols, error) {
	type seenRuleFileKey struct {
		importPath   string
		isTest       bool
		path         string
		resolvedPath string
		file         string
	}
	bctx := sp.getBuildContext()
	fset := token.NewFileSet()
	seenFiles := make(map[seenRuleFileKey]struct{})
	added := make(linknameRuleSymbols)

	for _, rs := range matched {
		if rs == nil {
			continue
		}
		if err := collectStructAccessorSymbols(rs, added, loaded); err != nil {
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

			if err := collectFileRuleSymbols(bctx, fset, rs, fr, added); err != nil {
				return nil, err
			}
		}
	}
	return added, nil
}

func collectStructAccessorSymbols(
	rs *rule.InstRuleSet,
	added linknameRuleSymbols,
	loaded *linknameLoadedPackages,
) error {
	for _, filePath := range slices.Sorted(maps.Keys(rs.StructRules)) {
		var parsedFile *dst.File
		for _, sr := range rs.StructRules[filePath] {
			if sr == nil {
				continue
			}
			accessorFields := structAccessorFieldNames(sr)
			if len(accessorFields) == 0 {
				continue
			}
			if !sr.Struct.IsPattern() {
				addStructAccessorsForName(rs, added, sr.Struct.Name, accessorFields)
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
				addStructAccessorsForName(rs, added, structName, accessorFields)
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
	if sr.Struct.HasImplements() && len(rs.FileRules) == 0 {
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

func structAccessorFieldNames(sr *rule.InstStructRule) []string {
	var names []string
	for _, f := range sr.NewField {
		if f != nil && f.Accessors {
			names = append(names, f.Name)
		}
	}
	return names
}

func addStructAccessorsForName(
	rs *rule.InstRuleSet,
	added linknameRuleSymbols,
	structName string,
	fieldNames []string,
) {
	for _, fieldName := range fieldNames {
		added.addForRuleSet(rs, rule.StructFieldGetterName(structName, fieldName), true)
		added.addForRuleSet(rs, rule.StructFieldSetterName(structName, fieldName), true)
	}
}

func collectFileRuleSymbols(
	bctx *gobuild.Context,
	fset *token.FileSet,
	rs *rule.InstRuleSet,
	fr *rule.InstFileRule,
	added linknameRuleSymbols,
) error {
	srcPath, data, err := imports.ReadFileRuleSource(fr)
	if err != nil {
		return err
	}
	match, err := ast.MatchFileConstraints(bctx, fr.ResolvedPath, fr.File, data)
	if err != nil {
		return ex.Wrapf(err, "matching build constraints for %s", srcPath)
	}
	if !match {
		return nil
	}
	stripped := ast.StripBuildIgnoreTag(string(data))
	parsed, err := parser.ParseFile(fset, srcPath, stripped, parser.ParseComments)
	if err != nil {
		return ex.Wrapf(err, "parsing rule source file %s", srcPath)
	}
	recordAddedFileDecls(rs, parsed, added)
	return nil
}

func recordAddedFileDecls(rs *rule.InstRuleSet, file *goast.File, added linknameRuleSymbols) {
	dirs := parseFileLinknameDirectives(file)
	for _, d := range file.Decls {
		switch decl := d.(type) {
		case *goast.FuncDecl:
			if decl.Recv != nil || decl.Body == nil || decl.Name == nil ||
				decl.Name.Name == "_" || decl.Name.Name == "init" {
				continue
			}
			recordRuleAddedDecl(rs, decl.Name.Name, dirs, added)
		case *goast.GenDecl:
			if decl.Tok != token.VAR {
				continue
			}
			recordAddedVarDecls(rs, decl, dirs, added)
		}
	}
}

func recordAddedVarDecls(
	rs *rule.InstRuleSet,
	decl *goast.GenDecl,
	dirs linknameFileDirectives,
	added linknameRuleSymbols,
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
			recordRuleAddedDecl(rs, name.Name, dirs, added)
		}
	}
}

func recordRuleAddedDecl(
	rs *rule.InstRuleSet,
	localName string,
	dirs linknameFileDirectives,
	added linknameRuleSymbols,
) {
	if targets := dirs.twoArgByName[localName]; len(targets) > 0 {
		owner := linknameTestOwner(rs.ModulePath, rs.IsTest)
		for _, target := range targets {
			added.add(target.pkg, owner, target.sym, true)
		}
		return
	}
	_, hasOneArg := dirs.oneArg[localName]
	added.addForRuleSet(rs, localName, hasOneArg)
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
		host := linknameHostKey{importPath: rs.ModulePath, isTest: rs.IsTest}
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
	return host.importPath + "\x00" + testFlag + "\x00" + fr.ResolvedPath + "\x00" + fr.File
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

func parseOneArgLinknameComment(text string) (string, bool) {
	rest, ok := strings.CutPrefix(text, linknameDirectivePrefix)
	if !ok || rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
		return "", false
	}
	fields := strings.Fields(rest)
	if len(fields) != 1 {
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

func (sp *setupPhase) loadLinknamePackages(
	ctx context.Context,
	bundles []*linknameHostBundle,
	allPkgs []*packages.Package,
	typeCtx *types.Context,
) (*linknameLoadedPackages, error) {
	mainTargets := resolveMainPackageTargets(allPkgs)
	patterns, testTargets, needCmdLine := collectLinknameLoadPlan(bundles, mainTargets)

	var cmdPkg *packages.Package
	if needCmdLine {
		var found bool
		var err error
		cmdPkg, found, err = sp.loadCmdLineHostSyntax(ctx, mainTargets.cmdLineFiles, allPkgs)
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

	hostPkgs := resolveBundleHostPackages(bundles, byPath, mainTargets)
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
	mainTargets mainPackageTargets,
) ([]string, []linknameHostKey, bool) {
	patternSet := make(map[string]struct{})
	var testTargets []linknameHostKey
	needCmdLine := false
	needMain := false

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
		switch {
		case bundle.host.importPath == pkgload.CommandLineArgumentsPackage:
			needCmdLine = true
		case bundle.host.importPath == mainPackagePath:
			needMain = true
		case bundle.host.isTest || strings.HasSuffix(bundle.host.importPath, "_test"):
			testTargets = append(testTargets, bundle.host)
		case bundle.host.importPath != "":
			patternSet[bundle.host.importPath] = struct{}{}
		}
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

	hostPkgs := make(map[linknameHostKey]*packages.Package, len(bundles))
	for _, bundle := range bundles {
		if bundle.host.isTest || strings.HasSuffix(bundle.host.importPath, "_test") {
			continue
		}
		if pkg, ok := byPath[bundle.host.importPath]; ok {
			hostPkgs[bundle.host] = pkg
		}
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
	basePatterns := make([]string, 0, len(targets))
	seenBase := make(map[string]struct{})
	for _, h := range targets {
		base := strings.TrimSuffix(h.importPath, "_test")
		if _, ok := seenBase[base]; !ok {
			seenBase[base] = struct{}{}
			basePatterns = append(basePatterns, base)
		}
	}
	slices.Sort(basePatterns)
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
		isExternalTest := strings.HasSuffix(h.importPath, "_test")
		for _, pkg := range loaded {
			if pkg.PkgPath != h.importPath {
				continue
			}
			if !isExternalTest && !strings.HasSuffix(pkg.ID, ".test]") {
				continue
			}
			res.hosts[h] = pkg
			break
		}
	}
	return res, nil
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
			typeCheckTestHostPackage(testPkg, byPath[h.importPath], byPath, typeCtx)
		}
		hostPkgs[h] = testPkg
	}
}

func sanitizeTestFileForTypeCheck(file *goast.File, omitMethods bool) *goast.File {
	decls := make([]goast.Decl, 0, len(file.Decls))
	for _, d := range file.Decls {
		fd, ok := d.(*goast.FuncDecl)
		if !ok {
			decls = append(decls, d)
			continue
		}
		if omitMethods && fd.Recv != nil {
			continue
		}
		declCopy := *fd
		declCopy.Body = nil
		decls = append(decls, &declCopy)
	}
	fileCopy := *file
	fileCopy.Decls = decls
	return &fileCopy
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
	populateScopeFromHostPkg(synth, basePkg)

	files := make([]*goast.File, 0, len(testPkg.Syntax))
	for _, f := range testPkg.Syntax {
		if basePkg != nil && !strings.HasSuffix(testPkg.Fset.Position(f.Pos()).Filename, "_test.go") {
			continue
		}
		files = append(files, sanitizeTestFileForTypeCheck(f, basePkg != nil))
	}
	if len(files) > 0 {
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
		_ = types.NewChecker(cfg, testPkg.Fset, synth, nil).Files(files)
		if len(testPkg.Errors) == 0 && len(checkErrors) > 0 {
			testPkg.Errors = checkErrors
		}
	}
	testPkg.Types = synth
}

func (sp *setupPhase) validateBundleLinknames(
	bundle *linknameHostBundle,
	loaded *linknameLoadedPackages,
	typeCtx *types.Context,
	ruleAdded linknameRuleSymbols,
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
		hostTestOwner := linknameTestOwner(bundle.host.importPath, bundle.host.isTest)
		if err := sp.checkTargetMatch(ch, bridgeObj, loaded.byPath, ruleAdded, hostTestOwner); err != nil {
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

func (sp *setupPhase) checkTargetMatch(
	ch *linknameCheck,
	bridgeObj types.Object,
	byPath map[string]*packages.Package,
	ruleAdded linknameRuleSymbols,
	hostTestOwner string,
) error {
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
		requirePush := extPkg.Module == nil
		if ruleAdded.allows(ch.target.pkg, hostTestOwner, ch.target.sym, requirePush) {
			sp.Debug(
				"Skipping //go:linkname target check for rule-added symbol",
				"rule", ch.ruleName,
				"local", ch.localName,
				"target_pkg", ch.target.pkg,
				"target_sym", ch.target.sym,
			)
			return nil
		}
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

func checkObjectKindAndType(ch *linknameCheck, bridgeObj, targetObj types.Object) error {
	targetKind := describeTargetKind(targetObj)
	switch ch.kind {
	case linknameFunc:
		if _, ok := targetObj.(*types.Func); !ok {
			return ex.Newf(
				"rule %q (%s:%d): //go:linkname %s declares a func, but %s.%s is a %s",
				ch.ruleName, ch.sourceFile, ch.line, ch.localName, ch.target.pkg, ch.target.sym, targetKind,
			)
		}
	case linknameVar:
		if _, ok := targetObj.(*types.Var); !ok {
			return ex.Newf(
				"rule %q (%s:%d): //go:linkname %s declares a var, but %s.%s is a %s",
				ch.ruleName, ch.sourceFile, ch.line, ch.localName, ch.target.pkg, ch.target.sym, targetKind,
			)
		}
	}

	if !types.Identical(bridgeObj.Type(), targetObj.Type()) {
		return ex.Newf(
			"rule %q (%s:%d): //go:linkname %s signature mismatch with %s.%s: got %s, want %s",
			ch.ruleName, ch.sourceFile, ch.line, ch.localName, ch.target.pkg, ch.target.sym,
			types.TypeString(bridgeObj.Type(), nil),
			types.TypeString(targetObj.Type(), nil),
		)
	}
	return nil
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
