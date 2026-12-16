// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateRegistryHash(t *testing.T) {
	assert.NoError(t, ValidateRegistryHash("0123456789ab"))
	assert.NoError(t, ValidateRegistryHash("abcdef012345"))

	for _, bad := range []string{
		"",
		"0123456789a",
		"0123456789abc",
		"0123456789AB",
		"../../etc/pa",
		"0123456789ag",
	} {
		assert.Error(t, ValidateRegistryHash(bad), "expected error for %q", bad)
	}
}

func TestValidateInstrumentation(t *testing.T) {
	valid := Instrumentation{
		Name:         "otelcgin",
		TargetModule: "github.com/gin-gonic/gin",
		Module: Module{
			Path:    "go.opentelemetry.io/otelc-contrib/instrumentation/github.com/gin-gonic/gin/otelcgin",
			Version: "v0.1.0",
		},
	}
	require.NoError(t, ValidateInstrumentation(valid))

	for _, tc := range []struct {
		name string
		mod  func(Instrumentation) Instrumentation
	}{
		{
			name: "leading dash module path",
			mod: func(i Instrumentation) Instrumentation {
				i.Module.Path = "-evil/pkg"
				return i
			},
		},
		{
			name: "leading dash module version",
			mod: func(i Instrumentation) Instrumentation {
				i.Module.Version = "-v0.1.0"
				return i
			},
		},
		{
			name: "pseudo-version rejected",
			mod: func(i Instrumentation) Instrumentation {
				i.Module.Version = "v0.0.0-20260101000000-abcdef123456"
				return i
			},
		},
		{
			name: "invalid semver rejected",
			mod: func(i Instrumentation) Instrumentation {
				i.Module.Version = "not-a-version"
				return i
			},
		},
		{
			name: "invalid target_module leading dash",
			mod: func(i Instrumentation) Instrumentation {
				i.TargetModule = "-mod=readonly"
				return i
			},
		},
		{
			name: "invalid target_module whitespace",
			mod: func(i Instrumentation) Instrumentation {
				i.TargetModule = "github.com/gin-gonic/gin --evil"
				return i
			},
		},
		{
			name: "invalid target_module control character",
			mod: func(i Instrumentation) Instrumentation {
				i.TargetModule = "github.com/gin-gonic/gin\x1b[31m"
				return i
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Error(t, ValidateInstrumentation(tc.mod(valid)))
		})
	}
}

func TestGoVersionCompatibility(t *testing.T) {
	assert.Equal(t, "1.26.1", NormalizeGoVersion("go1.26.1"))
	assert.Equal(t, "1.26.1", NormalizeGoVersion("  1.26.1 "))

	assert.True(t, IsGoVersionCompatible("go1.26.1", "1.22"))
	assert.True(t, IsGoVersionCompatible("1.26.1", "go1.22"))
	assert.True(t, IsGoVersionCompatible("1.22.0", "1.22"))
	assert.False(t, IsGoVersionCompatible("1.21.5", "1.22"))
	assert.True(t, IsGoVersionCompatible("", "1.22"))
	assert.True(t, IsGoVersionCompatible("1.22", ""))
}

func TestIsReleaseCompatible(t *testing.T) {
	rel := CatalogRelease{
		Version:         "v0.2.0",
		RegistryHash:    "abcdef012345",
		MinOtelcVersion: "v0.10.0",
		MinGoVersion:    "1.25",
	}

	assert.True(t, IsReleaseCompatible(rel, "v0.10.0", "go1.26.1"))
	assert.True(t, IsReleaseCompatible(rel, "v0.0.0", "go1.25.0")) // dev otelc skips check
	assert.False(t, IsReleaseCompatible(rel, "v0.9.0", "go1.26.1"))
	assert.False(t, IsReleaseCompatible(rel, "v0.10.0", "go1.24.0"))
}

func TestDetectProjectGoVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script")
	}

	t.Run("prefers go env GOVERSION over go.mod", func(t *testing.T) {
		fakeBin := t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(fakeBin, "go"),
			[]byte("#!/bin/sh\necho go1.26.2\n"),
			0o755,
		))
		t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

		dir := t.TempDir()
		require.NoError(
			t,
			os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/app\n\ngo 1.24.0\n"), 0o644),
		)
		assert.Equal(t, "1.26.2", DetectProjectGoVersion(t.Context(), dir))
	})

	t.Run("falls back to go.mod when go env GOVERSION fails", func(t *testing.T) {
		fakeBin := t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(fakeBin, "go"),
			[]byte("#!/bin/sh\nexit 1\n"),
			0o755,
		))
		t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

		dir := t.TempDir()
		require.NoError(
			t,
			os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/app\n\ngo 1.25.3\n"), 0o644),
		)
		assert.Equal(t, "1.25.3", DetectProjectGoVersion(t.Context(), dir))
	})

	t.Run("falls back to go.mod when go env GOVERSION is invalid", func(t *testing.T) {
		fakeBin := t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(fakeBin, "go"),
			[]byte("#!/bin/sh\necho invalid-go-version\n"),
			0o755,
		))
		t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

		dir := t.TempDir()
		require.NoError(
			t,
			os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/app\n\ngo 1.25.3\n"), 0o644),
		)
		assert.Equal(t, "1.25.3", DetectProjectGoVersion(t.Context(), dir))
	})
}

func TestFilterCompatibleInstrumentations(t *testing.T) {
	insts := []Instrumentation{
		{
			Name:            "ok",
			Module:          Module{Path: "example.com/ok", Version: "v0.1.0"},
			GoMinVersion:    "1.22",
			OtelcMinVersion: "v0.10.0",
		},
		{
			Name:         "too-new-go",
			Module:       Module{Path: "example.com/go", Version: "v0.1.0"},
			GoMinVersion: "1.27",
		},
		{
			Name:            "too-new-otelc",
			Module:          Module{Path: "example.com/otelc", Version: "v0.1.0"},
			OtelcMinVersion: "v0.20.0",
		},
	}
	got := FilterCompatibleInstrumentations(insts, "v0.12.0", "go1.26.0")
	require.Len(t, got, 1)
	assert.Equal(t, "ok", got[0].Name)
}

func TestParseDomainSeparation(t *testing.T) {
	_, err := ParseCatalog([]byte(`{"schema_version":1,"repositories":[],"registry_hash":""}`))
	require.ErrorContains(t, err, "unexpected registry_hash field")

	_, err = ParseCatalog([]byte(`{"schema_version":2,"repositories":[]}`))
	require.ErrorContains(t, err, "unsupported catalog schema_version")

	_, err = ParseCatalog([]byte(`{"schema_version":1}`))
	require.ErrorContains(t, err, "missing repositories field")

	_, err = ParseReleaseRegistry([]byte(`{"schema_version":1,"repositories":[],"instrumentations":[]}`), "")
	require.ErrorContains(t, err, "unexpected repositories field")

	_, err = ParseReleaseRegistry([]byte(`{"schema_version":2,"instrumentations":[]}`), "")
	require.ErrorContains(t, err, "unsupported release registry schema_version")

	_, err = ParseReleaseRegistry([]byte(`{"schema_version":1}`), "")
	require.ErrorContains(t, err, "missing instrumentations field")
}

func TestResolveTargetConflicts(t *testing.T) {
	t.Run("precedence tiers and lexicographical tiebreak", func(t *testing.T) {
		insts := []Instrumentation{
			// Tier 0 vs Tier 1
			{
				Name:         "t1-loser",
				TargetModule: "example.com/tier01",
				Repository:   "repo-contrib",
				Module:       Module{Path: "go.opentelemetry.io/contrib/inst", Version: "v0.1.0"},
			},
			{
				Name:         "t0-winner",
				TargetModule: "example.com/tier01",
				Repository:   "repo-otelc",
				Module:       Module{Path: "go.opentelemetry.io/otelc-contrib/inst", Version: "v0.1.0"},
			},
			// Tier 1 vs Tier 2
			{
				Name:         "t2-loser",
				TargetModule: "example.com/tier12",
				Repository:   "repo-otel",
				Module:       Module{Path: "go.opentelemetry.io/pkg/inst", Version: "v0.1.0"},
			},
			{
				Name:         "t1-winner",
				TargetModule: "example.com/tier12",
				Repository:   "repo-contrib",
				Module:       Module{Path: "go.opentelemetry.io/contrib/inst", Version: "v0.1.0"},
			},
			// Tier 2 vs Tier 3
			{
				Name:         "t3-loser",
				TargetModule: "example.com/tier23",
				Repository:   "repo-a",
				Module:       Module{Path: "a.example.com/inst", Version: "v0.1.0"},
			},
			{
				Name:         "t2-winner",
				TargetModule: "example.com/tier23",
				Repository:   "repo-otel",
				Module:       Module{Path: "go.opentelemetry.io/pkg/inst", Version: "v0.1.0"},
			},
			// Tier 3 lexicographical tiebreak
			{
				Name:         "t3-b",
				TargetModule: "example.com/tier3",
				Repository:   "repo-b",
				Module:       Module{Path: "b.example.com/inst", Version: "v0.1.0"},
			},
			{
				Name:         "t3-a",
				TargetModule: "example.com/tier3",
				Repository:   "repo-a",
				Module:       Module{Path: "a.example.com/inst", Version: "v0.1.0"},
			},
		}

		got := resolveTargetConflicts(insts)
		require.Len(t, got, 4)
		assert.Equal(t, "t0-winner", got[0].Name)
		assert.Equal(t, "t1-winner", got[1].Name)
		assert.Equal(t, "t2-winner", got[2].Name)
		assert.Equal(t, "t3-a", got[3].Name)
	})

	t.Run("identical module.path prefers later registry regardless of filename", func(t *testing.T) {
		insts := []Instrumentation{
			{
				Name:         "official-gin",
				TargetModule: "github.com/gin-gonic/gin",
				Repository:   BundledContribRepoName,
				Module: Module{
					Path:    "go.opentelemetry.io/otelc-contrib/instrumentation/github.com/gin-gonic/gin/otelcgin",
					Version: "v0.1.0",
				},
			},
			{
				Name:         "override-gin",
				TargetModule: "github.com/gin-gonic/gin",
				Repository:   "/tmp/z-override.json",
				Module: Module{
					Path:    "go.opentelemetry.io/otelc-contrib/instrumentation/github.com/gin-gonic/gin/otelcgin",
					Version: "v9.9.9",
				},
			},
		}

		got := resolveTargetConflicts(insts)
		require.Len(t, got, 1)
		assert.Equal(t, "/tmp/z-override.json", got[0].Repository)
		assert.Equal(t, "v9.9.9", got[0].Module.Version)
	})

	t.Run("cross-repo keeps only winning repo and group", func(t *testing.T) {
		insts := []Instrumentation{
			{
				Name:         "loser",
				TargetModule: "net/http",
				Repository:   "custom-repo",
				Group:        "http",
				Module:       Module{Path: "example.com/http", Version: "v0.1.0"},
			},
			{
				Name:         "winner-client",
				TargetModule: "net/http",
				Repository:   BundledContribRepoName,
				Group:        "http",
				Module:       Module{Path: "go.opentelemetry.io/otelc-contrib/http/client", Version: "v0.1.0"},
			},
			{
				Name:         "winner-server",
				TargetModule: "net/http",
				Repository:   BundledContribRepoName,
				Group:        "http",
				Module:       Module{Path: "go.opentelemetry.io/otelc-contrib/http/server", Version: "v0.1.0"},
			},
		}

		got := resolveTargetConflicts(insts)
		require.Len(t, got, 2)
		assert.Equal(t, "winner-client", got[0].Name)
		assert.Equal(t, "winner-server", got[1].Name)
	})

	t.Run("same repo same empty group keeps all split packages", func(t *testing.T) {
		insts := []Instrumentation{
			{
				Name:         "client",
				TargetModule: "net/http",
				Repository:   BundledContribRepoName,
				Group:        "",
				Module:       Module{Path: "go.opentelemetry.io/otelc-contrib/http/client", Version: "v0.1.0"},
			},
			{
				Name:         "server",
				TargetModule: "net/http",
				Repository:   BundledContribRepoName,
				Group:        "",
				Module:       Module{Path: "go.opentelemetry.io/otelc-contrib/http/server", Version: "v0.1.0"},
			},
		}

		got := resolveTargetConflicts(insts)
		require.Len(t, got, 2)
		assert.Equal(t, "client", got[0].Name)
		assert.Equal(t, "server", got[1].Name)
	})

	t.Run("same repo different groups keeps only winning group", func(t *testing.T) {
		insts := []Instrumentation{
			{
				Name:         "group-b",
				TargetModule: "net/http",
				Repository:   "partner-repo",
				Group:        "alt",
				Module:       Module{Path: "example.com/z/http", Version: "v0.1.0"},
			},
			{
				Name:         "group-a-client",
				TargetModule: "net/http",
				Repository:   "partner-repo",
				Group:        "primary",
				Module:       Module{Path: "example.com/a/http/client", Version: "v0.1.0"},
			},
			{
				Name:         "group-a-server",
				TargetModule: "net/http",
				Repository:   "partner-repo",
				Group:        "primary",
				Module:       Module{Path: "example.com/a/http/server", Version: "v0.1.0"},
			},
		}

		got := resolveTargetConflicts(insts)
		require.Len(t, got, 2)
		assert.Equal(t, "group-a-client", got[0].Name)
		assert.Equal(t, "group-a-server", got[1].Name)
	})

	t.Run("empty target_module resolves by precedence and repo-group", func(t *testing.T) {
		insts := []Instrumentation{
			{
				Name:         "global-loser-repo",
				TargetModule: "",
				Repository:   "repo-2",
				Group:        "init",
				Module:       Module{Path: "example.com/init", Version: "v0.1.0"},
			},
			{
				Name:         "global-winner-1",
				TargetModule: "",
				Repository:   BundledContribRepoName,
				Group:        "init",
				Module:       Module{Path: "go.opentelemetry.io/otelc-contrib/init", Version: "v0.1.0"},
			},
			{
				Name:         "global-winner-2",
				TargetModule: "",
				Repository:   BundledContribRepoName,
				Group:        "init",
				Module:       Module{Path: "go.opentelemetry.io/otelc-contrib/init-extra", Version: "v0.1.0"},
			},
			{
				Name:         "global-loser-group",
				TargetModule: "",
				Repository:   BundledContribRepoName,
				Group:        "other",
				Module:       Module{Path: "go.opentelemetry.io/otelc-contrib/init-other", Version: "v0.1.0"},
			},
		}

		got := resolveTargetConflicts(insts)
		require.Len(t, got, 2)
		assert.Equal(t, "global-winner-1", got[0].Name)
		assert.Equal(t, "global-winner-2", got[1].Name)
	})
}
