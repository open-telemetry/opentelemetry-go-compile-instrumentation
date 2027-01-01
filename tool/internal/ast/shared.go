// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ast

import (
	"go/format"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"github.com/dave/dst"
	"github.com/dave/dst/decorator"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

func findFuncDecls(root *dst.File, lambda func(*dst.FuncDecl) bool) []*dst.FuncDecl {
	funcDecls := listFuncDecls(root)

	// The function with receiver and the function without receiver may have
	// the same name, so they need to be classified into the same name
	found := make([]*dst.FuncDecl, 0)
	for _, funcDecl := range funcDecls {
		if lambda(funcDecl) {
			found = append(found, funcDecl)
		}
	}
	return found
}

func FindFuncDeclWithoutRecv(root *dst.File, funcName string) *dst.FuncDecl {
	decls := findFuncDecls(root, func(funcDecl *dst.FuncDecl) bool {
		return funcDecl.Name.Name == funcName && !HasReceiver(funcDecl)
	})

	if len(decls) == 0 {
		return nil
	}
	return decls[0]
}

// stripGenericTypes extracts the base type name from a receiver expression,
// handling both generic and non-generic types.
// For example:
// - *MyStruct -> *MyStruct
// - MyStruct -> MyStruct
// - *GenStruct[T] -> *GenStruct
// - GenStruct[T] -> GenStruct
func stripGenericTypes(recvTypeExpr dst.Expr) string {
	switch expr := recvTypeExpr.(type) {
	case *dst.StarExpr: // func (*Recv), func (*Recv[T]), or func (*(Recv))
		// Recurse into the pointed-to expression so pointer receivers compose
		// with every other shape, parenthesised forms included. A base that is
		// itself unrecognised yields "" rather than a bare "*".
		if inner := stripGenericTypes(expr.X); inner != "" {
			return "*" + inner
		}
	case *dst.ParenExpr: // func ((Recv)), func ((*Recv)), or func ((Recv[T]))
		// Go permits parenthesised receiver types; unwrap and reuse the same
		// rules. gofmt removes these parentheses, so they are rare, but the
		// parser still produces them for unformatted dependency source.
		return stripGenericTypes(expr.X)
	case *dst.Ident: // func (Recv)
		return expr.Name
	case *dst.IndexExpr:
		// Generic value receiver with single type param: GenStruct[T]
		if baseIdent, ok := expr.X.(*dst.Ident); ok {
			return baseIdent.Name
		}
	case *dst.IndexListExpr:
		// Generic value receiver with multiple type params: GenStruct[T, U]
		if baseIdent, ok := expr.X.(*dst.Ident); ok {
			return baseIdent.Name
		}
	}
	return ""
}

// findFuncDeclsNamed finds every declaration named funcName with receiver recv.
// When reason is non-nil and a declaration has the name but not the receiver,
// it is set to "receiver_mismatch".
func findFuncDeclsNamed(root *dst.File, funcName, recv string, reason *string) []*dst.FuncDecl {
	return findFuncDecls(root, func(funcDecl *dst.FuncDecl) bool {
		if reason != nil && funcDecl.Name.Name == funcName {
			*reason = "receiver_mismatch"
		}
		// Receiver type is ignored, match func name only
		name := funcDecl.Name.Name
		if recv == "" {
			return name == funcName && !HasReceiver(funcDecl)
		}
		// Receiver type is specified, but target function does not have receiver
		// That's not what we want
		if !HasReceiver(funcDecl) {
			return false
		}

		// Receiver type is specified, and target function has receiver
		// Match both func name and receiver type
		recvTypeExpr := funcDecl.Recv.List[0].Type
		baseType := stripGenericTypes(recvTypeExpr)

		// A receiver shape stripGenericTypes does not recognise is one this rule
		// cannot be selecting, so treat it as no match rather than ending the
		// whole build. The parenthesised and pointer forms are handled above;
		// this guards any remaining shape, for example a qualified receiver from
		// source that would not itself compile, without aborting on an unrelated
		// function.
		if baseType == "" {
			return false
		}

		return baseType == recv && name == funcName
	})
}

// FindFuncDecl finds the function declaration targeted by r, including
// name, receiver, and optional signature-filter matching.
//
// resolvedNames maps an import path to a package name. Pass nil when
// none is available.
//
// The returned bool reports whether a matching declaration was found. It is
// false both when no declaration matches r's function name and receiver, and
// when a declaration is found but does not satisfy r's signature filters. When
// the bool is false, the returned function declaration is nil.
func FindFuncDecl[R rule.InstFuncRule | rule.InstRawRule | rule.FilterDef](
	root *dst.File,
	r *R,
	resolvedNames map[string]string,
) (*dst.FuncDecl, bool, error) {
	return FindFuncDeclReporting(root, r, resolvedNames, nil)
}

// FindFuncDeclReporting uses the same matcher and optionally reports its rejection reason.
// An empty reason means the declaration matched. Errors remain build errors.
// When several declarations match, the first one is returned.
func FindFuncDeclReporting[R rule.InstFuncRule | rule.InstRawRule | rule.FilterDef](
	root *dst.File, r *R, resolvedNames map[string]string, reason *string,
) (*dst.FuncDecl, bool, error) {
	decls, err := FindFuncDeclsReporting(root, r, resolvedNames, reason)
	if err != nil || len(decls) == 0 {
		return nil, false, err
	}
	return decls[0], true, nil
}

// FindFuncDeclsReporting returns every declaration of root that r targets, in
// source order. A file can declare the same function name more than once only
// for init, which Go allows any number of times per package.
//
// It reports its rejection reason like FindFuncDeclReporting does.
func FindFuncDeclsReporting[R rule.InstFuncRule | rule.InstRawRule | rule.FilterDef](
	root *dst.File, r *R, resolvedNames map[string]string, reason *string,
) ([]*dst.FuncDecl, error) {
	var (
		funcName string
		recv     string
		funcRule *rule.InstFuncRule
	)
	switch rr := any(r).(type) {
	case *rule.InstFuncRule:
		funcName = rr.Func
		recv = rr.Recv
		funcRule = rr
	case *rule.InstRawRule:
		funcName = rr.Func
		recv = rr.Recv
		funcRule = rawRuleFilters(rr)
	case *rule.FilterDef:
		funcName = rr.HasFunc
		recv = rr.HasRecv
	}

	if reason != nil {
		*reason = "function_not_found"
	}
	named := findFuncDeclsNamed(root, funcName, recv, reason)
	if len(named) == 0 {
		return nil, nil
	}

	if reason != nil {
		*reason = ""
	}
	if funcRule == nil {
		return named, nil
	}

	matched := make([]*dst.FuncDecl, 0, len(named))
	for _, funcDecl := range named {
		ok, err := funcDeclMatchesFilters(funcDecl, funcRule, root, resolvedNames)
		if err != nil {
			return nil, err
		}
		if ok {
			matched = append(matched, funcDecl)
		}
	}
	if len(matched) == 0 && reason != nil {
		*reason = "signature_mismatch"
	}
	return matched, nil
}

// rawRuleFilters returns an InstFuncRule that holds only the signature
// sub-filters of r. InstRawRule carries the same signature sub-filters as
// InstFuncRule, so the InstFuncRule matcher checks them too.
func rawRuleFilters(r *rule.InstRawRule) *rule.InstFuncRule {
	return &rule.InstFuncRule{
		Signature:         r.Signature,
		SignatureContains: r.SignatureContains,
		Result:            r.Result,
		LastResult:        r.LastResult,
		Param:             r.Param,
	}
}

// FuncBody is a function body that a rule can inject code into. Exactly one
// of Decl and Lit is set. Enclosing is the top-level declaration that holds
// Lit: a *dst.FuncDecl, or a *dst.GenDecl if Lit is outside any function (for
// example in a package-level var).
type FuncBody struct {
	Decl      *dst.FuncDecl
	Lit       *dst.FuncLit
	Enclosing dst.Decl
}

// OuterFunc returns the function declaration that b is, or the one that holds
// the function literal b is. It returns nil for a function literal outside
// any function.
func (b FuncBody) OuterFunc() *dst.FuncDecl {
	if b.Lit == nil {
		return b.Decl
	}
	funcDecl, _ := b.Enclosing.(*dst.FuncDecl)
	return funcDecl
}

// FindFuncBodiesReporting returns every function body of root that r targets,
// in source order, with an outer function before the literals it holds.
//
// A rule with func targets the declarations that FindFuncDeclsReporting
// returns. A rule without func targets every function declaration, method
// declaration, and function literal whose signature satisfies the rule's
// sub-filters, limited by its kind. A declaration without a body is skipped.
//
// It reports its rejection reason like FindFuncDeclReporting does.
func FindFuncBodiesReporting(
	root *dst.File, r *rule.InstRawRule, resolvedNames map[string]string, reason *string,
) ([]FuncBody, error) {
	if r.Func != "" {
		decls, err := FindFuncDeclsReporting(root, r, resolvedNames, reason)
		if err != nil {
			return nil, err
		}
		bodies := make([]FuncBody, 0, len(decls))
		for _, decl := range decls {
			bodies = append(bodies, FuncBody{Decl: decl})
		}
		return bodies, nil
	}

	filters := rawRuleFilters(r)
	imports := ImportAliasMap(root, resolvedNames)
	var (
		bodies     []FuncBody
		candidates int
		enclosing  dst.Decl
		err        error
	)
	visit := func(n dst.Node) bool {
		if err != nil {
			return false
		}
		var (
			body FuncBody
			ft   *dst.FuncType
		)
		switch fn := n.(type) {
		case *dst.FuncDecl:
			if !r.MatchesDecls() || fn.Body == nil {
				return true
			}
			body, ft = FuncBody{Decl: fn}, fn.Type
		case *dst.FuncLit:
			if !r.MatchesLiterals() || isCgoCallWrapper(fn) {
				return true
			}
			body, ft = FuncBody{Lit: fn, Enclosing: enclosing}, fn.Type
		default:
			return true
		}
		candidates++
		var ok bool
		ok, err = funcTypeMatchesFilters(ft, filters, imports)
		if ok {
			bodies = append(bodies, body)
		}
		return err == nil
	}
	for _, decl := range root.Decls {
		enclosing = decl
		dst.Inspect(decl, visit)
	}
	if err != nil {
		return nil, err
	}
	if reason != nil {
		switch {
		case candidates == 0:
			*reason = "function_not_found"
		case len(bodies) == 0:
			*reason = "signature_mismatch"
		default:
			*reason = ""
		}
	}
	return bodies, nil
}

// isCgoCallWrapper reports whether lit is a function literal that cgo writes
// around a call to a C function, such as
// func() { _cgo0 := p; _cgoCheckPointer(_cgo0, nil); _Cfunc_f(_cgo0) }().
// Its last statement calls or returns a call to a _Cfunc_ or _C2func_
// function, which only cgo can declare. For a deferred C call, cgo writes a
// literal that returns such a wrapper, and that literal is one too. A C call
// in user code is written as (_Cfunc_f)(...), so user literals do not match.
func isCgoCallWrapper(lit *dst.FuncLit) bool {
	if lit.Body == nil || len(lit.Body.List) == 0 {
		return false
	}
	switch last := lit.Body.List[len(lit.Body.List)-1].(type) {
	case *dst.ExprStmt:
		return isCgoCall(last.X)
	case *dst.ReturnStmt:
		if len(last.Results) != 1 {
			return false
		}
		if inner, ok := last.Results[0].(*dst.FuncLit); ok {
			return isCgoCallWrapper(inner)
		}
		return isCgoCall(last.Results[0])
	}
	return false
}

// isCgoCall reports whether expr calls a _Cfunc_ or _C2func_ function by its
// bare name.
func isCgoCall(expr dst.Expr) bool {
	call, ok := expr.(*dst.CallExpr)
	if !ok {
		return false
	}
	fun, ok := call.Fun.(*dst.Ident)
	return ok && (strings.HasPrefix(fun.Name, "_Cfunc_") || strings.HasPrefix(fun.Name, "_C2func_"))
}

func listFuncDecls(root *dst.File) []*dst.FuncDecl {
	funcDecls := make([]*dst.FuncDecl, 0)
	for _, decl := range root.Decls {
		funcDecl, ok := decl.(*dst.FuncDecl)
		if !ok {
			continue
		}
		funcDecls = append(funcDecls, funcDecl)
	}
	return funcDecls
}

// findVarDecl finds a package-level variable declaration by name.
// Returns the enclosing GenDecl and the matching ValueSpec, or nil if not found.
func findVarDecl(root *dst.File, name string) (*dst.GenDecl, *dst.ValueSpec) {
	return findValueDecl(root, name, token.VAR)
}

// findConstDecl finds a package-level constant declaration by name.
// Returns the enclosing GenDecl and the matching ValueSpec, or nil if not found.
func findConstDecl(root *dst.File, name string) (*dst.GenDecl, *dst.ValueSpec) {
	return findValueDecl(root, name, token.CONST)
}

func findValueDecl(root *dst.File, name string, tok token.Token) (*dst.GenDecl, *dst.ValueSpec) {
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != tok {
			continue
		}
		for _, spec := range genDecl.Specs {
			valueSpec, ok1 := spec.(*dst.ValueSpec)
			if !ok1 {
				continue
			}
			for _, ident := range valueSpec.Names {
				if ident.Name == name {
					return genDecl, valueSpec
				}
			}
		}
	}
	return nil, nil
}

// findTypeDecl finds a package-level type declaration by name (any kind: struct, interface, alias, etc).
func findTypeDecl(root *dst.File, name string) *dst.GenDecl {
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.TYPE {
			continue
		}
		for _, spec := range genDecl.Specs {
			typeSpec, ok1 := spec.(*dst.TypeSpec)
			if ok1 && typeSpec.Name.Name == name {
				return genDecl
			}
		}
	}
	return nil
}

// TopLevelNames returns the set of package-level func (without receiver), var,
// const, and type names declared in root.
func TopLevelNames(root *dst.File) map[string]bool {
	names := make(map[string]bool, len(root.Decls))
	for _, decl := range root.Decls {
		switch d := decl.(type) {
		case *dst.FuncDecl:
			if !HasReceiver(d) && d.Name != nil {
				names[d.Name.Name] = true
			}
		case *dst.GenDecl:
			addGenDeclNames(names, d)
		}
	}
	return names
}

func addGenDeclNames(names map[string]bool, d *dst.GenDecl) {
	if d.Tok == token.VAR || d.Tok == token.CONST {
		for _, spec := range d.Specs {
			vs, ok := spec.(*dst.ValueSpec)
			if !ok {
				continue
			}
			for _, ident := range vs.Names {
				names[ident.Name] = true
			}
		}
		return
	}
	if d.Tok != token.TYPE {
		return
	}
	for _, spec := range d.Specs {
		if ts, ok := spec.(*dst.TypeSpec); ok && ts.Name != nil {
			names[ts.Name.Name] = true
		}
	}
}

// FindNamedDecl finds a package-level declaration by name and optional kind.
// kind may be "func", "var", "const", "type", or "" to match any.
// Returns the matched AST node (FuncDecl, ValueSpec, or GenDecl) or nil.
func FindNamedDecl(root *dst.File, name, kind string) dst.Node {
	switch kind {
	case "func":
		if n := FindFuncDeclWithoutRecv(root, name); n != nil {
			return n
		}
	case "var":
		if _, spec := findVarDecl(root, name); spec != nil {
			return spec
		}
	case "const":
		if _, spec := findConstDecl(root, name); spec != nil {
			return spec
		}
	case "type":
		if n := findTypeDecl(root, name); n != nil {
			return n
		}
	default:
		// Try all kinds, return first match
		if fn := FindFuncDeclWithoutRecv(root, name); fn != nil {
			return fn
		}
		if _, spec := findVarDecl(root, name); spec != nil {
			return spec
		}
		if _, spec := findConstDecl(root, name); spec != nil {
			return spec
		}
		if n := findTypeDecl(root, name); n != nil {
			return n
		}
	}
	return nil
}

func HasReceiver(fn *dst.FuncDecl) bool {
	return fn.Recv != nil && len(fn.Recv.List) > 0
}

func MakeUnusedIdent(ident *dst.Ident) *dst.Ident {
	ident.Name = IdentIgnore
	return ident
}

func IsUnusedIdent(ident *dst.Ident) bool {
	return ident.Name == IdentIgnore
}

func isStringLit(expr dst.Expr, val string) bool {
	lit, ok := expr.(*dst.BasicLit)
	if !ok {
		return false
	}
	str, err := strconv.Unquote(lit.Value)
	if err != nil {
		return false
	}
	return lit.Kind == token.STRING && str == val
}

func IsInterfaceType(t dst.Expr) bool {
	if _, ok := t.(*dst.InterfaceType); ok {
		return true
	}
	// "any" is the modern alias for interface{} (Go 1.18+), handle both
	ident, ok := t.(*dst.Ident)
	return ok && ident.Name == "any"
}

// IsEmptyInterfaceType reports whether t is an empty interface type
// (interface{} or the predeclared any identifier).
func IsEmptyInterfaceType(t dst.Expr) bool {
	if iface, ok := t.(*dst.InterfaceType); ok {
		return iface.Methods == nil || len(iface.Methods.List) == 0
	}
	return IsInterfaceType(t)
}

func IsEllipsis(t dst.Expr) bool {
	_, ok := t.(*dst.Ellipsis)
	return ok
}

// IsGenericTypeSpec reports whether ts declares type parameters.
func IsGenericTypeSpec(ts *dst.TypeSpec) bool {
	return ts != nil && ts.TypeParams != nil && len(ts.TypeParams.List) > 0
}

// ValidateInterfaceObject checks that obj is a non-generic, method-set
// interface type declaration and returns its underlying *types.Interface.
func ValidateInterfaceObject(obj types.Object, name string) (*types.Interface, error) {
	if _, isTypeName := obj.(*types.TypeName); !isTypeName {
		return nil, ex.Newf("%q is not a type", name)
	}
	iface, isInterface := obj.Type().Underlying().(*types.Interface)
	if !isInterface {
		return nil, ex.Newf("%q is not an interface type", name)
	}
	switch t := obj.Type().(type) {
	case *types.Named:
		if t.TypeParams().Len() > 0 {
			return nil, ex.Newf("%q is a generic interface type", name)
		}
	case *types.Alias:
		if t.TypeParams().Len() > 0 {
			return nil, ex.Newf("%q is a generic interface type", name)
		}
	}
	if !iface.IsMethodSet() {
		return nil, ex.Newf("%q is a type-constraint interface, not a method set", name)
	}
	return iface, nil
}

// StructDecl pairs a package-level struct TypeSpec with its StructType.
type StructDecl struct {
	Spec *dst.TypeSpec
	Type *dst.StructType
}

// FilterStructsImplementing returns the subset of decls whose package-level
// type in scope is valid, non-generic, and implements iface (by value or
// pointer receiver).
func FilterStructsImplementing(scope *types.Scope, decls []StructDecl, iface *types.Interface) []StructDecl {
	if scope == nil || iface == nil {
		return nil
	}
	matched := make([]StructDecl, 0, len(decls))
	for _, decl := range decls {
		obj := scope.Lookup(decl.Spec.Name.Name)
		if obj == nil {
			continue
		}
		typ := obj.Type()
		if !isValidTypesType(typ) {
			continue
		}
		if named, ok := typ.(*types.Named); ok && named.TypeParams().Len() > 0 {
			continue
		}
		if types.Implements(typ, iface) || types.Implements(types.NewPointer(typ), iface) {
			matched = append(matched, decl)
		}
	}
	return matched
}

func isValidTypesType(t types.Type) bool {
	if t == nil {
		return false
	}
	basic, isBasic := t.Underlying().(*types.Basic)
	return !isBasic || basic.Kind() != types.Invalid
}

// FindStructTypeSpecs returns every package-level defined struct type
// declaration in root matching exported (nil matches all, *true matches
// exported, *false matches unexported), in source order. Type aliases and
// blank type declarations are skipped.
func FindStructTypeSpecs(root *dst.File, exported *bool) []StructDecl {
	var decls []StructDecl
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.TYPE {
			continue
		}
		for _, spec := range genDecl.Specs {
			ts, tsOK := spec.(*dst.TypeSpec)
			if !tsOK || ts.Assign || ts.Name == nil || ts.Name.Name == "" || ts.Name.Name == IdentIgnore {
				continue
			}
			st, stOK := ts.Type.(*dst.StructType)
			if !stOK {
				continue
			}
			if exported != nil && token.IsExported(ts.Name.Name) != *exported {
				continue
			}
			decls = append(decls, StructDecl{Spec: ts, Type: st})
		}
	}
	return decls
}

// FindStructType returns the *dst.StructType declared under name, or nil if there
// is no such top-level type or the named type is not a struct (e.g. an interface,
// alias, or named non-struct type). Unlike findTypeDecl it resolves the specific
// spec by name, so it is correct for grouped `type ( ... )` blocks.
func FindStructType(root *dst.File, name string) *dst.StructType {
	_, st := FindStructTypeSpec(root, name)
	return st
}

// FindStructTypeSpec finds the package-level struct type name in root and
// returns its type spec and struct type. Both are nil when there is no such
// type or when it is not a struct.
func FindStructTypeSpec(root *dst.File, name string) (*dst.TypeSpec, *dst.StructType) {
	gen := findTypeDecl(root, name)
	if gen == nil {
		return nil, nil
	}
	for _, spec := range gen.Specs {
		ts, ok := spec.(*dst.TypeSpec)
		if !ok || ts.Name.Name != name {
			continue
		}
		st, ok := ts.Type.(*dst.StructType)
		if !ok {
			return nil, nil
		}
		return ts, st
	}
	return nil, nil
}

// funcDeclMatchesFilters reports whether funcDecl satisfies all signature
// sub-filters in r.  Returns true when no sub-filters are set.
//
// All non-empty filters are evaluated and must match (AND semantics).  Any
// combination of sub-filters is valid; they are checked in declaration order
// and evaluation stops at the first failure.
//
// Matching uses structural comparison of dst.Expr nodes (no type checker).
// For the scalar-type filters this means an exact type-name match rather than
// full interface-satisfaction checking.
//
// Qualified type names are resolved against imports, which maps the local
// identifier used at a use site to its real import path (see ImportAliasMap).
// Matching is therefore relative to the enclosing file's import declarations.
func funcDeclMatchesFilters(
	funcDecl *dst.FuncDecl,
	r *rule.InstFuncRule,
	root *dst.File,
	resolvedNames map[string]string,
) (bool, error) {
	if !hasSignatureFilters(r) {
		return true, nil
	}
	return funcTypeMatchesFilters(funcDecl.Type, r, ImportAliasMap(root, resolvedNames))
}

// hasSignatureFilters reports whether r sets any of the signature sub-filters
// that funcTypeMatchesFilters checks.
func hasSignatureFilters(r *rule.InstFuncRule) bool {
	return r.Signature != nil || r.SignatureContains != nil || r.Result != "" || r.LastResult != "" || r.Param != ""
}

// funcTypeMatchesFilters reports whether ft satisfies all signature
// sub-filters in r, as funcDeclMatchesFilters does. imports is the
// ImportAliasMap of the file that declares ft.
func funcTypeMatchesFilters(ft *dst.FuncType, r *rule.InstFuncRule, imports map[string]string) (bool, error) {
	if r.Signature != nil {
		ok, err := matchesExactSignature(ft, r.Signature, imports)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	if r.SignatureContains != nil {
		ok, err := matchesSignatureContains(ft, r.SignatureContains, imports)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	if r.Result != "" {
		ok, err := fieldListContainsType(ft.Results, r.Result, imports)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	if r.LastResult != "" {
		ok, err := matchesLastResult(ft.Results, r.LastResult, imports)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	if r.Param != "" {
		ok, err := fieldListContainsType(ft.Params, r.Param, imports)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

// matchesExactSignature returns true when funcType has exactly the parameter
// and result types listed in sig, compared field-by-field in order.
func matchesExactSignature(ft *dst.FuncType, sig *rule.FuncSignature, imports map[string]string) (bool, error) {
	ok, err := matchesFieldList(sig.Args, ft.Params, imports)
	if err != nil || !ok {
		return ok, err
	}
	return matchesFieldList(sig.Returns, ft.Results, imports)
}

// matchesFieldList returns true when expected type strings match the types in
// fields exactly (same count, same order).
// Multi-name fields (e.g. "a, b int") are expanded inline so each name maps
// to exactly one type slot — without cloning AST nodes.
func matchesFieldList(expected []string, fields *dst.FieldList, imports map[string]string) (bool, error) {
	if len(expected) == 0 {
		return fields == nil || len(fields.List) == 0, nil
	}
	var types []dst.Expr
	if fields != nil {
		for _, f := range fields.List {
			if len(f.Names) == 0 {
				types = append(types, f.Type)
			} else {
				for range f.Names {
					types = append(types, f.Type)
				}
			}
		}
	}
	if len(expected) != len(types) {
		return false, nil
	}
	for i, typeStr := range expected {
		tn, err := parseTypeName(typeStr)
		if err != nil {
			return false, err
		}
		if !tn.matches(types[i], imports) {
			return false, nil
		}
	}
	return true, nil
}

// matchesSignatureContains returns true when funcType contains any of the
// expected argument types among its parameters OR any of the expected return
// types among its results.
func matchesSignatureContains(ft *dst.FuncType, sig *rule.FuncSignature, imports map[string]string) (bool, error) {
	for _, expected := range sig.Args {
		ok, err := fieldListContainsType(ft.Params, expected, imports)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	for _, expected := range sig.Returns {
		ok, err := fieldListContainsType(ft.Results, expected, imports)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

// matchesLastResult returns true when the last entry in fields matches typeStr.
func matchesLastResult(fields *dst.FieldList, typeStr string, imports map[string]string) (bool, error) {
	if fields == nil || len(fields.List) == 0 {
		return false, nil
	}
	tn, err := parseTypeName(typeStr)
	if err != nil {
		return false, err
	}
	return tn.matches(fields.List[len(fields.List)-1].Type, imports), nil
}

// SplitMultiNameFields splits fields that have multiple names into separate fields.
// For example, a field like "a, b int" becomes two fields: "a int" and "b int".
func SplitMultiNameFields(fieldList *dst.FieldList) *dst.FieldList {
	if fieldList == nil {
		return nil
	}
	result := &dst.FieldList{List: []*dst.Field{}}
	for _, field := range fieldList.List {
		// Handle unnamed fields (e.g., embedded types) or fields with single/multiple names
		namesToProcess := field.Names
		if len(namesToProcess) == 0 {
			// For unnamed fields, create one field with no names
			namesToProcess = []*dst.Ident{nil}
		}

		for _, name := range namesToProcess {
			clonedType := util.AssertType[dst.Expr](dst.Clone(field.Type))

			var names []*dst.Ident
			if name != nil {
				clonedName := util.AssertType[*dst.Ident](dst.Clone(name))
				names = []*dst.Ident{clonedName}
			}

			newField := &dst.Field{
				Names: names,
				Type:  clonedType,
			}
			result.List = append(result.List, newField)
		}
	}
	return result
}

// RenderExpr renders expr back into Go source text.
func RenderExpr(expr dst.Expr) (string, error) {
	cloned := util.AssertType[dst.Expr](dst.Clone(expr))
	synthetic := &dst.File{
		Name: Ident("_"),
		Decls: []dst.Decl{
			&dst.FuncDecl{
				Name: Ident("_"),
				Type: &dst.FuncType{Params: &dst.FieldList{}},
				Body: &dst.BlockStmt{List: []dst.Stmt{&dst.ExprStmt{X: cloned}}},
			},
		},
	}

	restorer := decorator.NewRestorer()
	if _, err := restorer.RestoreFile(synthetic); err != nil {
		return "", ex.Wrapf(err, "failed to restore expression to source")
	}
	return RenderNode(restorer, cloned)
}

// RenderNode looks up node's restored counterpart in restorer and renders it
// back to Go source text.
func RenderNode(restorer *decorator.Restorer, node dst.Node) (string, error) {
	astNode, ok := restorer.Ast.Nodes[node]
	if !ok {
		return "", ex.New("failed to locate restored node")
	}
	var buf strings.Builder
	if err := format.Node(&buf, restorer.Fset, astNode); err != nil {
		return "", ex.Wrapf(err, "failed to format node")
	}
	return buf.String(), nil
}

// CallEnclosingStmts maps every *dst.CallExpr in root to the nearest dst.Stmt
// that contains it.
func CallEnclosingStmts(root *dst.File) map[*dst.CallExpr]dst.Stmt {
	v := &enclosingStmtVisitor{stmts: make(map[*dst.CallExpr]dst.Stmt)}
	dst.Walk(v, root)
	return v.stmts
}

// enclosingStmtVisitor implements dst.Visitor and tracks the current stack of
// enclosing statements while dst.Walk descends through the tree.
//
// dst.Walk calls Visit(node) on the way down through a node's children, and
// once those children are done, calls Visit(nil) exactly once.
type enclosingStmtVisitor struct {
	stmts  map[*dst.CallExpr]dst.Stmt
	stack  []dst.Stmt
	pushed []bool
}

func (v *enclosingStmtVisitor) Visit(node dst.Node) dst.Visitor {
	if node == nil {
		last := v.pushed[len(v.pushed)-1]
		v.pushed = v.pushed[:len(v.pushed)-1]
		if last {
			v.stack = v.stack[:len(v.stack)-1]
		}
		return nil
	}
	didPush := false
	if stmt, ok := node.(dst.Stmt); ok {
		v.stack = append(v.stack, stmt)
		didPush = true
	}
	v.pushed = append(v.pushed, didPush)
	if call, ok := node.(*dst.CallExpr); ok && len(v.stack) > 0 {
		v.stmts[call] = v.stack[len(v.stack)-1]
	}
	return v
}

// FileHasIgnoredCall reports whether root holds a call whose enclosing
// statement carries the given directive directly above it.
func FileHasIgnoredCall(root *dst.File, directive string) bool {
	for _, stmt := range CallEnclosingStmts(root) {
		if stmt != nil && HasLeadingDirective(stmt, directive) {
			return true
		}
	}
	return false
}

// FileHasIgnoredFunc reports whether root declares a function that carries
// the given directive directly above it and holds a call (see FuncHasCall).
func FileHasIgnoredFunc(root *dst.File, directive string) bool {
	for _, decl := range root.Decls {
		funcDecl, ok := decl.(*dst.FuncDecl)
		if ok && FuncLeadHasDirective(funcDecl, directive) && FuncHasCall(funcDecl) {
			return true
		}
	}
	return false
}

// FuncHasCall reports whether the body of funcDecl holds a call outside the
// function literals in it. The call of a literal, as in func() {...}(),
// counts, and so does a deferred call and a range statement, which can call
// an iterator function. A conversion that the syntax alone identifies (see
// IsSyntacticConversion) and the call that a go statement starts in a new
// goroutine do not count. The arguments of that call do, since they are
// evaluated before the goroutine starts. A call to a builtin function counts,
// since a local or package declaration can use the same name. A function
// declared without a body holds none.
func FuncHasCall(funcDecl *dst.FuncDecl) bool {
	if funcDecl.Body == nil {
		return false
	}
	found := false
	var visit func(node dst.Node) bool
	visit = func(node dst.Node) bool {
		if found {
			return false
		}
		switch node := node.(type) {
		case *dst.FuncLit:
			return false
		case *dst.RangeStmt:
			found = true
		case *dst.GoStmt:
			dst.Inspect(node.Call.Fun, visit)
			for _, arg := range node.Call.Args {
				dst.Inspect(arg, visit)
			}
			return false
		case *dst.CallExpr:
			found = !IsSyntacticConversion(node)
		}
		return !found
	}
	dst.Inspect(funcDecl.Body, visit)
	return found
}

// IsSyntacticConversion reports whether call is unambiguously a type
// conversion rather than a function call, based on syntax alone. A conversion
// whose target type is a named identifier (for example string(b) or int(x)) is
// indistinguishable from a call without type information and is not detected
// here.
func IsSyntacticConversion(call *dst.CallExpr) bool {
	switch call.Fun.(type) {
	case *dst.ArrayType, *dst.MapType, *dst.ChanType,
		*dst.StructType, *dst.InterfaceType, *dst.FuncType:
		return true
	default:
		return false
	}
}

// WithoutTypeArguments returns the generic function or type that expr
// instantiates, so pkg.Name[int] gives pkg.Name. Any other expression is
// returned unchanged.
func WithoutTypeArguments(expr dst.Expr) dst.Expr {
	switch e := expr.(type) {
	case *dst.IndexExpr:
		return e.X
	case *dst.IndexListExpr:
		return e.X
	default:
		return expr
	}
}

// UnwrapExpr strips any enclosing parentheses from expr, e.g. (foo()) -> foo().
func UnwrapExpr(expr dst.Expr) dst.Expr {
	for {
		paren, ok := expr.(*dst.ParenExpr)
		if !ok {
			return expr
		}
		expr = paren.X
	}
}

// AddressedCompositeLiterals returns the set of composite literals in root
// whose address is taken directly, as in &T{...} or &(T{...}).
func AddressedCompositeLiterals(root *dst.File) map[*dst.CompositeLit]bool {
	addressed := make(map[*dst.CompositeLit]bool)
	dst.Inspect(root, func(node dst.Node) bool {
		if u, ok := node.(*dst.UnaryExpr); ok && u.Op == token.AND {
			if lit, isLit := UnwrapExpr(u.X).(*dst.CompositeLit); isLit {
				addressed[lit] = true
			}
		}
		return true
	})
	return addressed
}
