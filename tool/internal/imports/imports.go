// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package imports provides utilities for managing Go import declarations in AST files.
package imports

import (
	"context"
	"go/token"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/pkgload"
)

// importMapping holds bidirectional import mappings for a file.
type importMapping struct {
	AliasToPath   map[string]string   // alias -> import path
	PathToAlias   map[string]string   // import path -> one alias (last spec wins)
	PathToAliases map[string][]string // import path -> every alias, sorted
	ExplicitAlias map[string]bool     // import path -> true if alias was explicitly set
}

// Resolution contains the result of analyzing which imports need to be added.
type Resolution struct {
	NewImports        map[string]string   // Imports to add (alias -> path)
	ExistingAliases   map[string]string   // Existing imports in file (path -> one alias)
	ExistingAliasSets map[string][]string // Existing imports in file (path -> every alias, sorted)
	ExplicitAliases   map[string]bool     // path -> true if the existing alias was explicitly set
}

// parseFile extracts all imports from a file into bidirectional maps.
// This avoids multiple AST traversals when checking import conflicts.
//
// A file may import one path under multiple aliases. PathToAlias keeps one
// alias per path (the last spec wins); PathToAliases keeps every alias,
// sorted, so callers can check set membership.
//
// For imports without explicit aliases, the alias is the package name in
// resolvedNames (import path -> package name) when it has one. Otherwise it is
// resolved using pkgload.ResolvePackageName(), which uses the go/packages API to
// get the actual package name. The ExplicitAlias map tracks which imports have
// user-specified aliases in the source file.
func parseFile(
	ctx context.Context, root *dst.File, resolvedNames map[string]string, buildFlags ...string,
) (importMapping, error) {
	maps := importMapping{
		AliasToPath:   make(map[string]string),
		PathToAlias:   make(map[string]string),
		PathToAliases: make(map[string][]string),
		ExplicitAlias: make(map[string]bool),
	}

	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.IMPORT {
			continue
		}
		for _, spec := range genDecl.Specs {
			importSpec, isImport := spec.(*dst.ImportSpec)
			if !isImport || importSpec.Path == nil {
				continue
			}
			importPath := SpecPath(importSpec)
			if importSpec.Name != nil {
				maps.ExplicitAlias[importPath] = true
			}
			alias, err := specAlias(ctx, importSpec, resolvedNames, buildFlags...)
			if err != nil {
				return importMapping{}, err
			}

			maps.AliasToPath[alias] = importPath
			maps.PathToAlias[importPath] = alias
			maps.PathToAliases[importPath] = append(maps.PathToAliases[importPath], alias)
		}
	}
	for _, aliases := range maps.PathToAliases {
		slices.Sort(aliases)
	}
	return maps, nil
}

// SpecPath returns the import path of spec. The path is a Go string literal,
// so a raw string such as `fmt` reads the same as "fmt".
func SpecPath(spec *dst.ImportSpec) string {
	if path, err := strconv.Unquote(spec.Path.Value); err == nil {
		return path
	}
	return strings.Trim(spec.Path.Value, `"`)
}

// stdVendorPrefix starts the resolvedNames key of each package vendored in the
// standard library. The standard library sources import it without the prefix.
const stdVendorPrefix = "vendor/"

// specAlias returns the name that spec binds in the file: its explicit alias,
// or else the package name of its path. See parseFile for how the package
// name is resolved.
func specAlias(
	ctx context.Context, spec *dst.ImportSpec, resolvedNames map[string]string, buildFlags ...string,
) (string, error) {
	if spec.Name != nil {
		return spec.Name.Name, nil
	}
	importPath := SpecPath(spec)
	if name, resolved := resolvedNames[importPath]; resolved {
		return name, nil
	}
	// A standard library file can import a package that only the standard
	// library vendors, such as golang.org/x/net/http/httpguts. The user's module
	// cannot resolve it.
	if name, resolved := resolvedNames[stdVendorPrefix+importPath]; resolved {
		return name, nil
	}
	return pkgload.ResolvePackageName(ctx, importPath, buildFlags...)
}

// FindNew determines which imports from the rule are not already present in the file.
// It returns both the new imports to add and the existing aliases for conflict detection.
// resolvedNames maps an import path to its package name; see parseFile.
func FindNew(
	ctx context.Context, root *dst.File, ruleImports, resolvedNames map[string]string, buildFlags ...string,
) (Resolution, error) {
	result := Resolution{
		NewImports:        make(map[string]string),
		ExistingAliases:   make(map[string]string),
		ExistingAliasSets: make(map[string][]string),
		ExplicitAliases:   make(map[string]bool),
	}

	if len(ruleImports) == 0 {
		return result, nil
	}

	existing, err := parseFile(ctx, root, resolvedNames, buildFlags...)
	if err != nil {
		return Resolution{}, err
	}
	result.ExistingAliases = existing.PathToAlias
	result.ExistingAliasSets = existing.PathToAliases
	result.ExplicitAliases = existing.ExplicitAlias

	for alias, importPath := range ruleImports {
		if alias == "_" || alias == "." {
			// Blank/dot imports can appear multiple times
			if _, pathExists := existing.PathToAlias[importPath]; !pathExists {
				result.NewImports[alias] = importPath
			}
			continue
		}

		// Add the import unless the file already imports the path under this
		// alias. Go accepts one path imported under several aliases.
		if !slices.Contains(existing.PathToAliases[importPath], alias) {
			result.NewImports[alias] = importPath
		}
	}

	return result, nil
}

// Existing returns a map of alias -> path for all imports in the file.
// For imports without explicit aliases, the package name comes from
// resolvedNames when present, falling back to pkgload.ResolvePackageName.
func Existing(
	ctx context.Context, root *dst.File, resolvedNames map[string]string, buildFlags ...string,
) (map[string]string, error) {
	mapping, err := parseFile(ctx, root, resolvedNames, buildFlags...)
	if err != nil {
		return nil, err
	}
	return mapping.AliasToPath, nil
}

// createSpec creates an ImportSpec with proper alias handling, checking
// resolvedNames before falling back to pkgload.ResolvePackageName.
func createSpec(
	ctx context.Context, alias, importPath string, resolvedNames map[string]string, buildFlags ...string,
) (*dst.ImportSpec, error) {
	spec := &dst.ImportSpec{
		Path: &dst.BasicLit{Value: strconv.Quote(importPath)},
	}

	pkgName, resolved := resolvedNames[importPath]
	if !resolved || pkgName == "" {
		var err error
		pkgName, err = pkgload.ResolvePackageName(ctx, importPath, buildFlags...)
		if err != nil {
			return nil, ex.Wrapf(err, "importing %q as %s", importPath, alias)
		}
	}

	// Set Name only if:
	// 1. It's a blank import (alias == "_")
	// 2. It's an explicit alias different from the inferred package name
	if alias == "_" || alias != pkgName {
		spec.Name = dst.NewIdent(alias)
	}

	return spec, nil
}

// findFirstDecl returns the first import declaration in the file, or nil if none exist.
func findFirstDecl(root *dst.File) *dst.GenDecl {
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if ok && genDecl.Tok == token.IMPORT {
			return genDecl
		}
	}
	return nil
}

// dropExistingAliases removes from newImports every alias the file already
// imports with the same path, and reports a conflict for an alias that
// already imports another path or that a declaration in the file already
// uses. A path the file already imports under another alias is imported
// again under the new one.
func dropExistingAliases(newImports, existingImports map[string]string, fileNames map[string]bool) error {
	for alias, newPath := range newImports {
		if alias == "_" || alias == "." {
			continue
		}
		if existingPath, exists := existingImports[alias]; exists {
			if existingPath != newPath {
				return ex.Newf("import conflict: alias %q already imports %q, cannot import %q",
					alias, existingPath, newPath)
			}
			delete(newImports, alias)
			continue
		}
		if fileNames[alias] {
			return ex.Newf("import conflict: alias %q for %q is already declared in the file",
				alias, newPath)
		}
	}
	return nil
}

// AddToFile adds import declarations to the AST file.
// It checks for conflicts and reuses existing import blocks when possible.
// resolvedNames maps an import path to its package name; see parseFile.
func AddToFile(
	ctx context.Context, root *dst.File, newImports, resolvedNames map[string]string, buildFlags ...string,
) error {
	if len(newImports) == 0 {
		return nil
	}

	existing, err := parseFile(ctx, root, resolvedNames, buildFlags...)
	if err != nil {
		return err
	}
	existingImports := existing.AliasToPath
	fileNames := fileScopeNames(root)

	if err = dropExistingAliases(newImports, existingImports, fileNames); err != nil {
		return err
	}

	if len(newImports) == 0 {
		return nil
	}

	// Sort aliases for deterministic output
	aliases := make([]string, 0, len(newImports))
	for alias := range newImports {
		aliases = append(aliases, alias)
	}
	slices.Sort(aliases)

	// A path the file already imports gets the alias written out, so its
	// package name does not have to be resolved.
	importedPaths := make(map[string]bool, len(existingImports))
	for _, importPath := range existingImports {
		importedPaths[importPath] = true
	}

	// The injected code can replace the last use of the file's own import of
	// a path, for example when a rule assigns a new value. That import is
	// renamed to the rule's alias, because Go rejects an unused import.
	qualifiers := QualifierNames(root)
	// parseFile above resolved the name of every import in the file, so a
	// lookup here cannot fail on its own. The error is kept anyway.
	var aliasErr error
	aliasOf := func(spec *dst.ImportSpec) string {
		name, nameErr := specAlias(ctx, spec, resolvedNames, buildFlags...)
		if nameErr != nil && aliasErr == nil {
			aliasErr = nameErr
		}
		return name
	}
	aliases = slices.DeleteFunc(aliases, func(alias string) bool {
		importPath := newImports[alias]
		if aliasErr != nil || alias == "_" || alias == "." || !importedPaths[importPath] {
			return false
		}
		spec := unusedSpec(root, importPath, qualifiers, aliasOf)
		if spec == nil {
			return false
		}
		spec.Name = dst.NewIdent(alias)
		qualifiers[alias] = true // the renamed import is taken
		return true
	})
	if aliasErr != nil {
		return aliasErr
	}
	if len(aliases) == 0 {
		return nil
	}

	// Resolve every new spec first, so that one that cannot be resolved is
	// reported before any import declaration is added.
	newSpecs := make([]dst.Spec, 0, len(aliases))
	for _, alias := range aliases {
		importPath := newImports[alias]
		if importedPaths[importPath] && alias != "_" && alias != "." {
			newSpecs = append(newSpecs, &dst.ImportSpec{
				Name: dst.NewIdent(alias),
				Path: &dst.BasicLit{Value: strconv.Quote(importPath)},
			})
			continue
		}
		spec, specErr := createSpec(ctx, alias, importPath, resolvedNames, buildFlags...)
		if specErr != nil {
			return specErr
		}
		newSpecs = append(newSpecs, spec)
	}

	importDecl := findFirstDecl(root)

	if importDecl != nil {
		importDecl.Specs = append(importDecl.Specs, newSpecs...)
	} else {
		newImportDecl := &dst.GenDecl{
			Tok:   token.IMPORT,
			Specs: newSpecs,
		}

		root.Decls = append([]dst.Decl{newImportDecl}, root.Decls...)
	}

	return nil
}

// QualifierNames returns the names that root uses as the qualifier of a
// selector, such as fmt in fmt.Sprint, and that no declaration in scope at
// the selector binds. Every use of an import is such a name.
//
// The walk follows the lexical scoping rules of Go, so it agrees with the
// compiler on a name that a parameter, a local, or a type parameter shadows,
// and on the name of a type switch guard, which is only in scope in the
// bodies of the case clauses and not in their type lists. It does not rely on
// the parser's resolution of names, which a changed or injected tree lacks.
func QualifierNames(root *dst.File) map[string]bool {
	w := &qualifierWalker{names: make(map[string]bool), scopes: []map[string]bool{fileScopeNames(root)}}
	for _, decl := range root.Decls {
		w.walk(decl)
	}
	return w.names
}

// qualifierWalker collects selector qualifiers that are not declared in scope.
// A nil entry in scopes is a scope that declares nothing yet.
type qualifierWalker struct {
	names  map[string]bool
	scopes []map[string]bool
}

func (w *qualifierWalker) push() { w.scopes = append(w.scopes, nil) }
func (w *qualifierWalker) pop()  { w.scopes = w.scopes[:len(w.scopes)-1] }

func (w *qualifierWalker) declare(name string) {
	if name == "_" {
		return
	}
	top := len(w.scopes) - 1
	if w.scopes[top] == nil {
		w.scopes[top] = make(map[string]bool)
	}
	w.scopes[top][name] = true
}

func (w *qualifierWalker) isDeclared(name string) bool {
	for _, scope := range w.scopes {
		if scope[name] {
			return true
		}
	}
	return false
}

func (w *qualifierWalker) walk(n dst.Node) {
	if n == nil || reflect.ValueOf(n).IsNil() {
		return
	}
	dst.Inspect(n, w.visit)
}

func (w *qualifierWalker) walkStmts(list []dst.Stmt) {
	for _, stmt := range list {
		w.walk(stmt)
	}
}

// declareFields declares the names of a parameter, result, or receiver list.
func (w *qualifierWalker) declareFields(fields *dst.FieldList) {
	if fields == nil {
		return
	}
	for _, field := range fields.List {
		for _, name := range field.Names {
			w.declare(name.Name)
		}
	}
}

// declareIdent declares expr when it is an identifier.
func (w *qualifierWalker) declareIdent(expr dst.Expr) {
	if ident, ok := expr.(*dst.Ident); ok {
		w.declare(ident.Name)
	}
}

// declareReceiverTypeParams declares T and U of a method on Box[T, U].
func (w *qualifierWalker) declareReceiverTypeParams(recv *dst.FieldList) {
	if recv == nil || len(recv.List) == 0 {
		return
	}
	typ := recv.List[0].Type
	for {
		switch t := typ.(type) {
		case *dst.StarExpr:
			typ = t.X
			continue
		case *dst.ParenExpr:
			typ = t.X
			continue
		case *dst.IndexExpr:
			w.declareIdent(t.Index)
		case *dst.IndexListExpr:
			for _, index := range t.Indices {
				w.declareIdent(index)
			}
		}
		return
	}
}

// walkSignature walks the types of a function signature in the current scope,
// then declares the names it binds for the body.
func (w *qualifierWalker) walkSignature(typ *dst.FuncType, recv *dst.FieldList) {
	w.walk(recv)
	w.walk(typ.Params)
	w.walk(typ.Results)
	w.declareFields(recv)
	w.declareFields(typ.Params)
	w.declareFields(typ.Results)
}

func (w *qualifierWalker) visit(n dst.Node) bool {
	switch x := n.(type) {
	case *dst.SelectorExpr:
		if ident, ok := x.X.(*dst.Ident); ok {
			if ident.Name != "_" && !w.isDeclared(ident.Name) {
				w.names[ident.Name] = true
			}
		} else {
			w.walk(x.X)
		}
	case *dst.FuncDecl:
		w.funcDecl(x)
	case *dst.FuncLit:
		w.push()
		w.walkSignature(x.Type, nil)
		w.walkStmts(x.Body.List)
		w.pop()
	case *dst.GenDecl:
		w.genDecl(x)
	case *dst.BlockStmt:
		w.push()
		w.walkStmts(x.List)
		w.pop()
	case *dst.AssignStmt:
		if x.Tok != token.DEFINE {
			return true
		}
		for _, rhs := range x.Rhs {
			w.walk(rhs)
		}
		for _, lhs := range x.Lhs {
			w.declareIdent(lhs)
		}
	case *dst.IfStmt:
		w.scoped(x.Init, x.Cond, x.Body, x.Else)
	case *dst.ForStmt:
		w.scoped(x.Init, x.Cond, x.Post, x.Body)
	case *dst.RangeStmt:
		w.rangeStmt(x)
	case *dst.SwitchStmt:
		w.push()
		w.walk(x.Init)
		w.walk(x.Tag)
		w.caseClauses(x.Body, nil)
		w.pop()
	case *dst.TypeSwitchStmt:
		w.typeSwitch(x)
	case *dst.CommClause:
		w.push()
		w.walk(x.Comm)
		w.walkStmts(x.Body)
		w.pop()
	default:
		return true
	}
	return false
}

// scoped walks nodes in order in a scope of their own.
func (w *qualifierWalker) scoped(nodes ...dst.Node) {
	w.push()
	for _, node := range nodes {
		w.walk(node)
	}
	w.pop()
}

func (w *qualifierWalker) funcDecl(d *dst.FuncDecl) {
	w.push()
	w.declareReceiverTypeParams(d.Recv)
	w.declareFields(d.Type.TypeParams)
	w.walk(d.Type.TypeParams)
	w.walkSignature(d.Type, d.Recv)
	if d.Body != nil {
		w.walkStmts(d.Body.List)
	}
	w.pop()
}

// genDecl walks a declaration. A name is in scope after its spec, except a
// type name, which is in scope in its own type.
func (w *qualifierWalker) genDecl(d *dst.GenDecl) {
	for _, spec := range d.Specs {
		switch sp := spec.(type) {
		case *dst.TypeSpec:
			w.declare(sp.Name.Name)
			w.push()
			w.declareFields(sp.TypeParams)
			w.walk(sp.TypeParams)
			w.walk(sp.Type)
			w.pop()
		case *dst.ValueSpec:
			w.walk(sp.Type)
			for _, value := range sp.Values {
				w.walk(value)
			}
			for _, name := range sp.Names {
				w.declare(name.Name)
			}
		}
	}
}

func (w *qualifierWalker) rangeStmt(r *dst.RangeStmt) {
	w.push()
	w.walk(r.X)
	if r.Tok == token.DEFINE {
		w.declareIdent(r.Key)
		w.declareIdent(r.Value)
	} else {
		w.walk(r.Key)
		w.walk(r.Value)
	}
	w.walk(r.Body)
	w.pop()
}

// typeSwitch declares the guard in each case body, not in the case lists.
func (w *qualifierWalker) typeSwitch(s *dst.TypeSwitchStmt) {
	w.push()
	w.walk(s.Init)
	var guard dst.Expr
	if assign, ok := s.Assign.(*dst.AssignStmt); ok {
		for _, rhs := range assign.Rhs {
			w.walk(rhs)
		}
		guard = assign.Lhs[0]
	} else {
		w.walk(s.Assign)
	}
	w.caseClauses(s.Body, guard)
	w.pop()
}

// caseClauses walks the case lists in the current scope and each body in a
// scope of its own, where guard, if not nil, is declared.
func (w *qualifierWalker) caseClauses(body *dst.BlockStmt, guard dst.Expr) {
	for _, stmt := range body.List {
		cc, ok := stmt.(*dst.CaseClause)
		if !ok {
			continue
		}
		for _, expr := range cc.List {
			w.walk(expr)
		}
		w.push()
		if guard != nil {
			w.declareIdent(guard)
		}
		w.walkStmts(cc.Body)
		w.pop()
	}
}

// BlankUnused blanks each import of root whose name is in usedBefore, but
// that root no longer uses. usedBefore is the result of QualifierNames before
// root was changed. BlankUnused returns the paths of the blanked imports.
//
// A qualifier that a parameter, local, or type parameter shadows is not a use
// of the import, so an import that only such names qualified is blanked.
//
// The blank import keeps the package in the build and its initialization
// order the same. An import that root did not use before is not changed, so
// the compiler still reports it. A blank or dot import binds no name that
// qualifies a selector, so it is not changed either, and neither is the cgo
// import "C".
//
// resolvedNames maps an import path to its package name; see parseFile.
func BlankUnused(
	ctx context.Context,
	root *dst.File,
	usedBefore map[string]bool,
	resolvedNames map[string]string,
	buildFlags ...string,
) ([]string, error) {
	usedNow := QualifierNames(root)
	lost := make(map[string]bool)
	for name := range usedBefore {
		if !usedNow[name] {
			lost[name] = true
		}
	}
	if len(lost) == 0 {
		return nil, nil
	}

	var blanked []string
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.IMPORT {
			continue
		}
		for _, spec := range genDecl.Specs {
			importSpec, isImport := spec.(*dst.ImportSpec)
			if !isImport || importSpec.Path == nil {
				continue
			}
			importPath := strings.Trim(importSpec.Path.Value, `"`)
			if importPath == "C" {
				continue
			}
			alias, err := specAlias(ctx, importSpec, resolvedNames, buildFlags...)
			if err != nil {
				return blanked, err
			}
			if !lost[alias] {
				continue
			}
			importSpec.Name = dst.NewIdent("_")
			blanked = append(blanked, importPath)
		}
	}
	return blanked, nil
}

// unusedSpec returns an import of importPath in root whose name is not in
// qualifiers, or nil if there is none. aliasOf returns the name that an
// import binds. Blank and dot imports are never returned, nor is the cgo
// import "C".
func unusedSpec(
	root *dst.File, importPath string, qualifiers map[string]bool, aliasOf func(*dst.ImportSpec) string,
) *dst.ImportSpec {
	if importPath == "C" {
		return nil
	}
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.IMPORT {
			continue
		}
		for _, spec := range genDecl.Specs {
			importSpec, isImport := spec.(*dst.ImportSpec)
			if !isImport || importSpec.Path == nil || SpecPath(importSpec) != importPath {
				continue
			}
			alias := aliasOf(importSpec)
			if alias != "_" && alias != "." && !qualifiers[alias] {
				return importSpec
			}
		}
	}
	return nil
}

// fileScopeNames returns the names that root's top-level declarations bind:
// functions, types, variables, and constants. Methods and imports are left out.
func fileScopeNames(root *dst.File) map[string]bool {
	names := make(map[string]bool)
	for _, decl := range root.Decls {
		collectTopLevelDeclNames(decl, names)
	}
	delete(names, "_")
	return names
}

func collectTopLevelDeclNames(decl dst.Decl, names map[string]bool) {
	switch d := decl.(type) {
	case *dst.FuncDecl:
		if d.Recv == nil && d.Name != nil {
			names[d.Name.Name] = true
		}
	case *dst.GenDecl:
		if d.Tok == token.IMPORT {
			return
		}
		for _, spec := range d.Specs {
			switch sp := spec.(type) {
			case *dst.TypeSpec:
				names[sp.Name.Name] = true
			case *dst.ValueSpec:
				for _, name := range sp.Names {
					names[name.Name] = true
				}
			}
		}
	}
}

// CollectImportPaths returns a map of all unique import paths declared in root
// without resolving package names. Both key and value are the import path string.
func CollectImportPaths(root *dst.File) map[string]string {
	if root == nil {
		return nil
	}
	paths := make(map[string]string)
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.IMPORT {
			continue
		}
		for _, spec := range genDecl.Specs {
			importSpec, specOk := spec.(*dst.ImportSpec)
			if !specOk || importSpec.Path == nil {
				continue
			}
			if p := SpecPath(importSpec); p != "" {
				paths[p] = p
			}
		}
	}
	return paths
}
