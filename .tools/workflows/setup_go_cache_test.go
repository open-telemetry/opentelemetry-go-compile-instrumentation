// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package workflows_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rhysd/actionlint"
)

type workflowJob struct {
	workflow string
	job      string
}

func setupGoAction(step *actionlint.Step) (*actionlint.ExecAction, bool) {
	action, ok := usesOf(step)
	if !ok || action.Uses == nil || !strings.HasPrefix(action.Uses.Value, "actions/setup-go@") {
		return nil, false
	}
	return action, true
}

func isWorkflowFile(entry os.DirEntry) bool {
	if entry.IsDir() {
		return false
	}
	ext := filepath.Ext(entry.Name())
	return ext == ".yaml" || ext == ".yml"
}

func checkJobSetupGoCache(
	t *testing.T,
	workflowName, jobID string,
	job *actionlint.Job,
	allowDefaultCache, seenAllowed, checkedDisabledJobs map[workflowJob]bool,
) {
	t.Helper()
	if job == nil {
		t.Errorf("%s: job is nil", jobID)
		return
	}
	key := workflowJob{workflowName, jobID}
	for _, step := range job.Steps {
		action, ok := setupGoAction(step)
		if !ok {
			continue
		}
		if allowDefaultCache[key] {
			seenAllowed[key] = true
			continue
		}
		if _, required := checkedDisabledJobs[key]; required {
			checkedDisabledJobs[key] = true
		}
		if cache, ok := input(action, "cache"); !ok || cache != "false" {
			t.Errorf("%s: actions/setup-go must set cache: false (or add the job to allowDefaultCache in setup_go_cache_test.go)", jobID)
		}
		if _, exists := action.Inputs["cache-dependency-path"]; exists {
			t.Errorf("%s: actions/setup-go must not set cache-dependency-path", jobID)
		}
	}
}

func TestSetupGoCachePolicy(t *testing.T) {
	// actionlint stores job IDs in lowercase.
	allowDefaultCache := map[workflowJob]bool{
		{"benchmark.yaml", "overhead-threshold"}:                true,
		{"check-consistency.yaml", "check-golden-files"}:        true,
		{"check-consistency.yaml", "check-mod-tidy"}:            true,
		{"codeql.yml", "codeql-build"}:                          true,
		{"govulncheck.yaml", "govulncheck"}:                     true,
		{"lint-golang.yaml", "golangci-lint"}:                   true,
		{"test-integration.yaml", "test-integration"}:           true,
		{"test-unit.yaml", "test-unit-coverage"}:                true,
		{"test-unit.yaml", "test-unit"}:                         true,
		{"update-configuration-catalog.yaml", "propose-update"}: true,
	}
	checkedDisabledJobs := map[workflowJob]bool{
		{"benchmark.yaml", "codspeed"}:                       false,
		{"check-consistency.yaml", "check-test-file-naming"}: false,
		{"check-conventional-commit.yml", "update-labels"}:   false,
		{"check-github-tools.yaml", "test"}:                  false,
		{"check-makefile.yaml", "checkmake"}:                 false,
		{"check-yaml-format.yaml", "yaml-format"}:            false,
		{"lint-actionlint.yaml", "actionlint"}:               false,
		{"release-prepare.yml", "prepare"}:                   false,
		{"release.yml", "release"}:                           false,
	}

	entries, err := os.ReadDir(workflowsDir)
	if err != nil {
		t.Fatal(err)
	}

	ran := map[string]bool{}
	seenAllowed := map[workflowJob]bool{}
	totalWorkflows := 0

	for _, entry := range entries {
		if !isWorkflowFile(entry) {
			continue
		}
		name := entry.Name()
		totalWorkflows++
		t.Run(name, func(t *testing.T) {
			ran[name] = true
			workflow := loadWorkflow(t, name)
			for jobID, job := range workflow.Jobs {
				checkJobSetupGoCache(t, name, jobID, job, allowDefaultCache, seenAllowed, checkedDisabledJobs)
			}
		})
	}

	fullRun := len(ran) == totalWorkflows
	for key, checked := range checkedDisabledJobs {
		if (fullRun || ran[key.workflow]) && !checked {
			t.Errorf("%s/%s: required job is missing or has no actions/setup-go step", key.workflow, key.job)
		}
	}
	for key := range allowDefaultCache {
		if (fullRun || ran[key.workflow]) && !seenAllowed[key] {
			t.Errorf("%s/%s: stale allowDefaultCache entry", key.workflow, key.job)
		}
	}
}
