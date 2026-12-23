// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otelc/tool/util"
)

func TestParseTypes(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    []profileType
		wantErr string
	}{
		{
			name:  "single cpu",
			input: "cpu",
			want:  []profileType{profileTypeCPU},
		},
		{
			name:  "single heap",
			input: "heap",
			want:  []profileType{profileTypeHeap},
		},
		{
			name:  "single trace",
			input: "trace",
			want:  []profileType{profileTypeTrace},
		},
		{
			name:  "all three",
			input: "cpu,heap,trace",
			want:  []profileType{profileTypeCPU, profileTypeHeap, profileTypeTrace},
		},
		{
			name:  "spaces around entries trimmed",
			input: "cpu, heap",
			want:  []profileType{profileTypeCPU, profileTypeHeap},
		},
		{
			name:  "leading and trailing whitespace",
			input: "  cpu,heap  ",
			want:  []profileType{profileTypeCPU, profileTypeHeap},
		},
		{
			name:  "empty string",
			input: "",
			want:  nil,
		},
		{
			name:  "whitespace only",
			input: "   ",
			want:  nil,
		},
		{
			name:    "unknown type",
			input:   "goroutine",
			wantErr: "unrecognized",
		},
		{
			name:    "mixed valid and invalid",
			input:   "cpu,invalid",
			wantErr: "unrecognized",
		},
		{
			name:    "pprof builtin not accepted",
			input:   "allocs",
			wantErr: "unrecognized",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseProfileTypes(tt.input)

			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("parseProfileTypes(%q) = nil error, want error containing %q", tt.input, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf(
						"parseProfileTypes(%q) error = %q, want it to contain %q",
						tt.input,
						err.Error(),
						tt.wantErr,
					)
				}
				if _, ok := errors.AsType[*util.UsageError](err); !ok {
					t.Fatalf("parseProfileTypes(%q) error = %v, want a *util.UsageError", tt.input, err)
				}
				return
			}

			if err != nil {
				t.Fatalf("parseProfileTypes(%q) unexpected error: %v", tt.input, err)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("parseProfileTypes(%q) mismatch (-want +got):\n%s", tt.input, diff)
			}
		})
	}
}

func TestStartStopCPU(t *testing.T) {
	dir := t.TempDir()

	s, err := startProfileSession(dir, []profileType{profileTypeCPU})
	if err != nil {
		t.Fatalf("startProfileSession() error: %v", err)
	}

	if stopErr := s.stop(); stopErr != nil {
		t.Fatalf("stop() error: %v", stopErr)
	}

	path := filepath.Join(dir, fmt.Sprintf("otelc-cpu-%d.pprof", os.Getpid()))
	assertFileExists(t, path)
}

func TestStartStopHeap(t *testing.T) {
	dir := t.TempDir()

	s, err := startProfileSession(dir, []profileType{profileTypeHeap})
	if err != nil {
		t.Fatalf("startProfileSession() error: %v", err)
	}

	if stopErr := s.stop(); stopErr != nil {
		t.Fatalf("stop() error: %v", stopErr)
	}

	path := filepath.Join(dir, fmt.Sprintf("otelc-heap-%d.pprof", os.Getpid()))
	assertFileExists(t, path)
}

func TestStartStopTrace(t *testing.T) {
	dir := t.TempDir()

	s, err := startProfileSession(dir, []profileType{profileTypeTrace})
	if err != nil {
		t.Fatalf("startProfileSession() error: %v", err)
	}

	if stopErr := s.stop(); stopErr != nil {
		t.Fatalf("stop() error: %v", stopErr)
	}

	path := filepath.Join(dir, fmt.Sprintf("otelc-%d.trace", os.Getpid()))
	assertFileExists(t, path)
}

func TestStartStopAll(t *testing.T) {
	dir := t.TempDir()
	pid := os.Getpid()

	s, err := startProfileSession(dir, []profileType{profileTypeCPU, profileTypeHeap, profileTypeTrace})
	if err != nil {
		t.Fatalf("startProfileSession() error: %v", err)
	}

	if stopErr := s.stop(); stopErr != nil {
		t.Fatalf("stop() error: %v", stopErr)
	}

	assertFileExists(t, filepath.Join(dir, fmt.Sprintf("otelc-cpu-%d.pprof", pid)))
	assertFileExists(t, filepath.Join(dir, fmt.Sprintf("otelc-heap-%d.pprof", pid)))
	assertFileExists(t, filepath.Join(dir, fmt.Sprintf("otelc-%d.trace", pid)))
}

func TestStopNilSession(t *testing.T) {
	var s *profileSession
	if err := s.stop(); err != nil {
		t.Errorf("stop() on nil session returned error: %v", err)
	}
}

func TestStartCreatesDirectory(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "nested", "profile", "dir")

	s, err := startProfileSession(dir, []profileType{profileTypeHeap})
	if err != nil {
		t.Fatalf("startProfileSession() error: %v", err)
	}
	t.Cleanup(func() {
		if stopErr := s.stop(); stopErr != nil {
			t.Errorf("stop() cleanup error: %v", stopErr)
		}
	})

	if _, statErr := os.Stat(dir); os.IsNotExist(statErr) {
		t.Errorf("startProfileSession() did not create directory %q", dir)
	}
}

func TestStartInvalidDir(t *testing.T) {
	// Create a regular file, then try to use it as a directory — MkdirAll fails on all platforms.
	f, createErr := os.CreateTemp(t.TempDir(), "not-a-dir")
	if createErr != nil {
		t.Fatalf("create temp file: %v", createErr)
	}
	_ = f.Close()

	_, err := startProfileSession(filepath.Join(f.Name(), "subdir"), []profileType{profileTypeHeap})
	if err == nil {
		t.Fatal("startProfileSession() with invalid dir returned nil error, want error")
	}
}

func TestMerge(t *testing.T) {
	dir := t.TempDir()

	// Produce a real PID-stamped heap profile to merge.
	s, err := startProfileSession(dir, []profileType{profileTypeHeap})
	if err != nil {
		t.Fatalf("startProfileSession() error: %v", err)
	}
	if stopErr := s.stop(); stopErr != nil {
		t.Fatalf("stop() error: %v", stopErr)
	}
	pidFile := filepath.Join(dir, fmt.Sprintf("otelc-heap-%d.pprof", os.Getpid()))
	assertFileExists(t, pidFile)

	if mergeErr := mergeProfiles(context.Background(), dir, []profileType{profileTypeHeap}); mergeErr != nil {
		t.Fatalf("mergeProfiles() error: %v", mergeErr)
	}

	// The merged file is written and the PID-stamped input is removed.
	assertFileExists(t, filepath.Join(dir, "otelc-heap.pprof"))
	if _, statErr := os.Stat(pidFile); !os.IsNotExist(statErr) {
		t.Errorf("expected PID-stamped file %q to be removed after merge", pidFile)
	}
}

func TestMergeTraceSkipped(t *testing.T) {
	dir := t.TempDir()

	// profileTypeTrace profiles cannot be merged, so mergeProfiles is a no-op for them and must not
	// create a merged trace file.
	if err := mergeProfiles(context.Background(), dir, []profileType{profileTypeTrace}); err != nil {
		t.Fatalf("mergeProfiles() error: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "otelc-trace.pprof")); !os.IsNotExist(statErr) {
		t.Error("mergeProfiles() must not create a merged trace file")
	}
}

func TestMergeNoFiles(t *testing.T) {
	// With no matching profile files present, mergeProfiles succeeds without writing anything.
	if err := mergeProfiles(
		context.Background(),
		t.TempDir(),
		[]profileType{profileTypeHeap, profileTypeCPU},
	); err != nil {
		t.Fatalf("mergeProfiles() error: %v", err)
	}
}

// assertFileExists fails the test if the file does not exist or is empty.
func assertFileExists(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		t.Errorf("expected file %q to exist, but it does not", path)
		return
	}
	if err != nil {
		t.Errorf("stat %q: %v", path, err)
		return
	}
	if info.Size() == 0 {
		t.Errorf("expected file %q to be non-empty", path)
	}
}

func TestStartCPUCreateFileError(t *testing.T) {
	dir := t.TempDir()
	// A directory occupying the CPU profile path makes os.Create fail.
	path := filepath.Join(dir, fmt.Sprintf("otelc-cpu-%d.pprof", os.Getpid()))
	require.NoError(t, os.Mkdir(path, 0o755))

	_, err := startProfileSession(dir, []profileType{profileTypeCPU})
	require.Error(t, err)
	require.ErrorContains(t, err, "create CPU profile")
}

func TestStartCPUProfileAlreadyRunning(t *testing.T) {
	dir := t.TempDir()
	f, err := os.CreateTemp(t.TempDir(), "cpu")
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, pprof.StartCPUProfile(f))
	defer pprof.StopCPUProfile()

	_, err = startProfileSession(dir, []profileType{profileTypeCPU})
	require.Error(t, err)
	require.ErrorContains(t, err, "start CPU profile")
}

func TestStartTraceCreateFileError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, fmt.Sprintf("otelc-%d.trace", os.Getpid()))
	require.NoError(t, os.Mkdir(path, 0o755))

	_, err := startProfileSession(dir, []profileType{profileTypeTrace})
	require.Error(t, err)
	require.ErrorContains(t, err, "create trace file")
}

func TestStartTraceAlreadyRunning(t *testing.T) {
	dir := t.TempDir()
	f, err := os.CreateTemp(t.TempDir(), "trace")
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, trace.Start(f))
	defer trace.Stop()

	_, err = startProfileSession(dir, []profileType{profileTypeTrace})
	require.Error(t, err)
	require.ErrorContains(t, err, "start execution trace")
}

func TestStopCPUCloseError(t *testing.T) {
	dir := t.TempDir()
	s, err := startProfileSession(dir, []profileType{profileTypeCPU})
	require.NoError(t, err)
	require.NotNil(t, s.cpuFile)
	require.NoError(t, s.cpuFile.Close())

	stopErr := s.stop()
	require.Error(t, stopErr)
	require.ErrorContains(t, stopErr, "close CPU profile")
}

func TestStopTraceCloseError(t *testing.T) {
	dir := t.TempDir()
	s, err := startProfileSession(dir, []profileType{profileTypeTrace})
	require.NoError(t, err)
	require.NotNil(t, s.traceFile)
	require.NoError(t, s.traceFile.Close())

	stopErr := s.stop()
	require.Error(t, stopErr)
	require.ErrorContains(t, stopErr, "close trace file")
}

func TestWriteHeapProfileCreateError(t *testing.T) {
	s := &profileSession{dir: t.TempDir()}
	path := filepath.Join(s.dir, fmt.Sprintf("otelc-heap-%d.pprof", os.Getpid()))
	require.NoError(t, os.Mkdir(path, 0o755))

	err := s.writeHeapProfile()
	require.Error(t, err)
	require.ErrorContains(t, err, "create heap profile")
}

// TestMergeDirWithGlobCharacters checks that a profile directory whose name
// contains glob meta-characters is merged like any other. The directory comes
// from the user's --profile-path, so it can be anything.
func TestMergeDirWithGlobCharacters(t *testing.T) {
	for _, name := range []string{"a[", "profiles[1]", "run[0-9]"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), name)

			s, err := startProfileSession(dir, []profileType{profileTypeHeap})
			require.NoError(t, err)
			require.NoError(t, s.stop())
			pidFile := filepath.Join(dir, fmt.Sprintf("otelc-heap-%d.pprof", os.Getpid()))
			assertFileExists(t, pidFile)

			require.NoError(t, mergeProfiles(context.Background(), dir, []profileType{profileTypeHeap}))

			assertFileExists(t, filepath.Join(dir, "otelc-heap.pprof"))
			_, statErr := os.Stat(pidFile)
			require.True(t, os.IsNotExist(statErr), "PID-stamped file %q should be removed after merge", pidFile)
		})
	}
}

func TestMergeTypeReadDirError(t *testing.T) {
	// A NUL byte makes the directory scan fail with something other than "does not exist".
	err := mergeProfileType(context.Background(), "bad\x00dir", profileTypeCPU)
	require.Error(t, err)
	require.ErrorContains(t, err, "read profile directory")
}

func TestMergeReturnsMergeError(t *testing.T) {
	err := mergeProfiles(context.Background(), "bad\x00dir", []profileType{profileTypeCPU})
	require.Error(t, err)
}

func TestMergeMissingDir(t *testing.T) {
	// Nothing was written, so there is nothing to merge and no error.
	dir := filepath.Join(t.TempDir(), "never-created")
	require.NoError(t, mergeProfiles(context.Background(), dir, []profileType{profileTypeCPU}))
}

func TestMergeIgnoresUnrelatedFiles(t *testing.T) {
	dir := t.TempDir()
	// None of these is a PID-stamped CPU profile, so there is nothing to merge
	// and no merged file may be produced.
	for _, name := range []string{"otelc-heap-1.pprof", "otelc-cpu-1.trace", "notes-cpu-1.pprof"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("data"), 0o644))
	}
	require.NoError(t, os.Mkdir(filepath.Join(dir, "otelc-cpu-2.pprof"), 0o755))

	require.NoError(t, mergeProfileType(context.Background(), dir, profileTypeCPU))
	_, statErr := os.Stat(filepath.Join(dir, "otelc-cpu.pprof"))
	require.True(t, os.IsNotExist(statErr), "no merged file expected")
}

func TestMergeTypeCreateOutputError(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "otelc-cpu-1.pprof"), []byte("data"), 0o644))
	// The merged output path is blocked by a directory.
	require.NoError(t, os.Mkdir(filepath.Join(dir, "otelc-cpu.pprof"), 0o755))

	err := mergeProfileType(context.Background(), dir, profileTypeCPU)
	require.Error(t, err)
	require.ErrorContains(t, err, "create merged")
}

func TestMergeTypeGoToolFailsWithStderr(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "otelc-cpu-1.pprof"), []byte("data"), 0o644))

	bin := t.TempDir()
	if runtime.GOOS == "windows" {
		script := filepath.Join(bin, "go.bat")
		require.NoError(t, os.WriteFile(script, []byte("@echo merge failed 1>&2\r\nexit /b 1\r\n"), 0o644))
	} else {
		script := filepath.Join(bin, "go")
		require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nprintf 'merge failed\n' 1>&2\nexit 1\n"), 0o755))
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	err := mergeProfileType(context.Background(), dir, profileTypeCPU)
	require.Error(t, err)
	require.ErrorContains(t, err, "merge failed")
}

func TestMergeTypeGoToolFailsWithoutStderr(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "otelc-cpu-1.pprof"), []byte("data"), 0o644))

	bin := t.TempDir()
	if runtime.GOOS == "windows" {
		script := filepath.Join(bin, "go.bat")
		require.NoError(t, os.WriteFile(script, []byte("@exit /b 1\r\n"), 0o644))
	} else {
		script := filepath.Join(bin, "go")
		require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o755))
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	err := mergeProfileType(context.Background(), dir, profileTypeCPU)
	require.Error(t, err)
}

func TestStopHeapWriteError(t *testing.T) {
	dir := t.TempDir()
	s, err := startProfileSession(dir, []profileType{profileTypeHeap})
	require.NoError(t, err)
	require.NotNil(t, s)

	path := filepath.Join(dir, fmt.Sprintf("otelc-heap-%d.pprof", os.Getpid()))
	require.NoError(t, os.Mkdir(path, 0o755))

	stopErr := s.stop()
	require.Error(t, stopErr)
	require.ErrorContains(t, stopErr, "write heap profile")
}

func TestMergeTypeGoToolNotFound(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "otelc-cpu-1.pprof"), []byte("data"), 0o644))
	t.Setenv("PATH", "")

	err := mergeProfileType(context.Background(), dir, profileTypeCPU)
	require.Error(t, err)
	require.ErrorContains(t, err, "merge cpu profiles")
}
