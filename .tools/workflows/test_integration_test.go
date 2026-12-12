// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package workflows_test

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/rhysd/actionlint"
)

func TestIntegrationCoverageJobAbsent(t *testing.T) {
	workflow := loadWorkflow(t, "test-integration.yaml")
	if _, ok := workflow.Jobs["test-integration-coverage"]; ok {
		t.Fatal("integration coverage job must not run an empty coverage suite")
	}
}

func TestIntegrationShardMatrix(t *testing.T) {
	workflow := loadWorkflow(t, "test-integration.yaml")
	job := workflow.Jobs["test-integration"]
	if job == nil || job.Strategy == nil || job.Strategy.Matrix == nil {
		t.Fatal("missing integration shard matrix")
	}
	matrix := job.Strategy.Matrix
	shards := matrix.Rows["shard"]
	if shards == nil || len(shards.Values) != 3 {
		t.Fatal("integration matrix must have shards 0, 1, 2")
	}
	for i, value := range shards.Values {
		if !value.Equals(&actionlint.RawYAMLString{Value: fmt.Sprint(i)}) {
			t.Errorf("shard %d = %s", i, value)
		}
	}
	if matrix.Exclude == nil || len(matrix.Exclude.Combinations) != 1 {
		t.Fatal("integration matrix must exclude only macOS shard 2")
	}
	excluded := matrix.Exclude.Combinations[0].Assigns
	want := map[string]actionlint.RawYAMLValue{
		"platform": &actionlint.RawYAMLObject{Props: map[string]actionlint.RawYAMLValue{
			"os": &actionlint.RawYAMLString{Value: "macos-latest"},
		}},
		"shard": &actionlint.RawYAMLString{Value: "2"},
	}
	if len(excluded) != len(want) {
		t.Fatal("integration matrix exclusion must contain platform and shard")
	}
	for key, value := range want {
		if got := excluded[key]; got == nil || !got.Value.Equals(value) {
			t.Errorf("excluded %s must be %s", key, value)
		}
	}
	step := findStep(t, "test-integration.yaml", "test-integration", "Build and test")
	if step.Env == nil {
		t.Fatal("missing shard environment")
	}
	total := step.Env.Vars["shard_total"]
	if total == nil || total.Value.Value != "${{ matrix.platform.os == 'macos-latest' && 2 || 3 }}" {
		t.Fatal("SHARD_TOTAL must be 2 for macOS and 3 for other platforms")
	}
}

func TestIntegrationDoneGate(t *testing.T) {
	workflow := loadWorkflow(t, "test-integration.yaml")
	job := workflow.Jobs["done"]
	if job == nil {
		t.Fatal("missing done job")
	}
	var needs []string
	for _, need := range job.Needs {
		needs = append(needs, need.Value)
	}
	if !slices.Equal(needs, []string{"changes", "test-integration"}) {
		t.Fatalf("done needs = %v, want [changes test-integration]", needs)
	}
	if job.If == nil || job.If.Value != "always()" {
		t.Fatal("done job must always run")
	}
	step := findStep(t, "test-integration.yaml", "done", "Check result")
	run, ok := runOf(step)
	if !ok {
		t.Fatal("Check result must be a run step")
	}
	if step.Env == nil || step.Env.Vars["needs_changes_outputs_code"] == nil ||
		step.Env.Vars["needs_changes_outputs_code"].Value.Value != "${{ needs.changes.outputs.code }}" {
		t.Fatal("Check result must pass changes.outputs.code through the environment")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	cases := []struct {
		name        string
		changes     string
		code        string
		integration string
		wantSuccess bool
	}{
		{name: "changes-failure", changes: "failure", code: "true", integration: "skipped", wantSuccess: false},
		{name: "changes-skipped", changes: "skipped", code: "false", integration: "skipped", wantSuccess: false},
		{name: "no-code-changes", changes: "success", code: "false", integration: "skipped", wantSuccess: true},
		{name: "empty-code-output", changes: "success", code: "", integration: "success", wantSuccess: false},
		{name: "code-integration-success", changes: "success", code: "true", integration: "success", wantSuccess: true},
		{name: "code-integration-failure", changes: "success", code: "true", integration: "failure", wantSuccess: false},
		{name: "code-integration-cancelled", changes: "success", code: "true", integration: "cancelled", wantSuccess: false},
		{name: "code-integration-skipped", changes: "success", code: "true", integration: "skipped", wantSuccess: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := strings.NewReplacer(
				"${{ needs.changes.result }}", tc.changes,
				"${{ needs.test-integration.result }}", tc.integration,
			).Replace(run.Run.Value)
			cmd := exec.CommandContext(t.Context(), bash, "--noprofile", "--norc", "-c", script)
			cmd.Env = append(os.Environ(), "NEEDS_CHANGES_OUTPUTS_CODE="+tc.code)
			output, runErr := cmd.CombinedOutput()
			if (runErr == nil) != tc.wantSuccess {
				t.Fatalf("changes=%s code=%s integration=%s: err=%v, want success=%v\n%s", tc.changes, tc.code, tc.integration, runErr, tc.wantSuccess, output)
			}
		})
	}
}
