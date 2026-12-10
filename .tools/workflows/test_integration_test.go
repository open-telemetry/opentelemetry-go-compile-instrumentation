// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package workflows_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/rhysd/actionlint"
)

func TestIntegrationWorkflow(t *testing.T) {
	workflow := loadWorkflow(t, "test-integration.yaml")
	coverage := workflow.Jobs["test-integration-coverage"]
	if coverage == nil || coverage.Strategy == nil || coverage.Strategy.Matrix == nil {
		t.Fatal("missing coverage matrix")
	}
	shards := coverage.Strategy.Matrix.Rows["shard"]
	if shards == nil || len(shards.Values) != 3 {
		t.Fatal("coverage must have three shards")
	}
	for i, value := range shards.Values {
		if value.(*actionlint.RawYAMLString).Value != strconv.Itoa(i) {
			t.Fatalf("unexpected coverage shard %v", value)
		}
	}
	integration := workflow.Jobs["test-integration"]
	if integration == nil || integration.Strategy == nil || integration.Strategy.Matrix == nil || integration.Strategy.Matrix.Include == nil {
		t.Fatal("missing integration matrix")
	}
	want := map[string]int{"ubuntu-latest": 3, "ubuntu-22.04-arm": 3, "macos-latest": 2, "windows-latest": 3}
	seen := map[string]map[int]bool{}
	for _, combination := range integration.Strategy.Matrix.Include.Combinations {
		value := func(key string) string {
			t.Helper()
			assignment := combination.Assigns[key]
			if assignment == nil {
				t.Fatalf("missing matrix key %s", key)
			}
			return assignment.Value.(*actionlint.RawYAMLString).Value
		}
		platform := value("os")
		total, err := strconv.Atoi(value("shard_total"))
		if err != nil || total != want[platform] || total == 0 {
			t.Fatalf("invalid shard total for %s: %d", platform, total)
		}
		index, err := strconv.Atoi(value("shard"))
		if seen[platform] == nil {
			seen[platform] = map[int]bool{}
		}
		if err != nil || index < 0 || index >= total || seen[platform][index] {
			t.Fatalf("invalid or duplicate shard for %s: %d", platform, index)
		}
		seen[platform][index] = true
	}
	for platform, total := range want {
		if len(seen[platform]) != total {
			t.Errorf("%s: got %d shards, want %d", platform, len(seen[platform]), total)
		}
	}

	for _, jobID := range []string{"test-integration-coverage", "test-integration"} {
		found := false
		for _, step := range workflow.Jobs[jobID].Steps {
			if run, ok := runOf(step); ok && strings.Contains(run.Run.Value, ".github/scripts/select-integration-shard.sh") {
				found = true
				if !strings.Contains(run.Run.Value, `INTEGRATION_TEST_RUN="$run" make test-integration`) {
					t.Errorf("%s must pass its selection to make", jobID)
				}
			}
		}
		if !found {
			t.Errorf("%s must use the shared selector", jobID)
		}
	}
	assertActionInputs(t, coverage, "actions/upload-artifact@", map[string]string{
		"name": "coverage-integration-shard-${{ matrix.shard }}", "path": "coverage-integration.txt",
		"retention-days": "1", "if-no-files-found": "error",
	})
	merge := workflow.Jobs["test-integration-coverage-merge"]
	if merge == nil || merge.If == nil || merge.If.Value != "needs.changes.outputs.code == 'true'" {
		t.Fatal("missing conditional coverage merge job")
	}
	assertActionInputs(t, merge, "actions/download-artifact@", map[string]string{
		"pattern": "coverage-integration-shard-*", "path": "coverage-shards", "merge-multiple": "false",
	})
	assertActionInputs(t, merge, "codecov/codecov-action@", map[string]string{
		"files": "coverage-integration.txt", "disable_search": "true", "fail_ci_if_error": "true",
	})
	for _, jobID := range []string{"test-integration-coverage", "test-integration-coverage-merge", "test-integration"} {
		found := false
		for _, need := range workflow.Jobs["done"].Needs {
			found = found || need.Value == jobID
		}
		if !found {
			t.Errorf("done must need %s", jobID)
		}
	}
}

func assertActionInputs(t *testing.T, job *actionlint.Job, prefix string, want map[string]string) {
	t.Helper()
	for _, step := range job.Steps {
		if action, ok := usesOf(step); ok && strings.HasPrefix(action.Uses.Value, prefix) {
			for key, value := range want {
				if got, ok := input(action, key); !ok || got != value {
					t.Errorf("%s input %s = %q, want %q", prefix, key, got, value)
				}
			}
			return
		}
	}
	t.Fatalf("missing action %s", prefix)
}

func TestIntegrationCoverageMerge(t *testing.T) {
	step := findStep(t, "test-integration.yaml", "test-integration-coverage-merge", "Merge coverage integration reports")
	run, ok := runOf(step)
	if !ok {
		t.Fatal("missing merge script")
	}
	for _, count := range []int{2, 3, 4} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			dir := t.TempDir()
			for i := range count {
				path := filepath.Join(dir, "coverage-shards", fmt.Sprintf("coverage-integration-shard-%d", i))
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "coverage-integration.txt"), []byte(fmt.Sprintf("mode: atomic\nfile%d.go:1.1,2.1 1 1\n", i)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), "bash", "-c", run.Run.Value)
			cmd.Dir = dir
			output, err := cmd.CombinedOutput()
			if count != 3 {
				if err == nil {
					t.Fatal("merge must reject missing or extra reports")
				}
				if !strings.Contains(string(output), fmt.Sprintf("expected 3 coverage shard reports, found %d:", count)) {
					t.Fatalf("missing report count diagnostic: %s", output)
				}
				return
			}
			if err != nil {
				t.Fatalf("merge: %v\n%s", err, output)
			}
			data, err := os.ReadFile(filepath.Join(dir, "coverage-integration.txt"))
			if err != nil {
				t.Fatal(err)
			}
			want := "mode: atomic\nfile0.go:1.1,2.1 1 1\nfile1.go:1.1,2.1 1 1\nfile2.go:1.1,2.1 1 1\n"
			if string(data) != want {
				t.Fatalf("merged report = %q, want %q", data, want)
			}
		})
	}
	t.Run("mode-only", func(t *testing.T) {
		dir := t.TempDir()
		for i := range 3 {
			path := filepath.Join(dir, "coverage-shards", fmt.Sprintf("coverage-integration-shard-%d", i))
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(path, "coverage-integration.txt"), []byte("mode: atomic\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.CommandContext(t.Context(), "bash", "-c", run.Run.Value)
		cmd.Dir = dir
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("merge mode-only: %v\n%s", err, output)
		}
		data, err := os.ReadFile(filepath.Join(dir, "coverage-integration.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "mode: atomic\n" {
			t.Fatalf("merged mode-only report = %q, want %q", data, "mode: atomic\n")
		}
	})
}

func TestIntegrationDone(t *testing.T) {
	step := findStep(t, "test-integration.yaml", "done", "Check result")
	run, ok := runOf(step)
	if !ok {
		t.Fatal("missing result check script")
	}
	seen := map[[3]string]bool{}
	for _, event := range []string{"pull_request", "push", "schedule", "workflow_dispatch"} {
		for _, changed := range []string{"", "false", "true"} {
			for _, failed := range []string{"", "changes", "test-integration-coverage", "test-integration-coverage-merge", "test-integration"} {
				for _, failure := range []string{"failure", "cancelled", "skipped"} {
					code := changed
					if event == "schedule" || event == "workflow_dispatch" {
						// The changes job forces true when it skips its filter steps.
						code = "true"
					}
					effectiveFailure := failure
					if failed == "" {
						effectiveFailure = ""
					}
					combination := [3]string{code, failed, effectiveFailure}
					if seen[combination] {
						continue
					}
					seen[combination] = true
					script := run.Run.Value
					for _, job := range []string{"changes", "test-integration-coverage", "test-integration-coverage-merge", "test-integration"} {
						result := "success"
						if job == failed {
							result = failure
						}
						script = strings.ReplaceAll(script, "${{ needs."+job+".result }}", result)
					}
					cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
					cmd.Env = append(os.Environ(), "NEEDS_CHANGES_OUTPUTS_CODE="+code)
					output, err := cmd.CombinedOutput()
					wantSuccess := (code == "true" && failed == "") || (code == "false" && failed != "changes")
					if (err == nil) != wantSuccess {
						t.Errorf("event=%s code=%s failed=%s result=%s: %v\n%s", event, code, failed, failure, err, output)
					}
				}
			}
		}
	}
	if len(seen) != 39 {
		t.Errorf("executed %d distinct result combinations, want 39", len(seen))
	}
}

func selectIntegrationShard(t *testing.T, names []string, index, total int, weights ...string) string {
	t.Helper()
	args := append([]string{strconv.Itoa(index), strconv.Itoa(total)}, weights...)
	cmd := exec.CommandContext(t.Context(), "../../.github/scripts/select-integration-shard.sh", args...)
	cmd.Stdin = strings.NewReader(strings.Join(names, "\n"))
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("selector: %v\n%s", err, output)
	}
	return strings.TrimSpace(string(output))
}

func TestSelectIntegrationShard(t *testing.T) {
	data, err := os.ReadFile("../../.github/scripts/integration-shard-weights.txt")
	if err != nil {
		t.Fatal(err)
	}
	weights := map[string]int{}
	var names []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("invalid weight: %q", line)
		}
		weight, err := strconv.Atoi(fields[1])
		if err != nil || weight <= 0 {
			t.Fatalf("invalid weight: %q", line)
		}
		weights[fields[0]] = weight
		names = append(names, fields[0])
	}
	if len(names) == 0 || len(weights) != len(names) {
		t.Fatalf("want nonempty, distinct measured tests, got %d names and %d weights", len(names), len(weights))
	}
	for _, total := range []int{2, 3} {
		for _, newTests := range []bool{false, true} {
			list := slices.Clone(names)
			if newTests {
				list = append(list, "TestNewIntegration", "TestAnotherNewIntegration")
			}
			seen := map[string]int{}
			loads := make([]int, total)
			for index := range total {
				run := selectIntegrationShard(t, list, index, total)
				reversed := slices.Clone(list)
				slices.Reverse(reversed)
				if got := selectIntegrationShard(t, reversed, index, total); got != run {
					t.Fatalf("selector depends on input order: %s != %s", got, run)
				}
				pattern, err := regexp.Compile(run)
				if err != nil || !strings.HasPrefix(run, "^(") || !strings.HasSuffix(run, ")$") {
					t.Fatalf("invalid shard regex: %q (%v)", run, err)
				}
				selected := strings.Split(strings.TrimSuffix(strings.TrimPrefix(run, "^("), ")$"), "|")
				if !slices.IsSorted(selected) {
					t.Fatalf("unsorted shard: %s", run)
				}
				for _, name := range list {
					if pattern.MatchString(name) {
						seen[name]++
						weight, ok := weights[name]
						if !ok {
							weight = 10
						}
						loads[index] += weight
					}
				}
			}
			for _, name := range list {
				if seen[name] != 1 {
					t.Errorf("%d shards: %s assigned %d times", total, name, seen[name])
				}
			}
			ratio := float64(slices.Max(loads)) / float64(slices.Min(loads))
			t.Logf("shards=%d new=%t loads=%v max/min=%.4f", total, newTests, loads, ratio)
			if ratio > 1.10 {
				t.Errorf("unbalanced loads: %v", loads)
			}
		}
		for index := range total {
			if got := selectIntegrationShard(t, nil, index, total); got != "^$" {
				t.Errorf("empty selection = %q", got)
			}
		}
	}
}

func TestSelectIntegrationShardTiesAndDefaults(t *testing.T) {
	weights := filepath.Join(t.TempDir(), "weights.txt")
	if err := os.WriteFile(weights, []byte("TestA 10\nTestB 10\nTestHeavy 20\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	names := []string{"TestNew", "TestB", "TestHeavy", "TestA"}
	for index, want := range []string{"^(TestHeavy|TestNew)$", "^(TestA|TestB)$"} {
		if got := selectIntegrationShard(t, names, index, 2, weights); got != want {
			t.Errorf("shard %d = %s, want %s", index, got, want)
		}
	}
	for _, args := range [][]string{nil, {"0", "0"}, {"2", "2"}, {"-1", "2"}, {"a", "2"}, {"08", "3"}, {"010", "9"}} {
		cmd := exec.CommandContext(t.Context(), "../../.github/scripts/select-integration-shard.sh", args...)
		if err := cmd.Run(); err == nil {
			t.Errorf("invalid arguments accepted: %v", args)
		}
	}
}
