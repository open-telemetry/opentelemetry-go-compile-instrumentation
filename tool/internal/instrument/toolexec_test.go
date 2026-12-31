// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/build"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/buildserver"
	"go.opentelemetry.io/otelc/tool/internal/compileindex"
	"go.opentelemetry.io/otelc/tool/internal/configuration"
	"go.opentelemetry.io/otelc/tool/internal/imports"
	"go.opentelemetry.io/otelc/tool/internal/pkgload"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/internal/session"
	"go.opentelemetry.io/otelc/tool/util"
	"golang.org/x/tools/go/packages"
)

func indexedCompile(t *testing.T) []string {
	t.Helper()
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), []byte(`[]`), 0o644))
	require.NoError(t, os.WriteFile(util.GetImportNamesFile(), []byte(`{}`), 0o644))
	require.NoError(t, compileindex.Store())
	return []string{"compile", "-o", filepath.Join(t.TempDir(), "out.a"), "-p", "main"}
}

func TestInterceptCompileLoggingLevels(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		t.Run(level.String(), func(t *testing.T) {
			indexedCompile(t)
			dir := t.TempDir()
			source := filepath.Join(dir, "lib.go")
			require.NoError(t, os.WriteFile(source, []byte("package lib\nfunc Run() {}\n"), 0o644))
			set := rule.NewInstRuleSet("example.com/lib")
			set.PackageName = "lib"
			for _, name := range []string{"first", "second"} {
				r := &rule.InstRawRule{Func: "Run", Raw: fmt.Sprintf("println(%q)", name)}
				r.Name = name
				set.AddRawRule(source, r)
			}
			data, err := json.Marshal([]*rule.InstRuleSet{set})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), data, 0o644))
			require.NoError(t, compileindex.Store())
			var logs bytes.Buffer
			ctx := util.ContextWithLogger(
				t.Context(),
				slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: level})),
			)
			_, err = interceptCompile(ctx, []string{
				"compile", "-o", filepath.Join(t.TempDir(), "out.a"), "-p", "example.com/lib", source,
			})
			require.NoError(t, err)
			assert.Equal(t, 1, strings.Count(logs.String(), `level=INFO msg="Instrumented package"`))
			assert.Contains(t, logs.String(), `msg="Instrumented package" package=example.com/lib rules=2`)
			if level == slog.LevelInfo {
				assert.NotContains(t, logs.String(), "Apply raw rule")
				assert.NotContains(t, logs.String(), "Write instrumented AST")
			} else {
				assert.Contains(t, logs.String(), `level=DEBUG msg="Apply raw rule"`)
				assert.Contains(t, logs.String(), `level=DEBUG msg="Write instrumented AST"`)
			}
		})
	}
}

func TestIndexedCandidatesKeepExactMatching(t *testing.T) {
	indexedCompile(t)
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.go"), filepath.Join(dir, "b.go")
	normal := rule.NewInstRuleSet("main")
	normal.AddFuncRule(a, &rule.InstFuncRule{Func: "Target"})
	otherMain := rule.NewInstRuleSet("main")
	otherMain.AddFuncRule(b, &rule.InstFuncRule{Func: "Target"})
	test := rule.NewInstRuleSet("main")
	test.IsTest = true
	test.AddFuncRule(a, &rule.InstFuncRule{Func: "Target"})
	cgo := rule.NewInstRuleSet("example.com/cgo")
	cgo.AddFuncRule(filepath.Join(dir, "old.cgo1.go"), &rule.InstFuncRule{Func: "Target"})
	cgo.CgoFileMap = map[string]string{filepath.Join(dir, "old.cgo1.go"): "new.cgo1.go"}
	ignored := rule.NewInstRuleSet("example.com/other")
	ignored.AddIgnoredCallFile(filepath.Join(dir, "ignored.go"))
	sets := []*rule.InstRuleSet{normal, otherMain, test, cgo, ignored}
	data, err := json.Marshal(sets)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), data, 0o644))
	require.NoError(t, compileindex.Store())
	ip := &instrumentPhase{logger: slog.Default(), workDir: dir}
	loaded, err := ip.load()
	require.NoError(t, err)
	assert.True(t, rule.AnySetHasIgnoredCallFiles(loaded))
	for _, tt := range []struct {
		path      string
		files     []string
		wantIndex int
	}{
		{"main", []string{a}, 0},
		{"main", []string{b}, 1},
		{"main", []string{a, filepath.Join(dir, "a_test.go")}, 2},
		{"main", []string{filepath.Join(dir, "unrelated.go")}, -1},
		{"example.com/cgo", []string{filepath.Join(dir, "new.cgo1.go")}, 3},
	} {
		res, ok := compileindex.Lookup(tt.path)
		require.True(t, ok && !res.Excluded, tt.path)
		assert.True(t, res.BuildUsesIgnoreDirective)
		args := append([]string{"compile", "-p", tt.path}, tt.files...)
		got := ip.match(res.Sets, args)
		if tt.wantIndex < 0 {
			assert.Nil(t, got)
		} else {
			assert.Equal(t, loaded[tt.wantIndex], got)
		}
	}
}

func TestIndexedCompilePassThrough(t *testing.T) {
	args := indexedCompile(t)
	ctx := util.ContextWithLogger(t.Context(), slog.Default())
	assert.True(t, compileindex.Excludes("main"))
	got, err := interceptCompile(ctx, args)
	require.NoError(t, err)
	assert.Equal(t, args, got)
}

func TestIndexedCompilePreservesArtifactErrors(t *testing.T) {
	for _, artifact := range []string{"matched", "names"} {
		t.Run(artifact, func(t *testing.T) {
			args := indexedCompile(t)
			path := util.GetMatchedRuleFile()
			if artifact == "names" {
				path = util.GetImportNamesFile()
			}
			require.NoError(t, os.WriteFile(path, []byte("not JSON"), 0o644))
			ctx := util.ContextWithLogger(t.Context(), slog.Default())
			_, err := interceptCompile(ctx, args)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unmarshal")
		})
	}
}

func TestIndexedCompilePreservesMissingMatchedError(t *testing.T) {
	args := indexedCompile(t)
	require.NoError(t, os.Remove(util.GetMatchedRuleFile()))
	ctx := util.ContextWithLogger(t.Context(), slog.Default())
	_, err := interceptCompile(ctx, args)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "otelc setup")
}

func TestIndexedCompilePreservesMissingNamesFallback(t *testing.T) {
	args := indexedCompile(t)
	require.NoError(t, os.Remove(util.GetImportNamesFile()))
	ctx := util.ContextWithLogger(t.Context(), slog.Default())
	got, err := interceptCompile(ctx, args)
	require.NoError(t, err)
	assert.Equal(t, args, got)
}

func TestInterceptCompileDefersImportCfg(t *testing.T) {
	t.Run("excluded", func(t *testing.T) {
		args := indexedCompile(t)
		args = append(args, "-importcfg", filepath.Join(t.TempDir(), "missing.importcfg"))
		ctx := util.ContextWithLogger(t.Context(), slog.Default())
		got, err := interceptCompile(ctx, args)
		require.NoError(t, err)
		assert.Equal(t, args, got)
	})

	t.Run("unmatched", func(t *testing.T) {
		indexedCompile(t)
		dir := t.TempDir()
		set := rule.NewInstRuleSet("main")
		set.AddFuncRule(filepath.Join(dir, "other.go"), &rule.InstFuncRule{Func: "Target"})
		data, err := json.Marshal([]*rule.InstRuleSet{set})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), data, 0o644))
		require.NoError(t, compileindex.Store())
		assert.False(t, compileindex.Excludes("main"))

		args := []string{
			"compile", "-p", "main", "-o", filepath.Join(dir, "_pkg_.a"),
			"-importcfg", filepath.Join(dir, "missing.importcfg"),
			filepath.Join(dir, "unrelated.go"),
		}
		ctx := util.ContextWithLogger(t.Context(), slog.Default())
		got, err := interceptCompile(ctx, args)
		require.NoError(t, err)
		assert.Equal(t, args, got)
	})
}

func TestInterceptCompileShardFallback(t *testing.T) {
	indexedCompile(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "lib.go")
	require.NoError(t, os.WriteFile(src, []byte("package lib\n"), 0o644))

	normal := rule.NewInstRuleSet("example.com/lib")
	normal.AddFuncRule(src, &rule.InstFuncRule{Func: "Target"})
	testSet := rule.NewInstRuleSet("example.com/lib")
	testSet.IsTest = true
	testSet.AddFuncRule(src, &rule.InstFuncRule{Func: "Target"})
	other := rule.NewInstRuleSet("example.com/other")
	other.AddIgnoredCallFile(filepath.Join(dir, "ignored.go"))

	data, err := json.Marshal([]*rule.InstRuleSet{normal, testSet, other})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), data, 0o644))
	require.NoError(t, compileindex.Store())

	// Normal compile matches via shard and reaches importcfg parsing.
	res, ok := compileindex.Lookup("example.com/lib")
	require.True(t, ok)
	assert.False(t, res.Excluded)
	assert.Len(t, res.Sets, 2)

	args := []string{
		"compile", "-p", "example.com/lib", "-o", filepath.Join(dir, "_pkg_.a"),
		"-importcfg", filepath.Join(dir, "missing.importcfg"),
		src,
	}
	var logs bytes.Buffer
	ctx := util.ContextWithLogger(
		t.Context(),
		slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	)
	_, err = interceptCompile(ctx, args)
	require.ErrorContains(t, err, "importcfg")
	assert.Contains(t, logs.String(), "Load package rule shard")

	// Removing shards falls back cleanly to matched.json.
	logs.Reset()
	require.NoError(t, os.RemoveAll(util.GetInvocationTemp("packages")))
	_, ok = compileindex.Lookup("example.com/lib")
	assert.False(t, ok)
	_, err = interceptCompile(ctx, args)
	require.ErrorContains(t, err, "importcfg")
	assert.NotContains(t, logs.String(), "Load package rule shard")
	assert.Contains(t, logs.String(), "Load matched rule sets")
}

func TestIndexedCompileUsesScopedImportNames(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcInvocationDir, "")
	t.Setenv(util.EnvOtelcBuildServer, util.OtelcBuildServerOff)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	libSet := rule.NewInstRuleSet("example.com/lib")
	sets := []*rule.InstRuleSet{libSet}
	matchedBytes, err := json.Marshal(sets)
	require.NoError(t, err)
	fullNamesBytes := []byte(`{"example.com/dep":"dep","example.com/unrelated":"unrelated"}`)
	require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), matchedBytes, 0o600))
	require.NoError(t, os.WriteFile(util.GetImportNamesFile(), fullNamesBytes, 0o600))

	scoped := map[string]map[string]string{
		"example.com/lib": {"example.com/dep": "dep"},
	}
	require.NoError(t, compileindex.StoreFromArtifactsWithImports(matchedBytes, fullNamesBytes, sets, scoped))

	ip := &instrumentPhase{logger: slog.Default()}
	gotSets, excluded, err := ip.loadCompileRuleSets(t.Context(), "example.com/lib")
	require.NoError(t, err)
	assert.False(t, excluded)
	require.Len(t, gotSets, 1)
	assert.Equal(t, map[string]string{"example.com/dep": "dep"}, ip.importNames)

	// Tampered import_names.json still fails via fallback decoding.
	require.NoError(t, os.WriteFile(util.GetImportNamesFile(), []byte("not json"), 0o600))
	_, _, err = (&instrumentPhase{logger: slog.Default()}).loadCompileRuleSets(t.Context(), "example.com/lib")
	require.ErrorContains(t, err, "unmarshal")
}

func TestPGOBuildFlags(t *testing.T) {
	const profile = "profile with spaces.pgo"
	const compileProfile = "-pgoprofile=compiled.pgo"
	tests := []struct {
		name        string
		compileArgs []string
		profile     string
		missing     bool
		readError   bool
		want        []string
	}{
		{
			name: "profile applied", compileArgs: []string{compileProfile}, profile: profile,
			want: []string{"-pgo=" + profile},
		},
		{
			name: "separated compile flag", compileArgs: []string{"-pgoprofile", "compiled.pgo"}, profile: profile,
			want: []string{"-pgo=" + profile},
		},
		{name: "unprofiled compile", profile: profile},
		{name: "empty profile", compileArgs: []string{compileProfile}},
		{name: "missing profile", compileArgs: []string{compileProfile}, missing: true},
		{name: "read error", compileArgs: []string{compileProfile}, readError: true},
		{name: "unprofiled compile does not read", readError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
			if tt.readError {
				require.NoError(t, os.Mkdir(util.GetPGOProfileFile(), 0o755))
			} else if !tt.missing {
				require.NoError(t, os.WriteFile(util.GetPGOProfileFile(), []byte(tt.profile), 0o644))
			}
			ip := &instrumentPhase{compileArgs: tt.compileArgs}
			flags, err := ip.pgoBuildFlags()
			if tt.readError && len(tt.compileArgs) > 0 {
				require.ErrorContains(t, err, "failed to read PGO profile")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, flags)
		})
	}
}

// TestPGOBuildFlagsForLinkCommand covers the link-side decision. A link
// command never carries -pgoprofile, because the profile shapes compile
// actions only, so the decision must follow the profile setup recorded; the
// compile-side table above cannot express that shape.
func TestPGOBuildFlagsForLinkCommand(t *testing.T) {
	const profile = "warm profile.pgo"
	linkTool := linkToolPath()
	args := []string{linkTool, "-o", "app.test", "-buildid=x", "-importcfg", "importcfg.link"}

	tests := []struct {
		name      string
		profile   string
		missing   bool
		readError bool
		want      []string
		wantErr   string
	}{
		{
			name: "recorded profile applies to the link", profile: profile,
			want: []string{"-pgo=" + profile},
		},
		{name: "empty recorded profile"},
		{name: "missing profile file", missing: true},
		{name: "read error", readError: true, wantErr: "failed to read PGO profile"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
			if tt.readError {
				require.NoError(t, os.Mkdir(util.GetPGOProfileFile(), 0o755))
			} else if !tt.missing {
				require.NoError(t, os.WriteFile(util.GetPGOProfileFile(), []byte(tt.profile), 0o644))
			}

			flags, err := pgoBuildFlagsFor(args)

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, flags)
		})
	}
}

func TestUpdateImportConfigPGOReadError(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetPGOProfileFile(), 0o755))
	ip := &instrumentPhase{
		compileArgs:      []string{"-pgoprofile=compiled.pgo"},
		importConfigPath: filepath.Join(t.TempDir(), "importcfg"),
		importConfig:     imports.ImportConfig{PackageFile: map[string]string{"fmt": "fmt.a"}},
	}
	err := ip.updateImportConfig(t.Context(), map[string]string{"x": "example.com/x"})
	require.ErrorContains(t, err, "failed to read PGO profile")
}

func TestStripCompleteFlag(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		expected []string
	}{
		{
			name:     "empty args",
			args:     []string{},
			expected: []string{},
		},
		{
			name:     "no complete flag",
			args:     []string{"-o", "output.a", "-p", "main", "file.go"},
			expected: []string{"-o", "output.a", "-p", "main", "file.go"},
		},
		{
			name:     "complete flag at beginning",
			args:     []string{"-complete", "-o", "output.a", "-p", "main"},
			expected: []string{"-o", "output.a", "-p", "main"},
		},
		{
			name:     "complete flag in middle",
			args:     []string{"-o", "output.a", "-complete", "-p", "main"},
			expected: []string{"-o", "output.a", "-p", "main"},
		},
		{
			name:     "complete flag at end",
			args:     []string{"-o", "output.a", "-p", "main", "-complete"},
			expected: []string{"-o", "output.a", "-p", "main"},
		},
		{
			name:     "only complete flag",
			args:     []string{"-complete"},
			expected: []string{},
		},
		{
			name:     "complete as value not flag",
			args:     []string{"-mode", "-complete", "-o", "output.a"},
			expected: []string{"-mode", "-o", "output.a"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Make a copy of original args to verify they are not mutated
			origArgs := make([]string, len(tt.args))
			copy(origArgs, tt.args)

			result := stripCompleteFlag(tt.args)
			assert.Equal(t, tt.expected, result)
			assert.Equal(t, origArgs, tt.args, "original slice should not be mutated")
		})
	}
}

func TestRaiseLangFlag(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		targetLang string
		expected   []string
	}{
		{
			name:       "empty target leaves args unchanged",
			args:       []string{"compile", "-lang=go1.7", "file.go"},
			targetLang: "",
			expected:   []string{"compile", "-lang=go1.7", "file.go"},
		},
		{
			name:       "empty args returns empty",
			args:       []string{},
			targetLang: "go1.18",
			expected:   []string{},
		},
		{
			name:       "raises separated -lang flag",
			args:       []string{"compile", "-o", "out.a", "-lang", "go1.7", "file.go"},
			targetLang: "go1.18",
			expected:   []string{"compile", "-o", "out.a", "-lang", "go1.18", "file.go"},
		},
		{
			name:       "raises equals -lang flag",
			args:       []string{"compile", "-o", "out.a", "-lang=go1.7", "file.go"},
			targetLang: "go1.18",
			expected:   []string{"compile", "-o", "out.a", "-lang=go1.18", "file.go"},
		},
		{
			name:       "does not lower higher existing -lang",
			args:       []string{"compile", "-o", "out.a", "-lang=go1.22", "file.go"},
			targetLang: "go1.18",
			expected:   []string{"compile", "-o", "out.a", "-lang=go1.22", "file.go"},
		},
		{
			name:       "raises equals -lang flag without go prefix",
			args:       []string{"compile", "-o", "out.a", "-lang=1.7", "file.go"},
			targetLang: "go1.18",
			expected:   []string{"compile", "-o", "out.a", "-lang=go1.18", "file.go"},
		},
		{
			name:       "raises separated -lang flag without go prefix",
			args:       []string{"compile", "-o", "out.a", "-lang", "1.7", "file.go"},
			targetLang: "go1.18",
			expected:   []string{"compile", "-o", "out.a", "-lang", "go1.18", "file.go"},
		},
		{
			name:       "does not lower higher existing -lang without go prefix",
			args:       []string{"compile", "-o", "out.a", "-lang=1.22", "file.go"},
			targetLang: "go1.18",
			expected:   []string{"compile", "-o", "out.a", "-lang=1.22", "file.go"},
		},
		{
			name:       "leaves equal existing -lang unchanged",
			args:       []string{"compile", "-o", "out.a", "-lang", "go1.18", "file.go"},
			targetLang: "go1.18",
			expected:   []string{"compile", "-o", "out.a", "-lang", "go1.18", "file.go"},
		},
		{
			name:       "inserts -lang when absent",
			args:       []string{"compile", "-o", "out.a", "file.go"},
			targetLang: "go1.18",
			expected:   []string{"compile", "-lang", "go1.18", "-o", "out.a", "file.go"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := slices.Clone(tt.args)
			res := raiseLangFlag(tt.args, tt.targetLang)
			assert.Equal(t, tt.expected, res)
			assert.Equal(t, orig, tt.args, "original slice must not be mutated")
		})
	}
}

func TestInterceptVetUsesPreservedCgoSource(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "vet.cfg")
	cgoPath := filepath.Join(tempDir, "source.cgo1.go")
	vetPath := cgoVetSourcePath(cgoPath)
	require.NoError(t, os.WriteFile(vetPath, []byte("package example"), 0o600))
	inputConfig := map[string]any{
		"GoFiles":    []string{"source.go", cgoPath},
		"ImportPath": "example.com/cgo",
	}
	data, err := json.Marshal(inputConfig)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configPath, data, 0o600))

	args := []string{vetToolName, "-tests", configPath}
	got, err := interceptVet(t.Context(), args)
	require.NoError(t, err)
	assert.Equal(t, args, got)

	data, err = os.ReadFile(configPath)
	require.NoError(t, err)
	var config map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &config))

	var goFiles []string
	require.NoError(t, json.Unmarshal(config["GoFiles"], &goFiles))
	assert.Equal(t, []string{"source.go", vetPath}, goFiles)
	assert.JSONEq(t, `"example.com/cgo"`, string(config["ImportPath"]))
}

func TestInterceptVetIgnoresCgoSourceWithoutPreservedCopy(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "vet.cfg")
	original := []byte(`{"GoFiles":["source.go","source.cgo1.go"]}`)
	require.NoError(t, os.WriteFile(configPath, original, 0o600))

	_, err := interceptVet(t.Context(), []string{vetToolName, configPath})
	require.NoError(t, err)

	data, err := os.ReadFile(configPath)
	require.NoError(t, err)
	assert.Equal(t, original, data)
}

func TestInterceptVetLogsUnexpectedArguments(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx := util.ContextWithLogger(t.Context(), logger)
	args := []string{vetToolName, "-tests"}

	got, err := interceptVet(ctx, args)

	require.NoError(t, err)
	assert.Equal(t, args, got)
	assert.Contains(t, logs.String(), "vet invocation missing expected vet.cfg argument")
}

// TestInterceptVetWithoutGoFiles covers a vet config that carries no GoFiles
// key. There is no source list to rewrite, so the command passes through; the
// previous code indexed the missing key and reported the resulting nil as
// malformed JSON, failing the build.
func TestInterceptVetWithoutGoFiles(t *testing.T) {
	ctx := util.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))

	t.Run("absent key passes through", func(t *testing.T) {
		cfg := filepath.Join(t.TempDir(), "vet.cfg")
		require.NoError(t, os.WriteFile(cfg,
			[]byte(`{"Compiler":"gc","ImportPath":"example.com/p"}`), 0o644))
		args := []string{vetToolName, cfg}

		got, err := interceptVet(ctx, args)

		require.NoError(t, err)
		assert.Equal(t, args, got)
	})

	t.Run("malformed value still errors", func(t *testing.T) {
		cfg := filepath.Join(t.TempDir(), "vet.cfg")
		require.NoError(t, os.WriteFile(cfg,
			[]byte(`{"GoFiles":"not-a-list"}`), 0o644))

		_, err := interceptVet(ctx, []string{vetToolName, cfg})

		require.Error(t, err)
		assert.Contains(t, err.Error(), "parsing GoFiles from vet config")
	})
}

func TestUpdateImportConfig(t *testing.T) {
	t.Run("no importcfg path", func(t *testing.T) {
		ip := &instrumentPhase{
			importConfigPath: "",
		}
		err := ip.updateImportConfig(t.Context(), map[string]string{"fmt": "fmt"})
		require.NoError(t, err)
	})

	t.Run("empty new imports", func(t *testing.T) {
		tempDir := t.TempDir()
		cfgPath := filepath.Join(tempDir, "importcfg")
		err := os.WriteFile(cfgPath, []byte("packagefile fmt=/path/to/fmt.a\n"), 0o644)
		require.NoError(t, err)

		ip := &instrumentPhase{
			importConfigPath: cfgPath,
			importConfig: imports.ImportConfig{
				PackageFile: map[string]string{"fmt": "/path/to/fmt.a"},
			},
		}
		err = ip.updateImportConfig(t.Context(), map[string]string{})
		require.NoError(t, err)

		// File should not be modified
		content, err := os.ReadFile(cfgPath)
		require.NoError(t, err)
		assert.Equal(t, "packagefile fmt=/path/to/fmt.a\n", string(content))
	})

	t.Run("unsafe import is skipped", func(t *testing.T) {
		tempDir := t.TempDir()
		cfgPath := filepath.Join(tempDir, "importcfg")
		err := os.WriteFile(cfgPath, []byte("packagefile fmt=/path/to/fmt.a\n"), 0o644)
		require.NoError(t, err)

		ip := &instrumentPhase{
			importConfigPath: cfgPath,
			importConfig: imports.ImportConfig{
				PackageFile: map[string]string{"fmt": "/path/to/fmt.a"},
			},
		}
		err = ip.updateImportConfig(t.Context(), map[string]string{"unsafe": "unsafe"})
		require.NoError(t, err)

		// File should not be modified since unsafe is skipped
		content, err := os.ReadFile(cfgPath)
		require.NoError(t, err)
		assert.Equal(t, "packagefile fmt=/path/to/fmt.a\n", string(content))
	})

	t.Run("cgo C pseudo-package is skipped", func(t *testing.T) {
		tempDir := t.TempDir()
		cfgPath := filepath.Join(tempDir, "importcfg")
		err := os.WriteFile(cfgPath, []byte("packagefile fmt=/path/to/fmt.a\n"), 0o644)
		require.NoError(t, err)

		ip := &instrumentPhase{
			importConfigPath: cfgPath,
			importConfig: imports.ImportConfig{
				PackageFile: map[string]string{"fmt": "/path/to/fmt.a"},
			},
		}
		err = ip.updateImportConfig(t.Context(), map[string]string{"C": "C"})
		require.NoError(t, err)

		// File should not be modified since C is the cgo pseudo-package
		content, err := os.ReadFile(cfgPath)
		require.NoError(t, err)
		assert.Equal(t, "packagefile fmt=/path/to/fmt.a\n", string(content))
	})

	t.Run("import already exists", func(t *testing.T) {
		tempDir := t.TempDir()
		cfgPath := filepath.Join(tempDir, "importcfg")
		err := os.WriteFile(cfgPath, []byte("packagefile fmt=/path/to/fmt.a\n"), 0o644)
		require.NoError(t, err)

		ip := &instrumentPhase{
			importConfigPath: cfgPath,
			importConfig: imports.ImportConfig{
				PackageFile: map[string]string{"fmt": "/path/to/fmt.a"},
			},
		}
		err = ip.updateImportConfig(t.Context(), map[string]string{"fmt": "fmt"})
		require.NoError(t, err)

		// File should not be modified since fmt already exists
		content, err := os.ReadFile(cfgPath)
		require.NoError(t, err)
		assert.Equal(t, "packagefile fmt=/path/to/fmt.a\n", string(content))
	})

	t.Run("nil PackageFile map", func(t *testing.T) {
		tempDir := t.TempDir()
		cfgPath := filepath.Join(tempDir, "importcfg")
		err := os.WriteFile(cfgPath, []byte(""), 0o644)
		require.NoError(t, err)

		ip := &instrumentPhase{
			logger:           slog.Default(),
			importConfigPath: cfgPath,
			importConfig: imports.ImportConfig{
				PackageFile: nil, // Intentionally nil
			},
		}

		// Should not panic, even though we're trying to add imports
		err = ip.updateImportConfig(t.Context(), map[string]string{"unsafe": "unsafe"})
		require.NoError(t, err)
	})
}

func TestTrackAddedImports(t *testing.T) {
	t.Run("empty packages does nothing", func(t *testing.T) {
		tempDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, tempDir)

		err := trackAddedImports(map[string]string{})
		require.NoError(t, err)

		// No file should be created
		files, err := addedImportFiles()
		require.NoError(t, err)
		assert.Empty(t, files)
	})

	t.Run("creates per-process file", func(t *testing.T) {
		tempDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, tempDir)

		// Create build temp directory
		err := os.MkdirAll(util.GetBuildTempDir(), 0o755)
		require.NoError(t, err)

		packages := map[string]string{
			"fmt":     "/path/to/fmt.a",
			"context": "/path/to/context.a",
		}

		err = trackAddedImports(packages)
		require.NoError(t, err)

		// Verify file was created with correct name pattern
		expectedPath := util.GetAddedImportsFileForProcess()
		_, err = os.Stat(expectedPath)
		require.NoError(t, err, "per-process file should exist")

		// Verify contents
		data, err := os.ReadFile(expectedPath)
		require.NoError(t, err)

		var result map[string]string
		err = json.Unmarshal(data, &result)
		require.NoError(t, err)

		assert.Equal(t, packages, result)
	})
}

func TestLoadAddedImports(t *testing.T) {
	t.Run("no files returns empty map", func(t *testing.T) {
		tempDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, tempDir)

		// Create build temp directory (empty)
		err := os.MkdirAll(util.GetBuildTempDir(), 0o755)
		require.NoError(t, err)

		result, err := loadAddedImports(t.Context())
		require.NoError(t, err)
		assert.NotNil(t, result)
		assert.Empty(t, result)
	})

	t.Run("missing build directory returns empty map", func(t *testing.T) {
		// No .otelc-build directory was ever created.
		t.Setenv(util.EnvOtelcWorkDir, t.TempDir())

		result, err := loadAddedImports(t.Context())
		require.NoError(t, err)
		assert.NotNil(t, result)
		assert.Empty(t, result)
	})

	t.Run("merges multiple per-process files", func(t *testing.T) {
		tempDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, tempDir)

		// Create build temp directory
		buildDir := util.GetBuildTempDir()
		err := os.MkdirAll(buildDir, 0o755)
		require.NoError(t, err)

		// Simulate files from different processes
		file1 := filepath.Join(buildDir, "added_imports.1234.json")
		file2 := filepath.Join(buildDir, "added_imports.5678.json")
		file3 := filepath.Join(buildDir, "added_imports.9012.json")

		data1, _ := json.Marshal(map[string]string{"fmt": "/path/to/fmt.a"})
		data2, _ := json.Marshal(map[string]string{"context": "/path/to/context.a"})
		data3, _ := json.Marshal(map[string]string{"strings": "/path/to/strings.a"})

		require.NoError(t, os.WriteFile(file1, data1, 0o644))
		require.NoError(t, os.WriteFile(file2, data2, 0o644))
		require.NoError(t, os.WriteFile(file3, data3, 0o644))

		result, err := loadAddedImports(t.Context())
		require.NoError(t, err)

		expected := map[string]string{
			"fmt":     "/path/to/fmt.a",
			"context": "/path/to/context.a",
			"strings": "/path/to/strings.a",
		}
		assert.Equal(t, expected, result)
	})

	t.Run("handles corrupted JSON gracefully", func(t *testing.T) {
		tempDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, tempDir)

		// Create build temp directory
		buildDir := util.GetBuildTempDir()
		err := os.MkdirAll(buildDir, 0o755)
		require.NoError(t, err)

		// One valid file, one corrupted
		validFile := filepath.Join(buildDir, "added_imports.1111.json")
		corruptedFile := filepath.Join(buildDir, "added_imports.2222.json")

		validData, _ := json.Marshal(map[string]string{"fmt": "/path/to/fmt.a"})
		require.NoError(t, os.WriteFile(validFile, validData, 0o644))
		require.NoError(t, os.WriteFile(corruptedFile, []byte("not valid json"), 0o644))

		result, err := loadAddedImports(t.Context())
		require.NoError(t, err)

		// Should still get the valid import
		expected := map[string]string{"fmt": "/path/to/fmt.a"}
		assert.Equal(t, expected, result)
	})

	t.Run("later file overrides earlier for same package", func(t *testing.T) {
		tempDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, tempDir)

		// Create build temp directory
		buildDir := util.GetBuildTempDir()
		err := os.MkdirAll(buildDir, 0o755)
		require.NoError(t, err)

		// Two files with same package but different archives
		// Note: os.ReadDir returns entries in lexical order
		file1 := filepath.Join(buildDir, "added_imports.1111.json")
		file2 := filepath.Join(buildDir, "added_imports.2222.json")

		data1, _ := json.Marshal(map[string]string{"fmt": "/old/path/fmt.a"})
		data2, _ := json.Marshal(map[string]string{"fmt": "/new/path/fmt.a"})

		require.NoError(t, os.WriteFile(file1, data1, 0o644))
		require.NoError(t, os.WriteFile(file2, data2, 0o644))

		result, err := loadAddedImports(t.Context())
		require.NoError(t, err)

		// The second file (lexically) should win
		assert.Equal(t, "/new/path/fmt.a", result["fmt"])
	})

	t.Run("ignores entries that do not match the tracking pattern", func(t *testing.T) {
		tempDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, tempDir)

		buildDir := util.GetBuildTempDir()
		require.NoError(t, os.MkdirAll(buildDir, 0o755))

		validData, _ := json.Marshal(map[string]string{"fmt": "/path/to/fmt.a"})
		require.NoError(t, os.WriteFile(filepath.Join(buildDir, "added_imports.1.json"), validData, 0o644))

		// None of these should be picked up: wrong suffix or wrong prefix.
		require.NoError(t, os.WriteFile(filepath.Join(buildDir, "added_imports.1.txt"), validData, 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(buildDir, "other_added_imports.1.json"), validData, 0o644))

		result, err := loadAddedImports(t.Context())
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"fmt": "/path/to/fmt.a"}, result)
	})
}

func TestCleanupImportTrackingFiles(t *testing.T) {
	t.Run("removes all tracking files", func(t *testing.T) {
		tempDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, tempDir)

		// Create build temp directory
		buildDir := util.GetBuildTempDir()
		err := os.MkdirAll(buildDir, 0o755)
		require.NoError(t, err)

		// Create some tracking files
		file1 := filepath.Join(buildDir, "added_imports.1234.json")
		file2 := filepath.Join(buildDir, "added_imports.5678.json")
		require.NoError(t, os.WriteFile(file1, []byte("{}"), 0o644))
		require.NoError(t, os.WriteFile(file2, []byte("{}"), 0o644))

		// Also create a non-tracking file that should NOT be removed
		otherFile := filepath.Join(buildDir, "other.json")
		require.NoError(t, os.WriteFile(otherFile, []byte("{}"), 0o644))

		CleanupImportTrackingFiles()

		// Tracking files should be removed
		_, err = os.Stat(file1)
		assert.True(t, os.IsNotExist(err), "tracking file 1 should be removed")
		_, err = os.Stat(file2)
		assert.True(t, os.IsNotExist(err), "tracking file 2 should be removed")

		// Other file should still exist
		_, err = os.Stat(otherFile)
		assert.NoError(t, err, "non-tracking file should still exist")
	})

	t.Run("handles empty directory gracefully", func(t *testing.T) {
		tempDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, tempDir)

		// Create build temp directory (empty)
		err := os.MkdirAll(util.GetBuildTempDir(), 0o755)
		require.NoError(t, err)

		// Should not panic
		CleanupImportTrackingFiles()
	})

	t.Run("handles missing directory gracefully", func(t *testing.T) {
		// The very first build has no .otelc-build directory yet.
		t.Setenv(util.EnvOtelcWorkDir, t.TempDir())

		// Should not panic
		CleanupImportTrackingFiles()
	})
}

func TestLoadAddedImportsWithGlobMetaCharactersInPath(t *testing.T) {
	// A workspace path containing glob meta-characters (here a character
	// class) must not stop the tracking files from being discovered.
	workDir := filepath.Join(t.TempDir(), "project-[dev]")
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	writeAddedImports(t, map[string]string{"fmt": "/path/to/fmt.a"})

	result, err := loadAddedImports(t.Context())
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"fmt": "/path/to/fmt.a"}, result)
}

func TestCleanupImportTrackingFilesWithGlobMetaCharactersInPath(t *testing.T) {
	workDir := filepath.Join(t.TempDir(), "project-[dev]")
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	buildDir := util.GetBuildTempDir()
	require.NoError(t, os.MkdirAll(buildDir, 0o755))
	trackingFile := filepath.Join(buildDir, "added_imports.1.json")
	require.NoError(t, os.WriteFile(trackingFile, []byte("{}"), 0o644))

	CleanupImportTrackingFiles()

	_, err := os.Stat(trackingFile)
	assert.True(t, os.IsNotExist(err), "tracking file should be removed")
}

// goCompileToolPath returns the path to the toolchain's compile binary, which
// answers the `-V=full` probe the same way a real toolexec sees it.
func goCompileToolPath(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "env", "GOTOOLDIR").Output()
	require.NoError(t, err)
	name := "compile"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(strings.TrimSpace(string(out)), name)
}

func TestKeepForDebugCopyError(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	ip := &instrumentPhase{
		logger:      slog.Default(),
		compileArgs: []string{"-p", "example.com/mod/pkg"},
	}
	// The source file does not exist, so CopyFile fails. The failure is only
	// logged as a warning because this is best-effort debugging output.
	ip.keepForDebug(filepath.Join(workDir, "missing.go"))
}

func TestInterceptCompileImportCfgParseError(t *testing.T) {
	ctx := util.ContextWithLogger(t.Context(), slog.Default())
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	srcFile := filepath.Join(workDir, "main.go")
	rset := rule.NewInstRuleSet("main")
	rset.AddFileRule(&rule.InstFileRule{InstBaseRule: rule.InstBaseRule{Name: "r"}, File: "extra.go"})
	data, err := json.Marshal([]*rule.InstRuleSet{rset})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), data, 0o644))

	args := []string{
		"compile",
		"-o", filepath.Join(t.TempDir(), "out.a"),
		"-importcfg", filepath.Join(t.TempDir(), "missing.importcfg"),
		"-p", "main",
		srcFile,
	}
	_, err = interceptCompile(ctx, args)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "importcfg")
}

func TestInterceptCompileImportNamesLoadError(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), []byte(`[]`), 0o644))
	require.NoError(t, os.WriteFile(util.GetImportNamesFile(), []byte("not json"), 0o644))

	ctx := util.ContextWithLogger(t.Context(), slog.Default())
	args := []string{
		"compile",
		"-o", filepath.Join(t.TempDir(), "out.a"),
		"-p", "main",
	}
	_, err := interceptCompile(ctx, args)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unmarshal")
}

func TestUpdateImportConfigAddsResolvedImport(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	cfgPath := filepath.Join(workDir, "importcfg")
	require.NoError(t, os.WriteFile(cfgPath, []byte("packagefile context=/unused/context.a\n"), 0o644))

	ip := &instrumentPhase{
		logger:           slog.Default(),
		importConfigPath: cfgPath,
		importConfig: imports.ImportConfig{
			PackageFile: map[string]string{"context": "/unused/context.a"},
		},
	}
	require.NoError(t, ip.updateImportConfig(t.Context(), map[string]string{"fmt": "fmt"}))

	content, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	assert.Contains(t, string(content), "packagefile fmt=")
}

func TestUpdateImportConfigResolveError(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	cfgPath := filepath.Join(workDir, "importcfg")
	require.NoError(t, os.WriteFile(cfgPath, []byte(""), 0o644))

	ip := &instrumentPhase{
		logger:           slog.Default(),
		importConfigPath: cfgPath,
		importConfig: imports.ImportConfig{
			PackageFile: map[string]string{},
		},
	}
	// The import path does not exist, so archive resolution fails.
	err := ip.updateImportConfig(t.Context(), map[string]string{"example.invalid/nonexistent/pkg": "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving")
}

func TestUpdateImportConfigWriteError(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	// The parent directory does not exist, so the importcfg rewrite fails.
	cfgPath := filepath.Join(workDir, "missing", "importcfg")
	ip := &instrumentPhase{
		logger:           slog.Default(),
		importConfigPath: cfgPath,
		importConfig: imports.ImportConfig{
			PackageFile: map[string]string{},
		},
	}
	err := ip.updateImportConfig(t.Context(), map[string]string{"fmt": "fmt"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create temporary file")
}

func TestUpdateImportConfigTrackError(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	// No .otelc-build directory is created, so the per-process tracking file
	// write fails after the importcfg is updated. That failure is non-fatal.
	cfgPath := filepath.Join(workDir, "importcfg")
	require.NoError(t, os.WriteFile(cfgPath, []byte(""), 0o644))

	ip := &instrumentPhase{
		logger:           slog.Default(),
		importConfigPath: cfgPath,
		importConfig: imports.ImportConfig{
			PackageFile: map[string]string{},
		},
	}
	require.NoError(t, ip.updateImportConfig(t.Context(), map[string]string{"fmt": "fmt"}))
}

func TestTrackAddedImportsWriteError(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	// No .otelc-build directory exists, so the write fails.
	err := trackAddedImports(map[string]string{"fmt": "/path/to/fmt.a"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "writing imports file")
}

func TestLoadAddedImportsScanError(t *testing.T) {
	if runtime.GOOS == "windows" {
		// On Windows a regular file used as a directory reports a missing
		// path, which loadAddedImports treats like an absent directory.
		t.Skip("directory-scan error cannot be triggered on Windows")
	}
	ctx := util.ContextWithLogger(t.Context(), slog.Default())
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	// A regular file where the build temp directory is expected makes the
	// directory scan fail with a non-not-exist error.
	require.NoError(t, os.WriteFile(util.GetBuildTempDir(), []byte("not a directory"), 0o644))

	_, err := loadAddedImports(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading build temp directory")
}

func TestLoadAddedImportsIgnoresDirectoryEntry(t *testing.T) {
	ctx := util.ContextWithLogger(t.Context(), slog.Default())
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	buildDir := util.GetBuildTempDir()
	require.NoError(t, os.MkdirAll(buildDir, 0o755))
	// A directory whose name matches the tracking-file pattern is ignored.
	require.NoError(t, os.Mkdir(filepath.Join(buildDir, "added_imports.1.json"), 0o755))

	result, err := loadAddedImports(ctx)
	require.NoError(t, err)
	assert.Empty(t, result)
}

func writeAddedImports(t *testing.T, packages map[string]string) {
	t.Helper()
	data, err := json.Marshal(packages)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(util.GetBuildTempDir(), "added_imports.1.json"), data, 0o644))
}

func TestAppendConfigurationSnapshotLinkerFlag(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	snapshot := []byte(`{"version":1,"values":{"go.sample.enabled":true}}`)
	require.NoError(t, os.WriteFile(util.GetApplicationConfigurationFile(), snapshot, 0o600))
	state, err := configuration.EncodeApplicationSnapshotState(snapshot)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(util.GetApplicationConfigurationStateFile(), state, 0o600))

	wantSetting := util.ConfigurationSnapshotLinkerVariable + "=" + string(snapshot)
	got, err := appendConfigurationSnapshotLinkerFlag([]string{"/go/link", "-buildid", "id", "main.o"})
	require.NoError(t, err)
	assert.Equal(t, []string{"/go/link", "-X", wantSetting, "-buildid", "id", "main.o"}, got)

	// Trailing boolean flag before positional archive still receives -X before main.o.
	got, err = appendConfigurationSnapshotLinkerFlag([]string{"/go/link", "-s", "main.o"})
	require.NoError(t, err)
	assert.Equal(t, []string{"/go/link", "-X", wantSetting, "-s", "main.o"}, got)

	got, err = appendConfigurationSnapshotLinkerFlag([]string{
		"/go/link", "-X", "example.com/other.version=keep", "-X",
		util.ConfigurationSnapshotLinkerVariable + `={"old":true}`, "main.o",
	})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"/go/link", "-X", "example.com/other.version=keep", "-X", wantSetting, "main.o",
	}, got)

	got, err = appendConfigurationSnapshotLinkerFlag([]string{
		"/go/link", "-buildid", "id", "-X=example.com/other.version=keep",
		"-X=" + util.ConfigurationSnapshotLinkerVariable + `={"old":true}`, "main.o",
	})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"/go/link", "-buildid", "id", "-X=example.com/other.version=keep",
		"-X=" + wantSetting, "main.o",
	}, got)
}

func TestAppendConfigurationSnapshotLinkerFlagArtifactStates(t *testing.T) {
	snapshot := []byte(`{"version":1,"values":{"go.sample.enabled":true}}`)
	state, err := configuration.EncodeApplicationSnapshotState(snapshot)
	require.NoError(t, err)
	emptyState, err := configuration.EncodeApplicationSnapshotState(nil)
	require.NoError(t, err)

	args := []string{"/go/link", "-buildid", "id", "main.o"}
	tests := []struct {
		name         string
		state        []byte
		payload      []byte
		stateIsDir   bool
		payloadIsDir bool
		wantError    string
	}{
		{name: "no artifacts"},
		{name: "intentionally absent snapshot", state: emptyState},
		{
			name:      "required payload is missing",
			state:     state,
			wantError: "required application configuration snapshot is missing",
		},
		{
			name:       "state path is not a file",
			stateIsDir: true,
			wantError:  "reading application configuration snapshot state",
		},
		{
			name:         "payload path is not a file",
			state:        state,
			payloadIsDir: true,
			wantError:    "reading application configuration snapshot",
		},
		{
			name:      "payload digest does not match state",
			state:     state,
			payload:   []byte(`{"version":1,"values":{"go.sample.enabled":false}}`),
			wantError: "application configuration snapshot digest mismatch",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
			statePath := util.GetApplicationConfigurationStateFile()
			payloadPath := util.GetApplicationConfigurationFile()
			if tt.stateIsDir {
				require.NoError(t, os.Mkdir(statePath, 0o755))
			} else if tt.state != nil {
				require.NoError(t, os.WriteFile(statePath, tt.state, 0o600))
			}
			if tt.payloadIsDir {
				require.NoError(t, os.Mkdir(payloadPath, 0o755))
			} else if tt.payload != nil {
				require.NoError(t, os.WriteFile(payloadPath, tt.payload, 0o600))
			}

			got, callErr := appendConfigurationSnapshotLinkerFlag(args)

			if tt.wantError != "" {
				require.ErrorContains(t, callErr, tt.wantError)
				return
			}
			require.NoError(t, callErr)
			assert.Equal(t, args, got)
		})
	}
}

func TestAppendConfigurationSnapshotLinkerFlagRejectsCorruptSnapshot(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	state, err := configuration.EncodeApplicationSnapshotState(
		[]byte(`{"version":1,"values":{"go.sample.enabled":true}}`),
	)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(util.GetApplicationConfigurationStateFile(), state, 0o600))
	require.NoError(t, os.WriteFile(util.GetApplicationConfigurationFile(), []byte("not JSON"), 0o600))
	_, err = appendConfigurationSnapshotLinkerFlag([]string{"/go/link"})
	require.ErrorContains(t, err, "decode application configuration snapshot")
}

func TestAppendConfigurationSnapshotLinkerFlagRejectsMissingState(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	require.NoError(t, os.WriteFile(
		util.GetApplicationConfigurationFile(),
		[]byte(`{"version":1,"values":{"go.sample.enabled":true}}`),
		0o600,
	))
	_, err := appendConfigurationSnapshotLinkerFlag([]string{"/go/link"})
	require.ErrorContains(t, err, "snapshot state is missing")
}

func TestAppendToolIdentityLinkerFlags(t *testing.T) {
	got := appendToolIdentityLinkerFlagsWithVersion([]string{"/go/link", "-buildid", "id", "main.o"}, "v1.9.0")
	assert.Equal(t, []string{
		"/go/link",
		"-X", util.ToolVersionLinkerVariable + "=v1.9.0",
		"-X", util.ToolNameLinkerVariable + "=" + util.DefaultToolName,
		"-buildid", "id", "main.o",
	}, got)

	// Trailing boolean flag before positional archive still receives -X before main.o.
	got = appendToolIdentityLinkerFlagsWithVersion([]string{"/go/link", "-s", "main.o"}, "v1.9.0")
	assert.Equal(t, []string{
		"/go/link",
		"-X", util.ToolVersionLinkerVariable + "=v1.9.0",
		"-X", util.ToolNameLinkerVariable + "=" + util.DefaultToolName,
		"-s", "main.o",
	}, got)

	// Single -X= override before positional archive is overwritten and the missing flag is inserted before main.o.
	got = appendToolIdentityLinkerFlagsWithVersion([]string{
		"/go/link",
		"-X=" + util.ToolNameLinkerVariable + "=custom-distro",
		"main.o",
	}, "v1.9.0")
	assert.Equal(t, []string{
		"/go/link",
		"-X", util.ToolVersionLinkerVariable + "=v1.9.0",
		"-X=" + util.ToolNameLinkerVariable + "=" + util.DefaultToolName,
		"main.o",
	}, got)

	// Overwrites existing -X and -X= values so the active tool owns its identity.
	got = appendToolIdentityLinkerFlagsWithVersion([]string{
		"/go/link",
		"-X", util.ToolNameLinkerVariable + "=custom-distro",
		"-X=" + util.ToolVersionLinkerVariable + "=v2.0.0",
		"main.o",
	}, "v1.9.0")
	assert.Equal(t, []string{
		"/go/link",
		"-X", util.ToolNameLinkerVariable + "=" + util.DefaultToolName,
		"-X=" + util.ToolVersionLinkerVariable + "=v1.9.0",
		"main.o",
	}, got)

	// Skips version flag when version is empty.
	got = appendToolIdentityLinkerFlagsWithVersion([]string{"/go/link", "main.o"}, "")
	assert.Equal(t, []string{
		"/go/link",
		"-X", util.ToolNameLinkerVariable + "=" + util.DefaultToolName,
		"main.o",
	}, got)
}

func TestInterceptLinkNoImportCfg(t *testing.T) {
	ctx := util.ContextWithLogger(t.Context(), slog.Default())
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())

	args := []string{"link", "-o", "exe", "-buildid", "id"}
	result, err := interceptLink(ctx, args)
	require.NoError(t, err)
	assert.Equal(t, appendToolIdentityLinkerFlags(args), result)
}

func TestInterceptLinkLoadError(t *testing.T) {
	if runtime.GOOS == "windows" {
		// On Windows a regular file used as a directory reports a missing
		// path, which loadAddedImports treats like an absent directory.
		t.Skip("directory-scan error cannot be triggered on Windows")
	}
	ctx := util.ContextWithLogger(t.Context(), slog.Default())
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	// A regular file where the build temp directory is expected makes
	// loadAddedImports fail. That failure is not fatal: the link still
	// recovers rule-added imports from matched.json. With no matched rules
	// and nothing to add, the link command is passed through unchanged.
	require.NoError(t, os.WriteFile(util.GetBuildTempDir(), []byte("not a directory"), 0o644))

	cfgPath := filepath.Join(workDir, "importcfg.link")
	require.NoError(t, os.WriteFile(cfgPath, []byte("packagefile fmt=/unused/fmt.a\n"), 0o644))
	args := []string{"link", "-o", "exe", "-buildid", "id", "-importcfg", cfgPath}
	result, err := interceptLink(ctx, args)
	require.NoError(t, err)
	assert.Equal(t, appendToolIdentityLinkerFlags(args), result)
}

func TestInterceptLinkParseError(t *testing.T) {
	ctx := util.ContextWithLogger(t.Context(), slog.Default())
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	writeAddedImports(t, map[string]string{"fmt": "/new/fmt.a"})

	args := []string{"link", "-o", "exe", "-buildid", "id", "-importcfg", filepath.Join(workDir, "missing.link")}
	_, err := interceptLink(ctx, args)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "importcfg")
}

func TestInterceptLinkUpdatesConfig(t *testing.T) {
	ctx := util.ContextWithLogger(t.Context(), slog.Default())
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	writeAddedImports(t, map[string]string{"fmt": "/new/fmt.a"})

	linkCfg := filepath.Join(workDir, "importcfg.link")
	require.NoError(t, os.WriteFile(linkCfg, []byte(""), 0o644))

	args := []string{"link", "-o", "exe", "-buildid", "id", "-importcfg", linkCfg}
	result, err := interceptLink(ctx, args)
	require.NoError(t, err)
	assert.Equal(t, appendToolIdentityLinkerFlags(args), result)

	content, err := os.ReadFile(linkCfg)
	require.NoError(t, err)
	assert.Contains(t, string(content), "packagefile fmt=/new/fmt.a")
}

func TestInterceptLinkAllImportsPresent(t *testing.T) {
	ctx := util.ContextWithLogger(t.Context(), slog.Default())
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	writeAddedImports(t, map[string]string{"fmt": "/new/fmt.a"})

	linkCfg := filepath.Join(workDir, "importcfg.link")
	require.NoError(t, os.WriteFile(linkCfg, []byte("packagefile fmt=/old/fmt.a\n"), 0o644))

	args := []string{"link", "-o", "exe", "-buildid", "id", "-importcfg", linkCfg}
	result, err := interceptLink(ctx, args)
	require.NoError(t, err)
	assert.Equal(t, appendToolIdentityLinkerFlags(args), result)

	content, err := os.ReadFile(linkCfg)
	require.NoError(t, err)
	assert.Equal(t, "packagefile fmt=/old/fmt.a\n", string(content))
}

func TestResolvePackageName(t *testing.T) {
	dir := t.TempDir()
	testMain := filepath.Join(dir, "_testmain.go")
	require.NoError(t, os.WriteFile(testMain,
		[]byte("// Code generated by 'go test'. DO NOT EDIT.\n\npackage main\n"), 0o644))

	t.Run("reads the package clause from the compile sources", func(t *testing.T) {
		ip := &instrumentPhase{compileArgs: []string{
			"compile", "-o", "_pkg_.a", "-p", "main", "-pack", testMain,
		}}
		name, err := ip.resolvePackageName()
		require.NoError(t, err)
		assert.Equal(t, "main", name)
	})

	t.Run("prefers the package clause over the -p import path", func(t *testing.T) {
		ip := &instrumentPhase{compileArgs: []string{
			"compile", "-o", "_pkg_.a", "-p", "example.com/foo", "-pack", testMain,
		}}
		name, err := ip.resolvePackageName()
		require.NoError(t, err)
		assert.Equal(t, "main", name)
	})

	t.Run("skips flag values that are not readable Go files", func(t *testing.T) {
		ip := &instrumentPhase{compileArgs: []string{
			"compile", "-o", filepath.Join(dir, "absent.go"), "-pack", testMain,
		}}
		name, err := ip.resolvePackageName()
		require.NoError(t, err)
		assert.Equal(t, "main", name)
	})

	t.Run("returns empty when the command lists no Go source", func(t *testing.T) {
		ip := &instrumentPhase{compileArgs: []string{"compile", "-o", "_pkg_.a", "-p", "main"}}
		name, err := ip.resolvePackageName()
		require.NoError(t, err)
		assert.Empty(t, name)
	})

	t.Run("propagates a parse failure", func(t *testing.T) {
		broken := filepath.Join(dir, "broken.go")
		require.NoError(t, os.WriteFile(broken, []byte("not a go file"), 0o644))
		ip := &instrumentPhase{compileArgs: []string{"compile", broken}}
		_, err := ip.resolvePackageName()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parsing package clause")
	})
}

func TestInterceptCompileFileRuleWithoutPackageName(t *testing.T) {
	setup := func(t *testing.T, sources ...string) (string, []string) {
		t.Setenv(util.EnvOtelcWorkDir, t.TempDir())

		rulesDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(rulesDir, "added.go"),
			[]byte("//go:build ignore\n\npackage myrules\n\nfunc init() {}\n"), 0o644))

		// Setup hands over an empty PackageName for the generated test main.
		set := rule.NewInstRuleSet("main")
		fileRule := &rule.InstFileRule{File: "added.go", Path: rulesDir, ResolvedPath: rulesDir}
		fileRule.Name = "add_to_main"
		set.AddFileRule(fileRule)
		// Setup records whether the compile belongs to a test binary.
		set.IsTest = util.IsTestBuild(sources)
		data, err := json.Marshal([]*rule.InstRuleSet{set})
		require.NoError(t, err)
		matched := util.GetMatchedRuleFile()
		require.NoError(t, os.MkdirAll(filepath.Dir(matched), 0o755))
		require.NoError(t, os.WriteFile(matched, data, 0o644))

		buildDir := t.TempDir()
		args := make([]string, 0, 7+len(sources))
		args = append(args, "compile", "-o", filepath.Join(buildDir, "_pkg_.a"), "-p", "main", "-buildid", "x")
		for _, name := range sources {
			path := filepath.Join(buildDir, name)
			require.NoError(t, os.WriteFile(path, []byte("package main\n"), 0o644))
			args = append(args, path)
		}
		return buildDir, args
	}

	t.Run("resolves the name from the compile sources", func(t *testing.T) {
		buildDir, args := setup(t, "_testmain.go")
		ctx := util.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))

		newArgs, err := interceptCompile(ctx, args)
		require.NoError(t, err)

		added := filepath.Join(buildDir, "otelc.added.go")
		assert.Contains(t, newArgs, added)
		name, err := ast.ParsePackageName(added)
		require.NoError(t, err)
		assert.Equal(t, "main", name)
	})

	t.Run("errors when there is nothing to resolve from", func(t *testing.T) {
		buildDir, args := setup(t)
		ctx := util.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))

		_, err := interceptCompile(ctx, args)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot resolve the package name")
		assert.NoFileExists(t, filepath.Join(buildDir, "otelc.added.go"))
	})

	t.Run("propagates a parse failure", func(t *testing.T) {
		buildDir, args := setup(t, "_testmain.go")
		broken := filepath.Join(buildDir, "_testmain.go")
		require.NoError(t, os.WriteFile(broken, []byte("not a go file"), 0o644))
		ctx := util.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))

		_, err := interceptCompile(ctx, args)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parsing package clause")
		assert.NoFileExists(t, filepath.Join(buildDir, "otelc.added.go"))
	})
}

func TestInterceptCompile_RaisesLang(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	buildDir := t.TempDir()
	sourcePath := filepath.Join(buildDir, "lib.go")
	require.NoError(t, os.WriteFile(sourcePath, []byte("package oldlib\n\nfunc Run() {}\n"), 0o644))

	set := rule.NewInstRuleSet("example.com/oldlib")
	set.PackageName = "oldlib"
	rawRule := &rule.InstRawRule{
		Func: "Run",
		Raw:  "var x any = 1\n_ = x",
		Lang: "go1.18",
	}
	rawRule.Name = "inject_any"
	set.AddRawRule(sourcePath, rawRule)

	data, err := json.Marshal([]*rule.InstRuleSet{set})
	require.NoError(t, err)
	matched := util.GetMatchedRuleFile()
	require.NoError(t, os.MkdirAll(filepath.Dir(matched), 0o755))
	require.NoError(t, os.WriteFile(matched, data, 0o644))

	ctx := util.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))
	args := []string{
		"compile",
		"-o", filepath.Join(buildDir, "_pkg_.a"),
		"-p", "example.com/oldlib",
		"-lang=go1.7",
		"-complete",
		sourcePath,
	}

	newArgs, err := interceptCompile(ctx, args)
	require.NoError(t, err)

	assert.Equal(t, "go1.18", util.FindFlagValue(newArgs, "-lang"))
	assert.False(t, slices.Contains(newArgs, "-complete"))
}

func TestInterceptLinkWriteError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod permissions are not enforced consistently on Windows")
	}

	ctx := util.ContextWithLogger(t.Context(), slog.Default())
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	writeAddedImports(t, map[string]string{"fmt": "/new/fmt.a"})

	cfgDir := filepath.Join(workDir, "linkcfg")
	require.NoError(t, os.Mkdir(cfgDir, 0o755))
	linkCfg := filepath.Join(cfgDir, "importcfg.link")
	require.NoError(t, os.WriteFile(linkCfg, []byte("packagefile context=/old/context.a\n"), 0o644))
	// The rewrite is atomic, so it needs to create a temporary file alongside
	// the target. Make the directory read-only so that creation fails.
	require.NoError(t, os.Chmod(cfgDir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(cfgDir, 0o755) })

	args := []string{"link", "-o", "exe", "-buildid", "id", "-importcfg", linkCfg}
	_, err := interceptLink(ctx, args)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create temporary file")
}

func TestInterceptToolVersionWriteError(t *testing.T) {
	ctx := util.ContextWithLogger(t.Context(), slog.Default())
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())

	// Replace os.Stdout with a closed file so the tool version line write fails.
	oldStdout := os.Stdout
	f, err := os.Create(filepath.Join(t.TempDir(), "closed"))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	os.Stdout = f                               //nolint:reassign // interceptToolVersion writes to os.Stdout; replace it with a closed file to force a write error
	t.Cleanup(func() { os.Stdout = oldStdout }) //nolint:reassign // restore the original os.Stdout

	err = interceptToolVersion(ctx, []string{goCompileToolPath(t), "-V=full"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "writing tool version")
}

func TestToolVersionLine(t *testing.T) {
	const identity = "v1.2.1-0123abc-bin.0123456789abcdef0123456789abcdef"
	marker := "otelc@" + identity

	t.Run("release toolchain without rules hash", func(t *testing.T) {
		got := toolVersionLine("compile version go1.26.5", "", identity)
		assert.Equal(t, "compile version go1.26.5 "+marker, got)
	})

	t.Run("release toolchain with rules hash", func(t *testing.T) {
		got := toolVersionLine("compile version go1.26.5", "abcd1234", identity)
		assert.Equal(t, "compile version go1.26.5 "+marker+"/abcd1234", got)
	})

	t.Run("devel toolchain changes the content ID used by Go", func(t *testing.T) {
		line := "compile version devel go1.27-abc123 buildID=x/y/z"
		got := toolVersionLine(line, "abcd1234", identity)
		assert.Equal(t, "compile version devel go1.27-abc123 buildID=x/y/z+"+marker+"+abcd1234", got)
		contentID := got[strings.LastIndex(got, "/")+1:]
		assert.Equal(t, "z+"+marker+"+abcd1234", contentID)
	})
}

func TestToolexecRejectsUnknownExecutable(t *testing.T) {
	originalExe := executablePath
	t.Cleanup(func() { executablePath = originalExe })
	executablePath = func() (string, error) { return "", os.ErrNotExist }

	err := Toolexec(t.Context(), []string{goCompileToolPath(t), "-V=full"}, false)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "finding the otelc executable")
}

func TestOtelcIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "otelc")
	require.NoError(t, os.WriteFile(path, []byte("first"), 0o600))
	first, err := executableIdentity(path, "v1.2.1", "0123abc")
	require.NoError(t, err)
	assert.Regexp(t, "^v1[.]2[.]1-0123abc-bin[.][0-9a-f]{32}$", first)

	copyPath := filepath.Join(t.TempDir(), "otelc-copy")
	require.NoError(t, os.WriteFile(copyPath, []byte("first"), 0o600))
	copied, err := executableIdentity(copyPath, "v1.2.1", "0123abc")
	require.NoError(t, err)
	assert.Equal(t, first, copied)

	require.NoError(t, os.WriteFile(path, []byte("other"), 0o600))
	changed, err := executableIdentity(path, "v1.2.1", "0123abc")
	require.NoError(t, err)
	assert.NotEqual(t, first, changed)
	unknown, err := executableIdentity(path, "v1.2.1", "unknown")
	require.NoError(t, err)
	assert.Regexp(t, "^v1[.]2[.]1-bin[.][0-9a-f]{32}$", unknown)
	_, err = executableIdentity(filepath.Join(t.TempDir(), "missing"), "v1.2.1", "")
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = executableIdentity(t.TempDir(), "v1.2.1", "")
	require.ErrorContains(t, err, "hashing the otelc executable")
}

func TestMarkedToolVersion(t *testing.T) {
	const raw = "compile version go1.26.5\n"
	identity, err := OtelcIdentity(executablePath)
	require.NoError(t, err)

	t.Run("no rules hash when matched.json is absent", func(t *testing.T) {
		t.Setenv(util.EnvOtelcWorkDir, t.TempDir())

		got := markedToolVersion(t.Context(), raw, identity)
		assert.Equal(t, "compile version go1.26.5 otelc@"+identity, got)
	})

	t.Run("appends a 16-hex-digit rules hash when matched.json is present", func(t *testing.T) {
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		require.NoError(t, os.MkdirAll(filepath.Join(workDir, util.BuildTempDir), 0o755))
		require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), []byte(`[{"module_path":"main"}]`), 0o644))

		got := markedToolVersion(t.Context(), raw, identity)
		assert.Regexp(t, `^compile version go1\.26\.5 otelc@\S+/[0-9a-f]{16}$`, got)
	})

	t.Run("build tags change the rules hash", func(t *testing.T) {
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		t.Setenv("GOFLAGS", "")
		require.NoError(t, os.MkdirAll(filepath.Join(workDir, util.BuildTempDir), 0o755))
		require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), []byte(`[{"module_path":"main"}]`), 0o644))

		t.Setenv(util.EnvOtelcBuildFlags, util.EncodeBuildFlags(nil))
		untagged := markedToolVersion(t.Context(), raw, identity)
		t.Setenv(util.EnvOtelcBuildFlags, util.EncodeBuildFlags([]string{"-tags=enterprise"}))
		tagged := markedToolVersion(t.Context(), raw, identity)
		t.Setenv(util.EnvOtelcBuildFlags, util.EncodeBuildFlags([]string{"-tags=beta"}))
		otherTag := markedToolVersion(t.Context(), raw, identity)

		assert.NotEqual(t, untagged, tagged)
		assert.NotEqual(t, tagged, otherTag)
	})

	t.Run("embedded GLS change invalidates the rules hash", func(t *testing.T) {
		content := []byte(`[{"module_path":"main"}]`)

		base := rulesDigest(content, nil, false, []byte("gls-v1"), nil)
		diffGLS := rulesDigest(content, nil, false, []byte("gls-v2"), nil)

		assert.NotEqual(t, base, diffGLS)
	})

	t.Run("cgo setting changes the rules hash", func(t *testing.T) {
		content := []byte("[{}]")
		assert.NotEqual(t,
			rulesDigest(content, nil, false, []byte("gls"), nil),
			rulesDigest(content, nil, true, []byte("gls"), nil))
	})

	t.Run("injected package hash changes the rules hash", func(t *testing.T) {
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		require.NoError(t, os.MkdirAll(filepath.Join(workDir, util.BuildTempDir), 0o755))
		require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), []byte(`[{"module_path":"main"}]`), 0o644))

		without := markedToolVersion(t.Context(), raw, identity)
		require.NoError(t, os.WriteFile(util.GetInjectedHashFile(), []byte("0011223344556677"), 0o644))
		first := markedToolVersion(t.Context(), raw, identity)
		require.NoError(t, os.WriteFile(util.GetInjectedHashFile(), []byte("8899aabbccddeeff"), 0o644))
		second := markedToolVersion(t.Context(), raw, identity)
		require.NoError(t, os.WriteFile(util.GetInjectedHashFile(), nil, 0o644))

		assert.NotEqual(t, without, first)
		assert.NotEqual(t, first, second)
		assert.Equal(t,
			without,
			markedToolVersion(t.Context(), raw, identity),
			"an empty hash file must not change the rules hash",
		)
	})

	t.Run("prefers rules_digest file over matched.json", func(t *testing.T) {
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		t.Setenv("GOFLAGS", "")
		t.Setenv(util.EnvOtelcBuildFlags, "")
		require.NoError(t, os.MkdirAll(filepath.Join(workDir, util.BuildTempDir), 0o755))
		require.NoError(t, os.WriteFile(util.GetRulesDigestFile(), []byte("0123456789abcdef\n"), 0o644))

		assert.Equal(t, "0123456789abcdef", RulesDigest())
		assert.Equal(
			t,
			"compile version go1.26.5 otelc@"+util.Version+"/0123456789abcdef",
			markedToolVersion(t.Context(), raw, util.Version),
		)

		// Different matched.json must not alter RulesDigest when rules_digest is present.
		require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), []byte(`[{"module_path":"other"}]`), 0o644))
		assert.Equal(t, "0123456789abcdef", RulesDigest())

		// An empty rules_digest falls back to matched.json.
		require.NoError(t, os.WriteFile(util.GetRulesDigestFile(), []byte("  \n"), 0o644))
		assert.NotEqual(t, "0123456789abcdef", RulesDigest())
		assert.Regexp(t, `^[0-9a-f]{16}$`, RulesDigest())
	})

	t.Run("build tags change RulesDigest when rules_digest is present", func(t *testing.T) {
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		t.Setenv("GOFLAGS", "")
		t.Setenv(util.EnvOtelcBuildFlags, "")
		require.NoError(t, os.MkdirAll(filepath.Join(workDir, util.BuildTempDir), 0o755))
		require.NoError(t, os.WriteFile(util.GetRulesDigestFile(), []byte("0123456789abcdef\n"), 0o644))

		untagged := RulesDigest()
		assert.Equal(t, "0123456789abcdef", untagged)

		t.Setenv("GOFLAGS", "-tags=enterprise")
		taggedGoflags := RulesDigest()
		assert.Regexp(t, `^[0-9a-f]{16}$`, taggedGoflags)
		assert.NotEqual(t, untagged, taggedGoflags)

		t.Setenv("GOFLAGS", "-tags=beta")
		otherTag := RulesDigest()
		assert.Regexp(t, `^[0-9a-f]{16}$`, otherTag)
		assert.NotEqual(t, untagged, otherTag)
		assert.NotEqual(t, taggedGoflags, otherTag)

		t.Setenv("GOFLAGS", "")
		t.Setenv(util.EnvOtelcBuildFlags, util.EncodeBuildFlags([]string{"-tags=enterprise"}))
		assert.Equal(t, taggedGoflags, RulesDigest())
	})

	t.Run("bound rules_digest requires matching matched.json", func(t *testing.T) {
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		t.Setenv("GOFLAGS", "")
		t.Setenv(util.EnvOtelcBuildFlags, "")
		require.NoError(t, os.MkdirAll(filepath.Join(workDir, util.BuildTempDir), 0o755))

		matchedContent := []byte(`[{"module_path":"main"}]`)
		matchedSum := sha256.Sum256(matchedContent)
		matchedTag := hex.EncodeToString(matchedSum[:8])
		require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), matchedContent, 0o644))
		require.NoError(t, os.WriteFile(util.GetRulesDigestFile(), []byte("0123456789abcdef "+matchedTag), 0o644))

		assert.Equal(t, "0123456789abcdef", RulesDigest())

		require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), []byte(`[{"module_path":"changed"}]`), 0o644))
		modifiedDigest := RulesDigest()
		assert.NotEqual(t, "0123456789abcdef", modifiedDigest)
		assert.Regexp(t, `^[0-9a-f]{16}$`, modifiedDigest)

		require.NoError(t, os.Remove(util.GetMatchedRuleFile()))
		assert.Empty(t, RulesDigest())
	})
}

func BenchmarkRulesDigest(b *testing.B) {
	b.Run("rules_digest", func(b *testing.B) {
		workDir := b.TempDir()
		b.Setenv(util.EnvOtelcWorkDir, workDir)
		b.Setenv("GOFLAGS", "")
		b.Setenv(util.EnvOtelcBuildFlags, "")
		require.NoError(b, os.MkdirAll(filepath.Join(workDir, util.BuildTempDir), 0o755))
		require.NoError(b, os.WriteFile(util.GetRulesDigestFile(), []byte("0123456789abcdef"), 0o644))

		for b.Loop() {
			if d := RulesDigest(); d != "0123456789abcdef" {
				b.Fatalf("unexpected digest %q", d)
			}
		}
	})

	b.Run("bound_rules_digest", func(b *testing.B) {
		workDir := b.TempDir()
		b.Setenv(util.EnvOtelcWorkDir, workDir)
		b.Setenv("GOFLAGS", "")
		b.Setenv(util.EnvOtelcBuildFlags, "")
		require.NoError(b, os.MkdirAll(filepath.Join(workDir, util.BuildTempDir), 0o755))
		matchedContent := []byte(strings.Repeat(`{"module_path":"example.com/pkg"},`, 2000))
		matchedTag := util.ShortSHA256(matchedContent)
		require.NoError(b, os.WriteFile(util.GetMatchedRuleFile(), matchedContent, 0o600))
		require.NoError(b, os.WriteFile(util.GetRulesDigestFile(), []byte("0123456789abcdef "+matchedTag), 0o600))

		for b.Loop() {
			if d := RulesDigest(); d != "0123456789abcdef" {
				b.Fatalf("unexpected digest %q", d)
			}
		}
	})
}

func TestWithoutWorkDirPaths(t *testing.T) {
	invocation := t.TempDir()
	t.Setenv(util.EnvOtelcInvocationDir, invocation)
	for _, directory := range []string{"runtime", "pkg", "instrumentation"} {
		path := filepath.Join(invocation, directory, "source.go")
		want := "<otelc-build>/" + filepath.Join(directory, "source.go")
		assert.Equal(t, want, string(WithoutWorkDirPaths([]byte(path))))
		encoded, err := json.Marshal(path)
		require.NoError(t, err)
		var decoded string
		require.NoError(t, json.Unmarshal(WithoutWorkDirPaths(encoded), &decoded))
		assert.Equal(t, want, decoded, "JSON paths must remain valid on Windows")
	}
	outside := filepath.Join(invocation+"-other", "source.go")
	assert.Equal(t, outside, string(WithoutWorkDirPaths([]byte(outside))))
}

func TestRulesDigestIgnoresInvocationPaths(t *testing.T) {
	digestIn := func(directory, file string) string {
		t.Helper()
		t.Setenv(util.EnvOtelcInvocationDir, directory)
		content, err := json.Marshal(map[string]string{
			"resolved_path": filepath.Join(directory, "instrumentation", "net", "http"),
			"file":          file,
		})
		require.NoError(t, err)
		return rulesDigest(content, nil, false, []byte("gls"), []byte("injected"))
	}
	first := digestIn(t.TempDir(), "hook.go")
	assert.Equal(t, first, digestIn(t.TempDir(), "hook.go"))
	assert.NotEqual(t, first, digestIn(t.TempDir(), "other.go"), "rule changes must still invalidate the cache")
}

func TestEnableNestedToolexec(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)

	// Built rather than hardcoded: the quoting depends on whether the test
	// binary's own path contains a space, which varies by machine.
	wantToken, err := nestedToolexecGoflagsToken(exe)
	require.NoError(t, err)

	t.Run("appends to existing GOFLAGS and sets the nested marker", func(t *testing.T) {
		t.Setenv("GOFLAGS", "-mod=mod")
		t.Setenv(util.EnvOtelcNestedToolexec, "")

		require.NoError(t, EnableNestedToolexec())

		goflags := os.Getenv("GOFLAGS")
		assert.Contains(t, goflags, "-mod=mod", "existing flags are preserved")
		assert.Contains(t, goflags, wantToken, "otelc is added as the toolexec")
		assert.Equal(t, "1", os.Getenv(util.EnvOtelcNestedToolexec))
	})

	t.Run("strips only unpatterned gcflags from GOFLAGS", func(t *testing.T) {
		t.Setenv("GOFLAGS", "-mod=mod -gcflags=-l '-gcflags=all=-N -l'")
		t.Setenv(util.EnvOtelcNestedToolexec, "")

		require.NoError(t, EnableNestedToolexec())

		tokens := util.SplitGoflags(os.Getenv("GOFLAGS"))
		assert.Contains(t, tokens, "-mod=mod")
		assert.Contains(t, tokens, "'-gcflags=all=-N -l'")
		assert.NotContains(t, tokens, "-gcflags=-l")
		assert.Contains(t, tokens, wantToken)
	})

	t.Run("handles empty GOFLAGS without leading whitespace", func(t *testing.T) {
		t.Setenv("GOFLAGS", "")
		t.Setenv(util.EnvOtelcNestedToolexec, "")

		require.NoError(t, EnableNestedToolexec())

		assert.Equal(t, wantToken, os.Getenv("GOFLAGS"))
	})

	t.Run("GOFLAGS survives both splits cmd/go performs", func(t *testing.T) {
		t.Setenv("GOFLAGS", "")
		t.Setenv(util.EnvOtelcNestedToolexec, "")

		require.NoError(t, EnableNestedToolexec())

		assert.Equal(t, []string{exe, "toolexec"}, parseToolexecFromGoflags(t, os.Getenv("GOFLAGS")))
	})

	t.Run("a spaced executable path survives both splits", func(t *testing.T) {
		// EnableNestedToolexec resolves its own path, so the spaced case is
		// exercised by calling the extracted helper directly and parsing the
		// result back the way cmd/go would.
		spaced := filepath.Join(string(filepath.Separator)+"opt", "my tools", "otelc")
		token, tokenErr := nestedToolexecGoflagsToken(spaced)
		require.NoError(t, tokenErr)

		assert.Equal(t, []string{spaced, "toolexec"}, parseToolexecFromGoflags(t, token))
	})

	t.Run("a spaced path carrying either quote is rejected", func(t *testing.T) {
		// Whitespace forces the inner quoting to pick one quote character, and
		// a quote already in the path supplies the other. Either kind gets us
		// there, so the rejection is not specific to single quotes.
		for _, path := range []string{`/home/it's me/otelc`, `/home/my "tools"/otelc`} {
			_, tokenErr := nestedToolexecGoflagsToken(path)
			require.Error(t, tokenErr, "%q should not be representable in GOFLAGS", path)
			assert.Contains(t, tokenErr.Error(), "cannot be passed to nested go commands through GOFLAGS")
		}
	})

	t.Run("a spaced path already carrying both quotes fails building the inner flag", func(t *testing.T) {
		// Distinct from the case above: here execPath itself has both quote
		// characters plus whitespace, so BuildToolexecFlag's own quoting of
		// execPath fails before the inner/outer nesting is even attempted.
		// nestedToolexecGoflagsToken adds no message of its own for this one,
		// BuildToolexecFlag's error already names execPath, so this asserts on
		// its wording rather than anything added downstream.
		_, tokenErr := nestedToolexecGoflagsToken(`/home/it's "here"/otelc`)
		require.Error(t, tokenErr)
		assert.Contains(t, tokenErr.Error(), "quoting otelc executable path for -toolexec")
	})

	t.Run("a path with an interior quote but no space survives both splits", func(t *testing.T) {
		// quoted.Split reads an interior quote literally, so this path needs no
		// quoting and must keep working rather than being rejected.
		quoted := "/opt/it's/otelc"
		token, tokenErr := nestedToolexecGoflagsToken(quoted)
		require.NoError(t, tokenErr)

		assert.Equal(t, []string{quoted, "toolexec"}, parseToolexecFromGoflags(t, token))
	})

	t.Run("returns error when executable path cannot be quoted in GOFLAGS", func(t *testing.T) {
		originalExe := executablePath
		t.Cleanup(func() { executablePath = originalExe })
		executablePath = func() (string, error) {
			return `/home/it's "here"/otelc`, nil
		}

		enableErr := EnableNestedToolexec()
		require.Error(t, enableErr)
	})
}

// splitQuoted mirrors cmd/internal/quoted.Split, which is what cmd/go uses for
// both GOFLAGS and the -toolexec value: whitespace-separated, with `'` or `"`
// grouping, and no unescaping inside a quoted run. Reimplemented here rather
// than reusing the production helpers so the tests below check the round trip
// against the real format instead of against otelc's own encoder.
func splitQuoted(t *testing.T, s string) []string {
	t.Helper()
	isSpace := func(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
	var out []string
	for len(s) > 0 {
		for len(s) > 0 && isSpace(s[0]) {
			s = s[1:]
		}
		if len(s) == 0 {
			break
		}
		if q := s[0]; q == '"' || q == '\'' {
			s = s[1:]
			end := strings.IndexByte(s, q)
			require.GreaterOrEqual(t, end, 0, "unterminated %c-quoted run in %q", q, s)
			out = append(out, s[:end])
			s = s[end+1:]
			continue
		}
		end := 0
		for end < len(s) && !isSpace(s[end]) {
			end++
		}
		out = append(out, s[:end])
		s = s[end:]
	}
	return out
}

// parseToolexecFromGoflags walks the same two split layers cmd/go does and
// returns the argv it would end up executing for -toolexec.
func parseToolexecFromGoflags(t *testing.T, goflags string) []string {
	t.Helper()
	flags := splitQuoted(t, goflags)
	require.Len(t, flags, 1, "expected a lone -toolexec flag in %q", goflags)
	value, ok := strings.CutPrefix(flags[0], "-toolexec=")
	require.True(t, ok, "flag %q is not a -toolexec entry", flags[0])
	return splitQuoted(t, value)
}

// versionMarkerPattern documents the exact tool-ID shape the go build cache
// keys on, guarding against accidental format drift.
var versionMarkerPattern = regexp.MustCompile(`otelc@[^\s/]+(/[0-9a-f]{16})?`)

func TestToolVersionLineMatchesCachePattern(t *testing.T) {
	const line = "compile version go1.26.5"
	const identity = "v1.2.1-0123abc-bin.0123456789abcdef0123456789abcdef"
	assert.Regexp(t, versionMarkerPattern, toolVersionLine(line, "", identity))
	assert.Regexp(t, versionMarkerPattern, toolVersionLine(line, "0123456789abcdef", identity))
}

func TestUpdateImportConfigStopsAddedImportCycle(t *testing.T) {
	// The outer build compiles example.com/p and resolves example.com/q, an
	// import a rule added to it. The nested build compiles example.com/d, a
	// dependency of q, and a rule adds an import of p to it. Resolving p would
	// compile p again, add q again, and never end.
	t.Setenv(util.EnvOtelcNestedResolving, "example.com/p>example.com/q")
	cfgPath := filepath.Join(t.TempDir(), "importcfg")
	require.NoError(t, os.WriteFile(cfgPath, []byte("packagefile fmt=/path/to/fmt.a\n"), 0o644))
	ip := &instrumentPhase{
		importConfigPath: cfgPath,
		compileArgs:      []string{"compile", "-p", "example.com/d"},
	}

	err := ip.updateImportConfig(t.Context(), map[string]string{"p": "example.com/p"})

	require.Error(t, err)
	assert.Contains(t, err.Error(),
		"rules add an import cycle: example.com/p adds example.com/q; example.com/d adds example.com/p")
}

func TestEnterNestedResolution(t *testing.T) {
	t.Run("extends the chain for the nested build and restores it", func(t *testing.T) {
		t.Setenv(util.EnvOtelcNestedResolving, "example.com/p>example.com/q")
		ip := &instrumentPhase{compileArgs: []string{"compile", "-p", "example.com/d"}}

		restore, err := ip.enterNestedResolution("example.com/x")
		require.NoError(t, err)
		assert.Equal(t, "example.com/p>example.com/q,example.com/d>example.com/x",
			os.Getenv(util.EnvOtelcNestedResolving))

		restore()
		assert.Equal(t, "example.com/p>example.com/q", os.Getenv(util.EnvOtelcNestedResolving))
	})

	t.Run("unsets the chain after the outermost resolution", func(t *testing.T) {
		t.Setenv(util.EnvOtelcNestedResolving, "")
		require.NoError(t, os.Unsetenv(util.EnvOtelcNestedResolving))
		ip := &instrumentPhase{compileArgs: []string{"compile", "-p", "example.com/p"}}

		restore, err := ip.enterNestedResolution("example.com/q")
		require.NoError(t, err)
		assert.Equal(t, "example.com/p>example.com/q", os.Getenv(util.EnvOtelcNestedResolving))

		restore()
		_, set := os.LookupEnv(util.EnvOtelcNestedResolving)
		assert.False(t, set)
	})

	t.Run("a package adding itself is a cycle", func(t *testing.T) {
		t.Setenv(util.EnvOtelcNestedResolving, "")
		ip := &instrumentPhase{compileArgs: []string{"compile", "-p", "example.com/p"}}

		_, err := ip.enterNestedResolution("example.com/p")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "rules add an import cycle: example.com/p adds example.com/p")
	})

	t.Run("a chain past the depth bound fails", func(t *testing.T) {
		// Each entry waits on a package no other entry compiles, so no cycle
		// closes, yet the chain grows without end.
		entries := make([]string, maxResolutionChain)
		for i := range entries {
			entries[i] = "example.com/p" + strconv.Itoa(i) + ">example.com/q" + strconv.Itoa(i)
		}
		t.Setenv(util.EnvOtelcNestedResolving, strings.Join(entries, ","))
		ip := &instrumentPhase{compileArgs: []string{"compile", "-p", "example.com/deep"}}

		_, err := ip.enterNestedResolution("example.com/added")
		require.Error(t, err)
		assert.Contains(t, err.Error(),
			"rules add imports nested deeper than "+strconv.Itoa(maxResolutionChain))
		assert.Contains(t, err.Error(), "example.com/deep adds example.com/added")
	})
}

func TestUserBuildTags(t *testing.T) {
	tests := []struct {
		name       string
		goflags    []string
		buildFlags []string
		expected   []string
	}{
		{name: "no tags", goflags: nil, buildFlags: []string{"-race"}, expected: nil},
		{name: "equals form", buildFlags: []string{"-tags=enterprise,beta"}, expected: []string{"enterprise", "beta"}},
		{name: "separate value", buildFlags: []string{"-tags", "enterprise"}, expected: []string{"enterprise"}},
		{name: "double dash", buildFlags: []string{"--tags=enterprise"}, expected: []string{"enterprise"}},
		{name: "space separated list", buildFlags: []string{"-tags", "a b"}, expected: []string{"a", "b"}},
		{name: "last flag wins", buildFlags: []string{"-tags=a", "-tags=b"}, expected: []string{"b"}},
		{name: "from GOFLAGS", goflags: []string{"-mod=mod", "-tags=enterprise"}, expected: []string{"enterprise"}},
		{
			name:       "command line overrides GOFLAGS",
			goflags:    []string{"-tags=fromenv"},
			buildFlags: []string{"-tags=fromcli"},
			expected:   []string{"fromcli"},
		},
		{name: "quoted GOFLAGS value", goflags: []string{`-tags="a,b"`}, expected: []string{"a", "b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, util.UserBuildTags(tt.goflags, tt.buildFlags))
		})
	}
}

func TestToolexecEmptyArgs(t *testing.T) {
	err := Toolexec(t.Context(), []string{}, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no tool command specified")
}

// callRuleWithImports returns a call rule whose JSON unmarshals cleanly; the
// selector must parse, so it names a real package function shape.
func callRuleWithImports(imports map[string]string) *rule.InstCallRule {
	return &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{
			Name: "call-rule", Imports: imports,
		},
		FunctionCall: "example.com/b.New",
	}
}

// writeMatchedRules stores matched.json the way setup does, so the link phase
// can read the rule-added imports back.
func writeMatchedRules(t *testing.T, sets []*rule.InstRuleSet) {
	t.Helper()
	content, err := json.Marshal(sets)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), content, 0o600))
}

// linkArgs returns a minimal link command with importcfg at cfgPath.
func linkArgs(cfgPath string) []string {
	return []string{"link", "-o", "out.test", "-buildid=test", "-importcfg", cfgPath}
}

// TestInterceptLinkRecoversRuleAddedImport covers the warm-GOCACHE shape: no
// compile ran, so no per-process tracking file exists, and the link must
// still receive the import a rule adds, recovered from matched.json.
func TestInterceptLinkRecoversRuleAddedImportFromMatchedRules(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	writeMatchedRules(t, []*rule.InstRuleSet{
		{
			PackageName: "dep",
			ModulePath:  "example.com/app/dep",
			FuncRules: map[string][]*rule.InstFuncRule{
				"dep.go": {{
					InstBaseRule: rule.InstBaseRule{
						Name:    "rule",
						Target:  rule.NewTarget("example.com/app/dep"),
						Imports: map[string]string{"extra": "fmt"},
					},
				}},
			},
		},
	})

	cfgPath := filepath.Join(workDir, "importcfg.link")
	// The link lists the rule set's target package, the shape a real link
	// importcfg always has: the target's compile is part of the binary.
	require.NoError(t, os.WriteFile(cfgPath,
		[]byte("packagefile context=/unused/context.a\npackagefile example.com/app/dep=/unused/dep.a\n"), 0o644))

	_, err := interceptLink(t.Context(), linkArgs(cfgPath))
	require.NoError(t, err)

	content, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	assert.Contains(t, string(content), "packagefile fmt=")
}

// TestInterceptLinkSkipsImportsTheLinkAlreadyHas checks that a link importcfg
// listing every rule-added import is left untouched, and that a build with no
// matched rules changes nothing.
func TestInterceptLinkLeavesCompleteImportcfgUnchanged(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	writeMatchedRules(t, []*rule.InstRuleSet{
		{
			PackageName: "dep",
			ModulePath:  "example.com/app/dep",
			FuncRules: map[string][]*rule.InstFuncRule{
				"dep.go": {{
					InstBaseRule: rule.InstBaseRule{
						Name:    "rule",
						Target:  rule.NewTarget("example.com/app/dep"),
						Imports: map[string]string{"extra": "fmt"},
					},
				}},
			},
		},
	})

	cfgPath := filepath.Join(workDir, "importcfg.link")
	original := "packagefile fmt=/unused/fmt.a\npackagefile context=/unused/context.a\npackagefile example.com/app/dep=/unused/dep.a\n"
	require.NoError(t, os.WriteFile(cfgPath, []byte(original), 0o644))

	_, err := interceptLink(t.Context(), linkArgs(cfgPath))
	require.NoError(t, err)

	content, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, original, string(content))

	// Without matched.json there is nothing to recover either.
	require.NoError(t, os.Remove(util.GetMatchedRuleFile()))
	_, err = interceptLink(t.Context(), linkArgs(cfgPath))
	require.NoError(t, err)
	content, err = os.ReadFile(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, original, string(content))
}

// TestRuleAddedImportsCollectsEveryRuleKind checks that the link-side
// candidate set covers the imports of every rule kind and of add_file rule
// sources, and skips the built-in pseudo-packages.
func TestRuleAddedImportsCollectsEveryRuleKind(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	sourceDir := filepath.Join(workDir, "hooksrc")
	require.NoError(t, os.MkdirAll(sourceDir, 0o755))
	sourceFile := filepath.Join(sourceDir, "added.go")
	require.NoError(t, os.WriteFile(sourceFile, []byte(
		"//go:build ignore\n\npackage hooks\n\nimport (\n\t\"fmt\"\n\t\"example.com/hooks\"\n)\n",
	), 0o644))

	writeMatchedRules(t, []*rule.InstRuleSet{
		{
			PackageName: "dep",
			ModulePath:  "example.com/app/dep",
			FuncRules: map[string][]*rule.InstFuncRule{
				"dep.go": {{InstBaseRule: rule.InstBaseRule{
					Name: "func-rule", Imports: map[string]string{"a": "example.com/a"},
				}}},
			},
			CallRules: map[string][]*rule.InstCallRule{
				"dep.go": {callRuleWithImports(map[string]string{"b": "example.com/b"})},
			},
			RawRules: map[string][]*rule.InstRawRule{
				"dep.go": {{InstBaseRule: rule.InstBaseRule{
					Name: "raw-rule", Imports: map[string]string{"c": "unsafe"},
				}}},
			},
			FileRules: []*rule.InstFileRule{{
				InstBaseRule: rule.InstBaseRule{Name: "file-rule"},
				File:         "added.go",
				Path:         "example.com/app/hooks",
				ResolvedPath: sourceDir,
			}},
		},
	})

	paths := parseLinkRuleImports(t.Context(), nil).candidates(&imports.ImportConfig{
		PackageFile: map[string]string{"example.com/app/dep": "/unused/dep.a"},
	})
	assert.Equal(t, map[string]struct{}{
		"example.com/a":     {},
		"example.com/b":     {},
		"unsafe":            {},
		"fmt":               {},
		"example.com/hooks": {},
	}, paths)
}

// TestResolveRuleAddedImportsSkipsUnresolvableImports checks that a candidate
// the rules declare but that cannot load does not fail the link, while a
// resolvable one still lands in the import config.
func TestResolveRuleAddedImportsSkipsUnresolvableImports(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	linkConfig := imports.ImportConfig{
		PackageFile: map[string]string{
			"context":             "/unused/context.a",
			"example.com/app/dep": "/unused/dep.a",
		},
	}
	updated, err := resolveRuleAddedImports(t.Context(), nil, &linkConfig)
	require.NoError(t, err)
	assert.False(t, updated)

	writeMatchedRules(t, []*rule.InstRuleSet{
		{
			PackageName: "dep",
			ModulePath:  "example.com/app/dep",
			FuncRules: map[string][]*rule.InstFuncRule{
				"dep.go": {{InstBaseRule: rule.InstBaseRule{
					Name: "rule",
					Imports: map[string]string{
						"std":          "fmt",
						"unresolvable": "example.invalid/nonexistent/pkg",
					},
				}}},
			},
		},
	})

	updated, err = resolveRuleAddedImports(t.Context(), nil, &linkConfig)
	require.NoError(t, err)
	assert.True(t, updated)
	assert.Contains(t, linkConfig.PackageFile, "fmt")
	assert.NotContains(t, linkConfig.PackageFile, "example.invalid/nonexistent/pkg")
}

// TestResolveRuleAddedImportsRestrictedToLinkPackages checks that rule sets
// whose target package is not part of the link contribute no candidates: a
// multi-binary build must not resolve the imports of another binary's rules.
func TestResolveRuleAddedImportsRestrictedToLinkPackages(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	writeMatchedRules(t, []*rule.InstRuleSet{
		{
			PackageName: "a",
			ModulePath:  "example.com/app/a",
			FuncRules: map[string][]*rule.InstFuncRule{
				"a.go": {{InstBaseRule: rule.InstBaseRule{
					Name: "rule-a", Imports: map[string]string{"fmt": "fmt"},
				}}},
			},
		},
		{
			PackageName: "b",
			ModulePath:  "example.com/app/b",
			FuncRules: map[string][]*rule.InstFuncRule{
				"b.go": {{InstBaseRule: rule.InstBaseRule{
					Name: "rule-b", Imports: map[string]string{"strings": "strings"},
				}}},
			},
		},
	})

	// The link lists target a but not target b, so only a's imports may be
	// recovered. Both imports resolve, so only the filter can keep b's out.
	linkConfig := imports.ImportConfig{
		PackageFile: map[string]string{
			"context":           "/unused/context.a",
			"example.com/app/a": "/unused/a.a",
		},
	}
	updated, err := resolveRuleAddedImports(t.Context(), nil, &linkConfig)
	require.NoError(t, err)
	assert.True(t, updated)
	assert.Contains(t, linkConfig.PackageFile, "fmt")
	assert.NotContains(t, linkConfig.PackageFile, "strings",
		"the link does not list example.com/app/b, so its rule imports must not be resolved")
}

// TestResolveRuleAddedImportsSkipsConstraintExcludedAddFileSource checks that
// an add_file source the active build constraints exclude contributes no
// candidates. Its import resolves on this platform, so only the constraint
// check can keep it out of the link.
func TestResolveRuleAddedImportsSkipsConstraintExcludedAddFileSource(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	sourceDir := filepath.Join(workDir, "hooksrc")
	require.NoError(t, os.MkdirAll(sourceDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sourceDir, "excluded.go"),
		[]byte("//go:build otelc_never_active\n\npackage hooks\n\nimport \"os\"\n"), 0o644))

	writeMatchedRules(t, []*rule.InstRuleSet{
		{
			PackageName: "dep",
			ModulePath:  "example.com/app/dep",
			FileRules: []*rule.InstFileRule{{
				InstBaseRule: rule.InstBaseRule{Name: "file-rule"},
				File:         "excluded.go",
				Path:         "example.com/app/hooks",
				ResolvedPath: sourceDir,
			}},
		},
	})

	linkConfig := imports.ImportConfig{
		PackageFile: map[string]string{
			"context":             "/unused/context.a",
			"example.com/app/dep": "/unused/dep.a",
		},
	}
	updated, err := resolveRuleAddedImports(t.Context(), nil, &linkConfig)
	require.NoError(t, err)
	assert.False(t, updated)
	assert.NotContains(t, linkConfig.PackageFile, "os",
		"the build constraints exclude the add_file source, so its imports must not be resolved")
}

// TestRuleAddedImportsCollectsStructLitDirectiveDeclRules covers the rule
// kinds the other candidate tests leave out: struct, literal, directive, and
// declaration rules. Every kind embeds InstBaseRule, whose imports the
// collector must read the same way it reads them for func, call, and raw
// rules.
func TestRuleAddedImportsCollectsStructLitDirectiveDeclRules(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	writeMatchedRules(t, []*rule.InstRuleSet{
		{
			PackageName: "dep",
			ModulePath:  "example.com/app/dep",
			StructRules: map[string][]*rule.InstStructRule{
				"dep.go": {{
					InstBaseRule: rule.InstBaseRule{
						Name: "struct-rule", Imports: map[string]string{"s": "example.com/s"},
					},
					Struct:   rule.NewStructSelector("Transport"),
					NewField: []*rule.InstStructField{{Name: "F", Type: "int"}},
				}},
			},
			LitRules: map[string][]*rule.InstLitRule{
				"dep.go": {{
					InstBaseRule: rule.InstBaseRule{
						Name: "lit-rule", Imports: map[string]string{"l": "example.com/l"},
					},
					StructLiteral: "net/http.Transport",
					Field:         []*rule.InstLitField{{Name: "F", Value: "true"}},
				}},
			},
			DirectiveRules: map[string][]*rule.InstDirectiveRule{
				"dep.go": {{
					InstBaseRule: rule.InstBaseRule{
						Name: "directive-rule", Imports: map[string]string{"d": "example.com/d"},
					},
					Directive: "//otelc:span",
					Template:  "otel.Span()",
				}},
			},
			DeclRules: map[string][]*rule.InstDeclRule{
				"dep.go": {{
					InstBaseRule: rule.InstBaseRule{
						Name: "decl-rule", Imports: map[string]string{"decl": "example.com/decl"},
					},
					Kind:       "var",
					Identifier: "DefaultTransport",
					Replace:    "http.DefaultTransport",
				}},
			},
		},
	})

	paths := parseLinkRuleImports(t.Context(), nil).candidates(&imports.ImportConfig{
		PackageFile: map[string]string{"example.com/app/dep": "/unused/dep.a"},
	})
	assert.Equal(t, map[string]struct{}{
		"example.com/s":    {},
		"example.com/l":    {},
		"example.com/d":    {},
		"example.com/decl": {},
	}, paths)
}

// TestResolveRuleAddedImportsSkipsBuiltinPseudoPackages checks that rules
// declaring imports of unsafe or the cgo pseudo-package C contribute no
// resolvable candidate: neither has an archive, and asking the nested build
// for one would only log a warning.
func TestResolveRuleAddedImportsSkipsBuiltinPseudoPackages(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	writeMatchedRules(t, []*rule.InstRuleSet{
		{
			PackageName: "dep",
			ModulePath:  "example.com/app/dep",
			FuncRules: map[string][]*rule.InstFuncRule{
				"dep.go": {{InstBaseRule: rule.InstBaseRule{
					Name: "rule",
					Imports: map[string]string{
						"fmt":    "fmt",
						"unsafe": "unsafe",
						"cgo":    "C",
					},
				}}},
			},
		},
	})

	linkConfig := imports.ImportConfig{
		PackageFile: map[string]string{
			"context":             "/unused/context.a",
			"example.com/app/dep": "/unused/dep.a",
		},
	}
	updated, err := resolveRuleAddedImports(t.Context(), nil, &linkConfig)
	require.NoError(t, err)
	assert.True(t, updated)
	assert.Contains(t, linkConfig.PackageFile, "fmt")
	assert.NotContains(t, linkConfig.PackageFile, "unsafe")
	assert.NotContains(t, linkConfig.PackageFile, "C")
}

// TestRuleAddedImportsIgnoresMalformedMatchedRules checks that a matched.json
// the link cannot parse yields no candidates instead of failing the link.
func TestRuleAddedImportsIgnoresMalformedMatchedRules(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), []byte("{not json"), 0o600))

	linkConfig := imports.ImportConfig{PackageFile: map[string]string{"example.com/app/dep": "/unused/dep.a"}}
	assert.Empty(t, parseLinkRuleImports(t.Context(), nil).candidates(&linkConfig))
}

// TestFileRuleImportsSkipsUnusableSources checks every add_file source the
// link cannot use: no resolved path, a missing file, a malformed build
// constraint, and a file without a valid package clause.
func TestFileRuleImportsSkipsUnusableSources(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "badconstraint.go"),
		[]byte("//go:build (\n\npackage hooks\n\nimport \"os\"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "notgo.go"),
		[]byte("this is not Go\n"), 0o644))

	bctx := build.Default
	for _, tt := range []struct {
		name string
		rule *rule.InstFileRule
	}{
		{name: "no resolved path", rule: &rule.InstFileRule{File: "hooks.go"}},
		{name: "missing file", rule: &rule.InstFileRule{File: "missing.go", ResolvedPath: dir}},
		{name: "malformed build constraint", rule: &rule.InstFileRule{File: "badconstraint.go", ResolvedPath: dir}},
		{name: "no package clause", rule: &rule.InstFileRule{File: "notgo.go", ResolvedPath: dir}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Empty(t, fileRuleImports(t.Context(), &bctx, tt.rule))
		})
	}
}

// TestResolveRuleAddedImportsKeepsListedDependencies checks that a resolved
// transitive dependency the link already lists keeps its archive: only the
// missing packages are added.
func TestResolveRuleAddedImportsKeepsListedDependencies(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	writeMatchedRules(t, []*rule.InstRuleSet{{
		PackageName: "dep",
		ModulePath:  "example.com/app/dep",
		FuncRules: map[string][]*rule.InstFuncRule{
			"dep.go": {{InstBaseRule: rule.InstBaseRule{
				Name:    "rule",
				Target:  rule.NewTarget("example.com/app/dep"),
				Imports: map[string]string{"std": "fmt"},
			}}},
		},
	}})

	linkConfig := imports.ImportConfig{PackageFile: map[string]string{
		"example.com/app/dep": "/unused/dep.a",
		"errors":              "/listed/errors.a",
	}}
	updated, err := resolveRuleAddedImports(t.Context(), nil, &linkConfig)
	require.NoError(t, err)
	assert.True(t, updated)
	assert.Contains(t, linkConfig.PackageFile, "fmt")
	assert.Equal(t, "/listed/errors.a", linkConfig.PackageFile["errors"],
		"a dependency the link already lists must keep its archive")
}

// TestResolveRuleAddedImportsFollowsChainedRuleSets covers recovery when a
// rule-added import is itself the target of a matched rule set: a rule adds
// fmt to dep, and a matched rule on fmt adds encoding/xml. The link starts
// without fmt, so the first pass cannot even see fmt's rule set; the pass
// after fmt joins the importcfg must resolve encoding/xml. encoding/xml is
// not a dependency of fmt, so only the chain, not a transitive resolution,
// can add it.
func TestResolveRuleAddedImportsFollowsChainedRuleSets(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	writeMatchedRules(t, []*rule.InstRuleSet{
		{
			PackageName: "dep",
			ModulePath:  "example.com/app/dep",
			FuncRules: map[string][]*rule.InstFuncRule{
				"dep.go": {{InstBaseRule: rule.InstBaseRule{
					Name:    "dep-rule",
					Target:  rule.NewTarget("example.com/app/dep"),
					Imports: map[string]string{"fmt": "fmt"},
				}}},
			},
		},
		{
			PackageName: "fmt",
			ModulePath:  "fmt",
			FuncRules: map[string][]*rule.InstFuncRule{
				"print.go": {{InstBaseRule: rule.InstBaseRule{
					Name:    "fmt-rule",
					Target:  rule.NewTarget("fmt"),
					Imports: map[string]string{"xml": "encoding/xml"},
				}}},
			},
		},
	})

	// The link lists only the rule target itself; every rule-added import is
	// missing and only the recovery can supply it.
	linkConfig := imports.ImportConfig{PackageFile: map[string]string{
		"example.com/app/dep": "/unused/dep.a",
	}}
	updated, err := resolveRuleAddedImports(t.Context(), nil, &linkConfig)
	require.NoError(t, err)
	assert.True(t, updated)
	assert.Contains(t, linkConfig.PackageFile, "fmt",
		"the first pass must resolve the rule-added import itself")
	assert.Contains(t, linkConfig.PackageFile, "encoding/xml",
		"the pass after fmt joins the importcfg must resolve the rule set fmt carries")
}

// chainLinkPackages returns stdlib packages for the depth-bound test below,
// ordered so that no one of them imports a later one, verified against go's
// own dependency graph: resolving any one of them never drags a later chain
// element into the importcfg, so each recovery pass adds exactly one hop.
func chainLinkPackages() []string {
	return []string{
		"cmp", "container/list", "unicode", "image/color", "unicode/utf16",
		"container/ring", "unicode/utf8", "math/bits", "image/color/palette",
		"math", "slices", "errors", "path", "strconv", "sort", "container/heap",
		"hash/maphash", "hash/adler32", "hash/crc32", "hash/crc64", "hash/fnv",
		"encoding/ascii85", "strings", "encoding/base32", "encoding/base64",
		"encoding/hex", "text/scanner", "net/url", "crypto/rc4", "crypto/md5",
		"crypto/des", "crypto/aes", "crypto/sha512", "crypto/sha256",
	}
}

// chainLinkSets returns the rule sets that chain the first hops packages
// into a d-hop chain: the set of package i declares an import of package
// i+1, so a recovery pass resolves package i+1 only after package i joined
// the importcfg, one hop per pass.
func chainLinkSets(hops int) []*rule.InstRuleSet {
	packages := chainLinkPackages()
	sets := make([]*rule.InstRuleSet, hops)
	for i := range sets {
		sets[i] = &rule.InstRuleSet{
			PackageName: "dep" + strconv.Itoa(i),
			ModulePath:  packages[i],
			FuncRules: map[string][]*rule.InstFuncRule{
				"dep.go": {{InstBaseRule: rule.InstBaseRule{
					Name:   "chain-rule",
					Target: rule.NewTarget(packages[i]),
					Imports: map[string]string{
						"next": packages[i+1],
					},
				}}},
			},
		}
	}
	return sets
}

// TestResolveRuleAddedImportsAcceptsChainsTheCompileAccepted proves the
// pass bound of the link recovery matches the compile bound exactly. The
// compile side accepts a chain of maxResolutionChain hops: enterNestedResolution
// fails only on a chain that holds more entries than that. A chain of d hops
// needs d recovery passes that each add one level, plus one final pass that
// adds nothing, so the link must run one more pass than the compile bound to
// accept every chain a compile accepted. One pass less, and a chain of
// maxResolutionChain hops, which compiled cold, fails its warm recovery.
func TestResolveRuleAddedImportsAcceptsChainsTheCompileAccepted(t *testing.T) {
	t.Run("a chain of maxResolutionChain hops recovers", func(t *testing.T) {
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		writeMatchedRules(t, chainLinkSets(maxResolutionChain))

		// The link lists only the chain's root, the first package a rule of
		// the build instrumented.
		packages := chainLinkPackages()
		linkConfig := &imports.ImportConfig{PackageFile: map[string]string{
			packages[0]: "/unused/root.a",
		}}
		updated, err := resolveRuleAddedImports(t.Context(), nil, linkConfig)
		require.NoError(t, err)
		assert.True(t, updated)
		assert.Contains(t, linkConfig.PackageFile, packages[maxResolutionChain],
			"the last hop of a chain the compile accepted must resolve for the link")
	})

	t.Run("a chain one hop deeper exhausts the passes", func(t *testing.T) {
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		writeMatchedRules(t, chainLinkSets(maxResolutionChain+1))

		packages := chainLinkPackages()
		linkConfig := &imports.ImportConfig{PackageFile: map[string]string{
			packages[0]: "/unused/root.a",
		}}
		_, err := resolveRuleAddedImports(t.Context(), nil, linkConfig)
		require.Error(t, err)
		assert.Contains(t, err.Error(),
			"rules add imports nested deeper than "+strconv.Itoa(maxResolutionChain))
	})
}

// TestLinkedBinaryName covers every name shape go gives a link's -o
// output: the bare name go derives from the main package's import path,
// the ".test" suffix of test binaries, the ".exe" suffix Windows adds, both
// suffixes together, a custom -o name, and a command that names no output.
func TestLinkedBinaryName(t *testing.T) {
	tests := []struct {
		name     string
		linkArgs []string
		want     string
	}{
		{
			name:     "bare binary name",
			linkArgs: []string{"link", "-o", "/build/out/app", "-importcfg", "cfg"},
			want:     "app",
		},
		{
			name:     "test binary suffix",
			linkArgs: []string{"link", "-o", "/build/out/app.test", "-importcfg", "cfg"},
			want:     "app",
		},
		{
			name:     "windows exe suffix",
			linkArgs: []string{"link", "-o", "/build/out/app.exe", "-importcfg", "cfg"},
			want:     "app",
		},
		{
			name:     "test binary on windows",
			linkArgs: []string{"link", "-o", "/build/out/app.test.exe", "-importcfg", "cfg"},
			want:     "app",
		},
		{
			name:     "custom output name",
			linkArgs: []string{"link", "-o", "/build/out/custom-name", "-importcfg", "cfg"},
			want:     "custom-name",
		},
		{
			name:     "no output flag",
			linkArgs: []string{"link", "-importcfg", "cfg"},
			want:     "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, linkedBinaryName(tt.linkArgs))
		})
	}
}

// TestResolveRuleAddedImportsKeepsLinkedBinarysMainSets covers a
// multi-binary build: every main package compiles with -p main, so every
// executable's rule set carries ModulePath "main" and no link importcfg can
// name the package a set instrumented. The link -o output name can: go
// names a binary after the last element of its main package's import path,
// which is also the directory the set's matched rules name. A custom -o
// name matches no set, so every main set stays and recovery never drops an
// import the link needs.
func TestResolveRuleAddedImportsKeepsLinkedBinarysMainSets(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)

	mainSet := func(name, dir string, imports map[string]string) *rule.InstRuleSet {
		set := rule.NewInstRuleSet("main")
		set.SetPackageName("main")
		set.AddFuncRule(filepath.Join(workDir, dir, "main.go"), &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    name,
				Target:  rule.NewTarget("main"),
				Imports: imports,
			},
			Func: "main",
		})
		return set
	}
	writeMatchedRules(t, []*rule.InstRuleSet{
		mainSet("rule-a", "a", map[string]string{"fmt": "fmt"}),
		mainSet("rule-b", "b", map[string]string{"strings": "strings"}),
	})

	// The link importcfg names no main package by path, the shape a warm
	// multi-binary build gives every link.
	newLinkConfig := func() *imports.ImportConfig {
		return &imports.ImportConfig{PackageFile: map[string]string{
			"runtime": "/unused/runtime.a",
		}}
	}
	linkCmd := func(binary string) []string {
		return []string{"link", "-o", filepath.Join(workDir, binary), "-buildid=test", "-importcfg", "unused"}
	}

	// fmt resolves no strings in its dependency closure, so only the kept
	// main set can add strings.
	t.Run("keeps only the linked binary's main set", func(t *testing.T) {
		linkConfig := newLinkConfig()
		updated, err := resolveRuleAddedImports(t.Context(), linkCmd("a"), linkConfig)
		require.NoError(t, err)
		assert.True(t, updated)
		assert.Contains(t, linkConfig.PackageFile, "fmt")
		assert.NotContains(t, linkConfig.PackageFile, "strings",
			"the link builds the a binary, so the b binary's main rule set must not contribute")
	})

	t.Run("custom -o name keeps every main set", func(t *testing.T) {
		linkConfig := newLinkConfig()
		updated, err := resolveRuleAddedImports(t.Context(), linkCmd("custom-name"), linkConfig)
		require.NoError(t, err)
		assert.True(t, updated)
		assert.Contains(t, linkConfig.PackageFile, "fmt")
		assert.Contains(t, linkConfig.PackageFile, "strings",
			"a custom -o name matches no main set, so no set may be dropped")
	})
}

// TestInterceptLinkFailsWhenRecoveryFails checks that an error while
// recovering rule-added imports stops the link: an unreadable recorded PGO
// profile and a nested go list that cannot run both surface as errors.
func TestInterceptLinkFailsWhenRecoveryFails(t *testing.T) {
	sets := []*rule.InstRuleSet{{
		PackageName: "dep",
		ModulePath:  "example.com/app/dep",
		FuncRules: map[string][]*rule.InstFuncRule{
			"dep.go": {{InstBaseRule: rule.InstBaseRule{
				Name:    "rule",
				Target:  rule.NewTarget("example.com/app/dep"),
				Imports: map[string]string{"std": "fmt"},
			}}},
		},
	}}
	writeLinkConfig := func(t *testing.T, workDir string) string {
		t.Helper()
		cfgPath := filepath.Join(workDir, "importcfg.link")
		require.NoError(t, os.WriteFile(cfgPath, []byte("packagefile example.com/app/dep=/unused/dep.a\n"), 0o644))
		return cfgPath
	}

	t.Run("unreadable recorded PGO profile", func(t *testing.T) {
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		writeMatchedRules(t, sets)
		// A directory where the profile record belongs makes the read fail.
		require.NoError(t, os.MkdirAll(util.GetPGOProfileFile(), 0o755))

		// pgoBuildFlagsFor reads the recorded profile only for a real link
		// tool path, so this case uses one.
		args := linkArgs(writeLinkConfig(t, workDir))
		args[0] = linkToolPath()
		_, err := interceptLink(t.Context(), args)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "PGO profile")
	})

	t.Run("nested go list cannot run", func(t *testing.T) {
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		t.Setenv(util.EnvOtelcBuildFlags, `["-otelc-not-a-go-flag"]`)
		writeMatchedRules(t, sets)

		_, err := interceptLink(t.Context(), linkArgs(writeLinkConfig(t, workDir)))
		require.Error(t, err)
	})
}

// linkToolPath returns a path that util.IsLinkCommandWithArgs accepts as the
// link tool.
func linkToolPath() string {
	name := "link"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(string(filepath.Separator)+"go", "pkg", "tool", name)
}

// countingResolver is a fake nested go list that resolves every root to a
// closure of archive files it creates under dir (the root plus deps), except
// the roots in bad, and counts the calls and the roots each call lists.
type countingResolver struct {
	dir string
	bad map[string]bool
	// transient roots fail the way a nested compile does: a ListError that
	// go list may not repeat.
	transient map[string]bool
	deps      []string
	calls     int
	roots     [][]string
}

func (c *countingResolver) resolve(
	_ context.Context, roots []string, _ ...string,
) (map[string]map[string]string, map[string]error, error) {
	c.calls++
	c.roots = append(c.roots, roots)
	closures := make(map[string]map[string]string)
	failed := make(map[string]error)
	for _, root := range roots {
		if c.bad[root] {
			failed[root] = packages.Error{
				Msg:  "no required module provides package " + root + "; to add it:\n\tgo get " + root,
				Kind: packages.ListError,
			}
			continue
		}
		if c.transient[root] {
			// go/packages reports a failed nested compile as a ListError,
			// the same kind as a missing package.
			failed[root] = packages.Error{
				Msg:  "# " + root + "\nflaky.go:3:12: undefined: x",
				Kind: packages.ListError,
			}
			continue
		}
		archive := filepath.Join(c.dir, util.EscapePackagePath(root)+".a")
		if err := os.WriteFile(archive, []byte(root), 0o644); err != nil {
			return nil, nil, err
		}
		closures[root] = map[string]string{root: archive}
		for _, dep := range c.deps {
			closures[root][dep] = filepath.Join(c.dir, util.EscapePackagePath(dep)+".a")
			if err := os.WriteFile(closures[root][dep], []byte(dep), 0o644); err != nil {
				return nil, nil, err
			}
		}
	}
	return closures, failed, nil
}

// link runs one link's recovery with the counting resolver.
func (c *countingResolver) link(t *testing.T, cfg *imports.ImportConfig) bool {
	t.Helper()
	updated, err := resolveRuleAddedImportsWith(t.Context(), nil, cfg, c.resolve)
	require.NoError(t, err)
	return updated
}

// setupLinkMemo prepares a work dir with a session, a resolution scope, and
// matched rules that add imports of the given paths to example.com/app/dep.
func setupLinkMemo(t *testing.T, adds ...string) {
	t.Helper()
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcSessionDir, filepath.Join(t.TempDir(), "session"))
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	importsMap := make(map[string]string, len(adds))
	for i, path := range adds {
		importsMap["i"+string(rune('a'+i))] = path
	}
	writeMatchedRules(t, []*rule.InstRuleSet{{
		PackageName: "dep",
		ModulePath:  "example.com/app/dep",
		FuncRules: map[string][]*rule.InstFuncRule{
			"dep.go": {{InstBaseRule: rule.InstBaseRule{Name: "rule", Imports: importsMap}}},
		},
	}})
	// Setup writes the scope after matched.json; an older scope is stale.
	require.NoError(t, os.WriteFile(util.GetResolutionScopeFile(), []byte("scope"), 0o644))
}

func freshLinkConfig() *imports.ImportConfig {
	return &imports.ImportConfig{PackageFile: map[string]string{"example.com/app/dep": "/unused/dep.a"}}
}

func TestLinkResolutionReusesMemoAcrossLinks(t *testing.T) {
	setupLinkMemo(t, "example.com/extra")
	resolver := &countingResolver{dir: t.TempDir()}

	first := freshLinkConfig()
	updated := resolver.link(t, first)
	assert.True(t, updated)
	second := freshLinkConfig()
	updated = resolver.link(t, second)
	assert.True(t, updated)

	assert.Equal(t, 1, resolver.calls, "the second link must read the memo instead of running go list")
	assert.Equal(t, first.PackageFile, second.PackageFile)
	assert.Contains(t, second.PackageFile, "example.com/extra")
}

func TestLinkResolutionReResolvesStaleMemoEntry(t *testing.T) {
	setupLinkMemo(t, "example.com/extra")
	resolver := &countingResolver{dir: t.TempDir()}

	cfg := freshLinkConfig()
	resolver.link(t, cfg)
	require.NoError(t, os.Remove(cfg.PackageFile["example.com/extra"]))

	resolver.link(t, freshLinkConfig())
	assert.Equal(t, 2, resolver.calls, "an entry whose archive is gone must be resolved again")
}

// TestLinkResolutionReResolvesIncompatibleArchive covers a memo entry
// resolved against other deps: its closure maps a package the link already
// lists to another archive, so the link must resolve it again rather than
// mix the two builds.
func TestLinkResolutionReResolvesIncompatibleArchive(t *testing.T) {
	setupLinkMemo(t, "example.com/extra")
	resolver := &countingResolver{dir: t.TempDir(), deps: []string{"example.com/shared"}}

	resolver.link(t, freshLinkConfig())
	require.Equal(t, 1, resolver.calls)

	// The link compiled example.com/shared itself, in its own $WORK.
	cfg := freshLinkConfig()
	own := filepath.Join(t.TempDir(), "b007", "_pkg_.a")
	cfg.PackageFile["example.com/shared"] = own
	resolver.link(t, cfg)
	assert.Equal(t, 2, resolver.calls, "an entry built against another archive must be resolved again")
	assert.Equal(t, own, cfg.PackageFile["example.com/shared"], "the link keeps its own archive")
}

func TestLinkResolutionListsFailedCandidateOnce(t *testing.T) {
	setupLinkMemo(t, "example.com/extra", "example.invalid/bad")
	resolver := &countingResolver{dir: t.TempDir(), bad: map[string]bool{"example.invalid/bad": true}}

	cfg := freshLinkConfig()
	resolver.link(t, cfg)
	require.Equal(t, 1, resolver.calls)
	assert.NotContains(t, cfg.PackageFile, "example.invalid/bad")

	// A later link reads the failure from the memo too.
	resolver.link(t, freshLinkConfig())
	assert.Equal(t, 1, resolver.calls)
}

// batchFailingResolver fails any load of several roots as a whole, as go list
// does when one root's module is missing from go.mod, and otherwise delegates.
// A root in whole also fails as a whole when it is loaded alone, with a
// top-level error rather than a per-root failure.
type batchFailingResolver struct {
	inner *countingResolver
	whole map[string]bool
}

func (b *batchFailingResolver) resolve(
	ctx context.Context, roots []string, flags ...string,
) (map[string]map[string]string, map[string]error, error) {
	if len(roots) > 1 {
		return nil, nil, errors.New("no packages found for " + strings.Join(roots, ", "))
	}
	if b.whole[roots[0]] {
		return nil, nil, errors.New("no packages found for " + roots[0])
	}
	return b.inner.resolve(ctx, roots, flags...)
}

// TestLinkResolutionResolvesEachCandidateWhenBatchFails covers a link whose
// batch go list fails as a whole: the resolvable candidate must still be added
// and the unresolvable one skipped, instead of failing the link.
func TestLinkResolutionResolvesEachCandidateWhenBatchFails(t *testing.T) {
	setupLinkMemo(t, "example.com/extra", "example.invalid/bad")
	resolver := &batchFailingResolver{inner: &countingResolver{
		dir: t.TempDir(),
		bad: map[string]bool{"example.invalid/bad": true},
	}}

	cfg := freshLinkConfig()
	updated, err := resolveRuleAddedImportsWith(t.Context(), nil, cfg, resolver.resolve)
	require.NoError(t, err)
	assert.True(t, updated)
	assert.Contains(t, cfg.PackageFile, "example.com/extra")
	assert.NotContains(t, cfg.PackageFile, "example.invalid/bad")
}

// TestLinkResolutionSkipsLoneFailingCandidate covers a single rule-added import
// whose load fails as a whole, as in #1788: the link must skip it, not fail.
func TestLinkResolutionSkipsLoneFailingCandidate(t *testing.T) {
	setupLinkMemo(t, "example.invalid/bad")
	resolver := &batchFailingResolver{
		inner: &countingResolver{dir: t.TempDir()},
		whole: map[string]bool{"example.invalid/bad": true},
	}

	cfg := freshLinkConfig()
	updated, err := resolveRuleAddedImportsWith(t.Context(), nil, cfg, resolver.resolve)
	require.NoError(t, err)
	assert.False(t, updated)
	assert.NotContains(t, cfg.PackageFile, "example.invalid/bad")
}

// goModTidyResolver fails any load that lists a root in tidy as a whole, with
// the error pkgload.LoadPackages returns when go list reports that go.mod needs
// updates. Other loads go to inner.
type goModTidyResolver struct {
	inner *countingResolver
	tidy  map[string]bool
	calls int
}

func (g *goModTidyResolver) resolve(
	ctx context.Context, roots []string, flags ...string,
) (map[string]map[string]string, map[string]error, error) {
	g.calls++
	for _, root := range roots {
		if g.tidy[root] {
			listErr := errors.New("go: updates to go.mod needed; to update it:\n\tgo mod tidy")
			return nil, nil, ex.Wrapf(listErr, "loading packages %v", roots)
		}
	}
	return g.inner.resolve(ctx, roots, flags...)
}

// TestLinkResolutionSkipsGoModUpdateFailure covers a load that fails as a
// whole because go.mod needs updates for one root. The other roots must still
// resolve, the failing root must be skipped without failing the link, and its
// failure must be memoized as deterministic so a later link lists nothing.
func TestLinkResolutionSkipsGoModUpdateFailure(t *testing.T) {
	tests := []struct {
		name     string
		adds     []string
		resolved []string
		updated  bool
	}{
		{
			name:     "with resolvable roots",
			adds:     []string{"example.com/extra", "example.com/other", "example.invalid/tidy"},
			resolved: []string{"example.com/extra", "example.com/other"},
			updated:  true,
		},
		{
			name: "lone root",
			adds: []string{"example.invalid/tidy"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupLinkMemo(t, tt.adds...)
			resolver := &goModTidyResolver{
				inner: &countingResolver{dir: t.TempDir()},
				tidy:  map[string]bool{"example.invalid/tidy": true},
			}

			cfg := freshLinkConfig()
			updated, err := resolveRuleAddedImportsWith(t.Context(), nil, cfg, resolver.resolve)
			require.NoError(t, err)
			assert.Equal(t, tt.updated, updated)
			for _, path := range tt.resolved {
				assert.Contains(t, cfg.PackageFile, path)
			}
			assert.NotContains(t, cfg.PackageFile, "example.invalid/tidy")

			calls := resolver.calls
			second := freshLinkConfig()
			updated, err = resolveRuleAddedImportsWith(t.Context(), nil, second, resolver.resolve)
			require.NoError(t, err)
			assert.Equal(t, tt.updated, updated)
			assert.Equal(t, calls, resolver.calls,
				"the go.mod failure must be memoized, so a later link runs no go list")
			assert.NotContains(t, second.PackageFile, "example.invalid/tidy")
		})
	}
}

// TestLinkResolutionSplitsFailedBatch covers a batch of many roots that fails
// as a whole because of one root. The roots are split in halves until the
// failing root is alone, so the link lists far fewer batches than one per
// root, and every other root still resolves.
func TestLinkResolutionSplitsFailedBatch(t *testing.T) {
	adds := make([]string, 0, 16)
	for i := range 15 {
		adds = append(adds, "example.com/extra"+strconv.Itoa(i))
	}
	adds = append(adds, "example.invalid/tidy")
	setupLinkMemo(t, adds...)
	resolver := &goModTidyResolver{
		inner: &countingResolver{dir: t.TempDir()},
		tidy:  map[string]bool{"example.invalid/tidy": true},
	}

	cfg := freshLinkConfig()
	updated, err := resolveRuleAddedImportsWith(t.Context(), nil, cfg, resolver.resolve)
	require.NoError(t, err)
	assert.True(t, updated)
	for _, path := range adds[:15] {
		assert.Contains(t, cfg.PackageFile, path)
	}
	assert.NotContains(t, cfg.PackageFile, "example.invalid/tidy")
	// One batch, then two halves at each of the four levels down to the
	// failing root: 1 + 2*4, against 1 + 16 when each root loads alone.
	assert.Equal(t, 9, resolver.calls)
}

// TestLinkResolutionReturnsContextErrorAfterLastSplitLoad covers the context
// ending during the last load of a split batch while that load succeeds. The
// link must fail with the context error instead of storing the results.
func TestLinkResolutionReturnsContextErrorAfterLastSplitLoad(t *testing.T) {
	setupLinkMemo(t, "example.com/extra", "example.com/other")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	inner := &countingResolver{dir: t.TempDir()}
	calls := 0
	resolver := func(
		ctx context.Context, roots []string, flags ...string,
	) (map[string]map[string]string, map[string]error, error) {
		calls++
		if len(roots) > 1 {
			return nil, nil, errors.New("no packages found for " + strings.Join(roots, ", "))
		}
		if calls == 3 {
			cancel()
		}
		return inner.resolve(ctx, roots, flags...)
	}

	_, err := resolveRuleAddedImportsWith(ctx, nil, freshLinkConfig(), resolver)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 3, calls)
}

// TestLinkResolutionFailsOnNonLoadErrorFromSplitBatch covers a split batch
// whose half fails for a reason other than a candidate load failure. That
// error must fail the link at once, without splitting the half further.
func TestLinkResolutionFailsOnNonLoadErrorFromSplitBatch(t *testing.T) {
	setupLinkMemo(t, "example.com/a", "example.com/b", "example.com/c", "example.com/d")
	boom := errors.New("go list: unexpected failure")
	inner := &countingResolver{dir: t.TempDir()}
	calls := 0
	resolver := func(
		ctx context.Context, roots []string, flags ...string,
	) (map[string]map[string]string, map[string]error, error) {
		calls++
		switch calls {
		case 1:
			return nil, nil, errors.New("no packages found for " + strings.Join(roots, ", "))
		case 2:
			return nil, nil, boom
		}
		return inner.resolve(ctx, roots, flags...)
	}

	_, err := resolveRuleAddedImportsWith(t.Context(), nil, freshLinkConfig(), resolver)
	require.ErrorIs(t, err, boom)
	assert.Equal(t, 2, calls, "no load may follow the unexpected error")
}

func TestLinkResolutionReturnsContextErrorForLoneCandidate(t *testing.T) {
	setupLinkMemo(t, "example.invalid/bad")
	resolver := func(context.Context, []string, ...string) (map[string]map[string]string, map[string]error, error) {
		return nil, nil, context.Canceled
	}

	_, err := resolveRuleAddedImportsWith(t.Context(), nil, freshLinkConfig(), resolver)
	require.ErrorIs(t, err, context.Canceled)
}

// TestLinkResolutionFailsOnNonLoadErrorFromEachCandidate covers a batch that
// fails as a whole, followed by a lone load that fails for a reason other than
// a candidate load failure. That error must fail the link.
func TestLinkResolutionFailsOnNonLoadErrorFromEachCandidate(t *testing.T) {
	setupLinkMemo(t, "example.com/extra", "example.invalid/bad")
	boom := errors.New("go list: unexpected failure")
	resolver := func(_ context.Context, roots []string, _ ...string) (map[string]map[string]string, map[string]error, error) {
		if len(roots) > 1 {
			return nil, nil, errors.New("no packages found for " + strings.Join(roots, ", "))
		}
		return nil, nil, boom
	}

	_, err := resolveRuleAddedImportsWith(t.Context(), nil, freshLinkConfig(), resolver)
	require.ErrorIs(t, err, boom)
}

// TestLinkResolutionReturnsContextErrorDuringEachCandidateLoad covers the
// context ending while a lone candidate is loaded after a failed batch.
func TestLinkResolutionReturnsContextErrorDuringEachCandidateLoad(t *testing.T) {
	setupLinkMemo(t, "example.com/extra", "example.invalid/bad")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	resolver := func(_ context.Context, roots []string, _ ...string) (map[string]map[string]string, map[string]error, error) {
		if len(roots) > 1 {
			return nil, nil, errors.New("no packages found for " + strings.Join(roots, ", "))
		}
		cancel()
		return nil, nil, errors.New("no packages found for " + roots[0])
	}

	_, err := resolveRuleAddedImportsWith(ctx, nil, freshLinkConfig(), resolver)
	require.ErrorIs(t, err, context.Canceled)
}

// TestLinkResolutionSkipsLoneFailureAfterMemoizedSuccess covers a later link
// whose only miss is a candidate that fails as a whole. The earlier link's
// successes come from the memo, so the lone failing root is loaded alone and
// must be skipped rather than fail the link. Its failure is not memoized, so
// the later link loads it again.
func TestLinkResolutionSkipsLoneFailureAfterMemoizedSuccess(t *testing.T) {
	setupLinkMemo(t, "example.com/extra", "example.invalid/bad")
	resolver := &batchFailingResolver{
		inner: &countingResolver{dir: t.TempDir()},
		whole: map[string]bool{"example.invalid/bad": true},
	}

	first := freshLinkConfig()
	updated, err := resolveRuleAddedImportsWith(t.Context(), nil, first, resolver.resolve)
	require.NoError(t, err)
	require.True(t, updated)
	require.Contains(t, first.PackageFile, "example.com/extra")

	second := freshLinkConfig()
	updated, err = resolveRuleAddedImportsWith(t.Context(), nil, second, resolver.resolve)
	require.NoError(t, err)
	assert.True(t, updated)
	assert.Equal(t, first.PackageFile["example.com/extra"], second.PackageFile["example.com/extra"],
		"the second link must take the memoized closure")
	assert.NotContains(t, second.PackageFile, "example.invalid/bad")
}

func TestLinkResolutionSkipsGoListWhenNothingIsMissing(t *testing.T) {
	setupLinkMemo(t, "example.com/extra")
	resolver := &countingResolver{dir: t.TempDir()}

	cfg := freshLinkConfig()
	cfg.PackageFile["example.com/extra"] = "/unused/extra.a"
	updated := resolver.link(t, cfg)
	assert.False(t, updated)
	assert.Zero(t, resolver.calls)
}

func TestLinkResolutionWithoutSessionResolvesEveryLink(t *testing.T) {
	setupLinkMemo(t, "example.com/extra")
	t.Setenv(util.EnvOtelcSessionDir, util.SessionOff)
	resolver := &countingResolver{dir: t.TempDir()}

	for range 2 {
		resolver.link(t, freshLinkConfig())
	}
	assert.Equal(t, 2, resolver.calls)
}

func TestCompileResolutionReusesMemo(t *testing.T) {
	setupLinkMemo(t)
	archiveDir := t.TempDir()
	calls := 0
	resolve := func(_ context.Context, importPath string, _ ...string) (map[string]string, error) {
		calls++
		archive := filepath.Join(archiveDir, "extra.a")
		if err := os.WriteFile(archive, []byte(importPath), 0o644); err != nil {
			return nil, err
		}
		return map[string]string{importPath: archive}, nil
	}

	compile := func() string {
		cfgPath := filepath.Join(t.TempDir(), "importcfg")
		require.NoError(t, os.WriteFile(cfgPath, []byte("packagefile context=/unused/context.a\n"), 0o644))
		ip := &instrumentPhase{
			logger:             slog.Default(),
			importConfigPath:   cfgPath,
			importConfig:       imports.ImportConfig{PackageFile: map[string]string{"context": "/unused/context.a"}},
			resolveAddedImport: resolve,
		}
		require.NoError(t, ip.updateImportConfig(t.Context(), map[string]string{"extra": "example.com/extra"}))
		content, err := os.ReadFile(cfgPath)
		require.NoError(t, err)
		return string(content)
	}

	first := compile()
	second := compile()
	assert.Equal(t, 1, calls, "the second compile must read the memo instead of running go list")
	assert.Equal(t, first, second)
	assert.Contains(t, second, "packagefile example.com/extra=")
}

// TestLinkResolutionReadsResultOfLinkItWaitedFor covers the single-flight
// lock: a link that misses while another holds the lock must read what that
// holder stored instead of running go list itself.
func TestLinkResolutionReadsResultOfLinkItWaitedFor(t *testing.T) {
	setupLinkMemo(t, "example.com/extra")
	resolver := &countingResolver{dir: t.TempDir()}
	memo := session.Open(nil)
	require.NotNil(t, memo)

	release, err := memo.Lock(t.Context())
	require.NoError(t, err)
	done := make(chan *imports.ImportConfig)
	go func() {
		cfg := freshLinkConfig()
		_, linkErr := resolveRuleAddedImportsWith(t.Context(), nil, cfg, resolver.resolve)
		assert.NoError(t, linkErr)
		done <- cfg
	}()
	// The holder resolves the import and stores it before releasing.
	time.Sleep(200 * time.Millisecond)
	archive := filepath.Join(t.TempDir(), "extra.a")
	require.NoError(t, os.WriteFile(archive, []byte("extra"), 0o644))
	memo.Store("example.com/extra", map[string]string{"example.com/extra": archive}, nil)
	release()

	cfg := <-done
	assert.Zero(t, resolver.calls, "the waiting link must reuse the holder's result")
	assert.Equal(t, archive, cfg.PackageFile["example.com/extra"])
}

func TestLinkResolutionFailsWhenMemoLockFails(t *testing.T) {
	setupLinkMemo(t, "example.com/extra")
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o644))
	t.Setenv(util.EnvOtelcSessionDir, blocker)
	resolver := &countingResolver{dir: t.TempDir()}

	_, err := resolveRuleAddedImportsWith(t.Context(), nil, freshLinkConfig(), resolver.resolve)
	require.Error(t, err)
	assert.Zero(t, resolver.calls)
}

func TestRuleAddedResolutionLogsStats(t *testing.T) {
	setupLinkMemo(t, "example.com/extra")
	t.Setenv(util.EnvOtelcStats, "1")
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	resolver := &countingResolver{dir: t.TempDir()}

	_, err := resolveRuleAddedImportsWith(util.ContextWithLogger(t.Context(), logger), nil,
		freshLinkConfig(), resolver.resolve)
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "resolve_phase=link candidates=1 memo_hits=0 go_list_calls=1 failed=0")

	buf.Reset()
	cfgPath := filepath.Join(t.TempDir(), "importcfg")
	require.NoError(t, os.WriteFile(cfgPath, []byte("packagefile context=/unused/context.a\n"), 0o644))
	ip := &instrumentPhase{
		logger:           logger,
		importConfigPath: cfgPath,
		importConfig:     imports.ImportConfig{PackageFile: map[string]string{"context": "/unused/context.a"}},
		resolveAddedImport: func(_ context.Context, importPath string, _ ...string) (map[string]string, error) {
			return map[string]string{importPath: resolverArchive(t, resolver.dir, importPath)}, nil
		},
	}
	// The link stored example.com/extra, so the compile reads it from the memo.
	require.NoError(t, ip.updateImportConfig(t.Context(), map[string]string{"extra": "example.com/extra"}))
	assert.Contains(t, buf.String(), "resolve_phase=compile candidates=1 memo_hits=1 go_list_calls=0")
}

func resolverArchive(t *testing.T, dir, importPath string) string {
	t.Helper()
	p := filepath.Join(dir, util.EscapePackagePath(importPath)+".a")
	require.NoError(t, os.WriteFile(p, []byte(importPath), 0o644))
	return p
}

// TestLinkResolutionRetriesTransientFailures pins the failure policy: only a
// failure go list reports the same way for the whole session (a listing
// error) is stored in the memo. Any other failure is skipped for the rest of
// its own link but resolved again by the next one.
func TestLinkResolutionRetriesTransientFailures(t *testing.T) {
	setupLinkMemo(t, "example.com/extra", "example.com/flaky")
	resolver := &countingResolver{dir: t.TempDir(), transient: map[string]bool{"example.com/flaky": true}}

	cfg := freshLinkConfig()
	resolver.link(t, cfg)
	require.Equal(t, 1, resolver.calls)
	assert.NotContains(t, cfg.PackageFile, "example.com/flaky")

	resolver.transient = nil
	cfg = freshLinkConfig()
	resolver.link(t, cfg)
	assert.Equal(t, 2, resolver.calls, "a transient failure must be resolved again")
	assert.Equal(t, []string{"example.com/flaky"}, resolver.roots[1],
		"only the root that failed transiently is listed again")
	assert.Contains(t, cfg.PackageFile, "example.com/flaky")
}

// TestCompileResolutionReResolvesStoredFailure covers the claim that lets a
// compile skip the import-cycle check on a memo hit: only a successful
// resolution counts as a hit. A stored failure is not one, so the compile
// resolves the import again, with the cycle check in place.
func TestCompileResolutionReResolvesStoredFailure(t *testing.T) {
	setupLinkMemo(t)
	session.Open(nil).Store("example.com/extra", nil, errors.New("cannot find package"))
	archiveDir := t.TempDir()
	calls := 0
	compile := func(t *testing.T) error {
		t.Helper()
		cfgPath := filepath.Join(t.TempDir(), "importcfg")
		require.NoError(t, os.WriteFile(cfgPath, []byte("packagefile context=/unused/context.a\n"), 0o644))
		ip := &instrumentPhase{
			logger:           slog.Default(),
			importConfigPath: cfgPath,
			importConfig:     imports.ImportConfig{PackageFile: map[string]string{"context": "/unused/context.a"}},
			compileArgs:      []string{"compile", "-p", "example.com/app/dep"},
			resolveAddedImport: func(_ context.Context, importPath string, _ ...string) (map[string]string, error) {
				calls++
				return map[string]string{importPath: resolverArchive(t, archiveDir, importPath)}, nil
			},
		}
		return ip.updateImportConfig(t.Context(), map[string]string{"extra": "example.com/extra"})
	}

	// A chain in which example.com/extra already waits makes the import a
	// cycle: the stored failure must not let the compile skip that check.
	t.Setenv(util.EnvOtelcNestedResolving, "example.com/extra>example.com/app/dep")
	err := compile(t)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "import cycle")
	assert.Zero(t, calls)

	t.Setenv(util.EnvOtelcNestedResolving, "")
	require.NoError(t, compile(t))
	assert.Equal(t, 1, calls, "a stored failure must be resolved again, not reused")
}

// TestDeterministicLoadFailureOnRealGoList runs the real go list behind the
// link's resolution: a package that does not exist is stored, a package
// whose compile fails is not.
func TestDeterministicLoadFailureOnRealGoList(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/p\n\ngo 1.25\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "broken"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "broken", "b.go"),
		[]byte("package broken\n\nfunc f() { x }\n"), 0o644))

	_, failed, err := pkgload.ResolveExportClosures(t.Context(),
		[]string{"example.com/p/broken", "example.com/p/missing"}, "-C", dir)
	require.NoError(t, err)
	require.Contains(t, failed, "example.com/p/broken")
	require.Contains(t, failed, "example.com/p/missing")
	assert.False(t, pkgload.IsDeterministicLoadFailure(failed["example.com/p/broken"]),
		"a compile failure must be retried: %v", failed["example.com/p/broken"])
	assert.True(t, pkgload.IsDeterministicLoadFailure(failed["example.com/p/missing"]),
		"a missing package must be stored: %v", failed["example.com/p/missing"])
}

func TestWrapCompileImportError(t *testing.T) {
	vendorErr := wrapCompileImportError(
		errors.New("import lookup disabled by -mod=vendor"),
		"go.opentelemetry.io/otelc/pkg/hook",
	)
	require.ErrorContains(t, vendorErr, "otelc pin")
	require.ErrorContains(t, vendorErr, "go mod vendor")

	otherErr := wrapCompileImportError(errors.New("network timeout"), "example.com/pkg")
	require.ErrorContains(t, otherErr, `resolving "example.com/pkg"`)
	assert.NotContains(t, otherErr.Error(), "go mod vendor")
}

func TestReadTrustedRulesDigestRejectsMalformedLegacyDigest(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcInvocationDir, "")
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	for _, digest := range []string{"abc", "0123456789abcdef0", "0123456789ABCDEF", "0123456789abcdeg", "0123456789abcde\x00"} {
		t.Run(fmt.Sprintf("%q", digest), func(t *testing.T) {
			require.NoError(t, os.WriteFile(util.GetRulesDigestFile(), []byte(digest), 0o644))
			assert.Empty(t, readTrustedRulesDigest(func() (string, error) {
				t.Fatal("legacy digest must not read matched.json")
				return "", nil
			}))
		})
	}
}

func TestRulesDigestCanonicalBuildTags(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcInvocationDir, "")
	t.Setenv("GOFLAGS", "")
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), []byte("[]"), 0o644))
	for _, trusted := range []bool{false, true} {
		if trusted {
			require.NoError(t, os.WriteFile(util.GetRulesDigestFile(), []byte("0123456789abcdef"), 0o644))
		}
		t.Setenv(util.EnvOtelcBuildFlags, "-tags=a,b")
		want := RulesDigest()
		for _, flags := range []string{"-tags=b,a", "-tags=a,a,b"} {
			t.Setenv(util.EnvOtelcBuildFlags, flags)
			assert.Equal(t, want, RulesDigest())
		}
	}
}

func TestResolveRuleAddedImportsBuildServerFallbackAndHits(t *testing.T) {
	for _, mode := range []string{"missing archive", "closed server", "cache hit"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			t.Setenv(util.EnvOtelcBuildServerDir, "")
			t.Setenv(util.EnvOtelcBuildFlags, "")
			t.Setenv(util.EnvOtelcStats, "1")
			t.Setenv("GOFLAGS", "")
			rset := rule.NewInstRuleSet("example.com/app")
			rset.AddFuncRule(
				filepath.Join(t.TempDir(), "app.go"),
				&rule.InstFuncRule{InstBaseRule: rule.InstBaseRule{Imports: map[string]string{"f": "fmt"}}},
			)
			writeMatchedRules(t, []*rule.InstRuleSet{rset})
			archive := filepath.Join(t.TempDir(), "missing.a")
			if mode == "cache hit" {
				archive = writeFakeArchive(t, t.TempDir(), "fmt")
			}
			srv, err := buildserver.Start(t.Context(), buildserver.Config{
				ResolveSingle: func(_ context.Context, imp string, _ []string, _ ...string) (map[string]string, error) {
					return map[string]string{imp: archive}, nil
				},
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = srv.Close(context.Background()) })
			t.Setenv(util.EnvOtelcBuildServer, srv.Addr())
			t.Setenv(util.EnvOtelcBuildServerAuth, srv.Token())
			if mode == "closed server" {
				require.NoError(t, srv.Close(t.Context()))
			}
			if mode == "cache hit" {
				client := buildserver.ClientFromEnv()
				require.NotNil(t, client)
				_, err = client.ResolveExports(t.Context(), buildserver.ResolveExportRequest{Imports: []string{"fmt"}})
				require.NoError(t, err)
			}
			var logs bytes.Buffer
			ctx := util.ContextWithLogger(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)))
			cfg := imports.ImportConfig{PackageFile: map[string]string{"example.com/app": "/unused/app.a"}}
			updated, err := resolveRuleAddedImports(ctx, nil, &cfg)
			require.NoError(t, err)
			assert.True(t, updated)
			assert.FileExists(t, cfg.PackageFile["fmt"])
			if mode == "cache hit" {
				assert.Contains(t, logs.String(), "memo_hits=1 go_list_calls=0")
				assert.Equal(t, archive, cfg.PackageFile["fmt"])
			} else {
				assert.NotEqual(t, archive, cfg.PackageFile["fmt"])
				calls := "1"
				if mode == "missing archive" {
					calls = "2"
				}
				assert.Contains(t, logs.String(), "memo_hits=0 go_list_calls="+calls)
			}
		})
	}
}

func TestValidateResolutionChainServerDepthLimit(t *testing.T) {
	srv, err := buildserver.Start(t.Context(), buildserver.Config{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close(context.Background()) })
	t.Setenv(util.EnvOtelcBuildServer, srv.Addr())
	t.Setenv(util.EnvOtelcBuildServerAuth, srv.Token())
	chain := make([]resolution, maxResolutionChain)
	for i := range chain {
		chain[i] = resolution{pkg: fmt.Sprintf("example.com/p%d", i), added: fmt.Sprintf("example.com/p%d", i+1)}
	}
	t.Setenv(util.EnvOtelcNestedResolving, encodeResolutionChain(chain))
	ip := &instrumentPhase{compileArgs: []string{"compile", "-p", "example.com/current"}}
	var hits, calls int
	_, err = ip.resolveImportsViaServer(t.Context(), []string{"example.com/next"}, false, &hits, &calls)
	require.ErrorContains(t, err, "nested deeper than 32")
	assert.Contains(t, err.Error(), "example.com/current adds example.com/next")
	assert.Zero(t, calls)
	assert.Zero(t, hits)
}

func TestValidateResolutionChainChecksEveryAddedImport(t *testing.T) {
	t.Setenv(util.EnvOtelcNestedResolving, "example.com/cycle>example.com/current")
	ip := &instrumentPhase{compileArgs: []string{"compile", "-p", "example.com/current"}}
	for _, added := range [][]string{{"example.com/cycle", "example.com/ok"}, {"example.com/ok", "example.com/cycle"}} {
		_, err := ip.validateResolutionChain(added)
		require.ErrorContains(t, err, "import cycle")
		assert.Contains(t, err.Error(), "example.com/current adds example.com/cycle")
		assert.NotContains(t, err.Error(), "example.com/current adds example.com/ok")
	}
}

type coverCommand struct {
	args     []string
	srcDir   string
	objDir   string
	listPath string
	outputs  []string
}

func newCoverCommand(t *testing.T, tool string, files ...string) coverCommand {
	t.Helper()
	srcDir := t.TempDir()
	objDir := t.TempDir()
	cmd := coverCommand{
		srcDir:   srcDir,
		objDir:   objDir,
		listPath: filepath.Join(objDir, "coveroutfiles.txt"),
		outputs:  []string{filepath.Join(objDir, "covervars.go")},
	}
	pkgcfg := filepath.Join(objDir, "pkgcfg.txt")
	cfg := `{"OutConfig":"` + filepath.ToSlash(filepath.Join(objDir, "coveragecfg")) +
		`","PkgPath":"example.com/lib","PkgName":"lib","Granularity":"perblock","ModulePath":"example.com"}`
	require.NoError(t, os.WriteFile(pkgcfg, []byte(cfg+"\n"), 0o600))
	cmd.args = []string{
		tool, "-pkgcfg", pkgcfg, "-mode", "set", "-var", "goCover_0123456789ab_",
		"-outfilelist", cmd.listPath,
	}
	for _, name := range files {
		src := filepath.Join(srcDir, name)
		require.NoError(t, os.WriteFile(src, []byte("package lib\n\nfunc init() { _ = len(\""+name+"\") }\n"), 0o600))
		cmd.args = append(cmd.args, src)
		cmd.outputs = append(cmd.outputs, filepath.Join(objDir, strings.TrimSuffix(name, ".go")+".cover.go"))
	}
	require.NoError(t, os.WriteFile(cmd.listPath, []byte(strings.Join(cmd.outputs, "\n")+"\n"), 0o600))
	return cmd
}

func TestInterceptToolCommandCoverSkipsRuntimeFile(t *testing.T) {
	ctx := util.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))
	cmd := newCoverCommand(t, goToolPath(t, "cover"), "lib.go", util.OtelcRuntimeFile)
	originalList, err := os.ReadFile(cmd.listPath)
	require.NoError(t, err)
	runtimeSrc := filepath.Join(cmd.srcDir, util.OtelcRuntimeFile)
	runtimeOut := filepath.Join(cmd.objDir, "otelc.runtime.cover.go")

	got, err := interceptToolCommand(ctx, slices.Clone(cmd.args))
	require.NoError(t, err)

	newList := util.FindFlagValue(got, "-outfilelist")
	assert.NotEqual(t, cmd.listPath, newList)
	want := slices.Clone(cmd.args[:len(cmd.args)-1])
	want[slices.Index(want, "-outfilelist")+1] = newList
	assert.Equal(t, want, got)

	listData, err := os.ReadFile(newList)
	require.NoError(t, err)
	assert.Equal(t, cmd.outputs[0]+"\n"+cmd.outputs[1]+"\n", string(listData))
	listAfter, err := os.ReadFile(cmd.listPath)
	require.NoError(t, err)
	assert.Equal(t, originalList, listAfter)

	src, err := os.ReadFile(runtimeSrc)
	require.NoError(t, err)
	passThrough, err := os.ReadFile(runtimeOut)
	require.NoError(t, err)
	assert.Equal(t, "//line "+runtimeSrc+":1:1\n"+string(src), string(passThrough))

	out, err := exec.CommandContext(t.Context(), got[0], got[1:]...).CombinedOutput()
	require.NoError(t, err, string(out))
	for _, path := range cmd.outputs[:2] {
		assert.FileExists(t, path)
	}
	libOut, err := os.ReadFile(cmd.outputs[1])
	require.NoError(t, err)
	assert.Contains(t, string(libOut), "goCover_0123456789ab_")
	passThroughAfter, err := os.ReadFile(runtimeOut)
	require.NoError(t, err)
	assert.Equal(t, passThrough, passThroughAfter)
	assert.NotContains(t, string(passThroughAfter), "goCover_")
}

func TestInterceptToolCommandCoverLeavesOtherCommandsUnchanged(t *testing.T) {
	tool := filepath.Join("pkg", "tool", "cover")
	tests := []struct {
		name    string
		files   []string
		modify  func(t *testing.T, cmd *coverCommand)
		wantLog string
	}{
		{name: "no runtime file", files: []string{"lib.go", "util.go"}},
		{
			name:  "version query",
			files: []string{"lib.go"},
			modify: func(_ *testing.T, cmd *coverCommand) {
				cmd.args = []string{cmd.args[0], "-V=full"}
			},
		},
		{
			name:  "testmain mode",
			files: []string{"_testmain.go"},
			modify: func(_ *testing.T, cmd *coverCommand) {
				cmd.args[slices.Index(cmd.args, "-mode")+1] = "testmain"
			},
		},
		{
			name:    "runtime file is the only input",
			files:   []string{util.OtelcRuntimeFile},
			wantLog: "otelc runtime file is the only cover input",
		},
		{
			name:  "unknown flag",
			files: []string{"lib.go", util.OtelcRuntimeFile},
			modify: func(_ *testing.T, cmd *coverCommand) {
				cmd.args = slices.Insert(cmd.args, 1, "-unknown", "x")
			},
			wantLog: "unexpected cover flag",
		},
		{
			name:  "output flag instead of list",
			files: []string{"lib.go", util.OtelcRuntimeFile},
			modify: func(_ *testing.T, cmd *coverCommand) {
				i := slices.Index(cmd.args, "-outfilelist")
				cmd.args[i] = "-o"
			},
			wantLog: "unexpected cover flag",
		},
		{
			name:  "missing output list flag",
			files: []string{"lib.go", util.OtelcRuntimeFile},
			modify: func(_ *testing.T, cmd *coverCommand) {
				i := slices.Index(cmd.args, "-outfilelist")
				cmd.args = slices.Delete(cmd.args, i, i+2)
			},
			wantLog: "cover command has no -outfilelist flag",
		},
		{
			name:  "flag without value",
			files: []string{"lib.go", util.OtelcRuntimeFile},
			modify: func(_ *testing.T, cmd *coverCommand) {
				cmd.args = []string{cmd.args[0], "-pkgcfg", filepath.Join(cmd.srcDir, util.OtelcRuntimeFile), "-mode"}
			},
			wantLog: "has no value",
		},
		{
			name:  "output list length mismatch",
			files: []string{"lib.go", util.OtelcRuntimeFile},
			modify: func(t *testing.T, cmd *coverCommand) {
				require.NoError(t, os.WriteFile(cmd.listPath, []byte(strings.Join(cmd.outputs[:2], "\n")+"\n"), 0o600))
			},
			wantLog: "cover output list has 2 entries for 2 inputs",
		},
		{
			name:  "unexpected output name",
			files: []string{"lib.go", util.OtelcRuntimeFile},
			modify: func(t *testing.T, cmd *coverCommand) {
				outputs := slices.Clone(cmd.outputs)
				outputs[2] = filepath.Join(cmd.objDir, "other.cover.go")
				require.NoError(t, os.WriteFile(cmd.listPath, []byte(strings.Join(outputs, "\n")+"\n"), 0o600))
			},
			wantLog: "unexpected cover output",
		},
		{
			name:  "unreadable output list",
			files: []string{"lib.go", util.OtelcRuntimeFile},
			modify: func(t *testing.T, cmd *coverCommand) {
				require.NoError(t, os.Remove(cmd.listPath))
			},
			wantLog: "reading cover output list",
		},
		{
			name:  "unreadable runtime file",
			files: []string{"lib.go", util.OtelcRuntimeFile},
			modify: func(t *testing.T, cmd *coverCommand) {
				require.NoError(t, os.Remove(filepath.Join(cmd.srcDir, util.OtelcRuntimeFile)))
			},
			wantLog: "otelc.runtime.go: open ",
		},
		{
			name:  "unwritable output",
			files: []string{"lib.go", util.OtelcRuntimeFile},
			modify: func(t *testing.T, cmd *coverCommand) {
				outputs := slices.Clone(cmd.outputs)
				outputs[2] = filepath.Join(cmd.objDir, "missing", "otelc.runtime.cover.go")
				require.NoError(t, os.WriteFile(cmd.listPath, []byte(strings.Join(outputs, "\n")+"\n"), 0o600))
			},
			wantLog: "otelc.runtime.cover.go: open ",
		},
		{
			name:  "unwritable output list",
			files: []string{"lib.go", util.OtelcRuntimeFile},
			modify: func(t *testing.T, cmd *coverCommand) {
				require.NoError(t, os.Mkdir(filepath.Join(cmd.objDir, "otelc.coveroutfiles.txt"), 0o700))
			},
			wantLog: "writing cover output list",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			ctx := util.ContextWithLogger(t.Context(), logger)
			cmd := newCoverCommand(t, tool, tt.files...)
			if tt.modify != nil {
				tt.modify(t, &cmd)
			}
			args := slices.Clone(cmd.args)

			got, err := interceptToolCommand(ctx, args)

			require.NoError(t, err)
			assert.Equal(t, cmd.args, got)
			assert.NoFileExists(t, filepath.Join(cmd.objDir, "otelc.coveroutfiles.txt"))
			if tt.wantLog == "" {
				assert.NotContains(t, logs.String(), "running cover unchanged")
				return
			}
			assert.Contains(t, logs.String(), "running cover unchanged")
			assert.Contains(t, logs.String(), tt.wantLog)
		})
	}
}

func TestGeneratedVetSourcePath(t *testing.T) {
	tests := []struct {
		path      string
		generated bool
		vetPath   string
	}{
		{path: "/w/b001/source.cgo1.go", generated: true, vetPath: "/w/b001/source.otelc.vet.go"},
		{path: "/w/b001/source.cover.go", generated: true, vetPath: "/w/b001/source.cover.otelc.vet.go"},
		{path: "/w/b001/source.cover.cgo1.go", generated: true, vetPath: "/w/b001/source.cover.otelc.vet.go"},
		{path: "/w/b001/source.go"},
		{path: "/w/b001/otelc.runtime.go"},
	}
	for _, tt := range tests {
		t.Run(filepath.Base(tt.path), func(t *testing.T) {
			assert.Equal(t, tt.generated, isGeneratedSource(tt.path))
			if tt.generated {
				assert.Equal(t, tt.vetPath, generatedVetSourcePath(tt.path))
			}
		})
	}
}

func TestInterceptVetUsesPreservedCoverSource(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "vet.cfg")
	coverPath := filepath.Join(tempDir, "source.cover.go")
	runtimePath := filepath.Join(tempDir, otelcRuntimeCoverFile)
	vetPath := filepath.Join(tempDir, "source.cover.otelc.vet.go")
	require.NoError(t, os.WriteFile(vetPath, []byte("package example"), 0o600))
	inputConfig := map[string]any{
		"GoFiles":    []string{"covervars.go", coverPath, runtimePath},
		"ImportPath": "example.com/cover",
	}
	data, err := json.Marshal(inputConfig)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configPath, data, 0o600))

	args := []string{vetToolName, "-tests", configPath}
	got, err := interceptVet(t.Context(), args)
	require.NoError(t, err)
	assert.Equal(t, args, got)

	data, err = os.ReadFile(configPath)
	require.NoError(t, err)
	var config map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &config))

	var goFiles []string
	require.NoError(t, json.Unmarshal(config["GoFiles"], &goFiles))
	assert.Equal(t, []string{"covervars.go", vetPath, runtimePath}, goFiles)
	assert.JSONEq(t, `"example.com/cover"`, string(config["ImportPath"]))
}

func TestInterceptVetIgnoresCoverSourceWithoutPreservedCopy(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "vet.cfg")
	original := []byte(`{"GoFiles":["covervars.go","source.cover.go"]}`)
	require.NoError(t, os.WriteFile(configPath, original, 0o600))

	_, err := interceptVet(t.Context(), []string{vetToolName, configPath})
	require.NoError(t, err)

	data, err := os.ReadFile(configPath)
	require.NoError(t, err)
	assert.Equal(t, original, data)
}

func TestInterceptVetReportsUnreadablePreservedSource(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "vet.cfg")
	badPath := filepath.Join(tempDir, "bad\x00name.cover.go")
	data, err := json.Marshal(map[string]any{"GoFiles": []string{badPath}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configPath, data, 0o600))

	_, err = interceptVet(t.Context(), []string{vetToolName, configPath})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "checking preserved generated source")
}
