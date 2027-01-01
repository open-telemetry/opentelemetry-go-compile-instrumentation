// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"
	_ "embed"
	"fmt"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	tJumpLabel       = "/* __TRAMPOLINE_JUMP_IF__ */"
	otelcGlobalsFile = "otelc.globals.go"
)

func makeName(r *rule.InstFuncRule, funcDecl *dst.FuncDecl, isBefore bool) string {
	prefix := trampolineAfterName
	if isBefore {
		prefix = trampolineBeforeName
	}
	return fmt.Sprintf("%s_%s%s",
		prefix, funcDecl.Name.Name, r.Identity())
}

func findJumpPoint(jumpIf *dst.IfStmt) *dst.BlockStmt {
	// Multiple func rules may apply to the same function, we need to find the
	// appropriate jump point to insert trampoline jump.
	if len(jumpIf.Decs.If) == 1 && jumpIf.Decs.If[0] == tJumpLabel {
		// Insert trampoline jump within the else block
		elseBlock := util.AssertType[*dst.BlockStmt](jumpIf.Else)
		if len(elseBlock.List) > 1 {
			// One trampoline jump already exists, recursively find last one
			ifStmt := util.AssertType[*dst.IfStmt](elseBlock.List[len(elseBlock.List)-1])
			return findJumpPoint(ifStmt)
		}
		// Otherwise, this is the appropriate jump point
		return elseBlock
	}
	return nil
}

// syntheticNamer returns a generator of "prefix_hash_N" identifiers. hash is
// a per-rule value (see InstFuncRule.Identity) folded into every generated
// name to prevent conflicts with other identifiers.
// The signature (receiver, type parameters, parameters, and results) is still
// checked defensively so the generator never reuses a name that is already
// declared there or one it has already generated.
func syntheticNamer(funcDecl *dst.FuncDecl, hash string) func(prefix string) string {
	taken := make(map[string]bool)
	for _, list := range []*dst.FieldList{
		funcDecl.Recv,
		funcDecl.Type.TypeParams,
		funcDecl.Type.Params,
		funcDecl.Type.Results,
	} {
		if list == nil {
			continue
		}
		for _, field := range list.List {
			for _, name := range field.Names {
				taken[name.Name] = true
			}
		}
	}
	idx := 0
	return func(prefix string) string {
		for {
			name := fmt.Sprintf("%s_%s_%d", prefix, hash, idx)
			idx++
			if !taken[name] {
				taken[name] = true
				return name
			}
		}
	}
}

func collectReturnValues(funcDecl *dst.FuncDecl, hash string) []string {
	// Add explicit names for return values, they can be further referenced if
	// we're willing
	var retVals []string // nil by default
	if retList := funcDecl.Type.Results; retList != nil {
		next := syntheticNamer(funcDecl, hash)
		for _, field := range retList.List {
			util.Assert(field.Type != nil, "why not otherwise")
			if field.Names == nil {
				// Unnamed Return Values, e.g. func() (int, string)
				// Rename (for referenceability)
				name := next(unnamedRetValName)
				field.Names = []*dst.Ident{ast.Ident(name)}
				// Collect (for further use)
				retVals = append(retVals, name)
			} else {
				// Named Return Values, e.g. func() (a int, b string)
				// Collect only (for further use)
				for _, name := range field.Names {
					if name.Name == ast.IdentIgnore {
						name.Name = next(ignoredRetValName)
					}
					retVals = append(retVals, name.Name)
				}
			}
		}
	}

	return retVals
}

func collectArguments(funcDecl *dst.FuncDecl, hash string) []string {
	args := make([]string, 0)
	next := syntheticNamer(funcDecl, hash)
	if ast.HasReceiver(funcDecl) {
		nameBlankReceiverTypeParams(funcDecl.Recv.List[0].Type, next)
		if recv := funcDecl.Recv.List[0]; recv.Names != nil {
			// Named receiver, e.g. func (r R) F() {} or func (_ R) F() {}
			receiver := recv.Names[0].Name
			if receiver == ast.IdentIgnore {
				// Blank receiver: recv.Names holds "_" rather than being nil,
				// so it falls into this branch, but "_" cannot have its
				// address taken during trampoline generation the way a named
				// receiver can. Assign it a generated name instead.
				receiver = next(ignoredParam)
				recv.Names[0].Name = receiver
			}
			args = append(args, receiver)
		} else {
			// Unnamed receiver, e.g. func (R) F() {}
			receiver := next(ignoredParam)
			funcDecl.Recv.List[0].Names = []*dst.Ident{ast.Ident(receiver)}
			args = append(args, receiver)
		}
	}
	nameBlankFuncTypeParams(funcDecl.Type.TypeParams, next)
	for _, field := range funcDecl.Type.Params.List {
		util.Assert(field.Type != nil, "why not otherwise")
		if field.Names == nil {
			// Unnamed Parameters, e.g. func(int, string){}
			// Assign a name for these parameters and collect it then
			name := next(ignoredParam)
			field.Names = []*dst.Ident{ast.Ident(name)}
			args = append(args, name)
		} else {
			// Named Parameters, e.g. func(a int, b string){}
			for _, name := range field.Names {
				if name.Name == ast.IdentIgnore {
					name.Name = next(ignoredParam)
				}
				args = append(args, name.Name)
			}
		}
	}
	return args
}

// nameBlankReceiverTypeParams gives each blank type parameter of a generic
// receiver, such as the _ in func (s *Set[_]) Len() int, a generated name.
// The trampolines declare the receiver's type parameters again and the jump
// passes them as type arguments, but _ cannot be used as a type.
func nameBlankReceiverTypeParams(recvType dst.Expr, next func(prefix string) string) {
	if star, ok := recvType.(*dst.StarExpr); ok {
		recvType = star.X
	}
	var indices []dst.Expr
	switch t := recvType.(type) {
	case *dst.IndexExpr:
		indices = []dst.Expr{t.Index}
	case *dst.IndexListExpr:
		indices = t.Indices
	}
	for _, index := range indices {
		if ident, ok := index.(*dst.Ident); ok && ident.Name == ast.IdentIgnore {
			ident.Name = next(ignoredTypeParam)
		}
	}
}

// nameBlankFuncTypeParams gives each blank type parameter of a generic
// function, such as the _ in func First[T any, _ comparable](x T) T, a
// generated name. The trampolines declare the function's type parameters
// again and the jump passes them as type arguments, but _ cannot be used
// as a type.
func nameBlankFuncTypeParams(typeParams *dst.FieldList, next func(prefix string) string) {
	if typeParams == nil {
		return
	}
	for _, field := range typeParams.List {
		for _, name := range field.Names {
			if name.Name == ast.IdentIgnore {
				name.Name = next(ignoredTypeParam)
			}
		}
	}
}

func createTrampArgs(names []string) []dst.Expr {
	exprs := make([]dst.Expr, 0, len(names))
	for _, name := range names {
		util.Assert(name != ast.IdentIgnore, "must be processed before")
		exprs = append(exprs, ast.AddressOf(name))
	}
	return exprs
}

func createTJumpIf(file *dst.File, t *rule.InstFuncRule, funcDecl *dst.FuncDecl,
	args, retVals []string,
) *dst.IfStmt {
	funcSuffix := t.Identity()
	argsToBefore := createTrampArgs(args)
	argsToAfter := createTrampArgs(retVals)
	if typedHookContext(file, funcDecl) {
		argsToAfter = append(createTrampArgs(args), argsToAfter...)
	}
	argHookContext := ast.Ident(trampolineHookContextName + funcSuffix)
	argsToAfter = append([]dst.Expr{argHookContext}, argsToAfter...)
	beforeCallName := makeName(t, funcDecl, true)
	afterCallName := makeName(t, funcDecl, false)
	typeParams := findTargetGenericType(file, funcDecl)
	beforeCall := ast.CallTo(beforeCallName, typeParams, argsToBefore)
	afterCall := ast.CallTo(afterCallName, typeParams, argsToAfter)
	tjumpInit := ast.DefineStmts(
		ast.Exprs(
			ast.Ident(trampolineHookContextName+funcSuffix),
			ast.Ident(trampolineSkipName+funcSuffix),
		),
		ast.Exprs(beforeCall),
	)
	tjumpCond := ast.Ident(trampolineSkipName + funcSuffix)
	tjumpReturn := make([]dst.Expr, 0, len(retVals))
	for _, retVal := range retVals {
		tjumpReturn = append(tjumpReturn, ast.Ident(retVal))
	}
	tjumpBody := ast.BlockStmts(
		ast.ExprStmt(afterCall),
		ast.ReturnStmt(tjumpReturn),
	)
	tjumpElse := ast.Block(ast.DeferStmt(afterCall))
	tjump := ast.IfStmt(tjumpInit, tjumpCond, tjumpBody, tjumpElse)
	tjump.Decs.If.Append(tJumpLabel)
	return tjump
}

func insertToFunc(funcDecl *dst.FuncDecl, tjump *dst.IfStmt) {
	found := false
	if len(funcDecl.Body.List) > 0 {
		firstStmt := funcDecl.Body.List[0]
		if ifStmt, ok := firstStmt.(*dst.IfStmt); ok {
			point := findJumpPoint(ifStmt)
			if point != nil {
				point.List = append(point.List, ast.EmptyStmt())
				point.List = append(point.List, tjump)
				found = true
			}
		}
	}
	if !found {
		// The line directive pass marks the trampoline-jump-if as generated
		// code and restores the position of the original code after it.
		funcDecl.Body.List = append([]dst.Stmt{tjump}, funcDecl.Body.List...)
	}
}

func (ip *instrumentPhase) insertTJump(ctx context.Context, t *rule.InstFuncRule, funcDecl *dst.FuncDecl) error {
	util.Assert(funcDecl.Name.Name == t.Func, "sanity check")

	// Record the target function for the whole trampoline creation process
	ip.targetFunc = funcDecl

	// Collect return values from target function
	retVals := collectReturnValues(funcDecl, t.Identity())

	// Collect all arguments from target function, including the receiver
	args := collectArguments(funcDecl, t.Identity())

	// Generate the trampoline-jump-if. The trampoline-jump-if is a conditional
	// jump that jumps to the trampoline function, it looks something like this
	//
	//	if ctx, skip := otel_trampoline_before(&arg); skip {
	//	    otel_trampoline_after(ctx, &retval)
	//	    return ...
	//	} else {
	//	    defer otel_trampoline_after(ctx, &retval)
	//	    ...
	//	}
	//
	// The trampoline function is just a relay station that properly assembles
	// the context, handles exceptions, etc, and ultimately jumps to the real
	// hook code. By inserting trampoline-jump-if at the target function entry,
	// we can intercept the original function and execute before/after hooks.
	ifStmt := createTJumpIf(ip.target, t, funcDecl, args, retVals)

	// Record the trampoline-jump-if as they can be optimized later, they are
	// performance-critical
	tjump := &tJump{
		target: funcDecl, ifStmt: ifStmt, rule: t,
		typedContext: typedHookContext(ip.target, funcDecl),
	}
	ip.tjumps = append(ip.tjumps, tjump)

	// Find if there is already a trampoline-jump-if, insert new tjump if so,
	// otherwise prepend to block body.
	insertToFunc(funcDecl, ifStmt)

	// Trampoline-jump-if ultimately jumps to the trampoline function, which
	// typically has the following form
	//
	//	func otel_trampoline_before(arg) (HookContext, bool) {
	//	    defer func () { /* handle panic */ }()
	//	    // prepare hook context for real hook code
	//	    hookctx := &HookContextImpl_abc{}
	//	    ...
	//	    // Call the real hook code
	//		realHook(ctx, arg)
	//	    return ctx, skip
	//	}
	//
	// It catches any potential panic from the real hook code, and prepare the
	// hook context for the real hook code. Once all preparations are done, it
	// jumps to the real hook code. Note that each trampoline has its own hook
	// context implementation, which is generated dynamically.
	if err := ip.createTrampoline(ctx, t); err != nil {
		return err
	}
	return ip.passRetValsToBefore(tjump, retVals)
}

func (ip *instrumentPhase) addCompileArg(newArg string) {
	ip.compileArgs = append(ip.compileArgs, newArg)
}

//go:embed api.tmpl
var templateAPI string

func (ip *instrumentPhase) writeGlobals(pkgName string) error {
	// Prepare trampoline code header
	p := ast.NewAstParser()
	trampoline, err := p.ParseSource("package " + pkgName)
	if err != nil {
		return ex.Wrapf(err, "parsing globals header for package %s", pkgName)
	}
	// Declare common variable declarations unless the package's generated
	// otelc.runtime.go already declares them in this compile unit (redeclaring
	// the same linkname symbol in one package fails compilation).
	if len(ip.varDecls) > 0 && !ip.runtimeFileDeclaresStackHelpers() {
		trampoline.Decls = append(trampoline.Decls, ast.ImportDecl(ast.IdentIgnore, unsafePackageName))
		trampoline.Decls = append(trampoline.Decls, ip.varDecls...)
	}

	// Declare the hook context interface
	api, err := p.ParseSource(templateAPI)
	if err != nil {
		return ex.Wrapf(err, "parsing api template")
	}
	renameHookContextDecl(api.Decls)
	trampoline.Decls = append(trampoline.Decls, api.Decls...)

	// Write trampoline code to file
	path := filepath.Join(ip.workDir, otelcGlobalsFile)
	err = ast.WriteFile(path, trampoline)
	if err != nil {
		return ex.Wrapf(err, "writing globals file %s", path)
	}
	ip.addCompileArg(path)
	ip.keepForDebug(path)
	ip.writeGlobalsDiffForDebug(path, ip.globalsContributors)
	return nil
}

// runtimeFileDeclaresStackHelpers reports whether this compile invocation
// includes a generated otelc.runtime.go, or its cover output, that already
// declares the stack helper variables OtelGetStackImpl and OtelPrintStackImpl.
func (ip *instrumentPhase) runtimeFileDeclaresStackHelpers() bool {
	for _, arg := range ip.compileArgs {
		if !slices.Contains([]string{util.OtelcRuntimeFile, otelcRuntimeCoverFile}, filepath.Base(arg)) {
			continue
		}
		root, err := ast.ParseFileFast(arg)
		if err != nil {
			continue
		}
		var hasGet, hasPrint bool
		for _, decl := range root.Decls {
			genDecl, ok := decl.(*dst.GenDecl)
			if !ok || genDecl.Tok != token.VAR {
				continue
			}
			for _, spec := range genDecl.Specs {
				valSpec, isVal := spec.(*dst.ValueSpec)
				if !isVal {
					continue
				}
				for _, name := range valSpec.Names {
					switch name.Name {
					case "OtelGetStackImpl":
						hasGet = true
					case "OtelPrintStackImpl":
						hasPrint = true
					}
				}
			}
		}
		if hasGet && hasPrint {
			return true
		}
	}
	return false
}

// renameHookContextDecl renames the HookContext interface declaration to
// trampolineHookContextType so the symbol injected into the target package does
// not clash with a user-defined HookContext in the same package scope (#1820).
func renameHookContextDecl(decls []dst.Decl) {
	for _, decl := range decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.TYPE {
			continue
		}
		for _, spec := range genDecl.Specs {
			if typeSpec, isType := spec.(*dst.TypeSpec); isType && typeSpec.Name.Name == hookContextPublicType {
				typeSpec.Name.Name = trampolineHookContextType
			}
		}
	}
}

func (ip *instrumentPhase) writeInstrumented(root *dst.File, oldFile string, changes []ruleChange) error {
	// Write the instrumented AST to the new file in the working directory
	newFile := filepath.Join(ip.workDir, filepath.Base(oldFile))
	if oldFile == newFile && isGeneratedSource(oldFile) {
		// The vet configuration refers to cgo's or cover's generated source.
		// Preserve that source because vet must not analyze otelc's injected
		// declarations.
		vetFile := generatedVetSourcePath(oldFile)
		if err := util.CopyFile(oldFile, vetFile); err != nil {
			return ex.Wrapf(err, "preserving generated source for vet %s", oldFile)
		}
	}
	err := ast.WriteFile(newFile, root)
	if err != nil {
		return ex.Wrapf(err, "writing instrumented file %s", newFile)
	}
	ip.keepForDebug(newFile)
	ip.writeDiffForDebug(oldFile, newFile, changes)

	// Replace the original file with the new file in the compile command
	replace := false
	for i, arg := range ip.compileArgs {
		// Files in the compile command maybe relative or absolute, we need to
		// consolidate them to absolute path
		abs, err1 := filepath.Abs(arg)
		if err1 != nil {
			return ex.Wrap(err1)
		}
		if abs == oldFile {
			ip.compileArgs[i] = newFile
			replace = true
			break
		}
	}
	if !replace {
		return ex.Newf("cannot replace %s with %s during %v",
			oldFile, newFile, ip.compileArgs)
	}
	ip.Debug("Write instrumented AST", "old", oldFile, "new", newFile)
	return nil
}

func (ip *instrumentPhase) parseFile(file string) (*dst.File, error) {
	ip.parser = ast.NewAstParser()
	root, err := ip.parser.Parse(file, parser.ParseComments)
	return ip.finishParseFile(file, root, err)
}

func (ip *instrumentPhase) parseFileBytes(filePath string, src []byte) (*dst.File, error) {
	ip.parser = ast.NewAstParser()
	root, err := ip.parser.ParseBytes(filePath, src, parser.ParseComments)
	return ip.finishParseFile(filePath, root, err)
}

func (ip *instrumentPhase) finishParseFile(file string, root *dst.File, err error) (*dst.File, error) {
	if err != nil {
		return nil, ex.Wrapf(err, "parsing source file %s", file)
	}
	ip.target = root
	// Every time we parse a file, we need to reset the trampoline jumps
	// because they are associated with one certain file
	ip.tjumps = make([]*tJump, 0)
	return root, nil
}

// requireFuncBody returns an error when funcDecl has no body. A function
// declared without one, such as an assembly routine or a stub that is bound
// with //go:linkname, has no statements to put a trampoline jump or injected
// code into.
func requireFuncBody(ruleName string, funcDecl *dst.FuncDecl) error {
	if funcDecl.Body != nil {
		return nil
	}
	return ex.Newf("rule %q cannot instrument function %s: it is declared without a body",
		ruleName, funcDecl.Name.Name)
}

// applyFuncRule instruments the function targeted by rule and reports whether a
// trampoline was actually inserted (true) or the rule was skipped (false). The
// bool lets the caller avoid writing an otelc.globals.go file for a package
// whose only func rules were skipped via //otelc:ignore.
func (ip *instrumentPhase) applyFuncRule(ctx context.Context, rule *rule.InstFuncRule, root *dst.File,
	funcDecl *dst.FuncDecl, found bool,
) (bool, error) {
	if !found {
		return false, ex.Newf("can not find function %s", rule.Func)
	}
	var err error
	// A function-level //otelc:ignore opts this function out even when a rule
	// matches it. The func rule then contributes no instrumented function, so it
	// must not force a globals file to be written for the package.
	if funcIgnored(funcDecl) {
		if DiffDebugEnabled() {
			ip.reportDecision(rule, "ignored")
		}
		ip.Debug("Skip func rule due to //otelc:ignore", "func", rule.Func, "rule", rule.Name)
		return false, nil
	}
	if err = requireFuncBody(rule.Name, funcDecl); err != nil {
		return false, err
	}
	if err = checkFuncNosplitSafety(rule, funcDecl); err != nil {
		return false, err
	}

	// Apply imports for every matching rule, including ones de-duplicated below:
	// hook rules inject only trampoline calls, so only blank ("_") and dot (".")
	// imports can apply to the target file.
	if err = ip.addRuleImports(ctx, root, selectedRuleImports(rule.Imports, nil), rule.Name); err != nil {
		return false, err
	}

	// De-duplicate trampoline/HookContext emission for rules that resolve to the
	// same content identity on the same function: emitting again would
	// redeclare byte-identical declarations. A package can declare several
	// init functions, so each further one gets its own instance of the rule.
	id := rule.Identity()
	applied := ip.appliedFuncIdentities[id]
	if slices.Contains(applied, funcDecl) {
		ip.Debug("Skipping duplicate func rule trampoline (imports already applied)",
			"rule", rule.Name, "func", rule.Func)
		// The identical rule already inserted a trampoline for this function, so
		// the function is instrumented and the globals file is still required.
		return true, nil
	}

	if len(applied) > 0 {
		instance := *rule
		instance.Instance = len(applied)
		rule = &instance
	}
	if err = ip.insertTJump(ctx, rule, funcDecl); err != nil {
		return false, err
	}
	if ip.appliedFuncIdentities == nil {
		ip.appliedFuncIdentities = make(map[string][]*dst.FuncDecl)
	}
	ip.appliedFuncIdentities[id] = append(applied, funcDecl)
	ip.Debug("Apply func rule", "rule", rule)
	return true, nil
}
