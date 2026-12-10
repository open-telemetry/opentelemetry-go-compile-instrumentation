// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package workflows_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

func TestGoCacheWorkflowCallers(t *testing.T) {
	for name, jobs := range map[string][]string{
		"test-integration.yaml": {"test-integration", "test-integration-coverage"},
		"test-unit.yaml":        {"test-unit", "test-unit-coverage"},
	} {
		t.Run(name, func(t *testing.T) {
			workflow := loadWorkflow(t, name)
			for _, job := range jobs {
				assertActionInputs(t, workflow.Jobs[job], "./.github/actions/setup-go-cache", nil)
			}
			saves := 0
			for jobID, job := range workflow.Jobs {
				for _, step := range job.Steps {
					action, ok := usesOf(step)
					if !ok {
						continue
					}
					if strings.HasPrefix(action.Uses.Value, "actions/setup-go@") {
						t.Errorf("%s/%s must use the shared cache action", name, jobID)
					}
					if !strings.HasPrefix(action.Uses.Value, "actions/cache/save@") {
						continue
					}
					saves++
					if name != "test-integration.yaml" || jobID != "test-integration" {
						t.Fatal("only integration shards may save seeds")
					}
					want := "github.ref == 'refs/heads/main' && matrix.shard == 0 && steps.go-cache.outputs.cache-hit != 'true' && (github.event_name == 'schedule' || github.event_name == 'workflow_dispatch' || github.event_name == 'push')"
					if step.If == nil || strings.Join(strings.Fields(step.If.Value), " ") != want {
						t.Fatal("seed save must require main, shard zero, a cache miss, and a trusted event")
					}
					if job.Steps[len(job.Steps)-1] != step || step.Name.Value != "Save Go cache seed" {
						t.Fatal("save must follow successful tests")
					}
					assertActionInputs(t, job, "actions/cache/save@", map[string]string{
						"path": "${{ steps.go-cache.outputs.cache-paths }}", "key": "${{ steps.go-cache.outputs.cache-key }}",
					})
				}
			}
			wantSaves := 0
			if name == "test-integration.yaml" {
				wantSaves = 1
			}
			if saves != wantSaves {
				t.Errorf("%s: got %d saves, want %d", name, saves, wantSaves)
			}
			data, err := os.ReadFile(filepath.Join("../../.github/workflows", name))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "- '.github/actions/setup-go-cache/**'") {
				t.Errorf("%s must detect cache action changes", name)
			}
		})
	}
}

func TestCoreCheckGoCacheConsumers(t *testing.T) {
	for name, jobs := range map[string][]string{
		"check-consistency.yaml": {"check-golden-files", "check-test-file-naming", "check-mod-tidy"},
		"codeql.yml":             {"CodeQL-Build"},
		"govulncheck.yaml":       {"govulncheck"},
		"lint-golang.yaml":       {"golangci-lint"},
	} {
		t.Run(name, func(t *testing.T) {
			workflow := loadWorkflow(t, name)
			for _, jobID := range jobs {
				job := workflow.Jobs[strings.ToLower(jobID)]
				if job == nil {
					t.Fatalf("missing job %s", jobID)
				}
				want := map[string]string{}
				if name == "govulncheck.yaml" {
					want["go-version"] = "stable"
				}
				assertActionInputs(t, job, "./.github/actions/setup-go-cache", want)
				checkedOut := false
				for _, step := range job.Steps {
					action, ok := usesOf(step)
					if !ok {
						continue
					}
					if strings.HasPrefix(action.Uses.Value, "actions/checkout@") {
						checkedOut = true
					}
					if action.Uses.Value == "./.github/actions/setup-go-cache" && !checkedOut {
						t.Errorf("%s must check out before the local cache action", jobID)
					}
				}
			}
			for jobID, job := range workflow.Jobs {
				for _, step := range job.Steps {
					if action, ok := usesOf(step); ok && (strings.HasPrefix(action.Uses.Value, "actions/cache/save@") || strings.HasPrefix(action.Uses.Value, "actions/setup-go@")) {
						t.Errorf("%s must use restore-only shared Go setup", jobID)
					}
				}
			}
			if name != "codeql.yml" {
				data, err := os.ReadFile(filepath.Join("../../.github/workflows", name))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(data), "- '.github/actions/setup-go-cache/**'") {
					t.Fatal("workflow must detect cache action changes")
				}
			}
		})
	}
}

func TestTinyToolsDisableGoCache(t *testing.T) {
	for name, jobID := range map[string]string{
		"check-makefile.yaml":           "checkmake",
		"check-conventional-commit.yml": "update-labels",
	} {
		t.Run(name, func(t *testing.T) {
			workflow := loadWorkflow(t, name)
			job := workflow.Jobs[jobID]
			assertActionInputs(t, job, "actions/setup-go@", map[string]string{
				"go-version-file": "go.mod", "cache": "false",
			})
			for _, step := range job.Steps {
				if action, ok := usesOf(step); ok {
					if action.Uses.Value == "./.github/actions/setup-go-cache" {
						t.Fatal("tiny tools must not use the local cache action")
					}
					if strings.HasPrefix(action.Uses.Value, "actions/setup-go@") {
						if _, ok := input(action, "cache-dependency-path"); ok {
							t.Fatal("disabled cache must not set cache-dependency-path")
						}
					}
				}
			}
		})
	}
}

type setupGoCacheAction struct {
	Inputs  map[string]struct{ Default string }
	Outputs map[string]struct{ Value string }
	Runs    struct {
		Using string
		Steps []struct {
			Name, ID, Uses, Run, Shell, If string
			With, Env                      map[string]string
		}
	}
}

func loadSetupGoCacheAction(t *testing.T) setupGoCacheAction {
	t.Helper()
	data, err := os.ReadFile("../../.github/actions/setup-go-cache/action.yml")
	if err != nil {
		t.Fatal(err)
	}
	var action setupGoCacheAction
	if err := yaml.Unmarshal(data, &action); err != nil {
		t.Fatal(err)
	}
	return action
}

func TestSetupGoCacheActionStructure(t *testing.T) {
	action := loadSetupGoCacheAction(t)
	if action.Runs.Using != "composite" || action.Inputs["go-version-file"].Default != "go.mod" {
		t.Fatal("missing composite action or Go version default")
	}
	for key, want := range map[string]string{
		"cache-hit":   "${{ steps.restore.outputs.cache-hit }}",
		"cache-key":   "${{ steps.meta.outputs.key }}",
		"cache-paths": "${{ steps.meta.outputs.paths }}",
	} {
		if action.Outputs[key].Value != want {
			t.Errorf("output %s = %q, want %q", key, action.Outputs[key].Value, want)
		}
	}
	if input, ok := action.Inputs["go-version"]; !ok || input.Default != "" {
		t.Fatal("Go version override must default to empty")
	}
	if len(action.Runs.Steps) != 5 {
		t.Fatal("expected setup-go, metadata, restore, report, and test cache cleanup")
	}
	setup, meta, restore, report, clean := action.Runs.Steps[0], action.Runs.Steps[1], action.Runs.Steps[2], action.Runs.Steps[3], action.Runs.Steps[4]
	for _, step := range action.Runs.Steps {
		if step.Name == "Configure Windows cache paths" {
			t.Fatal("Windows must use the default Go cache paths")
		}
		for _, forbidden := range []string{"GITHUB_ENV", "go env -w"} {
			if strings.Contains(step.Run, forbidden) {
				t.Errorf("action must not use %s", forbidden)
			}
		}
	}
	if !strings.HasPrefix(setup.Uses, "actions/setup-go@") || setup.With["cache"] != "false" || setup.With["go-version"] != "${{ inputs.go-version }}" || setup.With["go-version-file"] != "${{ inputs.go-version == '' && inputs.go-version-file || '' }}" {
		t.Fatal("setup-go must disable its cache and prefer the explicit Go version")
	}
	if restore.ID != "restore" || !strings.HasPrefix(restore.Uses, "actions/cache/restore@") || restore.With["path"] != "${{ steps.meta.outputs.paths }}" || restore.With["key"] != "${{ steps.meta.outputs.key }}" {
		t.Fatal("restore must use the cache action and computed metadata")
	}
	if restore.With["restore-keys"] != "${{ steps.meta.outputs.exact-prefix }}-\ngo-cache-v1-${{ runner.os }}-${{ runner.arch }}-${{ steps.meta.outputs.go-version }}-${{ steps.meta.outputs.policy }}-\n" {
		t.Fatal("restore must prefer the dependency hash, then the version and policy")
	}
	if report.Shell != "bash" {
		t.Fatal("cache restore report must use bash")
	}
	for key, want := range map[string]string{
		"POLICY":      "${{ steps.meta.outputs.policy }}",
		"GO_VERSION":  "${{ steps.meta.outputs.go-version }}",
		"CACHE_HIT":   "${{ steps.restore.outputs.cache-hit }}",
		"MATCHED_KEY": "${{ steps.restore.outputs.cache-matched-key }}",
	} {
		if report.Env[key] != want {
			t.Errorf("report environment %s = %q, want %q", key, report.Env[key], want)
		}
	}
	cmd := exec.CommandContext(t.Context(), "bash", "-c", report.Run)
	cmd.Env = append(os.Environ(), "POLICY=mod-only", "GO_VERSION=go1.26.0", "CACHE_HIT=false", "MATCHED_KEY=seed-key")
	if output, err := cmd.CombinedOutput(); err != nil || string(output) != "go-cache: policy=mod-only go=go1.26.0 hit=false matched_key=seed-key\n" {
		t.Fatalf("cache restore report: %v, output %q", err, output)
	}
	if clean.If != "runner.os != 'Windows'" || clean.Shell != "bash" || strings.TrimSpace(clean.Run) != "go clean -testcache" {
		t.Fatal("non-Windows jobs must clear restored test results")
	}
	if meta.ID != "meta" || meta.Shell != "bash" {
		t.Fatal("missing bash metadata step")
	}
}

func TestSetupGoCacheActionMetadata(t *testing.T) {
	action := loadSetupGoCacheAction(t)
	if len(action.Runs.Steps) != 5 {
		t.Fatal("expected setup-go, metadata, restore, report, and test cache cleanup")
	}
	meta, restore := action.Runs.Steps[1], action.Runs.Steps[2]
	for _, platform := range []string{"Linux", "macOS", "Windows"} {
		t.Run(platform, func(t *testing.T) {
			dir := t.TempDir()
			stub := "#!/bin/sh\ncase $2 in\nGOVERSION) echo go1.26.0;;\nGOCACHE) echo /cache/build;;\nGOMODCACHE) echo /cache/mod;;\n*) exit 1;;\nesac\n"
			if err := os.WriteFile(filepath.Join(dir, "go"), []byte(stub), 0o700); err != nil {
				t.Fatal(err)
			}
			outputPath := filepath.Join(dir, "output")
			script := strings.NewReplacer("${{ runner.os }}", platform, "${{ runner.arch }}", "ARM64", "${{ hashFiles('**/go.mod', '**/go.sum') }}", "hash123").Replace(meta.Run)
			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "GITHUB_OUTPUT="+outputPath)
			currentWeek := func() string {
				t.Helper()
				week, err := exec.CommandContext(t.Context(), "date", "-u", "+%G-W%V").Output()
				if err != nil {
					t.Fatal(err)
				}
				return strings.TrimSpace(string(week))
			}
			weekBefore := currentWeek()
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("metadata: %v\n%s", err, output)
			}
			weekAfter := currentWeek()
			output, err := os.ReadFile(outputPath)
			if err != nil {
				t.Fatal(err)
			}
			policy, paths := "full", "/cache/mod\n/cache/build"
			if platform == "Windows" {
				policy, paths = "mod-only", "/cache/mod"
			}
			prefix := fmt.Sprintf("go-cache-v1-%s-ARM64-go1.26.0-%s-hash123", platform, policy)
			if !strings.Contains(string(output), "key="+prefix+"-"+weekBefore+"\n") && !strings.Contains(string(output), "key="+prefix+"-"+weekAfter+"\n") {
				t.Errorf("metadata key must use ISO week %s or %s: %s", weekBefore, weekAfter, output)
			}
			for _, part := range []string{"exact-prefix=" + prefix + "\n", "go-version=go1.26.0\n", "policy=" + policy + "\n", "paths<<EOF\n" + paths + "\nEOF\n"} {
				if !strings.Contains(string(output), part) {
					t.Errorf("metadata missing %q in %s", part, output)
				}
			}
			restoreKeys := strings.NewReplacer(
				"${{ steps.meta.outputs.exact-prefix }}", prefix,
				"${{ runner.os }}", platform,
				"${{ runner.arch }}", "ARM64",
				"${{ steps.meta.outputs.go-version }}", "go1.26.0",
				"${{ steps.meta.outputs.policy }}", policy,
			).Replace(restore.With["restore-keys"])
			wantRestoreKeys := prefix + "-\n" + fmt.Sprintf("go-cache-v1-%s-ARM64-go1.26.0-%s-\n", platform, policy)
			if restoreKeys != wantRestoreKeys {
				t.Errorf("restore keys = %q, want %q", restoreKeys, wantRestoreKeys)
			}
		})
	}
}

func TestIntegrationSeedEvents(t *testing.T) {
	workflow := loadWorkflow(t, "test-integration.yaml")
	changes := workflow.Jobs["changes"]
	wantOutput := "${{ (github.event_name == 'schedule' || github.event_name == 'workflow_dispatch') && 'true' || steps.filter.outputs.code }}"
	if changes.If != nil || changes.Outputs["code"].Value.Value != wantOutput {
		t.Fatal("changes must succeed and force full tests on schedule and dispatch")
	}
	for _, step := range changes.Steps {
		if step.If == nil || step.If.Value != "github.event_name != 'schedule' && github.event_name != 'workflow_dispatch'" {
			t.Fatal("change detection steps must skip scheduled and manual runs")
		}
	}
	for _, jobID := range []string{"test-integration", "test-integration-coverage", "test-integration-coverage-merge"} {
		if workflow.Jobs[jobID].If.Value != "needs.changes.outputs.code == 'true'" {
			t.Errorf("%s must honor the full-test override without bypassing cancellation", jobID)
		}
	}
	data, err := os.ReadFile("../../.github/workflows/test-integration.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var workflowYAML struct {
		On map[string]yaml.Node
	}
	if err := yaml.Unmarshal(data, &workflowYAML); err != nil {
		t.Fatal(err)
	}
	if _, ok := workflowYAML.On["workflow_dispatch"]; !ok {
		t.Fatal("missing manual trigger")
	}
	var schedules []struct{ Cron string }
	schedule := workflowYAML.On["schedule"]
	if err := schedule.Decode(&schedules); err != nil {
		t.Fatal(err)
	}
	if len(schedules) != 1 || schedules[0].Cron != "0 4 * * 1" {
		t.Fatal("seeds must refresh weekly on Monday at 04:00 UTC")
	}
}
