// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"bytes"
	"cmp"
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/imports"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

// groupRules groups rset's rules by absolute file path, and also returns
// those paths in sorted order. instrument() returns on the first error it
// hits while walking the files it's given, so an unsorted order would make
// which failure gets reported (and the order of per-file log lines) vary
// between identical runs of the same input.
//
// The rules of a file are in the order they are applied: by rule order,
// lowest first, then by rule kind, then in the order setup matched them.
func groupRules(workDir string, rset *rule.InstRuleSet) (map[string][]rule.InstRule, []string) {
	file2rules := make(map[string][]rule.InstRule)
	addRulesToMap(rset.FuncRules, file2rules, rset.CgoFileMap, workDir)
	addRulesToMap(rset.StructRules, file2rules, rset.CgoFileMap, workDir)
	addRulesToMap(rset.RawRules, file2rules, rset.CgoFileMap, workDir)
	addRulesToMap(rset.CallRules, file2rules, rset.CgoFileMap, workDir)
	addRulesToMap(rset.LitRules, file2rules, rset.CgoFileMap, workDir)
	addRulesToMap(rset.DirectiveRules, file2rules, rset.CgoFileMap, workDir)
	addRulesToMap(rset.DeclRules, file2rules, rset.CgoFileMap, workDir)
	addIgnoredCallFilesToMap(rset.IgnoredCallFiles, file2rules, rset.CgoFileMap, workDir)
	for _, rules := range file2rules {
		slices.SortStableFunc(rules, func(a, b rule.InstRule) int {
			return cmp.Compare(a.GetOrder(), b.GetOrder())
		})
	}
	return file2rules, slices.Sorted(maps.Keys(file2rules))
}

// addIgnoredCallFilesToMap gives every file in files an entry in file2rules,
// even one with no rule of its own.
func addIgnoredCallFilesToMap(
	files []string,
	file2rules map[string][]rule.InstRule,
	cgoMap map[string]string,
	workDir string,
) {
	for _, file := range files {
		if cgoBase, ok := cgoMap[file]; ok {
			file = filepath.Join(workDir, cgoBase)
		}
		if _, exists := file2rules[file]; !exists {
			file2rules[file] = nil
		}
	}
}

func addRulesToMap[T rule.InstRule](
	source map[string][]T,
	file2rules map[string][]rule.InstRule,
	cgoMap map[string]string,
	workDir string,
) {
	for file, rules := range source {
		if cgoBase, ok := cgoMap[file]; ok {
			// CGO or cover file path is always relative to the working directory
			file = filepath.Join(workDir, cgoBase)
		}
		for _, r := range rules {
			file2rules[file] = append(file2rules[file], r)
		}
	}
}

// ruleResult is what applying one rule to a file did.
type ruleResult struct {
	// needsGlobals reports whether the rule injected code that depends on the
	// globals file.
	needsGlobals bool
	// modified reports whether the rule changed the file. Call and literal
	// rules are attached to every file of a target package and change only the
	// files that contain a match; the other rule kinds only reach files setup
	// already matched.
	modified bool
	// noJoinpoint reports that the rule found nothing to instrument in the
	// file. A directive rule still sets modified then, so the file is
	// rewritten as before.
	noJoinpoint    bool
	matchedStructs []string
}

// applyOneRule applies a single rule to the target file.
func (ip *instrumentPhase) applyOneRule(ctx context.Context, r rule.InstRule, root *dst.File,
	funcDecl *dst.FuncDecl, found bool,
) (ruleResult, error) {
	switch rt := r.(type) {
	case *rule.InstFuncRule:
		// applyFuncRule reports whether it actually instrumented a function; a
		// func rule skipped via //otelc:ignore returns false so no globals file
		// is written for a package whose only func rules were ignored.
		modified, err := ip.applyFuncRule(ctx, rt, root, funcDecl, found)
		return ruleResult{needsGlobals: modified, modified: modified}, err
	case *rule.InstStructRule:
		structs, err := ip.applyStructRule(ctx, rt, root)
		modified := len(structs) > 0
		return ruleResult{
			needsGlobals:   false,
			modified:       modified,
			noJoinpoint:    err == nil && !modified,
			matchedStructs: structs,
		}, err
	case *rule.InstDeclRule:
		return ruleResult{needsGlobals: false, modified: true}, ip.applyDeclRule(ctx, rt, root)
	case *rule.InstRawRule:
		// applyRawRule reports whether it injected code. A rule without func can
		// find nothing to change, and a rule whose every target has
		// //otelc:ignore above it changes nothing and needs no globals file.
		applied, err := ip.applyRawRule(ctx, rt, root)
		return ruleResult{needsGlobals: applied, modified: applied, noJoinpoint: err == nil && !applied}, err
	case *rule.InstCallRule:
		modified, err := ip.applyCallRule(ctx, rt, root)
		return ruleResult{needsGlobals: false, modified: modified}, err
	case *rule.InstLitRule:
		modified, err := ip.applyLitRule(ctx, rt, root)
		return ruleResult{needsGlobals: false, modified: modified}, err
	case *rule.InstDirectiveRule:
		// applyDirectiveRule reports whether it instrumented a function.
		applied, err := ip.applyDirectiveRule(ctx, rt, root)
		return ruleResult{needsGlobals: applied, modified: true, noJoinpoint: err == nil && !applied}, err
	default:
		util.ShouldNotReachHere()
		return ruleResult{needsGlobals: false, modified: false}, nil
	}
}

// skipRuleForFileIgnore reports whether r must be skipped because a file-level
// //otelc:ignore is in effect and r does not opt back in via //otelc:instrument.
//
// Only function rules are overridable: the //otelc:instrument opt-in is a
// leading comment on a function declaration, so there is no way to force a
// non-func rule (struct/raw/call/decl/directive) through a file-level ignore.
// Such rules are always skipped when the file is ignored.
//
// Precedence: a function carrying both //otelc:instrument and //otelc:ignore
// passes this override check, but applyFuncRule then re-checks //otelc:ignore
// and skips it, so the closest-to-declaration //otelc:ignore wins.
func (ip *instrumentPhase) skipRuleForFileIgnore(r rule.InstRule, funcDecl *dst.FuncDecl, found bool) bool {
	fr, isFuncRule := r.(*rule.InstFuncRule)
	if !isFuncRule {
		ip.Debug("Skip non-func rule due to file-level //otelc:ignore (not overridable)", "rule", r.GetName())
		return true
	}
	if !found || !ast.FuncLeadHasDirective(funcDecl, util.DirectiveInstrument) {
		ip.Debug("Skip func rule due to file-level //otelc:ignore", "func", fr.Func, "rule", r.GetName())
		return true
	}
	return false
}

// rsetHasMethodCallRule reports whether rset contains at least one
// method_call rule.
func rsetHasMethodCallRule(rset *rule.InstRuleSet) bool {
	for _, rules := range rset.CallRules {
		for _, r := range rules {
			if r.MethodCall != "" {
				return true
			}
		}
	}
	return false
}

// methodCallMayMatch reports whether any file in file2rules has a method_call
// rule whose method name appears in that file's bytes. A receiver method call
// expression (x.Method(...)) must spell the method identifier in source, so a
// file without it cannot match; this cannot confirm a match, since that
// requires resolving the receiver's type, which is exactly what the caller
// uses this check to decide whether to bother doing at all. A glob target can
// attach a method_call rule to a package without ever matching a file in it,
// so this is a real filter, not just a formality.
func methodCallMayMatch(file2rules map[string][]rule.InstRule) bool {
	for file, rules := range file2rules {
		var names []string
		for _, r := range rules {
			if cr, ok := r.(*rule.InstCallRule); ok && cr.MethodCall != "" {
				names = append(names, cr.FuncName)
			}
		}
		if len(names) == 0 {
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			// Can't rule it out safely; fall back to the full check.
			return true
		}
		for _, name := range names {
			if bytes.Contains(raw, []byte(name)) {
				return true
			}
		}
	}
	return false
}

func callLitSymbolName(r rule.InstRule) (string, bool) {
	switch rt := r.(type) {
	case *rule.InstCallRule:
		return rt.FuncName, rt.FuncName != ""
	case *rule.InstLitRule:
		return rt.TypeName, rt.TypeName != ""
	default:
		return "", false
	}
}

// canFastSkipCallLit is sound because both matchers require the literal
// FuncName or TypeName identifier in the source bytes.
func canFastSkipCallLit(file string, rules []rule.InstRule) (bool, []byte) {
	if len(rules) == 0 {
		return false, nil
	}
	names := make([]string, 0, len(rules))
	for _, r := range rules {
		name, ok := callLitSymbolName(r)
		if !ok {
			return false, nil
		}
		names = append(names, name)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return false, nil
	}
	if ast.ContainsIgnoringCR(raw, util.DirectivePrefix) {
		return false, raw
	}
	for _, name := range names {
		if bytes.Contains(raw, []byte(name)) {
			return false, raw
		}
	}
	return true, nil
}

func validateCallLitRule(r rule.InstRule) error {
	switch rt := r.(type) {
	case *rule.InstCallRule:
		if len(rt.AppendArgs) > 0 {
			if _, err := parseAppendArgs(rt.AppendArgs); err != nil {
				return err
			}
		}
		if rt.Replace != "" {
			if _, err := newCallTemplate(rt.Replace); err != nil {
				return err
			}
		}
	case *rule.InstLitRule:
		if _, err := newLitFieldSetters(rt, nil); err != nil {
			return err
		}
		if rt.Pointer != "" {
			if _, err := newCallTemplate(rt.Pointer); err != nil {
				return ex.Wrapf(err, "failed to compile pointer template for %s", rt.StructLiteral)
			}
		}
		if rt.Value != "" {
			if _, err := newCallTemplate(rt.Value); err != nil {
				return ex.Wrapf(err, "failed to compile value template for %s", rt.StructLiteral)
			}
		}
	}
	return nil
}

// parseOrFastSkip validates rules before it skips files with no target symbol.
func (ip *instrumentPhase) parseOrFastSkip(
	file string, rules []rule.InstRule,
) (*dst.File, bool, error) {
	var root *dst.File
	var raw []byte
	var err error
	if !DiffDebugEnabled() {
		var skip bool
		skip, raw = canFastSkipCallLit(file, rules)
		if skip {
			for _, r := range rules {
				if err = validateCallLitRule(r); err != nil {
					return nil, false, ex.Wrapf(err, "applying rule %s", r.GetName())
				}
			}
			return nil, true, nil
		}
	}
	if raw != nil {
		root, err = ip.parseFileBytes(file, raw)
	} else {
		root, err = ip.parseFile(file)
	}
	if err != nil {
		return nil, false, ex.Wrapf(err, "parsing file %s", file)
	}
	return root, false, nil
}

// instrumentFile applies rules to a single file and reports whether any of
// them requires a globals file.
func (ip *instrumentPhase) instrumentFile(ctx context.Context, file string, rules []rule.InstRule) (bool, error) {
	if abs, absErr := filepath.Abs(file); absErr == nil {
		ip.currentSourceFile = filepath.Clean(abs)
	} else {
		ip.currentSourceFile = filepath.Clean(file)
	}
	root, skipped, err := ip.parseOrFastSkip(file, rules)
	if err != nil || skipped {
		return false, err
	}
	// The keys are nodes of one file, so drop the previous file's entries
	// instead of keeping its AST alive.
	ip.appliedRawIdentities = nil
	if ast.FileHasLeadingDirective(root, util.DirectiveIgnore) {
		ip.Debug("File-level //otelc:ignore found, only //otelc:instrument functions will be instrumented",
			"file", file)
	}

	if DiffDebugEnabled() {
		ip.diagnosticSource = file
	}
	// A rule can remove the last use of an import, for example a call rule
	// that replaces the call. Record the import names that the file uses
	// before any rule changes it.
	usedNames := imports.QualifierNames(root)
	result, changes, err := ip.applyRulesCapturingDiffs(ctx, rules, root)
	if err != nil {
		return false, err
	}

	ignoredSitesModified, err := ip.applyIgnoredCallSites(root)
	if err != nil {
		return false, ex.Wrapf(err, "applying //otelc:ignore call sites in %s", file)
	}
	ignoredFuncsModified := ip.applyIgnoredFuncs(root)
	modified := result.modified || ignoredSitesModified || ignoredFuncsModified

	// Leave a file no rule changed out of the compile command. A glob
	// target attaches call and literal rules to every file of every
	// package it matches, and rewriting those would needlessly reprint
	// them, including cgo and standard library files.
	if !modified {
		if DiffDebugEnabled() {
			ip.removeStaleDiff(filepath.Join(ip.debugArtifactDir(), filepath.Base(file)+".diff"))
		}
		return result.needsGlobals, nil
	}

	// Since trampoline-jump-if is performance-critical, perform AST level
	// optimization for them before writing to file
	if err = ip.optimizeTJumps(); err != nil {
		return false, ex.Wrapf(err, "optimizing trampoline jumps for %s", file)
	}
	// Go rejects an unused import, so blank each import whose last use the
	// rules removed.
	blanked, err := imports.BlankUnused(ctx, root, usedNames, ip.importNames)
	if err != nil {
		return false, ex.Wrapf(err, "blanking unused imports for %s", file)
	}
	for _, importPath := range blanked {
		ip.Debug("Blanked an import whose last use the rules removed", "file", file, "import", importPath)
	}
	// Mark the injected code, so stack traces and debuggers do not show it
	// as lines of the original file, and restore the original positions
	// after it.
	if markLineDirectives(ip.parser, root, file) == lineStale {
		ip.Debug("Line directives: the end of the file can have wrong positions", "file", file)
	}
	// Once all func rules targeting this file are applied, write instrumented
	// AST to new file and replace the original file in the compile command
	if err = ip.writeInstrumented(root, file, changes); err != nil {
		return false, ex.Wrapf(err, "writing instrumented file %s", file)
	}
	return result.needsGlobals, nil
}

func (ip *instrumentPhase) instrument(ctx context.Context, rset *rule.InstRuleSet) error {
	needsGlobals := false
	// Apply file rules first because they can introduce new files that used
	// by other rules such as raw rules
	for _, rule := range rset.FileRules {
		err := ip.applyFileRule(ctx, rule, rset.PackageName)
		if err != nil {
			return ex.Wrapf(err, "applying file rule %s to package %s", rule.Name, rset.PackageName)
		}
	}
	file2rules, files := groupRules(ip.workDir, rset)
	// Run the type-check once, before any file in the package is rewritten,
	// and only when a rule needs it. A method_call rule alone does not need
	// it unless some file's bytes can actually match one, since a glob
	// target can attach method_call rules to a package without any file
	// ever matching.
	needsExprTypes := rsetUsesImplements(rset) || ip.rsetHasEmbeddedInterfaceHook(rset) ||
		needsTypesForAppendArgs(file2rules)
	methodCallOnly := !needsExprTypes && rsetHasMethodCallRule(rset) && methodCallMayMatch(file2rules)
	if needsExprTypes || methodCallOnly {
		ip.methodCallInfoSkipExprTypes = methodCallOnly
		ip.ensureMethodCallInfo(ctx)
	}

	for _, file := range files {
		fileNeedsGlobals, err := ip.instrumentFile(ctx, file, file2rules[file])
		if err != nil {
			return err
		}
		needsGlobals = needsGlobals || fileNeedsGlobals
	}

	// Write globals file if any rule requires it because injected code
	// always requires some global variables and auxiliary declarations
	if needsGlobals {
		return ip.writeGlobals(rset.PackageName)
	}
	return nil
}
