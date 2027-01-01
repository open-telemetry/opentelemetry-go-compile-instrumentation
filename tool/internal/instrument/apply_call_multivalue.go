// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"
	"fmt"
	goast "go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"slices"
	"strconv"
	"unicode"
	"unicode/utf8"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/rule"
)

// multiValueParamPrefix starts the names of the parameters of the function
// literal that appendArgsAfterMultiValue generates.
const multiValueParamPrefix = "otelcArg"

// soleCallArg is what type-checking found for a call whose only argument is
// itself a call, such as f(g()).
type soleCallArg struct {
	// callee is the signature of the called function, instantiated when the
	// function is generic. It is nil when it is unknown.
	callee *types.Signature
	// results holds the results of the argument call when there are two or
	// more of them. It is nil for an argument with one value.
	results *types.Tuple
}

// recordSoleCallArg records the types of call when its only argument is a
// call. Nothing is recorded when the type of the argument is unknown.
func (pi *methodCallPackageInfo) recordSoleCallArg(fset *token.FileSet, call *goast.CallExpr, info *types.Info) {
	if len(call.Args) != 1 || call.Ellipsis.IsValid() {
		return
	}
	if _, isCall := goast.Unparen(call.Args[0]).(*goast.CallExpr); !isCall {
		return
	}
	arg := soleCallArg{}
	switch t := info.TypeOf(call.Args[0]).(type) {
	case nil:
		return
	case *types.Basic:
		if t.Kind() == types.Invalid {
			return
		}
	case *types.Tuple:
		if t.Len() <= 1 {
			return
		}
		arg.results = t
	}
	arg.callee, _ = info.TypeOf(call.Fun).(*types.Signature)
	pos := fset.Position(call.Lparen)
	pi.soleCallArgs[methodCallPosition{file: pos.Filename, line: pos.Line, col: pos.Column}] = arg
}

// soleCallArg returns what type-checking found for the only argument of call,
// and whether it found anything.
func (ft *funcTypes) soleCallArg(call *dst.CallExpr) (soleCallArg, bool) {
	if ft == nil || ft.info == nil || ft.parser == nil {
		return soleCallArg{}, false
	}
	pos := ft.parser.Lparen(call)
	if pos.Filename == "" {
		return soleCallArg{}, false
	}
	arg, found := ft.info.soleCallArgs[methodCallPosition{file: pos.Filename, line: pos.Line, col: pos.Column}]
	return arg, found
}

// hasSoleCallArg reports whether call has one argument, not spread, that is
// a call, such as f(g()). Only such an argument can return several values.
func hasSoleCallArg(call *dst.CallExpr) bool {
	if len(call.Args) != 1 || call.Ellipsis {
		return false
	}
	arg := call.Args[0]
	for {
		paren, isParen := arg.(*dst.ParenExpr)
		if !isParen {
			break
		}
		arg = paren.X
	}
	_, isCall := arg.(*dst.CallExpr)
	return isCall
}

// needsTypesForAppendArgs reports whether a function_call or method_call rule
// with append_args matches a call that hasSoleCallArg accepts, in one of the
// files of file2rules. Only then does the rule need type information, to
// tell whether that argument returns several values. A method_call rule
// needs this just as much as a function_call rule: appendArgsAfterMultiValue
// rejects a method_call whose only argument returns several values instead
// of silently appending to it, and it can only tell when the call's argument
// count matches if soleCallArgs was actually populated for it. The check
// reads the files again and compares the function name only, so it can
// report true for a call that the rule does not match.
func needsTypesForAppendArgs(file2rules map[string][]rule.InstRule) bool {
	for file, rules := range file2rules {
		funcNames := make(map[string]bool)
		for _, r := range rules {
			cr, ok := r.(*rule.InstCallRule)
			if !ok || len(cr.AppendArgs) == 0 {
				continue
			}
			if cr.FunctionCall != "" || cr.MethodCall != "" {
				funcNames[cr.FuncName] = true
			}
		}
		if len(funcNames) > 0 && fileHasSoleCallArg(file, funcNames) {
			return true
		}
	}
	return false
}

// fileHasSoleCallArg reports whether file holds a call of the form
// x.Name(g()), x.Name[T](g()), or the unqualified Name(g()) (a dot-imported
// function, or a method value assigned locally), with Name in funcNames, for
// any amount of parenthesizing of the callee, such as (x.Name)(g()). A file
// that cannot be read or parsed reports true, so that type-checking runs and
// reports the problem.
func fileHasSoleCallArg(file string, funcNames map[string]bool) bool {
	src, err := os.ReadFile(file)
	if err != nil {
		return true
	}
	astFile, err := parser.ParseFile(token.NewFileSet(), file, src, parser.SkipObjectResolution)
	if err != nil {
		return true
	}
	found := false
	goast.Inspect(astFile, func(node goast.Node) bool {
		if found {
			return false
		}
		call, ok := node.(*goast.CallExpr)
		if !ok || len(call.Args) != 1 || call.Ellipsis.IsValid() {
			return true
		}
		if _, isCall := goast.Unparen(call.Args[0]).(*goast.CallExpr); !isCall {
			return true
		}
		fun := goast.Unparen(call.Fun)
		switch f := fun.(type) {
		case *goast.IndexExpr:
			fun = goast.Unparen(f.X)
		case *goast.IndexListExpr:
			fun = goast.Unparen(f.X)
		}
		switch f := fun.(type) {
		case *goast.SelectorExpr:
			found = funcNames[f.Sel.Name]
		case *goast.Ident:
			found = funcNames[f.Name]
		}
		return true
	})
	return found
}

type multiValueWrapResult struct {
	wrapped bool
	inner   *dst.CallExpr
}

// appendArgsAfterMultiValue appends newArgs to call when its only argument is
// a call that returns several values. Go accepts such an argument only alone,
// so call becomes a call of a function literal that takes the values and
// calls the original function with them and newArgs:
//
//	lib.New(defaults())
//
// becomes
//
//	func(otelcArg0 lib.Option, otelcArg1 lib.Option) *lib.Client {
//		return lib.New(otelcArg0, otelcArg1, newArgs...)
//	}(defaults())
//
// The parameters have the types of the parameters of the called function,
// and the literal returns its results. defaults() stays the argument of call,
// so it is still evaluated where it was, also in a go or defer statement. In
// such a statement, newArgs are evaluated when the literal runs. The
// generated code calls no builtin function. It names only the types in the
// signature of the called function, and imports the packages of those types
// that the file does not import.
//
// It reports wrapped=false, and changes nothing, when the argument has one
// value or type information about it is missing. The caller then appends
// newArgs to the call as written. When the argument returned several values,
// the compiler reports the call, so the build cannot silently change.
func (ip *instrumentPhase) appendArgsAfterMultiValue(
	ctx context.Context,
	r *rule.InstCallRule,
	root *dst.File,
	match matchedCall,
	newArgs []dst.Expr,
) (multiValueWrapResult, error) {
	call := match.call
	if !hasSoleCallArg(call) {
		return multiValueWrapResult{}, nil
	}
	ft := ip.fileTypes()
	arg, found := ft.soleCallArg(call)
	if !found {
		ip.Debug("append_args: no type information for the only argument of the call, "+
			"appending as if it returns one value", "rule", r.Name)
		return multiValueWrapResult{}, nil
	}
	if arg.results == nil {
		return multiValueWrapResult{}, nil
	}
	if r.MethodCall != "" {
		return multiValueWrapResult{}, ip.withCallPosition(ex.Newf(
			"append_args cannot add arguments to a method call whose only argument returns %d values; "+
				"use replace with {{ .CallReceiver }} instead", arg.results.Len()), r, call)
	}

	namer := newTypeNamer(ft, root, ip.importConfig.ImportMap)
	params, results, err := multiValueWrapperTypes(arg, namer)
	if err != nil {
		return multiValueWrapResult{}, ip.withCallPosition(err, r, call)
	}
	if err = match.enclosing.checkShadowing(namer.used, call); err != nil {
		return multiValueWrapResult{}, ip.withCallPosition(err, r, call)
	}
	if err = ip.addRuleImports(ctx, root, namer.newImports, r.Name); err != nil {
		return multiValueWrapResult{}, err
	}

	return multiValueWrapResult{wrapped: true, inner: wrapMultiValueCall(call, params, results, newArgs)}, nil
}

// multiValueWrapperTypes returns the parameter and result types of the
// function literal for arg, written by namer. A parameter has the type of the
// parameter of arg.callee that receives the value, or of its elements for a
// variadic parameter.
//
//nolint:revive // nonamedreturns conflicts with confusing-results
func multiValueWrapperTypes(arg soleCallArg, namer *typeNamer) ([]dst.Expr, []dst.Expr, error) {
	sig := arg.callee
	if sig == nil {
		return nil, nil, ex.Newf("append_args: the only argument of the call returns %d values, "+
			"but the type of the called function is unknown", arg.results.Len())
	}
	if sig.TypeParams().Len() > 0 {
		return nil, nil, ex.Newf("append_args: the only argument of the call returns %d values, "+
			"but the called function %s is not instantiated", arg.results.Len(), sig)
	}

	fixed := sig.Params().Len()
	var variadicElem types.Type
	if sig.Variadic() {
		fixed--
		slice, isSlice := sig.Params().At(fixed).Type().Underlying().(*types.Slice)
		if !isSlice {
			return nil, nil, ex.Newf("append_args: unexpected variadic parameter type %s",
				sig.Params().At(fixed).Type())
		}
		variadicElem = slice.Elem()
	}
	n := arg.results.Len()
	if n < fixed || (variadicElem == nil && n != fixed) {
		return nil, nil, ex.Newf("append_args: the only argument of the call returns %d values, "+
			"which do not match the parameters of %s", n, sig)
	}

	params := make([]dst.Expr, n)
	for i := range n {
		typ := variadicElem
		if i < fixed {
			typ = sig.Params().At(i).Type()
		}
		expr, err := namer.expr(typ)
		if err != nil {
			return nil, nil, ex.Wrapf(err, "append_args: writing the type of value %d of the only argument", i)
		}
		params[i] = expr
	}
	results := make([]dst.Expr, sig.Results().Len())
	for i := range results {
		expr, err := namer.expr(sig.Results().At(i).Type())
		if err != nil {
			return nil, nil, ex.Wrapf(err, "append_args: writing the type of result %d of the called function", i)
		}
		results[i] = expr
	}
	return params, results, nil
}

// wrapMultiValueCall changes call, f(g()), into a call of a function literal
// with the parameters params and the results results. The literal calls f
// with its parameters followed by newArgs. call keeps its argument g(), and
// the literal takes over call.Fun, with any type arguments written in it.
func wrapMultiValueCall(call *dst.CallExpr, params, results, newArgs []dst.Expr) *dst.CallExpr {
	fields := make([]*dst.Field, len(params))
	innerArgs := make([]dst.Expr, 0, len(params)+len(newArgs))
	for i, typ := range params {
		name := multiValueParamPrefix + strconv.Itoa(i)
		fields[i] = &dst.Field{Names: []*dst.Ident{dst.NewIdent(name)}, Type: typ}
		innerArgs = append(innerArgs, dst.NewIdent(name))
	}
	innerArgs = append(innerArgs, newArgs...)
	inner := &dst.CallExpr{Fun: call.Fun, Args: innerArgs}

	funcType := &dst.FuncType{Func: true, Params: &dst.FieldList{List: fields}}
	var body dst.Stmt = &dst.ExprStmt{X: inner}
	if len(results) > 0 {
		resultFields := make([]*dst.Field, len(results))
		for i, typ := range results {
			resultFields[i] = &dst.Field{Type: typ}
		}
		funcType.Results = &dst.FieldList{List: resultFields}
		body = &dst.ReturnStmt{Results: []dst.Expr{inner}}
	}

	call.Fun = &dst.FuncLit{Type: funcType, Body: &dst.BlockStmt{List: []dst.Stmt{body}}}
	return inner
}

// typeNamer writes go/types types as type expressions of the file being
// instrumented. A type of a package that the file does not import gets a new
// import, with a name that starts with "otelc".
type typeNamer struct {
	local *types.Package
	// names maps the import path of each package that the file imports to
	// its name in the file, "" for a dot import.
	names map[string]string
	// taken holds the names that a new import must not use.
	taken map[string]bool
	// sourcePaths maps a resolved import path to the path that the source
	// imports, from the importmap of the build.
	sourcePaths map[string]string
	lookup      func(path string) *types.Package
	// newImports holds the imports to add to the file: alias -> path.
	newImports map[string]string
	// used holds the package names that the written types use.
	used map[string]bool
}

func newTypeNamer(ft *funcTypes, root *dst.File, importMap map[string]string) *typeNamer {
	n := &typeNamer{
		local:       ft.lookupPackage(""),
		names:       make(map[string]string),
		taken:       make(map[string]bool),
		sourcePaths: make(map[string]string, len(importMap)),
		lookup:      ft.lookupPackage,
		newImports:  make(map[string]string),
		used:        make(map[string]bool),
	}
	for source, resolved := range importMap {
		n.sourcePaths[resolved] = source
	}
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.IMPORT {
			continue
		}
		for _, spec := range genDecl.Specs {
			n.addImportSpec(spec)
		}
	}
	return n
}

// addImportSpec records the name of the package that spec imports.
func (n *typeNamer) addImportSpec(spec dst.Spec) {
	imp, ok := spec.(*dst.ImportSpec)
	if !ok || imp.Path == nil {
		return
	}
	path, err := strconv.Unquote(imp.Path.Value)
	if err != nil {
		return
	}
	var name string
	switch {
	case imp.Name != nil && imp.Name.Name == "_":
		return
	case imp.Name != nil && imp.Name.Name == ".":
		name = ""
	case imp.Name != nil:
		name = imp.Name.Name
	default:
		pkg := n.lookup(path)
		if pkg == nil {
			return
		}
		name = pkg.Name()
	}
	if name != "" {
		n.taken[name] = true
	}
	for _, p := range []string{path, n.resolvedPath(path)} {
		if _, seen := n.names[p]; !seen {
			n.names[p] = name
		}
	}
}

// resolvedPath returns the path that the build resolves the source import
// path to.
func (n *typeNamer) resolvedPath(path string) string {
	for resolved, source := range n.sourcePaths {
		if source == path {
			return resolved
		}
	}
	return path
}

// expr returns a type expression for t, or an error when code in the file
// cannot write t, for example when t uses an unexported type of another
// package.
func (n *typeNamer) expr(t types.Type) (dst.Expr, error) {
	if part := n.unwritable(t); part != "" {
		return nil, ex.Newf("cannot write the type %s in package %s: %s is not accessible",
			t, n.localPath(), part)
	}
	expr, err := parseGoTypeExpression(types.TypeString(t, n.qualifier))
	if err != nil {
		return nil, ex.Wrapf(err, "writing the type %s", t)
	}
	return expr, nil
}

func (n *typeNamer) localPath() string {
	if n.local == nil {
		return "<unknown>"
	}
	return n.local.Path()
}

// qualifier returns the name of pkg in the file, and adds an import for a
// package that the file does not import.
func (n *typeNamer) qualifier(pkg *types.Package) string {
	if pkg == nil || (n.local != nil && pkg.Path() == n.local.Path()) {
		return ""
	}
	if name, found := n.names[pkg.Path()]; found {
		if name != "" {
			n.used[name] = true
		}
		return name
	}
	name := n.newImportName(pkg.Name())
	path := pkg.Path()
	if source, found := n.sourcePaths[path]; found {
		path = source
	}
	n.names[pkg.Path()] = name
	n.taken[name] = true
	n.newImports[name] = path
	n.used[name] = true
	return name
}

// newImportName returns a name, not used yet in the package and the file,
// for a new import of a package named pkgName.
func (n *typeNamer) newImportName(pkgName string) string {
	first, size := utf8.DecodeRuneInString(pkgName)
	base := "otelc" + string(unicode.ToUpper(first)) + pkgName[size:]
	name := base
	for i := 2; n.nameTaken(name); i++ {
		name = base + strconv.Itoa(i)
	}
	return name
}

func (n *typeNamer) nameTaken(name string) bool {
	if n.taken[name] || types.Universe.Lookup(name) != nil {
		return true
	}
	return n.local != nil && n.local.Scope().Lookup(name) != nil
}

// unwritable returns the part of t that code in the local package cannot
// write, or "" when it can write all of t.
func (n *typeNamer) unwritable(t types.Type) string {
	if part := n.unwritableItself(t); part != "" {
		return part
	}
	for _, inner := range innerTypes(t) {
		if part := n.unwritable(inner); part != "" {
			return part
		}
	}
	return ""
}

// unwritableItself is like unwritable, without the types that t is built
// from.
func (n *typeNamer) unwritableItself(t types.Type) string {
	switch t := t.(type) {
	case *types.Basic:
		if t.Kind() == types.UnsafePointer || t.Kind() == types.Invalid || t.Info()&types.IsUntyped != 0 {
			return t.String()
		}
	case *types.Named:
		if !n.accessible(t.Obj()) {
			return t.Obj().Pkg().Path() + "." + t.Obj().Name()
		}
	case *types.Alias:
		if !n.accessible(t.Obj()) {
			return t.Obj().Pkg().Path() + "." + t.Obj().Name()
		}
	case *types.Struct:
		for field := range t.Fields() {
			if !n.accessible(field) {
				return fmt.Sprintf("the field %s of %s", field.Name(), t)
			}
		}
	case *types.Interface:
		for method := range t.ExplicitMethods() {
			if !n.accessible(method) {
				return fmt.Sprintf("the method %s of %s", method.Name(), t)
			}
		}
	case *types.TypeParam, *types.Pointer, *types.Slice, *types.Array, *types.Chan, *types.Map,
		*types.Signature, *types.Union:
		// Only the types that these are built from can be unwritable. A type
		// parameter is one of the function that holds the call, so it is in
		// scope.
	default:
		return t.String()
	}
	return ""
}

// innerTypes returns the types that t is built from. The underlying type of
// a named type is not one of them: the name is written instead.
func innerTypes(t types.Type) []types.Type {
	var inner []types.Type
	switch t := t.(type) {
	case *types.Named:
		inner = slices.Collect(t.TypeArgs().Types())
	case *types.Alias:
		inner = slices.Collect(t.TypeArgs().Types())
	case *types.Pointer:
		inner = []types.Type{t.Elem()}
	case *types.Slice:
		inner = []types.Type{t.Elem()}
	case *types.Array:
		inner = []types.Type{t.Elem()}
	case *types.Chan:
		inner = []types.Type{t.Elem()}
	case *types.Map:
		inner = []types.Type{t.Key(), t.Elem()}
	case *types.Signature:
		for v := range t.Params().Variables() {
			inner = append(inner, v.Type())
		}
		for v := range t.Results().Variables() {
			inner = append(inner, v.Type())
		}
	case *types.Struct:
		for field := range t.Fields() {
			inner = append(inner, field.Type())
		}
	case *types.Interface:
		for method := range t.ExplicitMethods() {
			inner = append(inner, method.Type())
		}
		inner = append(inner, slices.Collect(t.EmbeddedTypes())...)
	case *types.Union:
		for term := range t.Terms() {
			inner = append(inner, term.Type())
		}
	}
	return inner
}

// accessible reports whether code in the local package can refer to obj.
func (n *typeNamer) accessible(obj types.Object) bool {
	if obj.Pkg() == nil || obj.Exported() {
		return true
	}
	return n.local != nil && obj.Pkg().Path() == n.local.Path()
}
