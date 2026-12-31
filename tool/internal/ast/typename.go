// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ast

import (
	goast "go/ast"
	"go/token"
	"regexp"
	"strconv"
	"strings"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/ex"
)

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
	if t.composite != nil {
		return t.composite.matches(node, imports)
	}
	if paren, ok := node.(*dst.ParenExpr); ok {
		return t.matches(paren.X, imports)
	}
	switch n := node.(type) {
	case *dst.Ident:
		return !t.pointer && t.importPath == n.Path && t.name == n.Name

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
		return t.pointer && inner.matches(n.X, imports)

	case *dst.IndexExpr:
		// Generic type with a single type parameter (e.g. Seq[T]).
		return !t.pointer && t.matches(n.X, imports)

	case *dst.IndexListExpr:
		// Generic type with multiple type parameters (e.g. Map[K, V]).
		return !t.pointer && t.matches(n.X, imports)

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
	if fields == nil || len(fields.List) == 0 {
		return false, nil
	}
	tn, err := parseTypeName(typeStr)
	if err != nil {
		return false, err
	}
	for _, field := range fields.List {
		if tn.matches(field.Type, imports) {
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
	tn, err := parseTypeName(typeStr)
	if err != nil {
		return false, err
	}
	return tn.matches(node, imports), nil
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
// imported package within file (its explicit alias, its resolved package name,
// or its guessed default package name when unaliased) to that package's real
// import path.
//
// When two imports of different paths map to the same local identifier,
// authoritative names (explicit aliases or non-empty resolvedNames entries)
// take precedence over guessed default names. If two imports at the same
// confidence level map different paths to the same identifier, that identifier
// is ambiguous and omitted from the returned map, so a rule that names it
// matches nothing. Duplicate imports of the same path are preserved.
//
// resolvedNames maps an import path to a package name. Pass nil, leave a
// path out, or map it to an empty string to use a guess instead. A live
// package lookup here would be too costly.
// Best to be used when matching existing code.
//
// Returns nil when file is nil.
func ImportAliasMap(file *dst.File, resolvedNames map[string]string) map[string]string {
	return importAliasMap(file, resolvedNames, true)
}

// ResolvedImportAliasMap builds the same map as ImportAliasMap, but omits any
// unaliased import whose package name is not in resolvedNames. Colliding
// aliases for different import paths are omitted as in ImportAliasMap.
// Best to be used when generating new code.
// Returns nil when file is nil.
func ResolvedImportAliasMap(file *dst.File, resolvedNames map[string]string) map[string]string {
	return importAliasMap(file, resolvedNames, false)
}

// GoASTImportAliasMap is the go/ast counterpart of ImportAliasMap. It returns
// the local-identifier -> import-path map (with the same collision handling as
// ImportAliasMap), the set of all imported paths in file (including blank, dot,
// and colliding imports), and the set of paths file dot-imports, avoiding DST
// decoration when only import inspection is needed.
//
//nolint:revive // confusing-results conflicts with nonamedreturns
func GoASTImportAliasMap(
	file *goast.File,
	resolvedNames map[string]string,
) (map[string]string, map[string]bool, map[string]bool) {
	if file == nil {
		return nil, nil, nil
	}
	builder := newAliasMapBuilder(len(file.Imports))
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
		builder.add(entry)
	}
	return builder.aliases, imported, dotImported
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
	path     string
	alias    string
	resolved bool // true for an explicit alias or a non-empty resolved package name.
}

// aliasState tracks one local identifier through map construction.
// aliasResolvedConflict is terminal. aliasGuessedConflict accepts a later
// resolved entry, but no further guessed entry.
type aliasState uint8

const (
	aliasUnseen aliasState = iota
	aliasGuessed
	aliasGuessedConflict
	aliasResolved
	aliasResolvedConflict
)

type aliasMapBuilder struct {
	aliases map[string]string
	state   map[string]aliasState
}

func newAliasMapBuilder(capacity int) aliasMapBuilder {
	return aliasMapBuilder{
		aliases: make(map[string]string, capacity),
		state:   make(map[string]aliasState, capacity),
	}
}

func (b *aliasMapBuilder) add(entry importEntry) {
	if entry.alias == "" {
		return
	}
	if entry.resolved {
		b.addResolved(entry)
		return
	}
	b.addGuessed(entry)
}

func (b *aliasMapBuilder) addResolved(entry importEntry) {
	switch b.state[entry.alias] {
	case aliasUnseen, aliasGuessed, aliasGuessedConflict:
		b.aliases[entry.alias] = entry.path
		b.state[entry.alias] = aliasResolved
	case aliasResolved:
		if b.aliases[entry.alias] != entry.path {
			delete(b.aliases, entry.alias)
			b.state[entry.alias] = aliasResolvedConflict
		}
	case aliasResolvedConflict:
	}
}

func (b *aliasMapBuilder) addGuessed(entry importEntry) {
	switch b.state[entry.alias] {
	case aliasUnseen:
		b.aliases[entry.alias] = entry.path
		b.state[entry.alias] = aliasGuessed
	case aliasGuessed:
		if b.aliases[entry.alias] != entry.path {
			delete(b.aliases, entry.alias)
			b.state[entry.alias] = aliasGuessedConflict
		}
	case aliasGuessedConflict, aliasResolved, aliasResolvedConflict:
	}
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
	resolved := false
	if name := resolvedNames[path]; name != "" {
		alias = name
		resolved = true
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
	return importEntry{path: path, alias: alias, resolved: resolved}, true
}

func importAliasMap(file *dst.File, resolvedNames map[string]string, allowGuess bool) map[string]string {
	if file == nil {
		return nil
	}
	specs := importSpecs(file)

	builder := newAliasMapBuilder(len(specs))
	for _, imp := range specs {
		if imp.Path == nil {
			continue
		}
		var explicitName string
		if imp.Name != nil {
			explicitName = imp.Name.Name
		}
		entry, ok := parseImportEntry(imp.Path.Value, explicitName, resolvedNames, allowGuess)
		if !ok {
			continue
		}
		builder.add(entry)
	}
	return builder.aliases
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
