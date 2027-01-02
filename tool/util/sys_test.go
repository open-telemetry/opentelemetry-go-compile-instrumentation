// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/ex"
)

func TestRunCmd(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		expectErr bool
	}{
		{
			name:      "simple go command",
			args:      []string{"go", "version"},
			expectErr: false,
		},
		{
			name:      "command with multiple arguments",
			args:      []string{"go", "env", "GOOS"},
			expectErr: false,
		},
		{
			name:      "nonexistent command",
			args:      []string{"nonexistent-command-xyz"},
			expectErr: true,
		},
		{
			name:      "empty command slice",
			args:      []string{},
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := RunCmd(t.Context(), tt.args...)
			if (err != nil) != tt.expectErr {
				t.Errorf("RunCmd() error = %v, expectErr %v", err, tt.expectErr)
			}
		})
	}
}

func TestRunCmdEmptyArgs(t *testing.T) {
	err := RunCmd(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no command specified")
}

func TestRunCmdWithEnv(t *testing.T) {
	programPath := filepath.Join(t.TempDir(), "check_env.go")
	err := os.WriteFile(programPath, []byte(`package main

import "os"

func main() {
	if os.Getenv("TEST_VAR") == "test_value" {
		os.Exit(0)
	}
	os.Exit(1)
}
`), 0o644)
	if err != nil {
		t.Fatalf("Failed to create test program: %v", err)
	}

	t.Run("passes environment variable to subprocess", func(t *testing.T) {
		env := append(os.Environ(), "TEST_VAR=test_value")
		err = RunCmdWithEnv(t.Context(), env, "go", "run", programPath)
		if err != nil {
			t.Errorf("Expected success when TEST_VAR is set, got: %v", err)
		}
	})

	t.Run("fails when required variable is missing", func(t *testing.T) {
		env := append(os.Environ(), "OTHER_VAR=other_value")
		err = RunCmdWithEnv(t.Context(), env, "go", "run", programPath)
		if err == nil {
			t.Error("Expected failure when TEST_VAR is not set")
		}
	})

	t.Run("works with multiple environment variables", func(t *testing.T) {
		env := append(os.Environ(), "TEST_VAR=test_value", "OTHER_VAR=other_value")
		err = RunCmdWithEnv(t.Context(), env, "go", "run", programPath)
		if err != nil {
			t.Errorf("Expected success with multiple env vars, got: %v", err)
		}
	})
}

func TestRunCmdInDir(t *testing.T) {
	tmpDir := t.TempDir()

	// Create a subdirectory
	subDir := filepath.Join(tmpDir, "subdir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("Failed to create subdirectory: %v", err)
	}

	tests := []struct {
		name      string
		dir       string
		expectErr bool
	}{
		{
			name:      "run command in valid directory",
			dir:       tmpDir,
			expectErr: false,
		},
		{
			name:      "run command in subdirectory",
			dir:       subDir,
			expectErr: false,
		},
		{
			name:      "run command in nonexistent directory",
			dir:       filepath.Join(tmpDir, "nonexistent"),
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := RunCmdInDir(t.Context(), tt.dir, "go", "version")
			if (err != nil) != tt.expectErr {
				t.Errorf("RunCmdInDir() error = %v, expectErr %v", err, tt.expectErr)
			}
		})
	}
}

// removeWhenReleased removes dir, retrying for up to 15 seconds while another
// process still has a file in it open.
func removeWhenReleased(dir string) {
	deadline := time.Now().Add(15 * time.Second)
	for os.RemoveAll(dir) != nil && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
	}
}

func TestRunCmdInDirWithStderr(t *testing.T) {
	stderrFile := func(t *testing.T) *os.File {
		t.Helper()
		f, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = f.Close() })
		return f
	}

	t.Run("stdout is not written to the file", func(t *testing.T) {
		f := stderrFile(t)
		require.NoError(t, RunCmdInDirWithStderr(t.Context(), t.TempDir(), f, "go", "version"))
		got, err := os.ReadFile(f.Name())
		require.NoError(t, err)
		assert.Empty(t, string(got))
	})

	t.Run("stderr is written to the file", func(t *testing.T) {
		f := stderrFile(t)
		err := RunCmdInDirWithStderr(t.Context(), t.TempDir(), f, "go", "no-such-command")
		require.ErrorContains(t, err, "failed to run command")
		got, readErr := os.ReadFile(f.Name())
		require.NoError(t, readErr)
		assert.Contains(t, string(got), "no-such-command")
	})

	t.Run("nil file", func(t *testing.T) {
		require.ErrorContains(t, RunCmdInDirWithStderr(t.Context(), t.TempDir(), nil, "go", "no-such-command"),
			"failed to run command")
	})

	t.Run("a process left running does not hold it up", func(t *testing.T) {
		// The command exits at once and leaves a process with its standard
		// error open for about 8 seconds.
		binDir := t.TempDir()
		name, script := "leave-child", "#!/bin/sh\nsleep 8 &\nexit 0\n"
		if IsWindows() {
			name, script = "leave-child.bat", "@echo off\r\nstart /b ping -n 9 127.0.0.1 >nul\r\nexit /b 0\r\n"
		}
		require.NoError(t, os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755))
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		dir := t.TempDir()
		f, err := os.Create(filepath.Join(dir, "stderr"))
		require.NoError(t, err)
		// On Windows the process left running keeps dir and the file open, and
		// t.TempDir cannot remove them until it exits.
		t.Cleanup(func() {
			_ = f.Close()
			removeWhenReleased(dir)
		})

		start := time.Now()
		require.NoError(t, RunCmdInDirWithStderr(t.Context(), dir, f, "leave-child"))
		assert.Less(t, time.Since(start), 5*time.Second)
	})
}

func TestRunCmdErrorMessages(t *testing.T) {
	t.Run("error message includes command path", func(t *testing.T) {
		err := RunCmd(t.Context(), "nonexistent-command-xyz", "arg1", "arg2")
		if err == nil {
			t.Fatal("Expected error, got nil")
		}
		errMsg := err.Error()
		if !strings.Contains(errMsg, "nonexistent-command-xyz") {
			t.Errorf("Error message should contain command name, got: %s", errMsg)
		}
	})

	t.Run("error message includes directory for RunCmdInDir", func(t *testing.T) {
		cwd, err := os.Getwd()
		if err != nil {
			t.Fatalf("Failed to get current working directory: %v", err)
		}
		dir := filepath.Join(cwd, "nonexistent", "dir")
		err = RunCmdInDir(t.Context(), dir, "go", "version")
		if err == nil {
			t.Fatal("Expected error, got nil")
		}
		errMsg := err.Error()
		if !strings.Contains(errMsg, dir) {
			t.Errorf("Error message should contain directory %q, got: %s", dir, errMsg)
		}
	})
}

func TestWrapExitCode(t *testing.T) {
	if os.Getenv("OTELC_TEST_EXIT_CODE") == "3" {
		os.Exit(3)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWrapExitCode$")
	cmd.Env = append(os.Environ(), "OTELC_TEST_EXIT_CODE=3")
	exitErr := cmd.Run()
	require.Error(t, exitErr)
	plainErr := ex.New("go not found")

	for _, tt := range []struct {
		name string
		err  error
		code int
	}{
		{name: "nil error", err: nil},
		{name: "plain error", err: plainErr},
		{name: "exit error", err: exitErr, code: 3},
		{name: "wrapped exit error", err: fmt.Errorf("running the tool: %w", exitErr), code: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := WrapExitCode(tt.err)
			if tt.code == 0 {
				assert.Equal(t, tt.err, got)
				return
			}
			var codeErr *ExitCodeError
			require.ErrorAs(t, got, &codeErr)
			assert.Equal(t, tt.code, codeErr.Code)
			assert.EqualError(t, got, "exit status 3")
		})
	}
}

func TestRunCmdCancelSendsInterruptBeforeKilling(t *testing.T) {
	if IsWindows() {
		t.Skip("os.Interrupt is not implemented on Windows; Cancel keeps the default Kill")
	}

	marker := filepath.Join(t.TempDir(), "trapped")
	ctx, cancel := context.WithCancel(t.Context())
	start := time.Now()
	errCh := make(chan error, 1)
	go func() {
		// trap writes the marker only if the shell receives SIGINT, not
		// SIGKILL: SIGKILL cannot be trapped or handled at all. A busy loop
		// of short sleeps, rather than one long sleep, lets the shell notice
		// the signal between iterations instead of blocking in a single
		// wait() call until it completes.
		errCh <- RunCmd(ctx, "sh", "-c",
			"trap 'touch "+marker+"; exit 0' INT; while true; do sleep 0.05; done")
	}()

	// Give the shell a moment to install its trap before canceling.
	time.Sleep(200 * time.Millisecond)
	cancel()

	select {
	case <-errCh:
		// A canceled context makes exec.Cmd.Run report ctx.Err() regardless
		// of how the process exited, so the error itself is not meaningful
		// here; what matters is that it returned promptly (not after
		// cancelGrace's hard-kill fallback) and the trap actually ran.
		if elapsed := time.Since(start); elapsed >= cancelGrace {
			t.Errorf("RunCmd took %s to return, want well under the %s kill grace, "+
				"suggesting SIGINT did not reach the process", elapsed, cancelGrace)
		}
	case <-time.After(cancelGrace + 5*time.Second):
		t.Fatal("RunCmd did not return after the context was canceled")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("marker file not written, want the process to have caught SIGINT: %v", err)
	}
}

func TestBuildFlagsRoundTrip(t *testing.T) {
	tests := []struct {
		name  string
		flags []string
	}{
		{
			name:  "simple flags",
			flags: []string{"-race", "-tags=foo"},
		},
		{
			name:  "flags with spaces in values",
			flags: []string{"-tags", "foo bar baz"},
		},
		{
			name:  "modfile with spaces in path",
			flags: []string{"-modfile", "/path/with spaces/go.mod"},
		},
		{
			name:  "mixed flags with spaces",
			flags: []string{"-race", "-tags", "integration e2e", "-mod=vendor"},
		},
		{
			name:  "empty flags",
			flags: []string{},
		},
		{
			name:  "nil flags",
			flags: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encoded := EncodeBuildFlags(tt.flags)
			if len(tt.flags) == 0 {
				if encoded != "" {
					t.Errorf("EncodeBuildFlags(%v) = %q, expected empty", tt.flags, encoded)
				}
				return
			}

			// Set environment variable and read back
			t.Setenv(EnvOtelcBuildFlags, encoded)
			result := GetBuildFlags()

			if len(result) != len(tt.flags) {
				t.Errorf("GetBuildFlags() returned %d flags, expected %d", len(result), len(tt.flags))
				return
			}

			for i, f := range tt.flags {
				if result[i] != f {
					t.Errorf("GetBuildFlags()[%d] = %q, expected %q", i, result[i], f)
				}
			}
		})
	}
}

func TestGetBuildFlags_InvalidJSON(t *testing.T) {
	t.Setenv(EnvOtelcBuildFlags, "not valid json")
	result := GetBuildFlags()
	if result != nil {
		t.Errorf("GetBuildFlags() with invalid JSON should return nil, got %v", result)
	}
}

func TestGetBuildFlags_Empty(t *testing.T) {
	// Ensure env var is not set
	t.Setenv(EnvOtelcBuildFlags, "")
	result := GetBuildFlags()
	if result != nil {
		t.Errorf("GetBuildFlags() with empty env should return nil, got %v", result)
	}
}

func TestListFiles_HiddenFileDoesNotSkipSiblings(t *testing.T) {
	tmpDir := t.TempDir()

	visible1 := filepath.Join(tmpDir, "visible1.txt")
	hidden := filepath.Join(tmpDir, ".hidden")
	visible2 := filepath.Join(tmpDir, "visible2.txt")

	for _, file := range []string{visible1, hidden, visible2} {
		err := os.WriteFile(file, []byte("test"), 0o644)
		if err != nil {
			t.Fatalf("failed to create test file %s: %v", file, err)
		}
	}

	files, err := ListFiles(tmpDir)
	if err != nil {
		t.Fatalf("ListFiles() error = %v", err)
	}

	var foundVisible1, foundVisible2 bool

	for _, file := range files {
		switch filepath.Base(file) {
		case "visible1.txt":
			foundVisible1 = true
		case "visible2.txt":
			foundVisible2 = true
		case ".hidden":
			t.Fatal("hidden file should not be returned")
		}
	}

	if !foundVisible1 || !foundVisible2 {
		t.Fatalf("expected visible sibling files to be returned, got %v", files)
	}
}

func TestListFiles_SkipsHiddenDirectories(t *testing.T) {
	tmpDir := t.TempDir()

	hiddenDir := filepath.Join(tmpDir, ".git")
	err := os.MkdirAll(hiddenDir, 0o755)
	if err != nil {
		t.Fatalf("failed to create hidden directory: %v", err)
	}

	err = os.WriteFile(filepath.Join(hiddenDir, "config"), []byte("test"), 0o644)
	if err != nil {
		t.Fatalf("failed to create hidden file: %v", err)
	}

	visible := filepath.Join(tmpDir, "visible.txt")
	err = os.WriteFile(visible, []byte("test"), 0o644)
	if err != nil {
		t.Fatalf("failed to create visible file: %v", err)
	}

	files, err := ListFiles(tmpDir)
	if err != nil {
		t.Fatalf("ListFiles() error = %v", err)
	}

	for _, file := range files {
		if strings.Contains(file, ".git") {
			t.Fatalf("hidden directory contents should not be returned: %v", files)
		}
	}

	var foundVisible bool

	for _, file := range files {
		if filepath.Base(file) == "visible.txt" {
			foundVisible = true
		}
	}

	if !foundVisible {
		t.Fatal("expected visible file to be returned")
	}
}

func TestListFiles_HiddenRoot(t *testing.T) {
	tmpDir := t.TempDir()

	hiddenDir := filepath.Join(tmpDir, ".hidden")
	require.NoError(t, os.MkdirAll(hiddenDir, 0o755))

	file := filepath.Join(hiddenDir, "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("hello"), 0o644))

	files, err := ListFiles(hiddenDir)
	require.NoError(t, err)

	require.Len(t, files, 1)
	require.Equal(t, file, files[0])
}

func TestCopyFile(t *testing.T) {
	tmpDir := t.TempDir()

	src := filepath.Join(tmpDir, "src.txt")
	dst := filepath.Join(tmpDir, "dst.txt")
	content := []byte("hello world")

	if err := os.WriteFile(src, content, 0o644); err != nil {
		t.Fatalf("failed to write src: %v", err)
	}

	if err := CopyFile(src, dst); err != nil {
		t.Fatalf("CopyFile failed: %v", err)
	}

	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("failed to read dst: %v", err)
	}

	if string(got) != string(content) {
		t.Errorf("got content %q, want %q", string(got), string(content))
	}
}

func TestCopyFileNestedDirectory(t *testing.T) {
	tmpDir := t.TempDir()

	src := filepath.Join(tmpDir, "src_nested.txt")
	dst := filepath.Join(tmpDir, "a", "b", "c", "dst_nested.txt")
	content := []byte("nested hello")

	if err := os.WriteFile(src, content, 0o644); err != nil {
		t.Fatalf("failed to write src: %v", err)
	}

	if err := CopyFile(src, dst); err != nil {
		t.Fatalf("CopyFile failed: %v", err)
	}

	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("failed to read dst: %v", err)
	}

	if string(got) != string(content) {
		t.Errorf("got content %q, want %q", string(got), string(content))
	}
}

func TestCopyFilePreservesPermissions(t *testing.T) {
	if IsWindows() {
		t.Skip("Skipping permission test on Windows")
	}

	tmpDir := t.TempDir()

	src := filepath.Join(tmpDir, "src_perms.txt")
	dst := filepath.Join(tmpDir, "dst_perms.txt")

	if err := os.WriteFile(src, []byte("perms"), 0o700); err != nil {
		t.Fatalf("failed to write src: %v", err)
	}

	if err := CopyFile(src, dst); err != nil {
		t.Fatalf("CopyFile failed: %v", err)
	}

	info, err := os.Stat(dst)
	if err != nil {
		t.Fatalf("failed to stat dst: %v", err)
	}

	if info.Mode().Perm() != 0o700 {
		t.Errorf("got perm %o, want %o", info.Mode().Perm(), 0o700)
	}
}

func TestCopyFileSourceDoesNotExist(t *testing.T) {
	tmpDir := t.TempDir()

	err := CopyFile(
		filepath.Join(tmpDir, "nonexistent"),
		filepath.Join(tmpDir, "out"),
	)

	if err == nil {
		t.Error("expected error for nonexistent source")
	}
}

func TestCopyFileSameFile(t *testing.T) {
	tmpDir := t.TempDir()

	src := filepath.Join(tmpDir, "same.txt")
	content := []byte("hello")

	if err := os.WriteFile(src, content, 0o644); err != nil {
		t.Fatalf("failed to write src: %v", err)
	}

	if err := CopyFile(src, src); err != nil {
		t.Fatalf("CopyFile failed: %v", err)
	}

	got, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("failed to read src: %v", err)
	}

	if string(got) != string(content) {
		t.Errorf("got %q, want %q", got, content)
	}
}

func TestWriteFileAtomic(t *testing.T) {
	for _, tt := range []struct {
		name        string
		initialData []byte
		initialPerm os.FileMode
		writePerm   []os.FileMode
		wantPerm    os.FileMode
	}{
		{
			name:      "new file uses default permissions",
			writePerm: nil,
			wantPerm:  0o644,
		},
		{
			name:      "new file uses provided permissions",
			writePerm: []os.FileMode{0o600},
			wantPerm:  0o600,
		},
		{
			name:        "existing file preserves permissions",
			initialData: []byte("old"),
			initialPerm: 0o755,
			writePerm:   nil,
			wantPerm:    0o755,
		},
		{
			name:        "existing file uses provided permissions",
			initialData: []byte("old"),
			initialPerm: 0o755,
			writePerm:   []os.FileMode{0o600},
			wantPerm:    0o600,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.txt")

			if tt.initialData != nil {
				require.NoError(t, os.WriteFile(path, tt.initialData, tt.initialPerm))
				require.NoError(t, os.Chmod(path, tt.initialPerm))
			}
			require.NoError(t, WriteFileAtomic(path, []byte("new content"), tt.writePerm...))

			got, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			require.Equal(t, []byte("new content"), got)

			if runtime.GOOS != "windows" {
				info, statErr := os.Stat(path)
				require.NoError(t, statErr)
				require.Equal(t, tt.wantPerm, info.Mode().Perm())
			}

			matches, matchesErr := filepath.Glob(filepath.Join(filepath.Dir(path), filepath.Base(path)+".tmp-*"))
			require.NoError(t, matchesErr)
			require.Empty(t, matches)
		})
	}
}

func TestWriteFileAtomic_FollowsSymlink(t *testing.T) {
	root := t.TempDir()
	realDir := filepath.Join(root, "real")
	linkDir := filepath.Join(root, "link")
	require.NoError(t, os.MkdirAll(realDir, 0o755))
	require.NoError(t, os.MkdirAll(linkDir, 0o755))
	target := filepath.Join(realDir, "go.mod")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o644))

	link := filepath.Join(linkDir, "go.mod")
	if err := os.Symlink(filepath.Join("..", "real", "go.mod"), link); err != nil {
		t.Skipf("symlinks are not available: %v", err)
	}

	require.NoError(t, WriteFileAtomic(link, []byte("new content")))

	info, err := os.Lstat(link)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSymlink, "the link must stay a link")
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "new content", string(got), "the file the link points to must be updated")

	for _, dir := range []string{realDir, linkDir} {
		matches, globErr := filepath.Glob(filepath.Join(dir, "*.tmp-*"))
		require.NoError(t, globErr)
		assert.Empty(t, matches)
	}
}

func TestWriteFileAtomic_DanglingSymlink(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(root, "go.mod")
	if err := os.Symlink(filepath.Join(root, "missing"), link); err != nil {
		t.Skipf("symlinks are not available: %v", err)
	}

	require.NoError(t, WriteFileAtomic(link, []byte("new content")))

	got, err := os.ReadFile(link)
	require.NoError(t, err)
	assert.Equal(t, "new content", string(got))
}

func TestCRC32(t *testing.T) {
	// CRC32 is deterministic and returns a decimal string.
	got := CRC32("hello")
	assert.Equal(t, CRC32("hello"), got, "must be deterministic")
	assert.NotEqual(t, CRC32("hello"), CRC32("world"), "distinct inputs differ")

	// The empty string hashes to 0.
	assert.Equal(t, "0", CRC32(""))
}

func TestIsUnixAndIsWindows(t *testing.T) {
	// Exactly the current platform family must report true; the two are
	// mutually exclusive on every supported OS.
	assert.NotEqual(t, isUnix(), IsWindows())
}

func TestNormalizePath(t *testing.T) {
	// NormalizePath cleans and converts separators to forward slashes.
	assert.Equal(t, "a/b/c", NormalizePath("a/b/./c"))
	assert.Equal(t, "a/c", NormalizePath("a/b/../c"))
	assert.Equal(t, ".", NormalizePath(""))
}

func TestUsageErrorf(t *testing.T) {
	err := UsageErrorf("otelc %s takes no arguments, got %q", "version", "extra")

	usageErr, ok := errors.AsType[*UsageError](err)
	require.True(t, ok)
	assert.Equal(t, `otelc version takes no arguments, got "extra"`, usageErr.Error())
}
