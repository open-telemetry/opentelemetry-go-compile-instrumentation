//go:build integration

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
	"go.opentelemetry.io/otelc/tool/util"
)

// These match the main module and the vcs.modified lines of go version -m.
var (
	stampMainVersion = regexp.MustCompile(`(?m)^\tmod\t\S+\t(\S+)`)
	stampModified    = regexp.MustCompile(`(?m)^\tbuild\tvcs\.modified=(\S+)`)
)

// gitEnv returns env without the git configuration of the user, which can
// ignore files that git status must report here.
func gitEnv(env []string) []string {
	return append(env[:len(env):len(env)], "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{
		"-C", dir, "-c", "user.name=otelc", "-c", "user.email=otelc@example.com", "-c", "commit.gpgsign=false",
	}, args...)...)
	cmd.Env = gitEnv(os.Environ())
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v:\n%s", args, out)
	return string(out)
}

// commitAll makes dir a git repository with one commit that holds its files.
func commitAll(t *testing.T, dir string) {
	t.Helper()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "initial")
	require.Empty(t, runGit(t, dir, "status", "--porcelain"))
}

// stampOf returns the vcs.modified setting and the main module version that
// binary records.
func stampOf(t *testing.T, binary string) (string, string) {
	t.Helper()
	info := goOutput(t, filepath.Dir(binary), "version", "-m", binary)
	modified, version := stampModified.FindStringSubmatch(info), stampMainVersion.FindStringSubmatch(info)
	require.NotNil(t, modified, "no vcs.modified in:\n%s", info)
	require.NotNil(t, version, "no main module in:\n%s", info)
	return modified[1], version[1]
}

// assertCleanStamp checks that binary records an unmodified checkout.
func assertCleanStamp(t *testing.T, binary string) {
	t.Helper()
	modified, version := stampOf(t, binary)
	assert.Equal(t, "false", modified, "vcs.modified")
	assert.NotContains(t, version, "+dirty")
}

// assertCleanCheckout checks that git reports no change in repo, and that no
// file of otelc is there, ignored or not.
func assertCleanCheckout(t *testing.T, repo string) {
	t.Helper()
	assert.Empty(t, runGit(t, repo, "status", "--porcelain", "--untracked-files=all"))
	assert.Empty(t, runGit(t, repo, "status", "--porcelain", "--untracked-files=all", "--ignored"))
}

func stampBinary(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "app")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	return binary
}

func stampOtelc(t *testing.T) string {
	t.Helper()
	otelc, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelc, err = filepath.Abs(otelc)
	require.NoError(t, err)
	return otelc
}

func assertHooked(t *testing.T, binary string) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), binary).CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.Contains(t, string(out), "hooked", "the binary must be instrumented")
}

// TestBuildStampsCleanCheckout checks that a binary otelc builds from a
// committed checkout records vcs.modified=false, as go build does, and that
// the build leaves nothing for git status to list. The go command runs git
// status while it builds, so every file setup edits must be back by then.
func TestBuildStampsCleanCheckout(t *testing.T) {
	t.Parallel()
	otelc := stampOtelc(t)

	// repo is the directory of the git repository, dir the one otelc runs in.
	type checkout struct{ repo, dir string }
	localHooks := func(t *testing.T) checkout {
		dir := t.TempDir()
		writeLocalHookModule(t, dir)
		return checkout{repo: dir, dir: dir}
	}

	for _, test := range []struct {
		name  string
		setup func(t *testing.T) checkout
		// flags are the otelc flags before go build.
		flags func(t *testing.T) []string
		// buildFlags are the flags of go build.
		buildFlags []string
		goWork     string
		env        []string
		// keepsWorkDir is set when ./.otelc-build stays after the build.
		keepsWorkDir bool
	}{
		{name: "default", setup: localHooks},
		{name: "debug", setup: localHooks, keepsWorkDir: true, flags: func(*testing.T) []string {
			return []string{"--debug"}
		}},
		{name: "work dir outside", setup: localHooks, flags: func(t *testing.T) []string {
			return []string{"--work-dir", t.TempDir()}
		}},
		{name: "work dir in the module", setup: localHooks, keepsWorkDir: true, flags: func(*testing.T) []string {
			return []string{"--work-dir", "."}
		}},
		{name: "unlocked compile", setup: localHooks, env: []string{"OTELC_UNLOCKED_COMPILE=1"}},
		{name: "module below the repository root", setup: func(t *testing.T) checkout {
			repo := t.TempDir()
			dir := filepath.Join(repo, "services", "app")
			writeLocalHookModule(t, dir)
			writeTestFile(t, repo, "README.md", "monorepo\n")
			return checkout{repo: repo, dir: dir}
		}},
		{name: "workspace", goWork: "auto", setup: func(t *testing.T) checkout {
			repo := t.TempDir()
			dir := filepath.Join(repo, "app")
			writeLocalHookModule(t, dir)
			// Setup raises the go line of go.mod, and go.work must not be older.
			writeTestFile(t, repo, "go.work", "go 1.26.0\n\nuse (\n\t./app\n\t./app/hooks\n)\n")
			return checkout{repo: repo, dir: dir}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			src := test.setup(t)
			commitAll(t, src.repo)
			// Builds that compile outside the lock keep files in the user cache.
			t.Cleanup(func() {
				cmd := exec.CommandContext(context.WithoutCancel(t.Context()), otelc, "cleanup")
				cmd.Dir, cmd.Env = src.dir, preparedBuildBaseEnvironment()
				out, err := cmd.CombinedOutput()
				assert.NoError(t, err, "%s", out)
				assert.NoDirExists(t, filepath.Join(src.dir, util.BuildTempDir))
			})

			goWork := "off"
			if test.goWork != "" {
				goWork = ""
			}
			env := append(gitEnv(preparedBuildBaseEnvironment()), "GOWORK="+goWork)
			env = append(env, test.env...)
			binary := stampBinary(t)
			var args []string
			if test.flags != nil {
				args = test.flags(t)
			}
			args = append(args, "go", "build")
			args = append(append(args, test.buildFlags...), "-o", binary, ".")

			// The second build starts from what the first one left behind.
			for range 2 {
				runOtelcCommand(t, src.dir, env, otelc, args...)
				assertCleanStamp(t, binary)
				assertHooked(t, binary)
				assert.Empty(t, runGit(t, src.repo, "status", "--porcelain", "--untracked-files=all"))
			}
			if test.keepsWorkDir {
				assert.FileExists(t, filepath.Join(src.dir, util.BuildTempDir, "matched.json"))
			} else {
				assertCleanCheckout(t, src.repo)
			}

			// A plain go build is not affected by what otelc leaves behind.
			plain := stampBinary(t)
			cmd := exec.CommandContext(t.Context(), "go", "build", "-o", plain, ".")
			cmd.Dir, cmd.Env = src.dir, env
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			assertCleanStamp(t, plain)
		})
	}
}

// TestAutoPinnedBuildStampsCleanCheckout covers modules whose go.mod setup
// edits: auto-pin adds the instrumentation of net/http to it.
func TestAutoPinnedBuildStampsCleanCheckout(t *testing.T) {
	t.Parallel()
	otelc := stampOtelc(t)
	const goModFile = `module example.com/app

go 1.26.0

require example.com/lib v0.0.0

replace example.com/lib => ../lib
`
	const mainFile = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"

	"example.com/lib"
)

func main() { _, _ = http.Get(lib.URL) }
`

	for _, test := range []struct {
		name       string
		subcommand string
		buildFlags []string
		goWork     string
		vendor     bool
		// prepare returns the directory otelc runs in and flags for go build.
		prepare func(t *testing.T, app string) (string, []string)
	}{
		{name: "build", subcommand: "build"},
		{name: "install", subcommand: "install"},
		// Setup builds a module without vendored instrumentation with
		// -mod=mod, which lets the go command rewrite go.mod.
		{name: "vendored", subcommand: "build", vendor: true},
		{name: "vendored with -mod=vendor", subcommand: "build", vendor: true, buildFlags: []string{"-mod=vendor"}},
		// The go command writes the go.work.sum that is missing here.
		{name: "workspace without go.work.sum", subcommand: "build", goWork: "auto"},
		{name: "-C through a symlink", subcommand: "build", prepare: func(t *testing.T, app string) (string, []string) {
			dir := t.TempDir()
			if err := os.Symlink(filepath.Dir(app), filepath.Join(dir, "link")); err != nil {
				t.Skipf("cannot create a symlink: %v", err)
			}
			return dir, []string{"-C", filepath.Join("link", "app")}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			repo := t.TempDir()
			app := filepath.Join(repo, "app")
			writeTestFile(t, app, "go.mod", goModFile)
			writeTestFile(t, app, "main.go", mainFile)
			writeTestFile(t, repo, "lib/go.mod", "module example.com/lib\n\ngo 1.26.0\n")
			writeTestFile(t, repo, "lib/lib.go", "package lib\n\nconst URL = \"http://127.0.0.1:1/\"\n")
			goWork := "off"
			if test.goWork != "" {
				goWork = ""
				writeTestFile(t, repo, "go.work", "go 1.26.0\n\nuse (\n\t./app\n\t./lib\n)\n")
			}
			if test.vendor {
				goMod(t, app, "vendor")
			}
			commitAll(t, repo)

			dir, args := app, []string(nil)
			if test.prepare != nil {
				dir, args = test.prepare(t, app)
			}
			bin := t.TempDir()
			binary := filepath.Join(bin, "app")
			if runtime.GOOS == "windows" {
				binary += ".exe"
			}
			args = append([]string{"go", test.subcommand}, args...)
			args = append(args, test.buildFlags...)
			if test.subcommand == "build" {
				args = append(args, "-o", binary)
			}
			env := append(gitEnv(preparedBuildBaseEnvironment()), "GOWORK="+goWork, "GOBIN="+bin)
			runOtelcCommand(t, dir, env, otelc, append(args, ".")...)

			assertCleanStamp(t, binary)
			assertCleanCheckout(t, repo)
			assert.Contains(t, goOutput(t, app, "tool", "nm", binary), "otelc", "the binary must be instrumented")
		})
	}
}

// TestWorkspaceBuildCompletesGoWorkSum covers a committed go.work.sum without
// the checksums of a dependency. The go command adds them, but it exits when
// the file is in an overlay, so the file must be complete before the compile.
// As with go build, the user keeps the added checksums.
func TestWorkspaceBuildCompletesGoWorkSum(t *testing.T) {
	t.Parallel()
	otelc := stampOtelc(t)
	const unrelated = "rsc.io/quote v1.5.2 h1:w5fcysjrx7yqtD/aO+QwRjYZOKnaM9Uh2b40tElTs3Y=\n"
	repo := t.TempDir()
	app := filepath.Join(repo, "app")
	writeTestFile(t, repo, "go.work", "go 1.26.0\n\nuse ./app\n")
	writeTestFile(t, repo, "go.work.sum", unrelated)
	writeTestFile(t, app, "go.mod", "module example.com/app\n\ngo 1.26.0\n\nrequire github.com/google/uuid v1.6.0\n")
	writeTestFile(t, app, "main.go", `package main

import (
	"net/http"

	"github.com/google/uuid"
)

func main() { _, _ = http.Get("http://127.0.0.1:1/" + uuid.NewString()) }
`)
	commitAll(t, repo)
	env := append(gitEnv(preparedBuildBaseEnvironment()), "GOWORK=")
	readSum := func() string {
		t.Helper()
		content, err := os.ReadFile(filepath.Join(repo, "go.work.sum"))
		require.NoError(t, err)
		return string(content)
	}

	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", stampBinary(t), ".")
	cmd.Dir, cmd.Env = app, env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	want := readSum()
	require.Contains(t, want, "github.com/google/uuid v1.6.0 h1:", "the committed file must be incomplete")
	writeTestFile(t, repo, "go.work.sum", unrelated)

	binary := stampBinary(t)
	runOtelcCommand(t, app, env, otelc, "go", "build", "-o", binary, ".")
	assert.Equal(t, want, readSum())
	assert.Equal(t, "M go.work.sum", strings.TrimSpace(runGit(t, repo, "status", "--porcelain")))
	assert.Contains(t, goOutput(t, app, "tool", "nm", binary), "otelc", "the binary must be instrumented")

	// With the complete file committed, there is nothing left to change.
	runGit(t, repo, "commit", "-q", "-a", "-m", "add checksums")
	runOtelcCommand(t, app, env, otelc, "go", "build", "-o", binary, ".")
	assertCleanStamp(t, binary)
	assertCleanCheckout(t, repo)
}

// TestDefaultBuildReusesCompilerCache checks that a build finds the packages
// that the previous one compiled. The go command compiles a package again when
// the path of a file in it changes, and the files that otelc adds to packages
// are in a directory that it removes after the build.
func TestDefaultBuildReusesCompilerCache(t *testing.T) {
	t.Parallel()
	otelc := stampOtelc(t)
	module := concurrentBuildsModule(t, []string{"a"})
	env := append(preparedBuildBaseEnvironment(), "GOWORK=off", "GOCACHE="+t.TempDir())
	compiled := func() []string {
		t.Helper()
		out := runOtelcCommand(t, module, env, otelc, "go", "build", "-v", "-o", stampBinary(t), "./cmd/a")
		return strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	}
	cold := compiled()
	assert.Contains(t, cold, "runtime")
	assert.Contains(t, cold, "net/http")
	warm := compiled()
	assert.NotContains(t, warm, "runtime")
	assert.NotContains(t, warm, "net/http")
	assert.NotContains(t, warm, "example.com/concurrentbuilds/cmd/a")
}

// TestBuildWithEditsOnDisk covers builds that cannot read setup's edits from
// an overlay. They must still work, and leave the checkout as it was.
func TestBuildWithEditsOnDisk(t *testing.T) {
	t.Parallel()
	otelc := stampOtelc(t)
	for _, test := range []struct {
		name, goFlags string
		args          []string
	}{
		{name: "cover flag", args: []string{"-cover", "."}},
		{name: "cover in GOFLAGS", goFlags: "-cover", args: []string{"."}},
		{name: "file target", args: []string{"main.go"}},
		{name: "mod mod", args: []string{"-mod=mod", "."}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			module := t.TempDir()
			writeLocalHookModule(t, module)
			commitAll(t, module)
			binary := stampBinary(t)
			env := append(gitEnv(preparedBuildBaseEnvironment()), "GOWORK=off", "GOFLAGS="+test.goFlags)

			runOtelcCommand(t, module, env, otelc, append([]string{"go", "build", "-o", binary}, test.args...)...)

			assertHooked(t, binary)
			assertCleanCheckout(t, module)
		})
	}
}

// TestVendoredBuildStampsCleanCheckout covers both ways otelc builds a
// vendored module: with -mod=vendor when the instrumentation is vendored, and
// with -mod=mod when it is not.
func TestVendoredBuildStampsCleanCheckout(t *testing.T) {
	t.Parallel()
	otelc := stampOtelc(t)

	for _, test := range []struct {
		name           string
		removeToolFile bool
		buildFlags     []string
	}{
		{name: "vendored instrumentation"},
		{name: "vendored instrumentation with -mod=vendor", buildFlags: []string{"-mod=vendor"}},
		{name: "instrumentation not vendored", removeToolFile: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			app := copyTestApp(t, "vendored")
			goMod(t, app, "vendor")
			args := []string{"go", "build"}
			if test.removeToolFile {
				require.NoError(t, os.Remove(filepath.Join(app, "otel.instrumentation.go")))
				args = append([]string{"-rules=" + filepath.Join(app, "hooks", "otelc.yaml")}, args...)
			}
			commitAll(t, app)

			binary := stampBinary(t)
			env := append(gitEnv(preparedBuildBaseEnvironment()), "GOWORK=off")
			args = append(append(args, test.buildFlags...), "-o", binary, ".")
			runOtelcCommand(t, app, env, otelc, args...)
			assertCleanStamp(t, binary)
			assertCleanCheckout(t, app)

			out, err := exec.CommandContext(t.Context(), binary).CombinedOutput()
			require.NoError(t, err, "%s", out)
			assert.Contains(t, string(out), "vendored hook executed")
		})
	}
}

// TestBuildStampsModifiedCheckout checks that otelc does not hide a change the
// user made.
func TestBuildStampsModifiedCheckout(t *testing.T) {
	t.Parallel()
	otelc := stampOtelc(t)
	module := t.TempDir()
	writeLocalHookModule(t, module)
	commitAll(t, module)
	writeTestFile(t, module, "extra.go", "package main\n")

	binary := stampBinary(t)
	env := append(gitEnv(preparedBuildBaseEnvironment()), "GOWORK=off")
	runOtelcCommand(t, module, env, otelc, "go", "build", "-o", binary, ".")
	modified, _ := stampOf(t, binary)
	assert.Equal(t, "true", modified, "vcs.modified")
	assert.Equal(t, "?? extra.go", strings.TrimSpace(runGit(t, module, "status", "--porcelain")))
}
