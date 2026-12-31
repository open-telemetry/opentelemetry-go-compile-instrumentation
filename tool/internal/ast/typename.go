// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ast

import (
	goast "go/ast"
	"go/token"
	"go/types"
	"regexp"
	"strconv"
	"strings"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/ex"
)

// TypeNameScope records the names declared where a type name is written.
// Such a name hides a predeclared universe type of the same name, so a
// type-name filter naming that predeclared type must not match it. A nil
// scope hides nothing.
type TypeNameScope struct {
	names map[string]bool
}

// NewTypeNameScope returns the scope for decl's signature. It includes the
// type parameters of decl, the type parameters of its receiver, and, when
// root is not nil, the package-level declarations and imports of root. It
// returns nil when none of those names are declared.
func NewTypeNameScope(decl *dst.FuncDecl, root *dst.File) *TypeNameScope {
	scope := packageTypeNameScope(root)
	if decl == nil {
		return scope
	}
	return scope.withFunc(decl)
}

func packageTypeNameScope(root *dst.File) *TypeNameScope {
	if root == nil {
		return nil
	}
	names := TopLevelNames(root)
	for alias := range ImportAliasMap(root, nil) {
		names[alias] = true
	}
	if len(names) == 0 {
		return nil
	}
	return &TypeNameScope{names: names}
}

// withFunc returns a scope that adds decl's type parameters and receiver type
// parameters to s.
func (s *TypeNameScope) withFunc(decl *dst.FuncDecl) *TypeNameScope {
	if decl == nil || decl.Type == nil {
		return s
	}
	var own []string
	own = appendTypeParamNames(own, decl.Type.TypeParams)
	own = appendReceiverTypeParamNames(own, decl.Recv)
	if len(own) == 0 {
		return s
	}
	names := make(map[string]bool, len(own))
	if s != nil {
		for name := range s.names {
			names[name] = true
		}
	}
	for _, name := range own {
		names[name] = true
	}
	return &TypeNameScope{names: names}
}

func appendTypeParamNames(names []string, list *dst.FieldList) []string {
	if list == nil {
		return names
	}
	for _, field := range list.List {
		for _, name := range field.Names {
			if name != nil {
				names = append(names, name.Name)
			}
		}
	}
	return names
}

// appendReceiverTypeParamNames appends the receiver type parameters of a
// method. A receiver such as box[error] declares error as a type parameter of
// the method, even though it is written as a type argument of the receiver
// base type.
func appendReceiverTypeParamNames(names []string, recv *dst.FieldList) []string {
	if recv == nil {
		return names
	}
	for _, field := range recv.List {
		expr := field.Type
		for {
			switch e := expr.(type) {
			case *dst.ParenExpr:
				expr = e.X
				continue
			case *dst.StarExpr:
				expr = e.X
				continue
			}
			break
		}
		switch e := expr.(type) {
		case *dst.IndexExpr:
			if name, ok := typeParamName(e.Index); ok {
				names = append(names, name)
			}
		case *dst.IndexListExpr:
			for _, index := range e.Indices {
				if name, ok := typeParamName(index); ok {
					names = append(names, name)
				}
			}
		}
	}
	return names
}

func typeParamName(expr dst.Expr) (string, bool) {
	for {
		paren, ok := expr.(*dst.ParenExpr)
		if !ok {
			break
		}
		expr = paren.X
	}
	ident, ok := expr.(*dst.Ident)
	if !ok {
		return "", false
	}
	return ident.Name, true
}

// shadows reports whether an unqualified reference ident to name resolves to
// a declaration other than the predeclared type name.
func (s *TypeNameScope) shadows(name string, ident *dst.Ident) bool {
	if s != nil && s.names[name] {
		return true
	}
	// A parser that resolved objects leaves Obj nil for a universe identifier
	// and sets it when a local or package declaration hides the universe name.
	return ident != nil && ident.Obj != nil
}

// predeclaredTypeName reports whether name is a type declared in the universe
// scope, such as error or int.
func predeclaredTypeName(name string) bool {
	_, ok := types.Universe.Lookup(name).(*types.TypeName)
	return ok
}

// typeNameRe parses type-name strings of the form [*][pkg.]Name.
// It handles identifiers, qualified identifiers, and pointers to those.
// Composite forms such as []byte or map[string]any are read by parseTypeExpr.
var typeNameRe = regexp.MustCompile(
	`\A(\*)?\s*(?:([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*)\.)?([A-Za-z_][A-Za-z0-9_]*)\z`,
)

// parsedTypeName represents a parsed Go type expression.
type parsedTypeName struct {
	importPath string // package qualifier (e.g. "context"), empty for builtins
	name       string // leaf name (e.g. "Context", "error", "int")
	pointer    bool   // whether the type is a pointer

	// composite is set instead of the fields above when the name is a slice,
	// array, map, chan, func or other composite type, such as []byte.
	composite *typeExpr
}

// parseTypeName parses a string like "error", "int", "context.Context",
// "*http.Request" or "[]byte" into a parsedTypeName.
func parseTypeName(s string) (parsedTypeName, error) {
	m := typeNameRe.FindStringSubmatch(s)
	if m == nil || (m[2] == "" && isTypeKeyword(m[3])) || strings.HasPrefix(m[2], ".") {
		composite, ok := parseTypeExpr(s)
		if !ok {
			return parsedTypeName{}, ex.Newf("invalid type name %q", s)
		}
		return parsedTypeName{composite: composite}, nil
	}
	return parsedTypeName{pointer: m[1] == "*", importPath: m[2], name: m[3]}, nil
}

// matches reports whether the dst.Expr node represents this type. imports
// resolves the local identifier used at node's use site (an import alias, or
// the default package name when unaliased) to that package's real import
// path; see importAliasMap. It may be nil, e.g. for hand-built AST nodes in
// tests that have no backing *dst.File, in which case matching falls back to
// comparing against importPath's last segment.
func (t parsedTypeName) matches(node dst.Expr, imports map[string]string) bool {
	return t.matchesScoped(node, imports, nil)
}

// matchesScoped is matches with scope, which reports declarations that hide
// predeclared universe types from the type expression's scope. A nil scope
// hides nothing.
func (t parsedTypeName) matchesScoped(node dst.Expr, imports map[string]string, scope *TypeNameScope) bool {
	if t.composite != nil {
		return t.composite.matchesScoped(node, imports, scope)
	}
	if paren, ok := node.(*dst.ParenExpr); ok {
		return t.matchesScoped(paren.X, imports, scope)
	}
	switch n := node.(type) {
	case *dst.Ident:
		if t.pointer || t.importPath != n.Path || t.name != n.Name {
			return false
		}
		if t.importPath == "" && predeclaredTypeName(t.name) && scope.shadows(t.name, n) {
			return false
		}
		return true

	case *dst.SelectorExpr:
		ident, ok := n.X.(*dst.Ident)
		if !ok || t.pointer {
			return false
		}
		if ident.Path != "" {
			// Populated by a resolving decorator; already the real import path.
			return t.importPath == ident.Path && t.name == n.Sel.Name
		}
		if imports != nil {
			// The file's imports are known, so the identifier either resolves
			// through them or it is not the package we are looking for. Falling
			// back to the path tail here would match a name the file never
			// imported, which is what #1271 reported.
			resolved, importOk := imports[ident.Name]
			return importOk && t.importPath == resolved && t.name == n.Sel.Name
		}
		// No import context at all (imports == nil, e.g. hand-built AST nodes in
		// tests with no backing *dst.File): compare against importPath's last
		// segment.
		return defaultImportAlias(t.importPath) == ident.Name && t.name == n.Sel.Name

	case *dst.StarExpr:
		inner := parsedTypeName{importPath: t.importPath, name: t.name}
		return t.pointer && inner.matchesScoped(n.X, imports, scope)

	case *dst.IndexExpr:
		// Generic type with a single type parameter (e.g. Seq[T]).
		return !t.pointer && t.matchesScoped(n.X, imports, scope)

	case *dst.IndexListExpr:
		// Generic type with multiple type parameters (e.g. Map[K, V]).
		return !t.pointer && t.matchesScoped(n.X, imports, scope)

	case *dst.InterfaceType:
		// Only the empty interface matches "any".
		empty := n.Methods == nil || len(n.Methods.List) == 0
		return !t.pointer && empty && t.importPath == "" && t.name == nameAny

	case *dst.ArrayType, *dst.ChanType, *dst.MapType, *dst.FuncType, *dst.Ellipsis:
		// A plain name cannot satisfy a composite or variadic type.
		// "Contains" applies to the parameter/result list, not to nested
		// element types: []string is not string. A filter that names the
		// composite itself, such as []string, takes the composite path above.
		return false

	default:
		// Unrecognized type expressions are a no-match, not a fatal error.
		return false
	}
}

// fieldListContainsType reports whether any field in fields has a type that
// matches typeStr.
// Returns an error when typeStr cannot be parsed.
func fieldListContainsType(fields *dst.FieldList, typeStr string, imports map[string]string) (bool, error) {
	return fieldListContainsTypeScoped(fields, typeStr, imports, nil)
}

// fieldListContainsTypeScoped is fieldListContainsType with scope, which
// reports declarations that hide predeclared universe types.
func fieldListContainsTypeScoped(
	fields *dst.FieldList, typeStr string, imports map[string]string, scope *TypeNameScope,
) (bool, error) {
	if fields == nil || len(fields.List) == 0 {
		return false, nil
	}
	tn, err := parseTypeName(typeStr)
	if err != nil {
		return false, err
	}
	for _, field := range fields.List {
		if tn.matchesScoped(field.Type, imports, scope) {
			return true, nil
		}
	}
	return false, nil
}

// MatchesTypeName reports whether node's type matches the type-name string
// typeStr. imports resolves the local identifier used at node's use site to
// its real import path; see ImportAliasMap. Pass nil when no import context
// is available
// Returns an error when typeStr cannot be parsed.
func MatchesTypeName(node dst.Expr, typeStr string, imports map[string]string) (bool, error) {
	return MatchesTypeNameScoped(node, typeStr, imports, nil)
}

// MatchesTypeNameScoped is MatchesTypeName with scope, which reports
// declarations that hide predeclared universe types from the type
// expression's scope. A nil scope hides nothing.
func MatchesTypeNameScoped(
	node dst.Expr, typeStr string, imports map[string]string, scope *TypeNameScope,
) (bool, error) {
	tn, err := parseTypeName(typeStr)
	if err != nil {
		return false, err
	}
	return tn.matchesScoped(node, imports, scope), nil
}

// ParseInterfaceName splits an interface type name of the form [pkg.]Name into
// its import path and its type name, in that order. The import path is empty
// for a predeclared or unqualified name. A pointer type is an error.
//
//nolint:revive // confusing-results conflicts with nonamedreturns
func ParseInterfaceName(name string) (string, string, error) {
	tn, err := parseTypeName(name)
	if err != nil {
		return "", "", err
	}
	if tn.pointer || tn.composite != nil {
		return "", "", ex.Newf("%q is not an interface type", name)
	}
	return tn.importPath, tn.name, nil
}

// ImportAliasMap builds a map from the local identifier used to reference an
// imported package within file (its explicit alias, or its default package
// name when unaliased) to that package's real import path.
//
// An aliased import always resolves to its own path, because the alias is
// the local identifier. But two unaliased imports that share a package name
// (e.g. "text/template" and "html/template", both "template") collide: only
// one of them survives in the map, and a type match through that identifier
// may then resolve to the wrong path.
//
// resolvedNames maps an import path to a package name. Pass nil, or
// leave a path out, to use a guess instead. A live package lookup here
// would be too costly.
// Best to be used when matching existing code.
//
// Returns nil when file is nil.
func ImportAliasMap(file *dst.File, resolvedNames map[string]string) map[string]string {
	return importAliasMap(file, resolvedNames, true)
}

// ResolvedImportAliasMap builds the same map as ImportAliasMap, but omits any
// unaliased import whose package name isn't in resolvedNames.
// Best to be used when generating new code.
// Returns nil when file is nil.
func ResolvedImportAliasMap(file *dst.File, resolvedNames map[string]string) map[string]string {
	return importAliasMap(file, resolvedNames, false)
}

// GoASTImportAliasMap is the go/ast counterpart of ImportAliasMap. It returns
// the local-identifier -> import-path map, the set of all imported paths in
// file (including blank and dot imports), and the set of paths file
// dot-imports, avoiding DST decoration when only import inspection is needed.
//
//nolint:revive // confusing-results conflicts with nonamedreturns
func GoASTImportAliasMap(
	file *goast.File,
	resolvedNames map[string]string,
) (map[string]string, map[string]bool, map[string]bool) {
	if file == nil {
		return nil, nil, nil
	}
	aliases := make(map[string]string, len(file.Imports))
	imported := make(map[string]bool, len(file.Imports))
	dotImported := make(map[string]bool, len(file.Imports))
	for _, imp := range file.Imports {
		if imp.Path == nil {
			continue
		}
		var explicitName string
		if imp.Name != nil {
			explicitName = imp.Name.Name
		}
		entry, ok := parseImportEntry(imp.Path.Value, explicitName, resolvedNames, true)
		if !ok {
			continue
		}
		imported[entry.path] = true
		if explicitName == "." {
			dotImported[entry.path] = true
		}
		if entry.alias != "" {
			aliases[entry.alias] = entry.path
		}
	}
	return aliases, imported, dotImported
}

// FileImports reports whether file imports the package at path, with any
// import name. It returns false when file is nil.
func FileImports(file *dst.File, path string) bool {
	for _, imp := range importSpecs(file) {
		if imp.Path == nil {
			continue
		}
		if importPath, err := strconv.Unquote(imp.Path.Value); err == nil && importPath == path {
			return true
		}
	}
	return false
}

// FileDotImports reports whether file dot-imports the package at path, so an
// unqualified identifier in file can refer to one of that package's
// exported names. A qualified import of the same path, under any alias,
// does not bring its identifiers into file's own scope. Returns false when
// file is nil.
func FileDotImports(file *dst.File, path string) bool {
	return DotImportedPaths(file)[path]
}

// DotImportedPaths returns the set of import paths that file dot-imports, so
// an unqualified identifier in file can refer to one of that path's exported
// names. Callers that check membership for many paths or many call sites in
// the same file should compute this once and look up in the result, rather
// than calling FileDotImports repeatedly, since each call re-scans file's
// import specs. Returns an empty, non-nil map when file is nil or has no dot
// imports.
func DotImportedPaths(file *dst.File) map[string]bool {
	paths := make(map[string]bool)
	for _, imp := range importSpecs(file) {
		if imp.Path == nil || imp.Name == nil || imp.Name.Name != "." {
			continue
		}
		if importPath, err := strconv.Unquote(imp.Path.Value); err == nil {
			paths[importPath] = true
		}
	}
	return paths
}

// importSpecs returns the import specs of file. A file built in memory can
// leave file.Imports empty, so its import declarations are read instead.
func importSpecs(file *dst.File) []*dst.ImportSpec {
	if file == nil {
		return nil
	}
	if len(file.Imports) > 0 {
		return file.Imports
	}
	var specs []*dst.ImportSpec
	for _, decl := range file.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.IMPORT {
			continue
		}
		for _, spec := range genDecl.Specs {
			if importSpec, isImport := spec.(*dst.ImportSpec); isImport {
				specs = append(specs, importSpec)
			}
		}
	}
	return specs
}

type importEntry struct {
	path  string
	alias string
}

func parseImportEntry(
	rawPath, explicitName string,
	resolvedNames map[string]string,
	allowGuess bool,
) (importEntry, bool) {
	path, err := strconv.Unquote(rawPath)
	if err != nil {
		return importEntry{}, false
	}
	alias := defaultImportAlias(path)
	name, resolved := resolvedNames[path]
	if resolved && name != "" {
		alias = name
	}
	if explicitName != "" {
		alias = explicitName
		resolved = true
	}
	if !allowGuess && !resolved {
		return importEntry{path: path}, true
	}
	// Blank and dot imports don't introduce a qualified identifier that a
	// type reference could use, so they can't participate in matching.
	if alias == "" || alias == "_" || alias == "." {
		return importEntry{path: path}, true
	}
	return importEntry{path: path, alias: alias}, true
}

func importAliasMap(file *dst.File, resolvedNames map[string]string, allowGuess bool) map[string]string {
	if file == nil {
		return nil
	}
	specs := importSpecs(file)

	aliases := make(map[string]string, len(specs))
	for _, imp := range specs {
		if imp.Path == nil {
			continue
		}
		var explicitName string
		if imp.Name != nil {
			explicitName = imp.Name.Name
		}
		entry, ok := parseImportEntry(imp.Path.Value, explicitName, resolvedNames, allowGuess)
		if !ok || entry.alias == "" {
			continue
		}
		aliases[entry.alias] = entry.path
	}
	return aliases
}

// defaultImportAlias (also aliased as ImportPathTail) returns the local identifier
// conventionally used to reference an import path: its last segment, ignoring a
// Go module major-version suffix ("/v2".."/vN", or gopkg.in's ".vN"), which is
// part of the module path but not of the package name, e.g. "net/http" -> "http",
// "github.com/x/jwt/v5" -> "jwt", "gopkg.in/yaml.v3" -> "yaml".
//
// This is a convention, not a guarantee: a package may declare a name unrelated
// to its path (e.g. "github.com/redis/go-redis/v9" declares "redis"). Such
// packages are matched only when the importing file aliases them explicitly.
func defaultImportAlias(path string) string {
	path = strings.TrimSpace(path)
	if path == "" || path == "." || path == "/" {
		return ""
	}
	if i := strings.LastIndexByte(path, '/'); i >= 0 && isMajorVersion(path[i+1:]) {
		path = path[:i]
	}
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		path = path[i+1:]
	}
	// gopkg.in style: "yaml.v3" -> "yaml".
	if i := strings.LastIndexByte(path, '.'); i >= 0 && isMajorVersion(path[i+1:]) {
		path = path[:i]
	}
	if path == "." || path == "/" {
		return ""
	}
	return path
}

// isMajorVersion reports whether s is a module major-version element ("v2", "v11").
func isMajorVersion(s string) bool {
	if len(s) < 2 || s[0] != 'v' {
		return false
	}
	for _, c := range []byte(s[1:]) {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
