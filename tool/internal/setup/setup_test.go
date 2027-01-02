// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otelc/tool/internal/buildserver"
	"go.opentelemetry.io/otelc/tool/internal/instrument"
	"go.opentelemetry.io/otelc/tool/internal/pkgload"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
	"golang.org/x/tools/go/packages"
)

func TestGoBuild_RejectsUnsupportedSubcommand(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "no subcommand", args: []string{"go"}},
		{name: "unsupported subcommand vet", args: []string{"go", "vet", "./..."}},
		{name: "unsupported subcommand generate", args: []string{"go", "generate", "./..."}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cli.Command{Name: "go", SkipFlagParsing: true, Action: GoBuild}
			err := cmd.Run(t.Context(), tt.args)
			require.Error(t, err)
			require.Contains(t, err.Error(), "'go run'")
			// A bad command line is the user's mistake, so otelc reports it
			// without a stack trace.
			var usageErr *util.UsageError
			require.ErrorAs(t, err, &usageErr)
		})
	}
}

func TestIsOtelcToolexec(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  bool
	}{
		{name: "documented entry", value: "otelc toolexec", want: true},
		{name: "absolute path", value: "/usr/local/bin/otelc toolexec", want: true},
		{name: "quoted path with spaces", value: `"/opt/my tools/otelc" toolexec`, want: true},
		{name: "global flag", value: "otelc --debug toolexec", want: true},
		{name: "Windows path", value: `C:\otelc\otelc.exe toolexec`, want: true},
		{name: "quoted Windows path", value: `'C:\Program Files\otelc\otelc.exe' toolexec`, want: true},
		{name: "renamed binary", value: "custom-otelc toolexec", want: true},
		{name: "other tool", value: "/tmp/wrap.sh"},
		{name: "other tool with an argument", value: "/tmp/wrap.sh -v"},
		{name: "toolexec before the last word", value: "otelc toolexec -v"},
		{name: "otelc alone", value: "otelc"},
		{name: "toolexec alone", value: "toolexec"},
		{name: "quoted as one word", value: "'otelc toolexec'"},
		{name: "empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isOtelcToolexec(tt.value))
		})
	}

	t.Run("flag built by otelc", func(t *testing.T) {
		flag, err := util.BuildToolexecFlag("/opt/my tools/otelc")
		require.NoError(t, err)
		assert.True(t, isOtelcToolexec(strings.TrimPrefix(flag, "-toolexec=")))
	})
}

func TestCheckUserToolexec_CommandLine(t *testing.T) {
	forms := []struct {
		name string
		args []string
		want string
	}{
		{name: "joined", args: []string{"-toolexec=X", "."}, want: "-toolexec=X "},
		{name: "separate", args: []string{"-toolexec", "X", "."}, want: "-toolexec=X "},
		{name: "double dash", args: []string{"--toolexec=X", "."}, want: "-toolexec=X "},
		{name: "empty value", args: []string{"-toolexec=", "."}, want: "-toolexec= "},
		{name: "missing value", args: []string{"-toolexec"}, want: "-toolexec= "},
		{name: "after separate -C", args: []string{"-C", "sub", "-toolexec=X", "."}, want: "-toolexec=X "},
		{name: "after joined -C", args: []string{"-C=sub", "-toolexec", "X", "."}, want: "-toolexec=X "},
		{name: "last value", args: []string{"-toolexec=Y", "-toolexec=X", "."}, want: "-toolexec=X "},
		{name: "otelc entry", args: []string{"-toolexec=otelc toolexec", "."}, want: "-toolexec=otelc toolexec "},
	}
	commands := []struct {
		name string
		args []string
	}{
		{name: "otelc go build", args: []string{"go", "build"}},
		{name: "otelc go install", args: []string{"go", "install"}},
		{name: "otelc go run", args: []string{"go", "run"}},
		{name: "otelc go test", args: []string{"go", "test"}},
		{name: "otelc setup", args: []string{"setup"}},
	}
	for _, command := range commands {
		for _, form := range forms {
			t.Run(command.name+" "+form.name, func(t *testing.T) {
				cmd := &cli.Command{Name: command.args[0], SkipFlagParsing: true, Action: checkUserToolexec}
				err := cmd.Run(t.Context(), slices.Concat(command.args, form.args))
				var usageErr *util.UsageError
				require.ErrorAs(t, err, &usageErr)
				assert.EqualError(t, err, command.name+" cannot use "+form.want+
					"from the command line, because otelc must be the only -toolexec of the build. "+
					"Remove it from the command line")
			})
		}
	}
}

func TestCheckUserToolexec_Accepts(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "build without toolexec", args: []string{"go", "build", "-race", "."}},
		{name: "install without toolexec", args: []string{"go", "install", "."}},
		{name: "run without toolexec", args: []string{"go", "run", "."}},
		{name: "test without toolexec", args: []string{"go", "test", "./..."}},
		{name: "setup without toolexec", args: []string{"setup", "."}},
		{name: "value of another flag", args: []string{"go", "build", "-tags", "-toolexec=X", "."}},
		{name: "run program argument", args: []string{"go", "run", ".", "-toolexec=X"}},
		{name: "run separate program argument", args: []string{"go", "run", "main.go", "-toolexec", "X"}},
		{name: "test binary argument", args: []string{"go", "test", ".", "-args", "-toolexec=X"}},
		{name: "separate test binary argument", args: []string{"go", "test", ".", "-args", "-toolexec", "X"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cli.Command{Name: tt.args[0], SkipFlagParsing: true, Action: checkUserToolexec}
			assert.NoError(t, cmd.Run(t.Context(), tt.args))
		})
	}
}

func TestCheckUserToolexec_Goflags(t *testing.T) {
	commands := []struct {
		name string
		args []string
	}{
		{name: "otelc go build", args: []string{"go", "build", "."}},
		{name: "otelc go install", args: []string{"go", "install", "."}},
		{name: "otelc go run", args: []string{"go", "run", "."}},
		{name: "otelc go test", args: []string{"go", "test", "."}},
		{name: "otelc setup", args: []string{"setup", "."}},
	}
	for _, command := range commands {
		t.Run(command.name, func(t *testing.T) {
			run := func(ctx context.Context) error {
				cmd := &cli.Command{Name: command.args[0], SkipFlagParsing: true, Action: checkUserToolexec}
				return cmd.Run(ctx, command.args)
			}

			err := run(ContextWithGoflagsToolexec(t.Context(), "/tmp/wrap.sh", false))
			var usageErr *util.UsageError
			require.ErrorAs(t, err, &usageErr)
			require.EqualError(t, err, command.name+" cannot use -toolexec=/tmp/wrap.sh "+
				"from GOFLAGS (the environment variable or go env -w), "+
				"because otelc must be the only -toolexec of the build. Remove it from GOFLAGS")

			require.NoError(t, run(ContextWithGoflagsToolexec(t.Context(), "otelc toolexec", false)))
			require.NoError(t, run(ContextWithGoflagsToolexec(t.Context(), "", false)))

			for _, value := range []string{"", "otelc toolexec", "/tmp/wrap.sh"} {
				err = run(ContextWithGoflagsToolexec(t.Context(), value, true))
				require.ErrorAs(t, err, &usageErr)
				require.EqualError(t, err, command.name+" cannot use -toolexec without a value "+
					"from GOFLAGS (the environment variable or go env -w). Remove it from GOFLAGS")
			}
		})
	}
}

func TestCheckUserToolexec_CommandLineBeforeGoflags(t *testing.T) {
	ctx := ContextWithGoflagsToolexec(t.Context(), "", true)
	cmd := &cli.Command{Name: "go", SkipFlagParsing: true, Action: checkUserToolexec}
	err := cmd.Run(ctx, []string{"go", "build", "-toolexec=X", "."})
	require.EqualError(t, err, "otelc go build cannot use -toolexec=X from the command line, "+
		"because otelc must be the only -toolexec of the build. Remove it from the command line")
}

func TestUserToolexecIsRejectedBeforeBuildLock(t *testing.T) {
	commands := []struct {
		name   string
		action cli.ActionFunc
		args   []string
	}{
		{name: "GoBuild", action: GoBuild, args: []string{"go", "build"}},
		{name: "Setup", action: Setup, args: []string{"setup"}},
	}
	tests := []struct {
		name    string
		goflags string
		args    []string
		want    string
	}{
		{name: "command line", args: []string{"-toolexec=X", "."}, want: "command line"},
		{name: "GOFLAGS", goflags: "X", args: []string{"."}, want: "GOFLAGS"},
	}
	for _, command := range commands {
		for _, tt := range tests {
			t.Run(command.name+" "+tt.name, func(t *testing.T) {
				dir := t.TempDir()
				t.Chdir(dir)
				t.Setenv(util.EnvOtelcWorkDir, dir)
				mustWriteFile(t, "go.mod", "module example.com/app\n\ngo 1.25.0\n")

				require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
				release, held, err := acquireBuildLocks(t.Context(), buildLockPaths(t.Context(), ""))
				require.NoError(t, err)
				require.NotEmpty(t, held)
				defer release()

				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				ctx = ContextWithGoflagsToolexec(ctx, tt.goflags, false)
				cmd := &cli.Command{Name: command.args[0], SkipFlagParsing: true, Action: command.action}
				err = cmd.Run(ctx, slices.Concat(command.args, tt.args))
				var usageErr *util.UsageError
				require.ErrorAs(t, err, &usageErr)
				assert.Contains(t, err.Error(), "-toolexec=X ")
				assert.Contains(t, err.Error(), tt.want)
			})
		}
	}
}

func TestOwnGoflagsToolexecIsNotRejected(t *testing.T) {
	commands := []struct {
		name   string
		action cli.ActionFunc
		args   []string
	}{
		{name: "GoBuild", action: GoBuild, args: []string{"go", "build", "./nonexistent"}},
		{name: "Setup", action: Setup, args: []string{"setup", "./nonexistent"}},
	}
	for _, command := range commands {
		t.Run(command.name, func(t *testing.T) {
			setupTestModule(t, nil)
			t.Setenv("GOWORK", "off")
			t.Setenv("GOFLAGS", "")
			dir, err := os.Getwd()
			require.NoError(t, err)
			t.Setenv(util.EnvOtelcWorkDir, dir)
			require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
			readStderr := captureStderr(t)

			ctx := ContextWithGoflagsToolexec(t.Context(), "otelc toolexec", false)
			cmd := &cli.Command{Name: command.args[0], SkipFlagParsing: true, Action: command.action}
			err = cmd.Run(ctx, command.args)
			require.Error(t, err)
			_, isUsageErr := errors.AsType[*util.UsageError](err)
			assert.False(t, isUsageErr)
			assert.Contains(t, readStderr()+err.Error(), "nonexistent")
		})
	}
}

func TestEnsureStateManager(t *testing.T) {
	ctx := ensureStateManager(t.Context())
	manager, found := stateManagerFromContext(ctx)
	require.True(t, found)
	require.NotNil(t, manager)

	existing := newStateManager()
	ctx = ensureStateManager(contextWithStateManager(t.Context(), existing))
	got, found := stateManagerFromContext(ctx)
	require.True(t, found)
	assert.Same(t, existing, got)
}

func TestTruncateDebugLog(t *testing.T) {
	t.Run("ignores missing debug log", func(t *testing.T) {
		t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
		require.NoError(t, truncateDebugLog(t.Context()))
	})

	t.Run("truncates existing debug log", func(t *testing.T) {
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

		logPath := util.GetDebugLogFile()
		require.NoError(t, os.WriteFile(logPath, []byte("stale content\n"), 0o644))

		require.NoError(t, truncateDebugLog(t.Context()))

		content, err := os.ReadFile(logPath)
		require.NoError(t, err)
		assert.Empty(t, content)

		appendHandle, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		require.NoError(t, err)
		defer appendHandle.Close()
		_, err = appendHandle.WriteString("fresh line\n")
		require.NoError(t, err)

		content, err = os.ReadFile(logPath)
		require.NoError(t, err)
		assert.Equal(t, "fresh line\n", string(content))
	})

	t.Run("preserves debug log when unlocked compile is enabled", func(t *testing.T) {
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		t.Setenv(envUnlockedCompile, "1")
		require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

		logPath := util.GetDebugLogFile()
		want := "concurrent unlocked build log\n"
		require.NoError(t, os.WriteFile(logPath, []byte(want), 0o644))

		require.NoError(t, truncateDebugLog(t.Context()))

		content, err := os.ReadFile(logPath)
		require.NoError(t, err)
		assert.Equal(t, want, string(content))
	})
}

func TestTruncateDebugLogPreservesStartupRecords(t *testing.T) {
	for _, unlocked := range []string{"", "1"} {
		t.Run("unlocked="+unlocked, func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			t.Setenv(envUnlockedCompile, unlocked)
			require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
			path := util.GetDebugLogFile()
			require.NoError(t, os.WriteFile(path, []byte("prior run\n"), 0o644))
			file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
			require.NoError(t, err)
			writer := util.NewBufferedLogWriter(file)
			t.Cleanup(func() { require.NoError(t, writer.Close()) })
			logger := slog.New(slog.NewTextHandler(writer, nil))
			ctx := util.ContextWithLogWriter(t.Context(), writer)
			logger.Info("startup record")
			require.NoError(t, truncateDebugLog(ctx))
			logger.Info("after lock")
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Contains(t, string(content), "startup record")
			assert.Contains(t, string(content), "after lock")
			assert.Equal(t, unlocked == "1", strings.Contains(string(content), "prior run"))
		})
	}
}

func TestTruncateDebugLogFailureContinues(t *testing.T) {
	for _, command := range []string{"setup", "go"} {
		t.Run(command, func(t *testing.T) {
			setupTestModule(t, nil)
			t.Setenv(envUnlockedCompile, "")
			cwd, err := os.Getwd()
			require.NoError(t, err)
			t.Setenv(util.EnvOtelcWorkDir, cwd)
			var goMod string
			if command == "go" {
				goMod = leaveInterruptedBuild(t, cwd)
			}
			require.NoError(t, os.MkdirAll(util.GetDebugLogFile(), 0o755))
			require.Error(t, truncateDebugLog(t.Context()))

			var logs bytes.Buffer
			ctx := util.ContextWithLogger(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)))
			cmd := &cli.Command{Name: command, SkipFlagParsing: true, Action: Setup}
			args := []string{"setup", "./nonexistent_pkg"}
			if command == "go" {
				cmd.Action = GoBuild
				args = []string{"go", "build", "./nonexistent_pkg"}
			}
			err = cmd.Run(ctx, args)
			if command == "go" {
				var codeErr *ExitCodeError
				require.ErrorAs(t, err, &codeErr)
				assert.Equal(t, 1, codeErr.Code)
			} else {
				require.ErrorContains(t, err, "failed to run build plan")
				assert.Contains(t, err.Error(), "nonexistent_pkg")
			}
			assert.Contains(t, logs.String(), `level=WARN msg="failed to truncate debug log"`)
			if command == "go" {
				assert.Contains(t, logs.String(), "restoring the files of an interrupted build")
				content, readErr := os.ReadFile(goMod)
				require.NoError(t, readErr)
				assert.Equal(t, "module example.com/app\n\ngo 1.25.0\n", string(content))
			}
		})
	}
}

func TestToolexecInsertArg(t *testing.T) {
	t.Run("builds the -toolexec flag for a normal path", func(t *testing.T) {
		insert, err := toolexecInsertArg("/usr/local/bin/otelc")
		require.NoError(t, err)
		assert.Equal(t, "-toolexec=/usr/local/bin/otelc toolexec", insert)
	})

	t.Run("propagates the error naming the offending path when it can't be quoted", func(t *testing.T) {
		path := `/home/it's "me"/otelc`
		_, err := toolexecInsertArg(path)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quoting otelc executable path for -toolexec")
		assert.Contains(t, err.Error(), fmt.Sprintf("%q", path))
	})
}

func TestToolexecBuildArgs(t *testing.T) {
	t.Run("inserts the quoted -toolexec ahead of the caller's args", func(t *testing.T) {
		got, err := toolexecBuildArgs([]string{"build", "-o", "app", "./cmd"}, "/opt/my tools/otelc", false)
		require.NoError(t, err)
		assert.Equal(t, []string{
			"go", "build",
			`-toolexec='/opt/my tools/otelc' toolexec`,
			"-o", "app", "./cmd",
		}, got)
	})

	for _, tt := range []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "inserts requested -work before -toolexec",
			args: []string{"build", "."},
			want: []string{"go", "build", "-work", "-toolexec=/usr/bin/otelc toolexec", "."},
		},
		{
			name: "inserts requested -work after leading -C",
			args: []string{"build", "-C", "app", "."},
			want: []string{"go", "build", "-C", "app", "-work", "-toolexec=/usr/bin/otelc toolexec", "."},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := toolexecBuildArgs(tt.args, "/usr/bin/otelc", false, "-work")
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("neutralizes -mod=vendor when vendored", func(t *testing.T) {
		got, err := toolexecBuildArgs([]string{"build", "-mod=vendor", "."}, "/usr/bin/otelc", true)
		require.NoError(t, err)
		assert.NotContains(t, got, "-mod=vendor")
	})

	t.Run("adds the generated runtime file for file targets", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, otelcRuntimeFile), []byte("package main\n"), 0o644))

		got, err := toolexecBuildArgs([]string{"build", "main.go"}, "/usr/bin/otelc", false)
		require.NoError(t, err)
		assert.Contains(t, got, otelcRuntimeFile)
	})

	t.Run("adds the generated runtime file for file targets under -C", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		appDir := filepath.Join(dir, "app")
		require.NoError(t, os.MkdirAll(appDir, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(appDir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644))
		require.NoError(t, os.WriteFile(
			filepath.Join(appDir, otelcRuntimeFile), []byte("package main\n"), 0o644))

		for _, cdir := range [][]string{{"-C", "app"}, {"-C=app"}, {"-C", appDir}} {
			args := append(append([]string{"build"}, cdir...), "main.go")
			got, err := toolexecBuildArgs(args, "/usr/bin/otelc", false)
			require.NoError(t, err)
			assert.Equal(t, slices.Index(got, "main.go")+1, slices.Index(got, otelcRuntimeFile), "args %v", args)
		}
	})

	t.Run("go test inserts runtime file before -- delimiter", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, "main_test.go"), []byte("package main\n"), 0o644))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, otelcRuntimeFile), []byte("package main\n"), 0o644))

		got, err := toolexecBuildArgs(
			[]string{"test", "main.go", "main_test.go", "--", "custom.go"},
			"/usr/bin/otelc",
			false,
		)
		require.NoError(t, err)
		delimIdx := slices.Index(got, "--")
		require.Positive(t, delimIdx)
		runtimeIdx := slices.Index(got, otelcRuntimeFile)
		require.Positive(t, runtimeIdx)
		assert.Equal(t, delimIdx-1, runtimeIdx, "runtime file must appear immediately before --")
	})

	t.Run("go test inserts runtime file before -args delimiter", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, otelcRuntimeFile), []byte("package main\n"), 0o644))

		got, err := toolexecBuildArgs([]string{"test", "main.go", "-args", "custom.go"}, "/usr/bin/otelc", false)
		require.NoError(t, err)
		delimIdx := slices.Index(got, "-args")
		require.Positive(t, delimIdx)
		runtimeIdx := slices.Index(got, otelcRuntimeFile)
		require.Positive(t, runtimeIdx)
		assert.Equal(t, delimIdx-1, runtimeIdx, "runtime file must appear immediately before -args")
	})

	t.Run("go test inserts runtime file before --args delimiter", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, otelcRuntimeFile), []byte("package main\n"), 0o644))

		got, err := toolexecBuildArgs([]string{"test", "main.go", "--args", "custom.go"}, "/usr/bin/otelc", false)
		require.NoError(t, err)
		delimIdx := slices.Index(got, "--args")
		require.Positive(t, delimIdx)
		runtimeIdx := slices.Index(got, otelcRuntimeFile)
		require.Positive(t, runtimeIdx)
		assert.Equal(t, delimIdx-1, runtimeIdx, "runtime file must appear immediately before --args")
	})

	t.Run("go test does not inject runtime file for .go files after delimiters", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, "custom.go"), []byte("package main\n"), 0o644))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, otelcRuntimeFile), []byte("package main\n"), 0o644))

		for _, delim := range []string{"--", "-args", "--args"} {
			got, err := toolexecBuildArgs([]string{"test", delim, "custom.go"}, "/usr/bin/otelc", false)
			require.NoError(t, err)
			assert.NotContains(
				t,
				got,
				otelcRuntimeFile,
				"no runtime file should be injected when .go file is after %s",
				delim,
			)
		}
	})

	t.Run("go build preserves existing delimiter and appends runtime file at end", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, otelcRuntimeFile), []byte("package main\n"), 0o644))

		got, err := toolexecBuildArgs([]string{"build", "--", "main.go"}, "/usr/bin/otelc", false)
		require.NoError(t, err)
		delimIdx := slices.Index(got, "--")
		require.Positive(t, delimIdx)
		runtimeIdx := slices.Index(got, otelcRuntimeFile)
		require.Positive(t, runtimeIdx)
		assert.Greater(t, runtimeIdx, delimIdx, "runtime file should be appended at end for go build --")
	})

	t.Run("go test preserves delimiter-like flag values", func(t *testing.T) {
		for _, val := range []string{"--", "-args", "--args"} {
			dir := t.TempDir()
			t.Chdir(dir)
			require.NoError(t, os.WriteFile(
				filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
			require.NoError(t, os.WriteFile(
				filepath.Join(dir, "main_test.go"), []byte("package main\n"), 0o644))
			require.NoError(t, os.WriteFile(
				filepath.Join(dir, otelcRuntimeFile), []byte("package main\n"), 0o644))

			got, err := toolexecBuildArgs(
				[]string{"test", "main.go", "main_test.go", "-test.run", val},
				"/usr/bin/otelc",
				false,
			)
			require.NoError(t, err)
			runIdx := slices.Index(got, "-test.run")
			require.Positive(t, runIdx)
			require.Equal(t, val, got[runIdx+1], "flag value must immediately follow flag")

			gotWithDelim, err := toolexecBuildArgs(
				[]string{"test", "main.go", "main_test.go", "-test.run", val, "--", "custom.go"},
				"/usr/bin/otelc",
				false,
			)
			require.NoError(t, err)
			runIdx = slices.Index(gotWithDelim, "-test.run")
			require.Positive(t, runIdx)
			require.Equal(t, val, gotWithDelim[runIdx+1], "flag value must immediately follow flag")

			runtimeIdx := slices.Index(gotWithDelim, otelcRuntimeFile)
			require.Positive(t, runtimeIdx)
			assert.Equal(t, slices.Index(gotWithDelim, "main_test.go")+1, runtimeIdx)
		}
	})

	t.Run("propagates the error when the path can't be quoted", func(t *testing.T) {
		_, err := toolexecBuildArgs([]string{"build", "."}, `/home/it's "me"/otelc`, false)
		require.Error(t, err)
	})
}

// chdirWithGoFiles changes into a new temporary directory holding an empty
// file for each of the given slash separated names. The go command only takes
// an argument ending in .go for a file when the file exists.
func chdirWithGoFiles(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		mustWriteFile(t, filepath.Join(dir, filepath.FromSlash(name)), "package p\n")
	}
	t.Chdir(dir)
	return dir
}

func TestLastFileTargetIndex(t *testing.T) {
	chdirWithGoFiles(t, "main.go", "main_test.go", "other.go", "custom.go", "pattern.go")
	assert.Equal(t, 1, lastFileTargetIndex(subcmdBuild, []string{"--", "main.go"}))
	assert.Equal(
		t,
		1,
		lastFileTargetIndex(subcmdTest, []string{"main.go", "main_test.go", "-run", "TestX", "other.go"}),
	)
	assert.Equal(t, -1, lastFileTargetIndex(subcmdTest, []string{"./pkg", "--", "custom.go"}))
	assert.Equal(t, -1, lastFileTargetIndex(subcmdTest, []string{"-run", "pattern.go", "./pkg"}))
}

// runBuildWithToolexec drives buildWithToolexec with the command runner
// stubbed out, returning the argv and env it would have run. The real runner
// must never fire here: its -toolexec target is os.Executable(), which under
// `go test` is the test binary, so it would re-invoke itself without bound.
// toolexecInvocation is the command buildWithToolexec would have run.
type toolexecInvocation struct {
	argv []string
	env  []string
}

func runBuildWithToolexec(t *testing.T, args []string, vendored bool) toolexecInvocation {
	t.Helper()
	return runBuildWithToolexecContext(t.Context(), t, args, vendored)
}

func runBuildWithToolexecContext(ctx context.Context, t *testing.T, args []string, vendored bool) toolexecInvocation {
	t.Helper()

	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv(util.EnvOtelcWorkDir, dir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	var got toolexecInvocation
	original := runBuildCmd
	t.Cleanup(func() { runBuildCmd = original })
	runBuildCmd = func(_ context.Context, gotEnv []string, gotArgs ...string) error {
		got = toolexecInvocation{argv: gotArgs, env: gotEnv}
		return nil
	}

	goCmd := &cli.Command{
		Name:            "go",
		SkipFlagParsing: true,
		Action: func(ctx context.Context, c *cli.Command) error {
			return buildWithToolexec(ctx, c, vendored)
		},
	}
	cmd := &cli.Command{
		Name:     "otelc",
		Flags:    []cli.Flag{&cli.BoolFlag{Name: "debug"}},
		Commands: []*cli.Command{goCmd},
	}
	require.NoError(t, cmd.Run(ctx, append([]string{"otelc"}, args...)))
	return got
}

func TestBuildWithToolexec(t *testing.T) {
	t.Run("runs go without -work and with a -toolexec pointing at this executable", func(t *testing.T) {
		got := runBuildWithToolexec(t, []string{"go", "build", "."}, false)

		require.NotEmpty(t, got.argv)
		assert.Equal(t, "go", got.argv[0])
		assert.Equal(t, "build", got.argv[1])
		assert.NotContains(t, got.argv, "-work")
		assert.Contains(t, strings.Join(got.argv, " "), "-toolexec=")
		assert.Contains(t, strings.Join(got.env, "\n"), util.EnvOtelcWorkDir+"=")
	})

	t.Run("tells nested otelc invocations which locks and work dir it holds", func(t *testing.T) {
		clearNestedBuildEnv(t)
		ctx := contextWithBuildLockHeld(t.Context(), []string{"held.lock"})
		got := runBuildWithToolexecContext(ctx, t, []string{"go", "test", "."}, false)

		assert.Contains(t, got.env, util.EnvOtelcHeldBuildLocks+`=["held.lock"]`)
		assert.Contains(t, got.env,
			util.EnvOtelcParentWorkDirs+"="+encodePathList([]string{canonicalDir(util.GetOtelcWorkDir())}))
	})

	t.Run("keeps the work directory when the root debug flag is set", func(t *testing.T) {
		got := runBuildWithToolexec(t, []string{"--debug", "go", "build", "."}, false)

		assert.Contains(t, got.argv, "-work")
	})

	t.Run("passes -json on the command line when GOFLAGS asked for it", func(t *testing.T) {
		assert.NotContains(t, runBuildWithToolexec(t, []string{"go", "test", "./..."}, false).argv, "-json")

		ctx := ContextWithJSONOutput(t.Context())
		got := runBuildWithToolexecContext(ctx, t, []string{"go", "test", "-json=false", "./..."}, false)

		// A -json=false of the user comes later and still wins.
		require.Contains(t, got.argv, "-json")
		assert.Less(t, slices.Index(got.argv, "-json"), slices.Index(got.argv, "-json=false"))
	})

	t.Run("forwards build flags and neutralizes vendor mode", func(t *testing.T) {
		got := runBuildWithToolexec(t, []string{"go", "build", "-race", "-mod=vendor", "."}, true)

		assert.NotContains(t, got.argv, "-mod=vendor", "vendor mode is rewritten for the instrumented build")
		assert.Contains(t, strings.Join(got.env, "\n"), util.EnvOtelcBuildFlags+"=",
			"context-affecting flags are forwarded to the toolexec child")
	})

	t.Run("leaves GOCACHE to the go command when it is not set", func(t *testing.T) {
		t.Setenv("GOCACHE", "")
		require.NoError(t, os.Unsetenv("GOCACHE"))
		got := runBuildWithToolexec(t, []string{"go", "build", "."}, false)

		for _, e := range got.env {
			assert.False(t, strings.HasPrefix(e, "GOCACHE="),
				"the build must use the go command's default cache, got %q", e)
		}
		assert.NoDirExists(t, util.GetBuildTemp("gocache"))
	})

	t.Run("keeps the GOCACHE the user set", func(t *testing.T) {
		userCache := t.TempDir()
		t.Setenv("GOCACHE", userCache)
		got := runBuildWithToolexec(t, []string{"go", "build", "."}, false)

		var caches []string
		for _, e := range got.env {
			if v, ok := strings.CutPrefix(e, "GOCACHE="); ok {
				caches = append(caches, v)
			}
		}
		assert.Equal(t, []string{userCache}, caches)
	})

	t.Run("returns error when executable path cannot be quoted", func(t *testing.T) {
		ran := false
		originalCmd := runBuildCmd
		t.Cleanup(func() { runBuildCmd = originalCmd })
		runBuildCmd = func(context.Context, []string, ...string) error {
			ran = true
			return nil
		}

		originalExe := executablePath
		t.Cleanup(func() { executablePath = originalExe })
		executablePath = func() (string, error) {
			return `/home/it's "me"/otelc`, nil
		}

		cmd := &cli.Command{
			Name:            "go",
			SkipFlagParsing: true,
			Action: func(ctx context.Context, c *cli.Command) error {
				return buildWithToolexec(ctx, c, false)
			},
		}
		err := cmd.Run(t.Context(), []string{"go", "build", "."})

		require.Error(t, err)
		assert.False(t, ran, "the build must not start when the executable path cannot be quoted")
	})
}

func TestGetPackages(t *testing.T) {
	setupTestModule(t, []string{"cmd", "foo/demo"})

	tests := []struct {
		name             string
		args             []string
		expectedCount    int
		expectedPackages []string
		expectError      bool
	}{
		{
			name:             "single package",
			args:             []string{"-a", "-o", "tmp", "./cmd"},
			expectedCount:    1,
			expectedPackages: []string{"testmodule/cmd"},
			expectError:      false,
		},
		{
			name:             "multiple packages",
			args:             []string{"./cmd", "./foo/demo"},
			expectedCount:    2,
			expectedPackages: []string{"testmodule/cmd", "testmodule/foo/demo"},
			expectError:      false,
		},
		{
			name:             "wildcard pattern",
			args:             []string{"./cmd/..."},
			expectedCount:    1,
			expectedPackages: []string{"testmodule/cmd"},
			expectError:      false,
		},
		{
			name:             "file as a target",
			args:             []string{"./cmd/main.go"},
			expectedCount:    1,
			expectedPackages: []string{pkgload.CommandLineArgumentsPackage},
			expectError:      false,
		},
		{
			name:             "file and pkg mixed targets",
			args:             []string{"./cmd/main.go", "./foo/demo"},
			expectedCount:    0,
			expectedPackages: []string{},
			expectError:      true,
		},
		{
			name:             "default to current directory",
			args:             []string{},
			expectedCount:    1,
			expectedPackages: []string{"testmodule"},
			expectError:      false,
		},
		{
			name:             "current directory explicit",
			args:             []string{"."},
			expectedCount:    1,
			expectedPackages: []string{"testmodule"},
			expectError:      false,
		},
		{
			name:             "nonexistent package mixed with valid",
			args:             []string{"./cmd", "./nonexistent"},
			expectedCount:    1,
			expectedPackages: []string{"testmodule/cmd"},
			expectError:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pkgs, _, err := getBuildPackages(t.Context(), subcmdBuild, tt.args)
			if tt.expectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Len(t, pkgs, tt.expectedCount)

				if tt.expectedPackages != nil {
					pkgIDs := extractPackageIDs(pkgs)
					checkPackages(t, pkgIDs, tt.expectedPackages)
				}
			}
		})
	}
}

func TestGetPackagesWithChangeDirectoryFlag(t *testing.T) {
	tmpDir := t.TempDir()
	appDir := filepath.Join(tmpDir, "app")
	require.NoError(t, os.MkdirAll(appDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(appDir, "go.mod"),
		[]byte("module example.com/app\n\ngo 1.21\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(appDir, "main.go"),
		[]byte("package main\n\nfunc main() {}\n"),
		0o644,
	))
	t.Chdir(tmpDir)

	pkgs, _, err := getBuildPackages(t.Context(), subcmdBuild, []string{"-C", "app", "."})
	require.NoError(t, err)
	require.Len(t, pkgs, 1)
	require.NotNil(t, pkgs[0].Module)
	require.Equal(t, "example.com/app", pkgs[0].Module.Path)
}

func TestGetBuildPackages_TestSubcommandIncludesTestOnlyImports(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, "go.mod"),
		[]byte("module testmodule\n\ngo 1.21\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, "main.go"),
		[]byte("package main\n\nfunc main() {}\n"),
		0o644,
	))
	// Only main_test.go imports helper. A standard library package does not
	// test this, because "testing" imports most of them.
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "helper"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, "helper", "helper.go"),
		[]byte("package helper\n\nfunc Name() string { return \"helper\" }\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, "main_test.go"),
		[]byte("package main\n\nimport (\n\t\"testing\"\n\n\t\"testmodule/helper\"\n)\n\n"+
			"func TestUsesHelper(t *testing.T) { _ = helper.Name() }\n"),
		0o644,
	))
	t.Chdir(tmpDir)

	buildPkgs, _, err := getBuildPackages(t.Context(), subcmdBuild, nil)
	require.NoError(t, err)
	assert.NotContains(t, pkgload.CollectPackageNames(buildPkgs), "testmodule/helper",
		"a build must not resolve names for imports that only appear in _test.go files")

	testBuildPkgs, testAllPkgs, err := getBuildPackages(t.Context(), subcmdTest, nil)
	require.NoError(t, err)
	assert.Contains(t, pkgload.CollectPackageNames(testAllPkgs), "testmodule/helper",
		"otelc go test must resolve real names for imports that only appear in _test.go files")
	for _, pkg := range testBuildPkgs {
		assert.Empty(t, pkg.ForTest,
			"the build packages of a test run must not contain test packages: %s", pkg.ID)
	}
}

func TestGetBuildPackages_TestSubcommandResolvesSubpackageTestOnlyImports(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, "go.mod"),
		[]byte("module testmodule\n\ngo 1.21\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, "main.go"),
		[]byte("package main\n\nimport _ \"testmodule/svc\"\n\nfunc main() {}\n"),
		0o644,
	))
	svcDir := filepath.Join(tmpDir, "svc")
	require.NoError(t, os.MkdirAll(svcDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(svcDir, "svc.go"),
		[]byte("package svc\n\nfunc Hello() string { return \"hello\" }\n"),
		0o644,
	))
	// Only svc_test.go imports helper. A standard library package does not
	// test this, because "testing" imports most of them.
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "helper"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, "helper", "helper.go"),
		[]byte("package helper\n\nfunc Name() string { return \"helper\" }\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(svcDir, "svc_test.go"),
		[]byte("package svc\n\nimport (\n\t\"testing\"\n\n\t\"testmodule/helper\"\n)\n\n"+
			"func TestUsesHelper(t *testing.T) { _ = helper.Name() }\n"),
		0o644,
	))
	t.Chdir(tmpDir)

	// "./..." would select helper itself, so its name would be found without
	// the test variant of svc.
	_, testAllPkgs, err := getBuildPackages(t.Context(), subcmdTest, []string{".", "./svc"})
	require.NoError(t, err)
	assert.Contains(t, pkgload.CollectPackageNames(testAllPkgs), "testmodule/helper",
		"otelc go test must resolve names for imports that only appear in a subpackage's _test.go files")
}

// TestGetBuildPackages_TestSubcommandExcludesExternalTestPackage guards the
// split of a test load. The external test package ("p_test [p.test]") must
// only feed the name table: otelc.runtime.go for it would declare
// "package p_test" next to "p.go" and fail the build with conflicting
// package names.
func TestGetBuildPackages_TestSubcommandExcludesExternalTestPackage(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, "go.mod"),
		[]byte("module testmodule\n\ngo 1.21\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, "p.go"),
		[]byte("package p\n\nfunc F() {}\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, "p_ext_test.go"),
		[]byte("package p_test\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) {}\n"),
		0o644,
	))
	t.Chdir(tmpDir)

	buildPkgs, allPkgs, err := getBuildPackages(t.Context(), subcmdTest, nil)
	require.NoError(t, err)

	// Only the real package builds.
	require.Len(t, buildPkgs, 1)
	assert.Equal(t, "testmodule", buildPkgs[0].PkgPath)
	assert.Equal(t, "p", buildPkgs[0].Name)
	assert.Empty(t, buildPkgs[0].ForTest)

	// The all-packages list still carries the test packages for the name table.
	var externalTestPkg *packages.Package
	for _, pkg := range allPkgs {
		if pkg.Name == "p_test" {
			externalTestPkg = pkg
		}
	}
	require.NotNil(t, externalTestPkg,
		"the all-packages list must keep the external test package: %v", extractPackageIDs(allPkgs))
	assert.NotEmpty(t, externalTestPkg.ForTest)
	assert.Len(t, allPkgs, len(buildPkgs)+2, // the variant and the synthesized test binary
		"unexpected all-packages list: %v", extractPackageIDs(allPkgs))
}

// TestGetBuildPackages_TestOnlyPackage covers a package with only _test.go
// files. Only go test builds it, so only a test load keeps it in the build
// packages. A build that selects only that package still loads, and the go
// command reports the error.
func TestGetBuildPackages_TestOnlyPackage(t *testing.T) {
	tmpDir := t.TempDir()
	mustWriteFile(t, filepath.Join(tmpDir, "go.mod"), "module testmodule\n\ngo 1.21\n")
	mustWriteFile(t, filepath.Join(tmpDir, "app", "main.go"), "package main\n\nfunc main() {}\n")
	mustWriteFile(t, filepath.Join(tmpDir, "onlytest", "main_test.go"),
		"package main_test\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n")
	t.Chdir(tmpDir)

	buildPkgs, allPkgs, err := getBuildPackages(t.Context(), subcmdBuild, []string{"./..."})
	require.NoError(t, err)
	assert.Equal(t, []string{"testmodule/app"}, extractPackageIDs(buildPkgs))
	assert.ElementsMatch(t, []string{"testmodule/app", "testmodule/onlytest"}, extractPackageIDs(allPkgs))

	buildPkgs, _, err = getBuildPackages(t.Context(), subcmdBuild, []string{"./onlytest"})
	require.NoError(t, err)
	assert.Empty(t, buildPkgs)

	testBuildPkgs, _, err := getBuildPackages(t.Context(), subcmdTest, []string{"./..."})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"testmodule/app", "testmodule/onlytest"}, extractPackageIDs(testBuildPkgs))
}

func TestSplitBuildTargets(t *testing.T) {
	chdirWithGoFiles(t, "main.go", "other.go", "foo.go", "extra.go", "custom.go",
		"cmd/main.go", "cmd/util.go", "util/util.go")
	tests := []struct {
		name        string
		subcommand  string
		targets     []string
		pkgTargets  []string
		fileTargets []string
		expectError bool
		wantErr     string
	}{
		{
			name:        "all package targets",
			subcommand:  subcmdBuild,
			targets:     []string{"./cmd", "./foo/demo"},
			pkgTargets:  []string{"./cmd", "./foo/demo"},
			fileTargets: nil,
			expectError: false,
		},
		{
			name:        "all file targets",
			subcommand:  subcmdBuild,
			targets:     []string{"./cmd/main.go", "./cmd/util.go"},
			pkgTargets:  nil,
			fileTargets: []string{"./cmd/main.go", "./cmd/util.go"},
			expectError: false,
		},
		{
			name:        "all file targets from different directories fails",
			subcommand:  subcmdBuild,
			targets:     []string{"./cmd/main.go", "./util/util.go"},
			expectError: true,
			wantErr:     "named files must all be in one directory",
		},
		{
			name:        "mixed package and file targets fails",
			subcommand:  subcmdBuild,
			targets:     []string{"./cmd/main.go", "./foo/demo"},
			expectError: true,
			wantErr:     "cannot mix .go files and packages",
		},
		{
			name:        "go build -o flag requires a value",
			subcommand:  subcmdBuild,
			targets:     []string{"./pkg", "-o"},
			expectError: true,
			wantErr:     `flag "-o" requires a value`,
		},
		{
			name:        "go build -- does not stop file scanning",
			subcommand:  subcmdBuild,
			targets:     []string{"--", "main.go"},
			fileTargets: []string{"main.go"},
			expectError: false,
		},
		{
			name:        "go build -- does not stop package scanning",
			subcommand:  subcmdBuild,
			targets:     []string{"--", "./pkg"},
			pkgTargets:  []string{"./pkg"},
			expectError: false,
		},
		{
			name:        "go build -o out -- ./pkg preserves package",
			subcommand:  subcmdBuild,
			targets:     []string{"-o", "out", "--", "./pkg"},
			pkgTargets:  []string{"./pkg"},
			expectError: false,
		},
		{
			name:        "go build main.go -- other.go scans both files",
			subcommand:  subcmdBuild,
			targets:     []string{"main.go", "--", "other.go"},
			fileTargets: []string{"main.go", "other.go"},
			expectError: false,
		},
		{
			name:        "go build -- cannot mix package and file",
			subcommand:  subcmdBuild,
			targets:     []string{"./pkg", "--", "main.go"},
			expectError: true,
			wantErr:     "cannot mix .go files and packages",
		},
		{
			name:        "go build -- treats dash-prefixed argument as positional target",
			subcommand:  subcmdBuild,
			targets:     []string{"--", "-weird-target"},
			pkgTargets:  []string{"-weird-target"},
			expectError: false,
		},
		{
			name:        "go install -- treats dash-prefixed argument as positional target",
			subcommand:  subcmdInstall,
			targets:     []string{"--", "-weird-target"},
			pkgTargets:  []string{"-weird-target"},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pkgTargets, fileTargets, err := splitBuildTargets(tt.subcommand, tt.targets)
			if tt.expectError {
				require.Error(t, err)
				if tt.wantErr != "" {
					require.ErrorContains(t, err, tt.wantErr)
				}
				assert.Nil(t, pkgTargets)
				assert.Nil(t, fileTargets)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.pkgTargets, pkgTargets)
				assert.Equal(t, tt.fileTargets, fileTargets)
			}
		})
	}

	t.Run("flags requiring values fail when value is missing", func(t *testing.T) {
		for _, flag := range []string{
			"-run", "-exec", "-test.run", "--test.run",
			"-test.timeout", "-test.bench", "-test.count",
		} {
			_, _, err := splitBuildTargets(subcmdTest, []string{flag})
			require.ErrorContains(t, err, "requires a value")
		}
	})

	t.Run("supported test flags do not consume packages", func(t *testing.T) {
		flags := []string{
			"-run", "--run", "-test.run", "--test.run",
			"-test.bench", "-test.timeout", "-test.count",
			"-test.cpu", "-test.benchtime", "-vet", "-exec",
		}
		for _, flag := range flags {
			// separated flag value before package
			pkgs, files, err := splitBuildTargets(subcmdTest, []string{flag, "val", "./pkg"})
			require.NoError(t, err)
			assert.Equal(t, []string{"./pkg"}, pkgs)
			assert.Empty(t, files)

			// joined flag value before package
			pkgs, files, err = splitBuildTargets(subcmdTest, []string{flag + "=val", "./pkg"})
			require.NoError(t, err)
			assert.Equal(t, []string{"./pkg"}, pkgs)
			assert.Empty(t, files)

			// package before separated flag
			pkgs, files, err = splitBuildTargets(subcmdTest, []string{"./pkg", flag, "val"})
			require.NoError(t, err)
			assert.Equal(t, []string{"./pkg"}, pkgs)
			assert.Empty(t, files)
		}
	})

	t.Run("boolean test flags do not consume following argument", func(t *testing.T) {
		for _, flag := range []string{"-test.v", "--test.v", "-test.short"} {
			pkgs, files, err := splitBuildTargets(subcmdTest, []string{flag, "./pkg"})
			require.NoError(t, err)
			assert.Equal(t, []string{"./pkg"}, pkgs)
			assert.Empty(t, files)
		}
		pkgs, files, err := splitBuildTargets(subcmdTest, []string{"-test.v=true", "./pkg"})
		require.NoError(t, err)
		assert.Equal(t, []string{"./pkg"}, pkgs)
		assert.Empty(t, files)
	})

	t.Run("unknown test flags terminate package discovery", func(t *testing.T) {
		// package before unknown flag is captured; following value is not a package
		pkgs, files, err := splitBuildTargets(subcmdTest, []string{"./pkg", "-custom", "value"})
		require.NoError(t, err)
		assert.Equal(t, []string{"./pkg"}, pkgs)
		assert.Empty(t, files)

		// package before unknown joined flag is captured
		pkgs, files, err = splitBuildTargets(subcmdTest, []string{"./pkg", "-custom=value"})
		require.NoError(t, err)
		assert.Equal(t, []string{"./pkg"}, pkgs)
		assert.Empty(t, files)

		// unknown flag before package closes package discovery: ./pkg is treated as test binary arg
		pkgs, files, err = splitBuildTargets(subcmdTest, []string{"-custom", "value", "./pkg"})
		require.NoError(t, err)
		assert.Empty(t, pkgs)
		assert.Empty(t, files)

		// unknown joined flag before package closes package discovery
		pkgs, files, err = splitBuildTargets(subcmdTest, []string{"-custom=value", "./pkg"})
		require.NoError(t, err)
		assert.Empty(t, pkgs)
		assert.Empty(t, files)

		// unknown flag followed by delimiter
		pkgs, files, err = splitBuildTargets(subcmdTest, []string{"./pkg", "-custom", "--", "./other"})
		require.NoError(t, err)
		assert.Equal(t, []string{"./pkg"}, pkgs)
		assert.Empty(t, files)

		// unsupported -test.* aliases are unknown flags and close package discovery
		for _, flag := range []string{"-test.exec", "-test.vet", "-test.unknown"} {
			pkgs, files, err = splitBuildTargets(subcmdTest, []string{flag, "val", "./pkg"})
			require.NoError(t, err)
			assert.Empty(t, pkgs)
			assert.Empty(t, files)
		}
	})

	t.Run("test delimiters stop target scanning", func(t *testing.T) {
		delims := []string{"--", "-args", "--args"}
		for _, delim := range delims {
			// package before delimiter, test-binary args after
			pkgs, files, err := splitBuildTargets(subcmdTest, []string{
				"./pkg", delim, "other", "./other/pkg", "foo.go", "-test.run", "val",
			})
			require.NoError(t, err)
			assert.Equal(t, []string{"./pkg"}, pkgs)
			assert.Empty(t, files)

			// no explicit package before delimiter
			pkgs, files, err = splitBuildTargets(subcmdTest, []string{delim, "custom", "foo.go"})
			require.NoError(t, err)
			assert.Empty(t, pkgs)
			assert.Empty(t, files)

			// empty delimiter alone
			pkgs, files, err = splitBuildTargets(subcmdTest, []string{delim})
			require.NoError(t, err)
			assert.Empty(t, pkgs)
			assert.Empty(t, files)

			// files before delimiter, extra after
			pkgs, files, err = splitBuildTargets(subcmdTest, []string{
				"./cmd/main.go", "./cmd/util.go", delim, "extra.go",
			})
			require.NoError(t, err)
			assert.Empty(t, pkgs)
			assert.Equal(t, []string{"./cmd/main.go", "./cmd/util.go"}, files)

			// package before, file after succeeds (not mixed)
			pkgs, files, err = splitBuildTargets(subcmdTest, []string{"./pkg", delim, "main.go"})
			require.NoError(t, err)
			assert.Equal(t, []string{"./pkg"}, pkgs)
			assert.Empty(t, files)

			// file before, package after succeeds (not mixed)
			pkgs, files, err = splitBuildTargets(subcmdTest, []string{"./cmd/main.go", delim, "./pkg"})
			require.NoError(t, err)
			assert.Empty(t, pkgs)
			assert.Equal(t, []string{"./cmd/main.go"}, files)

			// file before, file in different directory after succeeds
			pkgs, files, err = splitBuildTargets(subcmdTest, []string{
				"./cmd/main.go", delim, "./util/util.go",
			})
			require.NoError(t, err)
			assert.Empty(t, pkgs)
			assert.Equal(t, []string{"./cmd/main.go"}, files)
		}

		// mixed package and file before delimiter still fails
		_, _, err := splitBuildTargets(subcmdTest, []string{
			"./cmd/main.go", "./pkg", "--", "custom",
		})
		require.ErrorContains(t, err, "cannot mix .go files and packages")

		// multiple file targets in different dirs before delimiter still fails
		_, _, err = splitBuildTargets(subcmdTest, []string{
			"./cmd/main.go", "./util/util.go", "--", "custom",
		})
		require.ErrorContains(t, err, "named files must all be in one directory")
	})

	t.Run("repeated delimiters and delimiter flag values", func(t *testing.T) {
		for _, delim1 := range []string{"--", "-args", "--args"} {
			for _, delim2 := range []string{"--", "-args", "--args"} {
				pkgs, files, err := splitBuildTargets(subcmdTest, []string{
					"./pkg", delim1, delim2, "custom",
				})
				require.NoError(t, err)
				assert.Equal(t, []string{"./pkg"}, pkgs)
				assert.Empty(t, files)
			}
		}

		// delimiter used as flag value does not stop scanning
		for _, val := range []string{"--", "-args", "--args"} {
			pkgs, files, err := splitBuildTargets(subcmdTest, []string{"-test.run", val, "./pkg"})
			require.NoError(t, err)
			assert.Equal(t, []string{"./pkg"}, pkgs)
			assert.Empty(t, files)
		}
	})

	t.Run(
		"known flag ends the package list",
		func(t *testing.T) {
			pkgs, files, err := splitBuildTargets(subcmdTest, []string{"./pkg", "-run", "TestX", "./other"})
			require.NoError(t, err)
			assert.Equal(t, []string{"./pkg"}, pkgs)
			assert.Empty(t, files)

			pkgs, files, err = splitBuildTargets(subcmdTest, []string{"fmt", "-run", "TestX", "math"})
			require.NoError(t, err)
			assert.Equal(t, []string{"fmt"}, pkgs)
			assert.Empty(t, files)

			pkgs, files, err = splitBuildTargets(subcmdTest, []string{
				"./pkg", "-run", "TestX", "math", "-race", "-mod=vendor", "-tags=x", "./other",
			})
			require.NoError(t, err)
			assert.Equal(t, []string{"./pkg"}, pkgs)
			assert.Empty(t, files)
		},
	)

	t.Run(
		"unknown flag closes package discovery and trailing positional becomes test argv",
		func(t *testing.T) {
			pkgs, files, err := splitBuildTargets(subcmdTest, []string{
				"./pkg", "-custom=x", "positional", "-race", "-mod=vendor", "-tags=x", "./other",
			})
			require.NoError(t, err)
			assert.Equal(t, []string{"./pkg"}, pkgs)
			assert.Empty(t, files)
		},
	)
}

func extractPackageIDs(pkgs []*packages.Package) []string {
	ids := make([]string, len(pkgs))
	for i, pkg := range pkgs {
		ids[i] = pkg.ID
	}
	return ids
}

// checkPackages verifies all expected strings are found in the packages.
func checkPackages(t *testing.T, pkgs, expectedPkgs []string) {
	t.Helper()
	if len(pkgs) == 0 {
		t.Fatal("No packages to check")
	}

	for _, exp := range expectedPkgs {
		if !slices.ContainsFunc(pkgs, func(pkg string) bool { return strings.Contains(pkg, exp) }) {
			t.Errorf("Expected package containing %q not found in %v", exp, pkgs)
		}
	}
}

// setupTestModule creates a temporary Go module with the given subdirectories.
// Each subdirectory will contain a simple main.go file.
func setupTestModule(t *testing.T, subDirs []string) {
	t.Helper()

	tmpDir := t.TempDir()

	for _, dir := range subDirs {
		fullPath := filepath.Join(tmpDir, dir)
		if err := os.MkdirAll(fullPath, 0o755); err != nil {
			t.Fatalf("Failed to create dir %s: %v", fullPath, err)
		}

		goFile := filepath.Join(fullPath, "main.go")
		if err := os.WriteFile(goFile, []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
			t.Fatalf("Failed to create Go file %s: %v", goFile, err)
		}
	}

	goModPath := filepath.Join(tmpDir, "go.mod")
	if err := os.WriteFile(goModPath, []byte("module testmodule\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatalf("Failed to create go.mod: %v", err)
	}

	mainGoPath := filepath.Join(tmpDir, "main.go")
	if err := os.WriteFile(mainGoPath, []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("Failed to create main.go: %v", err)
	}

	t.Chdir(tmpDir)
}

func TestRootModulePaths(t *testing.T) {
	tmpDir := t.TempDir()
	appDir := filepath.Join(tmpDir, "app")
	require.NoError(t, os.MkdirAll(appDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(tmpDir, "go.mod"),
		[]byte("module example.com/app\n\ngo 1.25\n"),
		0o644,
	))
	t.Chdir(tmpDir)
	mainFile := filepath.Join(appDir, "main.go")
	require.NoError(t, os.WriteFile(mainFile, []byte("package main\n\nfunc main() {}\n"), 0o644))

	got, err := rootModulePaths(t.Context(), []*packages.Package{
		{PkgPath: "example.com/direct", Module: &packages.Module{Path: "example.com/direct"}},
		{PkgPath: pkgload.CommandLineArgumentsPackage, GoFiles: []string{mainFile}},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"example.com/app", "example.com/direct"}, got)
}

func TestExtractBuildFlags(t *testing.T) {
	tests := []struct {
		name       string
		subcommand string
		args       []string
		expected   []string
	}{
		{
			name:     "no build flags",
			args:     []string{"build", "-o", "output", "./..."},
			expected: nil,
		},
		{
			name:     "tags with equals",
			args:     []string{"build", "-tags=integration,e2e", "./..."},
			expected: []string{"-tags=integration,e2e"},
		},
		{
			name:     "tags with space separator",
			args:     []string{"build", "-tags", "integration,e2e", "./..."},
			expected: []string{"-tags", "integration,e2e"},
		},
		{
			name:     "tags with spaces in value",
			args:     []string{"build", "-tags", "foo bar", "./..."},
			expected: []string{"-tags", "foo bar"},
		},
		{
			name:     "race flag",
			args:     []string{"build", "-race", "./..."},
			expected: []string{"-race"},
		},
		{
			name:     "trimpath flag",
			args:     []string{"build", "-trimpath", "./..."},
			expected: []string{"-trimpath"},
		},
		{
			name:     "trimpath false",
			args:     []string{"build", "-trimpath=false", "./..."},
			expected: []string{"-trimpath=false"},
		},
		{
			name:     "mod flag",
			args:     []string{"build", "-mod=vendor", "./..."},
			expected: []string{"-mod=vendor"},
		},
		{
			name:     "multiple flags",
			args:     []string{"build", "-tags=foo", "-race", "-mod=vendor", "./..."},
			expected: []string{"-tags=foo", "-mod=vendor", "-race"}, // value flags first, then sorted bool flags
		},
		{
			name:     "mixed format",
			args:     []string{"build", "-tags", "foo", "-mod=readonly", "-cover", "./..."},
			expected: []string{"-tags", "foo", "-mod=readonly", "-cover"}, // value flags first, then sorted bool flags
		},
		{
			name:     "ignores non-context flags",
			args:     []string{"build", "-v", "-x", "-tags=foo", "-o", "output", "./..."},
			expected: []string{"-tags=foo"},
		},
		{
			name:     "modfile flag",
			args:     []string{"build", "-modfile=go.custom.mod", "./..."},
			expected: []string{"-modfile=go.custom.mod"},
		},
		{
			name:     "modfile with spaces in path",
			args:     []string{"build", "-modfile", "path with spaces/go.mod", "./..."},
			expected: []string{"-modfile", "path with spaces/go.mod"},
		},
		{
			name:     "change directory flag",
			args:     []string{"build", "-C", "app", "./..."},
			expected: []string{"-C", "app"},
		},
		{
			name:     "overlay flag",
			args:     []string{"build", "-overlay=overlay.json", "./..."},
			expected: []string{"-overlay=overlay.json"},
		},
		{
			name:     "race=true is normalized",
			args:     []string{"build", "-race=true", "./..."},
			expected: []string{"-race"},
		},
		{
			name:     "race=false is excluded",
			args:     []string{"build", "-race=false", "./..."},
			expected: []string{"-race=false"},
		},
		{
			name:     "cover=true is normalized",
			args:     []string{"build", "-cover=true", "./..."},
			expected: []string{"-cover"},
		},
		{
			name:     "mixed bool formats",
			args:     []string{"build", "-race=true", "-cover", "-msan=false", "./..."},
			expected: []string{"-cover", "-msan=false", "-race"}, // sorted alphabetically
		},
		{
			name:     "race=1 is truthy",
			args:     []string{"build", "-race=1", "./..."},
			expected: []string{"-race"},
		},
		{
			name:     "race=T is truthy",
			args:     []string{"build", "-race=T", "./..."},
			expected: []string{"-race"},
		},
		{
			name:     "race=TRUE is truthy",
			args:     []string{"build", "-race=TRUE", "./..."},
			expected: []string{"-race"},
		},
		{
			name:     "cover=True is truthy",
			args:     []string{"build", "-cover=True", "./..."},
			expected: []string{"-cover"},
		},
		{
			name:     "race=0 is falsy",
			args:     []string{"build", "-race=0", "./..."},
			expected: []string{"-race=false"},
		},
		{
			name:     "race=f is falsy",
			args:     []string{"build", "-race=f", "./..."},
			expected: []string{"-race=false"},
		},
		{
			name:     "race=FALSE is falsy",
			args:     []string{"build", "-race=FALSE", "./..."},
			expected: []string{"-race=false"},
		},
		{
			name:     "race=invalid is skipped",
			args:     []string{"build", "-race=invalid", "./..."},
			expected: nil,
		},
		// Override behavior tests - last value wins
		{
			name:     "race then race=false - false wins",
			args:     []string{"build", "-race", "-race=false", "./..."},
			expected: []string{"-race=false"},
		},
		{
			name:     "race=false then race - true wins",
			args:     []string{"build", "-race=false", "-race", "./..."},
			expected: []string{"-race"},
		},
		{
			name:     "race=true then race=false - false wins",
			args:     []string{"build", "-race=true", "-race=false", "./..."},
			expected: []string{"-race=false"},
		},
		{
			name:     "multiple overrides - last wins",
			args:     []string{"build", "-race", "-race=false", "-race=true", "-race=0", "./..."},
			expected: []string{"-race=false"}, // Last is -race=0 which is false
		},
		{
			name:     "cover disabled then enabled with tags",
			args:     []string{"build", "-cover=false", "-tags=foo", "-cover", "./..."},
			expected: []string{"-tags=foo", "-cover"}, // value flags first, then bool
		},
		{
			name:     "joined patterned gcflags",
			args:     []string{"-gcflags=all=-N -l", "./..."},
			expected: []string{"-gcflags=all=-N -l"},
		},
		{
			name:     "separated patterned gcflags",
			args:     []string{"-gcflags", "all=-N -l", "./..."},
			expected: []string{"-gcflags", "all=-N -l"},
		},
		{
			name:     "joined unpatterned gcflags",
			args:     []string{"-gcflags=-N -l", "./..."},
			expected: nil,
		},
		{
			name:     "separated unpatterned gcflags",
			args:     []string{"-gcflags", "-N -l", "./..."},
			expected: nil,
		},
		{
			name:     "empty gcflags",
			args:     []string{"-gcflags=", "./..."},
			expected: nil,
		},
		{
			name:     "double dash patterned gcflags",
			args:     []string{"--gcflags=all=-l", "./..."},
			expected: []string{"--gcflags=all=-l"},
		},
		{
			name:     "repeated gcflags keep patterned values in order",
			args:     []string{"-gcflags=all=-N -l", "-gcflags=-l", "-gcflags", "std=-l", "./..."},
			expected: []string{"-gcflags=all=-N -l", "-gcflags", "std=-l"},
		},
		{
			name:     "gcflags mixed with tags keep order",
			args:     []string{"-tags=foo", "-gcflags", "all=-N -l", "-tags", "bar", "-gcflags=std=-l", "./..."},
			expected: []string{"-tags=foo", "-gcflags", "all=-N -l", "-tags", "bar", "-gcflags=std=-l"},
		},
		{
			name:       "patterned gcflags in go test",
			subcommand: subcmdTest,
			args:       []string{"-gcflags=all=-N -l", "./pkg"},
			expected:   []string{"-gcflags=all=-N -l"},
		},
		{
			name:     "covermode and coverpkg are forwarded",
			args:     []string{"-cover", "-covermode", "atomic", "-coverpkg=./...", "./cmd"},
			expected: []string{"-covermode", "atomic", "-coverpkg=./...", "-cover"},
		},
		{
			name:     "covermode re-enables coverage after cover=false",
			args:     []string{"-cover=false", "-covermode=atomic", "./cmd"},
			expected: []string{"-covermode=atomic", "-cover"},
		},
		{
			name:     "cover=false overrides earlier covermode",
			args:     []string{"-covermode=atomic", "-cover=false", "./cmd"},
			expected: []string{"-covermode=atomic", "-cover=false"},
		},
		{
			name:     "dangling covermode without value does not enable cover",
			args:     []string{"-covermode"},
			expected: nil,
		},
		// go test tail preservation tests
		{
			name:       "test delimiter dash-dash ignores tags in tail",
			subcommand: subcmdTest,
			args:       []string{"./pkg", "--", "-tags=integration"},
			expected:   nil,
		},
		{
			name:       "test delimiter dash-dash ignores race in tail",
			subcommand: subcmdTest,
			args:       []string{"./pkg", "--", "-race"},
			expected:   nil,
		},
		{
			name:       "test delimiter -args ignores tags in tail",
			subcommand: subcmdTest,
			args:       []string{"./pkg", "-args", "-tags=integration"},
			expected:   nil,
		},
		{
			name:       "test delimiter --args ignores tags in tail",
			subcommand: subcmdTest,
			args:       []string{"./pkg", "--args", "-tags=integration"},
			expected:   nil,
		},
		// go test flag values resembling build flags
		{
			name:       "test flag value -test.run does not extract tags",
			subcommand: subcmdTest,
			args:       []string{"-test.run", "-tags=integration", "./pkg"},
			expected:   nil,
		},
		{
			name:       "test flag value -run does not extract tags",
			subcommand: subcmdTest,
			args:       []string{"-run", "-tags=integration", "./pkg"},
			expected:   nil,
		},
		{
			name:       "genuine build flags in go test are extracted",
			subcommand: subcmdTest,
			args:       []string{"-tags=integration", "./pkg"},
			expected:   []string{"-tags=integration"},
		},
		{
			name:       "genuine separated build flags in go test are extracted",
			subcommand: subcmdTest,
			args:       []string{"-tags", "integration", "./pkg"},
			expected:   []string{"-tags", "integration"},
		},
		{
			name:       "genuine bool build flag in go test is extracted",
			subcommand: subcmdTest,
			args:       []string{"-race", "./pkg"},
			expected:   []string{"-race"},
		},
		{
			name:       "test-binary positional tail after unknown flag ignores subsequent build-looking flags",
			subcommand: subcmdTest,
			args:       []string{"./pkg", "-custom=x", "positional", "-tags=integration"},
			expected:   nil,
		},
		{
			name:       "test-binary positional tail after unknown flag ignores build and boolean flags",
			subcommand: subcmdTest,
			args:       []string{"./pkg", "-custom=x", "positional", "-race", "-mod=vendor", "-tags=x", "./other"},
			expected:   nil,
		},
		{
			name:       "joined unknown flag followed by positional ignores build flags",
			subcommand: subcmdTest,
			args:       []string{"./pkg", "-custom=x", "positional", "-mod=vendor"},
			expected:   nil,
		},
		{
			name:       "build-like flags after a positional tail are preserved",
			subcommand: subcmdTest,
			args:       []string{"./pkg", "-run", "TestX", "math", "-tags=integration"},
			expected:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subcmd := tt.subcommand
			if subcmd == "" {
				subcmd = subcmdBuild
			}
			result := extractBuildFlags(subcmd, tt.args)
			if !slices.Equal(result, tt.expected) {
				t.Errorf("extractBuildFlags(%q, %v) = %v, expected %v", subcmd, tt.args, result, tt.expected)
			}
		})
	}
}

func TestAddBuildFlags(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{name: "without change directory", args: []string{"."}, want: []string{"-work", "-toolexec=x", "."}},
		{
			name: "separate change directory",
			args: []string{"-C", "app", "."},
			want: []string{"-C", "app", "-work", "-toolexec=x", "."},
		},
		{
			name: "joined change directory",
			args: []string{"-C=app", "."},
			want: []string{"-C=app", "-work", "-toolexec=x", "."},
		},
		{
			name: "separate double-dash change directory",
			args: []string{"--C", "app", "."},
			want: []string{"--C", "app", "-work", "-toolexec=x", "."},
		},
		{
			name: "joined double-dash change directory",
			args: []string{"--C=app", "."},
			want: []string{"--C=app", "-work", "-toolexec=x", "."},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, addBuildFlags(tt.args, "-work", "-toolexec=x"))
		})
	}
}

func TestLeadingDirFlag(t *testing.T) {
	tests := []struct {
		name string
		args []string
		dir  string
		n    int
	}{
		{name: "no args", args: nil},
		{name: "without change directory", args: []string{"."}},
		{name: "change directory after another flag", args: []string{"-v", "-C", "app", "."}},
		{name: "separate change directory without a value", args: []string{"-C"}},
		{name: "separate change directory", args: []string{"-C", "app", "."}, dir: "app", n: 2},
		{name: "joined change directory", args: []string{"-C=app", "."}, dir: "app", n: 1},
		{name: "separate double-dash change directory", args: []string{"--C", "app", "."}, dir: "app", n: 2},
		{name: "joined double-dash change directory", args: []string{"--C=app", "."}, dir: "app", n: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, n := leadingDirFlag(tt.args)
			assert.Equal(t, tt.dir, dir)
			assert.Equal(t, tt.n, n)
		})
	}
}

func TestIsSetup(t *testing.T) {
	// isSetup is currently a stub that always reports false.
	assert.False(t, isSetup())
}

// TestSetupPhaseLogDelegators exercises the thin slog delegators on SetupPhase.
// They must forward to the underlying logger without panicking.
func TestSetupPhaseLogDelegators(t *testing.T) {
	sp := newTestSetupPhase()
	assert.NotPanics(t, func() {
		sp.Info("info", "k", "v")
		sp.Warn("warn", "k", "v")
		sp.Error("error", "k", "v")
		sp.Debug("debug", "k", "v")
	})
}

func TestGenerateRuntimePerPackageSkipsPackagesWithoutFiles(t *testing.T) {
	sp := newTestSetupPhase()

	// A package without Go files or a directory must be skipped without error.
	pkgs := []*packages.Package{{PkgPath: "example.com/empty"}}
	err := sp.generateRuntimePerPackage(t.Context(), pkgs, []*rule.InstRuleSet{})
	require.NoError(t, err)
}

// TestGenerateRuntimePerPackageWritesTestOnlyPackage covers a package with only
// _test.go files. It has no GoFiles, and its test binary links the hook
// packages only through its runtime file.
func TestGenerateRuntimePerPackageWritesTestOnlyPackage(t *testing.T) {
	sp := newTestSetupPhase()

	tmpDir := t.TempDir()
	appDir := filepath.Join(tmpDir, "app")
	pkgDir := filepath.Join(appDir, "testonly")
	hooksDir := filepath.Join(appDir, "hooks")

	mustWriteFile(t, filepath.Join(appDir, "go.mod"), "module example.com/app\n\ngo 1.25.0\n")
	mustWriteFile(t, filepath.Join(pkgDir, "testonly_test.go"), "package testonly\n")
	mustWriteFile(t, filepath.Join(hooksDir, "hooks.go"), "package hooks\n")
	sp.buildFlags = []string{"-C", appDir}

	pkgs := []*packages.Package{{PkgPath: "example.com/app/testonly", Name: "testonly", Dir: pkgDir}}

	rset := newTestRuleSet(
		"example.com/app/lib",
		[]*rule.InstFuncRule{newTestFuncRule("example.com/app/hooks", "example.com/app/lib")},
		nil,
	)
	require.NoError(t, sp.generateRuntimePerPackage(t.Context(), pkgs, []*rule.InstRuleSet{rset}))

	generated, err := os.ReadFile(filepath.Join(pkgDir, otelcRuntimeFile))
	require.NoError(t, err)
	assert.Contains(t, string(generated), "package testonly")
	assert.Contains(t, string(generated), `_ "example.com/app/hooks"`)
}

// TestGenerateRuntimePerPackageSkipsSelfImport covers the import path reaching
// addDeps for each selected package. A hook package in the application module
// is selected by `otelc go test ./...` and must not import itself.
func TestGenerateRuntimePerPackageSkipsSelfImport(t *testing.T) {
	sp := newTestSetupPhase()

	tmpDir := t.TempDir()
	appDir := filepath.Join(tmpDir, "app")
	hooksDir := filepath.Join(appDir, "hooks")
	mustWriteFile(t, filepath.Join(appDir, "answer.go"), "package app\n")
	mustWriteFile(t, filepath.Join(hooksDir, "hooks.go"), "package hooks\n")
	mustWriteFile(t, filepath.Join(appDir, "go.mod"), "module example.com/app\n\ngo 1.25.0\n")
	sp.buildFlags = []string{"-C", appDir}

	pkgs := []*packages.Package{
		{
			PkgPath: "example.com/app",
			Name:    "app",
			GoFiles: []string{filepath.Join(appDir, "answer.go")},
		},
		{
			PkgPath: "example.com/app/hooks",
			Name:    "hooks",
			GoFiles: []string{filepath.Join(hooksDir, "hooks.go")},
		},
	}

	rset := newTestRuleSet(
		"example.com/app",
		[]*rule.InstFuncRule{newTestFuncRule("example.com/app/hooks", "example.com/app")},
		nil,
	)
	require.NoError(t, sp.generateRuntimePerPackage(t.Context(), pkgs, []*rule.InstRuleSet{rset}))

	// The instrumented package still gets the hook import.
	generated, err := os.ReadFile(filepath.Join(appDir, otelcRuntimeFile))
	require.NoError(t, err)
	assert.Contains(t, string(generated), `_ "example.com/app/hooks"`)

	// The hook package has nothing left to import, so no file is written.
	assert.NoFileExists(t, filepath.Join(hooksDir, otelcRuntimeFile))
}

// TestGenerateRuntimePerPackageSkipsSelfImportForFileTargets verifies that a hook
// package does not import itself when the build names files instead of packages.
// A file target loads one synthetic "command-line-arguments" package, so the real
// import path must come from the module that owns the directory.
func TestGenerateRuntimePerPackageSkipsSelfImportForFileTargets(t *testing.T) {
	moduleDir := t.TempDir()
	sp := newTestSetupPhase()
	sp.buildFlags = []string{"-C", moduleDir}
	t.Setenv(util.EnvOtelcWorkDir, moduleDir)
	t.Setenv(util.EnvOtelcDebug, "1")
	hooksDir := filepath.Join(moduleDir, "hooks")
	externalHooksDir := filepath.Join(moduleDir, "external-hooks")

	mustWriteFile(t, filepath.Join(moduleDir, "go.mod"), `module example.com/app

	go 1.25.0

	require example.com/hooks v0.0.0

	replace example.com/hooks => ./external-hooks
	`)
	mustWriteFile(t, filepath.Join(moduleDir, "answer.go"), "package app\n")
	mustWriteFile(t, filepath.Join(hooksDir, "hooks.go"), "package hooks\n")
	mustWriteFile(t, filepath.Join(externalHooksDir, "go.mod"), "module example.com/hooks\n\ngo 1.25.0\n")
	mustWriteFile(t, filepath.Join(externalHooksDir, "hooks.go"), "package hooks\n")

	pkgs := []*packages.Package{
		{
			PkgPath: pkgload.CommandLineArgumentsPackage,
			Name:    "hooks",
			GoFiles: []string{filepath.Join(hooksDir, "hooks.go")},
		},
	}

	rset := newTestRuleSet(
		"example.com/app",
		[]*rule.InstFuncRule{newTestFuncRule("example.com/app/hooks", "example.com/app")},
		nil,
	)
	require.NoError(t, sp.generateRuntimePerPackage(t.Context(), pkgs, []*rule.InstRuleSet{rset}))

	// A skip for any other reason also writes no file, so assert the resolved path too.
	assert.Equal(t, "example.com/app/hooks", sp.runtimeImportPath(t.Context(), pkgs[0], hooksDir))
	assert.NoFileExists(t, filepath.Join(hooksDir, otelcRuntimeFile))

	// A file target keeps the compiler's synthetic package path for artifacts,
	// even though setup resolves the real import path for self-import checks.
	appPackage := &packages.Package{
		PkgPath: pkgload.CommandLineArgumentsPackage,
		Name:    "app",
		GoFiles: []string{filepath.Join(moduleDir, "answer.go")},
	}
	externalRule := newTestRuleSet(
		"example.com/app",
		[]*rule.InstFuncRule{newTestFuncRule("example.com/hooks", "example.com/app")},
		nil,
	)
	require.NoError(
		t,
		sp.generateRuntimePerPackage(t.Context(), []*packages.Package{appPackage}, []*rule.InstRuleSet{externalRule}),
	)
	assert.FileExists(t, filepath.Join(setupDebugDir(pkgload.CommandLineArgumentsPackage), otelcRuntimeFile+".diff"))
}

// TestRuntimeImportPathFallsBackWhenResolveFails verifies that a file target
// whose directory cannot be resolved to a real import path falls back to the
// synthetic "command-line-arguments" path instead of failing the build.
func TestRuntimeImportPathFallsBackWhenResolveFails(t *testing.T) {
	sp := newTestSetupPhase()
	pkg := &packages.Package{PkgPath: pkgload.CommandLineArgumentsPackage}
	nonExistentDir := filepath.Join(t.TempDir(), "nonexistent")

	assert.Equal(t, pkgload.CommandLineArgumentsPackage, sp.runtimeImportPath(t.Context(), pkg, nonExistentDir))
}

// TestRuntimeImportPathUsesBuildFlags loads a file target the way setup does and
// checks that the import path lookup sees the same build as getBuildPackages.
func TestRuntimeImportPathUsesBuildFlags(t *testing.T) {
	tests := []struct {
		name     string
		hooksSrc string
		args     func(t *testing.T, moduleDir string) []string
		want     string
	}{
		{
			name:     "build tags",
			hooksSrc: "//go:build foo\n\npackage hooks\n",
			args: func(_ *testing.T, moduleDir string) []string {
				return []string{"-C", moduleDir, "-tags", "foo", "hooks/hooks.go"}
			},
			want: "example.com/app/hooks",
		},
		{
			// A relative -modfile resolves against the -C directory of the build.
			name:     "relative modfile",
			hooksSrc: "package hooks\n",
			args: func(_ *testing.T, moduleDir string) []string {
				return []string{"-C", moduleDir, "-modfile", "alt.mod", "hooks/hooks.go"}
			},
			want: "example.com/alt/hooks",
		},
		{
			name:     "symlinked build directory",
			hooksSrc: "package hooks\n",
			args: func(t *testing.T, moduleDir string) []string {
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(moduleDir, link); err != nil {
					t.Skipf("cannot create symlink: %v", err)
				}
				return []string{"-C", link, "hooks/hooks.go"}
			},
			want: "example.com/app/hooks",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			moduleDir := t.TempDir()
			mustWriteFile(t, filepath.Join(moduleDir, "go.mod"), "module example.com/app\n\ngo 1.25.0\n")
			mustWriteFile(t, filepath.Join(moduleDir, "alt.mod"), "module example.com/alt\n\ngo 1.25.0\n")
			mustWriteFile(t, filepath.Join(moduleDir, "hooks", "hooks.go"), tt.hooksSrc)

			args := tt.args(t, moduleDir)
			pkgs, _, err := getBuildPackages(t.Context(), subcmdBuild, args)
			require.NoError(t, err)
			require.Len(t, pkgs, 1)

			sp := newTestSetupPhase()
			sp.buildFlags = extractBuildFlags(subcmdBuild, args)
			assert.Equal(t, tt.want, sp.runtimeImportPath(t.Context(), pkgs[0], pkgload.PackageDir(pkgs[0])))
		})
	}
}

func TestResolveImportPath_Errors(t *testing.T) {
	ctx := t.Context()

	t.Run("directory does not exist", func(t *testing.T) {
		nonExistentDir := filepath.Join(t.TempDir(), "nonexistent")
		_, err := resolveImportPath(ctx, nil, nonExistentDir)
		require.Error(t, err)
	})

	t.Run("build tags exclude all files", func(t *testing.T) {
		dir := t.TempDir()
		mustWriteFile(t, filepath.Join(dir, "go.mod"), "module example.com/excluded\n\ngo 1.25.0\n")
		mustWriteFile(t, filepath.Join(dir, "excluded.go"), "//go:build foo\n\npackage excluded\n")

		_, err := resolveImportPath(ctx, []string{"-C", dir}, dir)
		require.Error(t, err)
	})
}

func TestGetBuildPackages_LoadErrors(t *testing.T) {
	ctx := t.Context()
	nonExistentDir := filepath.Join(t.TempDir(), "nonexistent")

	// File targets with non-existent -C flag
	_, _, err := getBuildPackages(ctx, subcmdBuild, []string{"-C", nonExistentDir, "main.go"})
	require.Error(t, err)

	// Package targets with non-existent -C flag
	_, _, err = getBuildPackages(ctx, subcmdBuild, []string{"-C", nonExistentDir, "./pkg"})
	require.Error(t, err)

	// Default targets with non-existent -C flag
	_, _, err = getBuildPackages(ctx, subcmdBuild, []string{"-C", nonExistentDir})
	require.Error(t, err)
}

func TestRootModulePaths_ResolveError(t *testing.T) {
	ctx := t.Context()
	pkgs := []*packages.Package{
		{
			PkgPath: "example.com/foo",
			GoFiles: []string{filepath.Join(t.TempDir(), "nonexistent", "foo.go")},
		},
	}
	_, err := rootModulePaths(ctx, pkgs)
	require.Error(t, err)
}

func TestGenerateRuntimePerPackage_AddDepsError(t *testing.T) {
	sp := newTestSetupPhase()
	nonExistentDir := filepath.Join(t.TempDir(), "nonexistent")

	pkgs := []*packages.Package{
		{
			PkgPath: "example.com/foo",
			Name:    "foo",
			GoFiles: []string{filepath.Join(nonExistentDir, "foo.go")},
		},
	}
	rset := rule.NewInstRuleSet("example.com/foo")
	rset.FuncRules["foo.go"] = []*rule.InstFuncRule{
		{
			InstBaseRule: rule.InstBaseRule{Name: "test-rule"},
			Func:         "Foo",
			Before:       "BeforeFoo",
			Path:         "example.com/hook",
		},
	}
	err := sp.generateRuntimePerPackage(t.Context(), pkgs, []*rule.InstRuleSet{rset})
	require.Error(t, err)
}

func TestSetup_AutoPinError(t *testing.T) {
	setupTestModule(t, []string{"cmd"})

	// Make stateDir a regular file so autoPin fails in setupLocked on all platforms (line 392)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	snapshotDir := util.GetBuildTemp(stateDir)
	_ = os.RemoveAll(snapshotDir)
	require.NoError(t, os.WriteFile(snapshotDir, []byte("file"), 0o644))

	cmd := &cli.Command{
		Name:   "setup",
		Action: Setup,
	}
	err := cmd.Run(t.Context(), []string{"setup", "."})
	require.Error(t, err)
}

func TestSetup_FindDepsErrorWithRules(t *testing.T) {
	setupTestModule(t, []string{"cmd"})
	t.Setenv(util.EnvOtelcRules, "some-rule-config")

	// Ensure build temp dir is a regular file so listBuildPlan in findDeps fails (line 401)
	_ = os.RemoveAll(util.GetBuildTempDir())
	require.NoError(t, os.WriteFile(util.GetBuildTempDir(), []byte("file"), 0o644))

	cmd := &cli.Command{
		Name:   "setup",
		Action: Setup,
	}
	err := cmd.Run(t.Context(), []string{"setup", "."})
	require.Error(t, err)
}

func TestSetup_NoValidPackages(t *testing.T) {
	t.Run("go reports the missing package", func(t *testing.T) {
		setupTestModule(t, nil)
		t.Setenv("GOWORK", "off")
		t.Setenv("GOFLAGS", "")
		dir, err := os.Getwd()
		require.NoError(t, err)
		t.Setenv(util.EnvOtelcWorkDir, dir)
		require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
		readStderr := captureStderr(t)

		cmd := &cli.Command{Name: "go", SkipFlagParsing: true, Action: GoBuild}
		err = cmd.Run(t.Context(), []string{"go", "build", "./nonexistent"})

		var codeErr *ExitCodeError
		require.ErrorAs(t, err, &codeErr)
		assert.Equal(t, 1, codeErr.Code)
		assert.Contains(t, readStderr(), "nonexistent")
	})

	t.Run("the dry run succeeds", func(t *testing.T) {
		setupTestModule(t, nil)
		dir, err := os.Getwd()
		require.NoError(t, err)
		t.Setenv(util.EnvOtelcWorkDir, dir)
		require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
		exe, err := os.Executable()
		require.NoError(t, err)
		oldExec := execCommandContext
		t.Cleanup(func() { execCommandContext = oldExec })
		execCommandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHelperProcess$")
			cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1")
			return cmd
		}

		cmd := &cli.Command{Name: "go", SkipFlagParsing: true, Action: Setup}
		err = cmd.Run(t.Context(), []string{"go", "build", "./nonexistent"})
		require.ErrorContains(t, err, "no valid packages found in build targets")
	})
}

func TestSetup_RuleLoadError(t *testing.T) {
	setupTestModule(t, []string{"cmd"})
	t.Setenv(util.EnvOtelcRules, "/nonexistent/rules.yaml")
	_ = os.RemoveAll(util.GetBuildTempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	cmd := &cli.Command{
		Name:   "setup",
		Action: Setup,
	}
	err := cmd.Run(t.Context(), []string{"setup", "."})
	require.ErrorContains(t, err, "loading hook rules")
}

func TestSetup_RejectsInvalidApplicationConfigurationBeforeBuildDiscovery(t *testing.T) {
	setupTestModule(t, []string{"cmd"})
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	configPath := filepath.Join(".", "invalid-instrumentation.yaml")
	mustWriteFile(t, configPath, "file_format: [\n")

	cmd := &cli.Command{
		Name: "setup",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: FlagInstrumentationConfig},
		},
		Action: Setup,
	}
	err := cmd.Run(t.Context(), []string{
		"setup",
		"--" + FlagInstrumentationConfig,
		configPath,
		".",
	})

	require.ErrorContains(t, err, "parse application configuration")
}

func TestSetup_ResolveRulePathsError(t *testing.T) {
	setupTestModule(t, []string{"cmd"})
	_ = os.RemoveAll(util.GetBuildTempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	dir := t.TempDir()
	ruleFile := filepath.Join(dir, "rules.yaml")
	mustWriteFile(t, ruleFile, `brokenRule:
  target: main
  func: main
  path: example.com/nonexistent/package
  after: SomeHook
`)

	cmd := &cli.Command{
		Name:   "setup",
		Flags:  []cli.Flag{&cli.StringFlag{Name: "rules"}},
		Action: Setup,
	}
	err := cmd.Run(t.Context(), []string{"setup", "--rules", ruleFile, "."})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving rule paths")
}

func TestSetupLocked_FindModuleDirsError(t *testing.T) {
	// A standalone .go file outside any Go module causes FindModuleDirs to fail in setupLocked (line 377)
	tmp := t.TempDir()
	t.Chdir(tmp)
	t.Setenv(util.EnvOtelcWorkDir, tmp)

	mainFile := filepath.Join(tmp, "main.go")
	mustWriteFile(t, mainFile, "package main\nfunc main() {}\n")

	cmd := &cli.Command{
		Name:   "setup",
		Action: Setup,
	}
	err := cmd.Run(t.Context(), []string{"setup", mainFile})
	require.Error(t, err)
}

func TestSetup_CleansDebugArtifactsWhenDebugEnabled(t *testing.T) {
	setupTestModule(t, []string{"cmd"})
	t.Setenv(util.EnvOtelcDebug, "1")

	// Pre-create stale debug artifact
	staleDir := filepath.Join(util.GetBuildTemp("debug"), "stale_pkg")
	require.NoError(t, os.MkdirAll(staleDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(staleDir, "stale.diff"), []byte("stale"), 0o644))

	cmd := &cli.Command{
		Name:   "setup",
		Action: Setup,
	}
	_ = cmd.Run(t.Context(), []string{"setup", "."})

	assert.NoDirExists(t, staleDir, "expected stale debug directory to be cleaned by setup")
}

func TestSetup_RetainsDebugArtifactsWhenDebugDisabled(t *testing.T) {
	setupTestModule(t, []string{"cmd"})
	t.Setenv(util.EnvOtelcDebug, "")

	// Pre-create stale debug artifact
	staleDir := filepath.Join(util.GetBuildTemp("debug"), "stale_pkg")
	require.NoError(t, os.MkdirAll(staleDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(staleDir, "stale.diff"), []byte("stale"), 0o644))

	cmd := &cli.Command{
		Name:   "setup",
		Action: Setup,
	}
	_ = cmd.Run(t.Context(), []string{"setup", "."})

	assert.DirExists(t, staleDir, "expected stale debug directory to be retained when debug is off")
}

func TestRunGoBuild_CleansDebugArtifactsWhenDebugEnabled(t *testing.T) {
	setupTestModule(t, []string{"cmd"})
	t.Setenv(util.EnvOtelcDebug, "1")

	// Pre-create stale debug artifact
	staleDir := filepath.Join(util.GetBuildTemp("debug"), "stale_pkg")
	require.NoError(t, os.MkdirAll(staleDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(staleDir, "stale.diff"), []byte("stale"), 0o644))

	cmd := &cli.Command{
		Name:            "go",
		SkipFlagParsing: true,
		Action:          GoBuild,
	}
	// Passing a non-existent package causes Setup to fail fast without
	// launching buildWithToolexec, while verifying runGoBuild executed
	// CleanupDebugArtifacts at its lifecycle boundary.
	_ = cmd.Run(t.Context(), []string{"go", "build", "./nonexistent_pkg"})

	assert.NoDirExists(t, staleDir, "expected stale debug directory to be cleaned by runGoBuild")
}

func TestRunGoBuild_PreservesRecoveryLogsAfterTruncation(t *testing.T) {
	setupTestModule(t, []string{"cmd"})
	cwd, err := os.Getwd()
	require.NoError(t, err)
	leaveInterruptedBuild(t, cwd)

	logPath := util.GetDebugLogFile()
	require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0o755))
	require.NoError(t, os.WriteFile(logPath, []byte("stale content\n"), 0o644))

	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	require.NoError(t, err)
	defer logFile.Close()

	ctx := util.ContextWithLogger(t.Context(), slog.New(slog.NewTextHandler(logFile, nil)))
	cmd := &cli.Command{
		Name:            "go",
		SkipFlagParsing: true,
		Action:          GoBuild,
	}
	_ = cmd.Run(ctx, []string{"go", "build", "./nonexistent_pkg"})

	content, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.NotContains(t, string(content), "stale content")
	assert.Contains(t, string(content), "restoring the files of an interrupted build")
}

func TestRunGoBuild_UnlockedCompilePreservesDebugLog(t *testing.T) {
	setupTestModule(t, []string{"cmd"})
	t.Setenv(envUnlockedCompile, "1")

	logPath := util.GetDebugLogFile()
	require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0o755))
	existing := "active unlocked build log\n"
	require.NoError(t, os.WriteFile(logPath, []byte(existing), 0o644))

	cmd := &cli.Command{
		Name:            "go",
		SkipFlagParsing: true,
		Action:          GoBuild,
	}
	_ = cmd.Run(t.Context(), []string{"go", "build", "./nonexistent_pkg"})

	content, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Contains(t, string(content), existing)
}

func TestSetupDebugDir_EmptyPkgPath(t *testing.T) {
	dir := setupDebugDir("")
	assert.True(t, strings.HasSuffix(dir, "main"))
}

func TestKeepForDebug_Fallbacks(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	srcInWorkDir := filepath.Join(workDir, "root.go")
	require.NoError(t, os.WriteFile(srcInWorkDir, []byte("package main"), 0o644))

	srcInSubDir := filepath.Join(workDir, "sub", "sub.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(srcInSubDir), 0o755))
	require.NoError(t, os.WriteFile(srcInSubDir, []byte("package sub"), 0o644))

	// Case 1: Explicit pkgPath
	keepForDebug(t.Context(), srcInSubDir, "example.com/explicit")
	assert.FileExists(t, filepath.Join(setupDebugDir("example.com/explicit"), "sub.go"))

	// Case 2: In root workdir
	keepForDebug(t.Context(), srcInWorkDir, "")
	assert.FileExists(t, filepath.Join(setupDebugDir("main"), "root.go"))

	// Case 3: Default fallback
	keepForDebug(t.Context(), srcInSubDir, "")
	assert.FileExists(t, filepath.Join(setupDebugDir("sub"), "sub.go"))
}

func TestGetBuildPackages_TestFileTargets(t *testing.T) {
	tmpDir := t.TempDir()
	mustWriteFile(t, filepath.Join(tmpDir, "go.mod"), "module example.com/filetest\n\ngo 1.24\n")
	mustWriteFile(t, filepath.Join(tmpDir, "a.go"), "package a\n\nfunc Add(x, y int) int { return x + y }\n")
	mustWriteFile(t, filepath.Join(tmpDir, "a_test.go"),
		"package a\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { _ = Add(1, 2) }\n")
	t.Chdir(tmpDir)

	pkgs, all, err := getBuildPackages(t.Context(), subcmdTest, []string{"a_test.go", "a.go"})
	require.NoError(t, err)
	require.Len(t, pkgs, 1)
	assert.Equal(t, pkgload.CommandLineArgumentsPackage, pkgs[0].PkgPath)
	assert.Greater(t, len(all), 1, "the test variant and test binary stay in the full package list")
}

func TestCountNonTestPackages(t *testing.T) {
	const cla = pkgload.CommandLineArgumentsPackage
	testLoad := []*packages.Package{
		{ID: cla},
		{ID: cla + " [" + cla + ".test]", ForTest: cla},
		{ID: cla + ".test"},
	}
	assert.Equal(t, 1, countNonTestPackages(testLoad))
	assert.Equal(t, 2, countNonTestPackages([]*packages.Package{{ID: "example.com/a"}, {ID: "example.com/b"}}))
	assert.Equal(t, 0, countNonTestPackages(nil))
}

func TestGetBuildPackages_TestWithoutTargets(t *testing.T) {
	setupTestModule(t, nil)
	for _, args := range [][]string{{"-test.run", "TestName"}, {"-run", "TestName"}, {"--", "custom"}, {"-args", "custom"}, {"--args", "custom"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			pkgs, _, err := getBuildPackages(t.Context(), subcmdTest, args)
			require.NoError(t, err)
			require.Len(t, pkgs, 1)
			assert.Equal(t, "testmodule", pkgs[0].PkgPath)
		})
	}
}

func TestExtractBuildFlags_DashPrefixedValue(t *testing.T) {
	assert.Equal(t, []string{"-tags", "-race"}, extractBuildFlags(subcmdTest, []string{"-tags", "-race", "./pkg"}))
}

func TestAbsChangeDir(t *testing.T) {
	t.Chdir(t.TempDir())
	wd, wdErr := os.Getwd()
	require.NoError(t, wdErr)
	app := filepath.Join(wd, "app")
	require.NoError(t, os.MkdirAll(app, 0o755))
	tests := []struct {
		name       string
		subcommand string
		args       []string
		want       []string
	}{
		{
			"separate value",
			subcmdBuild,
			[]string{"-C", "app", "-tags", "x", "."},
			[]string{"-C", app, "-tags", "x", "."},
		},
		{"double dash", subcmdBuild, []string{"--C", "app", "."}, []string{"--C", app, "."}},
		{"joined value", subcmdBuild, []string{"-C=app", "."}, []string{"-C=" + app, "."}},
		{"joined double dash", subcmdBuild, []string{"--C=app", "."}, []string{"--C=" + app, "."}},
		{"absolute kept", subcmdBuild, []string{"-C", app, "."}, []string{"-C", app, "."}},
		{"go test", subcmdTest, []string{"-C", "app", "-run", "TestX", "."}, []string{"-C", app, "-run", "TestX", "."}},
		{"tags value -C", subcmdBuild, []string{"-tags", "-C", "."}, []string{"-tags", "-C", "."}},
		{"tags value -C=dir", subcmdBuild, []string{"-tags", "-C=other", "."}, []string{"-tags", "-C=other", "."}},
		{"test flag value -C", subcmdTest, []string{"-run", "-C", "."}, []string{"-run", "-C", "."}},
		{"missing value left to go", subcmdBuild, []string{"-C"}, []string{"-C"}},
		{"no args", subcmdBuild, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := absChangeDir(tt.subcommand, tt.args)
			require.NoError(t, err)
			requireArgsNameDir(t, app, tt.want, got)
		})
	}

	t.Run("does not modify its input", func(t *testing.T) {
		args := []string{"-C", "app", "."}
		_, err := absChangeDir(subcmdBuild, args)
		require.NoError(t, err)
		assert.Equal(t, []string{"-C", "app", "."}, args)
	})

	t.Run("forwarded flags load packages from another directory", func(t *testing.T) {
		// The toolexec processes load packages with the forwarded flags, in
		// a working directory other than the one go build -C ran in.
		goMod := []byte("module example.com/app\n\ngo 1.26\n")
		require.NoError(t, os.WriteFile(filepath.Join(app, "go.mod"), goMod, 0o644))
		args, err := absChangeDir(subcmdBuild, []string{"-C", "app", "."})
		require.NoError(t, err)
		flags := extractBuildFlags(subcmdBuild, args)
		t.Chdir(t.TempDir())
		archives, err := pkgload.ResolveExportFiles(t.Context(), "sync/atomic", flags...)
		require.NoError(t, err)
		assert.Contains(t, archives, "sync/atomic")
	})

	t.Run("forwarded flags carry the absolute directory", func(t *testing.T) {
		args, err := absChangeDir(subcmdBuild, []string{"-C", "app", "-tags", "x", "."})
		require.NoError(t, err)
		requireArgsNameDir(t, app, []string{"-C", app, "-tags", "x"}, extractBuildFlags(subcmdBuild, args))
	})
}

// requireArgsNameDir checks got against want. An element of want that ends
// with dir matches any absolute path to the same directory: on Windows,
// os.Getwd and filepath.Abs can spell one directory differently, such as the
// short name RUNNER~1 and the long name of a user's temp directory.
func requireArgsNameDir(t *testing.T, dir string, want, got []string) {
	t.Helper()
	require.Len(t, got, len(want), "args: %v", got)
	wantInfo, err := os.Stat(dir)
	require.NoError(t, err)
	for i, w := range want {
		prefix, isDir := strings.CutSuffix(w, dir)
		if !isDir {
			require.Equal(t, w, got[i], "args: %v", got)
			continue
		}
		gotDir, ok := strings.CutPrefix(got[i], prefix)
		require.True(t, ok, "arg %q does not start with %q", got[i], prefix)
		require.True(t, filepath.IsAbs(gotDir), "arg %q is not absolute", got[i])
		gotInfo, statErr := os.Stat(gotDir)
		require.NoError(t, statErr)
		require.True(t, os.SameFile(wantInfo, gotInfo), "arg %q is not %q", got[i], dir)
	}
}

func TestToolexecBuildArgs_RuntimeFileCompiled(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile(otelcRuntimeFile, []byte("package main\nconst runtimeMarker = 42\n"), 0o644))
	require.NoError(t, os.WriteFile("main_test.go", []byte(`package main
import "testing"
func TestRuntime(t *testing.T) {
 if runtimeMarker != 42 { t.Fatal(runtimeMarker) }
}
`), 0o644))
	for _, flags := range [][]string{{"-race", "--", "custom"}, {"-race", "-args", "custom"}, {"-race", "--args", "custom"}} {
		args, err := toolexecBuildArgs(append([]string{"test", "main_test.go"}, flags...), "/usr/bin/otelc", false)
		require.NoError(t, err)
		assert.Equal(t, slices.Index(args, "main_test.go")+1, slices.Index(args, otelcRuntimeFile))
		assert.Less(t, slices.Index(args, otelcRuntimeFile), slices.Index(args, "-race"))
	}
	for _, flags := range [][]string{{"-run", "TestRuntime"}, {"-v", "--", "custom"}, {"-run", "TestRuntime", "-args", "custom"}} {
		t.Run(strings.Join(flags, " "), func(t *testing.T) {
			args, err := toolexecBuildArgs(append([]string{"test", "main_test.go"}, flags...), "/usr/bin/otelc", false)
			require.NoError(t, err)
			assert.Equal(t, slices.Index(args, "main_test.go")+1, slices.Index(args, otelcRuntimeFile))
			// Execute the generated file list without invoking the instrumentation wrapper.
			args = slices.DeleteFunc(
				args,
				func(arg string) bool { return arg == "-work" || strings.HasPrefix(arg, "-toolexec=") },
			)
			cmd := exec.CommandContext(t.Context(), args[0], args[1:]...)
			cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
			assert.Contains(t, string(output), "ok")
		})
	}
}

func TestSetupPhase_GetBuildContext(t *testing.T) {
	t.Run("from GOFLAGS", func(t *testing.T) {
		t.Setenv("GOFLAGS", "-tags=envtag")
		sp := &setupPhase{}
		bctx := sp.getBuildContext()
		require.NotNil(t, bctx)
		assert.Contains(t, bctx.BuildTags, "envtag")
	})

	t.Run("from buildFlags overriding GOFLAGS", func(t *testing.T) {
		t.Setenv("GOFLAGS", "-tags=envtag")
		sp := &setupPhase{buildFlags: []string{"-tags", "clitag"}}
		bctx := sp.getBuildContext()
		require.NotNil(t, bctx)
		assert.Contains(t, bctx.BuildTags, "clitag")
		assert.NotContains(t, bctx.BuildTags, "envtag")
	})
}

// matchAllDepsFixture is the module that matchAllDepsTestModule writes.
type matchAllDepsFixture struct {
	dir      string
	ruleFile string
	deps     []*Dependency
}

// matchAllDepsTestModule writes a module whose original packages (aaa, zzz)
// and hook-injected packages (mmm, and nnn through a second hook only mmm's
// own rule names) interleave alphabetically, so the merge layout is visible
// in the encoded result: the batch sort inside matchDeps already neutralizes
// worker-completion order, and the merge decides only where the injected
// batches land. It returns the module directory, the rule file path, and the
// original dependencies.
func matchAllDepsTestModule(t *testing.T) matchAllDepsFixture {
	t.Helper()

	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "go.mod"), "module example.com/maddeps\n\ngo 1.25.0\n")
	mustWriteFile(t, filepath.Join(dir, "aaa", "aaa.go"), "package aaa\n\nfunc AAA() {}\n")
	mustWriteFile(t, filepath.Join(dir, "zzz", "zzz.go"), "package zzz\n\nfunc ZZZ() {}\n")
	mustWriteFile(t, filepath.Join(dir, "hook", "hook.go"),
		"package hook\n\nimport _ \"example.com/maddeps/mmm\"\n\nfunc Hook() {}\n")
	mustWriteFile(t, filepath.Join(dir, "mmm", "mmm.go"), "package mmm\n\nfunc MMM() {}\n")
	mustWriteFile(t, filepath.Join(dir, "hook2", "hook2.go"),
		"package hook2\n\nimport _ \"example.com/maddeps/nnn\"\n\nfunc Hook2() {}\n")
	mustWriteFile(t, filepath.Join(dir, "nnn", "nnn.go"), "package nnn\n\nfunc NNN() {}\n")

	ruleFile := filepath.Join(dir, "rules.yaml")
	mustWriteFile(t, ruleFile, `aaaRule:
  target: example.com/maddeps/aaa
  func: AAA
  before: OtelBeforeAAA
  path: example.com/maddeps/hook
zzzRule:
  target: example.com/maddeps/zzz
  func: ZZZ
  before: OtelBeforeZZZ
  path: example.com/maddeps/hook
mmmRule:
  target: example.com/maddeps/mmm
  func: MMM
  before: OtelBeforeMMM
  path: example.com/maddeps/hook2
nnnRule:
  target: example.com/maddeps/nnn
  func: NNN
  before: OtelBeforeNNN
  path: example.com/maddeps/hook2
`)

	deps := []*Dependency{
		{
			ImportPath: "example.com/maddeps/zzz",
			Sources:    []string{filepath.Join(dir, "zzz", "zzz.go")},
			CgoFiles:   map[string]string{},
		},
		{
			ImportPath: "example.com/maddeps/aaa",
			Sources:    []string{filepath.Join(dir, "aaa", "aaa.go")},
			CgoFiles:   map[string]string{},
		},
	}
	return matchAllDepsFixture{dir: dir, ruleFile: ruleFile, deps: deps}
}

// TestMatchAllDeps_DeterministicOrder drives the full matchAllDeps flow —
// original matching, rule-path resolution, injected matching over two
// rounds (mmm enters through the first hook, nnn only through the hook that
// mmm's own rule names), and the final merge — and asserts the encoded result
// does not change across repeated runs while the input dependency order
// rotates. The injected packages mmm and nnn sort between the original
// packages aaa and zzz, so an unstable merge boundary cannot hide behind
// already-sorted batches, and the multi-round chain proves the round order
// stays fixed.
func TestMatchAllDeps_DeterministicOrder(t *testing.T) {
	t.Setenv(util.EnvOtelcRules, "")
	fixture := matchAllDepsTestModule(t)
	dir, ruleFile, deps := fixture.dir, fixture.ruleFile, fixture.deps

	sp := newTestSetupPhase()
	sp.ruleConfig = ruleFile

	wantModules := []string{
		"example.com/maddeps/aaa",
		"example.com/maddeps/mmm",
		"example.com/maddeps/nnn",
		"example.com/maddeps/zzz",
	}

	var baseline []byte
	for range 5 {
		matched, err := sp.matchAllDeps(t.Context(), deps, []string{dir}, []string{"-C", dir})
		require.NoError(t, err)
		require.Len(t, matched, len(wantModules))
		modules := make([]string, 0, len(matched))
		for _, set := range matched {
			require.Empty(t, set.FileRules)
			require.NotEmpty(t, set.FuncRules, "every matched package has a func rule")
			modules = append(modules, set.ModulePath)
		}
		assert.ElementsMatch(t, wantModules, modules)

		encoded, err := json.Marshal(matched)
		require.NoError(t, err)
		if baseline == nil {
			baseline = encoded
		} else {
			assert.Equal(t, string(baseline), string(encoded))
		}
		deps = append(deps[1:], deps[0])
	}
}

// TestMatchAllDeps_RuleLoadError covers the first error boundary of
// matchAllDeps: a rule file that cannot be parsed must surface the rule loading
// failure, not a silently empty result.
func TestMatchAllDeps_RuleLoadError(t *testing.T) {
	t.Setenv(util.EnvOtelcRules, "")

	dir := t.TempDir()
	ruleFile := filepath.Join(dir, "rules.yaml")
	mustWriteFile(t, ruleFile, "invalid: yaml: syntax: [\n")

	sp := newTestSetupPhase()
	sp.ruleConfig = ruleFile

	deps := []*Dependency{{ImportPath: "example.com/maddeps/aaa"}}
	_, err := sp.matchAllDeps(t.Context(), deps, []string{dir}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "loading hook rules")
}

// TestMatchAllDeps_ResolveRulePathsError covers the second error boundary of
// matchAllDeps: a matched rule whose hook package cannot be resolved must
// fail setup before anything is stored.
func TestMatchAllDeps_ResolveRulePathsError(t *testing.T) {
	t.Setenv(util.EnvOtelcRules, "")

	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "go.mod"), "module example.com/maddeps\n\ngo 1.25.0\n")
	mustWriteFile(t, filepath.Join(dir, "aaa", "aaa.go"), "package aaa\n\nfunc AAA() {}\n")
	ruleFile := filepath.Join(dir, "rules.yaml")
	mustWriteFile(t, ruleFile, `aaaRule:
  target: example.com/maddeps/aaa
  func: AAA
  before: OtelBeforeAAA
  path: example.com/unresolvable/nonexistent
`)

	sp := newTestSetupPhase()
	sp.ruleConfig = ruleFile

	deps := []*Dependency{
		{
			ImportPath: "example.com/maddeps/aaa",
			Sources:    []string{filepath.Join(dir, "aaa", "aaa.go")},
			CgoFiles:   map[string]string{},
		},
	}
	_, err := sp.matchAllDeps(t.Context(), deps, []string{dir}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving rule paths")
}

// TestMatchAllDeps_ResolveInjectedRulePathsError covers the third error
// boundary of matchAllDeps: the initial rule paths resolve, but a rule that
// only matches an injected package names a hook package that cannot be
// resolved, so the injected pass must fail setup too.
func TestMatchAllDeps_ResolveInjectedRulePathsError(t *testing.T) {
	t.Setenv(util.EnvOtelcRules, "")

	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "go.mod"), "module example.com/maddeps2\n\ngo 1.25.0\n")
	mustWriteFile(t, filepath.Join(dir, "orig", "aaa.go"), "package orig\n\nfunc AAA() {}\n")
	mustWriteFile(t, filepath.Join(dir, "hook", "hook.go"),
		"package hook\n\nimport _ \"example.com/maddeps2/mmm\"\n\nfunc Hook() {}\n")
	mustWriteFile(t, filepath.Join(dir, "mmm", "mmm.go"), "package mmm\n\nfunc MMM() {}\n")

	ruleFile := filepath.Join(dir, "rules.yaml")
	mustWriteFile(t, ruleFile, `aaaRule:
  target: example.com/maddeps2/orig
  func: AAA
  before: OtelBeforeAAA
  path: example.com/maddeps2/hook
mmmRule:
  target: example.com/maddeps2/mmm
  func: MMM
  before: OtelBeforeMMM
  path: example.com/unresolvable/nonexistent
`)

	sp := newTestSetupPhase()
	sp.ruleConfig = ruleFile

	deps := []*Dependency{
		{
			ImportPath: "example.com/maddeps2/orig",
			Sources:    []string{filepath.Join(dir, "orig", "aaa.go")},
			CgoFiles:   map[string]string{},
		},
	}
	_, err := sp.matchAllDeps(t.Context(), deps, []string{dir}, []string{"-C", dir})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving injected rule paths")
}

// TestMatchAllDeps_RequiredRules drives the full matchAllDeps flow with
// required rules. In matchAllDepsTestModule, aaa is an original dependency and
// mmm enters the build only because aaa's hook package imports it, so mmm is
// matched in the injected pass. A required rule must be checked in both.
func TestMatchAllDeps_RequiredRules(t *testing.T) {
	const aaaRule = `aaaRule:
  target: example.com/maddeps/aaa
  where:
    func: AAA
  do:
    - inject_hooks:
        before: OtelBeforeAAA
        path: example.com/maddeps/hook
`
	tests := []struct {
		name     string
		ruleYAML string
		wantErr  string
	}{
		{
			name: "required rule on an original package matches nothing",
			ruleYAML: aaaRule + `aaaMissing:
  target: example.com/maddeps/aaa
  required: true
  where:
    func: Missing
  do:
    - inject_hooks:
        before: OtelBeforeMissing
        path: example.com/maddeps/hook
`,
			wantErr: "required rules matched nothing in their target package: " +
				"aaaMissing (target example.com/maddeps/aaa)",
		},
		{
			name: "required rule on a hook-injected package matches nothing",
			ruleYAML: aaaRule + `mmmMissing:
  target: example.com/maddeps/mmm
  required: true
  where:
    func: Missing
  do:
    - inject_hooks:
        before: OtelBeforeMissing
        path: example.com/maddeps/hook
`,
			wantErr: "required rules matched nothing in their target package: " +
				"mmmMissing (target example.com/maddeps/mmm)",
		},
		{
			name: "required rule on a hook-injected package matches",
			ruleYAML: aaaRule + `mmmRule:
  target: example.com/maddeps/mmm
  required: true
  where:
    func: MMM
  do:
    - inject_hooks:
        before: OtelBeforeMMM
        path: example.com/maddeps/hook
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(util.EnvOtelcRules, "")
			fixture := matchAllDepsTestModule(t)
			mustWriteFile(t, fixture.ruleFile, tt.ruleYAML)

			sp := newTestSetupPhase()
			sp.ruleConfig = fixture.ruleFile

			matched, err := sp.matchAllDeps(
				t.Context(),
				fixture.deps,
				[]string{fixture.dir},
				[]string{"-C", fixture.dir},
			)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Equal(t, tt.wantErr, err.Error())
				return
			}
			require.NoError(t, err)
			modules := make([]string, 0, len(matched))
			for _, set := range matched {
				modules = append(modules, set.ModulePath)
			}
			assert.Contains(t, modules, "example.com/maddeps/mmm",
				"mmm must be matched in the injected pass")
		})
	}
}

func TestHookImportsError(t *testing.T) {
	matched := []*rule.InstRuleSet{
		{
			FileRules: []*rule.InstFileRule{{Path: "example.com/app/hooks"}},
		},
	}
	sp := newTestSetupPhase()
	sp.buildFlags = []string{"-C"}
	_, err := sp.hookImports(t.Context(), matched)
	if err == nil {
		t.Fatal("expected error for malformed build flags, got nil")
	}
}

func TestHookImportsErrorOnBrokenHookPackage(t *testing.T) {
	matched := []*rule.InstRuleSet{
		{
			FileRules: []*rule.InstFileRule{{Path: "example.com/this-package-does-not-exist"}},
		},
	}
	sp := newTestSetupPhase()
	_, err := sp.hookImports(t.Context(), matched)
	if err == nil {
		t.Fatal("expected error for a hook package that fails to load, got nil")
	}
}

func TestNestedCoverFlags(t *testing.T) {
	tests := []struct {
		name      string
		goflags   []string
		forwarded []string
		expected  []string
	}{
		{name: "no coverage", forwarded: []string{"-tags=foo"}},
		{name: "cover flag", forwarded: []string{"-cover"}, expected: []string{coverPkgWork}},
		{
			name:      "covermode implies cover",
			forwarded: []string{"-covermode=atomic"},
			expected:  []string{coverPkgWork},
		},
		{
			name:      "separated covermode",
			forwarded: []string{"--covermode", "count"},
			expected:  []string{coverPkgWork},
		},
		{
			name:     "covermode from GOFLAGS",
			goflags:  []string{"-covermode=set"},
			expected: []string{coverPkgWork},
		},
		{
			name:      "disable implied cover",
			goflags:   []string{"-covermode=set"},
			forwarded: []string{"-cover=false"},
		},
		{
			name:      "covermode with explicit packages",
			forwarded: []string{"-covermode=atomic", "-coverpkg=./..."},
		},
		{
			name:      "flag-like covermode value ignored",
			forwarded: []string{"-tags", "-covermode"},
		},
		{
			name:      "flag-like cover value ignored",
			forwarded: []string{"-tags", "-cover"},
		},
		{name: "cover from GOFLAGS", goflags: []string{"-cover"}, expected: []string{coverPkgWork}},
		{name: "quoted cover from GOFLAGS", goflags: []string{"'-cover=true'"}, expected: []string{coverPkgWork}},
		{name: "double dash cover", forwarded: []string{"--cover"}, expected: []string{coverPkgWork}},
		{name: "cover disabled", forwarded: []string{"-cover=false"}},
		{name: "command line disables GOFLAGS cover", goflags: []string{"-cover"}, forwarded: []string{"-cover=false"}},
		{
			name:      "command line enables cover",
			goflags:   []string{"-cover=false"},
			forwarded: []string{"-cover"},
			expected:  []string{coverPkgWork},
		},
		{name: "joined coverpkg", forwarded: []string{"-coverpkg=./...", "-cover"}},
		{name: "separated coverpkg", forwarded: []string{"-coverpkg", "./...", "-cover"}},
		{name: "coverpkg from GOFLAGS", goflags: []string{"-coverpkg=all"}, forwarded: []string{"-cover"}},
		{name: "invalid cover value", forwarded: []string{"-cover=maybe"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, nestedCoverFlags(tt.goflags, tt.forwarded))
		})
	}
}

// TestSplitBuildTargets_DotGoPackagePath guards the rule of the go command
// that an argument ending in .go is a source file only when such a file
// exists. Otherwise it is a package path, like the module path of
// github.com/nats-io/nats.go (golang.org/issue/34653).
func TestSplitBuildTargets_DotGoPackagePath(t *testing.T) {
	const natsPath = "github.com/nats-io/nats.go"

	t.Run("a package path ending in .go is a package", func(t *testing.T) {
		chdirWithGoFiles(t, "cmd/main.go")

		pkgs, files, err := splitBuildTargets(subcmdBuild, []string{natsPath, "./cmd"})
		require.NoError(t, err)
		assert.Equal(t, []string{natsPath, "./cmd"}, pkgs)
		assert.Empty(t, files)
		assert.Equal(t, -1, lastFileTargetIndex(subcmdBuild, []string{natsPath, "./cmd"}))
	})

	t.Run("a directory named like a file is a package", func(t *testing.T) {
		dir := chdirWithGoFiles(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "x.go"), 0o755))

		pkgs, files, err := splitBuildTargets(subcmdBuild, []string{"./x.go"})
		require.NoError(t, err)
		assert.Equal(t, []string{"./x.go"}, pkgs)
		assert.Empty(t, files)
	})

	t.Run("an existing file is still a file", func(t *testing.T) {
		chdirWithGoFiles(t, "main.go")

		pkgs, files, err := splitBuildTargets(subcmdBuild, []string{"main.go"})
		require.NoError(t, err)
		assert.Empty(t, pkgs)
		assert.Equal(t, []string{"main.go"}, files)
	})

	t.Run("a file target is looked up in the -C directory", func(t *testing.T) {
		dir := chdirWithGoFiles(t, "app/main.go")
		abs := filepath.Join(dir, "app")

		for _, cdir := range [][]string{{"-C", "app"}, {"-C=app"}, {"-C", abs}} {
			args := append(slices.Clone(cdir), "main.go")
			pkgs, files, err := splitBuildTargets(subcmdBuild, args)
			require.NoError(t, err, "args %v", args)
			assert.Empty(t, pkgs, "args %v", args)
			assert.Equal(t, []string{"main.go"}, files, "args %v", args)
			assert.Equal(t, len(cdir), lastFileTargetIndex(subcmdBuild, args), "args %v", args)
		}

		// A name with no file next to it is a package path, so mixing it with
		// a file is the error the go command reports.
		_, _, err := splitBuildTargets(subcmdBuild, []string{"-C", "app", "main.go", "other.go"})
		require.ErrorContains(t, err, "cannot mix .go files and packages")

		// Without -C the file is looked up in the current directory only.
		pkgs, files, err := splitBuildTargets(subcmdBuild, []string{"main.go"})
		require.NoError(t, err)
		assert.Equal(t, []string{"main.go"}, pkgs)
		assert.Empty(t, files)
	})
}

func TestSplitBuildTargets_DebugFlagValue(t *testing.T) {
	chdirWithGoFiles(t, "cmd/main.go", "trace.go")

	for _, flag := range []string{"-debug-actiongraph", "-debug-runtime-trace", "-debug-trace"} {
		t.Run(flag, func(t *testing.T) {
			pkgs, files, err := splitBuildTargets(subcmdBuild, []string{flag, "trace.go", "./cmd"})
			require.NoError(t, err)
			assert.Equal(t, []string{"./cmd"}, pkgs)
			assert.Empty(t, files)

			_, _, err = splitBuildTargets(subcmdBuild, []string{flag})
			require.ErrorContains(t, err, "requires a value")
		})
	}
}

func TestBuildWithToolexecStripsInheritedBuildFlags(t *testing.T) {
	t.Setenv(util.EnvOtelcBuildFlags, util.EncodeBuildFlags([]string{"-tags=outer"}))
	t.Setenv("GOFLAGS", "")
	got := runBuildWithToolexec(t, []string{"go", "build", "."}, false)
	for _, kv := range got.env {
		assert.False(t, strings.HasPrefix(kv, util.EnvOtelcBuildFlags+"="), kv)
	}
}

func TestStartBuildServerForBuild(t *testing.T) {
	for _, mode := range []string{"off", "missing artifacts", "canceled", "invalid executable", "success"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			t.Setenv(util.EnvOtelcInvocationDir, "")
			t.Setenv("GOFLAGS", "")
			require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
			if mode != "missing artifacts" {
				mustWriteFile(t, util.GetMatchedRuleFile(), "[]")
			}
			env := []string{
				"KEEP=value",
				util.EnvOtelcBuildServer + "=tcp:outer:1",
				util.EnvOtelcBuildServerAuth + "=outer-token",
				util.EnvOtelcBuildServerDir + "=/outer",
			}
			if mode == "off" {
				env = append(env, util.EnvOtelcBuildServer+"=off")
			}
			execPath, err := os.Executable()
			require.NoError(t, err)
			if mode == "invalid executable" {
				execPath = `/tmp/otelc'"`
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "canceled" {
				cancel()
			}
			var logs bytes.Buffer
			ctx = util.ContextWithLogger(
				ctx,
				slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
			)
			flags := []string{"-tags=inner"}
			got, closeServer := startBuildServerForBuild(ctx, slices.Clone(env), execPath, flags)
			defer closeServer()
			assert.Contains(t, got, "KEEP=value")
			if mode != "success" {
				if mode == "off" {
					assert.Equal(
						t,
						[]string{"KEEP=value", util.EnvOtelcBuildServer + "=" + util.OtelcBuildServerOff},
						got,
					)
					assert.Empty(t, logs.String(), "off must bypass startup")
				} else {
					assert.Equal(t, []string{"KEEP=value"}, got)
					messages := map[string]string{
						"missing artifacts":  "skipping build server startup",
						"canceled":           "failed to start build server; falling back to disk",
						"invalid executable": "failed to configure build server nested env; falling back to disk",
					}
					assert.Contains(t, logs.String(), `level=DEBUG msg="`+messages[mode]+`"`)
				}
				return
			}
			assert.Contains(t, logs.String(), `level=DEBUG msg="started build server"`)
			client := assertBuildServerStarted(t, got, flags)
			closeServer()
			_, err = client.ToolID(t.Context())
			assert.ErrorIs(t, err, buildserver.ErrUnavailable)
		})
	}
}

func TestNestedResolveEnv(t *testing.T) {
	env := []string{"KEEP=value", "GOFLAGS=-tags=inner -gcflags=-N", util.EnvOtelcNestedToolexec + "=outer"}
	execPath, err := os.Executable()
	require.NoError(t, err)
	got, err := nestedResolveEnv(env, execPath)
	require.NoError(t, err)
	assert.Equal(t, "GOFLAGS=-tags=inner -gcflags=-N", env[1], "input environment stays unchanged")
	assert.Contains(t, got, "KEEP=value")
	assert.Contains(t, got, util.EnvOtelcNestedToolexec+"=1")
	assert.NotContains(t, got, util.EnvOtelcNestedToolexec+"=outer")
	var count int
	for _, kv := range got {
		if value, ok := strings.CutPrefix(kv, "GOFLAGS="); ok {
			count++
			assert.Contains(t, value, "-tags=inner")
			assert.Contains(t, value, "-toolexec=")
			assert.NotContains(t, value, "-gcflags=")
		}
	}
	assert.Equal(t, 1, count)
	_, err = nestedResolveEnv(env, `/tmp/otelc'"`)
	assert.Error(t, err)
}

func assertBuildServerStarted(t *testing.T, got, flags []string) *buildserver.Client {
	t.Helper()
	var addr, token string
	for _, kv := range got {
		if value, ok := strings.CutPrefix(kv, util.EnvOtelcBuildServer+"="); ok {
			assert.Empty(t, addr, "only one server address")
			addr = value
		}
		if value, ok := strings.CutPrefix(kv, util.EnvOtelcBuildServerAuth+"="); ok {
			token = value
		}
	}
	assert.NotContains(t, got, util.EnvOtelcBuildServerAuth+"=outer-token")
	assert.NotContains(t, got, util.EnvOtelcBuildServerDir+"=/outer")
	assert.Contains(t, got, util.EnvOtelcBuildServerDir+"="+util.GetInvocationDir())
	client, err := buildserver.NewClient(addr, token)
	require.NoError(t, err)
	id, err := client.ToolID(t.Context())
	require.NoError(t, err)
	assert.Equal(t, instrument.RulesDigestFromDiskForFlags(flags), id)
	return client
}

// requiredRulesCheck loads the rules in ruleYAML, matches them against one
// dependency, example.com/mypkg at v1.0.0 whose only function is Target, and
// returns the result of checkRequiredRules.
func requiredRulesCheck(t *testing.T, ruleYAML string) error {
	t.Helper()
	t.Setenv(util.EnvOtelcRules, "")
	ruleFile := filepath.Join(t.TempDir(), "rules.yaml")
	require.NoError(t, os.WriteFile(ruleFile, []byte(ruleYAML), 0o644))
	srcFile := writeGoSource(t, "mypkg.go", "package mypkg\n\nfunc Target() {}\n")

	sp := newTestSetupPhase()
	sp.ruleConfig = ruleFile
	sp.candidateRules = newCandidateRules()
	deps := []*Dependency{{
		ImportPath: "example.com/mypkg",
		Version:    "v1.0.0",
		Sources:    []string{srcFile},
		CgoFiles:   map[string]string{},
	}}

	idx, err := sp.loadRuleIndex(t.Context(), nil)
	require.NoError(t, err)
	matched, err := sp.matchDeps(t.Context(), deps, idx)
	require.NoError(t, err)
	return sp.checkRequiredRules(matched)
}

func TestCheckRequiredRules_MissingRuleFails(t *testing.T) {
	tests := []struct {
		name       string
		ruleYAML   string
		wantErr    []string
		notInError []string
	}{
		{
			name: "required rule matches nothing",
			ruleYAML: `
required_hook:
  target: example.com/mypkg
  required: true
  where:
    func: Missing
  do:
    - inject_hooks:
        before: BeforeHook
        path: example.com/hooks
matched_hook:
  target: example.com/mypkg
  required: true
  where:
    func: Target
  do:
    - inject_hooks:
        before: BeforeHook
        path: example.com/hooks
optional_hook:
  target: example.com/mypkg
  where:
    func: Missing
  do:
    - inject_hooks:
        before: BeforeHook
        path: example.com/hooks
`,
			wantErr:    []string{"required_hook (target example.com/mypkg)"},
			notInError: []string{"matched_hook", "optional_hook"},
		},
		{
			name: "one where.one-of alternative matches nothing",
			ruleYAML: `
oneof_hook:
  target: example.com/mypkg
  required: true
  where:
    one-of:
      - func: Target
      - func: Missing
  do:
    - inject_hooks:
        before: BeforeHook
        path: example.com/hooks
`,
			wantErr: []string{"oneof_hook (target example.com/mypkg)"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := requiredRulesCheck(t, tt.ruleYAML)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "required rules matched nothing in their target package")
			for _, want := range tt.wantErr {
				assert.Contains(t, err.Error(), want)
			}
			for _, notWant := range tt.notInError {
				assert.NotContains(t, err.Error(), notWant)
			}
		})
	}
}

func TestCheckRequiredRules_IgnoresRulesThatAreNotCandidates(t *testing.T) {
	tests := []struct {
		name     string
		ruleYAML string
	}{
		{
			name: "target package not in the build",
			ruleYAML: `
absent_hook:
  target: example.com/absent
  required: true
  where:
    func: Missing
  do:
    - inject_hooks:
        before: BeforeHook
        path: example.com/hooks
`,
		},
		{
			name: "target package version out of range",
			ruleYAML: `
future_hook:
  target: example.com/mypkg
  version: v2.0.0
  required: true
  where:
    func: Missing
  do:
    - inject_hooks:
        before: BeforeHook
        path: example.com/hooks
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.NoError(t, requiredRulesCheck(t, tt.ruleYAML))
		})
	}
}
