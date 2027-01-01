// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"go/types"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/imports"
	"go.opentelemetry.io/otelc/tool/internal/rule"
)

// appendArgsRule builds a function_call rule that appends args to calls of
// importPath.funcName.
func appendArgsRule(importPath, funcName string, args ...string) *rule.InstCallRule {
	return &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "append_" + funcName},
		FunctionCall: importPath + "." + funcName,
		ImportPath:   importPath,
		FuncName:     funcName,
		AppendArgs:   args,
	}
}

// setupTypedPhase writes source as the only file of package main, with the
// export data in archives available to type-checking, and parses it.
func setupTypedPhase(t *testing.T, dir, source string, archives map[string]string) (*instrumentPhase, *dst.File) {
	t.Helper()
	path := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
	ip := &instrumentPhase{
		logger:       slog.New(slog.DiscardHandler),
		compileArgs:  []string{"compile", "-p", "main", path},
		importConfig: imports.ImportConfig{PackageFile: archives},
		// The test library is not in a module, so go list cannot name it.
		importNames: map[string]string{multiValueLibPath: "lib"},
	}
	root, err := ip.parseFile(path)
	require.NoError(t, err)
	require.NotNil(t, ip.ensureMethodCallInfo(t.Context()))
	require.NoError(t, ip.methodCallInfo.firstTypeError)
	return ip, root
}

// runRendered writes root as a main package and returns what it prints.
func runRendered(t *testing.T, root *dst.File) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "main.go")
	source := renderFile(t, root)
	require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
	output, err := exec.CommandContext(t.Context(), "go", "run", path).CombinedOutput()
	require.NoError(t, err, "%s\n%s", output, source)
	return strings.ReplaceAll(string(output), "\r\n", "\n")
}

func TestApplyCallRule_AppendArgsMultiValueRuns(t *testing.T) {
	const source = `package main

import (
	"fmt"
	"log"
	"os"
	"slices"
)

var order []string

func pair() (any, any) {
	order = append(order, "pair")
	return "a", "b"
}

func single() any { return "x" }

func format() (string, any, any) { return "%v-%v-%v", 1, 2 }

func insertArgs() ([]string, int, string) { return []string{"a", "d"}, 1, "b" }

var counter int

func next() (any, any) {
	counter++
	return "deferred", counter
}

func mark(s string) string {
	order = append(order, s)
	return ""
}

func run() {
	defer fmt.Println(next())
	counter = 100
}

func main() {
	log.SetFlags(0)
	log.SetOutput(os.Stdout)

	fmt.Printf("sprint=%q\n", fmt.Sprint(pair()))
	fmt.Printf("paren=%q\n", fmt.Sprint((pair())))
	fmt.Printf("single=%q\n", fmt.Sprint(single()))
	fmt.Printf("sprintf=%q\n", fmt.Sprintf(format()))
	n, err := fmt.Println(pair())
	fmt.Printf("println=%d %v\n", n, err)
	log.Println(pair())
	fmt.Printf("insert=%q\n", slices.Insert[[]string](insertArgs()))
	fmt.Printf("insert-inferred=%q\n", slices.Insert(insertArgs()))

	order = nil
	_ = mark("before") + fmt.Sprint(pair()) + mark("after")
	fmt.Printf("order=%q\n", order)

	run()
}
`
	dir := t.TempDir()
	ip, root := setupTypedPhase(t, dir, source, stdlibArchives(t, "fmt", "log", "os", "slices"))

	for _, r := range []*rule.InstCallRule{
		appendArgsRule("fmt", "Sprint", `"traced"`),
		appendArgsRule("fmt", "Sprintf", `"traced"`),
		appendArgsRule("fmt", "Println", `"traced"`),
		appendArgsRule("log", "Println", `"traced"`),
		appendArgsRule("slices", "Insert", `"traced"`),
		// A second rule appends to the call in the literal.
		{
			InstBaseRule: rule.InstBaseRule{Name: "append_again"},
			FunctionCall: "fmt.Sprint",
			ImportPath:   "fmt",
			FuncName:     "Sprint",
			AppendArgs:   []string{`"again"`},
		},
	} {
		modified, err := ip.applyCallRule(t.Context(), r, root)
		require.NoError(t, err, r.Name)
		require.True(t, modified, r.Name)
	}

	rendered := renderFile(t, root)
	assert.Contains(t, rendered, `fmt.Sprint(single(), "traced", "again")`,
		"an only argument with one value gets the arguments appended directly")
	assert.Contains(t, rendered, `slices.Insert[[]string](otelcArg0, otelcArg1, otelcArg2, "traced")`,
		"the explicit type arguments of the call stay")
	for _, builtin := range []string{"append(", "len(", "make("} {
		assert.Equal(t, strings.Count(source, builtin), strings.Count(rendered, builtin),
			"the generated code must not call %s", builtin)
	}

	want := strings.Join([]string{
		`sprint="abtracedagain"`,
		`paren="abtracedagain"`,
		`single="xtracedagain"`,
		`sprintf="1-2-traced"`,
		`a b traced`,
		`println=11 <nil>`,
		`a b traced`,
		`insert=["a" "b" "traced" "d"]`,
		`insert-inferred=["a" "b" "traced" "d"]`,
		`order=["before" "pair" "after"]`,
		// The deferred call keeps the values of the defer statement.
		`deferred 1 traced`,
	}, "\n") + "\n"
	assert.Equal(t, want, runRendered(t, root))
}

func TestApplyCallRule_AppendArgsMultiValueDeferAndGo(t *testing.T) {
	const source = `package main

import (
	"fmt"
	"sync"
)

func pair() (any, any) { return "a", "b" }

func main() {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer fmt.Println(pair())
	}()
	wg.Wait()

	done := make(chan struct{})
	go fmt.Println(pair())
	go func() { close(done) }()
	<-done
}
`
	dir := t.TempDir()
	ip, root := setupTypedPhase(t, dir, source, stdlibArchives(t, "fmt", "sync"))
	modified, err := ip.applyCallRule(t.Context(), appendArgsRule("fmt", "Println", `"traced"`), root)
	require.NoError(t, err)
	require.True(t, modified)

	rendered := renderFile(t, root)
	assert.Contains(t, rendered, "defer func(otelcArg0 any, otelcArg1 any) (int, error) {")
	assert.Contains(t, rendered, "go func(otelcArg0 any, otelcArg1 any) (int, error) {")
	assert.Contains(t, runRendered(t, root), "a b traced\n")
}

// multiValueLibSource is a library whose functions take values that a single
// call can return together.
const multiValueLibSource = `package lib

import "context"

type Option string

type Client struct{ Opts []Option }

func New(opts ...Option) *Client { return &Client{Opts: opts} }

func Defaults() (Option, Option) { return "a", "b" }

type hidden string

func NewHidden(opts ...hidden) int { return len(opts) }

func HiddenDefaults() (hidden, hidden) { return "a", "b" }

func Handle(ctx context.Context, name string, opts ...Option) {}

func Background() (context.Context, string) { return context.Background(), "bg" }

type Logger struct{}

func (Logger) Log(opts ...Option) {}
`

const multiValueLibPath = "example.com/lib"

// setupMultiValueLib compiles multiValueLibSource and returns the archives
// that type-checking a user of it needs.
func setupMultiValueLib(t *testing.T, dir string) map[string]string {
	t.Helper()
	archives := stdlibArchives(t, "context")
	archives[multiValueLibPath] = compileTestPackage(t, dir, multiValueLibPath, multiValueLibSource, archives)
	return archives
}

func TestApplyCallRule_AppendArgsMultiValueAddsImport(t *testing.T) {
	dir := t.TempDir()
	archives := setupMultiValueLib(t, dir)
	// main does not import context, the type of the first parameter, and
	// already declares the first name that the new import could use.
	ip, root := setupTypedPhase(t, dir, `package main

import "example.com/lib"

var otelcContext = 1

func main() {
	lib.Handle(lib.Background())
}
`, archives)
	modified, err := ip.applyCallRule(t.Context(), appendArgsRule(multiValueLibPath, "Handle", `"traced"`), root)
	require.NoError(t, err)
	require.True(t, modified)

	rendered := renderFile(t, root)
	assert.Contains(t, rendered, `otelcContext2 "context"`)
	want := `func(otelcArg0 otelcContext2.Context, otelcArg1 string) { ` +
		`lib.Handle(otelcArg0, otelcArg1, "traced") }(lib.Background())`
	assert.Contains(t, rendered, want, "a function without results is called in a statement")
	requireTypeChecksWith(t, rendered, archives)
}

// requireTypeChecksWith fails the test unless source, package main, type
// checks with the export data in archives.
func requireTypeChecksWith(t *testing.T, source string, archives map[string]string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "main.go")
	require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
	pi, err := checkPackageForMethodCalls("main", []string{path}, imports.ImportConfig{PackageFile: archives}, false)
	require.NoError(t, err)
	require.NoError(t, pi.firstTypeError, "generated code does not type-check:\n%s", source)
}

func TestApplyCallRule_AppendArgsMultiValueErrors(t *testing.T) {
	tests := []struct {
		name    string
		source  string
		rule    *rule.InstCallRule
		wantErr string
	}{
		{
			name: "unexported parameter type",
			source: `package main

import "example.com/lib"

func main() { _ = lib.NewHidden(lib.HiddenDefaults()) }
`,
			rule:    appendArgsRule(multiValueLibPath, "NewHidden", `"traced"`),
			wantErr: "example.com/lib.hidden is not accessible",
		},
		{
			name: "method call",
			source: `package main

import "example.com/lib"

func main() {
	var l lib.Logger
	l.Log(lib.Defaults())
}
`,
			rule: &rule.InstCallRule{
				InstBaseRule: rule.InstBaseRule{Name: "append_log"},
				MethodCall:   multiValueLibPath + ".Logger.Log",
				ImportPath:   multiValueLibPath,
				RecvType:     "Logger",
				FuncName:     "Log",
				AppendArgs:   []string{`"traced"`},
			},
			wantErr: "append_args cannot add arguments to a method call whose only argument returns 2 values",
		},
		{
			name: "shadowed package of a parameter type",
			source: `package main

import (
	"context"

	"example.com/lib"
)

func args() (context.Context, string) { return context.Background(), "" }

func main() {
	context := 1
	_ = context
	lib.Handle(args())
}
`,
			rule:    appendArgsRule(multiValueLibPath, "Handle", `"traced"`),
			wantErr: `uses the rule alias "context"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			ip, root := setupTypedPhase(t, dir, tt.source, setupMultiValueLib(t, dir))
			_, err := ip.applyCallRule(t.Context(), tt.rule, root)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Contains(t, err.Error(), "rule "+tt.rule.Name+" cannot wrap the call at main.go:")
		})
	}
}

func TestApplyCallRule_AppendArgsMultiValueWithoutTypes(t *testing.T) {
	// Without type information, the call is changed as before: the compiler
	// reports a multi-value argument, so the build cannot silently change.
	root := parseFile(t, `package main

import "example.com/lib"

func main() { lib.New(lib.Defaults()) }
`)
	modified, err := newTestPhase().applyCallRule(t.Context(), appendArgsRule(multiValueLibPath, "New", `"traced"`), root)
	require.NoError(t, err)
	assert.True(t, modified)
	assert.Contains(t, renderFile(t, root), `lib.New(lib.Defaults(), "traced")`)
}

func TestNeedsTypesForAppendArgs(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("package main\n\n"+body), 0o600))
		return path
	}
	appendRule := appendArgsRule(multiValueLibPath, "New", `"traced"`)
	replaceRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "replace_new"},
		FunctionCall: multiValueLibPath + ".New",
		ImportPath:   multiValueLibPath,
		FuncName:     "New",
		Replace:      "({{ . }})",
	}
	methodAppendRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "append_log"},
		MethodCall:   multiValueLibPath + ".Logger.Log",
		ImportPath:   multiValueLibPath,
		RecvType:     "Logger",
		FuncName:     "Log",
		AppendArgs:   []string{`"traced"`},
	}

	tests := []struct {
		name  string
		file  string
		rules []rule.InstRule
		want  bool
	}{
		{"sole call argument", write("a.go", "var _ = lib.New(defaults())"), []rule.InstRule{appendRule}, true},
		{"type arguments", write("b.go", "var _ = lib.New[T](defaults())"), []rule.InstRule{appendRule}, true},
		{"parenthesized", write("c.go", "var _ = lib.New((defaults()))"), []rule.InstRule{appendRule}, true},
		{"two arguments", write("d.go", "var _ = lib.New(a(), b())"), []rule.InstRule{appendRule}, false},
		{"spread", write("e.go", "var _ = lib.New(opts()...)"), []rule.InstRule{appendRule}, false},
		{"not a call", write("f.go", "var _ = lib.New(x)"), []rule.InstRule{appendRule}, false},
		{"other function", write("g.go", "var _ = lib.Other(defaults())"), []rule.InstRule{appendRule}, false},
		{"replace only", write("h.go", "var _ = lib.New(defaults())"), []rule.InstRule{replaceRule}, false},
		{"unreadable file", filepath.Join(dir, "missing.go"), []rule.InstRule{appendRule}, true},
		{
			"method_call sole argument", write("i.go", "var l lib.Logger\nvar _ = l.Log(defaults())"),
			[]rule.InstRule{methodAppendRule},
			true,
		},
		{
			"parenthesized method_call callee", write("j.go", "var l lib.Logger\nvar _ = (l.Log)(defaults())"),
			[]rule.InstRule{methodAppendRule},
			true,
		},
		{
			"unqualified call, as with a dot import", write("k.go", "var _ = New(defaults())"),
			[]rule.InstRule{appendRule},
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, needsTypesForAppendArgs(map[string][]rule.InstRule{tt.file: tt.rules}))
		})
	}
}

func TestInstrumentTypeChecksForMultiValueAppendArgs(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		want bool
	}{
		{"only argument is a call", "func f() { fmt.Println(pair()) }", true},
		{"other arguments", `func f() { fmt.Println("x") }`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "p.go")
			require.NoError(t, os.WriteFile(src, []byte(`package p

import "fmt"

func pair() (any, any) { return 1, 2 }

`+tt.body+"\n"), 0o600))
			rset := rule.NewInstRuleSet("example.com/p")
			rset.PackageName = "p"
			rset.AddCallRule(src, appendArgsRule("fmt", "Println", `"traced"`))

			ip := newTestPhase()
			ip.workDir = t.TempDir()
			ip.compileArgs = []string{"compile", "-p", "example.com/p", src}
			ip.importConfig = imports.ImportConfig{PackageFile: stdlibArchives(t, "fmt")}
			require.NoError(t, ip.instrument(t.Context(), rset))
			assert.Equal(t, tt.want, ip.methodCallInfoLoaded)

			written, err := os.ReadFile(filepath.Join(ip.workDir, "p.go"))
			require.NoError(t, err)
			if tt.want {
				assert.Contains(t, string(written), "func(otelcArg0 any, otelcArg1 any) (int, error) {")
			} else {
				assert.Contains(t, string(written), `fmt.Println("x", "traced")`)
			}
		})
	}
}

func TestTypeNamerNewImportName(t *testing.T) {
	local := types.NewPackage("main", "main")
	local.Scope().Insert(types.NewVar(0, local, "otelcContext2", types.Typ[types.Int]))
	n := &typeNamer{local: local, taken: map[string]bool{"otelcContext": true}}
	assert.Equal(t, "otelcContext3", n.newImportName("context"))
	assert.Equal(t, "otelcHttp", n.newImportName("http"))
}
