// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsRuleFile(t *testing.T) {
	tests := map[string]bool{
		"otelc.yaml":        true,
		"otelc.yml":         true,
		"client.otelc.yaml": true,
		"server.otelc.yml":  true,
		"rules.yaml":        false,
		"rules.yml":         false,
		"otelc.client.yaml": false,
		"otelc":             false,
		"otelc.txt":         false,
		"otelc.yaml.bak":    false,
	}

	for filename, expected := range tests {
		t.Run(filename, func(t *testing.T) {
			assert.Equal(t, expected, IsRuleFile(filename))
		})
	}
}

func TestEscapePackagePathKeepsPackagesWithSameBasenameSeparate(t *testing.T) {
	assert.Equal(t, "example_com_app_cmd_client", EscapePackagePath("example.com/app/cmd/client"))
	assert.Equal(t, "example_com_app_internal_client", EscapePackagePath("example.com/app/internal/client"))
}

// TestLinknameSymbolPrefix uses the cases of the toolchain's own
// cmd/internal/objabi escapeTests, plus the instrumentation paths that
// motivated the escaping.
func TestLinknameSymbolPrefix(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		// Unchanged: no dot in the last element and nothing else to escape.
		{"", ""},
		{"runtime", "runtime"},
		{"foo/bar/v1", "foo/bar/v1"},
		{"f.o.o/b.a.r/v1", "f.o.o/b.a.r/v1"},
		{"golang.org/x/tools/godoc", "golang.org/x/tools/godoc"},
		{
			"go.opentelemetry.io/otelc/instrumentation/github.com/IBM/sarama",
			"go.opentelemetry.io/otelc/instrumentation/github.com/IBM/sarama",
		},
		// '.' is escaped only in the last element.
		{"foo/bar/v.1", "foo/bar/v%2e1"},
		{"f.o.o/b.a.r/v..1.", "f.o.o/b.a.r/v%2e%2e1%2e"},
		{"foo.bar/baz.quux", "foo.bar/baz%2equux"},
		{
			"go.opentelemetry.io/otelc/instrumentation/github.com/nats-io/nats.go",
			"go.opentelemetry.io/otelc/instrumentation/github.com/nats-io/nats%2ego",
		},
		// '%', control and non-ASCII bytes are escaped in every element.
		{"f.o.o/b.a.r/v%1", "f.o.o/b.a.r/v%251"},
		{"%foo%bar", "%25foo%25bar"},
		{"\x01\x00\x7F\u263a", "%01%00%7f%e2%98%ba"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			assert.Equal(t, tt.want, LinknameSymbolPrefix(tt.path))
		})
	}
}

func TestVersionInRange(t *testing.T) {
	tests := []struct {
		name           string
		version        string
		versionRange   string
		expectedResult bool
	}{
		{
			name:           "no version range specified - always matches",
			version:        "v1.5.0",
			versionRange:   "",
			expectedResult: true,
		},
		{
			name:           "version exactly at start of range",
			version:        "v1.0.0",
			versionRange:   "v1.0.0,v2.0.0",
			expectedResult: true,
		},
		{
			name:           "version in middle of range",
			version:        "v1.5.0",
			versionRange:   "v1.0.0,v2.0.0",
			expectedResult: true,
		},
		{
			name:           "version just before end of range",
			version:        "v1.9.9",
			versionRange:   "v1.0.0,v2.0.0",
			expectedResult: true,
		},
		{
			name:           "version exactly at end of range - excluded",
			version:        "v2.0.0",
			versionRange:   "v1.0.0,v2.0.0",
			expectedResult: false,
		},
		{
			name:           "version after end of range",
			version:        "v2.1.0",
			versionRange:   "v1.0.0,v2.0.0",
			expectedResult: false,
		},
		{
			name:           "version before start of range",
			version:        "v0.9.0",
			versionRange:   "v1.0.0,v2.0.0",
			expectedResult: false,
		},
		{
			name:           "pre-release version in range",
			version:        "v1.5.0-alpha",
			versionRange:   "v1.0.0,v2.0.0",
			expectedResult: true,
		},
		{
			name:           "patch version in range",
			version:        "v1.5.3",
			versionRange:   "v1.0.0,v2.0.0",
			expectedResult: true,
		},
		{
			name:           "major version jump",
			version:        "v3.0.0",
			versionRange:   "v1.0.0,v2.0.0",
			expectedResult: false,
		},
		{
			name:           "zero major version",
			version:        "v0.5.0",
			versionRange:   "v0.1.0,v1.0.0",
			expectedResult: true,
		},
		{
			name:           "narrow version range",
			version:        "v1.2.3",
			versionRange:   "v1.2.0,v1.3.0",
			expectedResult: true,
		},
		{
			name:           "version with build metadata",
			version:        "v1.5.0+build123",
			versionRange:   "v1.0.0,v2.0.0",
			expectedResult: true,
		},
		{
			name:           "minimal version only - good",
			version:        "v1.2.3",
			versionRange:   "v1.2.3",
			expectedResult: true,
		},
		{
			name:           "minimal version only - bad",
			version:        "v1.2.3",
			versionRange:   "v1.2.4",
			expectedResult: false,
		},
		{
			name:           "empty version with range - not in range",
			version:        "",
			versionRange:   "v1.0.0",
			expectedResult: false,
		},
		{
			name:           "empty version with bounded range - not in range",
			version:        "",
			versionRange:   "v1.0.0,v2.0.0",
			expectedResult: false,
		},
		{
			name:           "empty version with empty range - always matches",
			version:        "",
			versionRange:   "",
			expectedResult: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := VersionInRange(tt.version, tt.versionRange)
			if result != tt.expectedResult {
				t.Errorf("VersionInRange() = %v, want %v", result, tt.expectedResult)
			}
		})
	}
}

func TestValidateVersionRange(t *testing.T) {
	tests := []struct {
		name         string
		versionRange string
		wantErr      bool
	}{
		{name: "empty range", versionRange: "", wantErr: false},
		{name: "single lower bound", versionRange: "v1.2.3", wantErr: false},
		{name: "bounded range", versionRange: "v1.0.0,v2.0.0", wantErr: false},
		{name: "trailing comma", versionRange: "v1.0.0,", wantErr: true},
		{name: "missing lower bound", versionRange: ",v2.0.0", wantErr: true},
		{name: "extra comma", versionRange: "v1.0.0,v2.0.0,v3.0.0", wantErr: true},
		{name: "invalid single version", versionRange: "not-a-version", wantErr: true},
		{name: "invalid start bound", versionRange: "not-a-version,v2.0.0", wantErr: true},
		{name: "invalid end bound", versionRange: "v1.0.0,not-a-version", wantErr: true},
		{name: "reversed range", versionRange: "v2.0.0,v1.0.0", wantErr: true},
		{name: "equal bounds", versionRange: "v1.0.0,v1.0.0", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateVersionRange(tt.versionRange)
			if tt.wantErr && err == nil {
				t.Fatalf("ValidateVersionRange(%q) = nil, want error", tt.versionRange)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("ValidateVersionRange(%q) = %v, want nil", tt.versionRange, err)
			}
		})
	}
}

func TestGetOtelcWorkDir(t *testing.T) {
	t.Run("uses OTELC_WORK_DIR when set", func(t *testing.T) {
		t.Setenv(EnvOtelcWorkDir, "/tmp/otelc-work")
		assert.Equal(t, "/tmp/otelc-work", GetOtelcWorkDir())
	})
	t.Run("falls back to cwd when unset", func(t *testing.T) {
		t.Setenv(EnvOtelcWorkDir, "")
		cwd, err := os.Getwd()
		require.NoError(t, err)
		assert.Equal(t, cwd, GetOtelcWorkDir())
	})
}

func TestGetBuildTempPaths(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(EnvOtelcWorkDir, workDir)

	assert.Equal(t, filepath.Join(workDir, BuildTempDir), GetBuildTempDir())
	assert.Equal(t, filepath.Join(workDir, BuildTempDir, "foo.txt"), GetBuildTemp("foo.txt"))
	assert.Equal(t, filepath.Join(workDir, BuildTempDir, "matched.json"), GetMatchedRuleFile())
	assert.Equal(t, filepath.Join(workDir, BuildTempDir, "import_names.json"), GetImportNamesFile())
	assert.Equal(
		t,
		filepath.Join(workDir, BuildTempDir, "application_configuration.json"),
		GetApplicationConfigurationFile(),
	)
	assert.Equal(
		t,
		filepath.Join(workDir, BuildTempDir, "application_configuration_state.json"),
		GetApplicationConfigurationStateFile(),
	)
	assert.Equal(t, filepath.Join(workDir, BuildTempDir, "pgo_profile"), GetPGOProfileFile())
	assert.Equal(t, filepath.Join(workDir, BuildTempDir, "injected_hash"), GetInjectedHashFile())
	assert.Equal(t, filepath.Join(workDir, BuildTempDir, "rules_digest"), GetRulesDigestFile())
	assert.Equal(t, filepath.Join(workDir, BuildTempDir, DebugLogFilename), GetDebugLogFile())

	// The per-process import file embeds the current PID.
	want := filepath.Join(workDir, BuildTempDir, fmt.Sprintf("added_imports.%d.json", os.Getpid()))
	assert.Equal(t, want, GetAddedImportsFileForProcess())
}

func TestInvocationPaths(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(EnvOtelcWorkDir, workDir)
	t.Setenv(EnvOtelcSessionDir, "")
	for _, invocation := range []string{"", t.TempDir()} {
		t.Setenv(EnvOtelcInvocationDir, invocation)
		base := invocation
		if base == "" {
			base = filepath.Join(workDir, BuildTempDir)
		}
		assert.Equal(t, base, GetInvocationDir())
		assert.Equal(t, filepath.Join(base, "file.go"), GetInvocationTemp("file.go"))
		for name, getter := range map[string]func() string{
			"matched.json":                         GetMatchedRuleFile,
			"import_names.json":                    GetImportNamesFile,
			"application_configuration.json":       GetApplicationConfigurationFile,
			"application_configuration_state.json": GetApplicationConfigurationStateFile,
			"pgo_profile":                          GetPGOProfileFile,
			"injected_hash":                        GetInjectedHashFile,
			"resolution_scope":                     GetResolutionScopeFile,
			"setup_generation":                     GetSetupGenerationFile,
			SessionTempDir:                         GetSessionDir,
			"rules_digest":                         GetRulesDigestFile,
			fmt.Sprintf("added_imports.%d.json", os.Getpid()): GetAddedImportsFileForProcess,
		} {
			assert.Equal(t, filepath.Join(base, name), getter())
		}
	}
}

func TestEncodeBuildFlagsEmpty(t *testing.T) {
	assert.Empty(t, EncodeBuildFlags(nil))
	assert.Empty(t, EncodeBuildFlags([]string{}))
}

func TestEncodeBuildFlagsRoundTrip(t *testing.T) {
	flags := []string{"-tags", "foo bar", "-race"}
	encoded := EncodeBuildFlags(flags)
	assert.NotEmpty(t, encoded)
	// The encoding must be valid JSON that preserves spaces in tokens.
	assert.True(t, strings.HasPrefix(encoded, "["))
	assert.Contains(t, encoded, "foo bar")
}

func TestBuildDeadlineFromEnv(t *testing.T) {
	t.Run("unset env means no deadline", func(t *testing.T) {
		t.Setenv(EnvOtelcBuildDeadline, "")

		_, ok := BuildDeadlineFromEnv()

		assert.False(t, ok)
	})

	t.Run("malformed env means no deadline", func(t *testing.T) {
		t.Setenv(EnvOtelcBuildDeadline, "not-a-time")

		_, ok := BuildDeadlineFromEnv()

		assert.False(t, ok)
	})

	t.Run("round trips through FormatBuildDeadline", func(t *testing.T) {
		want := time.Now().Add(90 * time.Minute)
		t.Setenv(EnvOtelcBuildDeadline, FormatBuildDeadline(want))

		got, ok := BuildDeadlineFromEnv()

		require.True(t, ok)
		assert.True(t, want.Equal(got), "got %s, want %s", got, want)
	})
}

func TestStatsEnabled(t *testing.T) {
	tests := []struct {
		name  string
		value string
		unset bool
		want  bool
	}{
		{name: "unset", unset: true, want: false},
		{name: "empty", value: "", want: false},
		{name: "0", value: "0", want: false},
		{name: "false", value: "false", want: false},
		{name: "FALSE", value: "FALSE", want: false},
		{name: "1", value: "1", want: true},
		{name: "true", value: "true", want: true},
		{name: "invalid", value: "yes", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvOtelcStats, tt.value)
			if tt.unset {
				require.NoError(t, os.Unsetenv(EnvOtelcStats))
			}
			assert.Equal(t, tt.want, StatsEnabled())
		})
	}
}

func TestDiscoverWorkDir(t *testing.T) {
	newDir := func(t *testing.T, parts ...string) string {
		t.Helper()
		dir := filepath.Join(parts...)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	touch := func(t *testing.T, path string) {
		t.Helper()
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("found in current directory", func(t *testing.T) {
		module := newDir(t, t.TempDir(), "module")
		newDir(t, module, BuildTempDir)
		touch(t, filepath.Join(module, "go.mod"))

		if got := DiscoverWorkDir(module); got != module {
			t.Errorf("DiscoverWorkDir() = %q, want %q", got, module)
		}
	})

	t.Run("found walking up from a subdirectory", func(t *testing.T) {
		module := newDir(t, t.TempDir(), "module")
		newDir(t, module, BuildTempDir)
		touch(t, filepath.Join(module, "go.mod"))
		sub := newDir(t, module, "internal", "app")

		if got := DiscoverWorkDir(sub); got != module {
			t.Errorf("DiscoverWorkDir() = %q, want %q", got, module)
		}
	})

	t.Run("stops at go.mod when no work dir exists", func(t *testing.T) {
		// .otelc-build exists above the module boundary and must not be found.
		root := t.TempDir()
		newDir(t, root, BuildTempDir)
		module := newDir(t, root, "module")
		touch(t, filepath.Join(module, "go.mod"))
		sub := newDir(t, module, "internal")

		if got := DiscoverWorkDir(sub); got != "" {
			t.Errorf("DiscoverWorkDir() = %q, want empty", got)
		}
	})
}

func TestSessionDirHelpers(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(EnvOtelcWorkDir, workDir)

	t.Setenv(EnvOtelcSessionDir, "")
	assert.Equal(t, filepath.Join(workDir, BuildTempDir, SessionTempDir), GetSessionDir(),
		"without an inherited session the build owns one in its build temp dir")
	assert.False(t, InheritedSession())

	t.Setenv(EnvOtelcSessionDir, SessionOff)
	assert.Equal(t, SessionOff, GetSessionDir())
	assert.False(t, InheritedSession(), "a disabled session is not inherited")

	inherited := t.TempDir()
	t.Setenv(EnvOtelcSessionDir, inherited)
	assert.Equal(t, inherited, GetSessionDir())
	assert.True(t, InheritedSession())

	assert.Equal(t, filepath.Join(workDir, BuildTempDir, "resolution_scope"), GetResolutionScopeFile())
}

func TestShortSHA256(t *testing.T) {
	assert.Equal(t, "e3b0c44298fc1c14", ShortSHA256(nil))
	sum := sha256.Sum256([]byte("abc"))
	want := hex.EncodeToString(sum[:8])
	assert.Equal(t, want, ShortSHA256([]byte("abc")))
	assert.Equal(t, want, ShortSHA256Sum(sum))
	assert.Len(t, want, 16)
}

func TestStreamingSHA256FileHelpers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "payload.json")
	data := []byte(strings.Repeat(`{"k":"value"}`, 4096))
	require.NoError(t, os.WriteFile(path, data, 0o600))

	wantSum := sha256.Sum256(data)
	gotSum, err := SHA256File(path)
	require.NoError(t, err)
	assert.Equal(t, wantSum, gotSum)

	gotShort, err := ShortSHA256File(path)
	require.NoError(t, err)
	assert.Equal(t, ShortSHA256(data), gotShort)

	assert.True(t, VerifyFileSHA256(path, int64(len(data)), wantSum))
	assert.True(t, VerifyFileSHA256(path, -1, wantSum))
	assert.False(t, VerifyFileSHA256(path, int64(len(data)+1), wantSum))

	sameLen := make([]byte, len(data))
	copy(sameLen, data)
	sameLen[len(sameLen)-1] = 'X'
	require.NoError(t, os.WriteFile(path, sameLen, 0o600))
	assert.False(t, VerifyFileSHA256(path, int64(len(data)), wantSum))
	assert.False(t, VerifyFileSHA256(dir, 0, sha256.Sum256(nil)))
	assert.False(t, VerifyFileSHA256(filepath.Join(dir, "missing"), 0, sha256.Sum256(nil)))
}

func TestIsHookSourceFile(t *testing.T) {
	for _, name := range []string{"hook.go", "hook_linux.go"} {
		assert.True(t, IsHookSourceFile(name, false))
		assert.False(t, IsHookSourceFile(name, true))
	}
	for _, name := range []string{"hook_test.go", ".hook.go", "_hook.go", "hook.txt"} {
		assert.False(t, IsHookSourceFile(name, false))
	}
}
