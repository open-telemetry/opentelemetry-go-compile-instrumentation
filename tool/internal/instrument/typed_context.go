// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"go/token"
	"strconv"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	typedParamFieldPrefix   = "p"
	typedResultFieldPrefix  = "r"
	typedSkipCallField      = "skipCall"
	typedRetsReadyField     = "retsReady"
	typedDataField          = "data"
	typedGetParamCountName  = "GetParamCount"
	typedGetFuncNameName    = "GetFuncName"
	typedGetPackageNameName = "GetPackageName"
	typedIndexIdentifier    = "idx"
	typedAfterCtxIdentifier = "_otel_ctx"
)

func typedHookContext(file *dst.File, funcDecl *dst.FuncDecl) bool {
	return findTargetGenericType(file, funcDecl) == nil
}

func typedParamField(idx int) string  { return typedParamFieldPrefix + strconv.Itoa(idx) }
func typedResultField(idx int) string { return typedResultFieldPrefix + strconv.Itoa(idx) }

func slotTypes(fields *dst.FieldList) []dst.Expr {
	types := make([]dst.Expr, 0, len(fields.List))
	for _, field := range fields.List {
		for range field.Names {
			types = append(types, desugarType(field))
		}
	}
	return types
}

func cloneExpr(expr dst.Expr) dst.Expr {
	return util.AssertType[dst.Expr](dst.Clone(expr))
}

func ctxField(ctx, field string) dst.Expr {
	return ast.SelectorExpr(ast.Ident(ctx), field)
}

func (ip *instrumentPhase) rewriteTypedHookContext(hasAfter bool) {
	paramTypes := slotTypes(findTargetParamType(ip.targetFunc))
	var resultTypes []dst.Expr
	if hasAfter {
		resultTypes = slotTypes(findTargetResultType(ip.targetFunc))
	}

	fields := make([]*dst.Field, 0, len(paramTypes)+len(resultTypes))
	for i, t := range paramTypes {
		fields = append(fields, ast.Field(typedParamField(i), cloneExpr(t)))
	}
	for i, t := range resultTypes {
		fields = append(fields, ast.Field(typedResultField(i), cloneExpr(t)))
	}
	fields = append(fields, ast.Field(typedSkipCallField, ast.Ident("bool")))
	if hasAfter {
		fields = append(fields, ast.Field(typedRetsReadyField, ast.Ident("bool")))
	}
	fields = append(fields, ast.Field(typedDataField, ast.InterfaceType()))
	structSpec := util.AssertType[*dst.TypeSpec](ip.hookCtxDecl.Specs[0])
	util.AssertType[*dst.StructType](structSpec.Type).Fields.List = fields

	for _, method := range ip.hookCtxMethods {
		switch method.Name.Name {
		case trampolineGetParamName:
			method.Body = typedGetBody(typedParamField, paramTypes, false)
		case trampolineSetParamName:
			method.Body = typedSetBody(typedParamField, paramTypes)
		case trampolineGetReturnValName:
			method.Body = typedGetBody(typedResultField, resultTypes, true)
		case trampolineSetReturnValName:
			method.Body = typedSetBody(typedResultField, resultTypes)
		case typedGetParamCountName:
			method.Body = ast.Block(ast.ReturnStmt(ast.Exprs(ast.IntLit(len(paramTypes)))))
		case trampolineGetReturnValCountName:
			method.Body = typedReturnValCountBody(len(resultTypes))
		case typedGetFuncNameName:
			method.Body = ast.Block(ast.ReturnStmt(ast.Exprs(ast.StringLit(ip.targetFunc.Name.Name))))
		case typedGetPackageNameName:
			method.Body = ast.Block(ast.ReturnStmt(ast.Exprs(ast.StringLit(ip.target.Name.Name))))
		}
	}
}

func retsReadyGuard(result dst.Expr) *dst.IfStmt {
	return &dst.IfStmt{
		Cond: &dst.UnaryExpr{Op: token.NOT, X: ctxField(trampolineCtxIdentifier, typedRetsReadyField)},
		Body: ast.Block(ast.ReturnStmt(ast.Exprs(result))),
	}
}

func typedGetBody(fieldName func(int) string, types []dst.Expr, guardRetsReady bool) *dst.BlockStmt {
	clauses := make([]dst.Stmt, 0, len(types))
	for i := range types {
		ret := ast.ReturnStmt(ast.Exprs(ctxField(trampolineCtxIdentifier, fieldName(i))))
		clauses = append(clauses, ast.SwitchCase(ast.Exprs(ast.IntLit(i)), ast.Stmts(ret)))
	}
	body := ast.BlockStmts(
		&dst.SwitchStmt{Tag: ast.Ident(typedIndexIdentifier), Body: &dst.BlockStmt{List: clauses}},
		ast.ReturnStmt(ast.Exprs(ast.Nil())),
	)
	if guardRetsReady && len(types) > 0 {
		body.List = append([]dst.Stmt{retsReadyGuard(ast.Nil())}, body.List...)
	}
	return body
}

func typedSetBody(fieldName func(int) string, types []dst.Expr) *dst.BlockStmt {
	clauses := make([]dst.Stmt, 0, len(types))
	for i, t := range types {
		field := func() dst.Expr { return ctxField(trampolineCtxIdentifier, fieldName(i)) }
		zero := ast.DereferenceOf(ast.CallTo("new", nil, ast.Exprs(cloneExpr(t))))
		ifStmt := &dst.IfStmt{
			Cond: &dst.BinaryExpr{X: ast.Ident(trampolineValIdentifier), Op: token.EQL, Y: ast.Nil()},
			Body: ast.Block(ast.AssignStmt(field(), zero)),
			Else: ast.Block(ast.AssignStmt(field(),
				ast.TypeAssertExpr(ast.Ident(trampolineValIdentifier), cloneExpr(t)))),
		}
		clauses = append(clauses, ast.SwitchCase(ast.Exprs(ast.IntLit(i)), ast.Stmts(ifStmt)))
	}
	return ast.Block(&dst.SwitchStmt{Tag: ast.Ident(typedIndexIdentifier), Body: &dst.BlockStmt{List: clauses}})
}

func typedReturnValCountBody(count int) *dst.BlockStmt {
	ret := ast.ReturnStmt(ast.Exprs(ast.IntLit(count)))
	if count == 0 {
		return ast.Block(ret)
	}
	return ast.BlockStmts(retsReadyGuard(ast.IntLit(0)), ret)
}

func copyIntoContext(ctx string, names []string, fieldName func(int) string) []dst.Stmt {
	return copySlots(ctx, names, fieldName, true)
}

func copyOutOfContext(ctx string, names []string, fieldName func(int) string) []dst.Stmt {
	return copySlots(ctx, names, fieldName, false)
}

func copySlots(ctx string, names []string, fieldName func(int) string, intoContext bool) []dst.Stmt {
	if len(names) == 0 {
		return nil
	}
	slots := make([]dst.Expr, 0, len(names))
	fields := make([]dst.Expr, 0, len(names))
	for i, name := range names {
		slots = append(slots, ast.DereferenceOf(ast.Ident(name)))
		fields = append(fields, ctxField(ctx, fieldName(i)))
	}
	if intoContext {
		return []dst.Stmt{&dst.AssignStmt{Lhs: fields, Tok: token.ASSIGN, Rhs: slots}}
	}
	return []dst.Stmt{&dst.AssignStmt{Lhs: slots, Tok: token.ASSIGN, Rhs: fields}}
}

func prependBeforeRecover(trampoline *dst.FuncDecl, stmts []dst.Stmt) {
	for _, s := range trampoline.Body.List {
		if deferStmt, ok := s.(*dst.DeferStmt); ok {
			lit := util.AssertType[*dst.FuncLit](deferStmt.Call.Fun)
			lit.Body.List = append(stmts, lit.Body.List...)
			return
		}
	}
	util.ShouldNotReachHere()
}

func withoutAssignments(stmts []dst.Stmt) []dst.Stmt {
	kept := make([]dst.Stmt, 0, len(stmts))
	for _, stmt := range stmts {
		if _, ok := stmt.(*dst.AssignStmt); !ok {
			kept = append(kept, stmt)
		}
	}
	return kept
}

func (ip *instrumentPhase) hookContextImplName() string {
	return util.AssertType[*dst.TypeSpec](ip.hookCtxDecl.Specs[0]).Name.Name
}

func (ip *instrumentPhase) populateTypedBeforeTrampoline() {
	tramp := ip.beforeTrampFunc
	names := getNames(tramp.Type.Params)
	inits := make([]*dst.KeyValueExpr, 0, len(names))
	for i, name := range names {
		inits = append(inits, ast.KeyValueExpr(typedParamField(i), ast.DereferenceOf(ast.Ident(name))))
	}
	create := ast.AssignStmt(ast.Ident(trampolineHookContextName), ast.StructLit(ip.hookContextImplName(), inits...))
	tramp.Body.List = append([]dst.Stmt{create}, withoutAssignments(tramp.Body.List)...)
	prependBeforeRecover(tramp, copyOutOfContext(trampolineHookContextName, names, typedParamField))
}

func (ip *instrumentPhase) populateTypedAfterTrampoline() {
	tramp := ip.afterTrampFunc
	resultNames := getNames(&dst.FieldList{List: tramp.Type.Params.List[1:]})
	paramFields := findTargetParamType(ip.targetFunc)
	for _, field := range paramFields.List {
		field.Type = ast.DereferenceOf(desugarType(field))
	}
	paramNames := getNames(paramFields)
	params := tramp.Type.Params.List
	tramp.Type.Params.List = append(append([]*dst.Field{params[0]}, paramFields.List...), params[1:]...)

	stmts := ast.Stmts(ast.DefineStmts(
		ast.Exprs(ast.Ident(typedAfterCtxIdentifier)),
		ast.Exprs(ast.TypeAssertExpr(ast.Ident(trampolineHookContextName),
			ast.DereferenceOf(ast.Ident(ip.hookContextImplName())))),
	))
	stmts = append(stmts, copyIntoContext(typedAfterCtxIdentifier, paramNames, typedParamField)...)
	stmts = append(stmts, copyIntoContext(typedAfterCtxIdentifier, resultNames, typedResultField)...)
	stmts = append(stmts, ast.AssignStmt(ctxField(typedAfterCtxIdentifier, typedRetsReadyField), ast.BoolTrue()))
	stmts = append(stmts, withoutAssignments(tramp.Body.List)...)
	tramp.Body.List = stmts
	prependBeforeRecover(tramp, copyOutOfContext(typedAfterCtxIdentifier, resultNames, typedResultField))
}
