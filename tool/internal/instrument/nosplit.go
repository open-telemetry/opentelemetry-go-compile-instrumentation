// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	goast "go/ast"
	"go/parser"
	"go/token"
	"path/filepath"

	"github.com/dave/dst"
	"github.com/dave/dst/dstutil"

	"go.opentelemetry.io/otelc/tool/ex"
	toolast "go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

type nosplitStatus uint8

const (
	nosplitUnknown nosplitStatus = iota
	nosplitMarked
	nosplitUnmarked
)

type methodNosplitSummary struct {
	hasMarked   bool
	hasUnmarked bool
}

type fileNosplitSummary struct {
	funcs         map[string]nosplitStatus
	funcRetTypes  map[string]string
	methods       map[string]nosplitStatus
	methodsByName map[string]methodNosplitSummary
}

func newFileNosplitSummary() fileNosplitSummary {
	return fileNosplitSummary{
		funcs:         make(map[string]nosplitStatus),
		funcRetTypes:  make(map[string]string),
		methods:       make(map[string]nosplitStatus),
		methodsByName: make(map[string]methodNosplitSummary),
	}
}

func (s *fileNosplitSummary) merge(other fileNosplitSummary) {
	for name, status := range other.funcs {
		s.funcs[name] = mergeNosplitStatus(s.funcs[name], status)
	}
	for fn, retType := range other.funcRetTypes {
		if _, exists := s.funcRetTypes[fn]; !exists {
			s.funcRetTypes[fn] = retType
		}
	}
	for key, status := range other.methods {
		s.methods[key] = mergeNosplitStatus(s.methods[key], status)
	}
	for name, summary := range other.methodsByName {
		cur := s.methodsByName[name]
		cur.hasMarked = cur.hasMarked || summary.hasMarked
		cur.hasUnmarked = cur.hasUnmarked || summary.hasUnmarked
		s.methodsByName[name] = cur
	}
}

func mergeNosplitStatus(cur, next nosplitStatus) nosplitStatus {
	if next == nosplitMarked || cur == nosplitMarked {
		return nosplitMarked
	}
	if cur != nosplitUnknown {
		return cur
	}
	return next
}

func (s *fileNosplitSummary) recordFunc(name, recvType, retType string, status nosplitStatus) {
	if name == "" || name == "_" || name == "init" {
		return
	}
	if recvType == "" {
		s.funcs[name] = mergeNosplitStatus(s.funcs[name], status)
		if retType != "" {
			s.funcRetTypes[name] = retType
		}
		return
	}
	key := recvType + "." + name
	s.methods[key] = mergeNosplitStatus(s.methods[key], status)
	sum := s.methodsByName[name]
	switch status {
	case nosplitMarked:
		sum.hasMarked = true
	case nosplitUnmarked:
		sum.hasUnmarked = true
	case nosplitUnknown:
	}
	s.methodsByName[name] = sum
}

type nosplitTarget struct {
	decl           *dst.FuncDecl
	root           *dst.File
	stmt           dst.Node
	enclosingScope map[string]bool
	afterStmt      bool
}

type nosplitCheckCtx struct {
	phase         *instrumentPhase
	rule          *rule.InstRawRule
	targetDecl    *dst.FuncDecl
	idx           fileNosplitSummary
	localTypes    map[string]string
	importAliases map[string]bool
}

type scopedNosplitCall struct {
	expr       *dst.CallExpr
	boundNames map[string]bool
	innerNames map[string]bool
}

type scopeBinding struct {
	boundNames map[string]bool
	innerNames map[string]bool
	inFuncLit  bool
}

type scopeStackFrame struct {
	node  dst.Node
	names map[string]bool
}

// checkFuncNosplitSafety rejects inject_hooks rules targeting a //go:nosplit
// function. Trampolines call non-nosplit helpers and insert defer statements
// that violate //go:nosplit constraints.
func checkFuncNosplitSafety(r *rule.InstFuncRule, funcDecl *dst.FuncDecl) error {
	if !toolast.FuncLeadHasDirective(funcDecl, util.DirectiveGoNosplit) {
		return nil
	}
	targetName := funcDecl.Name.Name
	if r.Recv != "" {
		targetName = "(" + r.Recv + ")." + targetName
	}
	return ex.Newf(
		"inject_hooks rule %q cannot instrument //go:nosplit function %s: "+
			"trampolines and defer violate //go:nosplit constraints; use inject_code with //go:nosplit helpers instead",
		r.Name, targetName,
	)
}

// checkRawNosplitSafety rejects calls from a //go:nosplit target function to
// same-package or add_file functions/methods that carry Go bodies without
// //go:nosplit.
func checkRawNosplitSafety(
	ip *instrumentPhase,
	r *rule.InstRawRule,
	target nosplitTarget,
	stmts []dst.Stmt,
) error {
	if !toolast.FuncLeadHasDirective(target.decl, util.DirectiveGoNosplit) {
		return nil
	}

	enclosing := collectEnclosingScopeBinding(target)
	if enclosing.inFuncLit {
		return nil
	}
	calls := collectScopedStmtCalls(stmts, enclosing)
	if len(calls) == 0 {
		return nil
	}

	c := &nosplitCheckCtx{
		phase:         ip,
		rule:          r,
		targetDecl:    target.decl,
		idx:           collectPackageNosplitSummary(ip, target.root),
		localTypes:    collectParamTypes(target.decl),
		importAliases: collectRuleAndFileImportAliases(ip, target.root, r),
	}

	for _, call := range calls {
		if err := checkNosplitCallExpr(c, call); err != nil {
			return err
		}
	}
	return nil
}

func checkNosplitCallExpr(c *nosplitCheckCtx, call scopedNosplitCall) error {
	callee := toolast.UnwrapExpr(toolast.WithoutTypeArguments(toolast.UnwrapExpr(call.expr.Fun)))
	switch fn := callee.(type) {
	case *dst.Ident:
		if call.boundNames[fn.Name] {
			return nil
		}
		if c.idx.funcs[fn.Name] == nosplitUnmarked {
			return ex.Newf(
				"inject_code rule %q inserts a call to %s into //go:nosplit function %s, "+
					"but %s is not marked //go:nosplit",
				rawRuleLabel(c.rule), fn.Name, c.targetDecl.Name.Name, fn.Name,
			)
		}
	case *dst.SelectorExpr:
		if xIdent, ok := toolast.UnwrapExpr(fn.X).(*dst.Ident); ok {
			if c.importAliases[xIdent.Name] && !call.boundNames[xIdent.Name] {
				return nil
			}
		}
		recvType := resolveLocalExprType(fn.X, c.localTypes, c.idx.funcRetTypes, call)
		if recvType != "" {
			if c.idx.methods[recvType+"."+fn.Sel.Name] == nosplitUnmarked {
				return ex.Newf(
					"inject_code rule %q inserts a call to %s.%s into //go:nosplit function %s, "+
						"but %s.%s is not marked //go:nosplit",
					rawRuleLabel(c.rule), recvType, fn.Sel.Name, c.targetDecl.Name.Name, recvType, fn.Sel.Name,
				)
			}
			return nil
		}
		if sum := c.idx.methodsByName[fn.Sel.Name]; sum.hasUnmarked && !sum.hasMarked && c.phase != nil {
			c.phase.Warn(
				"inject_code into //go:nosplit function calls a method whose receiver type could not "+
					"be verified and may lack //go:nosplit",
				"rule", rawRuleLabel(c.rule), "func", c.targetDecl.Name.Name, "method", fn.Sel.Name,
			)
		}
	}
	return nil
}

func rawRuleLabel(r *rule.InstRawRule) string {
	if r != nil && r.GetName() != "" {
		return r.GetName()
	}
	return "inject_code"
}

func collectScopedStmtCalls(stmts []dst.Stmt, enclosing scopeBinding) []scopedNosplitCall {
	var calls []scopedNosplitCall
	wrapper := &dst.BlockStmt{List: stmts}
	var stack []scopeStackFrame

	dstutil.Apply(wrapper, func(cursor *dstutil.Cursor) bool {
		node := cursor.Node()
		if call, ok := node.(*dst.CallExpr); ok {
			calls = append(calls, scopedNosplitCall{
				expr:       call,
				boundNames: snapshotScopeNames(enclosing.boundNames, stack),
				innerNames: snapshotScopeNames(enclosing.innerNames, stack),
			})
		}
		pushScopeFrame(&stack, node)
		return true
	}, func(cursor *dstutil.Cursor) bool {
		advanceScopeAfterNode(&stack, cursor)
		return true
	})

	return calls
}

func snapshotScopeNames(base map[string]bool, stack []scopeStackFrame) map[string]bool {
	out := make(map[string]bool, len(base))
	mergeNamesInto(out, base)
	for _, frame := range stack {
		mergeNamesInto(out, frame.names)
	}
	return out
}

func pushScopeFrame(stack *[]scopeStackFrame, node dst.Node) {
	switch node.(type) {
	case *dst.BlockStmt, *dst.CaseClause, *dst.CommClause,
		*dst.IfStmt, *dst.ForStmt, *dst.SwitchStmt, *dst.TypeSwitchStmt, *dst.RangeStmt:
		*stack = append(*stack, scopeStackFrame{node: node, names: make(map[string]bool)})
	default:
		if frame, ok := scopeFrame(node); ok {
			*stack = append(*stack, scopeStackFrame{node: node, names: frame})
		}
	}
}

func advanceScopeAfterNode(stack *[]scopeStackFrame, cursor *dstutil.Cursor) {
	node := cursor.Node()
	if n := len(*stack); n > 0 && (*stack)[n-1].node == node {
		*stack = (*stack)[:n-1]
	}
	if len(*stack) == 0 {
		return
	}
	top := &(*stack)[len(*stack)-1]
	if cursor.Parent() != top.node {
		return
	}
	switch p := top.node.(type) {
	case *dst.BlockStmt, *dst.CaseClause:
		if stmt, ok := node.(dst.Stmt); ok && cursor.Index() >= 0 {
			mergeNamesInto(top.names, stmtDeclNames([]dst.Stmt{stmt}))
		}
	case *dst.CommClause:
		if cursor.Name() == "Comm" {
			mergeNamesInto(top.names, initDeclNames(p.Comm))
		} else if stmt, ok := node.(dst.Stmt); ok && cursor.Index() >= 0 {
			mergeNamesInto(top.names, stmtDeclNames([]dst.Stmt{stmt}))
		}
	case *dst.IfStmt, *dst.ForStmt, *dst.SwitchStmt:
		if cursor.Name() == "Init" {
			if frame, ok := scopeFrame(p); ok {
				mergeNamesInto(top.names, frame)
			}
		}
	case *dst.TypeSwitchStmt:
		switch cursor.Name() {
		case "Init":
			mergeNamesInto(top.names, initDeclNames(p.Init))
		case "Assign":
			mergeNamesInto(top.names, initDeclNames(p.Assign))
		}
	case *dst.RangeStmt:
		if cursor.Name() == "X" {
			if frame, ok := scopeFrame(p); ok {
				mergeNamesInto(top.names, frame)
			}
		}
	}
}

func collectRuleAndFileImportAliases(
	ip *instrumentPhase,
	root *dst.File,
	r *rule.InstRawRule,
) map[string]bool {
	aliases := make(map[string]bool)
	if root != nil {
		var resolved map[string]string
		if ip != nil {
			resolved = ip.importNames
		}
		for alias := range toolast.ImportAliasMap(root, resolved) {
			aliases[alias] = true
		}
	}
	if r != nil {
		for alias := range r.Imports {
			if alias != "" && alias != "_" && alias != "." {
				aliases[alias] = true
			}
		}
	}
	return aliases
}

func collectPackageNosplitSummary(ip *instrumentPhase, root *dst.File) fileNosplitSummary {
	summary := newFileNosplitSummary()
	if ip != nil {
		if ip.nosplitFileCache == nil {
			ip.nosplitFileCache = make(map[string]fileNosplitSummary)
		}
		for _, srcFile := range packageSourceFiles(ip.compileArgs) {
			if ip.currentSourceFile != "" && filepath.Clean(srcFile) == filepath.Clean(ip.currentSourceFile) {
				continue
			}
			cached, ok := ip.nosplitFileCache[srcFile]
			if !ok {
				cached = parseFileNosplitSummary(ip, srcFile)
				ip.nosplitFileCache[srcFile] = cached
			}
			summary.merge(cached)
		}
	}
	if root != nil {
		summary.merge(collectDstFileNosplitSummary(root))
	}
	return summary
}

func parseFileNosplitSummary(ip *instrumentPhase, path string) fileNosplitSummary {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if err != nil {
		if ip != nil {
			ip.Debug("Skipping file in //go:nosplit scan", "file", path, "error", err)
		}
		return newFileNosplitSummary()
	}
	summary := newFileNosplitSummary()
	prevEnd := file.Name.End()
	for _, decl := range file.Decls {
		fn, ok := decl.(*goast.FuncDecl)
		if !ok {
			prevEnd = decl.End()
			continue
		}
		status := nosplitUnknown
		switch {
		case toolast.GoFuncCommentsHaveDirective(file, prevEnd, fn, util.DirectiveGoNosplit):
			status = nosplitMarked
		case fn.Body != nil:
			status = nosplitUnmarked
		}
		recvType := goastFieldBaseType(fn.Recv)
		var retType string
		if recvType == "" {
			retType = goastFirstResultBaseType(fn.Type)
		}
		summary.recordFunc(fn.Name.Name, recvType, retType, status)
		prevEnd = decl.End()
	}
	return summary
}

func collectDstFileNosplitSummary(root *dst.File) fileNosplitSummary {
	summary := newFileNosplitSummary()
	for _, decl := range root.Decls {
		fn, ok := decl.(*dst.FuncDecl)
		if !ok {
			continue
		}
		status := nosplitUnknown
		switch {
		case toolast.FuncLeadHasDirective(fn, util.DirectiveGoNosplit):
			status = nosplitMarked
		case fn.Body != nil:
			status = nosplitUnmarked
		}
		recvType := dstFieldBaseType(fn.Recv)
		var retType string
		if recvType == "" {
			retType = dstFirstResultBaseType(fn.Type)
		}
		summary.recordFunc(fn.Name.Name, recvType, retType, status)
	}
	return summary
}

func collectEnclosingScopeBinding(target nosplitTarget) scopeBinding {
	bound := make(map[string]bool)
	inner := make(map[string]bool)
	mergeNamesInto(bound, target.enclosingScope)
	mergeNamesInto(inner, target.enclosingScope)
	if target.decl == nil {
		return scopeBinding{boundNames: bound, innerNames: inner}
	}
	if target.stmt == nil {
		mergeNamesInto(bound, signatureNames(target.decl))
		return scopeBinding{boundNames: bound, innerNames: inner}
	}

	var stack []scopeStackFrame
	found := false
	inFuncLit := false
	dstutil.Apply(target.decl, func(cursor *dstutil.Cursor) bool {
		if found {
			return false
		}
		node := cursor.Node()
		if node != target.stmt {
			pushScopeFrame(&stack, node)
			return true
		}
		for i, frame := range stack {
			if _, ok := frame.node.(*dst.FuncLit); ok {
				inFuncLit = true
			}
			mergeNamesInto(bound, frame.names)
			if i > 0 {
				mergeNamesInto(inner, frame.names)
			}
		}
		if target.afterStmt {
			if stmt, ok := node.(dst.Stmt); ok {
				declNames := stmtDeclNames([]dst.Stmt{stmt})
				mergeNamesInto(bound, declNames)
				mergeNamesInto(inner, declNames)
			}
		}
		found = true
		return false
	}, func(cursor *dstutil.Cursor) bool {
		if !found {
			advanceScopeAfterNode(&stack, cursor)
		}
		return true
	})

	return scopeBinding{boundNames: bound, innerNames: inner, inFuncLit: inFuncLit}
}

func collectParamTypes(decl *dst.FuncDecl) map[string]string {
	types := make(map[string]string)
	if decl == nil {
		return types
	}
	recordFieldTypes(types, decl.Recv)
	recordFieldTypes(types, decl.Type.Params)
	recordFieldTypes(types, decl.Type.Results)
	return types
}

func recordFieldTypes(out map[string]string, list *dst.FieldList) {
	if list == nil {
		return
	}
	for _, field := range list.List {
		base := dstExprBaseType(field.Type)
		if base == "" {
			continue
		}
		for _, name := range field.Names {
			if name != nil && name.Name != "" && name.Name != "_" {
				out[name.Name] = base
			}
		}
	}
}

func resolveLocalExprType(
	expr dst.Expr,
	localTypes map[string]string,
	funcRetTypes map[string]string,
	call scopedNosplitCall,
) string {
	switch e := toolast.UnwrapExpr(expr).(type) {
	case *dst.Ident:
		if call.innerNames[e.Name] {
			return ""
		}
		return localTypes[e.Name]
	case *dst.CallExpr:
		callee := toolast.UnwrapExpr(toolast.WithoutTypeArguments(toolast.UnwrapExpr(e.Fun)))
		if fn, ok := callee.(*dst.Ident); ok {
			if call.boundNames[fn.Name] {
				return ""
			}
			return funcRetTypes[fn.Name]
		}
	}
	return ""
}

func dstFieldBaseType(list *dst.FieldList) string {
	if list == nil || len(list.List) == 0 {
		return ""
	}
	return dstExprBaseType(list.List[0].Type)
}

func dstFirstResultBaseType(funcType *dst.FuncType) string {
	if funcType == nil || funcType.Results == nil || len(funcType.Results.List) != 1 {
		return ""
	}
	return dstExprBaseType(funcType.Results.List[0].Type)
}

func dstExprBaseType(expr dst.Expr) string {
	for {
		expr = toolast.UnwrapExpr(expr)
		if star, ok := expr.(*dst.StarExpr); ok {
			expr = star.X
			continue
		}
		break
	}
	expr = toolast.UnwrapExpr(toolast.WithoutTypeArguments(expr))
	if ident, ok := expr.(*dst.Ident); ok {
		return ident.Name
	}
	return ""
}

func goastFieldBaseType(list *goast.FieldList) string {
	if list == nil || len(list.List) == 0 {
		return ""
	}
	return goastExprBaseType(list.List[0].Type)
}

func goastFirstResultBaseType(funcType *goast.FuncType) string {
	if funcType == nil || funcType.Results == nil || len(funcType.Results.List) != 1 {
		return ""
	}
	return goastExprBaseType(funcType.Results.List[0].Type)
}

func goastExprBaseType(expr goast.Expr) string {
	for {
		switch e := expr.(type) {
		case *goast.ParenExpr:
			expr = e.X
		case *goast.StarExpr:
			expr = e.X
		case *goast.IndexExpr:
			expr = e.X
		case *goast.IndexListExpr:
			expr = e.X
		case *goast.Ident:
			return e.Name
		default:
			return ""
		}
	}
}
