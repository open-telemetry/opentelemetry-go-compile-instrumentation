// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package matcher

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

const goModFileName = "go.mod"

// CheckRuleFileVersion validates that doc's minimum otelc version is compatible
// with current, warning if doc relies on the legacy version fallback.
func CheckRuleFileVersion(ctx context.Context, path string, doc rule.File, current string) error {
	if doc.Legacy {
		util.LoggerFromContext(ctx).WarnContext(ctx,
			"rule file has no minimum otelc version; assuming legacy version", "file", path,
			"version", rule.LegacyVersion)
	}
	if err := rule.CheckVersion(current, doc.MinimumVersion); err != nil {
		return ex.Wrapf(err, "rule file %s", path)
	}
	return nil
}

// ParseRuleFile parses file's already-read content into the rules it declares,
// checking the rule-file version along the way. otelcVersion is the version of
// otelc that the rule file must support.
func ParseRuleFile(ctx context.Context, file string, content []byte, otelcVersion string) ([]rule.InstRule, error) {
	doc, parseErr := rule.ParseFile(content)
	if parseErr != nil {
		return nil, ex.Wrapf(parseErr, "parsing rule file %s", file)
	}
	if err := CheckRuleFileVersion(ctx, file, doc, otelcVersion); err != nil {
		return nil, err
	}
	doc.Path = file
	return doc.Rules()
}

// RulesFromDir recursively collects rule files under path. When skipSubmodules
// is true, subdirectories containing their own go.mod are skipped.
func RulesFromDir(path string, skipSubmodules bool) ([]string, error) {
	var filesToProcess []string

	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return ex.Wrap(err)
		}

		if skipSubmodules && d.IsDir() && p != path && util.PathExists(filepath.Join(p, goModFileName)) {
			return filepath.SkipDir
		}

		if !d.IsDir() && util.IsRuleFile(d.Name()) {
			filesToProcess = append(filesToProcess, p)
		}

		return nil
	})
	if err != nil {
		return nil, ex.Wrapf(err, "failed to walk directory %s", path)
	}

	return filesToProcess, nil
}

// CustomRuleFiles returns the rule files at path. path is a rule file or a
// directory that contains rule files.
func CustomRuleFiles(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, ex.Wrapf(err, "failed to stat %s", path)
	}
	if info.IsDir() {
		return RulesFromDir(path, false)
	}
	return []string{path}, nil
}

// LoadCustomRuleFile reads and parses the rule file at file. It returns the
// rules of the file, grouped by entry name. otelcVersion is the version of
// otelc that the rule file must support.
func LoadCustomRuleFile(
	ctx context.Context,
	file, otelcVersion string,
) (map[string][]rule.InstRule, error) {
	content, err := os.ReadFile(file)
	if err != nil {
		return nil, ex.Wrapf(err, "failed to read rule file %s", file)
	}
	rules, err := ParseRuleFile(ctx, file, content, otelcVersion)
	if err != nil {
		return nil, err
	}

	grouped := make(map[string][]rule.InstRule)
	for _, r := range rules {
		grouped[r.GetName()] = append(grouped[r.GetName()], r)
	}
	return grouped, nil
}

// RuleFileKey returns a key that identifies the rule file at path. Different
// paths to the same file (relative paths, symbolic links) give the same key.
// EvalSymlinks runs before Abs to avoid lexically removing ".." across symlinks,
// and again after Abs to resolve firmlinks in Getwd (e.g. macOS /var).
// If the path cannot be resolved, the key is the cleaned path.
func RuleFileKey(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	if abs, absErr := filepath.Abs(path); absErr == nil {
		if resolved, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
			return resolved
		}
		return abs
	}
	return filepath.Clean(path)
}
