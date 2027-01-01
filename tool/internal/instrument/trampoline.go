// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"
	_ "embed"
	"fmt"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/imports"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

// -----------------------------------------------------------------------------
// Trampoline Jump
//
// We distinguish between three types of functions: RawFunc, TrampolineFunc, and
// HookFunc. RawFunc is the original function that needs to be instrumented.
// TrampolineFunc is the function that is generated to call the Before and
// After hooks, it serves as a trampoline to the original function. HookFunc is
// the function that is called at entrypoint and exitpoint of the RawFunc. The
// so-called "Trampoline Jump" snippet is inserted at start of raw func, it is
// guaranteed to be generated within one line to avoid confusing debugging, as
// its name suggests, it jumps to the trampoline function from raw function.

const (
	hookContextPublicType           = "HookContext"
	trampolineBeforeName            = "OtelBeforeTrampoline"
	trampolineAfterName             = "OtelAfterTrampoline"
	trampolineHookContextName       = "hookContext"
	trampolineHookContextType       = "OtelHookContext"
	trampolineAnyName               = "any"
	trampolineInterfaceType         = "interface{}"
	trampolineEmptyStructType       = "struct{}"
	trampolineSkipName              = "skip"
	trampolineSetParamName          = "SetParam"
	trampolineGetParamName          = "GetParam"
	trampolineSetReturnValName      = "SetReturnVal"
	trampolineGetReturnValName      = "GetReturnVal"
	trampolineGetReturnValCountName = "GetReturnValCount"
	trampolineSetSkipCallName       = "SetSkipCall"
	trampolineAnyItemsIdentifier    = "_otel_anyItems"
	trampolineAnyIndexIdentifier    = "_otel_anyIndex"
	trampolineValIdentifier         = "val"
	trampolineCtxIdentifier         = "c"
	trampolineParamsIdentifier      = "params"
	trampolineFuncNameIdentifier    = "funcName"
	trampolinePackageNameIdentifier = "packageName"
	trampolineReturnValsIdentifier  = "returnVals"
	trampolineHookContextImplType   = "HookContextImpl"
	trampolineBeforeNamePlaceholder = `"OtelBeforeNamePlaceholder"`
	trampolineAfterNamePlaceholder  = `"OtelAfterNamePlaceholder"`
	trampolineBefore                = true
	trampolineAfter                 = false
	unsafePackageName               = "unsafe"
	suppressHooksPackage            = "runtime"
	suppressHooksFuncName           = "SuppressHooks"
	unsuppressHooksFuncName         = "UnsuppressHooks"
	hooksSuppressedFuncName         = "HooksSuppressed"
	suppressHooksLinkName           = "otelc_SuppressHooks"
	unsuppressHooksLinkName         = "otelc_UnsuppressHooks"
	hooksSuppressedLinkName         = "otelc_HooksSuppressed"
	otelcInitDoneFuncName           = "OtelcInitDone"
	otelcInitDoneLinkName           = "otelc_OtelcInitDone"
)

// @@ Modification on this trampoline template should be cautious, as it imposes
// many implicit constraints on generated code, known constraints are as follows:
// - It's performance critical, so it should be as simple as possible
// - It should not import any package because there is no guarantee that package
//   is existed in import config during the compilation, one practical approach
//   is to use function variables and setup these variables in preprocess stage
// - It should not panic as this affects user application
// - Function and variable names are coupled with the framework, any modification
//   on them should be synced with the framework

//go:embed impl.tmpl
var templateImpl string

func (ip *instrumentPhase) addDecl(decl dst.Decl) {
	util.Assert(ip.target != nil, "sanity check")
	ip.target.Decls = append(ip.target.Decls, decl)
}

// ensureUnsafeImport ensures that the unsafe package is imported in ip.target.
// This is required when using //go:linkname directives.
func (ip *instrumentPhase) ensureUnsafeImport() {
	ensureUnsafeImportIn(ip.target)
}

func ensureUnsafeImportIn(root *dst.File) {
	if root == nil {
		return
	}
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.IMPORT {
			continue
		}
		for _, spec := range genDecl.Specs {
			if importSpec, ok2 := spec.(*dst.ImportSpec); ok2 &&
				importSpec.Path.Value == strconv.Quote(unsafePackageName) {
				return
			}
		}
	}
	unsafeImport := ast.ImportDecl(ast.IdentIgnore, unsafePackageName)
	root.Decls = append([]dst.Decl{unsafeImport}, root.Decls...)
}

// parsedTemplateImpl parses the static impl.tmpl source once per process;
// materializeTemplate runs once per instrumented func rule and clones this
// prototype instead of re-parsing, since cloning is significantly cheaper.
//
//nolint:gochecknoglobals // memoized parse of an embedded constant, not mutable state
var parsedTemplateImpl = sync.OnceValues(func() (*dst.File, error) {
	return ast.NewAstParser().ParseSource(templateImpl)
})

func (ip *instrumentPhase) materializeTemplate() error {
	// Read trampoline template and materialize before and after function
	// declarations based on that
	proto, err := parsedTemplateImpl()
	if err != nil {
		// Defensive: templateImpl is an embedded constant, so this error branch
		// is unreachable in practice unless the binary was built broken.
		return err
	}
	astRoot := util.AssertType[*dst.File](dst.Clone(proto))

	ip.varDecls = make([]dst.Decl, 0)
	ip.hookCtxMethods = make([]*dst.FuncDecl, 0)
	for _, node := range astRoot.Decls {
		// Materialize function declarations
		if decl, ok := node.(*dst.FuncDecl); ok {
			switch decl.Name.Name {
			case trampolineBeforeName:
				ip.beforeTrampFunc = decl
				ip.addDecl(decl)
			case trampolineAfterName:
				ip.afterTrampFunc = decl
				ip.addDecl(decl)
			default:
				if ast.HasReceiver(decl) {
					// We know exactly this is HookContextImpl method
					t := util.AssertType[*dst.StarExpr](decl.Recv.List[0].Type)
					t2 := util.AssertType[*dst.Ident](t.X)
					util.Assert(t2.Name == trampolineHookContextImplType, "sanity check")
					ip.hookCtxMethods = append(ip.hookCtxMethods, decl)
					ip.addDecl(decl)
				}
			}
		}
		// Materialize variable declarations
		if decl, ok := node.(*dst.GenDecl); ok {
			// No further processing for variable declarations, just append them
			//nolint:exhaustive // We have too many cases to cover, but we can't exhaustively cover them all
			switch decl.Tok {
			case token.VAR:
				ip.varDecls = append(ip.varDecls, decl)
			case token.TYPE:
				ip.hookCtxDecl = decl
				ip.addDecl(decl)
			default:
				util.ShouldNotReachHere()
			}
		}
	}
	util.Assert(ip.hookCtxDecl != nil &&
		ip.beforeTrampFunc != nil &&
		ip.afterTrampFunc != nil, "sanity check")
	util.Assert(len(ip.varDecls) > 0, "sanity check")
	return nil
}

func getNames(list *dst.FieldList) []string {
	var names []string
	for _, field := range list.List {
		for _, name := range field.Names {
			names = append(names, name.Name)
		}
	}
	return names
}

func getHookFuncName(t *rule.InstFuncRule, before bool) string {
	if before {
		return t.Before
	}
	return t.After
}

// hookLinkName is the local //go:linkname stub for a hook. The path hash
// keeps two hooks with the same short name from different packages distinct,
// and keeps the stub from colliding with a function of that name in the
// target file.
func hookLinkName(path, fnName string) string {
	return "otelc_hook_" + util.CRC32(path) + "_" + fnName
}

// parseHookFileCached parses file once per process and reuses the result
// across every hook lookup that touches it, whether for the same func rule
// looked up twice (createTrampoline and optimizeTJumps) or a different rule
// whose hook happens to live in a file already scanned for another rule.
func (ip *instrumentPhase) parseHookFileCached(file string) (*dst.File, error) {
	if root, ok := ip.parsedHookFiles[file]; ok {
		return root, nil
	}
	root, err := ast.ParseFileFast(file)
	if err != nil {
		return nil, err
	}
	if ip.parsedHookFiles == nil {
		ip.parsedHookFiles = make(map[string]*dst.File)
	}
	ip.parsedHookFiles[file] = root
	return root, nil
}

// hookPackageFiles returns the files in rule.ResolvedPath that the go command
// can compile into the hook package. It does not apply build constraints.
func hookPackageFiles(rule *rule.InstFuncRule) ([]string, error) {
	entries, err := os.ReadDir(rule.ResolvedPath)
	if err != nil {
		return nil, ex.Wrapf(err, "reading hook directory %s", rule.ResolvedPath)
	}
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !util.IsHookSourceFile(name, entry.IsDir()) {
			continue
		}
		files = append(files, filepath.Join(rule.ResolvedPath, name))
	}
	return files, nil
}

// findHookFile locates the file in rule.ResolvedPath that declares the hook
// function hookName and returns it with the declaration. The hooks are linked
// by the import path of rule.Path, so only the files the go command compiles
// into that package are searched: a subdirectory is another package, testdata
// is no package at all, and test files and files starting with "." or "_" are
// never built into it. Any of those files can declare the hook, so the before
// and after hooks of one rule may live in different files.
func (ip *instrumentPhase) findHookFile(rule *rule.InstFuncRule, hookName string) (string, *dst.FuncDecl, error) {
	files, err0 := hookPackageFiles(rule)
	if err0 != nil {
		return "", nil, err0
	}
	for _, file := range files {
		root, err := ip.parseHookFileCached(file)
		if err != nil {
			return "", nil, err
		}
		if decl := ast.FindFuncDeclWithoutRecv(root, hookName); decl != nil {
			return file, decl, nil
		}
	}
	return "", nil, ex.Newf("no hook %s found for %s from %v", hookName, rule.Func, files)
}

// getHookFunc resolves the Before/After hook function declaration for t.
func (ip *instrumentPhase) getHookFunc(t *rule.InstFuncRule, before bool) (*dst.FuncDecl, error) {
	_, hookFunc, err := ip.findHookFile(t, getHookFuncName(t, before))
	return hookFunc, err
}

func arrayTypeName(t *dst.ArrayType) string {
	lenStr := ""
	if t.Len != nil {
		switch l := t.Len.(type) {
		case *dst.BasicLit:
			lenStr = l.Value
		case *dst.Ident:
			lenStr = l.Name
		default:
			lenStr = ""
		}
	}
	return "[" + lenStr + "]" + baseTypeName(t.Elt)
}

func chanTypeName(t *dst.ChanType) string {
	switch t.Dir {
	case dst.SEND:
		return "chan<- " + baseTypeName(t.Value)
	case dst.RECV:
		return "<-chan " + baseTypeName(t.Value)
	default:
		return "chan " + baseTypeName(t.Value)
	}
}

func fieldListTypes(fl *dst.FieldList) []string {
	if fl == nil {
		return nil
	}
	var res []string
	for _, f := range fl.List {
		fType := baseTypeName(f.Type)
		if len(f.Names) > 0 {
			for range f.Names {
				res = append(res, fType)
			}
		} else {
			res = append(res, fType)
		}
	}
	return res
}

func funcTypeName(t *dst.FuncType) string {
	params := fieldListTypes(t.Params)
	results := fieldListTypes(t.Results)
	resStr := ""
	if len(results) == 1 {
		resStr = " " + results[0]
	} else if len(results) > 1 {
		resStr = " (" + strings.Join(results, ", ") + ")"
	}
	return "func(" + strings.Join(params, ", ") + ")" + resStr
}

func structTypeName(t *dst.StructType) string {
	if t.Fields == nil || len(t.Fields.List) == 0 {
		return trampolineEmptyStructType
	}
	parts := make([]string, 0, len(t.Fields.List))
	for _, f := range t.Fields.List {
		fType := baseTypeName(f.Type)
		if len(f.Names) == 0 {
			// Embedded field.
			parts = append(parts, fType)
			continue
		}
		for _, n := range f.Names {
			parts = append(parts, n.Name+" "+fType)
		}
	}
	return "struct{" + strings.Join(parts, "; ") + "}"
}

func interfaceTypeName(t *dst.InterfaceType) string {
	if t.Methods == nil || len(t.Methods.List) == 0 {
		return trampolineInterfaceType
	}
	parts := make([]string, 0, len(t.Methods.List))
	for _, m := range t.Methods.List {
		if len(m.Names) == 0 {
			// Embedded interface.
			parts = append(parts, baseTypeName(m.Type))
			continue
		}
		for _, n := range m.Names {
			sig := baseTypeName(m.Type)
			if ft, ok := m.Type.(*dst.FuncType); ok {
				sig = strings.TrimPrefix(funcTypeName(ft), "func")
			}
			parts = append(parts, n.Name+sig)
		}
	}
	return "interface{" + strings.Join(parts, "; ") + "}"
}

// baseTypeName normalizes a type expression for signature matching by stripping
// package qualifiers while preserving pointers and composite type constructors,
// so hook parameter types can be compared with the target's. Pointers are kept
// because the hook is linked to a declaration typed after the target (see
// addHookDecl): a hook that drops or adds a pointer would be handed a value of
// the wrong layout. Examples: *pkg.Type is *Type, []*int is []*int.
func baseTypeName(expr dst.Expr) string {
	switch t := expr.(type) {
	case *dst.Ident:
		if t.Name == trampolineAnyName {
			return trampolineInterfaceType
		}
		return t.Name
	case *dst.StarExpr:
		return "*" + baseTypeName(t.X)
	case *dst.SelectorExpr:
		return t.Sel.Name
	case *dst.ArrayType:
		return arrayTypeName(t)
	case *dst.Ellipsis:
		return "..." + baseTypeName(t.Elt)
	case *dst.MapType:
		return "map[" + baseTypeName(t.Key) + "]" + baseTypeName(t.Value)
	case *dst.ChanType:
		return chanTypeName(t)
	case *dst.InterfaceType:
		return interfaceTypeName(t)
	case *dst.StructType:
		return structTypeName(t)
	case *dst.FuncType:
		return funcTypeName(t)
	case *dst.IndexExpr:
		return indexListType(t.X, []dst.Expr{t.Index})
	case *dst.IndexListExpr:
		return indexListType(t.X, t.Indices)
	default:
		return ""
	}
}

// trampParamTypeName normalizes the type of a trampoline parameter for
// comparison with a hook parameter. The trampoline takes each target parameter
// by pointer (see buildTrampSignature), so that one pointer is not part of the
// type the hook receives.
func trampParamTypeName(expr dst.Expr) string {
	if star, ok := expr.(*dst.StarExpr); ok {
		return baseTypeName(star.X)
	}
	return baseTypeName(expr)
}

// indexListType builds a normalized name for a generic type instantiation
// (X[Index] or X[Index1, Index2, ...]) from its base type and index expressions.
func indexListType(x dst.Expr, indices []dst.Expr) string {
	parts := make([]string, 0, len(indices))
	for _, idx := range indices {
		parts = append(parts, baseTypeName(idx))
	}
	return baseTypeName(x) + "[" + strings.Join(parts, ", ") + "]"
}

// isAnyOrInterface reports whether the type string represents an empty interface (any / interface{}).
func isAnyOrInterface(s string) bool {
	return s == trampolineAnyName || s == trampolineInterfaceType
}

// sliceOrEllipsisElt returns the element type and true if s is a slice or ellipsis type.
func sliceOrEllipsisElt(s string) (string, bool) {
	if strings.HasPrefix(s, "[]") {
		return s[2:], true
	}
	if strings.HasPrefix(s, "...") {
		return s[3:], true
	}
	return "", false
}

func isHookContextType(t string) bool {
	return t == trampolineHookContextType || t == hookContextPublicType
}

// matchBaseType reports whether hookBase matches the expected trampBase type.
func matchBaseType(trampBase, hookBase string) bool {
	// The any-typed parameter can accept any trampoline parameter.
	if isAnyOrInterface(hookBase) {
		return true
	}
	if isHookContextType(trampBase) && isHookContextType(hookBase) {
		return true
	}
	if trampBase != "" && trampBase == hookBase {
		return true
	}
	if tElt, tOk := sliceOrEllipsisElt(trampBase); tOk {
		if hElt, hOk := sliceOrEllipsisElt(hookBase); hOk {
			// isAnyOrInterface(hElt) alone already covers the case where both
			// tElt and hElt are any/interface{}.
			return tElt == hElt || isAnyOrInterface(hElt)
		}
	}
	return false
}

// needsAnySliceConversion reports whether a hook parameter must receive a
// freshly built []any instead of the target's own variadic slice. This happens
// when the target is variadic with a non-interface element type (typically an
// unexported type the hook cannot name) and the hook declares ...any. Passing
// the target slice directly would make the hook read elements at the wrong
// stride and crash at runtime.
func needsAnySliceConversion(targetType, hookType dst.Expr) bool {
	targetElt, ok := targetType.(*dst.Ellipsis)
	if !ok {
		return false
	}
	hookElt, ok := hookType.(*dst.Ellipsis)
	if !ok {
		return false
	}
	return isAnyOrInterface(baseTypeName(hookElt.Elt)) && !isAnyOrInterface(baseTypeName(targetElt.Elt))
}

// hasAnyElement reports whether expr is a slice or variadic parameter whose
// element type is any/interface{}.
func hasAnyElement(expr dst.Expr) bool {
	elt, ok := sliceOrEllipsisElt(baseTypeName(expr))
	return ok && isAnyOrInterface(elt)
}

// validateVariadicHookParam rejects hook parameter forms that pass
// matchBaseType but cannot be generated into valid code or would corrupt the
// ABI across //go:linkname. An any-element slice and an any-element variadic
// share the same representation, so []any and ...any are interchangeable when
// the target element type is already any/interface{}. Otherwise a non-variadic
// target slice ([]T) must use plain any rather than []any or ...any, and a
// concrete variadic (...T) must use ...any. A plain any hook for a variadic of
// a type parameter is allowed: the unknown element type cannot be spread, so
// the hook receives the whole slice.
func validateVariadicHookParam(idx int, targetType, hookType dst.Expr, genericTypes *dst.FieldList) error {
	targetVariadic := ast.IsEllipsis(targetType)
	hookVariadic := ast.IsEllipsis(hookType)
	targetAnyElement := hasAnyElement(targetType)
	if targetVariadic {
		if ast.IsEmptyInterfaceType(hookType) {
			if containsTypeParameter(targetType, genericTypes) {
				return nil
			}
			return ex.Newf("hook func param %d: target parameter is variadic, use ...any instead of any", idx)
		}
		if !hookVariadic && !targetAnyElement && hasAnyElement(hookType) {
			return ex.Newf("hook func param %d: target parameter is variadic, use ...any instead of []any", idx)
		}
		return nil
	}
	if !targetAnyElement && hasAnyElement(hookType) {
		if hookVariadic {
			return ex.Newf("hook func param %d: target is not variadic, use any instead of ...any", idx)
		}
		return ex.Newf("hook func param %d: target slice element type is not any, use any instead of []any", idx)
	}
	return nil
}

// checkHookDecl checks if the hook function declaration is correct, i.e. if they
// have correct signature (parameter count and types)
func (ip *instrumentPhase) checkHookDecl(hookFunc *dst.FuncDecl, targetParams *dst.FieldList, before bool) error {
	return ip.checkHookDeclForRule(context.Background(), hookDeclContext{funcDecl: hookFunc}, targetParams, before)
}

func (ip *instrumentPhase) checkHookDeclForRule(
	ctx context.Context,
	hook hookDeclContext,
	targetParams *dst.FieldList,
	before bool,
) error {
	// TargetFunc:  func A(a int, b string) (ret string)
	// BeforeTramp: func B(a *int, b *string) (ctx *HookContext, skip bool)
	// BeforeHook:  func C(ctx *HookContext, a int, b string)
	if before {
		return ip.checkBeforeHookDecl(ctx, hook, targetParams)
	}

	// TargetFunc:  func A(a int, b string) (ret string)
	// AfterTramp:  func B(ctx *HookContext, ret *string)
	// AfterHook:   func C(ctx *HookContext, ret string)
	afterTrampParams := ast.SplitMultiNameFields(ip.afterTrampFunc.Type.Params)
	afterHookParams := ast.SplitMultiNameFields(hook.funcDecl.Type.Params)

	if len(afterHookParams.List) != len(afterTrampParams.List) {
		return ex.Newf("hook func signature mismatch, expected %d params, got %d",
			len(afterTrampParams.List), len(afterHookParams.List))
	}

	// All params must match (first is HookContext, rest are dereferenced)
	// (interface{} or any in hook accepts any type, used for generics)
	for i, trampField := range afterTrampParams.List {
		hookType := afterHookParams.List[i].Type
		trampBase := trampParamTypeName(trampField.Type)
		hookBase := baseTypeName(hookType)
		if !matchBaseType(trampBase, hookBase) {
			expected := trampBase
			if expected == trampolineHookContextType {
				expected = hookContextPublicType
			}
			return ex.Newf("hook func param %d type mismatch, expected %s, got %s",
				i, expected, hookBase)
		}
		if i > 0 {
			targetType := targetExprForCheck(trampField.Type, nil, i, false)
			if err := validateVariadicHookParam(i, targetType, hookType, nil); err != nil {
				return err
			}
			if err := ip.checkParamInterfaceMethodSets(ctx, interfaceCheckSlot{
				hook:        hook,
				hookIdx:     i,
				targetIdx:   i,
				before:      false,
				errParamIdx: i,
				trampBase:   trampBase,
				hookBase:    hookBase,
			}, trampField.Type, nil, hookType); err != nil {
				return err
			}
		}
	}
	return nil
}

func (ip *instrumentPhase) checkBeforeHookDecl(
	ctx context.Context,
	hook hookDeclContext,
	targetParams *dst.FieldList,
) error {
	beforeTrampParams := ast.SplitMultiNameFields(ip.beforeTrampFunc.Type.Params)
	beforeHookParams := ast.SplitMultiNameFields(hook.funcDecl.Type.Params)

	if len(beforeHookParams.List) != len(beforeTrampParams.List)+1 {
		return ex.Newf("hook func signature mismatch, expected %d params, got %d",
			len(beforeTrampParams.List)+1, len(beforeHookParams.List))
	}

	// First param must be HookContext
	if baseTypeName(beforeHookParams.List[0].Type) != hookContextPublicType {
		return ex.Newf("hook func first param must be %s, got %s",
			hookContextPublicType, baseTypeName(beforeHookParams.List[0].Type))
	}

	// Remaining params must match dereferenced trampoline params
	// (interface{} or any in hook accepts any type, used for generics)
	var genericTypes *dst.FieldList
	if targetParams != nil && ip.targetFunc != nil {
		genericTypes = ip.targetFunc.Type.TypeParams
		if ip.target != nil {
			genericTypes = ip.findTargetGenericType(ip.target, ip.targetFunc)
		}
	}
	for i, trampField := range beforeTrampParams.List {
		hookType := beforeHookParams.List[i+1].Type
		trampBase := trampParamTypeName(trampField.Type)
		hookBase := baseTypeName(hookType)
		if !matchBaseType(trampBase, hookBase) {
			return ex.Newf("hook func param %d type mismatch, expected %s, got %s",
				i+1, trampBase, hookBase)
		}
		targetRaw := targetExprForCheck(trampField.Type, targetParams, i, true)
		if targetParams != nil || (!ast.IsEllipsis(hookType) && hasAnyElement(hookType)) {
			if err := validateVariadicHookParam(i+1, targetRaw, hookType, genericTypes); err != nil {
				return err
			}
		}
		if err := ip.checkParamInterfaceMethodSets(ctx, interfaceCheckSlot{
			hook:        hook,
			hookIdx:     i + 1,
			targetIdx:   i,
			before:      true,
			errParamIdx: i + 1,
			trampBase:   trampBase,
			hookBase:    hookBase,
		}, trampField.Type, targetParams, hookType); err != nil {
			return err
		}
	}
	return nil
}

func (ip *instrumentPhase) callBeforeHook(t *rule.InstFuncRule) error {
	// A ...any hook parameter cannot receive the target's own variadic slice
	// when the element type is not an interface (e.g. an unexported type): the
	// hook would read the elements at the wrong stride and crash. Copy the
	// elements into a fresh []any and spread that instead.
	hookFunc, err := ip.getHookFunc(t, true)
	if err != nil {
		return err
	}
	hookParams := ast.SplitMultiNameFields(hookFunc.Type.Params)
	targetParams := findTargetParamType(ip.targetFunc)
	genericTypes := ip.findTargetGenericType(ip.target, ip.targetFunc)
	isEllipsis := func(i int) bool {
		return ast.IsEllipsis(targetParams.List[i].Type) &&
			!containsTypeParameter(targetParams.List[i].Type, genericTypes)
	}

	args := []dst.Expr{ast.Ident(trampolineHookContextName)}
	spread := false
	for i, field := range ip.beforeTrampFunc.Type.Params.List {
		for _, name := range field.Names {
			switch {
			case needsAnySliceConversion(targetParams.List[i].Type, hookParams.List[i+1].Type):
				args = append(args, anySliceSpread(name.Name))
				spread = true
			case isEllipsis(i):
				// If the parameter is a variadic parameter, pass "*param..." to
				// the hook function, otherwise pass "*param"
				args = append(args, ast.DereferenceOf(ast.Ident(name.Name+"...")))
			default:
				args = append(args, ast.DereferenceOf(ast.Ident(name.Name)))
			}
		}
	}
	fnName := hookLinkName(t.Path, getHookFuncName(t, trampolineBefore))
	call := ast.CallTo(fnName, nil, args)
	// The converted []any is the last argument, so spreading is expressed on
	// the hook call itself.
	call.Ellipsis = spread
	cond, err := ip.hookGuardCond(fnName, t.AllowPreInit)
	if err != nil {
		return err
	}
	iff := &dst.IfStmt{Cond: cond, Body: ast.Block(ast.ExprStmt(call))}
	insertAt(ip.beforeTrampFunc, iff, len(ip.beforeTrampFunc.Body.List)-1)
	return nil
}

// anySliceSpread builds an expression that copies the variadic slice paramName
// into a new []interface{} and spreads it, so a ...any hook receives one
// argument per element even when the target's element type is not an interface.
func anySliceSpread(paramName string) dst.Expr {
	src := func() dst.Expr { return ast.DereferenceOf(ast.Ident(paramName)) }
	items := func() dst.Expr { return ast.Ident(trampolineAnyItemsIdentifier) }
	index := func() dst.Expr { return ast.Ident(trampolineAnyIndexIdentifier) }
	loop := &dst.RangeStmt{
		Key: index(),
		Tok: token.DEFINE,
		X:   src(),
		Body: ast.Block(&dst.AssignStmt{
			Lhs: []dst.Expr{ast.IndexExpr(items(), index())},
			Tok: token.ASSIGN,
			Rhs: []dst.Expr{ast.IndexExpr(src(), index())},
		}),
	}
	makeCall := ast.CallTo("make", nil, []dst.Expr{
		ast.ArrayType(ast.InterfaceType()),
		ast.CallTo("len", nil, []dst.Expr{src()}),
	})
	body := ast.BlockStmts(
		&dst.AssignStmt{
			Lhs: []dst.Expr{items()},
			Tok: token.DEFINE,
			Rhs: []dst.Expr{makeCall},
		},
		loop,
		ast.ReturnStmt([]dst.Expr{items()}),
	)
	lit := &dst.FuncLit{
		Type: &dst.FuncType{
			Params:  &dst.FieldList{Opening: true, Closing: true},
			Results: &dst.FieldList{List: []*dst.Field{{Type: ast.ArrayType(ast.InterfaceType())}}},
		},
		Body: body,
	}
	return &dst.CallExpr{Fun: lit}
}

func (ip *instrumentPhase) callAfterHook(t *rule.InstFuncRule) error {
	var args []dst.Expr
	for i, field := range ip.afterTrampFunc.Type.Params.List {
		// If it's the first HookContext parameter, pass it directly
		if i == 0 {
			args = append(args, ast.Ident(trampolineHookContextName))
			continue
		}
		for _, name := range field.Names {
			// Pass "*param" to the hook function directly, we don't need to care
			// about the variadic parameter here since variadic parameters can
			// not appear in the result list.
			args = append(args, ast.DereferenceOf(ast.Ident(name.Name)))
		}
	}
	fnName := hookLinkName(t.Path, getHookFuncName(t, trampolineAfter))
	call := ast.ExprStmt(ast.CallTo(fnName, nil, args))
	cond, err := ip.hookGuardCond(fnName, t.AllowPreInit)
	if err != nil {
		return err
	}
	iff := &dst.IfStmt{Cond: cond, Body: ast.Block(call)}
	insertAtEnd(ip.afterTrampFunc, iff)
	return nil
}

// hookGuardCond builds the condition that gates a trampoline's call to its
// real hook function. Every build checks the hook var and, unconditionally,
// that package initialization (including main's) has finished, since a hook
// running before that point can observe state its own package has not set
// up yet (see "Package initialization order" in docs/troubleshooting.md).
// The check is skipped when the target itself is an init function: init
// functions only ever run before OtelcInitDone reports true, so the gate
// would silently drop every hook attached to one.
// A rule with allow_pre_init enabled also skips this readiness check.
// Builds that also use //otelc:ignore additionally check that hooks are not
// suppressed on the current goroutine.
func (ip *instrumentPhase) hookGuardCond(fnName string, allowPreInit bool) (dst.Expr, error) {
	notNil := &dst.BinaryExpr{X: ast.Ident(fnName), Op: token.NEQ, Y: ast.Nil()}
	cond := dst.Expr(notNil)
	if !allowPreInit && !ip.targetFuncIsInit() {
		initDone, err := ip.initDoneCond()
		if err != nil {
			return nil, err
		}
		cond = &dst.BinaryExpr{X: notNil, Op: token.LAND, Y: initDone}
	}
	if !ip.buildUsesIgnoreDirective {
		return cond, nil
	}
	callName := hooksSuppressedLinkName
	if ip.isSuppressHooksPackage() {
		callName = hooksSuppressedFuncName
	} else if err := ip.ensureRuntimeLinknameDecl(
		ip.target, hooksSuppressedLinkName, hooksSuppressedFuncName, true,
	); err != nil {
		return nil, err
	}
	notSuppressed := &dst.UnaryExpr{
		Op: token.NOT,
		X:  ast.CallTo(callName, nil, nil),
	}
	return &dst.BinaryExpr{X: cond, Op: token.LAND, Y: notSuppressed}, nil
}

// initDoneCond builds a call to the linknamed runtime.OtelcInitDone, which
// reports whether every package's init functions, including main's, have
// finished running.
func (ip *instrumentPhase) initDoneCond() (dst.Expr, error) {
	callName := otelcInitDoneLinkName
	if ip.isSuppressHooksPackage() {
		callName = otelcInitDoneFuncName
	} else if err := ip.ensureRuntimeLinknameDecl(
		ip.target, otelcInitDoneLinkName, otelcInitDoneFuncName, true,
	); err != nil {
		return nil, err
	}
	return ast.CallTo(callName, nil, nil), nil
}

// isSuppressHooksPackage reports whether the package currently being
// compiled is the runtime package itself
func (ip *instrumentPhase) isSuppressHooksPackage() bool {
	return util.FindFlagValue(ip.compileArgs, "-p") == suppressHooksPackage
}

// targetFuncIsInit reports whether the function being instrumented is a
// package-level init function. init functions never observe OtelcInitDone
// as true while they themselves are running.
func (ip *instrumentPhase) targetFuncIsInit() bool {
	return ip.targetFunc != nil && !ast.HasReceiver(ip.targetFunc) && ip.targetFunc.Name.Name == "init"
}

// ensureRuntimeLinknameDecl emits a bodyless //go:linkname declaration linking
// localName to runtime.<runtimeName> once per compiled package, along with a
// blank import of unsafe on the file receiving the declaration. It returns an
// error if root already declares a function named localName: silently
// treating that as the generated declaration would make the guard call
// whatever that function does instead of the real runtime readiness check.
func (ip *instrumentPhase) ensureRuntimeLinknameDecl(
	root *dst.File, localName, runtimeName string, returnsBool bool,
) error {
	if root == nil || ip.isSuppressHooksPackage() {
		return nil
	}
	if ip.emittedHookDecls == nil {
		ip.emittedHookDecls = make(map[string]struct{})
	}
	if _, seen := ip.emittedHookDecls[localName]; seen {
		return nil
	}
	ip.emittedHookDecls[localName] = struct{}{}
	if ast.FindFuncDeclWithoutRecv(root, localName) != nil {
		return ex.Newf(
			"package %s already declares a function named %q; otelc needs that name "+
				"for its own runtime.%s readiness check, so it must be renamed",
			root.Name.Name, localName, runtimeName,
		)
	}
	ensureUnsafeImportIn(root)
	var results *dst.FieldList
	if returnsBool {
		results = &dst.FieldList{List: []*dst.Field{{Type: ast.Ident("bool")}}}
	}
	funcDecl := &dst.FuncDecl{
		Name: ast.Ident(localName),
		Type: &dst.FuncType{
			Func:    false,
			Params:  &dst.FieldList{},
			Results: results,
		},
		Decs: dst.FuncDeclDecorations{
			NodeDecs: ast.LineComments(
				fmt.Sprintf("//go:linkname %s %s.%s", localName, suppressHooksPackage, runtimeName),
			),
		},
	}
	root.Decls = append(root.Decls, funcDecl)
	return nil
}

func (ip *instrumentPhase) addHookDecl(t *rule.InstFuncRule, paramTypes *dst.FieldList, before bool) error {
	origName := getHookFuncName(t, before)
	fnName := hookLinkName(t.Path, origName)
	if ip.emittedHookDecls == nil {
		ip.emittedHookDecls = make(map[string]struct{})
	}
	if _, seen := ip.emittedHookDecls[fnName]; seen {
		return nil
	}
	if ast.FindFuncDeclWithoutRecv(ip.target, fnName) != nil {
		ip.emittedHookDecls[fnName] = struct{}{}
		return nil
	}
	funcDecl := &dst.FuncDecl{
		Name: ast.Ident(fnName),
		Type: &dst.FuncType{
			Func:   false,
			Params: paramTypes,
		},
		Decs: dst.FuncDeclDecorations{
			NodeDecs: ast.LineComments(
				fmt.Sprintf("//go:linkname %s %s.%s", fnName, util.LinknameSymbolPrefix(t.Path), origName),
			),
		},
	}
	ip.addDecl(funcDecl)
	ip.emittedHookDecls[fnName] = struct{}{}
	return nil
}

func insertAt(funcDecl *dst.FuncDecl, stmt dst.Stmt, index int) {
	stmts := funcDecl.Body.List
	newStmts := make([]dst.Stmt, 0, len(stmts)+1)
	newStmts = append(newStmts, stmts[:index]...)
	newStmts = append(newStmts, stmt)
	newStmts = append(newStmts, stmts[index:]...)
	funcDecl.Body.List = newStmts
}

func insertAtEnd(funcDecl *dst.FuncDecl, stmt dst.Stmt) {
	insertAt(funcDecl, stmt, len(funcDecl.Body.List))
}

func (ip *instrumentPhase) renameTrampFunc(t *rule.InstFuncRule) {
	// Randomize trampoline function names
	ip.beforeTrampFunc.Name.Name = makeName(t, ip.targetFunc, trampolineBefore)
	dst.Inspect(ip.beforeTrampFunc, func(node dst.Node) bool {
		if basicLit, ok := node.(*dst.BasicLit); ok {
			// Replace OtelBeforeTrampolinePlaceHolder to real hook func name
			if basicLit.Value == trampolineBeforeNamePlaceholder {
				basicLit.Value = strconv.Quote(t.Before)
			}
		}
		return true
	})
	ip.afterTrampFunc.Name.Name = makeName(t, ip.targetFunc, trampolineAfter)
	dst.Inspect(ip.afterTrampFunc, func(node dst.Node) bool {
		if basicLit, ok := node.(*dst.BasicLit); ok {
			if basicLit.Value == trampolineAfterNamePlaceholder {
				basicLit.Value = strconv.Quote(t.After)
			}
		}
		return true
	})
}

func addHookContext(list *dst.FieldList) {
	hookCtx := ast.Field(
		trampolineHookContextName,
		ast.Ident(trampolineHookContextType),
	)
	list.List = append([]*dst.Field{hookCtx}, list.List...)
}

// findTargetParamType finds the parameter list of the target function
//
// func (recv *Type1) Target(arg1 Type2, arg2 Type3, ...) (ret1 Type4, ret2 Type5, ...)
// ->
// [recv *Type1, arg1 Type2, arg2 Type3, ...]
func findTargetParamType(targetFunc *dst.FuncDecl) *dst.FieldList {
	paramTypes := &dst.FieldList{}
	idx := 0
	if ast.HasReceiver(targetFunc) {
		splitRecv := ast.SplitMultiNameFields(targetFunc.Recv)
		recvField := util.AssertType[*dst.Field](dst.Clone(splitRecv.List[0]))
		for _, names := range recvField.Names {
			names.Name = fmt.Sprintf("%s%d", "recv", idx)
			idx++
		}
		paramTypes.List = append(paramTypes.List, recvField)
	}
	idx = 0
	splitParams := ast.SplitMultiNameFields(targetFunc.Type.Params)
	for _, field := range splitParams.List {
		paramField := util.AssertType[*dst.Field](dst.Clone(field))
		for _, names := range paramField.Names {
			names.Name = fmt.Sprintf("%s%d", "param", idx)
			idx++
		}
		paramTypes.List = append(paramTypes.List, paramField)
	}
	return paramTypes
}

// findTargetResultType finds the result list of the target function
//
// func (recv *Type1) Target(arg1 Type2, arg2 Type3, ...) (ret1 Type4, ret2 Type5, ...)
// ->
// [ret1 Type4, ret2 Type5, ...]
func findTargetResultType(targetFunc *dst.FuncDecl) *dst.FieldList {
	paramTypes := &dst.FieldList{}
	if targetFunc.Type.Results != nil {
		splitResults := ast.SplitMultiNameFields(targetFunc.Type.Results)
		idx := 0
		for _, field := range splitResults.List {
			retField := util.AssertType[*dst.Field](dst.Clone(field))
			for _, names := range retField.Names {
				names.Name = fmt.Sprintf("%s%d", "arg", idx)
				idx++
			}
			paramTypes.List = append(paramTypes.List, retField)
		}
	}
	return paramTypes
}

// findTargetGenericType finds the type parameter list of the target function
//
// func (c *Type1[K]) Target[V any]() V
// ->
// [K, V]
func findTargetGenericType(file *dst.File, targetFunc *dst.FuncDecl) *dst.FieldList {
	return extractTargetGenericType(file, targetFunc)
}

func (ip *instrumentPhase) findTargetGenericType(file *dst.File, targetFunc *dst.FuncDecl) *dst.FieldList {
	return mergeTypeParamLists(ip.extractReceiverParams(file, targetFunc), targetFunc.Type.TypeParams)
}

func (ip *instrumentPhase) extractReceiverParams(file *dst.File, targetFunc *dst.FuncDecl) *dst.FieldList {
	if !ast.HasReceiver(targetFunc) {
		return nil
	}
	params, _ := extractReceiverTypeParamsWithLookup(
		file,
		targetFunc.Recv.List[0].Type,
		ip.findSiblingGenericTypeDecl,
	)
	return params
}

func extractTargetGenericType(file *dst.File, targetFunc *dst.FuncDecl) *dst.FieldList {
	var recvParams *dst.FieldList
	if ast.HasReceiver(targetFunc) {
		recvParams = extractReceiverTypeParams(file, targetFunc.Recv.List[0].Type)
	}
	return mergeTypeParamLists(recvParams, targetFunc.Type.TypeParams)
}

func mergeTypeParamLists(recvParams, funcParams *dst.FieldList) *dst.FieldList {
	var combined *dst.FieldList
	switch {
	case recvParams != nil && funcParams != nil:
		list := make([]*dst.Field, 0, len(recvParams.List)+len(funcParams.List))
		list = append(list, recvParams.List...)
		list = append(list, funcParams.List...)
		combined = &dst.FieldList{List: list}
	case recvParams != nil:
		combined = recvParams
	case funcParams != nil:
		combined = funcParams
	default:
		return nil
	}
	return util.AssertType[*dst.FieldList](dst.Clone(combined))
}

// pointTo replaces the types of fields with pointers to them, so that the
// trampoline function can modify the target function's parameters and results.
func pointTo(fields *dst.FieldList) {
	for _, field := range fields.List {
		field.Type = ast.DereferenceOf(desugarType(field))
	}
}

func (ip *instrumentPhase) buildTrampSignature(before bool) {
	_ = ip.buildTrampSignatureWithContext(context.Background(), "", before)
}

func (ip *instrumentPhase) buildTrampSignatureWithContext(
	ctx context.Context,
	ruleName string,
	before bool,
) error {
	var recvParams *dst.FieldList
	if ast.HasReceiver(ip.targetFunc) {
		var siblingImports map[string]string
		recvParams, siblingImports = extractReceiverTypeParamsWithLookup(
			ip.target,
			ip.targetFunc.Recv.List[0].Type,
			ip.findSiblingGenericTypeDecl,
		)
		if recvParams != nil {
			recvParams = util.AssertType[*dst.FieldList](dst.Clone(recvParams))
		}
		if len(siblingImports) > 0 && recvParams != nil {
			if err := ip.resolveSiblingConstraintImports(ctx, ruleName, recvParams, siblingImports); err != nil {
				return err
			}
		}
	}
	typeParams := mergeTypeParamLists(recvParams, ip.targetFunc.Type.TypeParams)

	var fields *dst.FieldList
	if before {
		beforeTramp := ip.beforeTrampFunc
		beforeTramp.Type.Params = findTargetParamType(ip.targetFunc)
		beforeTramp.Type.TypeParams = typeParams
		fields = beforeTramp.Type.Params
	} else {
		afterTramp := ip.afterTrampFunc
		afterTramp.Type.Params = findTargetResultType(ip.targetFunc)
		afterTramp.Type.TypeParams = typeParams
		fields = afterTramp.Type.Params
	}
	pointTo(fields)

	// If it's after trampoline, add hook context as the first parameter
	if !before {
		addHookContext(fields)
	}
	return nil
}

func (ip *instrumentPhase) buildHookSignature(
	ctx context.Context,
	t *rule.InstFuncRule,
	before bool,
) (*dst.FieldList, error) {
	// TargetFunc: func A(a int, b string) (ret string)
	// BeforeHook: func B(ctx *HookContext, a int, b string)
	// AfterHook:  func C(ctx *HookContext, ret string)
	var paramTypes, genericTypes *dst.FieldList
	if before {
		paramTypes = findTargetParamType(ip.targetFunc)
	} else {
		paramTypes = findTargetResultType(ip.targetFunc)
	}
	// Keep a pristine copy of the target parameters: it is the source of truth
	// for whether a parameter is variadic, before HookContext is prepended and
	// before type parameters are replaced with any.
	var targetParams *dst.FieldList
	if before {
		targetParams = util.AssertType[*dst.FieldList](dst.Clone(paramTypes))
	}
	addHookContext(paramTypes)

	// Replace type parameters with interface{}
	genericTypes = ip.findTargetGenericType(ip.target, ip.targetFunc)
	for _, field := range paramTypes.List {
		field.Type = replaceTypeParamsWithAny(field.Type, genericTypes)
	}
	// Get the hook function declaration
	hookFile, hookFunc, err := ip.resolveHookDeclAndFile(t, before)
	if err != nil {
		return nil, err
	}
	hook := hookDeclContext{rule: t, file: hookFile, funcDecl: hookFunc}
	// Check if the hook function declaration is correct
	err = ip.checkHookDeclForRule(ctx, hook, targetParams, before)
	if err != nil {
		return nil, err
	}
	// If a hook function's signature includes an empty interface parameter
	// (interface{}, any, or an anonymous interface embedding only empty
	// interfaces), we must treat it as the definitive type, overriding the
	// preliminary type inferred from the trampoline function. This is because
	// the trampoline inherits its type from the target function, which may
	// contain unexported types. Non-empty anonymous interfaces keep their method
	// set so the linkname stub preserves the iface ABI instead of decaying to
	// eface (interface{}).
	hookParamTypes := ast.SplitMultiNameFields(hookFunc.Type.Params)
	util.Assert(len(hookParamTypes.List) == len(paramTypes.List), "sanity check")
	for i, field := range hookParamTypes.List {
		switch {
		case ip.isEmptyHookInterface(ctx, hook, i, field.Type):
			paramTypes.List[i].Type = ast.InterfaceType()
		case targetParams != nil && i > 0 &&
			needsAnySliceConversion(targetParams.List[i-1].Type, field.Type):
			// A ...any hook accepts the target variadic values one by one; the
			// declaration must stay variadic even though the element type is
			// not an interface.
			paramTypes.List[i].Type = ast.Ellipsis(ast.InterfaceType())
		}
	}
	return paramTypes, nil
}

func assignString(assignStmt *dst.AssignStmt, val string) bool {
	rhs := assignStmt.Rhs
	if len(rhs) == 1 {
		rhsExpr := rhs[0]
		if basicLit, ok := rhsExpr.(*dst.BasicLit); ok {
			if basicLit.Kind == token.STRING {
				basicLit.Value = strconv.Quote(val)
				return true
			}
		}
	}
	return false
}

func assignSliceLiteral(assignStmt *dst.AssignStmt, vals []dst.Expr) bool {
	rhs := assignStmt.Rhs
	if len(rhs) == 1 {
		rhsExpr := rhs[0]
		if compositeLit, ok := rhsExpr.(*dst.CompositeLit); ok {
			elems := compositeLit.Elts
			elems = append(elems, vals...)
			compositeLit.Elts = elems
			return true
		}
	}
	return false
}

// populateHookContext populates the hook context before hook invocation
func (ip *instrumentPhase) populateHookContext(before bool) bool {
	funcDecl := ip.beforeTrampFunc
	if !before {
		funcDecl = ip.afterTrampFunc
	}
	for _, stmt := range funcDecl.Body.List {
		if assignStmt, ok := stmt.(*dst.AssignStmt); ok {
			lhs := assignStmt.Lhs
			if sel, ok1 := lhs[0].(*dst.SelectorExpr); ok1 {
				switch sel.Sel.Name {
				case trampolineFuncNameIdentifier:
					util.Assert(before, "sanity check")
					// hookContext.FuncName = "..."
					assigned := assignString(assignStmt, ip.targetFunc.Name.Name)
					util.Assert(assigned, "sanity check")
				case trampolinePackageNameIdentifier:
					util.Assert(before, "sanity check")
					// hookContext.PackageName = "..."
					assigned := assignString(assignStmt, ip.target.Name.Name)
					util.Assert(assigned, "sanity check")
				default:
					// hookContext.Params = []interface{}{...} or
					// hookContext.(*HookContextImpl).Params[0] = &int
					names := getNames(funcDecl.Type.Params)
					vals := make([]dst.Expr, 0, len(names))
					for i, name := range names {
						if i == 0 && !before {
							// SKip first hookContext parameter for after
							continue
						}
						vals = append(vals, ast.Ident(name))
					}
					assigned := assignSliceLiteral(assignStmt, vals)
					util.Assert(assigned, "sanity check")
				}
			}
		}
	}
	return true
}

// -----------------------------------------------------------------------------
// Dynamic HookContext API Generation
//
// This is somewhat challenging, as we need to generate type-aware HookContext
// APIs, which means we need to generate a bunch of switch statements to handle
// different types of parameters. Different RawFuncs in the same package may have
// different types of parameters, all of them should have their own HookContext
// implementation, thus we need to generate a bunch of HookContextImpl{suffix}
// types and methods to handle them. The suffix is generated based on the rule
// suffix, so that we can distinguish them from each other.

// implementHookContext effectively "implements" the HookContext interface by
// renaming occurrences of HookContextImpl to HookContextImpl{suffix} in the
// trampoline template
func (ip *instrumentPhase) implementHookContext(t *rule.InstFuncRule) {
	suffix := t.Identity()
	structType := util.AssertType[*dst.TypeSpec](ip.hookCtxDecl.Specs[0])
	util.Assert(structType.Name.Name == trampolineHookContextImplType,
		"sanity check")
	structType.Name.Name += suffix             // type declaration
	for _, method := range ip.hookCtxMethods { // method declaration
		t1 := util.AssertType[*dst.StarExpr](method.Recv.List[0].Type)
		t2 := util.AssertType[*dst.Ident](t1.X)
		t2.Name += suffix
	}
	for _, node := range []dst.Node{ip.beforeTrampFunc, ip.afterTrampFunc} {
		dst.Inspect(node, func(node dst.Node) bool {
			if ident, ok1 := node.(*dst.Ident); ok1 {
				if ident.Name == trampolineHookContextImplType {
					ident.Name += suffix
					return false
				}
			}
			return true
		})
	}
}

func setValue(field string, idx int, t dst.Expr) *dst.CaseClause {
	// Slots are written through the stored pointer. A nil val can't be asserted
	// to any type, so write the zero value instead.
	se := ast.SelectorExpr(ast.Ident(trampolineCtxIdentifier), field)
	target := func() dst.Expr {
		ie := ast.IndexExpr(se, ast.IntLit(idx))
		te := ast.TypeAssertExpr(ie, ast.DereferenceOf(t))
		return ast.DereferenceOf(ast.ParenExpr(te))
	}
	nonNilAssign := ast.AssignStmt(target(), ast.TypeAssertExpr(ast.Ident(trampolineValIdentifier), t))
	tClone := util.AssertType[dst.Expr](dst.Clone(t))
	nilAssign := ast.AssignStmt(target(), ast.DereferenceOf(ast.CallTo("new", nil, ast.Exprs(tClone))))

	ifStmt := &dst.IfStmt{
		Cond: &dst.BinaryExpr{X: ast.Ident(trampolineValIdentifier), Op: token.EQL, Y: ast.Nil()},
		Body: ast.Block(nilAssign),
		Else: ast.Block(nonNilAssign),
	}
	return ast.SwitchCase(ast.Exprs(ast.IntLit(idx)), ast.Stmts(ifStmt))
}

func getValue(field string, idx int, t dst.Expr) *dst.CaseClause {
	// return *(c.Params[idx].(*int))
	se := ast.SelectorExpr(ast.Ident(trampolineCtxIdentifier), field)
	ie := ast.IndexExpr(se, ast.IntLit(idx))
	te := ast.TypeAssertExpr(ie, ast.DereferenceOf(t))
	pe := ast.ParenExpr(te)
	de := ast.DereferenceOf(pe)
	ret := ast.ReturnStmt(ast.Exprs(de))
	caseClause := ast.SwitchCase(
		ast.Exprs(ast.IntLit(idx)),
		ast.Stmts(ret),
	)
	return caseClause
}

func getParamClause(idx int, t dst.Expr) *dst.CaseClause {
	return getValue(trampolineParamsIdentifier, idx, t)
}

func setParamClause(idx int, t dst.Expr) *dst.CaseClause {
	return setValue(trampolineParamsIdentifier, idx, t)
}

func getReturnValClause(idx int, t dst.Expr) *dst.CaseClause {
	return getValue(trampolineReturnValsIdentifier, idx, t)
}

func setReturnValClause(idx int, t dst.Expr) *dst.CaseClause {
	return setValue(trampolineReturnValsIdentifier, idx, t)
}

type siblingGenericTypeDecl struct {
	typeParams    *dst.FieldList
	importAliases map[string]string
}

type genericTypeLookup func(typeName string) (*dst.FieldList, map[string]string)

// extractReceiverTypeParams extracts type parameters from a receiver type expression
// For example: *GenStruct[T] or GenStruct[T, U] -> FieldList with T and U as type parameters
//
// file is the source file the receiver was declared in. When it contains the
// matching generic type declaration (e.g. type GenStruct[T comparable] struct{...}),
// each parameter's real constraint is recovered from it instead of being widened to
// any. Constraints are matched positionally against that declaration's own type
// parameters, since a method receiver is free to use different names for them
// (type GenStruct[T comparable] struct{} but func (s GenStruct[U]) M(v U) is valid
// Go; U is still constrained by comparable). If no matching declaration is found in
// file, the constraint falls back to any, as before.
func extractReceiverTypeParams(file *dst.File, recvType dst.Expr) *dst.FieldList {
	params, _ := extractReceiverTypeParamsWithLookup(file, recvType, nil)
	return params
}

func extractReceiverTypeParamsWithLookup(
	file *dst.File,
	recvType dst.Expr,
	siblingLookup genericTypeLookup,
) (*dst.FieldList, map[string]string) {
	switch t := recvType.(type) {
	case *dst.StarExpr:
		// *GenStruct[T] - recurse into X
		return extractReceiverTypeParamsWithLookup(file, t.X, siblingLookup)
	case *dst.IndexExpr:
		// GenStruct[T] - single type parameter
		if ident, ok := t.Index.(*dst.Ident); ok {
			original, siblingImports := lookupGenericTypeDecl(file, receiverBaseTypeName(t.X), siblingLookup)
			nameMap := receiverNameMap(original, []dst.Expr{t.Index})
			return &dst.FieldList{
				List: []*dst.Field{{
					Names: []*dst.Ident{ident},
					Type:  remapConstraintNames(receiverConstraintAt(original, 0), nameMap),
				}},
			}, siblingImports
		}
	case *dst.IndexListExpr:
		// GenStruct[T, U, ...] - multiple type parameters
		original, siblingImports := lookupGenericTypeDecl(file, receiverBaseTypeName(t.X), siblingLookup)
		nameMap := receiverNameMap(original, t.Indices)
		fields := make([]*dst.Field, 0, len(t.Indices))
		for i, idx := range t.Indices {
			if ident, ok := idx.(*dst.Ident); ok {
				fields = append(fields, &dst.Field{
					Names: []*dst.Ident{ident},
					Type:  remapConstraintNames(receiverConstraintAt(original, i), nameMap),
				})
			}
		}
		if len(fields) > 0 {
			return &dst.FieldList{List: fields}, siblingImports
		}
	}
	return nil, nil
}

func lookupGenericTypeDecl(
	file *dst.File,
	typeName string,
	siblingLookup genericTypeLookup,
) (*dst.FieldList, map[string]string) {
	if decl := findGenericTypeDecl(file, typeName); decl != nil {
		return decl, nil
	}
	if siblingLookup != nil {
		return siblingLookup(typeName)
	}
	return nil, nil
}

// receiverNameMap maps a generic type declaration's parameter names to the
// names the method receiver uses for them. A receiver is free to rename the
// type parameters (type M[K any, V any] with func (m M[A, B]) M()), and the
// mapping is positional, so declaration parameter K at position 0 maps to
// receiver name A. Only genuine renames are recorded; identical names are left
// out so the returned map is empty in the common case.
func receiverNameMap(declParams *dst.FieldList, recvArgs []dst.Expr) map[string]string {
	declNames := typeParamDeclNames(declParams)
	nameMap := make(map[string]string)
	for i, arg := range recvArgs {
		ident, ok := arg.(*dst.Ident)
		if !ok || i >= len(declNames) {
			continue
		}
		if declNames[i] != "" && declNames[i] != ident.Name {
			nameMap[declNames[i]] = ident.Name
		}
	}
	return nameMap
}

// typeParamDeclNames returns a type parameter list's names in positional order,
// flattening grouped parameters (type M[K, V any] declares K then V).
func typeParamDeclNames(params *dst.FieldList) []string {
	if params == nil {
		return nil
	}
	var names []string
	for _, field := range params.List {
		if len(field.Names) == 0 {
			names = append(names, "")
			continue
		}
		for _, name := range field.Names {
			names = append(names, name.Name)
		}
	}
	return names
}

// remapConstraintNames rewrites type parameter identifiers inside a constraint
// so it reads in the receiver's naming rather than the declaration's. An
// inter-parameter constraint refers to a sibling parameter by the declaration's
// name (type M[K any, V ~[]K] carries ~[]K on V), and the receiver may have
// renamed that sibling. Cloning the constraint verbatim would leave the
// trampoline referring to a name it never declares, so the generated code would
// not compile; renaming the identifiers keeps every reference in scope. With no
// renames the constraint is returned untouched.
func remapConstraintNames(constraint dst.Expr, nameMap map[string]string) dst.Expr {
	if len(nameMap) == 0 {
		return constraint
	}
	// Not every identifier inside a constraint references a type parameter.
	// A qualified type names a package and a symbol (the fmt and Stringer in
	// fmt.Stringer), and an interface method or struct field declares its own
	// name. Those positions belong to unrelated symbols that may happen to
	// match a declaration parameter's name, so renaming them would rewrite the
	// wrong thing: with type M[Stringer any, V fmt.Stringer] and receiver
	// M[A, B], a blanket rename turns fmt.Stringer into the nonexistent fmt.A.
	// Collect them first, then rename only what is left.
	named := make(map[*dst.Ident]struct{})
	dst.Inspect(constraint, func(node dst.Node) bool {
		switch n := node.(type) {
		case *dst.SelectorExpr:
			named[n.Sel] = struct{}{}
			if pkg, ok := n.X.(*dst.Ident); ok {
				named[pkg] = struct{}{}
			}
		case *dst.Field:
			for _, name := range n.Names {
				named[name] = struct{}{}
			}
		}
		return true
	})

	dst.Inspect(constraint, func(node dst.Node) bool {
		ident, ok := node.(*dst.Ident)
		if !ok {
			return true
		}
		if _, isName := named[ident]; isName {
			return true
		}
		if renamed, found := nameMap[ident.Name]; found {
			ident.Name = renamed
		}
		return true
	})
	return constraint
}

// receiverBaseTypeName returns the local identifier naming a receiver's generic
// type, e.g. "GenStruct" for the X in GenStruct[T]. Only a plain identifier can be
// looked up in file's own declarations, so anything else (there is currently no
// valid Go receiver form that produces anything else) returns "".
func receiverBaseTypeName(x dst.Expr) string {
	if ident, ok := x.(*dst.Ident); ok {
		return ident.Name
	}
	return ""
}

// findGenericTypeDecl searches file's top-level declarations for a generic type
// declaration named typeName and returns its type parameter list (with each
// parameter's real constraint, not any), or nil if no such declaration is found in
// file.
func findGenericTypeDecl(file *dst.File, typeName string) *dst.FieldList {
	if file == nil || typeName == "" {
		return nil
	}
	for _, decl := range file.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.TYPE {
			continue
		}
		for _, spec := range genDecl.Specs {
			typeSpec, isTypeSpec := spec.(*dst.TypeSpec)
			if isTypeSpec && typeSpec.Name.Name == typeName {
				return typeSpec.TypeParams
			}
		}
	}
	return nil
}

func (ip *instrumentPhase) findSiblingGenericTypeDecl(typeName string) (*dst.FieldList, map[string]string) {
	if ip == nil || typeName == "" || len(ip.compileArgs) == 0 {
		return nil, nil
	}
	ip.loadSiblingGenericTypeDecls()
	if decl, ok := ip.genericTypeDecls[typeName]; ok {
		return decl.typeParams, decl.importAliases
	}
	return nil, nil
}

func (ip *instrumentPhase) loadSiblingGenericTypeDecls() {
	if ip.genericTypeDecls == nil {
		ip.genericTypeDecls = make(map[string]*siblingGenericTypeDecl)
	}
	if ip.loadedGenericFiles == nil {
		ip.loadedGenericFiles = make(map[string]bool)
	}
	for _, srcFile := range packageSourceFiles(ip.compileArgs) {
		clean := filepath.Clean(srcFile)
		if ip.loadedGenericFiles[clean] {
			continue
		}
		if ip.currentSourceFile != "" && clean == ip.currentSourceFile {
			continue
		}
		ip.loadedGenericFiles[clean] = true
		parsed, err := ast.NewAstParser().Parse(clean, 0)
		if err != nil {
			ip.Debug("Skipping sibling file in generic type lookup", "file", clean, "error", err)
			continue
		}
		importAliases := ast.ImportAliasMap(parsed, ip.importNames)
		recordFileGenericTypeDecls(parsed, importAliases, ip.genericTypeDecls)
	}
}

func recordFileGenericTypeDecls(
	file *dst.File,
	importAliases map[string]string,
	out map[string]*siblingGenericTypeDecl,
) {
	for _, decl := range file.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.TYPE {
			continue
		}
		for _, spec := range genDecl.Specs {
			typeSpec, isTypeSpec := spec.(*dst.TypeSpec)
			if !isTypeSpec || typeSpec.TypeParams == nil || len(typeSpec.TypeParams.List) == 0 {
				continue
			}
			out[typeSpec.Name.Name] = &siblingGenericTypeDecl{
				typeParams:    typeSpec.TypeParams,
				importAliases: importAliases,
			}
		}
	}
}

func (ip *instrumentPhase) resolveSiblingConstraintImports(
	ctx context.Context,
	ruleName string,
	typeParams *dst.FieldList,
	siblingImports map[string]string,
) error {
	var selectors []*dst.SelectorExpr
	for _, field := range typeParams.List {
		if field.Type == nil {
			continue
		}
		dst.Inspect(field.Type, func(node dst.Node) bool {
			if sel, ok := node.(*dst.SelectorExpr); ok {
				selectors = append(selectors, sel)
			}
			return true
		})
	}
	if len(selectors) == 0 {
		return nil
	}

	existingAliases, err := imports.Existing(ctx, ip.target, ip.importNames)
	if err != nil {
		return ex.Wrapf(err, "inspecting target imports for %s", ruleName)
	}
	takenNames := collectTargetConstraintTakenNames(ip.target, ip.targetFunc, typeParams, existingAliases)
	shadowed := fieldListNames(typeParams)

	pendingByPath := make(map[string]string)
	pendingByAlias := make(map[string]string)
	for _, sel := range selectors {
		pkgIdent, ok := sel.X.(*dst.Ident)
		if !ok {
			continue
		}
		importPath, imported := siblingImports[pkgIdent.Name]
		if !imported || pkgIdent.Name == "_" || pkgIdent.Name == "." {
			continue
		}
		if existing := existingAliasForPath(existingAliases, importPath, shadowed); existing != "" {
			pkgIdent.Name = existing
			continue
		}
		if pending, exists := pendingByPath[importPath]; exists {
			pkgIdent.Name = pending
			continue
		}
		alias := freeConstraintImportAlias(pkgIdent.Name, takenNames)
		takenNames[alias] = true
		pendingByPath[importPath] = alias
		pendingByAlias[alias] = importPath
		pkgIdent.Name = alias
	}
	if len(pendingByAlias) == 0 {
		return nil
	}
	return ip.addRuleImports(ctx, ip.target, pendingByAlias, ruleName)
}

func existingAliasForPath(
	existingAliases map[string]string,
	importPath string,
	shadowed map[string]bool,
) string {
	for _, alias := range slices.Sorted(maps.Keys(existingAliases)) {
		if alias != "_" && alias != "." && !shadowed[alias] && existingAliases[alias] == importPath {
			return alias
		}
	}
	return ""
}

func freeConstraintImportAlias(preferred string, taken map[string]bool) string {
	if preferred != "" && preferred != "_" && preferred != "." && !taken[preferred] {
		return preferred
	}
	base := "otelc_" + preferred
	if preferred == "" || preferred == "_" || preferred == "." {
		base = "otelc_pkg"
	}
	if !taken[base] {
		return base
	}
	for i := 1; ; i++ {
		candidate := base + strconv.Itoa(i)
		if !taken[candidate] {
			return candidate
		}
	}
}

func collectTargetConstraintTakenNames(
	target *dst.File,
	targetFunc *dst.FuncDecl,
	typeParams *dst.FieldList,
	existingAliases map[string]string,
) map[string]bool {
	taken := make(map[string]bool)
	for alias := range existingAliases {
		if alias != "_" && alias != "." {
			taken[alias] = true
		}
	}
	if target != nil {
		for _, decl := range target.Decls {
			recordTopLevelDeclNames(decl, taken)
		}
	}
	if targetFunc != nil {
		mergeNamesInto(taken, signatureNames(targetFunc))
		if targetFunc.Type != nil {
			mergeNamesInto(taken, fieldListNames(targetFunc.Type.TypeParams))
		}
	}
	mergeNamesInto(taken, fieldListNames(typeParams))
	return taken
}

func recordTopLevelDeclNames(decl dst.Decl, names map[string]bool) {
	switch d := decl.(type) {
	case *dst.FuncDecl:
		if d.Recv == nil {
			addLocalName(names, d.Name)
		}
	case *dst.GenDecl:
		for _, spec := range d.Specs {
			switch s := spec.(type) {
			case *dst.ValueSpec:
				for _, name := range s.Names {
					addLocalName(names, name)
				}
			case *dst.TypeSpec:
				addLocalName(names, s.Name)
			}
		}
	}
}

// receiverConstraintAt returns a clone of the constraint type at position idx in
// original's type parameter list, or the any identifier if original is nil or has
// no parameter at that position. original's fields are walked positionally, rather
// than indexed directly, because a single field can carry multiple names sharing one
// constraint (e.g. [T, U comparable]).
func receiverConstraintAt(original *dst.FieldList, idx int) dst.Expr {
	if original != nil {
		pos := 0
		for _, field := range original.List {
			n := len(field.Names)
			if n == 0 {
				n = 1
			}
			if idx < pos+n {
				return util.AssertType[dst.Expr](dst.Clone(field.Type))
			}
			pos += n
		}
	}
	return ast.Ident(trampolineAnyName) // Type constraint for the parameter
}

// desugarType desugars parameter type to its original type, if parameter
// is type of ...T, it will be converted to []T
func desugarType(param *dst.Field) dst.Expr {
	if ft, ok := param.Type.(*dst.Ellipsis); ok {
		return ast.ArrayType(ft.Elt)
	}
	return param.Type
}

func rewriteParamMethods(
	targetFunc *dst.FuncDecl,
	genericTypes *dst.FieldList,
	methodSetParam, methodGetParam *dst.BlockStmt,
) {
	idx := 0
	addClause := func(t dst.Expr) {
		if referencesTypeParameter(t, genericTypes) {
			methodSetParam.List = append(methodSetParam.List,
				panicClause(idx, fmt.Sprintf("SetParam is unsupported for generic parameter at index %d", idx)))
			methodGetParam.List = append(methodGetParam.List,
				panicClause(idx, fmt.Sprintf("GetParam is unsupported for generic parameter at index %d", idx)))
			idx++
			return
		}
		methodSetParam.List = append(methodSetParam.List, setParamClause(idx, t))
		methodGetParam.List = append(methodGetParam.List, getParamClause(idx, t))
		idx++
	}

	if ast.HasReceiver(targetFunc) {
		addClause(targetFunc.Recv.List[0].Type)
	}
	for _, param := range targetFunc.Type.Params.List {
		paramType := desugarType(param)
		for range param.Names {
			addClause(paramType)
		}
	}
}

func rewriteReturnValMethods(
	targetFunc *dst.FuncDecl,
	genericTypes *dst.FieldList,
	methodSetRetVal, methodGetRetVal *dst.BlockStmt,
) {
	idx := 0
	for _, retval := range targetFunc.Type.Results.List {
		retType := desugarType(retval)
		for range retval.Names {
			if referencesTypeParameter(retType, genericTypes) {
				getMsg := fmt.Sprintf("GetReturnVal is unsupported for generic return value at index %d", idx)
				setMsg := fmt.Sprintf("SetReturnVal is unsupported for generic return value at index %d", idx)
				methodGetRetVal.List = append(methodGetRetVal.List, panicClause(idx, getMsg))
				methodSetRetVal.List = append(methodSetRetVal.List, panicClause(idx, setMsg))
				idx++
				continue
			}
			methodGetRetVal.List = append(methodGetRetVal.List, getReturnValClause(idx, retType))
			methodSetRetVal.List = append(methodSetRetVal.List, setReturnValClause(idx, retType))
			idx++
		}
	}
}

func (ip *instrumentPhase) rewriteHookContextMethods() {
	util.Assert(len(ip.hookCtxMethods) > 4, "sanity check")
	var methodSetParam, methodGetParam, methodGetRetVal, methodSetRetVal *dst.FuncDecl
	for _, decl := range ip.hookCtxMethods {
		switch decl.Name.Name {
		case trampolineSetParamName:
			methodSetParam = decl
		case trampolineGetParamName:
			methodGetParam = decl
		case trampolineGetReturnValName:
			methodGetRetVal = decl
		case trampolineSetReturnValName:
			methodSetRetVal = decl
		}
	}

	// Type parameters aren't in scope in the non-generic HookContextImpl methods.
	// Only slots that reference them must panic.
	genericTypes := ip.findTargetGenericType(ip.target, ip.targetFunc)

	// nil handling now lives inside each case, so the type switch is always the
	// first statement of every Get/Set method.
	findSwitchBlock := func(fn *dst.FuncDecl) *dst.BlockStmt {
		stmt := util.AssertType[*dst.SwitchStmt](fn.Body.List[0])
		body := stmt.Body
		body.List = nil
		return body
	}
	methodSetParamBody := findSwitchBlock(methodSetParam)
	methodGetParamBody := findSwitchBlock(methodGetParam)
	rewriteParamMethods(ip.targetFunc, genericTypes, methodSetParamBody, methodGetParamBody)

	// Rewrite SetReturnVal and GetReturnVal methods
	if ip.targetFunc.Type.Results != nil {
		methodSetRetValBody := findSwitchBlock(methodSetRetVal)
		methodGetRetValBody := findSwitchBlock(methodGetRetVal)
		rewriteReturnValMethods(ip.targetFunc, genericTypes, methodSetRetValBody, methodGetRetValBody)
	}
}

// panicClause returns a switch case that panics with message.
func panicClause(idx int, message string) *dst.CaseClause {
	panicStmt := ast.ExprStmt(
		ast.CallTo("panic", nil, []dst.Expr{
			&dst.BasicLit{
				Kind:  token.STRING,
				Value: strconv.Quote(message),
			},
		}),
	)
	return ast.SwitchCase(ast.Exprs(ast.IntLit(idx)), ast.Stmts(panicStmt))
}

// containsTypeParameterInExprs checks if any expression in exprs contains a type parameter
func containsTypeParameterInExprs(exprs []dst.Expr, typeParams *dst.FieldList) bool {
	for _, expr := range exprs {
		if containsTypeParameter(expr, typeParams) {
			return true
		}
	}
	return false
}

// containsTypeParameterInFields checks if any field in fields contains a type parameter
func containsTypeParameterInFields(fields, typeParams *dst.FieldList) bool {
	if fields == nil {
		return false
	}
	for _, field := range fields.List {
		if containsTypeParameter(field.Type, typeParams) {
			return true
		}
	}
	return false
}

// containsTypeParameter checks if a type expression contains any type parameters
func containsTypeParameter(t dst.Expr, typeParams *dst.FieldList) bool {
	if typeParams == nil || t == nil {
		return false
	}
	if isTypeParameter(t, typeParams) {
		return true
	}

	switch tType := t.(type) {
	case *dst.StarExpr:
		return containsTypeParameter(tType.X, typeParams)
	case *dst.ArrayType:
		return containsTypeParameter(tType.Elt, typeParams)
	case *dst.MapType:
		return containsTypeParameter(tType.Key, typeParams) || containsTypeParameter(tType.Value, typeParams)
	case *dst.ChanType:
		return containsTypeParameter(tType.Value, typeParams)
	case *dst.Ellipsis:
		return containsTypeParameter(tType.Elt, typeParams)
	case *dst.IndexExpr:
		return containsTypeParameter(tType.X, typeParams) || containsTypeParameter(tType.Index, typeParams)
	case *dst.IndexListExpr:
		return containsTypeParameter(tType.X, typeParams) || containsTypeParameterInExprs(tType.Indices, typeParams)
	case *dst.ParenExpr:
		return containsTypeParameter(tType.X, typeParams)
	case *dst.StructType:
		return containsTypeParameterInFields(tType.Fields, typeParams)
	case *dst.InterfaceType:
		return containsTypeParameterInFields(tType.Methods, typeParams)
	case *dst.FuncType:
		return containsTypeParameterInFields(tType.Params, typeParams) ||
			containsTypeParameterInFields(tType.Results, typeParams)
	case *dst.Ident, *dst.SelectorExpr:
		return false
	default:
		return false
	}
}

// isTypeParameter checks if a type expression is a bare type parameter identifier
func isTypeParameter(t dst.Expr, typeParams *dst.FieldList) bool {
	if typeParams == nil || t == nil {
		return false
	}
	ident, ok := t.(*dst.Ident)
	if !ok {
		return false
	}
	// Check if this identifier matches any type parameter name
	for _, field := range typeParams.List {
		for _, name := range field.Names {
			if name.Name == ident.Name {
				return true
			}
		}
	}
	return false
}

// referencesTypeParameter checks if a type expression references a type parameter.
// Parameter and field names that match a type-parameter name do not count as type references.
func referencesTypeParameter(t dst.Expr, typeParams *dst.FieldList) bool {
	return containsTypeParameter(t, typeParams)
}

// replaceTypeParamsWithAny widens any type expression containing type parameters to interface{}.
//
// Widening is intentionally all-or-nothing: composite types containing type parameters
// (such as []T, map[K]V, or chan T) must not be structurally rewritten into corresponding
// interface-containing composite types (e.g. []interface{}), because in Go a concrete
// parameterized type like []T is not assignable to []interface{}. Instead, the entire parameter
// type is widened to interface{} to preserve assignability at the hook boundary so the
// trampoline can pass concrete argument values directly to the hook function.
func replaceTypeParamsWithAny(t dst.Expr, typeParams *dst.FieldList) dst.Expr {
	if containsTypeParameter(t, typeParams) {
		return ast.InterfaceType()
	}

	return t
}

func (ip *instrumentPhase) callHookFunc(ctx context.Context, t *rule.InstFuncRule, before bool) error {
	// Build hook function signature and check if it is correct
	paramTypes, err := ip.buildHookSignature(ctx, t, before)
	if err != nil {
		return err
	}
	// Add the body-less real hook function declaration. They will be linked to
	// the real hook function.
	err = ip.addHookDecl(t, paramTypes, before)
	if err != nil {
		return err
	}
	// Add the function call to the real hook code.
	if before {
		if err = ip.callBeforeHook(t); err != nil {
			return err
		}
	} else {
		if err = ip.callAfterHook(t); err != nil {
			return err
		}
	}
	// Fulfill the hook context before calling the real hook code.
	if typedHookContext(ip.target, ip.targetFunc) {
		if before {
			ip.populateTypedBeforeTrampoline()
		} else {
			ip.populateTypedAfterTrampoline()
		}
		return nil
	}
	if !ip.populateHookContext(before) {
		return ex.New("failed to populate hook context")
	}
	return nil
}

// passRetValsToBefore hands the target's return values to the Before trampoline
// of a hook that may replace the call, so that SetReturnVal can set what the
// skipped call returns:
//
//	if ctx, skip := otel_trampoline_before(&arg, &retval); skip {
//
// Other Before hooks don't get them: taking their address makes the return
// values of every call escape to the heap.
func (ip *instrumentPhase) passRetValsToBefore(tjump *tJump, retVals []string) error {
	if tjump.rule.Before == "" || len(retVals) == 0 {
		return nil
	}
	hookFunc, err := ip.getHookFunc(tjump.rule, trampolineBefore)
	if err != nil {
		return err
	}
	if !mayReplaceCall(hookFunc) {
		return nil
	}
	tjump.beforeRetVals = true

	results := findTargetResultType(tjump.target)
	pointTo(results)
	params := ip.beforeTrampFunc.Type.Params
	params.List = append(params.List, results.List...)

	retNames := getNames(results)
	if tjump.typedContext {
		ip.passTypedRetValsToBefore(retNames)
	} else {
		// hookContext.returnVals = []interface{}{arg0, arg1, ...}
		vals := make([]dst.Expr, 0, len(retVals))
		for _, name := range retNames {
			vals = append(vals, ast.Ident(name))
		}
		assign := ast.AssignStmt(
			ast.SelectorExpr(ast.Ident(trampolineHookContextName), trampolineReturnValsIdentifier),
			ast.CompositeLit(ast.ArrayType(ast.InterfaceType()), vals),
		)
		// The template starts with the panic guard and the creation of hookContext.
		const afterContextCreation = 2
		insertAt(ip.beforeTrampFunc, assign, afterContextCreation)
	}

	init := util.AssertType[*dst.AssignStmt](tjump.ifStmt.Init)
	call := util.AssertType[*dst.CallExpr](init.Rhs[0])
	call.Args = append(call.Args, createTrampArgs(retVals)...)
	return nil
}

func (ip *instrumentPhase) createTrampoline(ctx context.Context, t *rule.InstFuncRule) error {
	// Ensure unsafe package is imported since we use //go:linkname directives
	ip.ensureUnsafeImport()
	// Materialize various declarations from template file, no one wants to see
	// a bunch of manual AST code generation, isn't it?
	err := ip.materializeTemplate()
	if err != nil {
		return err
	}
	// Implement HookContext interface methods dynamically
	ip.implementHookContext(t)
	// Make all HookContext methods type-aware according to the target function
	// signature.
	if typedHookContext(ip.target, ip.targetFunc) {
		if err = ip.rewriteTypedHookContextForRule(t); err != nil {
			return err
		}
	} else {
		ip.rewriteHookContextMethods()
	}
	// Rename template function to trampoline function
	ip.renameTrampFunc(t)
	// Build types of trampoline functions. The parameters of the Before trampoline
	// function are the same as the target function, the parameters of the After
	// trampoline function are the same as the target function.
	// Generate calls to real hook functions
	if t.Before != "" {
		if err = ip.buildTrampSignatureWithContext(ctx, t.Name, trampolineBefore); err != nil {
			return err
		}
		err = ip.callHookFunc(ctx, t, trampolineBefore)
		if err != nil {
			return err
		}
	}
	if t.After != "" {
		if err = ip.buildTrampSignatureWithContext(ctx, t.Name, trampolineAfter); err != nil {
			return err
		}
		err = ip.callHookFunc(ctx, t, trampolineAfter)
		if err != nil {
			return err
		}
	}
	return nil
}
