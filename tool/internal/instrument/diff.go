// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dave/dst"
	"github.com/pmezard/go-difflib/difflib"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

const diffContextLines = 3

// DiffDebugEnabled parses OTELC_DEBUG the same way the --debug flag does
// (urfave/cli's EnvVars source), so OTELC_DEBUG=0 disables the diff output
// the same as an absent variable, rather than only an empty string doing so.
func DiffDebugEnabled() bool {
	debug, err := strconv.ParseBool(os.Getenv(util.EnvOtelcDebug))
	return err == nil && debug
}

// ruleChange is one rule's incremental contribution to a file, captured by
// rendering the AST immediately before and after applying it.
type ruleChange struct {
	name          string
	before, after []byte
}

// applyRulesCapturingDiffs applies rules to root in order, identically to a
// plain loop over applyOneRule, but under --debug also renders the AST
// before and after each application so writeDiffForDebug can later attribute
// each change to the rule that produced it and to its position in the
// application order. Rendering is skipped entirely when debug is off, so the
// default build path pays nothing extra.
func (ip *instrumentPhase) applyRulesCapturingDiffs(
	ctx context.Context,
	rules []rule.InstRule,
	root *dst.File,
) (ruleResult, []ruleChange, error) {
	return ip.applyRulesCapturingDiffsWithRenderer(ctx, rules, root, ast.RenderFile)
}

func (ip *instrumentPhase) applyRulesCapturingDiffsWithRenderer(
	ctx context.Context,
	rules []rule.InstRule,
	root *dst.File,
	render func(*dst.File) ([]byte, error),
) (ruleResult, []ruleChange, error) {
	debug := !ip.bare && DiffDebugEnabled()
	capturing := debug
	var prev []byte
	if capturing {
		var err error
		prev, err = render(root)
		if err != nil {
			ip.Warn("failed to snapshot AST for instrumentation diff", "phase", "before rules", "error", err)
			capturing = false
		}
	}

	fileIgnored := ast.FileHasLeadingDirective(root, util.DirectiveIgnore)

	var (
		result  ruleResult
		changes []ruleChange
	)
	for _, r := range rules {
		targets, err := ip.findFuncRuleTargets(r, root, debug)
		if err != nil {
			return result, changes, err
		}
		for _, target := range targets {
			res, applied, applyErr := ip.applyRuleToTarget(ctx, r, root, target, fileIgnored)
			if applyErr != nil {
				return result, changes, applyErr
			}
			if !applied {
				continue
			}
			ip.recordRuleResult(&result, r, res, debug)
			if !capturing {
				continue
			}

			after, renderErr := render(root)
			if renderErr != nil {
				ip.Warn("failed to snapshot AST for instrumentation diff", "rule", r.GetName(), "error", renderErr)
				capturing = false
				continue
			}
			if !bytes.Equal(prev, after) {
				changes = append(changes, ruleChange{name: r.GetName(), before: prev, after: after})
			}
			prev = after
		}
	}
	return result, changes, nil
}

// applyRuleToTarget applies r to one function it targets. It reports false
// when the rule was skipped for that function.
func (ip *instrumentPhase) applyRuleToTarget(ctx context.Context, r rule.InstRule, root *dst.File,
	target funcRuleTarget, fileIgnored bool,
) (ruleResult, bool, error) {
	debug := !ip.bare && DiffDebugEnabled()
	if target.skip {
		return ruleResult{}, false, nil
	}
	if fileIgnored && ip.skipRuleForFileIgnore(r, target.decl, target.found) {
		if debug {
			ip.reportDecision(r, "ignored")
		}
		return ruleResult{}, false, nil
	}
	ignoredBefore := ip.ignoredMatches
	res, err := ip.applyOneRule(ctx, r, root, target.decl, target.found)
	if err != nil {
		return res, false, ex.Wrapf(err, "applying rule %s", r.GetName())
	}
	if debug {
		ip.reportApplied(r, res, ip.ignoredMatches > ignoredBefore)
	}
	return res, true, nil
}

// recordRuleResult folds the result of applying r to one function into result.
func (ip *instrumentPhase) recordRuleResult(result *ruleResult, r rule.InstRule, res ruleResult, debug bool) {
	result.modified = result.modified || res.modified
	if res.needsGlobals {
		result.needsGlobals = true
		if debug {
			ip.globalsContributors = append(ip.globalsContributors, r.GetName())
		}
	}
}

// funcRuleTarget is the function a func rule targets in a file.
type funcRuleTarget struct {
	decl  *dst.FuncDecl
	found bool
	// skip reports that the function does not satisfy the rule's
	// *_implements sub-filters.
	skip bool
}

// findFuncRuleTargets finds every function r targets in root when r is a func
// rule, which is more than one only for init. It returns a single zero value
// for other rules. Under debug, a failed lookup or *_implements filter is
// reported as r's decision.
func (ip *instrumentPhase) findFuncRuleTargets(r rule.InstRule, root *dst.File, debug bool) ([]funcRuleTarget, error) {
	fr, ok := r.(*rule.InstFuncRule)
	if !ok {
		return []funcRuleTarget{{}}, nil
	}
	reason := ""
	var rejection *string
	if debug {
		rejection = &reason
	}
	decls, err := ast.FindFuncDeclsReporting(root, fr, ip.importNames, rejection)
	if err != nil {
		return nil, ex.Wrapf(err, "finding function %s", fr.Func)
	}
	if len(decls) == 0 {
		if debug && reason != "" {
			ip.reportDecision(r, reason)
		}
		return []funcRuleTarget{{}}, nil
	}
	targets := make([]funcRuleTarget, 0, len(decls))
	for _, decl := range decls {
		skip, skipErr := ip.skipFuncRuleForImplements(fr, decl, true, root)
		if skipErr != nil {
			return nil, ex.Wrapf(skipErr, "matching function %s", fr.Func)
		}
		if skip && debug {
			ip.reportDecision(r, "signature_mismatch")
		}
		targets = append(targets, funcRuleTarget{decl: decl, found: true, skip: skip})
	}
	return targets, nil
}

// reportApplied reports the decision for a rule that was applied. A function
// rule is reported only when it changed the file: findFuncRuleTargets already
// reported a failed lookup. ignored reports that the rule skipped a match
// for //otelc:ignore.
func (ip *instrumentPhase) reportApplied(r rule.InstRule, res ruleResult, ignored bool) {
	if _, isFunc := r.(*rule.InstFuncRule); isFunc && !res.modified {
		return
	}
	reason := ""
	switch {
	case res.modified && !res.noJoinpoint:
	case ignored:
		reason = "ignored"
	default:
		reason = "no_joinpoint"
	}
	ip.reportStructDecision(r, reason, res.matchedStructs)
}

// removeStaleDiff removes a stale diff file at dest if it exists.
// If removal fails with an error other than os.ErrNotExist, a warning is logged.
func removeStaleDiff(dest string, logger *slog.Logger) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if err := os.Remove(dest); err != nil && !os.IsNotExist(err) {
		logger.Warn("failed to remove stale instrumentation diff", "dest", dest, "error", err)
	}
}

func (ip *instrumentPhase) removeStaleDiff(dest string) {
	if ip.bare {
		return
	}
	removeStaleDiff(dest, ip.logger)
}

// writeDiffForDebug writes a report of what otelc wove into oldFile next to
// the copies keepForDebug already saves: a unified diff per rule, in
// application order, so an injected change can be traced back to the rule
// that caused it, followed by the full old-to-new diff. That full diff is
// the authoritative one for what the compiler actually sees, because
// post-processing (optimizeTJumps) can still alter the file after the last
// rule has run, so the per-rule sections need not sum to it.
func (ip *instrumentPhase) writeDiffForDebug(oldFile, newFile string, changes []ruleChange) {
	if ip.bare || !DiffDebugEnabled() {
		return
	}

	dest := filepath.Join(ip.debugArtifactDir(), filepath.Base(oldFile)+".diff")

	originalFile := oldFile
	if oldFile == newFile && isGeneratedSource(oldFile) {
		// Generated source is rewritten in place; vet keeps the original.
		originalFile = generatedVetSourcePath(oldFile)
	}
	oldContent, err := os.ReadFile(originalFile)
	if err != nil {
		ip.removeStaleDiff(dest)
		ip.Warn("failed to read original file for diff", "path", originalFile, "error", err)
		return
	}
	newContent, err := os.ReadFile(newFile)
	if err != nil {
		ip.removeStaleDiff(dest)
		ip.Warn("failed to read instrumented file for diff", "path", newFile, "error", err)
		return
	}
	if bytes.Equal(oldContent, newContent) && len(changes) == 0 {
		ip.removeStaleDiff(dest)
		return
	}

	var report strings.Builder
	for i, c := range changes {
		// Both sides are the same file at different points in the rule
		// sequence. The suffix keeps the two header lines distinguishable
		// while leaving the path itself the first whitespace-delimited
		// token, which is what patch(1) reads as the filename.
		text, diffErr := unifiedDiff(c.before, c.after,
			fmt.Sprintf("%s (before %s)", oldFile, c.name),
			fmt.Sprintf("%s (after %s)", oldFile, c.name))
		if diffErr != nil {
			ip.Warn("failed to generate per-rule instrumentation diff", "rule", c.name, "error", diffErr)
			continue
		}
		if text == "" {
			continue
		}
		_, _ = fmt.Fprintf(&report, "=== rule %d/%d: %s ===\n%s\n", i+1, len(changes), c.name, text)
	}

	fullText, err := unifiedDiff(oldContent, newContent, oldFile, newFile)
	if err != nil {
		ip.Warn("failed to generate full instrumentation diff", "path", oldFile, "error", err)
		return
	}
	if report.Len() > 0 {
		if fullText == "" {
			_, _ = fmt.Fprintf(&report, "=== full diff: %s -> %s (no net changes) ===\n", oldFile, newFile)
		} else {
			_, _ = fmt.Fprintf(&report, "=== full diff: %s -> %s ===\n%s", oldFile, newFile, fullText)
		}
	} else {
		_, _ = report.WriteString(fullText)
	}

	if err = os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		ip.Warn("failed to create directory for instrumentation diff", "dest", dest, "error", err)
		return
	}
	if err = os.WriteFile(dest, []byte(report.String()), 0o600); err != nil {
		ip.Warn("failed to write instrumentation diff", "dest", dest, "error", err)
		return
	}
	ip.Info("Wrote instrumentation diff", "path", dest, "rules", len(changes))
}

// WriteAddedSourceDiff writes a unified diff representing a new file
// introduced entirely by instrumentation, with /dev/null as the original source.
func WriteAddedSourceDiff(dest, newFile, header string, logger *slog.Logger) {
	if !DiffDebugEnabled() {
		return
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	newContent, err := os.ReadFile(newFile)
	if err != nil {
		removeStaleDiff(dest, logger)
		logger.Warn("failed to read added file for diff", "path", newFile, "error", err)
		return
	}

	diffText, err := unifiedDiff(nil, newContent, "/dev/null", newFile)
	if err != nil {
		logger.Warn("failed to generate added source instrumentation diff", "path", newFile, "error", err)
		return
	}

	var report strings.Builder
	if header != "" {
		_, _ = report.WriteString(header)
		if !strings.HasSuffix(header, "\n") {
			_ = report.WriteByte('\n')
		}
	}
	_, _ = report.WriteString(diffText)

	if err = os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		logger.Warn("failed to create directory for instrumentation diff", "dest", dest, "error", err)
		return
	}
	if err = os.WriteFile(dest, []byte(report.String()), 0o600); err != nil {
		logger.Warn("failed to write instrumentation diff", "dest", dest, "error", err)
		return
	}
	logger.Info("Wrote added source instrumentation diff", "path", dest)
}

// writeAddedSourceDiffForDebug writes a unified diff representing a new file
// introduced entirely by instrumentation, with /dev/null as the original source.
func (ip *instrumentPhase) writeAddedSourceDiffForDebug(newFile, header string) {
	if ip.bare {
		return
	}
	dest := filepath.Join(ip.debugArtifactDir(), filepath.Base(newFile)+".diff")
	WriteAddedSourceDiff(dest, newFile, header, ip.logger)
}

// writeFileRuleDiffForDebug records a generated InstFileRule file in the debug
// report, attributed to the rule that introduced it.
func (ip *instrumentPhase) writeFileRuleDiffForDebug(newFile, ruleName string) {
	if ip.bare {
		return
	}
	header := fmt.Sprintf("=== rule: %s ===", ruleName)
	ip.writeAddedSourceDiffForDebug(newFile, header)
}

// FormatGeneratedFileHeader formats the header block for generated instrumentation files,
// listing the contributing rules in order.
func FormatGeneratedFileHeader(filename string, contributors []string) string {
	var header strings.Builder
	_, _ = fmt.Fprintf(&header, "=== generated instrumentation file: %s ===", filename)
	if len(contributors) > 0 {
		_, _ = header.WriteString("\nrules:")
		for _, c := range contributors {
			_, _ = fmt.Fprintf(&header, "\n  - %s", c)
		}
	}
	return header.String()
}

// writeGlobalsDiffForDebug records the generated otelc.globals.go file in the
// debug report, attributing it to the rules that required its generation.
func (ip *instrumentPhase) writeGlobalsDiffForDebug(path string, contributors []string) {
	header := FormatGeneratedFileHeader(otelcGlobalsFile, contributors)
	ip.writeAddedSourceDiffForDebug(path, header)
}

func unifiedDiff(a, b []byte, fromFile, toFile string) (string, error) {
	return difflib.GetUnifiedDiffString(difflib.UnifiedDiff{
		A:        diffLines(a),
		B:        diffLines(b),
		FromFile: fromFile,
		ToFile:   toFile,
		Context:  diffContextLines,
	})
}

func diffLines(content []byte) []string {
	var lines []string
	for line := range strings.Lines(string(content)) {
		if !strings.HasSuffix(line, "\n") {
			// difflib writes each entry verbatim, so keep the marker with
			// its source line to avoid counting it in the hunk range.
			line += "\n\\ No newline at end of file\n"
		}
		lines = append(lines, line)
	}
	return lines
}
