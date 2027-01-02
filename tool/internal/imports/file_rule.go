// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package imports

import (
	"errors"
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	toolruntime "go.opentelemetry.io/otelc/tool/internal/runtime"
	"go.opentelemetry.io/otelc/tool/util"
)

// ReadFileRuleSource reads the source file of a file rule. It rejects paths
// that leave the rule package directory, both lexically and through symlinks.
// It returns the path of the file and its contents.
func ReadFileRuleSource(fileRule *rule.InstFileRule) (string, []byte, error) {
	if fileRule.Path == util.InternalPath {
		data, err := toolruntime.ReadInternalFile(fileRule.File)
		if err != nil {
			return "", nil, err
		}
		return fileRule.File, data, nil
	}
	if strings.TrimSpace(fileRule.ResolvedPath) == "" {
		return "", nil, ex.Newf("resolved path for rule %q is empty", fileRule.Name)
	}
	if strings.TrimSpace(fileRule.File) == "" {
		return "", nil, ex.Newf("file for rule %q is empty", fileRule.Name)
	}
	if rule.IsDisallowedFilePath(fileRule.File) {
		return "", nil, ex.Newf("file %q for rule %q must be a relative path", fileRule.File, fileRule.Name)
	}

	absBase, err := filepath.Abs(fileRule.ResolvedPath)
	if err != nil {
		return "", nil, ex.Wrapf(err, "resolving absolute path for rule directory %s", fileRule.ResolvedPath)
	}

	file := filepath.Join(absBase, fileRule.File)

	// Lexical containment check: ensure candidate path does not escape absBase.
	lexRel, err := filepath.Rel(absBase, file)
	if err != nil || lexRel == ".." || strings.HasPrefix(lexRel, ".."+string(filepath.Separator)) {
		return "", nil, ex.Newf("file %s is outside rule package directory %s", fileRule.File, fileRule.ResolvedPath)
	}

	// Root access ensures the file read stays within absBase. It follows only
	// contained relative symlinks and rejects absolute or escaping symlink
	// targets. On supported platforms it also keeps the opened root stable if
	// the directory is renamed while the rule is applied.
	ruleRoot, err := os.OpenRoot(absBase)
	if err != nil {
		return "", nil, ex.Wrapf(err, "opening rule package directory %s", fileRule.ResolvedPath)
	}
	defer func() { _ = ruleRoot.Close() }()

	// Read into memory so later processing never mutates shared temp rule files.
	data, err := ruleRoot.ReadFile(fileRule.File)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil, ex.Newf("file %s not found in %s", fileRule.File, fileRule.ResolvedPath)
		}
		return "", nil, ex.Wrapf(err, "reading rule source file %s", file)
	}
	return file, data, nil
}

// FileRuleImports returns imports from a rule source that satisfies the active build constraints.
func FileRuleImports(bctx *build.Context, fileRule *rule.InstFileRule) ([]string, error) {
	file, data, err := ReadFileRuleSource(fileRule)
	if err != nil {
		return nil, err
	}
	match, err := ast.MatchFileConstraints(bctx, fileRule.ResolvedPath, fileRule.File, data)
	if err != nil {
		return nil, ex.Wrapf(err, "matching add_file rule constraints for %s", file)
	}
	if !match {
		return nil, nil
	}
	parsed, err := parser.ParseFile(token.NewFileSet(), file, data, parser.ImportsOnly)
	if err != nil {
		return nil, ex.Wrapf(err, "parsing add_file rule source %s", file)
	}
	paths := make([]string, 0, len(parsed.Imports))
	for _, imp := range parsed.Imports {
		if path, unquoteErr := strconv.Unquote(imp.Path.Value); unquoteErr == nil {
			paths = append(paths, path)
		}
	}
	return paths, nil
}
