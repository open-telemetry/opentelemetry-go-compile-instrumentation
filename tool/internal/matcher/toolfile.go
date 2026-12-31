// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package matcher

import (
	"path/filepath"
	"slices"
	"strconv"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	// ToolFileCanonical is the canonical name for the instrumentation config file.
	ToolFileCanonical = "otel.instrumentation.go"
	// ToolFileAlias is the accepted alias for the instrumentation config file.
	ToolFileAlias = "otelc.tool.go"
)

// FindToolFile returns the instrumentation config file inside moduleDir, or ""
// if none exists. Returns an error if both canonical and alias names exist.
func FindToolFile(moduleDir string) (string, error) {
	canonical := filepath.Join(moduleDir, ToolFileCanonical)
	alias := filepath.Join(moduleDir, ToolFileAlias)

	canonicalExists := util.PathExists(canonical)
	aliasExists := util.PathExists(alias)

	switch {
	case canonicalExists && aliasExists:
		return "", ex.Newf(
			"both %q and %q exist; only one instrumentation config file is allowed",
			ToolFileCanonical,
			ToolFileAlias,
		)
	case canonicalExists:
		return canonical, nil
	case aliasExists:
		return alias, nil
	default:
		return "", nil
	}
}

// FindToolFiles returns all instrumentation config files found in moduleDirs,
// sorted for deterministic rule loading.
func FindToolFiles(moduleDirs []string) ([]string, error) {
	toolFiles := make([]string, 0, len(moduleDirs))
	for _, dir := range moduleDirs {
		toolFile, err := FindToolFile(dir)
		if err != nil {
			return nil, err
		}
		if toolFile != "" {
			toolFiles = append(toolFiles, toolFile)
		}
	}
	slices.Sort(toolFiles)
	return toolFiles, nil
}

// CollectToolFileImports validates that all imports in toolFile are blank
// imports and returns the ones not already present in seenImports.
func CollectToolFileImports(toolFile string, f *dst.File, seenImports map[string]bool) ([]string, error) {
	importPaths := make([]string, 0, len(f.Imports))

	for _, imp := range f.Imports {
		if imp.Name == nil {
			return nil, ex.Newf(
				"%s: import %s must be a blank import (use `_ %s`)",
				toolFile,
				imp.Path.Value,
				imp.Path.Value,
			)
		}
		if imp.Name.Name != ast.IdentIgnore {
			return nil, ex.Newf(
				"%s: import %s must be a blank import (named imports are not allowed)",
				toolFile,
				imp.Path.Value,
			)
		}

		importPath, unquoteErr := strconv.Unquote(imp.Path.Value)
		if unquoteErr != nil {
			return nil, ex.Wrapf(
				unquoteErr,
				"failed to unquote import path %s in %s",
				imp.Path.Value,
				toolFile,
			)
		}

		if seenImports[importPath] {
			continue
		}

		seenImports[importPath] = true
		importPaths = append(importPaths, importPath)
	}

	return importPaths, nil
}
