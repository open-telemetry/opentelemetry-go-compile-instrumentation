// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"bufio"
	"context"
	"fmt"
	goast "go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/dave/dst"
	"github.com/dave/dst/dstutil"
	"golang.org/x/tools/go/gcexportdata"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/imports"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

// applyCallRule transforms function calls at call sites by wrapping them with
// instrumentation code according to the provided replacement template. It
// reports whether it changed root.
func (ip *instrumentPhase) applyCallRule(ctx context.Context, r *rule.InstCallRule, root *dst.File) (bool, error) {
	importAliases := ip.importAliasMap(root)
	dotImportedPaths := ast.DotImportedPaths(root)

	appendModified, appendedNodes, err := ip.applyCallAppendArgs(ctx, r, root, importAliases, dotImportedPaths)
	if err != nil {
		return false, err
	}

	var usedAliases map[string]bool
	replaceModified := false
	if r.Replace != "" {
		scope := ruleMatchScope{importAliases: importAliases, dotImportedPaths: dotImportedPaths}
		replaceModified, usedAliases, err = ip.applyCallReplace(ctx, r, root, scope, appendedNodes)
		if err != nil {
			return false, err
		}
	} else {
		usedAliases = mergeAliasMapValues(appendedNodes)
	}

	if !appendModified && !replaceModified {
		return false, nil
	}

	if err = ip.addRuleImports(ctx, root, selectedRuleImports(r.Imports, usedAliases), r.Name); err != nil {
		return false, err
	}
	ip.Debug("Apply call rule", "rule", r)

	return true, nil
}

// callEnclosure says which declaration and which function literal contain a
// call.
type callEnclosure struct {
	// funcDecl is the top-level function declaration that contains the call.
	// It is nil for a call in a package-level declaration, e.g. a variable
	// initializer.
	funcDecl *dst.FuncDecl
	// decl is the top-level declaration that contains the call.
	decl dst.Decl
	// lit is the innermost function literal around the call, or nil when the
	// call is not inside one. It can sit in funcDecl or in a package-level
	// declaration.
	lit *dst.FuncLit
}

// walkCallsWithEnclosingFunc visits every *dst.CallExpr in root and invokes fn
// with the call and the declaration and function literal that contain it. A
// call in a package-level variable initializer has no function declaration.
func walkCallsWithEnclosingFunc(root *dst.File, fn func(call *dst.CallExpr, enclosing callEnclosure) bool) {
	stopped := false
	for _, decl := range root.Decls {
		if stopped {
			return
		}
		funcDecl, _ := decl.(*dst.FuncDecl)
		var path []dst.Node
		dst.Inspect(decl, func(node dst.Node) bool {
			if stopped {
				return false
			}
			if node == nil {
				// dst.Inspect calls f(nil) after the children of a node
				// for which f returned true.
				path = path[:len(path)-1]
				return false
			}
			if call, ok := node.(*dst.CallExpr); ok {
				enclosing := callEnclosure{funcDecl: funcDecl, decl: decl, lit: innermostFuncLit(path)}
				if !fn(call, enclosing) {
					stopped = true
					return false
				}
			}
			path = append(path, node)
			return true
		})
	}
}

// innermostFuncLit returns the last function literal on path, or nil.
func innermostFuncLit(path []dst.Node) *dst.FuncLit {
	for _, node := range slices.Backward(path) {
		if lit, ok := node.(*dst.FuncLit); ok {
			return lit
		}
	}
	return nil
}

// checkShadowing reports an error when a local between the top of the
// declaration and call shadows one of aliases, the rule aliases that the
// code injected at call uses.
func (e callEnclosure) checkShadowing(aliases map[string]bool, call dst.Node) error {
	if e.funcDecl != nil {
		return checkRuleAliasShadowingAt(aliases, e.funcDecl, call)
	}
	if genDecl, ok := e.decl.(*dst.GenDecl); ok {
		return checkRuleAliasShadowingInDecl(aliases, genDecl, call)
	}
	return nil
}

// ruleMatchScope bundles the per-file lookups matchesRule needs, so callers
// with more context to pass (like appendedNodes) stay under the argument
// limit.
type ruleMatchScope struct {
	importAliases    map[string]string
	dotImportedPaths map[string]bool
}

// matchedCall is a call that a rule matches, with what contains it.
type matchedCall struct {
	call      *dst.CallExpr
	enclosing callEnclosure
}

// applyCallReplace applies replacement wrapping to all matching calls in root using a
// two-pass approach to avoid re-matching wrapped nodes.
// Returns true if any replacement was made.
//
// A //otelc:ignore comment above a matching call's enclosing statement opts
// that one call site out and leaves every other matching call site wrapped.
// A //otelc:ignore comment above a function opts out every call in it.
func (ip *instrumentPhase) applyCallReplace(
	ctx context.Context,
	r *rule.InstCallRule,
	root *dst.File,
	scope ruleMatchScope,
	appendedNodes map[dst.Node]map[string]bool,
) (bool, map[string]bool, error) {
	importAliases, dotImportedPaths := scope.importAliases, scope.dotImportedPaths
	tmpl, err := newCallTemplate(r.Replace)
	if err != nil {
		return false, nil, err
	}
	tmpl.typeInfo = ip.fileTypes()

	stmts := ast.CallEnclosingStmts(root)

	// Match only original calls. Template-generated calls must not be matched
	// again, even when a wrapper calls the same function as the target.
	type candidate struct {
		enclosing callEnclosure
		site      callSite
	}
	candidates := make(map[*dst.CallExpr]candidate)
	var wrapError error
	var sawDotImport bool
	walkCallsWithEnclosingFunc(root, func(call *dst.CallExpr, enclosing callEnclosure) bool {
		if !ip.matchesRule(ctx, call, r, importAliases, dotImportedPaths) {
			return true
		}
		if callIgnored(stmts[call], enclosing) {
			ip.ignoredMatches++
			ip.Debug("Skip call site due to //otelc:ignore", "rule", r.Name)
			return true
		}
		// A call only matches unqualified (no *dst.SelectorExpr) through the
		// dot-import branch of matchesRule.
		if _, dotImported := ast.WithoutTypeArguments(call.Fun).(*dst.Ident); dotImported {
			sawDotImport = true
		}
		candidates[call] = candidate{enclosing: enclosing, site: callSite{
			methodCall: r.MethodCall != "",
			deferred:   isGoOrDeferCall(stmts[call], call),
			clone:      ip.cloneWithPositions,
			lit:        enclosing.lit,
		}}
		return true
	})
	if wrapError != nil {
		return false, nil, wrapError
	}
	if len(candidates) == 0 {
		return false, mergeAliasMapValues(appendedNodes), nil
	}

	subtreeAliases := make(map[dst.Node]map[string]bool, len(appendedNodes))
	maps.Copy(subtreeAliases, appendedNodes)

	// Wrap children before their parents. Compiling a template clones the
	// original call (or its arguments/receiver), so precomputing an outer
	// replacement would retain stale, uninstrumented copies of nested calls.
	// A post-order walk also leaves generated replacements unvisited.
	dstutil.Apply(root, nil, func(cursor *dstutil.Cursor) bool {
		call, ok := cursor.Node().(*dst.CallExpr)
		if !ok {
			return true
		}
		match, found := candidates[call]
		if !found {
			return true
		}
		compiled, wrapErr := tmpl.compileExpressionWithParts(
			call,
			match.site,
			match.enclosing.funcDecl,
			importAliases,
			r.Imports,
		)
		if wrapErr == nil {
			// The wrapper is injected at the call, so a local bound around
			// the call would shadow the rule's imports in it.
			wrapErr = match.enclosing.checkShadowing(compiled.usedAliases, call)
		}
		if wrapErr == nil && match.site.deferred {
			if _, isCall := compiled.expr.(*dst.CallExpr); !isCall {
				wrapErr = ex.Newf("the template output is a %T, but the matched call is the call of a defer "+
					"or go statement, which must be replaced with a call expression", compiled.expr)
			}
		}
		if wrapErr != nil {
			wrapError = ip.withCallPosition(wrapErr, r, call)
			return false
		}
		surviving := collectAndPruneCallAliases(subtreeAliases, call, compiled)
		cloned := ip.cloneWithPositions(compiled.expr)
		subtreeAliases[cloned] = surviving
		cursor.Replace(cloned)
		return true
	})

	if wrapError != nil {
		return false, nil, wrapError
	}

	if sawDotImport {
		// A replace template is free to drop the matched call's own
		// identifier entirely (e.g. a template that only keeps one of the
		// call's arguments), which can leave a dot import with no remaining
		// reference anywhere in the file. Scan the whole rewritten file, not
		// just the replaced call sites: the dot import also stays live if
		// some other, untouched call still reaches it through another
		// exported name of the same package (e.g. another call to Transport
		// alongside a replaced call to Get, both from a dot-imported
		// net/http).
		if !fileReferencesUnqualifiedExternalName(root, importAliases) {
			// Nothing in the rewritten file still needs any dot import's
			// scope injection. Rather than leave the import the compiler now
			// rejects as unused, keep it as a blank import.
			blankDotImport(root, r.ImportPath)
		}
	}

	return true, mergeAliasMapValues(subtreeAliases), nil
}

// fileReferencesUnqualifiedExternalName reports whether root's subtree still
// has an identifier that can only be resolved through a dot import: an
// exported name that is not declared anywhere in the package (ident.Obj ==
// nil on an object-resolved tree), is not a predeclared identifier, and is
// not a package qualifier. Such an identifier's presence means some dot
// import in root is still needed.
//
// A binding occurrence of a name is not a use of it, so every position that
// introduces rather than reads a name is skipped: a selector's field/method
// name (the Sel of a SelectorExpr, e.g. Get in x.Get), an import spec's own
// name, the package clause's name, and the declared names of a func, method,
// type, var/const, or field/parameter/receiver. The go/parser resolver does
// not add a method's Name to any scope, so it leaves method names with a nil
// Obj exactly like an unresolved dot-imported name; skipping FuncDecl.Name
// here avoids mistaking a method declaration for one.
//
// The resolver likewise leaves a plain or aliased package qualifier (the X
// of a SelectorExpr, e.g. strconv in strconv.Unquote) with a nil Obj, so a
// package qualifier reads the same as an unresolved dot-imported name. Only
// requiring an exported name filters out the (by convention, lowercase)
// default package names; importAliases' keys are skipped explicitly to also
// cover an exported alias (e.g. import Traced "strings").
func fileReferencesUnqualifiedExternalName(root *dst.File, importAliases map[string]string) bool {
	found := false
	dstutil.Apply(root, func(cursor *dstutil.Cursor) bool {
		if found {
			return false
		}
		switch cursor.Parent().(type) {
		case *dst.SelectorExpr:
			switch cursor.Name() {
			case "Sel":
				return false
			case "X":
				if ident, ok := cursor.Node().(*dst.Ident); ok {
					if _, isAlias := importAliases[ident.Name]; isAlias {
						return false
					}
				}
			}
		case *dst.ImportSpec, *dst.File, *dst.FuncDecl, *dst.TypeSpec:
			if cursor.Name() == "Name" {
				return false
			}
		case *dst.ValueSpec, *dst.Field:
			if cursor.Name() == "Names" {
				return false
			}
		}
		ident, ok := cursor.Node().(*dst.Ident)
		if ok && ident.Obj == nil && token.IsExported(ident.Name) && !isPredeclaredIdent(ident.Name) {
			found = true
			return false
		}
		return true
	}, nil)
	return found
}

// appendBuiltinName is the identifier name of the append builtin, shared by
// isPredeclaredIdent and the synthetic append calls buildEllipsisIIFE builds.
const appendBuiltinName = "append"

// isPredeclaredIdent reports whether name is a universe-scope identifier: a
// predeclared type, constant, or function that an object-resolved tree
// leaves with a nil Obj just like a name a dot import brings into scope.
func isPredeclaredIdent(name string) bool {
	switch name {
	case "any", "bool", "byte", "comparable",
		"complex64", "complex128", "error",
		"float32", "float64",
		"int", "int8", "int16", "int32", "int64",
		"rune", "string",
		"uint", "uint8", "uint16", "uint32", "uint64", "uintptr",
		"true", "false", "iota", "nil",
		appendBuiltinName, "cap", "close", "complex", "copy",
		"delete", "imag", "len", "make", "new",
		"panic", "print", "println", "real", "recover":
		return true
	default:
		return false
	}
}

// blankDotImport rewrites root's dot import of path, if any, to a blank
// import. Only call this once nothing in root still needs the dot import's
// unqualified names, since a blank import no longer brings them into scope.
func blankDotImport(root *dst.File, path string) {
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.IMPORT {
			continue
		}
		for _, spec := range genDecl.Specs {
			imp, isImport := spec.(*dst.ImportSpec)
			if !isImport || imp.Path == nil || imp.Name == nil || imp.Name.Name != "." {
				continue
			}
			if importPath, err := strconv.Unquote(imp.Path.Value); err == nil && importPath == path {
				imp.Name = dst.NewIdent("_")
				return
			}
		}
	}
}

// cloneWithPositions returns a dst.Clone copy of expr. dst.Clone gives the
// nodes fresh pointers absent from the parser's position map, so it maps the
// copy to the source positions of expr. Later method_call rules then still
// match calls inside the copy.
func (ip *instrumentPhase) cloneWithPositions(expr dst.Expr) dst.Expr {
	cloned := util.AssertType[dst.Expr](dst.Clone(expr))
	if ip.parser != nil {
		ip.parser.PropagatePositions(expr, cloned)
	}
	return cloned
}

// withCallPosition adds the source position of call to err, when call has
// one.
func (ip *instrumentPhase) withCallPosition(err error, r *rule.InstCallRule, call *dst.CallExpr) error {
	if ip.parser == nil {
		return err
	}
	pos, ok := ip.parser.OriginalPosition(call)
	if !ok {
		return err
	}
	return ex.Wrapf(err, "rule %s cannot wrap the call at %s", r.Name, pos)
}

// isGoOrDeferCall reports whether call is the call of stmt, a defer or go
// statement.
func isGoOrDeferCall(stmt dst.Stmt, call *dst.CallExpr) bool {
	switch s := stmt.(type) {
	case *dst.DeferStmt:
		return s.Call == call
	case *dst.GoStmt:
		return s.Call == call
	default:
		return false
	}
}

func mergeAliasMapValues(nodeAliases map[dst.Node]map[string]bool) map[string]bool {
	if len(nodeAliases) == 0 {
		return nil
	}
	out := make(map[string]bool)
	for _, aliases := range nodeAliases {
		mergeNamesInto(out, aliases)
	}
	return out
}

func survivingCallSubtrees(call *dst.CallExpr, compiled compiledCallExpr) []dst.Node {
	if compiled.keptCall {
		return []dst.Node{call}
	}
	var kept []dst.Node
	if compiled.keptReceiver {
		if sel, ok := ast.UnwrapExpr(call.Fun).(*dst.SelectorExpr); ok {
			kept = append(kept, sel.X)
		}
	}
	if compiled.keptAllArgs {
		for _, arg := range call.Args {
			kept = append(kept, arg)
		}
		return kept
	}
	for idx := range compiled.keptArgs {
		if idx >= 0 && idx < len(call.Args) {
			kept = append(kept, call.Args[idx])
		}
	}
	return kept
}

func collectAndPruneCallAliases(
	subtreeAliases map[dst.Node]map[string]bool,
	call *dst.CallExpr,
	compiled compiledCallExpr,
) map[string]bool {
	nodeResult := maps.Clone(compiled.usedAliases)
	if len(subtreeAliases) == 0 {
		return nodeResult
	}
	if nodeResult == nil {
		nodeResult = make(map[string]bool)
	}
	for _, sub := range survivingCallSubtrees(call, compiled) {
		dst.Inspect(sub, func(n dst.Node) bool {
			if n == nil {
				return false
			}
			if aliases, ok := subtreeAliases[n]; ok {
				mergeNamesInto(nodeResult, aliases)
			}
			return true
		})
	}
	dst.Inspect(call, func(n dst.Node) bool {
		if n != nil {
			delete(subtreeAliases, n)
		}
		return true
	})
	return nodeResult
}

// applyCallAppendArgs appends r's extra arguments to every call site that
// matches r. A //otelc:ignore comment above a matching call's enclosing
// statement opts that one call site out and leaves every other matching call
// site appended. A //otelc:ignore comment above a function opts out every
// call in it.
func (ip *instrumentPhase) applyCallAppendArgs(
	ctx context.Context,
	r *rule.InstCallRule,
	root *dst.File,
	importAliases map[string]string,
	dotImportedPaths map[string]bool,
) (bool, map[dst.Node]map[string]bool, error) {
	if len(r.AppendArgs) == 0 {
		return false, nil, nil
	}

	newArgs, err := parseAppendArgs(r.AppendArgs)
	if err != nil {
		return false, nil, err
	}
	argAliases := appendArgsRuleAliases(r, newArgs, false)
	ellipsisAliases := appendArgsRuleAliases(r, newArgs, true)
	perArgAliases := make([]map[string]bool, len(newArgs))
	for i, arg := range newArgs {
		perArgAliases[i] = injectedRuleAliases(r.Imports, arg)
	}

	stmts := ast.CallEnclosingStmts(root)
	var matchingCalls []matchedCall
	var shadowErr error
	walkCallsWithEnclosingFunc(root, func(call *dst.CallExpr, enclosing callEnclosure) bool {
		if !ip.matchesRule(ctx, call, r, importAliases, dotImportedPaths) {
			return true
		}
		if callIgnored(stmts[call], enclosing) {
			ip.ignoredMatches++
			ip.Debug("Skip call site due to //otelc:ignore", "rule", r.Name)
			return true
		}
		aliases := argAliases
		if call.Ellipsis {
			aliases = ellipsisAliases
		}
		if shadowErr = enclosing.checkShadowing(aliases, call); shadowErr != nil {
			return false
		}
		matchingCalls = append(matchingCalls, matchedCall{call: call, enclosing: enclosing})
		return true
	})
	if shadowErr != nil {
		return false, nil, shadowErr
	}
	appendedNodes := make(map[dst.Node]map[string]bool)
	spec := appendArgsSpec{
		newArgs:         newArgs,
		perArgAliases:   perArgAliases,
		ellipsisAliases: ellipsisAliases,
		appended:        appendedNodes,
	}
	for _, match := range matchingCalls {
		if appendErr := ip.appendArgsAtSite(ctx, r, root, match, spec); appendErr != nil {
			return false, nil, appendErr
		}
	}
	if len(appendedNodes) == 0 {
		return false, nil, nil
	}

	return true, appendedNodes, nil
}

type appendArgsSpec struct {
	newArgs         []dst.Expr
	perArgAliases   []map[string]bool
	ellipsisAliases map[string]bool
	appended        map[dst.Node]map[string]bool
}

func recordAppendedPosAliases(
	appended map[dst.Node]map[string]bool,
	call *dst.CallExpr,
	origLen int,
	perArgAliases []map[string]bool,
) {
	for i, a := range perArgAliases {
		appended[call.Args[origLen+i]] = a
	}
}

func (ip *instrumentPhase) appendArgsAtSite(
	ctx context.Context,
	r *rule.InstCallRule,
	root *dst.File,
	match matchedCall,
	spec appendArgsSpec,
) error {
	callArgs := make([]dst.Expr, len(spec.newArgs))
	for i, arg := range spec.newArgs {
		callArgs[i] = util.AssertType[dst.Expr](dst.Clone(arg))
	}
	mv, wrapErr := ip.appendArgsAfterMultiValue(ctx, r, root, match, callArgs)
	if wrapErr != nil {
		return wrapErr
	}
	if mv.wrapped {
		origLen := len(mv.inner.Args) - len(spec.newArgs)
		recordAppendedPosAliases(spec.appended, mv.inner, origLen, spec.perArgAliases)
		return nil
	}
	isEllipsis := match.call.Ellipsis
	origLen := len(match.call.Args)
	ok, appendErr := appendParsedCallArgs(match.call, r, callArgs)
	if appendErr != nil {
		return appendErr
	}
	if !ok {
		return nil
	}
	if isEllipsis {
		spec.appended[match.call.Args[origLen-1]] = spec.ellipsisAliases
		return nil
	}
	recordAppendedPosAliases(spec.appended, match.call, origLen, spec.perArgAliases)
	return nil
}

// appendCallArgs appends the expressions from r.AppendArgs to the call's argument list.
// For ellipsis calls, an IIFE wrapper is generated using r.VariadicType.
// Returns (true, nil) if the call was modified, (false, nil) if AppendArgs is empty.
func appendCallArgs(call *dst.CallExpr, r *rule.InstCallRule) (bool, error) {
	newArgs, err := parseAppendArgs(r.AppendArgs)
	if err != nil {
		return false, err
	}
	return appendParsedCallArgs(call, r, newArgs)
}

// appendArgsRuleAliases returns the aliases of r's imports that the appended
// arguments and (when includeVariadic is true) variadic type use as a qualifier.
func appendArgsRuleAliases(r *rule.InstCallRule, newArgs []dst.Expr, includeVariadic bool) map[string]bool {
	nodes := make([]dst.Node, 0, len(newArgs)+1)
	for _, arg := range newArgs {
		nodes = append(nodes, arg)
	}
	if includeVariadic && r.VariadicType != "" {
		// A parse error is reported when the type is used.
		if varType, err := parseGoTypeExpression(r.VariadicType); err == nil {
			nodes = append(nodes, varType)
		}
	}
	return injectedRuleAliases(r.Imports, nodes...)
}

func parseAppendArgs(args []string) ([]dst.Expr, error) {
	newArgs := make([]dst.Expr, 0, len(args))
	for _, argStr := range args {
		argExpr, err := parseGoExpression(argStr)
		if err != nil {
			return nil, ex.Wrapf(err, "failed to parse append_args entry %q", argStr)
		}
		newArgs = append(newArgs, argExpr)
	}
	return newArgs, nil
}

func appendParsedCallArgs(
	call *dst.CallExpr,
	r *rule.InstCallRule,
	newArgs []dst.Expr,
) (bool, error) {
	if len(newArgs) == 0 {
		return false, nil
	}

	if !call.Ellipsis {
		call.Args = append(call.Args, newArgs...)
		return true, nil
	}

	// Ellipsis call: requires variadic_type
	if r.VariadicType == "" {
		return false, ex.Newf(
			"append_args on ellipsis call requires variadic_type to be set",
		)
	}

	if len(call.Args) == 0 {
		return false, ex.Newf("append_args on ellipsis call with no arguments")
	}

	varTypeExpr, err := parseGoTypeExpression(r.VariadicType)
	if err != nil {
		return false, ex.Wrapf(err, "failed to parse variadic_type %q", r.VariadicType)
	}

	// Replace the spread arg with an IIFE that appends the new args before spreading.
	// call.Ellipsis remains true — the outer call is still a spread call.
	lastArg := call.Args[len(call.Args)-1]
	call.Args[len(call.Args)-1] = buildEllipsisIIFE(lastArg, varTypeExpr, newArgs)
	return true, nil
}

// MatchesCallRule compares the qualified target from [ast.CallTarget] with the
// rule. Fast skip is sound because this matcher requires the literal function
// name identifier in the source bytes. Changes to name matching must stay in
// sync with canFastSkipCallLit in instrument.go.
//
// An unqualified call, e.g. Get() rather than pkg.Get(), also matches when
// root dot-imports the rule's import path and the identifier is not shadowed:
// a function the package itself declares under the same name cannot coexist
// with a dot-imported one of that name in the same file scope, since the
// compiler rejects that redeclaration.
//
// Examples in source code:
//   - http.Get() after "import 'net/http'" matches "net/http.Get"
//   - Get() after "import . 'net/http'" matches "net/http.Get"
func MatchesCallRule(
	call *dst.CallExpr,
	r *rule.InstCallRule,
	importAliases map[string]string,
	dotImportedPaths map[string]bool,
) bool {
	if target, ok := ast.CallTarget(call, importAliases); ok {
		return target.ImportPath == r.ImportPath && target.Name == r.FuncName
	}
	ident, ok := ast.WithoutTypeArguments(call.Fun).(*dst.Ident)
	return ok && ident.Obj == nil && ident.Name == r.FuncName && dotImportedPaths[r.ImportPath]
}

// matchesRule dispatches by selector: function_call or method_call.
func (ip *instrumentPhase) matchesRule(
	ctx context.Context,
	call *dst.CallExpr,
	r *rule.InstCallRule,
	importAliases map[string]string,
	dotImportedPaths map[string]bool,
) bool {
	if r.MethodCall != "" {
		return ip.matchesMethodCallRule(ctx, call, r)
	}
	return MatchesCallRule(call, r, importAliases, dotImportedPaths)
}

// matchesMethodCallRule ensures that files that never mention the method
// name skip type-checking entirely.
func (ip *instrumentPhase) matchesMethodCallRule(ctx context.Context, call *dst.CallExpr, r *rule.InstCallRule) bool {
	sel, ok := ast.UnwrapExpr(call.Fun).(*dst.SelectorExpr)
	if !ok || sel.Sel.Name != r.FuncName {
		return false
	}

	info := ip.ensureMethodCallInfo(ctx)
	if info == nil {
		return false
	}

	pos := ip.parser.FindPosition(sel.Sel)
	if pos.Filename == "" {
		ip.Debug("method_call: call has no source position, skipping",
			"rule", r.Name, "method", r.FuncName)
		return false
	}

	importPath, recvType, ok := info.methodReceiver(pos.Filename, pos.Line, pos.Column)
	if !ok {
		ip.logUnresolvedMethodCall(r, pos, info)
		return false
	}
	return importPath == r.ImportPath && recvType == r.RecvType
}

// logUnresolvedMethodCall logs why a call to a method with the rule's name
// could not be resolved to a receiver type.
func (ip *instrumentPhase) logUnresolvedMethodCall(
	r *rule.InstCallRule,
	pos token.Position,
	info *methodCallPackageInfo,
) {
	args := []any{
		"rule", r.Name, "method", r.FuncName,
		"file", pos.Filename, "line", pos.Line, "column", pos.Column,
	}
	if info.firstTypeError != nil {
		args = append(args, "first_type_error", info.firstTypeError)
	}
	ip.Debug("method_call: call could not be resolved to a receiver type, rule will not match", args...)
}

// ensureMethodCallInfo type-checks the package at most once. It must run
// before any file of the package is rewritten.
func (ip *instrumentPhase) ensureMethodCallInfo(ctx context.Context) *methodCallPackageInfo {
	if ip.methodCallInfoLoaded {
		return ip.methodCallInfo
	}
	ip.methodCallInfoLoaded = true

	pkgPath := util.FindFlagValue(ip.compileArgs, "-p")
	files := packageSourceFiles(ip.compileArgs)
	exportFiles, err := ip.exportDataFiles(ctx)
	var info *methodCallPackageInfo
	if err == nil {
		info, err = checkPackageForMethodCalls(pkgPath, files, imports.ImportConfig{
			PackageFile: exportFiles,
			ImportMap:   ip.importConfig.ImportMap,
		})
	}
	if err != nil {
		ip.Warn("type-checking failed; method_call rules will not match in this package, "+
			"*_implements selectors and ThatImplements helpers will match the type name only, "+
			"struct.implements rules will match no structs, "+
			"and append_args cannot add arguments after an only argument that returns several values",
			"package", pkgPath, "error", err)
		return nil
	}

	ip.methodCallInfo = info
	return ip.methodCallInfo
}

// packageSourceFiles returns the compile command's source files. The value of
// -p is skipped, since an import path such as github.com/nats-io/nats.go also
// ends in .go.
func packageSourceFiles(compileArgs []string) []string {
	var files []string
	afterP := false
	for _, arg := range compileArgs {
		if afterP {
			afterP = false
			continue
		}
		if arg == "-p" {
			afterP = true
			continue
		}
		if strings.HasPrefix(arg, "-") || !util.IsGoFile(arg) {
			continue
		}
		abs, err := filepath.Abs(arg)
		if err != nil {
			continue
		}
		files = append(files, abs)
	}
	return files
}

// methodCallPosition keys the dst/ast bridge by file base name, line, and
// column, since both parses read the same source bytes.
type methodCallPosition struct {
	file string
	line int
	col  int
}

// methodCallPackageInfo is the result of type-checking one package for
// method_call matching and for the *_implements selectors and the
// ThatImplements template helpers.
type methodCallPackageInfo struct {
	selByPos       map[methodCallPosition]*types.Selection
	sigByPos       map[methodCallPosition]*types.Signature // keyed by the position of the func keyword
	soleCallArgs   map[methodCallPosition]soleCallArg      // keyed by the position of the opening parenthesis
	pkg            *types.Package
	importer       *exportImporter
	firstTypeError error
}

// checkPackageForMethodCalls type-checks files in pkgPath.
func checkPackageForMethodCalls(
	pkgPath string,
	files []string,
	cfg imports.ImportConfig,
) (*methodCallPackageInfo, error) {
	fset := token.NewFileSet()
	astFiles := make([]*goast.File, 0, len(files))
	for _, path := range files {
		astFile, err := parseForTypeCheck(fset, path)
		if err != nil {
			return nil, err
		}
		astFiles = append(astFiles, astFile)
	}

	info := &types.Info{
		Selections: make(map[*goast.SelectorExpr]*types.Selection),
		Defs:       make(map[*goast.Ident]types.Object),
		Types:      make(map[goast.Expr]types.TypeAndValue),
	}
	var firstTypeError error
	// Sizes is nil, so go/types uses SizesFor("gc", "amd64") — unsafe sizing
	// is checked with amd64 sizes on every other architecture. Mismatches only
	// surface as type errors, which degrade method_call matching, never break
	// the build. Set Sizes explicitly if the setup phase learns the target
	// GOARCH.
	importer := newExportImporter(fset, cfg.PackageFile, cfg.ImportMap)
	tcfg := &types.Config{
		Importer: importer,
		Error: func(err error) {
			if firstTypeError == nil {
				firstTypeError = err
			}
		},
	}
	pkg, _ := tcfg.Check(pkgPath, fset, astFiles, info)

	pi := &methodCallPackageInfo{
		selByPos:       make(map[methodCallPosition]*types.Selection, len(info.Selections)),
		sigByPos:       make(map[methodCallPosition]*types.Signature),
		soleCallArgs:   make(map[methodCallPosition]soleCallArg),
		pkg:            pkg,
		importer:       importer,
		firstTypeError: firstTypeError,
	}
	for sel, selection := range info.Selections {
		pos := fset.Position(sel.Sel.Pos())
		pi.selByPos[methodCallPosition{file: pos.Filename, line: pos.Line, col: pos.Column}] = selection
	}
	for _, astFile := range astFiles {
		goast.Inspect(astFile, func(node goast.Node) bool {
			if typ, sig := funcSignature(node, info); sig != nil {
				pos := fset.Position(typ.Pos())
				pi.sigByPos[methodCallPosition{file: pos.Filename, line: pos.Line, col: pos.Column}] = sig
			}
			if call, ok := node.(*goast.CallExpr); ok {
				pi.recordSoleCallArg(fset, call, info)
			}
			return true
		})
	}
	return pi, nil
}

// funcSignature returns the type of node and its signature when node is a
// function declaration or a function literal.
func funcSignature(node goast.Node, info *types.Info) (*goast.FuncType, *types.Signature) {
	switch n := node.(type) {
	case *goast.FuncDecl:
		fn, _ := info.Defs[n.Name].(*types.Func)
		if fn == nil {
			return nil, nil
		}
		sig, _ := fn.Type().(*types.Signature)
		return n.Type, sig
	case *goast.FuncLit:
		sig, _ := info.TypeOf(n).(*types.Signature)
		return n.Type, sig
	default:
		return nil, nil
	}
}

// parseForTypeCheck records position filenames as filepath.Base(path)
func parseForTypeCheck(fset *token.FileSet, path string) (*goast.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, ex.Wrapf(err, "opening %s for type-checking", path)
	}
	defer f.Close()

	astFile, err := parser.ParseFile(fset, filepath.Base(path), f, parser.SkipObjectResolution)
	if err != nil {
		return nil, ex.Wrapf(err, "parsing %s for type-checking", path)
	}
	return astFile, nil
}

// methodReceiver resolves the method at the selector position, the file,
// line, and column of its method-name identifier. It returns the receiver's
// import path, its type name, and whether a method was resolved. A leading
// "*" on the type name marks a pointer receiver.
//
//nolint:revive // confusing-results conflicts with nonamedreturns
func (pi *methodCallPackageInfo) methodReceiver(file string, line, col int) (string, string, bool) {
	selection, found := pi.selByPos[methodCallPosition{file: file, line: line, col: col}]
	if !found {
		return "", "", false
	}
	return MethodReceiver(selection)
}

// MethodReceiver returns the receiver of the method that selection calls: its
// import path, its type name, and whether selection is a call of a method of
// a named type that is not an interface. A leading "*" on the type name marks
// a pointer receiver.
//
//nolint:revive // confusing-results conflicts with nonamedreturns
func MethodReceiver(selection *types.Selection) (string, string, bool) {
	// Only bound method calls (recv.Method(...)) should match
	// Exclude method expressions (Type.Method(recv, ...))
	if selection.Kind() != types.MethodVal {
		return "", "", false
	}

	fn, isFunc := selection.Obj().(*types.Func)
	if !isFunc {
		return "", "", false
	}
	sig, isSig := fn.Type().(*types.Signature)
	if !isSig || sig.Recv() == nil {
		return "", "", false
	}

	recvT := sig.Recv().Type()
	pointer := false
	if ptr, isPtr := recvT.(*types.Pointer); isPtr {
		pointer = true
		recvT = ptr.Elem()
	}

	named, isNamed := recvT.(*types.Named)
	if !isNamed || named.Obj() == nil || named.Obj().Pkg() == nil {
		return "", "", false
	}

	if _, isInterface := named.Underlying().(*types.Interface); isInterface {
		return "", "", false
	}

	recvType := named.Obj().Name()
	if pointer {
		recvType = "*" + recvType
	}
	return named.Obj().Pkg().Path(), recvType, true
}

// archiveMagic starts every compiler archive (.a) file.
const archiveMagic = "!<arch>\n"

// exportImporter reads a dependency's export data: the compiled .a file from
// -importcfg, or the file go list -export names.
type exportImporter struct {
	fset      *token.FileSet
	files     map[string]string // import path -> export data file
	importMap map[string]string // source import path -> its resolved/vendored path, from -importcfg
	packages  map[string]*types.Package
}

func newExportImporter(fset *token.FileSet, files, importMap map[string]string) *exportImporter {
	return &exportImporter{
		fset:      fset,
		files:     files,
		importMap: importMap,
		packages:  make(map[string]*types.Package),
	}
}

// Import implements types.Importer.
func (imp *exportImporter) Import(path string) (*types.Package, error) {
	return imp.ImportFrom(path, "", 0)
}

// ImportFrom implements types.ImporterFrom.
func (imp *exportImporter) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	if path == unsafePackageName {
		return types.Unsafe, nil
	}
	if pkg, ok := imp.packages[path]; ok && pkg.Complete() {
		return pkg, nil
	}

	resolvedPath := path
	file, ok := imp.files[path]
	if !ok {
		if mapped, mappedOk := imp.importMap[path]; mappedOk {
			file, ok = imp.files[mapped]
			resolvedPath = mapped
		}
	}
	if !ok {
		return nil, ex.Newf("no export data for import path %q", path)
	}

	f, err := os.Open(file)
	if err != nil {
		return nil, ex.Wrapf(err, "opening export data for %q", path)
	}
	defer f.Close()

	// go list -export files (cmd/export, Go 1.28+) are export data as is.
	// Only compiler archives need the export data section located first.
	br := bufio.NewReader(f)
	var r io.Reader = br
	if head, _ := br.Peek(len(archiveMagic)); string(head) == archiveMagic {
		//nolint:staticcheck // -importcfg compiler archives before Go 1.28; delete when min Go >= 1.28
		r, err = gcexportdata.NewReader(r)
		if err != nil {
			return nil, ex.Wrapf(err, "reading export data section for %q from %s", path, file)
		}
	}

	pkg, err := gcexportdata.Read(r, imp.fset, imp.packages, resolvedPath)
	if err != nil {
		return nil, ex.Wrapf(err, "decoding export data for %q from %s", path, file)
	}
	imp.packages[path] = pkg
	return pkg, nil
}

// buildEllipsisIIFE constructs the IIFE that appends new args to a copy of a
// spread argument so it never writes into the caller's spare slice capacity:
//
//	func(v ...VariadicType) []VariadicType { return append(append([]VariadicType{}, v...), newArgs...) }(spreadArg...)
func buildEllipsisIIFE(spreadArg, varType dst.Expr, newArgs []dst.Expr) *dst.CallExpr {
	param := &dst.Field{
		Names: []*dst.Ident{{Name: "v"}},
		Type:  &dst.Ellipsis{Elt: util.AssertType[dst.Expr](dst.Clone(varType))},
	}

	returnType := &dst.ArrayType{Elt: util.AssertType[dst.Expr](dst.Clone(varType))}

	// Copy into a fresh slice via append([]T{}, v...) instead of v[:len(v):len(v)]
	// so we never write into the caller's spare capacity and avoid referencing
	// len, which user code can shadow.
	copySlice := &dst.CallExpr{
		Fun: &dst.Ident{Name: appendBuiltinName},
		Args: []dst.Expr{
			&dst.CompositeLit{
				Type: &dst.ArrayType{Elt: util.AssertType[dst.Expr](dst.Clone(varType))},
			},
			&dst.Ident{Name: "v"},
		},
		Ellipsis: true,
	}

	appendArgs := make([]dst.Expr, 0, 1+len(newArgs))
	appendArgs = append(appendArgs, copySlice)
	appendArgs = append(appendArgs, newArgs...)

	appendCall := &dst.CallExpr{
		Fun:  &dst.Ident{Name: appendBuiltinName},
		Args: appendArgs,
	}

	funcLit := &dst.FuncLit{
		Type: &dst.FuncType{
			Params:  &dst.FieldList{List: []*dst.Field{param}},
			Results: &dst.FieldList{List: []*dst.Field{{Type: returnType}}},
		},
		Body: &dst.BlockStmt{
			List: []dst.Stmt{&dst.ReturnStmt{Results: []dst.Expr{appendCall}}},
		},
	}

	return &dst.CallExpr{
		Fun:      funcLit,
		Args:     []dst.Expr{spreadArg},
		Ellipsis: true,
	}
}

// applyIgnoredCallSites brackets every call whose enclosing statement
// carries //otelc:ignore. It reports whether it changed root.
func (ip *instrumentPhase) applyIgnoredCallSites(root *dst.File) (bool, error) {
	marked := markedIgnoredStmts(root)
	if len(marked) == 0 {
		return false, nil
	}

	inRuntimePkg := ip.isSuppressHooksPackage()
	visitor := &ignoreSiteVisitor{
		marked: marked,
		sites:  make(map[dst.Stmt]int),
		guards: make(map[*dst.BlockStmt][]int),
	}
	dst.Walk(visitor, root)
	if visitor.err != nil {
		return false, visitor.err
	}
	if len(visitor.sites) == 0 {
		return false, nil
	}

	stmtLists := findStmtLists(root)
	bracketed := 0
	for _, list := range stmtLists {
		bracketed += bracketMarkedStmts(list, visitor.sites, inRuntimePkg)
	}
	if bracketed == 0 {
		return false, nil
	}

	for body, ids := range visitor.guards {
		body.List = append(ignoreGuardStmts(inRuntimePkg, ids), body.List...)
	}

	if !inRuntimePkg {
		ip.ensureRuntimeLinknameDecl(root, suppressHooksLinkName, suppressHooksFuncName, false)
		ip.ensureRuntimeLinknameDecl(root, unsuppressHooksLinkName, unsuppressHooksFuncName, false)
	}
	return true, nil
}

// ignoreSiteVisitor walks root in source order, validates every statement
// above //otelc:ignore, and assigns each one a flag id grouped by the body of
// the function or function literal that encloses it. One deferred guard per
// function body then keeps suppression panic-safe without adding a defer in
// every loop iteration.
type ignoreSiteVisitor struct {
	marked map[dst.Stmt]bool
	sites  map[dst.Stmt]int
	guards map[*dst.BlockStmt][]int

	bodies []*dst.BlockStmt
	pushed []bool

	nextID int
	err    error
}

func (v *ignoreSiteVisitor) Visit(n dst.Node) dst.Visitor {
	if n == nil {
		if len(v.pushed) == 0 {
			return nil
		}
		last := v.pushed[len(v.pushed)-1]
		v.pushed = v.pushed[:len(v.pushed)-1]
		if last {
			v.bodies = v.bodies[:len(v.bodies)-1]
		}
		return nil
	}
	pushed := false
	switch node := n.(type) {
	case *dst.FuncDecl:
		if node.Body != nil {
			v.bodies = append(v.bodies, node.Body)
			pushed = true
		}
	case *dst.FuncLit:
		if node.Body != nil {
			v.bodies = append(v.bodies, node.Body)
			pushed = true
		}
	}
	v.pushed = append(v.pushed, pushed)
	stmt, ok := n.(dst.Stmt)
	if !ok || !v.marked[stmt] || v.err != nil {
		return v
	}
	if err := validateIgnoredStmt(stmt); err != nil {
		v.err = err
		return v
	}
	if len(v.bodies) == 0 {
		return v
	}
	body := v.bodies[len(v.bodies)-1]
	id := v.nextID
	v.nextID++
	v.sites[stmt] = id
	v.guards[body] = append(v.guards[body], id)
	return v
}

// validateIgnoredStmt rejects statements that //otelc:ignore cannot bracket.
func validateIgnoredStmt(stmt dst.Stmt) error {
	switch stmt.(type) {
	case *dst.GoStmt:
		return ex.New("the statement above //otelc:ignore is a go statement; hooks are " +
			"counted per goroutine, so the new goroutine runs with hooks on and the " +
			"annotation has no effect. Remove //otelc:ignore")
	case *dst.DeferStmt:
		return ex.New("the statement above //otelc:ignore is a defer statement; the deferred " +
			"call runs after the suppression is lifted, so the annotation has no effect. " +
			"Remove //otelc:ignore, or put it above the function declaration")
	}
	if hasEscapingControlFlow(stmt) {
		return ex.New("the statement above //otelc:ignore returns, breaks, continues, or jumps " +
			"out of its enclosing block; the suppression placed after it would not always run. " +
			"Assign the call's result to a variable in its own statement, then use the " +
			"variable in the control-flow statement on its own, unannotated line")
	}
	if hasMultipleCalls(stmt) {
		return ex.New("the statement above //otelc:ignore holds more than one call. The bracket " +
			"suppresses hooks for the whole statement, so it would also suppress hooks " +
			"for the other calls. Give each other call its own statement, then use " +
			"its result here")
	}
	return nil
}

// markedIgnoredStmts returns statements in root carrying //otelc:ignore
// above a call.
func markedIgnoredStmts(root *dst.File) map[dst.Stmt]bool {
	marked := make(map[dst.Stmt]bool)
	for _, stmt := range ast.CallEnclosingStmts(root) {
		if stmt == nil {
			continue
		}
		if ast.HasLeadingDirective(stmt, util.DirectiveIgnore) {
			marked[stmt] = true
		}
	}
	return marked
}

// findStmtLists returns a pointer to every statement list in root: the body
// of each block, plus the body of each switch case and select case. A
// //otelc:ignore comment can sit above a call in any of these lists.
func findStmtLists(root *dst.File) []*[]dst.Stmt {
	var lists []*[]dst.Stmt
	dst.Inspect(root, func(n dst.Node) bool {
		switch node := n.(type) {
		case *dst.BlockStmt:
			lists = append(lists, &node.List)
		case *dst.CaseClause:
			lists = append(lists, &node.Body)
		case *dst.CommClause:
			lists = append(lists, &node.Body)
		}
		return true
	})
	return lists
}

// bracketMarkedStmts brackets every statement in *list that appears in
// sites and reports how many it bracketed. inRuntimePkg selects direct calls
// inside package runtime rather than linknamed helpers. Each site's guard
// flag and deferred fallback live at the top of its enclosing function body
// (see applyIgnoredCallSites).
func bracketMarkedStmts(
	list *[]dst.Stmt,
	sites map[dst.Stmt]int,
	inRuntimePkg bool,
) int {
	stmts := *list
	bracketed := 0
	for i := 0; i < len(stmts); i++ {
		stmt := stmts[i]
		id, ok := sites[stmt]
		if !ok {
			continue
		}
		before, after := suppressHooksStmts(inRuntimePkg, id)
		stmts = append(stmts[:i], append(before, stmts[i:]...)...)
		i += len(before)
		stmts = append(stmts[:i+1], append(after, stmts[i+1:]...)...)
		i += len(after)
		bracketed++
	}
	*list = stmts
	return bracketed
}

// ignoreGuardFlag names the flag that reports whether the bracketed statement
// with id is active.
func ignoreGuardFlag(id int) string {
	return fmt.Sprintf("otelcIgnoreActive%d", id)
}

// ignoreGuardStmts returns the declarations and one deferred fallback for the
// bracketed statements of one function body. The fallback turns suppression
// off if a marked call panics before the statements after it run.
func ignoreGuardStmts(inRuntimePkg bool, ids []int) []dst.Stmt {
	unsuppressName := unsuppressHooksLinkName
	if inRuntimePkg {
		unsuppressName = unsuppressHooksFuncName
	}
	stmts := make([]dst.Stmt, 0, len(ids)+1)
	fallbacks := make([]dst.Stmt, 0, len(ids))
	for _, id := range ids {
		flag := ignoreGuardFlag(id)
		stmts = append(stmts, ast.DefineStmts([]dst.Expr{ast.Ident(flag)}, []dst.Expr{ast.BoolFalse()}))
		fallbacks = append(fallbacks, &dst.IfStmt{
			Cond: ast.Ident(flag),
			Body: ast.Block(ast.ExprStmt(ast.CallTo(unsuppressName, nil, nil))),
		})
	}
	stmts = append(stmts, ast.DeferStmt(&dst.CallExpr{
		Fun: &dst.FuncLit{
			Type: &dst.FuncType{Params: &dst.FieldList{}},
			Body: ast.BlockStmts(fallbacks...),
		},
	}))
	return stmts
}

// suppressHooksStmts returns the statements to put before and after an
// ignored call to suppress any hooks around it. The caller's deferred guard
// turns suppression off again if the call panics.
//
//nolint:revive // nonamedreturns conflicts with confusing-results
func suppressHooksStmts(inRuntimePkg bool, id int) ([]dst.Stmt, []dst.Stmt) {
	flag := ignoreGuardFlag(id)
	suppressName := suppressHooksLinkName
	unsuppressName := unsuppressHooksLinkName
	if inRuntimePkg {
		suppressName = suppressHooksFuncName
		unsuppressName = unsuppressHooksFuncName
	}

	before := []dst.Stmt{
		ast.ExprStmt(ast.CallTo(suppressName, nil, nil)),
		ast.AssignStmt(ast.Ident(flag), ast.BoolTrue()),
	}
	after := []dst.Stmt{
		ast.AssignStmt(ast.Ident(flag), ast.BoolFalse()),
		ast.ExprStmt(ast.CallTo(unsuppressName, nil, nil)),
	}
	return before, after
}

// hasEscapingControlFlow reports whether stmt's subtree holds a return,
// break, continue, or goto outside a nested function literal.
func hasEscapingControlFlow(stmt dst.Stmt) bool {
	found := false
	dst.Inspect(stmt, func(n dst.Node) bool {
		if found {
			return false
		}
		switch n.(type) {
		case *dst.FuncLit:
			return false
		case *dst.ReturnStmt, *dst.BranchStmt:
			found = true
			return false
		}
		return true
	})
	return found
}

// hasMultipleCalls reports whether stmt's subtree holds more than one call,
// outside a nested function literal.
func hasMultipleCalls(stmt dst.Stmt) bool {
	calls := 0
	dst.Inspect(stmt, func(n dst.Node) bool {
		switch node := n.(type) {
		case *dst.FuncLit:
			return false
		case *dst.CallExpr:
			// A type conversion such as []byte(s) or map[string]int(m) parses
			// as a CallExpr but is never a hookable call, so it must not count
			// toward the limit.
			if !ast.IsSyntacticConversion(node) {
				calls++
			}
		}
		return true
	})
	return calls > 1
}
