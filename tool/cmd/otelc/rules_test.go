// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("write boom")
}

func runRulesCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := commandRules
	cmd.Before = nil
	sub := *cmd.Commands[0]
	sub.Before = nil
	cmd.Commands = []*cli.Command{&sub}

	app := &cli.Command{
		Name:     "otelc",
		Writer:   &out,
		Commands: []*cli.Command{&cmd},
	}
	err := app.Run(t.Context(), append([]string{"otelc", "rules"}, args...))
	return out.String(), err
}

func TestCommandRulesLint(t *testing.T) {
	t.Run("valid directory passes and skips testdata", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "otelc.yaml"), []byte(`version: "v1.2.0"
good_rule:
  target: main
  where:
    func: Run
  do:
    - inject_code:
        raw: _ = 0
`), 0o600))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "testdata"), 0o750))
		require.NoError(
			t,
			os.WriteFile(filepath.Join(dir, "testdata", "otelc.yaml"), []byte(`bad: { bogus: 1 }`), 0o600),
		)

		out, err := runRulesCLI(t, "lint", dir)
		require.NoError(t, err)
		assert.Empty(t, out)
	})

	t.Run("text output reports line and suggestion", func(t *testing.T) {
		dir := t.TempDir()
		rulePath := filepath.Join(dir, "custom.otelc.yaml")
		require.NoError(t, os.WriteFile(rulePath, []byte(`bad:
  target: main
  where:
    fnc: Run
  do:
    - inject_code:
        raw: _ = 0
`), 0o600))

		out, err := runRulesCLI(t, "lint", dir)
		require.ErrorContains(t, err, "found 1 rule schema issue(s)")
		var usageErr *util.UsageError
		require.ErrorAs(t, err, &usageErr, "findings are reported without a stack trace")
		assert.Contains(t, out, ":4:5:")
		assert.Contains(t, out, `did you mean "func"?`)
	})

	t.Run("json output returns structured diagnostics", func(t *testing.T) {
		dir := t.TempDir()
		rulePath := filepath.Join(dir, "otelc.yaml")
		require.NoError(t, os.WriteFile(rulePath, []byte(`bad:
  target: main
  where:
    func: Run
  do:
    - inject_hook:
        xbefore: BeforeRun
        path: example.com/h
`), 0o600))

		out, err := runRulesCLI(t, "lint", "--format", "json", rulePath)
		require.ErrorContains(t, err, "found 1 rule schema issue(s)")
		var usageErr *util.UsageError
		require.ErrorAs(t, err, &usageErr, "findings are reported without a stack trace")

		var diags []rule.Diagnostic
		require.NoError(t, json.Unmarshal([]byte(out), &diags))
		require.Len(t, diags, 1)
		assert.Equal(t, 6, diags[0].Line)
		assert.Equal(t, "inject_hooks", diags[0].Suggestion)
	})

	t.Run("clean json output emits empty array", func(t *testing.T) {
		dir := t.TempDir()
		rulePath := filepath.Join(dir, "otelc.yaml")
		require.NoError(t, os.WriteFile(rulePath, []byte(`ok:
  target: main
  do:
    - add_file:
        file: f.go
        path: example.com/h
`), 0o600))

		out, err := runRulesCLI(t, "lint", "--format", "json", rulePath)
		require.NoError(t, err)
		assert.JSONEq(t, "[]", out)
	})

	t.Run("rejects empty directory, missing path, and unsupported format", func(t *testing.T) {
		var usageErr *util.UsageError
		emptyDir := t.TempDir()
		_, err := runRulesCLI(t, "lint", emptyDir)
		require.ErrorContains(t, err, "no rule YAML files found")
		require.ErrorAs(t, err, &usageErr, "an empty directory is reported without a stack trace")

		missing := filepath.Join(emptyDir, "missing.yaml")
		_, err = runRulesCLI(t, "lint", missing)
		require.ErrorContains(t, err, fmt.Sprintf("accessing %q", missing))
		require.ErrorAs(t, err, &usageErr, "a missing path is reported without a stack trace")

		_, err = runRulesCLI(t, "lint", "--format", "xml", emptyDir)
		require.ErrorContains(t, err, "unsupported --format")
		require.ErrorAs(t, err, &usageErr, "a bad flag is reported without a stack trace")
	})

	t.Run("skips ignored directories and deduplicates repeated file arguments", func(t *testing.T) {
		dir := t.TempDir()
		for _, skip := range []string{".git", ".otelc-build", "vendor", "node_modules"} {
			sub := filepath.Join(dir, skip)
			require.NoError(t, os.MkdirAll(sub, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(sub, "otelc.yaml"), []byte("bad: []"), 0o600))
		}
		validPath := filepath.Join(dir, "otelc.yaml")
		require.NoError(t, os.WriteFile(validPath, []byte(`ok:
  target: main
  do:
    - add_file:
        file: f.go
        path: example.com/h
`), 0o600))

		out, err := runRulesCLI(t, "lint", dir, validPath, validPath)
		require.NoError(t, err)
		assert.Empty(t, out)
	})

	t.Run("defaults to current working directory when no args given", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "otelc.yaml"), []byte(`ok:
  target: main
  do:
    - add_file:
        file: f.go
        path: example.com/h
`), 0o600))
		t.Chdir(dir)

		out, err := runRulesCLI(t, "lint")
		require.NoError(t, err)
		assert.Empty(t, out)
	})

	t.Run("reports unreadable file and writer errors", func(t *testing.T) {
		dir := t.TempDir()
		rulePath := filepath.Join(dir, "otelc.yaml")
		require.NoError(t, os.WriteFile(rulePath, []byte(`bad:
  target: main
  where:
    fnc: Run
  do:
    - inject_code:
        raw: _ = 0
`), 0o600))

		for _, format := range []string{"text", "json"} {
			cmd := commandRules
			cmd.Before = nil
			sub := *cmd.Commands[0]
			sub.Before = nil
			cmd.Commands = []*cli.Command{&sub}
			app := &cli.Command{
				Name:     "otelc",
				Writer:   failingWriter{},
				Commands: []*cli.Command{&cmd},
			}
			err := app.Run(t.Context(), []string{"otelc", "rules", "lint", "--format", format, rulePath})
			require.ErrorContains(t, err, "write boom")
		}

		if runtime.GOOS != "windows" && os.Geteuid() != 0 {
			require.NoError(t, os.Chmod(rulePath, 0o000))
			t.Cleanup(func() { _ = os.Chmod(rulePath, 0o600) })
			_, err := runRulesCLI(t, "lint", rulePath)
			require.ErrorContains(t, err, "reading")
		}
	})
}
