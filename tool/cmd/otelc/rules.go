// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/urfave/cli/v3"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	formatText = "text"
	formatJSON = "json"
)

//nolint:gochecknoglobals // Implementation of a CLI command
var commandRules = cli.Command{
	Name:        "rules",
	Description: "Inspect and validate instrumentation rule files",
	Commands: []*cli.Command{
		&commandRulesLint,
	},
}

//nolint:gochecknoglobals // Implementation of a CLI command
var commandRulesLint = cli.Command{
	Name:        "lint",
	Description: "Validate instrumentation rule YAML files against the rule schema",
	ArgsUsage:   "[file|dir ...]",
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:  "format",
			Usage: "Output format for diagnostics: text or json",
			Value: formatText,
		},
	},
	Before: addLoggerPhaseAttribute,
	Action: lintRulesAction,
}

func lintRulesAction(_ context.Context, cmd *cli.Command) error {
	format := cmd.String("format")
	if format != formatText && format != formatJSON {
		return util.UsageErrorf("unsupported --format %q: expected text or json", format)
	}

	targets := cmd.Args().Slice()
	if len(targets) == 0 {
		targets = []string{"."}
	}

	paths, err := collectRuleFiles(targets)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return util.UsageErrorf("no rule YAML files found")
	}

	var allDiags []rule.Diagnostic
	for _, p := range paths {
		content, readErr := os.ReadFile(p)
		if readErr != nil {
			return ex.Wrapf(readErr, "reading %s", p)
		}
		diags := rule.LintFile(filepath.ToSlash(p), content)
		allDiags = append(allDiags, diags...)
	}

	if writeErr := writeRuleDiagnostics(cmd, format, allDiags); writeErr != nil {
		return writeErr
	}
	if len(allDiags) > 0 {
		// The diagnostics above already say what is wrong and where, so a
		// stack trace would only push them off the screen.
		return util.UsageErrorf("found %d rule schema issue(s)", len(allDiags))
	}
	return nil
}

func writeRuleDiagnostics(cmd *cli.Command, format string, diags []rule.Diagnostic) error {
	if format == formatJSON {
		if diags == nil {
			diags = []rule.Diagnostic{}
		}
		enc := json.NewEncoder(cmd.Writer)
		enc.SetIndent("", "  ")
		if err := enc.Encode(diags); err != nil {
			return ex.Wrapf(err, "encoding rule lint diagnostics")
		}
		return nil
	}

	for _, d := range diags {
		if _, err := fmt.Fprintln(cmd.Writer, d.String()); err != nil {
			return ex.Wrapf(err, "writing rule lint diagnostics")
		}
	}
	return nil
}

func collectRuleFiles(targets []string) ([]string, error) {
	seen := make(map[string]struct{})
	var files []string
	addFile := func(p string) {
		clean := filepath.Clean(p)
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		files = append(files, clean)
	}

	for _, target := range targets {
		info, err := os.Stat(target)
		if err != nil {
			return nil, util.UsageErrorf("accessing %q: %v", target, err)
		}
		if !info.IsDir() {
			addFile(target)
			continue
		}
		if walkErr := walkRuleDir(target, addFile); walkErr != nil {
			return nil, walkErr
		}
	}

	slices.Sort(files)
	return files, nil
}

func walkRuleDir(root string, addFile func(string)) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if shouldSkipRuleWalkDir(p, root, d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if isRuleFilename(d.Name()) {
			addFile(p)
		}
		return nil
	})
}

func shouldSkipRuleWalkDir(path, root, name string) bool {
	if path == root {
		return false
	}
	return name == ".git" || name == ".otelc-build" || name == "vendor" ||
		name == "node_modules" || name == "testdata"
}

func isRuleFilename(name string) bool {
	if name == "otelc.yaml" || name == "otelc.yml" {
		return true
	}
	return strings.HasSuffix(name, ".otelc.yaml") || strings.HasSuffix(name, ".otelc.yml")
}
