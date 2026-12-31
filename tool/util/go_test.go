// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsCompileCommand(t *testing.T) {
	tests := []struct {
		name     string
		line     string
		expected bool
	}{
		{
			name:     "valid compile command on Unix",
			line:     "/usr/local/go/pkg/tool/linux_amd64/compile -o /tmp/output.a -p main -buildid abc123",
			expected: true,
		},
		{
			name:     "valid compile command on Windows",
			line:     "C:\\Go\\pkg\\tool\\windows_amd64\\compile.exe -o C:\\tmp\\output.a -p main -buildid abc123",
			expected: true, // compile.exe is recognized on all platforms
		},
		{
			name:     "valid compile command on Windows with spaces in path",
			line:     `"C:\Program Files\Go\pkg\tool\windows_amd64\compile.exe" -o C:\tmp\output.a -p main -buildid abc123`,
			expected: true, // quoted path with spaces should be parsed correctly
		},
		{
			name:     "unquoted Windows path with spaces (go build -x -n output)",
			line:     `C:/Program Files/Go/pkg/tool/windows_amd64/compile.exe -o C:/tmp/output.a -p main -buildid abc123`,
			expected: true,
		},
		{
			name:     "missing -o flag",
			line:     "/usr/local/go/pkg/tool/linux_amd64/compile -p main -buildid abc123",
			expected: false,
		},
		{
			name:     "missing -p flag",
			line:     "/usr/local/go/pkg/tool/linux_amd64/compile -o /tmp/output.a -buildid abc123",
			expected: false,
		},
		{
			name:     "missing -buildid flag",
			line:     "/usr/local/go/pkg/tool/linux_amd64/compile -o /tmp/output.a -p main",
			expected: false,
		},
		{
			name:     "missing compile executable",
			line:     "/usr/local/go/pkg/tool/linux_amd64/link -o /tmp/output.a -p main -buildid abc123",
			expected: false,
		},
		{
			name:     "PGO compile command",
			line:     "/usr/local/go/pkg/tool/linux_amd64/compile -o /tmp/output.a -p main -buildid abc123 -pgoprofile=/tmp/pgo.preprofile",
			expected: true,
		},
		{
			name:     "complete compile command with additional flags",
			line:     "/usr/local/go/pkg/tool/linux_amd64/compile -o /tmp/output.a -trimpath -p main -buildid abc123 -goversion go1.21",
			expected: true,
		},
		{
			name:     "complete compile command with quoted paths",
			line:     `/usr/local/go/pkg/tool/linux_amd64/compile -o "/tmp/my output.a" -p main -buildid abc123`,
			expected: true,
		},
		{
			name:     "empty line",
			line:     "",
			expected: false,
		},
		{
			name:     "link command with compile in path",
			line:     "/home/user/go/pkg/tool/linux_amd64/link -o /tmp/output.a -p main -buildid abc123",
			expected: false,
		},
		{
			name:     "partial match should fail",
			line:     "compile -o output",
			expected: false,
		},
		{
			name:     "all required flags with importcfg",
			line:     "/usr/local/go/pkg/tool/linux_amd64/compile -o /tmp/output.a -p main -buildid abc123 -importcfg /tmp/importcfg",
			expected: true,
		},
		// Edge case: output path contains "compile" - should NOT match
		{
			name:     "link command with output path containing compile",
			line:     "/usr/local/go/pkg/tool/linux_amd64/link -o /tmp/compile -buildid abc123 -importcfg /tmp/importcfg",
			expected: false, // This is a link command, not compile
		},
		{
			name:     "link command with output dir containing compile",
			line:     "/usr/local/go/pkg/tool/linux_amd64/link -o /home/compile/output -buildid abc123 -importcfg /tmp/importcfg",
			expected: false, // This is a link command, not compile
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsCompileCommandWithArgs(SplitCompileCmds(tt.line))
			assert.Equal(t, tt.expected, result, "IsCompileCommand(%q) = %v, want %v", tt.line, result, tt.expected)
		})
	}
}

func TestIsCompileArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		expected bool
	}{
		{
			name: "valid compile args on Unix",
			args: []string{
				"/usr/local/go/pkg/tool/linux_amd64/compile",
				"-o",
				"/tmp/output.a",
				"-p",
				"main",
				"-buildid",
				"abc123",
			},
			expected: true,
		},
		{
			name: "valid compile args on Windows",
			args: []string{
				`C:\Go\pkg\tool\windows_amd64\compile.exe`,
				"-o",
				`C:\tmp\output.a`,
				"-p",
				"main",
				"-buildid",
				"abc123",
			},
			expected: true,
		},
		{
			name: "Windows path with spaces - unquoted args from toolexec",
			args: []string{
				`C:\Program Files\Go\pkg\tool\windows_amd64\compile.exe`,
				"-o",
				`C:\tmp\output.a`,
				"-p",
				"main",
				"-buildid",
				"abc123",
			},
			expected: true, // This is the key test case - args slice preserves the full path
		},
		{
			name:     "empty args",
			args:     []string{},
			expected: false,
		},
		{
			name:     "nil args",
			args:     nil,
			expected: false,
		},
		{
			name: "missing -o flag",
			args: []string{
				"/usr/local/go/pkg/tool/linux_amd64/compile",
				"-p",
				"main",
				"-buildid",
				"abc123",
			},
			expected: false,
		},
		{
			name: "missing -p flag",
			args: []string{
				"/usr/local/go/pkg/tool/linux_amd64/compile",
				"-o",
				"/tmp/output.a",
				"-buildid",
				"abc123",
			},
			expected: false,
		},
		{
			name: "missing -buildid flag",
			args: []string{
				"/usr/local/go/pkg/tool/linux_amd64/compile",
				"-o",
				"/tmp/output.a",
				"-p",
				"main",
			},
			expected: false,
		},
		{
			name: "PGO compile command",
			args: []string{
				"/usr/local/go/pkg/tool/linux_amd64/compile",
				"-o",
				"/tmp/output.a",
				"-p",
				"main",
				"-buildid",
				"abc123",
				"-pgoprofile=/tmp/pgo.preprofile",
			},
			expected: true,
		},
		{
			name: "link command should not match",
			args: []string{
				"/usr/local/go/pkg/tool/linux_amd64/link",
				"-o",
				"/tmp/output",
				"-buildid",
				"abc123",
				"-importcfg",
				"/tmp/importcfg",
			},
			expected: false,
		},
		{
			name: "flags with = syntax",
			args: []string{
				"/usr/local/go/pkg/tool/linux_amd64/compile",
				"-o=/tmp/output.a",
				"-p=main",
				"-buildid=abc123",
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsCompileCommandWithArgs(tt.args)
			assert.Equal(
				t,
				tt.expected,
				result,
				"IsCompileCommandWithArgs(%v) = %v, want %v",
				tt.args,
				result,
				tt.expected,
			)
		})
	}
}

func TestIsLinkArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		expected bool
	}{
		{
			name: "valid link args on Unix",
			args: []string{
				"/usr/local/go/pkg/tool/linux_amd64/link",
				"-o",
				"/tmp/output",
				"-buildid",
				"abc123",
				"-importcfg",
				"/tmp/importcfg.link",
			},
			expected: true,
		},
		{
			name: "valid link args on Windows",
			args: []string{
				`C:\Go\pkg\tool\windows_amd64\link.exe`,
				"-o",
				`C:\tmp\output.exe`,
				"-buildid",
				"abc123",
				"-importcfg",
				`C:\tmp\importcfg.link`,
			},
			expected: true,
		},
		{
			name: "Windows path with spaces - unquoted args from toolexec",
			args: []string{
				`C:\Program Files\Go\pkg\tool\windows_amd64\link.exe`,
				"-o",
				`C:\tmp\output.exe`,
				"-buildid",
				"abc123",
				"-importcfg",
				`C:\tmp\importcfg.link`,
			},
			expected: true, // This is the key test case - args slice preserves the full path
		},
		{
			name:     "empty args",
			args:     []string{},
			expected: false,
		},
		{
			name:     "nil args",
			args:     nil,
			expected: false,
		},
		{
			name: "missing -o flag",
			args: []string{
				"/usr/local/go/pkg/tool/linux_amd64/link",
				"-buildid",
				"abc123",
				"-importcfg",
				"/tmp/importcfg.link",
			},
			expected: false,
		},
		{
			name: "missing -buildid flag",
			args: []string{
				"/usr/local/go/pkg/tool/linux_amd64/link",
				"-o",
				"/tmp/output",
				"-importcfg",
				"/tmp/importcfg.link",
			},
			expected: false,
		},
		{
			name: "missing -importcfg flag",
			args: []string{
				"/usr/local/go/pkg/tool/linux_amd64/link",
				"-o",
				"/tmp/output",
				"-buildid",
				"abc123",
			},
			expected: false,
		},
		{
			name: "compile command should not match",
			args: []string{
				"/usr/local/go/pkg/tool/linux_amd64/compile",
				"-o",
				"/tmp/output.a",
				"-p",
				"main",
				"-buildid",
				"abc123",
				"-importcfg",
				"/tmp/importcfg",
			},
			expected: false,
		},
		{
			name: "flags with = syntax",
			args: []string{
				"/usr/local/go/pkg/tool/linux_amd64/link",
				"-o=/tmp/output",
				"-buildid=abc123",
				"-importcfg=/tmp/importcfg.link",
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsLinkCommandWithArgs(tt.args)
			assert.Equal(
				t,
				tt.expected,
				result,
				"IsLinkCommandWithArgs(%v) = %v, want %v",
				tt.args,
				result,
				tt.expected,
			)
		})
	}
}

func TestIsCgoCommand(t *testing.T) {
	tests := []struct {
		name     string
		line     string
		expected bool
	}{
		{
			name:     "valid cgo command",
			line:     "/usr/local/go/pkg/tool/linux_amd64/cgo -objdir /tmp/cgo -importpath github.com/example/pkg",
			expected: true,
		},
		{
			name:     "valid cgo command with additional flags",
			line:     "cgo -objdir /tmp/cgo -importpath github.com/example/pkg -srcdir /home/user/project",
			expected: true,
		},
		{
			name:     "cgo command with quoted paths",
			line:     `cgo -objdir "/tmp/my cgo" -importpath github.com/example/pkg`,
			expected: true,
		},
		{
			name:     "missing cgo executable",
			line:     "/usr/local/go/pkg/tool/linux_amd64/link -objdir /tmp/obj -importpath github.com/example/pkg",
			expected: false,
		},
		{
			name:     "missing -objdir flag",
			line:     "cgo -importpath github.com/example/pkg",
			expected: false,
		},
		{
			name:     "missing -importpath flag",
			line:     "cgo -objdir /tmp/cgo",
			expected: false,
		},
		{
			name:     "cgo command with -dynimport should be excluded",
			line:     "cgo -objdir /tmp/cgo -importpath github.com/example/pkg -dynimport",
			expected: false,
		},
		{
			name:     "cgo command with -dynimport flag with value",
			line:     "cgo -objdir /tmp/cgo -importpath github.com/example/pkg -dynimport /tmp/output",
			expected: false,
		},
		{
			name:     "empty line",
			line:     "",
			expected: false,
		},
		{
			name:     "cgo in path but missing flags",
			line:     "/home/cgo/project/build",
			expected: false,
		},
		{
			name:     "partial match with only cgo and objdir",
			line:     "cgo -objdir /tmp/cgo",
			expected: false,
		},
		{
			name:     "partial match with only cgo and importpath",
			line:     "cgo -importpath github.com/example/pkg",
			expected: false,
		},
		{
			name:     "complete cgo command on Windows",
			line:     "C:\\Go\\pkg\\tool\\windows_amd64\\cgo.exe -objdir C:\\tmp\\cgo -importpath github.com/example/pkg",
			expected: true,
		},
		{
			name:     "cgo with all common flags",
			line:     "cgo -objdir /tmp/cgo -importpath github.com/example/pkg -exportheader /tmp/export.h -gccgo -gccgoprefix prefix",
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsCgoCommand(tt.line)
			assert.Equal(t, tt.expected, result, "IsCgoCommand(%q) = %v, want %v", tt.line, result, tt.expected)
		})
	}
}

func TestFindFlagValue(t *testing.T) {
	tests := []struct {
		name     string
		cmd      []string
		flag     string
		expected string
	}{
		{
			name:     "flag found with value",
			cmd:      []string{"compile", "-o", "output.a", "-p", "main"},
			flag:     "-o",
			expected: "output.a",
		},
		{
			name:     "flag not found",
			cmd:      []string{"compile", "-o", "output.a", "-p", "main"},
			flag:     "-buildid",
			expected: "",
		},
		{
			name:     "empty command slice",
			cmd:      []string{},
			flag:     "-o",
			expected: "",
		},
		{
			name:     "flag with path containing spaces",
			cmd:      []string{"compile", "-o", "/path/to/my output.a", "-p", "main"},
			flag:     "-o",
			expected: "/path/to/my output.a",
		},
		{
			name:     "multiple occurrences returns first",
			cmd:      []string{"compile", "-flag", "first", "-flag", "second"},
			flag:     "-flag",
			expected: "first",
		},
		{
			name:     "flag in equals form",
			cmd:      []string{"compile", "-o=output.a", "-p", "main"},
			flag:     "-o",
			expected: "output.a",
		},
		{
			name:     "flag equals form without value",
			cmd:      []string{"compile", "-o=", "-p", "main"},
			flag:     "-o",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := FindFlagValue(tt.cmd, tt.flag)
			assert.Equal(t, tt.expected, result,
				"FindFlagValue(%v, %q) = %q, want %q", tt.cmd, tt.flag, result, tt.expected)
		})
	}
}

func TestIsGoFile(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		expected bool
	}{
		{
			name:     "simple go file",
			path:     "main.go",
			expected: true,
		},
		{
			name:     "go file with path",
			path:     "/usr/local/src/project/main.go",
			expected: true,
		},
		{
			name:     "uppercase GO extension",
			path:     "main.GO",
			expected: true,
		},
		{
			name:     "non-go file",
			path:     "main.c",
			expected: false,
		},
		{
			name:     "go in filename but not extension",
			path:     "golang.c",
			expected: false,
		},
		{
			name:     "empty string",
			path:     "",
			expected: false,
		},
		{
			name:     "test go file",
			path:     "main_test.go",
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsGoFile(tt.path)
			assert.Equal(t, tt.expected, result, "IsGoFile(%q) = %v, want %v", tt.path, result, tt.expected)
		})
	}
}

func TestSplitCompileCmds(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		isWin    bool
		expected []string
	}{
		{
			name:     "basic split with quotes",
			input:    `"a b" c`,
			isWin:    false,
			expected: []string{"a b", "c"},
		},
		{
			name:     "quoted and unquoted mix",
			input:    `-o "my file.o" -p main`,
			isWin:    false,
			expected: []string{"-o", "my file.o", "-p", "main"},
		},
		{
			name:     "no quotes",
			input:    `-o file.o -p main`,
			isWin:    false,
			expected: []string{"-o", "file.o", "-p", "main"},
		},
		{
			name:     "Windows path unescaping",
			input:    "-o \"C:\\\\path\\\\to\\\\file.o\"",
			isWin:    true,
			expected: []string{"-o", `C:\path\to\file.o`},
		},
		{
			name:     "Trailing space",
			input:    `-o file.o `,
			isWin:    false,
			expected: []string{"-o", "file.o"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Skip Windows-only tests if not on Windows
			if tt.isWin && !IsWindows() {
				t.Skip("Skipping Windows-specific test on non-Windows system")
			}

			// Skip non-Windows-only tests if on Windows
			if !tt.isWin && IsWindows() {
				t.Skip("Skipping non-Windows-specific test on Windows system")
			}

			actual := SplitCompileCmds(tt.input)
			if !reflect.DeepEqual(actual, tt.expected) {
				t.Errorf("Expected: %#v, got: %#v", tt.expected, actual)
			}
		})
	}
}

func TestUnquoteGoflagsToken(t *testing.T) {
	tests := []struct {
		name  string
		token string
		want  string
	}{
		{name: "unquoted token unchanged", token: "-mod=mod", want: "-mod=mod"},
		{name: "single-quoted token stripped", token: "'-mod=readonly'", want: "-mod=readonly"},
		{name: "double-quoted token stripped", token: `"-mod=readonly"`, want: "-mod=readonly"},
		{name: "mismatched pair unchanged", token: `'-mod=readonly"`, want: `'-mod=readonly"`},
		{name: "double layer strips one layer", token: `"'-mod=readonly'"`, want: "'-mod=readonly'"},
		{name: "one-character token unchanged", token: "'", want: "'"},
		{name: "empty token unchanged", token: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, UnquoteGoflagsToken(tt.token))
		})
	}
}

func TestQuoteGoflagsToken(t *testing.T) {
	tests := []struct {
		name    string
		token   string
		want    string
		wantErr bool
	}{
		{name: "plain token unquoted", token: "-race", want: "-race"},
		{name: "token with space uses single quotes", token: "foo bar", want: "'foo bar'"},
		{name: "token with tab uses single quotes", token: "foo\tbar", want: "'foo\tbar'"},
		// quoted.Split only opens a quoted field on a leading quote, so an
		// interior quote is literal and must be left alone. Quoting it anyway
		// would drag a second quote character into the token and break the
		// outer quoting applied for GOFLAGS.
		{name: "interior single quote stays unquoted", token: "it's", want: "it's"},
		{name: "interior double quote stays unquoted", token: `say"hi"`, want: `say"hi"`},
		{name: "interior quotes of both kinds stay unquoted", token: `a'b"c`, want: `a'b"c`},
		// A leading quote would be read as an opening delimiter, so it does
		// need wrapping even without whitespace.
		{name: "leading single quote uses double quotes", token: "'foo", want: `"'foo"`},
		{name: "leading double quote uses single quotes", token: `"foo`, want: `'"foo'`},
		{name: "token with double quote uses single quotes", token: `say "hi"`, want: `'say "hi"'`},
		{name: "token with both quotes errors", token: `a ' " b`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := QuoteGoflagsToken(tt.token)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestBuildToolexecFlag(t *testing.T) {
	tests := []struct {
		name     string
		execPath string
		want     string
		wantErr  bool
	}{
		{
			name:     "path without spaces stays unquoted",
			execPath: "/usr/local/bin/otelc",
			want:     "-toolexec=/usr/local/bin/otelc toolexec",
		},
		{
			name:     "path with spaces is single quoted",
			execPath: `C:\Program Files\otelc\otelc.exe`,
			want:     `-toolexec='C:\Program Files\otelc\otelc.exe' toolexec`,
		},
		{
			name:     "path with a single quote falls back to double quotes",
			execPath: "/home/it's me/otelc",
			want:     `-toolexec="/home/it's me/otelc" toolexec`,
		},
		{
			// Regression: a quote with no whitespace needs no quoting at all.
			// Wrapping it used to leave both quote characters in the flag, which
			// made the outer GOFLAGS quoting in EnableNestedToolexec fail for a
			// path that is otherwise perfectly usable.
			name:     "path with a quote but no space stays unquoted",
			execPath: "/tmp/it's/otelc",
			want:     "-toolexec=/tmp/it's/otelc toolexec",
		},
		{
			name:     "path with both quote characters errors",
			execPath: `/home/it's "me"/otelc`,
			wantErr:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := BuildToolexecFlag(tt.execPath)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// A -toolexec entry built by BuildToolexecFlag carries its own inner quotes
// once the executable path has a space, so stripping has to see past them.
func TestStripToolexecFromGoflagsWithNestedQuotes(t *testing.T) {
	inner, err := BuildToolexecFlag(`C:\Program Files\otelc\otelc.exe`)
	require.NoError(t, err)
	token, err := QuoteGoflagsToken(inner)
	require.NoError(t, err)

	assert.Empty(t, StripToolexecFromGoflags(token))
	assert.Equal(t, "-mod=mod", StripToolexecFromGoflags("-mod=mod "+token))
	assert.Equal(t, "-mod=mod", StripToolexecFromGoflags(token+" -mod=mod"))
}

func TestNewFileScanner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lines.txt")
	require.NoError(t, os.WriteFile(path, []byte("line1\nline2\nline3\n"), 0o644))

	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()

	// Advance the offset first; NewFileScanner must seek back to the start.
	_, err = f.Seek(3, 0)
	require.NoError(t, err)

	scanner, err := NewFileScanner(f, 4096)
	require.NoError(t, err)

	var lines []string
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	require.NoError(t, scanner.Err())
	assert.Equal(t, []string{"line1", "line2", "line3"}, lines)
}

func TestHasPackagePattern(t *testing.T) {
	tests := []struct {
		name     string
		value    string
		expected bool
	}{
		{name: "all packages", value: "all=-N -l", expected: true},
		{name: "standard library", value: "std=-l", expected: true},
		{name: "import path pattern", value: "example.com/...=-m", expected: true},
		{name: "relative pattern", value: "./...=-l", expected: true},
		{name: "multiple flags without pattern", value: "-N -l", expected: false},
		{name: "single flag without pattern", value: "-l", expected: false},
		{name: "empty", value: "", expected: false},
		{name: "whitespace", value: "  ", expected: false},
		{name: "leading space", value: " all=-l", expected: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, HasPackagePattern(tt.value))
		})
	}
}

func TestStripUnpatternedGcflagsFromGoflags(t *testing.T) {
	tests := []struct {
		name     string
		goflags  string
		expected string
	}{
		{name: "empty", goflags: "", expected: ""},
		{name: "no gcflags", goflags: "-mod=mod -race", expected: "-mod=mod -race"},
		{name: "unpatterned", goflags: "-gcflags=-l", expected: ""},
		{name: "single quoted unpatterned", goflags: "'-gcflags=-N -l'", expected: ""},
		{name: "double quoted unpatterned", goflags: `"-gcflags=-l"`, expected: ""},
		{name: "empty value", goflags: "-gcflags=", expected: ""},
		{name: "double dash unpatterned", goflags: "--gcflags=-l", expected: ""},
		{name: "patterned", goflags: "-gcflags=all=-l", expected: "-gcflags=all=-l"},
		{
			name:     "quoted patterned preserved verbatim",
			goflags:  `"-gcflags=all=-N -l"`,
			expected: `"-gcflags=all=-N -l"`,
		},
		{
			name:     "mixed flags keep order",
			goflags:  "-mod=mod -gcflags=-l -tags=x '-gcflags=std=-N -l'",
			expected: "-mod=mod -tags=x '-gcflags=std=-N -l'",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, StripUnpatternedGcflagsFromGoflags(tt.goflags))
		})
	}
}

func TestStripToolexecFromGoflags(t *testing.T) {
	tests := []struct {
		name     string
		goflags  string
		expected string
	}{
		{
			name:     "empty",
			goflags:  "",
			expected: "",
		},
		{
			name:     "no toolexec flag",
			goflags:  "-mod=mod -race",
			expected: "-mod=mod -race",
		},
		{
			name:     "bare toolexec flag",
			goflags:  "-toolexec=otelc",
			expected: "",
		},
		{
			name:     "single-quoted toolexec flag with space",
			goflags:  "'-toolexec=otelc toolexec'",
			expected: "",
		},
		{
			name:     "double-quoted toolexec flag with space",
			goflags:  `"-toolexec=otelc toolexec"`,
			expected: "",
		},
		{
			name:     "toolexec flag between other flags",
			goflags:  "-mod=mod '-toolexec=otelc toolexec' -race",
			expected: "-mod=mod -race",
		},
		{
			name:     "other quoted flags are preserved verbatim",
			goflags:  "'-tags=a b' -toolexec=otelc",
			expected: "'-tags=a b'",
		},
		{
			name:     "extra whitespace between flags",
			goflags:  "  -mod=mod   -toolexec=otelc  ",
			expected: "-mod=mod",
		},
		{
			name:     "bare toolexec boolean flag",
			goflags:  "-toolexec",
			expected: "",
		},
		{
			name:     "bare double-dash toolexec flag",
			goflags:  "--toolexec=otelc",
			expected: "",
		},
		{
			name:     "bare double-dash toolexec boolean flag",
			goflags:  "--toolexec",
			expected: "",
		},
		{
			name:     "single-quoted double-dash toolexec flag with space",
			goflags:  "'--toolexec=otelc toolexec'",
			expected: "",
		},
		{
			name:     "double-quoted double-dash toolexec flag with space",
			goflags:  `"--toolexec=otelc toolexec"`,
			expected: "",
		},
		{
			name:     "double-dash toolexec flag between other flags",
			goflags:  "-mod=mod '--toolexec=otelc toolexec' -race",
			expected: "-mod=mod -race",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := StripToolexecFromGoflags(tt.goflags); got != tt.expected {
				t.Errorf("StripToolexecFromGoflags(%q) = %q, want %q", tt.goflags, got, tt.expected)
			}
		})
	}
}

func TestStripJSONFromGoflags(t *testing.T) {
	tests := []struct {
		name       string
		goflags    string
		expected   string
		jsonOutput bool
	}{
		{name: "empty", goflags: "", expected: ""},
		{name: "no json flag", goflags: "-mod=mod -race", expected: "-mod=mod -race"},
		{name: "bare json flag", goflags: "-mod=mod -json -race", expected: "-mod=mod -race", jsonOutput: true},
		{name: "double-dash json flag", goflags: "--json", expected: "", jsonOutput: true},
		{name: "json flag set to true", goflags: "-json=true", expected: "", jsonOutput: true},
		{name: "json flag set to false", goflags: "-mod=mod -json=false", expected: "-mod=mod"},
		{name: "quoted json flag", goflags: "'-json' '-tags=a b'", expected: "'-tags=a b'", jsonOutput: true},
		{name: "last json flag wins", goflags: "-json -json=false", expected: ""},
		{name: "invalid json value is kept", goflags: "-json=maybe", expected: "-json=maybe"},
		{name: "other flags with a json prefix are kept", goflags: "-jsonfoo", expected: "-jsonfoo"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, jsonOutput := StripJSONFromGoflags(tt.goflags)
			assert.Equal(t, tt.expected, got)
			assert.Equal(t, tt.jsonOutput, jsonOutput)
		})
	}
}

func TestStripModfileFromGoflags(t *testing.T) {
	tests := []struct {
		name     string
		goflags  string
		expected string
		modfile  string
	}{
		{name: "empty"},
		{name: "no modfile flag", goflags: "-mod=mod -race", expected: "-mod=mod -race"},
		{name: "modfile flag", goflags: "-modfile=alt.mod -race", expected: "-race", modfile: "alt.mod"},
		{name: "double-dash modfile flag", goflags: "--modfile=alt.mod", modfile: "alt.mod"},
		{name: "quoted modfile flag", goflags: "'-modfile=a b.mod' -race", expected: "-race", modfile: "a b.mod"},
		{name: "last modfile flag wins", goflags: "-modfile=a.mod -modfile=b.mod", modfile: "b.mod"},
		{name: "empty modfile flag resets", goflags: "-modfile=a.mod -modfile="},
		{name: "flag without a value is kept", goflags: "-modfile", expected: "-modfile"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, modfile := StripModfileFromGoflags(tt.goflags)
			assert.Equal(t, tt.expected, got)
			assert.Equal(t, tt.modfile, modfile)
		})
	}
}

func TestUserBuildTags(t *testing.T) {
	tests := []struct {
		name       string
		goflags    []string
		buildFlags []string
		expected   []string
	}{
		{name: "empty flags", expected: nil},
		{name: "tags in goflags with equals", goflags: []string{"-tags=a,b"}, expected: []string{"a", "b"}},
		{name: "tags in goflags with space", goflags: []string{"-tags", "a,b"}, expected: []string{"a", "b"}},
		{name: "tags in goflags with double dash", goflags: []string{"--tags=a,b"}, expected: []string{"a", "b"}},
		{name: "space-separated tags", goflags: []string{"-tags=a b"}, expected: []string{"a", "b"}},
		{name: "fully quoted goflags token", goflags: []string{`'-tags=a b'`}, expected: []string{"a", "b"}},
		{name: "double quoted goflags token", goflags: []string{`"-tags=a,b"`}, expected: []string{"a", "b"}},
		{name: "quoted tags value", goflags: []string{`-tags="a,b"`}, expected: []string{"a", "b"}},
		{
			name:       "buildFlags overrides goflags",
			goflags:    []string{"-tags=a"},
			buildFlags: []string{"-tags=b,c"},
			expected:   []string{"b", "c"},
		},
		{name: "last value wins", goflags: []string{"-tags=a", "-tags=b"}, expected: []string{"b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, UserBuildTags(tt.goflags, tt.buildFlags))
		})
	}
}

func TestActiveBuildTags(t *testing.T) {
	t.Setenv("GOFLAGS", "-tags=integration,test")
	tags := ActiveBuildTags()
	assert.Equal(t, []string{"integration", "test"}, tags)
}

func TestGoEnvGoflags(t *testing.T) {
	tests := []struct {
		name     string
		goenv    string
		expected string
	}{
		{name: "not set", goenv: "", expected: ""},
		{name: "set", goenv: "GOFLAGS=-tags=foo -race\n", expected: "-tags=foo -race"},
		{name: "json entry", goenv: "GOFLAGS=-json -tags=foo\n", expected: "-json -tags=foo"},
		{name: "quoted entry", goenv: "GOFLAGS='-tags=a b' -race\n", expected: "'-tags=a b' -race"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			goenv := filepath.Join(t.TempDir(), "env")
			require.NoError(t, os.WriteFile(goenv, []byte(tt.goenv), 0o600))
			t.Setenv("GOENV", goenv)
			t.Setenv("GOFLAGS", "")

			assert.Equal(t, tt.expected, GoEnvGoflags(t.Context()))
		})
	}
}

func TestGoEnvGoflagsGoFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	assert.Empty(t, GoEnvGoflags(ctx))
}

func TestGoEnvGoflagsInvalidOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the go command")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\necho not-json\n"
	goBin := filepath.Join(dir, "go")
	require.NoError(t, os.WriteFile(goBin, []byte(script), 0o700))
	t.Setenv("PATH", dir)

	assert.Empty(t, GoEnvGoflags(t.Context()))
}

func TestIsTestBuild(t *testing.T) {
	tests := []struct {
		name     string
		sources  []string
		expected bool
	}{
		{
			name:     "normal package",
			sources:  []string{"/src/lib/lib.go", "/src/lib/util.go"},
			expected: false,
		},
		{
			name:     "package with in-package tests",
			sources:  []string{"/src/lib/lib.go", "/src/lib/lib_test.go"},
			expected: true,
		},
		{
			name:     "external test package",
			sources:  []string{"/src/lib/export_test.go"},
			expected: true,
		},
		{
			name:     "generated test main",
			sources:  []string{"/tmp/b001/_testmain.go"},
			expected: true,
		},
		{
			name:     "covered test main",
			sources:  []string{"/tmp/b001/_testmain.cover.go"},
			expected: true,
		},
		{
			name:     "covered non-test file",
			sources:  []string{"/tmp/b001/foo.cover.go"},
			expected: false,
		},
		{
			name:     "test helper file",
			sources:  []string{"/src/lib/my_test_helper.go"},
			expected: false,
		},
		{
			name:     "test suffix only in the directory name",
			sources:  []string{"/src/lib_test/lib.go"},
			expected: false,
		},
		{
			name:     "no sources",
			sources:  nil,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, IsTestBuild(tt.sources))
		})
	}
}

func TestExperimentalBareEnabled(t *testing.T) {
	tests := []struct {
		name     string
		value    string
		expected bool
	}{
		{name: "one", value: "1", expected: true},
		{name: "true", value: "true", expected: true},
		{name: "zero", value: "0", expected: false},
		{name: "empty", value: "", expected: false},
		{name: "invalid", value: "maybe", expected: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvOtelcExperimentalBare, tt.value)
			assert.Equal(t, tt.expected, ExperimentalBareEnabled())
		})
	}
}

func TestReadGoEnvFile(t *testing.T) {
	t.Run("missing file returns empty map", func(t *testing.T) {
		t.Setenv("GOENV", filepath.Join(t.TempDir(), "does-not-exist"))
		assert.Empty(t, ReadGoEnvFile())
	})

	t.Run("GOENV off returns empty map", func(t *testing.T) {
		t.Setenv("GOENV", "off")
		assert.Empty(t, ReadGoEnvFile())
	})

	t.Run("parses valid file with CRLF comments and equals in values", func(t *testing.T) {
		envFile := filepath.Join(t.TempDir(), "env")
		content := "# comment\r\n\r\nGOFLAGS=-tags=foo\r\nGOWORK=off\nEMPTY=\nINVALID_LINE\n =noval\n  # indented comment\n"
		require.NoError(t, os.WriteFile(envFile, []byte(content), 0o600))
		t.Setenv("GOENV", envFile)

		got := ReadGoEnvFile()
		assert.Equal(t, map[string]string{
			"GOFLAGS": "-tags=foo",
			"GOWORK":  "off",
			"EMPTY":   "",
		}, got)
	})

	t.Run("follows symlinked GOENV file outside parent directory", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks require elevated privileges on Windows")
		}
		targetDir := t.TempDir()
		targetFile := filepath.Join(targetDir, "go-env-target")
		require.NoError(t, os.WriteFile(targetFile, []byte("GOFLAGS=-tags=symlinked\nGOWORK=off\n"), 0o600))

		linkDir := t.TempDir()
		linkPath := filepath.Join(linkDir, "env")
		require.NoError(t, os.Symlink(targetFile, linkPath))
		t.Setenv("GOENV", linkPath)

		got := ReadGoEnvFile()
		assert.Equal(t, map[string]string{
			"GOFLAGS": "-tags=symlinked",
			"GOWORK":  "off",
		}, got)
	})
}

func TestGoEnvValue(t *testing.T) {
	goEnv := map[string]string{
		"GOFLAGS": "-tags=fromfile",
		"GOWORK":  "/path/to/go.work",
	}

	t.Run("process env overrides GOENV file", func(t *testing.T) {
		t.Setenv("GOFLAGS", "-tags=fromenv")
		assert.Equal(t, "-tags=fromenv", GoEnvValue("GOFLAGS", goEnv))
	})

	t.Run("falls back to GOENV file when process env is empty", func(t *testing.T) {
		t.Setenv("GOFLAGS", "")
		assert.Equal(t, "-tags=fromfile", GoEnvValue("GOFLAGS", goEnv))
	})

	t.Run("returns empty when unset in both", func(t *testing.T) {
		t.Setenv("MISSING_KEY", "")
		assert.Empty(t, GoEnvValue("MISSING_KEY", goEnv))
	})
}
