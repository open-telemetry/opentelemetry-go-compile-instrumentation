// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/compileindex"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

func TestCompileWorkDir(t *testing.T) {
	tests := []struct {
		name        string
		compileArgs []string
		want        string
	}{
		{
			name:        "directory of -o without -linkobj",
			compileArgs: []string{"compile", "-o", filepath.Join("work", "b002", "_pkg_.a")},
			want:        filepath.Join("work", "b002"),
		},
		{
			name: "directory of -linkobj on Go 1.28",
			compileArgs: []string{
				"compile",
				"-o", filepath.Join("work", "export", "b002.a"),
				"-linkobj", filepath.Join("work", "b002", "_go_.o"),
			},
			want: filepath.Join("work", "b002"),
		},
		{
			name: "directory of -linkobj with equals sign",
			compileArgs: []string{
				"compile",
				"-o", filepath.Join("work", "export", "b002.a"),
				"-linkobj=" + filepath.Join("work", "b002", "_go_.o"),
			},
			want: filepath.Join("work", "b002"),
		},
		{
			name:        "no path flags is not an assertion",
			compileArgs: []string{"compile", "-p", "example.com/lib", "lib.go"},
			want:        "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, compileWorkDir(tt.compileArgs))
		})
	}
}

// On Go 1.28 every package's export data goes to one shared $WORK/export
// directory (-o) and -linkobj names the package's own object file in its own
// directory. Two packages with the same base file name must each write their
// instrumented copy next to their own -linkobj.
func TestInterceptCompileKeepsPackagesWithSameFileNameApart(t *testing.T) {
	indexedCompile(t)
	work := t.TempDir()
	exportDir := filepath.Join(work, "export")
	require.NoError(t, os.MkdirAll(exportDir, 0o755))
	srcDir := t.TempDir()

	type pkg struct {
		path   string
		dir    string
		source string
	}
	pkgs := make([]pkg, 0, 2)
	sets := make([]*rule.InstRuleSet, 0, 2)
	for i, name := range []string{"a", "b"} {
		dir := filepath.Join(work, fmt.Sprintf("b%03d", i+1))
		require.NoError(t, os.MkdirAll(dir, 0o755))
		source := filepath.Join(srcDir, name, "util.go")
		require.NoError(t, os.MkdirAll(filepath.Dir(source), 0o755))
		src := fmt.Sprintf("package util\n\nfunc Name() string { return %q }\n", name)
		require.NoError(t, os.WriteFile(source, []byte(src), 0o644))
		set := rule.NewInstRuleSet("example.com/" + name)
		set.PackageName = "util"
		r := &rule.InstRawRule{Func: "Name", Raw: fmt.Sprintf("println(%q)", name)}
		r.Name = "mark"
		set.AddRawRule(source, r)
		sets = append(sets, set)
		pkgs = append(pkgs, pkg{path: "example.com/" + name, dir: dir, source: source})
	}
	data, err := json.Marshal(sets)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), data, 0o644))
	require.NoError(t, compileindex.Store())

	ctx := util.ContextWithLogger(t.Context(), slog.Default())
	for i, p := range pkgs {
		args := []string{
			"compile",
			"-o", filepath.Join(exportDir, fmt.Sprintf("b%03d.a", i+1)),
			"-linkobj", filepath.Join(p.dir, "_go_.o"),
			"-p", p.path,
			p.source,
		}
		var got []string
		got, err = interceptCompile(ctx, args)
		require.NoError(t, err)
		want := filepath.Join(p.dir, "util.go")
		assert.Contains(t, got, want)
		assert.FileExists(t, want)
		assert.NoFileExists(t, filepath.Join(exportDir, "util.go"))
	}
}

func TestAddedFilePathUsesWorkDir(t *testing.T) {
	workDir := t.TempDir()
	ip := &instrumentPhase{
		workDir: workDir,
		compileArgs: []string{
			"compile",
			"-o", filepath.Join(t.TempDir(), "b002.a"),
			"-linkobj", filepath.Join(workDir, "_go_.o"),
		},
	}
	added := filepath.Join(workDir, "otelc.hook.go")
	assert.Equal(t, added, ip.addedFilePath(filepath.Join("src", "hook.go")))
	ip.compileArgs = append(ip.compileArgs, added)
	assert.Equal(t, filepath.Join(workDir, "otelc.hook.1.go"), ip.addedFilePath(filepath.Join("src", "hook.go")))
}

func TestGeneratedFilesWriteToWorkDir(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	workDir := t.TempDir()
	otherDir := t.TempDir()
	ip := &instrumentPhase{
		logger:  slog.Default(),
		workDir: workDir,
		compileArgs: []string{
			"compile",
			"-o", filepath.Join(otherDir, "b002.a"),
			"-linkobj", filepath.Join(workDir, "_go_.o"),
		},
	}
	require.NoError(t, ip.writeGlobals("util"))
	assert.FileExists(t, filepath.Join(workDir, otelcGlobalsFile))
	assert.NoFileExists(t, filepath.Join(otherDir, otelcGlobalsFile))
	assert.Contains(t, ip.compileArgs, filepath.Join(workDir, otelcGlobalsFile))
}

func TestWriteInstrumentedWritesToWorkDir(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	workDir := t.TempDir()
	otherDir := t.TempDir()
	oldFile := filepath.Join(t.TempDir(), "util.go")
	require.NoError(t, os.WriteFile(oldFile, []byte("package util\n\nfunc Name() string { return \"a\" }\n"), 0o644))
	root, err := ast.NewAstParser().ParseSource("package util\n\nfunc Name() string { return \"a\" }\n")
	require.NoError(t, err)
	ip := &instrumentPhase{
		logger:  slog.Default(),
		workDir: workDir,
		compileArgs: []string{
			"compile",
			"-o", filepath.Join(otherDir, "b002.a"),
			"-linkobj", filepath.Join(workDir, "_go_.o"),
			oldFile,
		},
	}
	require.NoError(t, ip.writeInstrumented(root, oldFile, nil))
	assert.FileExists(t, filepath.Join(workDir, "util.go"))
	assert.NoFileExists(t, filepath.Join(otherDir, "util.go"))
	assert.Contains(t, ip.compileArgs, filepath.Join(workDir, "util.go"))
}

// On Go 1.28 the cover tool writes a package's .cover.go file into the
// package's own directory, the directory of the compile line's -linkobj, while
// -o points at the shared export directory. compilesRuleFiles must map the
// cover file into the -linkobj directory and find it among the compile files.
func TestCoverFileInLinkObjDir(t *testing.T) {
	indexedCompile(t)
	work := t.TempDir()
	exportDir := filepath.Join(work, "export")
	require.NoError(t, os.MkdirAll(exportDir, 0o755))
	pkgDir := filepath.Join(work, "b002")
	require.NoError(t, os.MkdirAll(pkgDir, 0o755))

	srcDir := t.TempDir()
	orig := filepath.Join(srcDir, "util.go")
	src := "package util\n\nfunc Name() string { return \"a\" }\n"
	require.NoError(t, os.WriteFile(orig, []byte(src), 0o644))
	coverFile := filepath.Join(pkgDir, "util.cover.go")
	require.NoError(t, os.WriteFile(coverFile, []byte(src), 0o644))

	set := rule.NewInstRuleSet("example.com/util")
	set.PackageName = "util"
	r := &rule.InstRawRule{Func: "Name", Raw: fmt.Sprintf("println(%q)", "cover")}
	r.Name = "mark"
	set.AddRawRule(orig, r)
	set.SetCgoFileMap(map[string]string{orig: filepath.Base(coverFile)})

	args := []string{
		"compile",
		"-o", filepath.Join(exportDir, "b002.a"),
		"-linkobj", filepath.Join(pkgDir, "_go_.o"),
		"-p", "example.com/util",
		coverFile,
	}

	// groupRules resolves the mapped cover file against the work dir, which is
	// the -linkobj directory, not the shared -o directory.
	workDir := compileWorkDir(args)
	require.Equal(t, pkgDir, workDir)
	_, files := groupRules(workDir, set)
	assert.Equal(t, []string{coverFile}, files)
	_, exportFiles := groupRules(filepath.Dir(util.FindFlagValue(args, "-o")), set)
	assert.Equal(t, []string{filepath.Join(exportDir, "util.cover.go")}, exportFiles)

	compiled := make(map[string]bool)
	for _, arg := range args {
		if !util.IsGoFile(arg) {
			continue
		}
		abs, err := filepath.Abs(arg)
		require.NoError(t, err)
		compiled[abs] = true
	}
	ip := &instrumentPhase{logger: slog.Default(), workDir: workDir}
	assert.True(t, ip.compilesRuleFiles(set, compiled), "the cover file is in the -linkobj directory")
	ip.workDir = filepath.Dir(util.FindFlagValue(args, "-o"))
	assert.False(t, ip.compilesRuleFiles(set, compiled), "the shared -o directory has no cover file")

	// The whole compile intercept sets the same work dir and instruments the
	// cover file in the package's own directory.
	data, err := json.Marshal([]*rule.InstRuleSet{set})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), data, 0o644))
	require.NoError(t, compileindex.Store())
	ctx := util.ContextWithLogger(t.Context(), slog.Default())
	got, err := interceptCompile(ctx, args)
	require.NoError(t, err)
	assert.Contains(t, got, coverFile)
	assert.NoFileExists(t, filepath.Join(exportDir, "util.cover.go"))
	instrumented, err := os.ReadFile(coverFile)
	require.NoError(t, err)
	assert.Contains(t, string(instrumented), `println("cover")`)
}
