// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"encoding/json"
	"os"
	"path/filepath"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

// load loads the matched rules from the build temp directory.
// TODO: Shared memory across all sub-processes is possible
func (ip *instrumentPhase) load() ([]*rule.InstRuleSet, error) {
	f := util.GetMatchedRuleFile()
	content, err := os.ReadFile(f)
	if os.IsNotExist(err) {
		return nil, ex.Newf("no instrumentation configuration found (%s does not exist); "+
			"run `otelc setup` in the module directory before building with `-toolexec`, "+
			"or build with `otelc go build` instead", f)
	}
	if err != nil {
		return nil, ex.Wrapf(err, "failed to read file %s", f)
	}
	rset := make([]*rule.InstRuleSet, 0)
	err = json.Unmarshal(content, &rset)
	if err != nil {
		return nil, ex.Wrapf(err, "failed to unmarshal JSON")
	}

	ip.Debug("Load matched rule sets", "path", f)
	return rset, nil
}

// loadImportNames loads the import name table. A missing file is not
// an error, since the table only improves a fallback guess.
func loadImportNames() (map[string]string, error) {
	f := util.GetImportNamesFile()
	content, err := os.ReadFile(f)
	if os.IsNotExist(err) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, ex.Wrapf(err, "failed to read file %s", f)
	}
	names := make(map[string]string)
	if jsonErr := json.Unmarshal(content, &names); jsonErr != nil {
		return nil, ex.Wrapf(jsonErr, "failed to unmarshal JSON")
	}
	return names, nil
}

// match matches the rules with the compile command. Setup writes one rule
// set for each package compile, so match returns the first set that matches.
func (ip *instrumentPhase) match(allSet []*rule.InstRuleSet, args []string) *rule.InstRuleSet {
	// Several packages can share an import path, such as every main package
	// of a build, so a rule set only matches a compile that holds the files
	// its rules were matched in. A go test run can also compile one package
	// twice, with and without its _test.go files, so the rule set must come
	// from the same kind of compile as this one.
	importPath := util.FindFlagValue(args, "-p")
	util.Assert(importPath != "", "sanity check")
	isTest := util.IsTestBuild(args)
	compiled := make(map[string]bool, len(args))
	for _, arg := range args {
		if !util.IsGoFile(arg) {
			continue
		}
		if abs, err := filepath.Abs(arg); err == nil {
			compiled[abs] = true
		}
	}
	for _, rset := range allSet {
		if rset.ModulePath != importPath || rset.IsTest != isTest {
			continue
		}
		resolved := ip.resolveGeneratedSources(rset, args)
		if ip.compilesRuleFiles(resolved, compiled) {
			ip.Debug("Match rule set", "set", resolved)
			return resolved
		}
	}
	return nil
}

// resolveGeneratedSources returns a copy of rset whose generated-source
// mapping points at the generated files of this compile command, relative to
// workDir. Up to Go 1.27 a generated file is in workDir itself. Go 1.28 runs
// cgo as a separate action with its own -objdir, so its *.cgo1.go lives in a
// sibling directory and is addressed from workDir (for example
// ../b046/native.cgo1.go). groupRules joins workDir with these values.
func (ip *instrumentPhase) resolveGeneratedSources(rset *rule.InstRuleSet, args []string) *rule.InstRuleSet {
	if len(rset.CgoFileMap) == 0 {
		return rset
	}
	copySet := *rset
	copySet.CgoFileMap = make(map[string]string, len(rset.CgoFileMap))
	for source, base := range rset.CgoFileMap {
		copySet.CgoFileMap[source] = ip.generatedSourcePath(base, args)
	}
	return &copySet
}

// generatedSourcePath returns the path of the generated source file base,
// relative to workDir, as named in this compile command. When the command
// does not list the file, base is returned unchanged, the Go 1.27 layout.
func (ip *instrumentPhase) generatedSourcePath(base string, args []string) string {
	workDir, err := filepath.Abs(ip.workDir)
	if err != nil {
		return base
	}
	for _, arg := range args {
		if !util.IsGoFile(arg) || filepath.Base(arg) != base {
			continue
		}
		abs, absErr := filepath.Abs(arg)
		if absErr != nil {
			continue
		}
		rel, relErr := filepath.Rel(workDir, abs)
		if relErr != nil {
			continue
		}
		return rel
	}
	return base
}

// compilesRuleFiles reports whether every file rset has rules for is in
// compiled, using the same cgo file mapping as instrument.
func (ip *instrumentPhase) compilesRuleFiles(rset *rule.InstRuleSet, compiled map[string]bool) bool {
	_, files := groupRules(ip.workDir, rset)
	for _, file := range files {
		if !compiled[file] {
			return false
		}
	}
	return true
}
