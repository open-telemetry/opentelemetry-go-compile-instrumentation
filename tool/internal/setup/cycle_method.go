// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"errors"
	goast "go/ast"
	gobuild "go/build"
	goparser "go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/dave/dst"
	"golang.org/x/tools/go/packages"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/instrument"
	"go.opentelemetry.io/otelc/tool/internal/pkgload"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

const methodMetadataMode = packages.NeedName |
	packages.NeedFiles |
	packages.NeedImports |
	packages.NeedDeps |
	packages.NeedModule |
	packages.NeedForTest

// methodMatch finds the calls of the method of a method_call rule.
type methodMatch struct {
	rule *rule.InstCallRule
	// text matches the source text of each file with a call of the method. A
	// text search skips most files faster than a parse.
	text *regexp.Regexp
	// spread is set when only a spread call, as in x.M(s...), counts.
	spread bool
}

func newMethodMatch(r *rule.InstCallRule, spread bool) *methodMatch {
	return &methodMatch{
		rule:   r,
		text:   regexp.MustCompile(`\.\s*` + regexp.QuoteMeta(r.FuncName) + `\b`),
		spread: spread,
	}
}

// sourcePosition is the position of a node in a source file. file is the base
// name of the file.
type sourcePosition struct {
	file      string
	line, col int
}

// callPositions returns the positions of the method names in the calls of
// file that can call the method of m: the calls of a method with the same
// name, at a call site without //otelc:ignore and outside a function with
// //otelc:ignore.
func (m *methodMatch) callPositions(file string) ([]sourcePosition, error) {
	content, err := os.ReadFile(file)
	if err != nil {
		return nil, ex.Wrapf(err, "reading %s", file)
	}
	if !m.text.Match(content) {
		return nil, nil
	}
	parser := ast.NewAstParser()
	tree, err := parser.Parse(file, goparser.SkipObjectResolution|goparser.ParseComments)
	if err != nil {
		return nil, err
	}
	stmts := ast.CallEnclosingStmts(tree)
	var positions []sourcePosition
	dst.Inspect(tree, func(node dst.Node) bool {
		if isIgnoredFunc(node) {
			return false
		}
		call, ok := node.(*dst.CallExpr)
		if !ok || (m.spread && !call.Ellipsis) {
			return true
		}
		sel, ok := ast.WithoutTypeArguments(ast.UnwrapExpr(call.Fun)).(*dst.SelectorExpr)
		if !ok || sel.Sel.Name != m.rule.FuncName || ast.HasLeadingDirective(stmts[call], util.DirectiveIgnore) {
			return true
		}
		pos := parser.FindPosition(sel.Sel)
		positions = append(positions, sourcePosition{
			file: filepath.Base(pos.Filename),
			line: pos.Line,
			col:  pos.Column,
		})
		return true
	})
	return positions, nil
}

// methodCheck reports whether a method_call rule adds its imports to a
// package. Only the types of the package tell which method a call calls, so
// methodCheck type-checks the package. It does so only when the import that
// the rule adds can close a cycle, which is rare.
type methodCheck struct {
	sp    *setupPhase
	graph map[string][]string
	added map[string][]*addedImport
	// deps maps a package to the packages that it imports directly or
	// indirectly in the source code.
	deps map[string]map[string]bool
	// reach maps a package to the packages that it imports directly or
	// indirectly in the source code or through any rule import.
	reach map[string]map[string]bool
	// selections maps a package to the selections in its source code, or to
	// nil when the type check failed.
	selections map[string]map[sourcePosition][]*types.Selection

	fset       *token.FileSet
	pkgByID    map[string]*packages.Package
	pkgMeta    map[string][]*packages.Package
	checked    map[string]*types.Package
	checkErr   map[string]error
	inProgress map[string]bool
	reloaded   bool
	reloadErr  error
}

func newMethodCheck(
	sp *setupPhase,
	graph map[string][]string,
	added map[string][]*addedImport,
	allPkgs []*packages.Package,
) *methodCheck {
	mc := &methodCheck{
		sp:         sp,
		graph:      graph,
		added:      added,
		deps:       make(map[string]map[string]bool),
		reach:      make(map[string]map[string]bool),
		selections: make(map[string]map[sourcePosition][]*types.Selection),
		fset:       token.NewFileSet(),
		pkgByID:    make(map[string]*packages.Package),
		pkgMeta:    make(map[string][]*packages.Package),
		checked:    make(map[string]*types.Package),
		checkErr:   make(map[string]error),
		inProgress: make(map[string]bool),
	}
	if sp.reloadPkgs == nil {
		mc.indexPackages(allPkgs)
	}
	return mc
}

// adds reports whether the method_call rule of ri adds ri to pkg.
func (c *methodCheck) adds(ctx context.Context, pkg string, ri *addedImport) (bool, error) {
	r := ri.method.rule
	// A package can only call a method of a type of its own package or of a
	// package it depends on.
	if pkg != r.ImportPath && !dependsOn(c.deps, c.graph, nil, pkg, r.ImportPath) {
		return false, nil
	}
	// An import that is not on a cycle does not change the result of the
	// search, so the type check is not necessary.
	if ri.path != pkg && !dependsOn(c.reach, c.graph, c.added, ri.path, pkg) {
		return false, nil
	}

	var calls []sourcePosition
	for _, file := range ri.files {
		positions, err := ri.method.callPositions(file)
		if err != nil {
			return false, err
		}
		calls = append(calls, positions...)
	}
	if len(calls) == 0 {
		return false, nil
	}

	selections, err := c.packageSelections(ctx, pkg)
	if err != nil {
		return false, err
	}
	for _, pos := range calls {
		for _, selection := range selections[pos] {
			path, recvType, ok := instrument.MethodReceiver(selection)
			if ok && path == r.ImportPath && recvType == r.RecvType {
				return true, nil
			}
		}
	}
	return false, nil
}

// packageSelections returns the selections in the source code of pkg, by the
// position of the selected name. It returns nil when pkg cannot be
// type-checked.
func (c *methodCheck) packageSelections(
	ctx context.Context,
	pkg string,
) (map[sourcePosition][]*types.Selection, error) {
	if selections, ok := c.selections[pkg]; ok {
		return selections, nil
	}
	c.sp.Info("type-checking a package for the import cycle check of a method_call rule", "package", pkg)
	selections, err := c.loadSelections(ctx, pkg)
	if err != nil {
		if isContextErr(ctx, err) {
			return nil, err
		}
		// The check only improves the error of a build that would fail
		// later, so it must not fail a build on its own.
		c.sp.Warn("skipping the import cycle check of method_call rules", "package", pkg, "error", err)
	}
	c.selections[pkg] = selections
	return selections, nil
}

func (c *methodCheck) loadSelections(ctx context.Context, pkg string) (map[sourcePosition][]*types.Selection, error) {
	isTest := c.isTestPackage(pkg)
	if hasOverlayFlag(c.sp.buildFlags) {
		return c.loadSelectionsFallback(ctx, pkg, isTest)
	}
	selections, err := c.loadSelectionsInProcess(ctx, pkg, isTest)
	if err == nil {
		return selections, nil
	}
	if isContextErr(ctx, err) {
		return nil, err
	}
	c.sp.Debug("in-process type-check failed, falling back to go/packages",
		"package", pkg, "is_test", isTest, "error", err)
	return c.loadSelectionsFallback(ctx, pkg, isTest)
}

func hasOverlayFlag(buildFlags []string) bool {
	for _, a := range classifyArgs(subcmdBuild, buildFlags) {
		if a.Kind == ArgBuildFlag && a.FlagName == flagOverlay {
			return true
		}
	}
	for _, token := range util.SplitGoflags(os.Getenv("GOFLAGS")) {
		if flagName(util.UnquoteGoflagsToken(token)) == flagOverlay {
			return true
		}
	}
	return false
}

func isContextErr(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (c *methodCheck) isTestPackage(pkg string) bool {
	if !c.sp.testMode {
		return false
	}
	for _, tp := range c.sp.testPackages {
		if tp.PkgPath == pkg || tp.ForTest == pkg {
			return true
		}
	}
	return false
}

func (c *methodCheck) testLoadPattern(pkg string) string {
	for _, tp := range c.sp.testPackages {
		if tp.PkgPath == pkg && tp.ForTest != "" {
			return tp.ForTest
		}
	}
	return pkg
}

func (c *methodCheck) indexPackages(pkgs []*packages.Package) {
	packages.Visit(pkgs, func(p *packages.Package) bool {
		if _, ok := c.pkgByID[p.ID]; ok {
			return false
		}
		c.pkgByID[p.ID] = p
		c.pkgMeta[p.PkgPath] = append(c.pkgMeta[p.PkgPath], p)
		return true
	}, nil)
}

func (c *methodCheck) selectVariants(pkg string) []*packages.Package {
	return c.pkgMeta[pkg]
}

func (c *methodCheck) ensureReloaded(ctx context.Context) error {
	if c.sp.reloadPkgs == nil || c.reloaded {
		return c.reloadErr
	}
	refreshed, err := c.sp.reloadPkgs(ctx)
	if err != nil {
		if isContextErr(ctx, err) {
			return err
		}
		c.reloaded = true
		c.reloadErr = err
		return err
	}
	c.reloaded = true
	c.indexPackages(refreshed)
	return nil
}

func (c *methodCheck) resolveTargets(ctx context.Context, pkg string, isTest bool) ([]*packages.Package, error) {
	if err := c.ensureReloaded(ctx); err != nil {
		return nil, err
	}
	if targets := c.selectVariants(pkg); len(targets) > 0 {
		return targets, nil
	}
	pattern := pkg
	if isTest {
		pattern = c.testLoadPattern(pkg)
	}
	loaded, err := pkgload.LoadPackages(ctx, methodMetadataMode, c.sp.buildFlags, isTest, pattern)
	if err != nil {
		return nil, err
	}
	c.indexPackages(loaded)
	targets := c.selectVariants(pkg)
	if len(targets) == 0 {
		return nil, ex.Newf("package %s not found", pkg)
	}
	return targets, nil
}

func (c *methodCheck) loadSelectionsInProcess(
	ctx context.Context,
	pkg string,
	isTest bool,
) (map[sourcePosition][]*types.Selection, error) {
	targets, err := c.resolveTargets(ctx, pkg, isTest)
	if err != nil {
		return nil, err
	}
	selections := make(map[sourcePosition][]*types.Selection)
	for _, p := range targets {
		if err = c.checkTarget(ctx, p, selections); err != nil {
			return nil, err
		}
	}
	return selections, nil
}

func (c *methodCheck) checkTarget(
	ctx context.Context,
	p *packages.Package,
	selections map[sourcePosition][]*types.Selection,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(p.Errors) > 0 {
		return p.Errors[0]
	}
	astFiles, err := parsePackageFiles(ctx, c.fset, p.GoFiles)
	if err != nil {
		return err
	}
	info := &types.Info{
		Selections: make(map[*goast.SelectorExpr]*types.Selection),
		Uses:       make(map[*goast.Ident]types.Object),
	}
	tcfg := c.typesConfig(ctx, p, false)
	tp, err := tcfg.Check(p.PkgPath, c.fset, astFiles, info)
	if err != nil {
		return err
	}
	if hasIncompleteSelectorCall(astFiles, info) {
		return ex.Newf("incomplete selector type info while type-checking %s", p.PkgPath)
	}
	if p.ForTest == "" && c.checked[p.ID] == nil {
		c.checked[p.ID] = tp
	}
	recordSelections(selections, c.fset, info.Selections)
	return nil
}

func hasIncompleteSelectorCall(astFiles []*goast.File, info *types.Info) bool {
	incomplete := false
	for _, f := range astFiles {
		goast.Inspect(f, func(n goast.Node) bool {
			if incomplete {
				return false
			}
			call, ok := n.(*goast.CallExpr)
			if !ok {
				return true
			}
			sel := selectorFromCallFun(call.Fun)
			if sel == nil || info.Selections[sel] != nil ||
				info.Uses[sel.Sel] != nil || isCgoPackageSelector(sel, info) {
				return true
			}
			incomplete = true
			return false
		})
		if incomplete {
			return true
		}
	}
	return false
}

func selectorFromCallFun(fun goast.Expr) *goast.SelectorExpr {
	switch e := goast.Unparen(fun).(type) {
	case *goast.SelectorExpr:
		return e
	case *goast.IndexExpr:
		sel, _ := goast.Unparen(e.X).(*goast.SelectorExpr)
		return sel
	case *goast.IndexListExpr:
		sel, _ := goast.Unparen(e.X).(*goast.SelectorExpr)
		return sel
	default:
		return nil
	}
}

func isCgoPackageSelector(sel *goast.SelectorExpr, info *types.Info) bool {
	id, ok := goast.Unparen(sel.X).(*goast.Ident)
	if !ok {
		return false
	}
	pkgName, ok := info.Uses[id].(*types.PkgName)
	return ok && pkgName.Imported().Path() == "C"
}

func (c *methodCheck) checkDep(ctx context.Context, p *packages.Package) (*types.Package, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if tp, ok := c.checked[p.ID]; ok {
		return tp, nil
	}
	if err, ok := c.checkErr[p.ID]; ok {
		return nil, err
	}
	if c.inProgress[p.ID] {
		return nil, ex.Newf("import cycle while type-checking %s", p.PkgPath)
	}
	if len(p.Errors) > 0 {
		c.checkErr[p.ID] = p.Errors[0]
		return nil, p.Errors[0]
	}
	c.inProgress[p.ID] = true
	defer delete(c.inProgress, p.ID)

	astFiles, err := parsePackageFiles(ctx, c.fset, p.GoFiles)
	if err != nil {
		if !isContextErr(ctx, err) {
			c.checkErr[p.ID] = err
		}
		return nil, err
	}
	tcfg := c.typesConfig(ctx, p, true)
	tp, err := tcfg.Check(p.PkgPath, c.fset, astFiles, nil)
	if err != nil {
		if !isContextErr(ctx, err) {
			c.checkErr[p.ID] = err
		}
		return nil, err
	}
	c.checked[p.ID] = tp
	return tp, nil
}

func (c *methodCheck) typesConfig(ctx context.Context, p *packages.Package, ignoreFuncBodies bool) *types.Config {
	sizes := types.SizesFor("gc", gobuild.Default.GOARCH)
	if p != nil && p.TypesSizes != nil {
		sizes = p.TypesSizes
	}
	return &types.Config{
		Importer:                 &pkgImporter{ctx: ctx, mc: c, pkg: p},
		FakeImportC:              true,
		IgnoreFuncBodies:         ignoreFuncBodies,
		DisableUnusedImportCheck: ignoreFuncBodies,
		GoVersion:                packageGoVersion(p),
		Sizes:                    sizes,
	}
}

func (c *methodCheck) loadSelectionsFallback(
	ctx context.Context,
	pkg string,
	isTest bool,
) (map[sourcePosition][]*types.Selection, error) {
	pattern := pkg
	if isTest {
		pattern = c.testLoadPattern(pkg)
	}
	pkgs, err := pkgload.LoadPackages(ctx,
		packages.NeedName|packages.NeedSyntax|packages.NeedTypes|packages.NeedTypesInfo,
		c.sp.buildFlags, isTest, pattern)
	if err != nil {
		return nil, err
	}
	selections := make(map[sourcePosition][]*types.Selection)
	// A test build has a variant of the package with its _test.go files.
	for _, p := range pkgs {
		if p.PkgPath != pkg || p.TypesInfo == nil {
			continue
		}
		recordSelections(selections, p.Fset, p.TypesInfo.Selections)
	}
	return selections, nil
}

func recordSelections(
	dst map[sourcePosition][]*types.Selection,
	fset *token.FileSet,
	selections map[*goast.SelectorExpr]*types.Selection,
) {
	for sel, selection := range selections {
		pos := fset.Position(sel.Sel.Pos())
		key := sourcePosition{
			file: filepath.Base(pos.Filename),
			line: pos.Line,
			col:  pos.Column,
		}
		dst[key] = append(dst[key], selection)
	}
}

type pkgImporter struct {
	ctx context.Context
	mc  *methodCheck
	pkg *packages.Package
}

func (i *pkgImporter) Import(path string) (*types.Package, error) {
	if err := i.ctx.Err(); err != nil {
		return nil, err
	}
	if path == unsafePackageName {
		return types.Unsafe, nil
	}
	dep, ok := i.pkg.Imports[path]
	if !ok {
		return nil, ex.Newf("import %q not found in package %s", path, i.pkg.PkgPath)
	}
	return i.mc.checkDep(i.ctx, dep)
}

func packageGoVersion(p *packages.Package) string {
	if p.Module == nil || p.Module.GoVersion == "" {
		return ""
	}
	if strings.HasPrefix(p.Module.GoVersion, "go") {
		return p.Module.GoVersion
	}
	return "go" + p.Module.GoVersion
}

func parsePackageFiles(ctx context.Context, fset *token.FileSet, files []string) ([]*goast.File, error) {
	astFiles := make([]*goast.File, 0, len(files))
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f, err := goparser.ParseFile(fset, file, nil, goparser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		astFiles = append(astFiles, f)
	}
	return astFiles, nil
}

// dependsOn reports whether from imports to, directly or indirectly, through
// the imports in graph and the rule imports in added. memo keeps, for each
// package, the packages that it imports, and must only be used with the same
// graph and added.
func dependsOn(
	memo map[string]map[string]bool,
	graph map[string][]string,
	added map[string][]*addedImport,
	from, to string,
) bool {
	seen, ok := memo[from]
	if !ok {
		seen = make(map[string]bool)
		stack := []string{from}
		visit := func(pkg string) {
			if !seen[pkg] {
				seen[pkg] = true
				stack = append(stack, pkg)
			}
		}
		for len(stack) > 0 {
			pkg := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, imp := range graph[pkg] {
				visit(imp)
			}
			for _, ri := range added[pkg] {
				visit(ri.path)
			}
		}
		memo[from] = seen
	}
	return seen[to]
}
