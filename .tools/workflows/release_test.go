// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package workflows_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rhysd/actionlint"
)

const workflowsDir = "../../.github/workflows"

// releaseWorkflows pairs each release workflow with the job that ships it.
var releaseWorkflows = map[string]string{
	"release.yml":         "release",
	"release-prepare.yml": "prepare",
}

func loadWorkflow(t *testing.T, name string) *actionlint.Workflow {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(workflowsDir, name))
	if err != nil {
		t.Fatal(err)
	}
	workflow, errs := actionlint.Parse(data)
	if len(errs) != 0 {
		t.Fatalf("parse %s: %v", name, errs)
	}
	return workflow
}

func runOf(step *actionlint.Step) (*actionlint.ExecRun, bool) {
	run, ok := step.Exec.(*actionlint.ExecRun)
	return run, ok
}

func usesOf(step *actionlint.Step) (*actionlint.ExecAction, bool) {
	action, ok := step.Exec.(*actionlint.ExecAction)
	return action, ok
}

func input(action *actionlint.ExecAction, key string) (string, bool) {
	value := action.Inputs[key]
	if value == nil || value.Value == nil {
		return "", false
	}
	return value.Value.Value, true
}

// findStep returns the step with the given name or id in the job of the named
// workflow. The name argument matches the step name first and the step id
// second, because some steps are looked up by name and others (such as
// app-token) by id.
func findStep(t *testing.T, workflowName, jobID, nameOrID string) *actionlint.Step {
	t.Helper()
	workflow := loadWorkflow(t, workflowName)
	job := workflow.Jobs[jobID]
	if job == nil {
		t.Fatalf("%s: missing job %s", workflowName, jobID)
	}
	for _, step := range job.Steps {
		if step.Name != nil && step.Name.Value == nameOrID {
			return step
		}
		if step.ID != nil && step.ID.Value == nameOrID {
			return step
		}
	}
	t.Fatalf("%s: missing step %q in job %s", workflowName, nameOrID, jobID)
	return nil
}

func findStepOptional(t *testing.T, workflowName, jobID, nameOrID string) *actionlint.Step {
	t.Helper()
	workflow := loadWorkflow(t, workflowName)
	job := workflow.Jobs[jobID]
	if job == nil {
		t.Fatalf("%s: missing job %s", workflowName, jobID)
	}
	for _, step := range job.Steps {
		if step.Name != nil && step.Name.Value == nameOrID {
			return step
		}
		if step.ID != nil && step.ID.Value == nameOrID {
			return step
		}
	}
	return nil
}

// TestAppTokenFailureSurfacesWarning pins the failure signal on the
// create-github-app-token step in release-prepare.yml, and ensures release.yml
// does not use an App token.
func TestAppTokenFailureSurfacesWarning(t *testing.T) {
	step := findStep(t, "release-prepare.yml", "prepare", "Warn on App token failure")
	if step.If == nil || step.If.Value != "steps.app-token.outcome == 'failure'" {
		t.Fatal("release-prepare.yml: warning step must gate on steps.app-token.outcome == 'failure'")
	}
	if findStepOptional(t, "release.yml", "release", "app-token") != nil {
		t.Fatal("release.yml: must use github.token instead of app-token")
	}
}

// TestReleasePreparePullRequestConfiguration pins the create-pull-request
// step: draft state, token fallback, file-based body, and release branch name.
func TestReleasePreparePullRequestConfiguration(t *testing.T) {
	step := findStep(t, "release-prepare.yml", "prepare", "Create Pull Request")
	uses, ok := usesOf(step)
	if !ok {
		t.Fatal("Create Pull Request is not an action step")
	}
	const wantAction = "peter-evans/create-pull-request@3ffccacd46053766916f087ce41d627c0b8cf2d1"
	if !strings.HasPrefix(uses.Uses.Value, wantAction) {
		t.Fatalf("Create Pull Request uses %q, want prefix %q", uses.Uses.Value, wantAction)
	}
	if got, ok := input(uses, "draft"); !ok || got != "true" {
		t.Fatalf("Create Pull Request draft input = %q (present=%v), want \"true\"", got, ok)
	}
	if got, ok := input(uses, "token"); !ok || got != "${{ steps.app-token.outputs.token || github.token }}" {
		t.Fatalf("Create Pull Request token input = %q (present=%v), want the App token with github.token fallback", got, ok)
	}
	if got, ok := input(uses, "body"); ok {
		t.Fatalf("Create Pull Request must use body-path, got inline body %q", got)
	}
	if got, ok := input(uses, "body-path"); !ok || got != "${{ steps.metadata.outputs.body_file }}" {
		t.Fatalf("Create Pull Request body-path input = %q (present=%v), want the metadata body file", got, ok)
	}
	if got, ok := input(uses, "branch"); !ok || got != "release/${{ inputs.version }}" {
		t.Fatalf("Create Pull Request branch input = %q (present=%v), want release/${{ inputs.version }}", got, ok)
	}
}

// TestReleasePrepareCommitIdentityComment pins the comment above Create Pull
// Request so it documents the actual peter-evans/create-pull-request defaults:
// workflow-triggering user as author and github-actions[bot] as committer.
func TestReleasePrepareCommitIdentityComment(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(workflowsDir, "release-prepare.yml"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	stepIdx := strings.Index(content, "- name: Create Pull Request")
	if stepIdx == -1 {
		t.Fatal("release-prepare.yml: missing Create Pull Request step")
	}
	// Check the comment block immediately preceding the step.
	before := content[:stepIdx]
	lines := strings.Split(strings.TrimRight(before, " \t\r\n"), "\n")
	var commentLines []string
	for i := len(lines) - 1; i >= 0; i-- {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "#") {
			commentLines = append([]string{strings.TrimSpace(strings.TrimPrefix(trimmed, "#"))}, commentLines...)
		} else {
			break
		}
	}
	comment := strings.Join(commentLines, " ")
	if comment == "" {
		t.Fatal("release-prepare.yml: expected a commit identity comment immediately before Create Pull Request")
	}
	if !strings.Contains(comment, "workflow-triggering user as author") {
		t.Errorf("Create Pull Request comment must document the workflow-triggering user as default author; got %q", comment)
	}
	if !strings.Contains(comment, "github-actions[bot] as committer") {
		t.Errorf("Create Pull Request comment must document github-actions[bot] as default committer; got %q", comment)
	}
}

// TestReleasePrepareMetadataAvoidsHeredoc pins the metadata step to file-based
// output. The pr_body<<EOF heredoc broke whenever a value could contain a
// literal EOF line.
func TestReleasePrepareMetadataAvoidsHeredoc(t *testing.T) {
	step := findStep(t, "release-prepare.yml", "prepare", "Prepare PR metadata")
	run, ok := runOf(step)
	if !ok {
		t.Fatal("Prepare PR metadata is not a run step")
	}
	if strings.Contains(run.Run.Value, "<<EOF") {
		t.Error("Prepare PR metadata must not write the PR body through a <<EOF heredoc")
	}
	if strings.Contains(run.Run.Value, "echo -e") {
		t.Error("Prepare PR metadata must not interpret escapes with echo -e")
	}
	if !strings.Contains(run.Run.Value, "release-pr-body.md") {
		t.Error("Prepare PR metadata must write the PR body to the shared body file")
	}
}

// TestPreviousTagFiltersPreReleases pins the strict final-release filter on
// PREVIOUS_TAG. A pre-release previous tag dropped a whole development cycle
// from the generated notes.
func TestPreviousTagFiltersPreReleases(t *testing.T) {
	step := findStep(t, "release-prepare.yml", "prepare", "Find previous tag")
	run, ok := runOf(step)
	if !ok {
		t.Fatal("Find previous tag is not a run step")
	}
	if !strings.Contains(run.Run.Value, "grep -E '^v[0-9]+\\.[0-9]+\\.[0-9]+$'") {
		t.Error("Find previous tag must filter tags to strict final releases (vX.Y.Z, no pre-release suffix)")
	}
	if !strings.Contains(run.Run.Value, "--merged HEAD") {
		t.Error("Find previous tag must only consider tags reachable from HEAD")
	}
}

// TestReleaseCheckoutDoesNotPersistCredentials pins the checkout steps in both
// release workflows so credentials do not linger in the runner git config.
func TestReleaseCheckoutDoesNotPersistCredentials(t *testing.T) {
	for _, tc := range []struct {
		workflow, job, step string
	}{
		{"release.yml", "release", "Checkout merge commit"},
		{"release-prepare.yml", "prepare", "Checkout target branch"},
	} {
		t.Run(tc.workflow, func(t *testing.T) {
			step := findStep(t, tc.workflow, tc.job, tc.step)
			uses, ok := usesOf(step)
			if !ok {
				t.Fatalf("%s is not an action step", tc.step)
			}
			if !strings.HasPrefix(uses.Uses.Value, "actions/checkout@") {
				t.Fatalf("Checkout uses %q, want actions/checkout", uses.Uses.Value)
			}
			if got, ok := input(uses, "persist-credentials"); !ok || got != "false" {
				t.Fatalf("Checkout persist-credentials input = %q (present=%v), want \"false\"", got, ok)
			}
		})
	}
}

// TestReleaseTagPushUsesExplicitToken pins the tag push: it must authenticate
// with an explicit token URL derived from GITHUB_SERVER_URL instead of
// persisted checkout credentials or a hardcoded github.com host.
func TestReleaseTagPushUsesExplicitToken(t *testing.T) {
	step := findStep(t, "release.yml", "release", "Create and push tags")
	run, ok := runOf(step)
	if !ok {
		t.Fatal("Create and push tags is not a run step")
	}
	if !strings.Contains(run.Run.Value, "x-access-token:") {
		t.Error("Create and push tags must push with an explicit x-access-token URL")
	}
	if !strings.Contains(run.Run.Value, "${GITHUB_TOKEN}") {
		t.Error("Create and push tags must authenticate with ${GITHUB_TOKEN}")
	}
	if !strings.Contains(run.Run.Value, "${GITHUB_SERVER_URL#https://}") {
		t.Error("Create and push tags must derive the git host from ${GITHUB_SERVER_URL#https://}")
	}
	if strings.Contains(run.Run.Value, "@github.com/") {
		t.Error("Create and push tags must not hardcode github.com in the push URL")
	}
}

// TestMakefileVersionAllowsPreReleasesAndExcludesPkgTags pins Makefile VERSION
// so pre-release/RC tags (e.g. v1.3.0-rc1) are preserved while pkg/* module
// tags are excluded.
func TestMakefileVersionAllowsPreReleasesAndExcludesPkgTags(t *testing.T) {
	data, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	var versionLine string
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.HasPrefix(line, "VERSION :=") {
			versionLine = line
			break
		}
	}
	if versionLine == "" {
		t.Fatal("Makefile: missing VERSION := definition")
	}
	if !strings.Contains(versionLine, "git describe --tags --abbrev=0 --match 'v[0-9]*'") {
		t.Errorf("Makefile VERSION must use git describe --tags --abbrev=0 --match 'v[0-9]*' so RC tags are preserved and pkg/* tags are excluded; got %q", versionLine)
	}
	if !strings.Contains(versionLine, `echo "v0.0.0"`) {
		t.Errorf("Makefile VERSION must fall back to v0.0.0; got %q", versionLine)
	}
	if strings.Contains(versionLine, `^v[0-9]+\.[0-9]+\.[0-9]+$`) {
		t.Errorf("Makefile VERSION must not filter out pre-release/RC tags; got %q", versionLine)
	}
}

// TestReleaseCreatesDraftRelease pins the draft gate on the GitHub release.
func TestReleaseCreatesDraftRelease(t *testing.T) {
	step := findStep(t, "release.yml", "release", "Create GitHub release")
	run, ok := runOf(step)
	if !ok {
		t.Fatal("Create GitHub release is not a run step")
	}
	if !strings.Contains(run.Run.Value, "--draft") {
		t.Error("Create GitHub release must create a draft release")
	}
}

func TestReleaseJobConcurrency(t *testing.T) {
	workflow := loadWorkflow(t, "release.yml")
	if workflow.Concurrency != nil {
		t.Fatal("unrelated closed pull requests must not enter the release group")
	}
	job := workflow.Jobs["release"]
	if job == nil || job.Concurrency == nil || job.Concurrency.Group == nil {
		t.Fatal("release job must have a concurrency group")
	}
	if job.Concurrency.Group.Value != "otelc-release" {
		t.Error("release jobs must share a fixed concurrency group")
	}
	if cancel := job.Concurrency.CancelInProgress; cancel == nil || cancel.Value {
		t.Error("release jobs must not cancel a release already running")
	}
}

func TestReleaseCreationOnRerun(t *testing.T) {
	bash, bashErr := exec.LookPath("bash")
	if bashErr != nil {
		t.Skip("Bash is required to run the GitHub Actions release step")
	}
	step := findStep(t, "release.yml", "release", "Create GitHub release")
	run, ok := runOf(step)
	if !ok {
		t.Fatal("Create GitHub release is not a run step")
	}
	const ghStub = `
VERSION=v1.2.3-rc.1
PKG_VERSION=v0.1.0
IS_PRERELEASE=true

gh() {
  case "$1 $2" in
    'release view')
      [[ "$3" == "$VERSION" ]] || return 2
      case "$RELEASE_CASE" in
        'published') echo 'published' ;;
        'complete draft') printf 'draft\notelc-linux-amd64\nchecksums.txt\n' ;;
        'partial draft') printf 'draft\notelc-linux-amd64\n' ;;
        'missing') echo 'release not found' >&2; return 1 ;;
        'lookup failure') echo 'HTTP 500' >&2; return 1 ;;
        *) return 2 ;;
      esac
      ;;
    'release create')
      shift 2
      printf '%s\n' "$*"
      ;;
    *) return 2 ;;
  esac
}
`
	const skipOutput = "Release v1.2.3-rc.1 already exists. Skipping creation.\n"
	const createOutput = "v1.2.3-rc.1 dist/otelc-linux-amd64 dist/checksums.txt --draft " +
		"--title v1.2.3-rc.1/v0.1.0 --notes-file .github/release-notes.md --prerelease\n"
	dir := t.TempDir()
	dist := filepath.Join(dir, "dist")
	if err := os.Mkdir(dist, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, asset := range []string{"otelc-linux-amd64", "checksums.txt"} {
		if err := os.WriteFile(filepath.Join(dist, asset), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name, wantOutput string
		wantFailure      bool
	}{
		{name: "published", wantOutput: skipOutput},
		{name: "complete draft", wantOutput: skipOutput},
		{
			name:        "partial draft",
			wantOutput:  "Draft release v1.2.3-rc.1 is missing checksums.txt. Complete the draft before retrying.\n",
			wantFailure: true,
		},
		{name: "missing", wantOutput: createOutput},
		{name: "lookup failure", wantOutput: "HTTP 500\n", wantFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), bash, "--noprofile", "--norc", "-eo", "pipefail", "-s")
			cmd.Dir = dir
			cmd.Stdin = strings.NewReader("RELEASE_CASE='" + tc.name + "'\n" + ghStub + run.Run.Value)
			output, err := cmd.CombinedOutput()
			if (err != nil) != tc.wantFailure || string(output) != tc.wantOutput {
				t.Fatalf("release step output %q, error %v; want %q, failure %t",
					output, err, tc.wantOutput, tc.wantFailure)
			}
		})
	}
}

// TestReleaseAttestsBinaries pins the build provenance attestation step,
// top-level permissions, same-repo guard, and job permissions on release.yml.
func TestReleaseAttestsBinaries(t *testing.T) {
	workflow := loadWorkflow(t, "release.yml")
	if workflow.Permissions == nil || len(workflow.Permissions.Scopes) != 0 {
		t.Fatal("release.yml: must declare empty top-level permissions: {}")
	}
	job := workflow.Jobs["release"]
	if job == nil || job.Permissions == nil {
		t.Fatal("release.yml: missing release job permissions")
	}
	if job.If == nil || !strings.Contains(job.If.Value, "github.event.pull_request.head.repo.full_name == github.repository") {
		t.Fatal("release.yml: release job must guard against fork PRs with head.repo.full_name == github.repository")
	}
	if !strings.Contains(job.If.Value, "!endsWith(github.event.pull_request.head.ref, '.x')") {
		t.Fatal("release.yml: release job must exclude maintenance .x branches")
	}
	for _, perm := range []string{"id-token", "attestations"} {
		scope := job.Permissions.Scopes[perm]
		if scope == nil || scope.Value == nil || scope.Value.Value != "write" {
			t.Errorf("release.yml: release job must grant %s: write", perm)
		}
	}

	step := findStep(t, "release.yml", "release", "Attest release binaries")
	uses, ok := usesOf(step)
	if !ok {
		t.Fatal("Attest release binaries is not an action step")
	}
	if !strings.HasPrefix(uses.Uses.Value, "actions/attest@") {
		t.Fatalf("Attest release binaries uses %q, want actions/attest", uses.Uses.Value)
	}
	subjectPath, ok := input(uses, "subject-path")
	if !ok {
		t.Fatal("Attest release binaries missing subject-path input")
	}
	for _, want := range []string{"dist/otelc-*", "dist/checksums.txt"} {
		if !strings.Contains(subjectPath, want) {
			t.Errorf("Attest release binaries subject-path = %q, must include %q", subjectPath, want)
		}
	}
}

// TestReleaseWorkflowsExist guards the releaseWorkflows map against renames.
func TestReleaseWorkflowsExist(t *testing.T) {
	for name, jobID := range releaseWorkflows {
		workflow := loadWorkflow(t, name)
		if workflow.Jobs[jobID] == nil {
			t.Fatalf("%s: missing job %s", name, jobID)
		}
	}
	if findStepOptional(t, "release-prepare.yml", "prepare", "app-token") == nil {
		t.Fatal("release-prepare.yml: missing app-token step")
	}
}
