// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"cmp"
	"fmt"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/pkgload"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

func collectExposeVarSets(matched []*rule.InstRuleSet) []*rule.InstRuleSet {
	var sets []*rule.InstRuleSet
	for _, rs := range matched {
		if rs != nil && len(rs.VarRules) > 0 {
			sets = append(sets, rs)
		}
	}
	return sets
}

func collectHookPackagesForExposeVars(
	matched []*rule.InstRuleSet,
	allPkgs []*packages.Package,
) []string {
	pkgDirs := make(map[string]string)
	for _, pkg := range allPkgs {
		if pkg != nil && pkg.PkgPath != "" && len(pkg.GoFiles) > 0 {
			pkgDirs[pkg.PkgPath] = filepath.Dir(pkg.GoFiles[0])
		}
	}

	candidates := make(map[string]string)
	for _, rs := range matched {
		if rs != nil {
			addRuleSetHookCandidates(rs, pkgDirs, candidates)
		}
	}

	kept := make([]string, 0, len(candidates))
	for _, pkgPath := range slices.Sorted(maps.Keys(candidates)) {
		dir := candidates[pkgPath]
		if dir != "" && !dirContainsMarker(dir, rule.VarGetterPrefix) {
			continue
		}
		kept = append(kept, pkgPath)
	}
	return kept
}

func addRuleSetHookCandidates(
	rs *rule.InstRuleSet,
	pkgDirs map[string]string,
	candidates map[string]string,
) {
	for _, fr := range rs.AllFuncRules() {
		if fr != nil && fr.Path != "" && fr.Path != util.InternalPath && candidates[fr.Path] == "" {
			candidates[fr.Path] = cmp.Or(fr.ResolvedPath, pkgDirs[fr.Path])
		}
	}
	for _, fr := range rs.FileRules {
		if fr == nil {
			continue
		}
		for _, p := range fr.LinkPaths() {
			if p == "" || p == util.InternalPath || candidates[p] != "" {
				continue
			}
			dir := pkgDirs[p]
			if dir == "" && p == fr.Path {
				dir = fr.ResolvedPath
			}
			candidates[p] = dir
		}
	}
}

// dirContainsMarker reports whether any non-test Go file in dir contains marker.
// On read errors it fails open (returns true) so setup still loads and validates the package.
func dirContainsMarker(dir, marker string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return true
	}
	needle := []byte(marker)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join(dir, name))
		if readErr != nil {
			return true
		}
		if bytes.Contains(data, needle) {
			return true
		}
	}
	return false
}

type exposeVarSymbolKey struct {
	target    linknameTarget
	testOwner string
	mainDir   string
}

type exposeVarSymbols struct {
	entries map[exposeVarSymbolKey]*types.Func
}

func newExposeVarSymbols() *exposeVarSymbols {
	return &exposeVarSymbols{entries: make(map[exposeVarSymbolKey]*types.Func)}
}

func (s *exposeVarSymbols) len() int {
	if s == nil {
		return 0
	}
	return len(s.entries)
}

func (s *exposeVarSymbols) put(target linknameTarget, testOwner, mainDir string, fn *types.Func) {
	s.entries[exposeVarSymbolKey{
		target:    target,
		testOwner: testOwner,
		mainDir:   mainDir,
	}] = fn
}

// lookup returns the getters a host can link to. A non-main target yields at
// most one getter: the host's test-owned entry, else the plain entry. A main
// target yields one getter per main directory that the host can see.
func (s *exposeVarSymbols) lookup(target linknameTarget, hostTestOwner, hostMainDir string) []*types.Func {
	if s == nil || len(s.entries) == 0 {
		return nil
	}
	if target.pkg != mainPackagePath {
		if hostTestOwner != "" {
			if fn, ok := s.entries[exposeVarSymbolKey{target: target, testOwner: hostTestOwner}]; ok {
				return []*types.Func{fn}
			}
		}
		if fn, ok := s.entries[exposeVarSymbolKey{target: target}]; ok {
			return []*types.Func{fn}
		}
		return nil
	}

	var matchedKeys []exposeVarSymbolKey
	for k := range s.entries {
		if k.target != target {
			continue
		}
		if !testOwnerVisible(k.testOwner, hostTestOwner) {
			continue
		}
		if hostMainDir != "" && k.mainDir != "" && k.mainDir != hostMainDir {
			continue
		}
		matchedKeys = append(matchedKeys, k)
	}
	if len(matchedKeys) == 0 {
		return nil
	}
	slices.SortFunc(matchedKeys, func(a, b exposeVarSymbolKey) int {
		if c := cmp.Compare(a.mainDir, b.mainDir); c != 0 {
			return c
		}
		return cmp.Compare(a.testOwner, b.testOwner)
	})

	byDir := make(map[string]*types.Func, len(matchedKeys))
	var dirOrder []string
	for _, k := range matchedKeys {
		if _, seen := byDir[k.mainDir]; !seen {
			dirOrder = append(dirOrder, k.mainDir)
			byDir[k.mainDir] = s.entries[k]
		}
	}
	res := make([]*types.Func, 0, len(dirOrder))
	for _, dir := range dirOrder {
		res = append(res, byDir[dir])
	}
	return res
}

func (s *exposeVarSymbols) lookupAllOwners(target linknameTarget) []*types.Func {
	if s == nil || len(s.entries) == 0 {
		return nil
	}
	var matchedKeys []exposeVarSymbolKey
	for k := range s.entries {
		if k.target == target {
			matchedKeys = append(matchedKeys, k)
		}
	}
	if len(matchedKeys) == 0 {
		return nil
	}
	slices.SortFunc(matchedKeys, func(a, b exposeVarSymbolKey) int {
		if c := cmp.Compare(a.mainDir, b.mainDir); c != 0 {
			return c
		}
		return cmp.Compare(a.testOwner, b.testOwner)
	})
	res := make([]*types.Func, 0, len(matchedKeys))
	for _, k := range matchedKeys {
		res = append(res, s.entries[k])
	}
	return res
}

func testOwnerVisible(entryTestOwner, hostTestOwner string) bool {
	return entryTestOwner == "" || (hostTestOwner != "" && entryTestOwner == hostTestOwner)
}

func ruleSetHostKey(rs *rule.InstRuleSet) linknameHostKey {
	key := linknameHostKey{
		importPath: rs.ModulePath,
		isTest:     rs.IsTest,
	}
	if rs.ModulePath == mainPackagePath {
		key.mainDir = canonicalDirPath(exposeVarRuleSetDir(rs))
	}
	return key
}

func resolveExposeVars(
	varSets []*rule.InstRuleSet,
	bundles []*linknameHostBundle,
	hookPkgPaths []string,
	loaded *linknameLoadedPackages,
	typeCtx *types.Context,
) (*exposeVarSymbols, error) {
	pullersByTarget := collectExposeVarPullers(bundles, hookPkgPaths, loaded)
	synthetic := newExposeVarSymbols()
	for _, rs := range varSets {
		if err := resolveRuleSetExposeVars(rs, pullersByTarget, loaded, typeCtx, synthetic); err != nil {
			return nil, err
		}
	}
	return synthetic, nil
}

func collectExposeVarPullers(
	bundles []*linknameHostBundle,
	hookPkgPaths []string,
	loaded *linknameLoadedPackages,
) map[linknameTarget][]string {
	sets := make(map[linknameTarget]map[string]struct{})
	add := func(target linknameTarget, pkgPath string) {
		if pkgPath == "" {
			return
		}
		if sets[target] == nil {
			sets[target] = make(map[string]struct{})
		}
		sets[target][pkgPath] = struct{}{}
	}

	for _, pkgPath := range hookPkgPaths {
		hookPkg := loaded.byPath[pkgPath]
		if hookPkg == nil {
			continue
		}
		for _, file := range hookPkg.Syntax {
			decls := collectTopLevelBodylessDecls(file)
			if len(decls) == 0 {
				continue
			}
			for _, dir := range parseFileLinknameDirectives(file).twoArg {
				if _, exists := decls[dir.localName]; exists &&
					strings.HasPrefix(dir.target.sym, rule.VarGetterPrefix) {
					add(dir.target, pkgPath)
				}
			}
		}
	}

	for _, bundle := range bundles {
		hostPath := bundle.host.importPath
		if hostPkg := loaded.hostPkgs[bundle.host]; hostPkg != nil && hostPkg.PkgPath != "" {
			hostPath = hostPkg.PkgPath
		}
		for _, ch := range bundle.checks {
			if strings.HasPrefix(ch.target.sym, rule.VarGetterPrefix) {
				add(ch.target, hostPath)
			}
		}
	}

	res := make(map[linknameTarget][]string, len(sets))
	for target, pkgs := range sets {
		res[target] = slices.Sorted(maps.Keys(pkgs))
	}
	return res
}

func resolveRuleSetExposeVars(
	rs *rule.InstRuleSet,
	pullersByTarget map[linknameTarget][]string,
	loaded *linknameLoadedPackages,
	typeCtx *types.Context,
	synthetic *exposeVarSymbols,
) error {
	targetPkg := loaded.hostPkgs[ruleSetHostKey(rs)]
	if targetPkg == nil || targetPkg.Types == nil {
		return ex.Newf("expose_vars target package %q could not be loaded", rs.ModulePath)
	}
	if len(targetPkg.Errors) > 0 {
		return ex.Wrapf(
			targetPkg.Errors[0],
			"loading expose_vars target package %q",
			rs.ModulePath,
		)
	}

	scope := targetPkg.Types.Scope()
	resolver := &varSpecResolver{
		targetPkg:   targetPkg.Types,
		typeCtx:     typeCtx,
		avoidNames:  collectExposedVarNames(rs.VarRules, scope),
		aliasByPath: make(map[string]string),
	}
	testOwner := linknameTestOwner(rs.ModulePath, rs.IsTest)
	var mainDir string
	if rs.ModulePath == mainPackagePath {
		mainDir = normalizedPkgDir(targetPkg)
	}

	for _, vr := range rs.VarRules {
		resolved := make([]rule.ResolvedVar, 0, len(vr.Names))
		for _, varName := range vr.Names {
			v, err := lookupExposedVar(vr.Name, rs.ModulePath, varName, scope)
			if err != nil {
				return err
			}
			getterName := rule.VarGetterName(varName)
			target := linknameTarget{pkg: rs.ModulePath, sym: getterName}
			pullers := pullersByTarget[target]
			if err = validateExposedVarType(vr.Name, rs.ModulePath, varName, v.Type(), pullers); err != nil {
				return err
			}
			if scope.Lookup(getterName) != nil {
				return ex.Newf(
					"rule %q: cannot expose variable %q in package %q: "+
						"generated accessor %s collides with an existing declaration",
					vr.Name, varName, rs.ModulePath, getterName,
				)
			}
			rv, err := resolver.resolveVarSpec(vr.Name, rs.ModulePath, varName, v.Type(), pullers)
			if err != nil {
				return err
			}
			resolved = append(resolved, rv)

			sig := types.NewSignatureType(
				nil, nil, nil, nil,
				types.NewTuple(types.NewVar(token.NoPos, targetPkg.Types, "", types.NewPointer(v.Type()))),
				false,
			)
			fnObj := types.NewFunc(token.NoPos, targetPkg.Types, getterName, sig)
			synthetic.put(target, testOwner, mainDir, fnObj)
		}
		vr.ResolvedVars = resolved
	}
	return nil
}

func exposeVarRuleSetDir(rs *rule.InstRuleSet) string {
	for file := range rs.SourceFiles() {
		return filepath.Dir(file)
	}
	return ""
}

func matchMainPkgByDir(
	targetDir string,
	byPath map[string]*packages.Package,
	mainTargets mainPackageTargets,
) *packages.Package {
	for _, pkgPath := range mainTargets.pkgPaths {
		pkg := byPath[pkgPath]
		if pkg != nil && len(pkg.GoFiles) > 0 && sameDirPath(filepath.Dir(pkg.GoFiles[0]), targetDir) {
			return pkg
		}
	}
	if cmdPkg := byPath[pkgload.CommandLineArgumentsPackage]; cmdPkg != nil &&
		len(cmdPkg.GoFiles) > 0 &&
		sameDirPath(filepath.Dir(cmdPkg.GoFiles[0]), targetDir) {
		return cmdPkg
	}
	return nil
}

func normalizedPkgDir(pkg *packages.Package) string {
	if pkg == nil || len(pkg.GoFiles) == 0 {
		return ""
	}
	return canonicalDirPath(filepath.Dir(pkg.GoFiles[0]))
}

func canonicalDirPath(dir string) string {
	if dir == "" {
		return ""
	}
	cleaned := filepath.Clean(dir)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return resolved
	}
	return cleaned
}

func sameDirPath(a, b string) bool {
	return canonicalDirPath(a) == canonicalDirPath(b)
}

func collectExposedVarNames(rules []*rule.InstVarRule, scope *types.Scope) map[string]bool {
	names := make(map[string]bool)
	for _, vr := range rules {
		for _, n := range vr.Names {
			names[n] = true
		}
	}
	if scope != nil {
		for _, n := range scope.Names() {
			names[n] = true
		}
	}
	return names
}

func lookupExposedVar(ruleName, pkgPath, varName string, scope *types.Scope) (*types.Var, error) {
	obj := scope.Lookup(varName)
	if obj == nil {
		return nil, ex.Newf(
			"rule %q: expose_vars variable %q not found in package %q",
			ruleName, varName, pkgPath,
		)
	}
	v, ok := obj.(*types.Var)
	if !ok {
		return nil, ex.Newf(
			"rule %q: expose_vars %q in package %q is a %s, not a package-level var",
			ruleName, varName, pkgPath, describeTargetKind(obj),
		)
	}
	return v, nil
}

func validateExposedVarType(
	ruleName, pkgPath, varName string,
	varType types.Type,
	hookPkgPaths []string,
) error {
	if varType == nil || containsInvalidType(varType, make(map[types.Type]bool)) {
		return ex.Newf(
			"rule %q: expose_vars variable %q in package %q has an unresolved type",
			ruleName, varName, pkgPath,
		)
	}
	if err := checkExposedVarTypeVisible(varType, hookPkgPaths, make(map[types.Type]bool)); err != nil {
		return ex.Wrapf(
			err,
			"rule %q: expose_vars variable %q in package %q has type %s not visible to hooks",
			ruleName, varName, pkgPath, types.TypeString(varType, nil),
		)
	}
	return nil
}

func checkExposedVarTypeVisible(t types.Type, hookPkgPaths []string, seen map[types.Type]bool) error {
	if t == nil || seen[t] {
		return nil
	}
	seen[t] = true

	switch typ := t.(type) {
	case *types.Basic:
		if typ.Kind() == types.Invalid {
			return ex.New("invalid type")
		}
		return nil
	case *types.Pointer:
		return checkExposedVarTypeVisible(typ.Elem(), hookPkgPaths, seen)
	case *types.Slice:
		return checkExposedVarTypeVisible(typ.Elem(), hookPkgPaths, seen)
	case *types.Array:
		return checkExposedVarTypeVisible(typ.Elem(), hookPkgPaths, seen)
	case *types.Chan:
		return checkExposedVarTypeVisible(typ.Elem(), hookPkgPaths, seen)
	case *types.Map:
		if err := checkExposedVarTypeVisible(typ.Key(), hookPkgPaths, seen); err != nil {
			return err
		}
		return checkExposedVarTypeVisible(typ.Elem(), hookPkgPaths, seen)
	case *types.Tuple:
		for v := range typ.Variables() {
			if err := checkExposedVarTypeVisible(v.Type(), hookPkgPaths, seen); err != nil {
				return err
			}
		}
		return nil
	case *types.Signature:
		if err := checkExposedVarTypeVisible(typ.Params(), hookPkgPaths, seen); err != nil {
			return err
		}
		return checkExposedVarTypeVisible(typ.Results(), hookPkgPaths, seen)
	default:
		return checkExposedStructuredTypeVisible(t, hookPkgPaths, seen)
	}
}

func checkExposedStructuredTypeVisible(t types.Type, hookPkgPaths []string, seen map[types.Type]bool) error {
	switch typ := t.(type) {
	case *types.Named:
		if err := checkTypeNameVisible(typ.Obj(), hookPkgPaths); err != nil {
			return err
		}
		for ta := range typ.TypeArgs().Types() {
			if err := checkExposedVarTypeVisible(ta, hookPkgPaths, seen); err != nil {
				return err
			}
		}
		return nil
	case *types.Alias:
		obj := typ.Obj()
		if obj.Pkg() == nil {
			return nil
		}
		if checkTypeNameVisible(obj, hookPkgPaths) == nil {
			for ta := range typ.TypeArgs().Types() {
				if err := checkExposedVarTypeVisible(ta, hookPkgPaths, seen); err != nil {
					return err
				}
			}
			return nil
		}
		return checkExposedVarTypeVisible(types.Unalias(typ), hookPkgPaths, seen)
	case *types.Struct:
		return checkExposedStructFieldsVisible(typ, hookPkgPaths, seen)
	case *types.Interface:
		return checkExposedInterfaceVisible(typ, hookPkgPaths, seen)
	case *types.Union:
		for term := range typ.Terms() {
			if err := checkExposedVarTypeVisible(term.Type(), hookPkgPaths, seen); err != nil {
				return err
			}
		}
		return nil
	case *types.TypeParam:
		return ex.Newf("type parameter %q cannot be exported via //go:linkname", typ.Obj().Name())
	default:
		return nil
	}
}

func checkExposedStructFieldsVisible(s *types.Struct, hookPkgPaths []string, seen map[types.Type]bool) error {
	for f := range s.Fields() {
		if !f.Exported() {
			return ex.Newf("anonymous struct has unexported field %q", f.Name())
		}
		if err := checkExposedVarTypeVisible(f.Type(), hookPkgPaths, seen); err != nil {
			return err
		}
	}
	return nil
}

func checkExposedInterfaceVisible(iface *types.Interface, hookPkgPaths []string, seen map[types.Type]bool) error {
	for m := range iface.ExplicitMethods() {
		if !m.Exported() {
			return ex.Newf("anonymous interface has unexported method %q", m.Name())
		}
		if err := checkExposedVarTypeVisible(m.Type(), hookPkgPaths, seen); err != nil {
			return err
		}
	}
	for e := range iface.EmbeddedTypes() {
		if err := checkExposedVarTypeVisible(e, hookPkgPaths, seen); err != nil {
			return err
		}
	}
	return nil
}

func checkTypeNameVisible(obj *types.TypeName, hookPkgPaths []string) error {
	if obj.Pkg() == nil {
		return nil
	}
	pkgPath := obj.Pkg().Path()
	if !obj.Exported() {
		return ex.Newf("type %q in package %q is unexported", obj.Name(), pkgPath)
	}
	if obj.Pkg().Name() == mainPackagePath {
		return ex.Newf("type %q is declared in package main and cannot be imported by hooks", obj.Name())
	}
	if strings.HasPrefix(pkgPath, "vendor/") || strings.Contains(pkgPath, "/vendor/") {
		return ex.Newf("type %q belongs to vendored package %q which cannot be imported by hooks", obj.Name(), pkgPath)
	}
	if len(hookPkgPaths) == 0 {
		if _, isInternal := internalRoot(pkgPath); isInternal {
			return ex.Newf(
				"type %q belongs to internal package %q which cannot be imported by hooks",
				obj.Name(),
				pkgPath,
			)
		}
		return nil
	}
	for _, hookPath := range hookPkgPaths {
		if isInternalTypeInaccessible(pkgPath, hookPath) {
			return ex.Newf("type %q in internal package %q is not importable by hook %q", obj.Name(), pkgPath, hookPath)
		}
	}
	return nil
}

func internalRoot(pkgPath string) (string, bool) {
	parts := strings.Split(pkgPath, "/")
	for i, part := range slices.Backward(parts) {
		if part == "internal" {
			return strings.Join(parts[:i], "/"), true
		}
	}
	return "", false
}

func isInternalTypeInaccessible(typePkgPath, hookPkgPath string) bool {
	typeRoot, isInternal := internalRoot(typePkgPath)
	if !isInternal {
		return false
	}
	if typeRoot == "" {
		return true
	}
	importer := strings.TrimSuffix(hookPkgPath, "_test")
	return importer != typeRoot && !strings.HasPrefix(importer, typeRoot+"/")
}

type varSpecResolver struct {
	targetPkg    *types.Package
	typeCtx      *types.Context
	avoidNames   map[string]bool
	aliasByPath  map[string]string
	hookPkgPaths []string
	nextIdx      int
}

func (r *varSpecResolver) resolveVarSpec(
	ruleName, pkgPath, varName string,
	varType types.Type,
	hookPkgPaths []string,
) (rule.ResolvedVar, error) {
	r.hookPkgPaths = hookPkgPaths
	norm, err := r.normalizeType(varType)
	if err != nil {
		return rule.ResolvedVar{}, ex.Wrapf(
			err,
			"rule %q: expose_vars variable %q in package %q has type %s that cannot be spelled in generated accessor",
			ruleName,
			varName,
			pkgPath,
			types.TypeString(varType, nil),
		)
	}

	importsByAlias := make(map[string]string)

	qualifier := func(p *types.Package) string {
		if p == nil || p.Path() == r.targetPkg.Path() {
			return ""
		}
		if alias, ok := r.aliasByPath[p.Path()]; ok {
			importsByAlias[alias] = p.Path()
			return alias
		}
		var alias string
		for {
			alias = fmt.Sprintf("otelcVarImp%d", r.nextIdx)
			r.nextIdx++
			if !r.avoidNames[alias] {
				break
			}
		}
		r.aliasByPath[p.Path()] = alias
		importsByAlias[alias] = p.Path()
		return alias
	}

	typeStr := types.TypeString(norm, qualifier)
	if len(importsByAlias) == 0 {
		importsByAlias = nil
	}
	return rule.ResolvedVar{
		Name:    varName,
		Type:    typeStr,
		Imports: importsByAlias,
	}, nil
}

func (r *varSpecResolver) normalizeType(t types.Type) (types.Type, error) {
	switch typ := t.(type) {
	case *types.Alias:
		return r.normalizeAlias(typ)
	case *types.Named:
		return r.normalizeNamed(typ)
	case *types.Pointer:
		elem, err := r.normalizeType(typ.Elem())
		if err != nil || elem == typ.Elem() {
			return t, err
		}
		return types.NewPointer(elem), nil
	case *types.Slice:
		elem, err := r.normalizeType(typ.Elem())
		if err != nil || elem == typ.Elem() {
			return t, err
		}
		return types.NewSlice(elem), nil
	case *types.Array:
		elem, err := r.normalizeType(typ.Elem())
		if err != nil || elem == typ.Elem() {
			return t, err
		}
		return types.NewArray(elem, typ.Len()), nil
	case *types.Chan:
		elem, err := r.normalizeType(typ.Elem())
		if err != nil || elem == typ.Elem() {
			return t, err
		}
		return types.NewChan(typ.Dir(), elem), nil
	case *types.Map:
		k, err := r.normalizeType(typ.Key())
		if err != nil {
			return nil, err
		}
		e, err := r.normalizeType(typ.Elem())
		if err != nil || (k == typ.Key() && e == typ.Elem()) {
			return t, err
		}
		return types.NewMap(k, e), nil
	case *types.Tuple:
		return r.normalizeTuple(typ)
	case *types.Signature:
		return r.normalizeSignature(typ)
	case *types.Struct:
		return r.normalizeStruct(typ)
	case *types.Interface:
		return r.normalizeInterface(typ)
	case *types.Union:
		return r.normalizeUnion(typ)
	default:
		return t, nil
	}
}

func (r *varSpecResolver) normalizeAlias(typ *types.Alias) (types.Type, error) {
	obj := typ.Obj()
	if obj.Pkg() != nil && checkTypeNameVisible(obj, r.hookPkgPaths) != nil {
		return r.normalizeType(types.Unalias(typ))
	}
	targs := typ.TypeArgs()
	if targs.Len() == 0 {
		return typ, nil
	}
	newArgs, changed, err := r.normalizeTypeArgs(targs)
	if err != nil || !changed {
		return typ, err
	}
	inst, instErr := types.Instantiate(r.typeCtx, typ.Origin(), newArgs, false)
	if instErr != nil {
		return r.normalizeType(types.Unalias(typ))
	}
	return inst, nil
}

func (r *varSpecResolver) normalizeNamed(typ *types.Named) (types.Type, error) {
	targs := typ.TypeArgs()
	if targs.Len() == 0 {
		return typ, nil
	}
	newArgs, changed, err := r.normalizeTypeArgs(targs)
	if err != nil || !changed {
		return typ, err
	}
	inst, instErr := types.Instantiate(r.typeCtx, typ.Origin(), newArgs, false)
	if instErr != nil {
		return nil, ex.Wrapf(instErr, "instantiating %s with normalized type arguments", typ.Obj().Name())
	}
	return inst, nil
}

func (r *varSpecResolver) normalizeTypeArgs(targs *types.TypeList) ([]types.Type, bool, error) {
	changed := false
	newArgs := make([]types.Type, targs.Len())
	for i := range targs.Len() {
		ta := targs.At(i)
		nta, err := r.normalizeType(ta)
		if err != nil {
			return nil, false, err
		}
		if nta != ta {
			changed = true
		}
		newArgs[i] = nta
	}
	return newArgs, changed, nil
}

func (r *varSpecResolver) normalizeTuple(tup *types.Tuple) (*types.Tuple, error) {
	if tup == nil || tup.Len() == 0 {
		return tup, nil
	}
	changed := false
	vars := make([]*types.Var, tup.Len())
	for i := range tup.Len() {
		v := tup.At(i)
		nt, err := r.normalizeType(v.Type())
		if err != nil {
			return nil, err
		}
		if nt != v.Type() {
			changed = true
			vars[i] = types.NewVar(v.Pos(), v.Pkg(), v.Name(), nt)
		} else {
			vars[i] = v
		}
	}
	if !changed {
		return tup, nil
	}
	return types.NewTuple(vars...), nil
}

func (r *varSpecResolver) normalizeSignature(typ *types.Signature) (*types.Signature, error) {
	params, err := r.normalizeTuple(typ.Params())
	if err != nil {
		return nil, err
	}
	results, err := r.normalizeTuple(typ.Results())
	if err != nil {
		return nil, err
	}
	if params == typ.Params() && results == typ.Results() {
		return typ, nil
	}
	return types.NewSignatureType(typ.Recv(), nil, nil, params, results, typ.Variadic()), nil
}

func (r *varSpecResolver) normalizeStruct(s *types.Struct) (*types.Struct, error) {
	changed := false
	fields := make([]*types.Var, s.NumFields())
	tags := make([]string, s.NumFields())
	for i := range s.NumFields() {
		f := s.Field(i)
		tags[i] = s.Tag(i)
		nt, err := r.normalizeType(f.Type())
		if err != nil {
			return nil, err
		}
		if nt != f.Type() {
			changed = true
			fields[i] = types.NewField(f.Pos(), f.Pkg(), f.Name(), nt, f.Embedded())
		} else {
			fields[i] = f
		}
	}
	if !changed {
		return s, nil
	}
	return types.NewStruct(fields, tags), nil
}

func (r *varSpecResolver) normalizeInterface(iface *types.Interface) (*types.Interface, error) {
	changed := false
	methods := make([]*types.Func, iface.NumExplicitMethods())
	for i := range iface.NumExplicitMethods() {
		m := iface.ExplicitMethod(i)
		nt, err := r.normalizeType(m.Type())
		if err != nil {
			return nil, err
		}
		if nt != m.Type() {
			changed = true
			sig, ok := nt.(*types.Signature)
			if !ok {
				return nil, ex.Newf("expected signature for method %q, got %T", m.Name(), nt)
			}
			methods[i] = types.NewFunc(m.Pos(), m.Pkg(), m.Name(), sig)
		} else {
			methods[i] = m
		}
	}
	embeddeds := make([]types.Type, iface.NumEmbeddeds())
	for i := range iface.NumEmbeddeds() {
		e := iface.EmbeddedType(i)
		ne, err := r.normalizeType(e)
		if err != nil {
			return nil, err
		}
		if ne != e {
			changed = true
		}
		embeddeds[i] = ne
	}
	if !changed {
		return iface, nil
	}
	res := types.NewInterfaceType(methods, embeddeds)
	res.Complete()
	return res, nil
}

func (r *varSpecResolver) normalizeUnion(u *types.Union) (*types.Union, error) {
	changed := false
	terms := make([]*types.Term, u.Len())
	for i := range u.Len() {
		term := u.Term(i)
		nt, err := r.normalizeType(term.Type())
		if err != nil {
			return nil, err
		}
		if nt != term.Type() {
			changed = true
			terms[i] = types.NewTerm(term.Tilde(), nt)
		} else {
			terms[i] = term
		}
	}
	if !changed {
		return u, nil
	}
	return types.NewUnion(terms), nil
}

func (sp *setupPhase) validateHookPkgExposeVarLinknames(
	hookPkgPaths []string,
	loaded *linknameLoadedPackages,
	synthetic *exposeVarSymbols,
) error {
	if synthetic.len() == 0 || len(hookPkgPaths) == 0 {
		return nil
	}
	for _, pkgPath := range hookPkgPaths {
		hookPkg := loaded.byPath[pkgPath]
		if hookPkg == nil || hookPkg.Types == nil {
			return ex.Newf(
				"hook package %q could not be loaded for //go:linkname validation",
				pkgPath,
			)
		}
		if len(hookPkg.Errors) > 0 {
			return ex.Wrapf(
				hookPkg.Errors[0],
				"loading hook package %q for //go:linkname validation",
				pkgPath,
			)
		}
		if len(hookPkg.Syntax) == 0 {
			continue
		}
		if err := sp.validateOneHookPkgLinknames(hookPkg, loaded.byPath, synthetic); err != nil {
			return err
		}
	}
	return nil
}

func (sp *setupPhase) validateOneHookPkgLinknames(
	hookPkg *packages.Package,
	byPath map[string]*packages.Package,
	synthetic *exposeVarSymbols,
) error {
	owner := fmt.Sprintf("hook package %q", hookPkg.PkgPath)
	for _, file := range hookPkg.Syntax {
		decls := collectTopLevelBodylessDecls(file)
		if len(decls) == 0 {
			continue
		}
		for _, dir := range parseFileLinknameDirectives(file).twoArg {
			decl, exists := decls[dir.localName]
			if !exists {
				continue
			}
			synObjs := synthetic.lookup(dir.target, "", "")
			if len(synObjs) == 0 {
				synObjs = synthetic.lookupAllOwners(dir.target)
			}
			if len(synObjs) == 0 {
				sp.warnUnknownExposeVarLinkname(hookPkg, decl, dir, byPath)
				continue
			}
			for _, synObj := range synObjs {
				if err := validateHookLinknameDecl(owner, hookPkg, decl, dir, synObj); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (sp *setupPhase) warnUnknownExposeVarLinkname(
	hookPkg *packages.Package,
	decl linknameDeclInfo,
	dir linknameDirective,
	byPath map[string]*packages.Package,
) {
	if !strings.HasPrefix(dir.target.sym, rule.VarGetterPrefix) {
		return
	}
	if extPkg := byPath[dir.target.pkg]; extPkg != nil &&
		extPkg.Types != nil &&
		extPkg.Types.Scope().Lookup(dir.target.sym) != nil {
		return
	}
	pos := hookPkg.Fset.Position(decl.pos)
	sp.Warn(
		"hook package //go:linkname targets an unexposed expose_vars symbol",
		"package", hookPkg.PkgPath,
		"file", pos.Filename,
		"line", pos.Line,
		"local", dir.localName,
		"target", dir.target.pkg+"."+dir.target.sym,
	)
}

func validateHookLinknameDecl(
	owner string,
	hookPkg *packages.Package,
	decl linknameDeclInfo,
	dir linknameDirective,
	synObj *types.Func,
) error {
	pos := hookPkg.Fset.Position(decl.pos)
	ch := &linknameCheck{
		sourceFile:  pos.Filename,
		line:        pos.Line,
		localName:   dir.localName,
		target:      dir.target,
		kind:        decl.kind,
		hasNoescape: decl.hasNoescape,
		declIdent:   decl.declIdent,
	}
	hookObj := hookPkg.Types.Scope().Lookup(dir.localName)
	if hookObj == nil || containsInvalidType(hookObj.Type(), make(map[types.Type]bool)) {
		return ex.Newf(
			"%s (%s:%d): failed to resolve type of //go:linkname declaration %s",
			owner, ch.sourceFile, ch.line, ch.localName,
		)
	}
	if err := checkLinknameObjectMatch(owner, ch, hookObj, synObj, linknameTypesSizes(hookPkg)); err != nil {
		return err
	}
	if ch.hasNoescape {
		return generatedFuncNoescapeError(owner, ch)
	}
	return nil
}
