// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package workflows_test

import (
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupGoCachePolicy(t *testing.T) {
	type workflowJob struct {
		workflow string
		job      string
	}
	// actionlint stores job IDs in lowercase.
	allowDefaultCache := map[workflowJob]bool{
		{"benchmark.yaml", "overhead-threshold"}:                true,
		{"check-consistency.yaml", "check-golden-files"}:        true,
		{"check-consistency.yaml", "check-mod-tidy"}:            true,
		{"codeql.yml", "codeql-build"}:                          true,
		{"govulncheck.yaml", "govulncheck"}:                     true,
		{"lint-golang.yaml", "golangci-lint"}:                   true,
		{"test-integration.yaml", "test-integration-coverage"}:  true,
		{"test-integration.yaml", "test-integration"}:           true,
		{"test-unit.yaml", "test-unit-coverage"}:                true,
		{"test-unit.yaml", "test-unit"}:                         true,
		{"update-configuration-catalog.yaml", "propose-update"}: true,
	}
	checkedDisabledJobs := map[workflowJob]bool{
		{"benchmark.yaml", "codspeed"}:                       false,
		{"check-consistency.yaml", "check-test-file-naming"}: false,
		{"check-conventional-commit.yml", "update-labels"}:   false,
		{"check-makefile.yaml", "checkmake"}:                 false,
	}

	root := "../../.github/workflows"
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || (filepath.Ext(path) != ".yaml" && filepath.Ext(path) != ".yml") {
			return nil
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		t.Run(name, func(t *testing.T) {
			workflow := loadWorkflow(t, name)
			for jobID, job := range workflow.Jobs {
				if job == nil {
					t.Errorf("%s: job is nil", jobID)
					continue
				}
				key := workflowJob{filepath.ToSlash(name), jobID}
				for _, step := range job.Steps {
					action, ok := usesOf(step)
					if !ok || action.Uses == nil || !strings.HasPrefix(action.Uses.Value, "actions/setup-go@") {
						continue
					}
					if allowDefaultCache[key] {
						continue
					}
					if _, required := checkedDisabledJobs[key]; required {
						checkedDisabledJobs[key] = true
					}
					if cache, ok := input(action, "cache"); !ok || cache != "false" {
						t.Errorf("%s: actions/setup-go must set cache: false", jobID)
					}
					if _, exists := action.Inputs["cache-dependency-path"]; exists {
						t.Errorf("%s: actions/setup-go must not set cache-dependency-path", jobID)
					}
				}
			}
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for key, checked := range checkedDisabledJobs {
		if !checked {
			t.Errorf("%s/%s: required job is missing or has no actions/setup-go step", key.workflow, key.job)
		}
	}
}
