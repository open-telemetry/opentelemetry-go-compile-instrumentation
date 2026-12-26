// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/imports"
	"go.opentelemetry.io/otelc/tool/internal/rule"
)

// applyFileRule introduces the new file to the target package at compile time.
func (ip *instrumentPhase) applyFileRule(ctx context.Context, fileRule *rule.InstFileRule, pkgName string) error {
	if pkgName == "" {
		return ex.Newf("cannot resolve the package name for rule %q; refusing to add %s",
			fileRule.Name, fileRule.File)
	}
	file, data, err := imports.ReadFileRuleSource(fileRule)
	if err != nil {
		return err
	}

	// Evaluate build constraints before adding the file to compilation.
	// go tool compile compiles all explicit CLI arguments unconditionally,
	// so we must skip files whose build constraints do not match the target platform.
	match, err := ast.MatchFileConstraints(ip.getBuildContext(), fileRule.ResolvedPath, fileRule.File, data)
	if err != nil {
		return ex.Wrapf(err, "matching build constraints for %s", file)
	}
	if !match {
		ip.Debug("File rule build constraints not satisfied; skipping", "rule", fileRule.Name, "file", fileRule.File)
		return nil
	}

	strippedSource := ast.StripBuildIgnoreTag(string(data))
	root, err := ast.NewAstParser().ParseSource(strippedSource)
	if err != nil {
		return ex.Wrapf(err, "parsing rule source file %s", file)
	}
	// Always rename the package name to the target package name
	root.Name.Name = pkgName

	// The file being added has its own imports that need to be in importcfg.
	// Without this, the compiler will fail with "could not import X" errors.
	if err = ip.updateImportConfigForFile(ctx, root, fileRule.Name); err != nil {
		return err
	}

	// Write back the modified AST to a new file in the working directory
	newFile := ip.addedFilePath(fileRule.File)
	err = ast.WriteFile(newFile, root)
	if err != nil {
		return ex.Wrapf(err, "writing instrumented file %s", newFile)
	}
	ip.Debug("Apply file rule", "rule", fileRule)

	// Add the new file as part of the source files to be compiled
	ip.addCompileArg(newFile)
	ip.keepForDebug(newFile)
	ruleName := fileRule.Name
	if ruleName == "" {
		ruleName = fileRule.File
	}
	ip.writeFileRuleDiffForDebug(newFile, ruleName)
	return nil
}

// addedFilePath returns where the file a rule adds from src is written for
// this compile. The name is otelc.<name>.go, numbered when that is already
// taken by the globals file or by a file an earlier rule added to the package.
// Two rules can add files with the same base name from different directories,
// and writing both to one path would compile the last one twice and drop the
// other.
func (ip *instrumentPhase) addedFilePath(src string) string {
	base := filepath.Base(src)
	name := "otelc." + strings.TrimSuffix(base, filepath.Ext(base))
	dir := ip.instrumentedDir()
	path := filepath.Join(dir, name+".go")
	for i := 1; filepath.Base(path) == otelcGlobalsFile || slices.Contains(ip.compileArgs, path); i++ {
		path = filepath.Join(dir, fmt.Sprintf("%s.%d.go", name, i))
	}
	return path
}
