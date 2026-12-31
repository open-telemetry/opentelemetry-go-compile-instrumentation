// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"bufio"
	"context"
	"encoding/json"
	"go/build"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.opentelemetry.io/otelc/tool/ex"
)

// isCompileTool checks if the tool path is the Go compile tool.
// Checks for both Unix (/compile) and Windows (compile.exe) patterns for cross-platform compatibility.
func isCompileTool(toolPath string) bool {
	return strings.HasSuffix(toolPath, "/compile") || strings.HasSuffix(toolPath, "compile.exe")
}

// isLinkTool checks if the tool path is the Go link tool.
// Checks for both Unix (/link) and Windows (link.exe) patterns for cross-platform compatibility.
func isLinkTool(toolPath string) bool {
	return strings.HasSuffix(toolPath, "/link") || strings.HasSuffix(toolPath, "link.exe")
}

// hasFlag checks if the args slice contains the specified flag.
func hasFlag(args []string, flag string) bool {
	for _, arg := range args {
		if arg == flag || strings.HasPrefix(arg, flag+"=") {
			return true
		}
	}
	return false
}

// IsCompileCommandWithArgs checks if the args slice represents a compile command.
// This is preferred over IsCompileCommand when you have the args as a slice,
// as it correctly handles tool paths with spaces (common on Windows).
func IsCompileCommandWithArgs(args []string) bool {
	if len(args) == 0 {
		return false
	}

	// Check if the tool path is the compile tool
	if !isCompileTool(args[0]) {
		return false
	}

	// Verify it has the expected compile command flags
	requiredFlags := []string{"-o", "-p", "-buildid"}
	for _, flag := range requiredFlags {
		if !hasFlag(args, flag) {
			return false
		}
	}

	return true
}

// IsLinkCommandWithArgs checks if the args slice represents a link command.
func IsLinkCommandWithArgs(args []string) bool {
	if len(args) == 0 {
		return false
	}

	// Check if the tool path is the link tool
	if !isLinkTool(args[0]) {
		return false
	}

	// Verify it has the expected link command flags
	requiredFlags := []string{"-o", "-buildid", "-importcfg"}
	for _, flag := range requiredFlags {
		if !hasFlag(args, flag) {
			return false
		}
	}

	return true
}

// isCgoCommand checks if the line is a cgo tool invocation with -objdir and -importpath flags.
func IsCgoCommand(line string) bool {
	return strings.Contains(line, "cgo") &&
		strings.Contains(line, "-objdir") &&
		strings.Contains(line, "-importpath") &&
		!strings.Contains(line, "-dynimport")
}

// SplitGoflags splits a GOFLAGS value into tokens like the go command does
// (https://cs.opensource.google/go/go/+/master:src/cmd/internal/quoted/quoted.go)
//
// space-separated, but a token starting with a quote runs to the matching close quote.
// Quotes are kept so tokens re-join verbatim.
func SplitGoflags(goflags string) []string {
	isSpace := func(c byte) bool {
		return c == ' ' || c == '\t' || c == '\n' || c == '\r'
	}
	var tokens []string
	i := 0
	for i < len(goflags) {
		for i < len(goflags) && isSpace(goflags[i]) {
			i++
		}
		if i >= len(goflags) {
			break
		}
		start := i
		if q := goflags[i]; q == '\'' || q == '"' {
			i++
			for i < len(goflags) && goflags[i] != q {
				i++
			}
			if i < len(goflags) {
				i++ // include the closing quote
			}
		} else {
			for i < len(goflags) && !isSpace(goflags[i]) {
				i++
			}
		}
		tokens = append(tokens, goflags[start:i])
	}
	return tokens
}

// GoEnvGoflags returns the GOFLAGS value that the go command reads from its
// environment file, the one `go env -w GOFLAGS=...` writes. It returns the
// empty string when GOFLAGS is not set there or the go command fails.
//
// The go command uses this value only when the GOFLAGS variable is empty, so
// the variable alone does not show the flags of a build. The -json flag is
// passed on purpose: a -json entry in GOFLAGS applies to go env as well and
// would change the output format.
func GoEnvGoflags(ctx context.Context) string {
	out, err := exec.CommandContext(ctx, "go", "env", "-json", "GOFLAGS").Output()
	if err != nil {
		return ""
	}
	var env struct {
		GOFLAGS string `json:"GOFLAGS"`
	}
	if err = json.Unmarshal(out, &env); err != nil {
		return ""
	}
	return strings.TrimSpace(env.GOFLAGS)
}

// StripToolexecFromGoflags returns goflags without any -toolexec entry. In
// drop-in mode the go commands otelc spawns would inherit the flag and
// recursively re-invoke otelc; stripping it lets each command choose its
// children's toolexec: none for setup discovery, an explicit CLI flag for
// `otelc go build`, and nested mode, which instruments compiles, during
// instrumentation.
func StripToolexecFromGoflags(goflags string) string {
	return filterGoflags(goflags, func(unquoted string) bool {
		return unquoted == "-toolexec" || strings.HasPrefix(unquoted, "-toolexec=") ||
			unquoted == "--toolexec" || strings.HasPrefix(unquoted, "--toolexec=")
	})
}

// StripJSONFromGoflags returns goflags without any -json entry, and whether the
// last one turned JSON output on. otelc reads the text output of the go
// commands it runs for itself, such as go list -f, go env and the build plan of
// go build -n, and -json makes the go command print JSON instead. A -json entry
// with a value that is not a boolean is kept, so the go command reports it.
func StripJSONFromGoflags(goflags string) (string, bool) {
	jsonOutput := false
	stripped := filterGoflags(goflags, func(unquoted string) bool {
		name, value, hasValue := strings.Cut(unquoted, "=")
		if name != "-json" && name != "--json" {
			return false
		}
		enabled := true
		if hasValue {
			var err error
			if enabled, err = strconv.ParseBool(value); err != nil {
				return false
			}
		}
		jsonOutput = enabled
		return true
	})
	return stripped, jsonOutput
}

// StripModfileFromGoflags returns goflags without any -modfile entry, and the
// value of the last one, which the go command uses.
//
//nolint:revive // if we add named returns then nonamedreturns will complain
func StripModfileFromGoflags(goflags string) (string, string) {
	modfile := ""
	stripped := filterGoflags(goflags, func(unquoted string) bool {
		name, value, ok := strings.Cut(unquoted, "=")
		if !ok || (name != "-modfile" && name != "--modfile") {
			return false
		}
		modfile = value
		return true
	})
	return stripped, modfile
}

// HasPackagePattern reports whether a per-package flag value starts with a
// package pattern, following cmd/go/internal/load.(*PerPackageFlag).set.
// A value without a pattern applies only to the go command's command-line packages.
func HasPackagePattern(value string) bool {
	value = strings.TrimSpace(value)
	return value != "" && !strings.HasPrefix(value, "-")
}

// StripUnpatternedGcflagsFromGoflags returns goflags without -gcflags entries
// that apply only to the go command's command-line packages.
func StripUnpatternedGcflagsFromGoflags(goflags string) string {
	return filterGoflags(goflags, func(unquoted string) bool {
		name, value, ok := strings.Cut(unquoted, "=")
		return ok && (name == "-gcflags" || name == "--gcflags") && !HasPackagePattern(value)
	})
}

// filterGoflags returns goflags without the tokens drop reports. drop sees each
// token with its surrounding quotes removed; kept tokens are joined verbatim.
func filterGoflags(goflags string, drop func(unquoted string) bool) string {
	tokens := SplitGoflags(goflags)
	kept := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if drop(UnquoteGoflagsToken(token)) {
			continue
		}
		kept = append(kept, token)
	}
	return strings.Join(kept, " ")
}

// quotedTokenMinLen is the shortest GOFLAGS token that can hold a surrounding
// quote pair: one opening quote and one closing quote.
const quotedTokenMinLen = 2

// UnquoteGoflagsToken removes one pair of surrounding matching quotes from a
// GOFLAGS token, mirroring how the go command interprets it before acting on
// the flag. A token without a matching surrounding quote pair is returned
// unchanged. The token should already have been produced by SplitGoflags.
func UnquoteGoflagsToken(token string) string {
	if len(token) >= quotedTokenMinLen {
		if q := token[0]; (q == '\'' || q == '"') && token[len(token)-1] == q {
			return token[1 : len(token)-1]
		}
	}
	return token
}

// QuoteGoflagsToken quotes a token for inclusion in a GOFLAGS value so that
// cmd/internal/quoted.Split reads it back as a single field. Split only treats
// a quote as opening a quoted field when it is the first byte of that field,
// and performs no unescaping, so quotes further inside a token are literal and
// need no quoting. A token is therefore quoted only when it contains
// whitespace, or when it starts with a quote that would otherwise be read as an
// opening delimiter; it is then wrapped in whichever of ' or " does not appear
// in it. A token needing quotes that already contains both characters can't be
// represented and returns an error.
func QuoteGoflagsToken(token string) (string, error) {
	if !strings.ContainsAny(token, " \t\n\r") &&
		!strings.HasPrefix(token, "'") && !strings.HasPrefix(token, `"`) {
		return token, nil
	}
	hasSingleQuote := strings.ContainsRune(token, '\'')
	hasDoubleQuote := strings.ContainsRune(token, '"')
	switch {
	case !hasSingleQuote:
		return "'" + token + "'", nil
	case !hasDoubleQuote:
		return "\"" + token + "\"", nil
	default:
		return "", ex.Newf("cannot quote token containing both single and double quotes: %q", token)
	}
}

// BuildToolexecFlag returns the -toolexec flag that points the go command at
// the given executable in toolexec mode. execPath is quoted when it needs to be,
// because cmd/go splits the flag's value with cmd/internal/quoted.Split, so an
// unquoted path containing a space would be read as a path plus extra arguments.
func BuildToolexecFlag(execPath string) (string, error) {
	quotedPath, err := QuoteGoflagsToken(execPath)
	if err != nil {
		return "", ex.Wrapf(err, "quoting otelc executable path for -toolexec")
	}
	return "-toolexec=" + quotedPath + " toolexec", nil
}

// FindFlagValue finds the value of a flag in the command line.
func FindFlagValue(cmd []string, flag string) string {
	flagWithValue := flag + "="
	for i, v := range cmd {
		if v == flag {
			if i+1 < len(cmd) {
				return cmd[i+1]
			}
			return ""
		}
		if suffix, ok := strings.CutPrefix(v, flagWithValue); ok {
			return suffix
		}
	}
	return ""
}

// SplitCompileCmds splits the command line by space, but keep the quoted part
// as a whole. For example, "a b" c will be split into ["a b", "c"].
func SplitCompileCmds(input string) []string {
	var args []string
	var inQuotes bool
	var arg strings.Builder

	for i := range len(input) {
		c := input[i]

		if c == '"' {
			inQuotes = !inQuotes
			continue
		}

		if c == ' ' && !inQuotes {
			if arg.Len() > 0 {
				args = append(args, arg.String())
				arg.Reset()
			}
			continue
		}

		err := arg.WriteByte(c)
		if err != nil {
			ex.Fatal(err)
		}
	}

	if arg.Len() > 0 {
		args = append(args, arg.String())
	}

	// Handle unquoted Windows paths with spaces (e.g., from go build -x -n output)
	// These look like: C:/Program Files/Go/pkg/tool/windows_amd64/compile.exe
	// which gets incorrectly split into ["C:/Program", "Files/Go/pkg/tool/windows_amd64/compile.exe", ...]
	args = mergeWindowsPathsWithSpaces(args)

	// Fix the escaped backslashes on Windows
	if IsWindows() {
		for i, arg := range args {
			args[i] = strings.ReplaceAll(arg, `\\`, `\`)
		}
	}
	return args
}

const (
	minWindowsDrivePrefixLength = 3
	minWindowsPathMergeLength   = 2
)

// isWindowsDrivePrefix checks if arg looks like the start of a Windows path (e.g., "C:/Program")
func isWindowsDrivePrefix(arg string) bool {
	if len(arg) < minWindowsDrivePrefixLength {
		return false
	}
	// Check for X:/ or X:\ pattern where X is a letter
	firstChar := arg[0]
	isLetter := (firstChar >= 'A' && firstChar <= 'Z') || (firstChar >= 'a' && firstChar <= 'z')
	return isLetter && arg[1] == ':' && (arg[2] == '/' || arg[2] == '\\')
}

// mergeWindowsPathsWithSpaces merges split Windows paths that contain spaces.
// For example, ["C:/Program", "Files/Go/pkg/tool/windows_amd64/compile.exe", "-o", ...]
// becomes ["C:/Program Files/Go/pkg/tool/windows_amd64/compile.exe", "-o", ...]
func mergeWindowsPathsWithSpaces(args []string) []string {
	if len(args) < minWindowsPathMergeLength {
		return args
	}

	// Only process if first arg looks like a Windows drive prefix without .exe
	if !isWindowsDrivePrefix(args[0]) || strings.HasSuffix(strings.ToLower(args[0]), ".exe") {
		return args
	}

	// Find where the executable path ends (look for .exe suffix)
	mergeEnd := -1
	for i := 1; i < len(args); i++ {
		// Stop if we hit a flag
		if strings.HasPrefix(args[i], "-") {
			break
		}
		if strings.HasSuffix(strings.ToLower(args[i]), ".exe") {
			mergeEnd = i
			break
		}
	}

	if mergeEnd == -1 {
		return args
	}

	// Merge args[0] through args[mergeEnd] into a single path
	merged := strings.Join(args[:mergeEnd+1], " ")
	result := make([]string, 0, len(args)-mergeEnd)
	result = append(result, merged)
	result = append(result, args[mergeEnd+1:]...)
	return result
}

func IsGoFile(path string) bool {
	return strings.HasSuffix(strings.ToLower(path), ".go")
}

// IsTestBuild reports whether a compile invocation is part of a `go test` run.
// The Go toolchain only ever feeds these inputs to the compiler while building
// a test binary: a package augmented with its in-package _test.go files, the
// external xxx_test package (whose sources are also _test.go files), and the
// generated _testmain.go runner. None of them appear in a normal `go build`,
// so their presence in the source set is the signal. There is no dedicated
// "is test" compiler flag (verified against the toolchain), so the source set
// is the only thing to key on.
//
// ponytail: known gap, no fix possible at compile granularity. A package whose
// tests live only in an external xxx_test package (no in-package _test.go) is
// compiled once and shared between normal and test builds (the toolchain emits
// no test-only variant of it), so is_test cannot gate that package's production
// code. The external xxx_test package and any in-package _test.go files are
// still detected.
func IsTestBuild(sources []string) bool {
	for _, src := range sources {
		base := filepath.Base(src)
		if base == "_testmain.go" || strings.HasSuffix(base, "_test.go") {
			return true
		}
	}
	return false
}

func NewFileScanner(file *os.File, size int) (*bufio.Scanner, error) {
	if _, err := file.Seek(0, 0); err != nil {
		return nil, ex.Wrapf(err, "failed to seek file")
	}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, size), size)
	return scanner, nil
}

// ActiveBuildTags returns the build tags of the current go build.
func ActiveBuildTags() []string {
	return UserBuildTags(SplitGoflags(os.Getenv("GOFLAGS")), GetBuildFlags())
}

// IsBuildFlagWithValue reports whether a Go build flag consumes a separate value.
func IsBuildFlagWithValue(name string) bool {
	if strings.Contains(name, "=") {
		return false
	}
	if strings.HasPrefix(name, "--") {
		name = name[1:]
	}
	switch name {
	case "-C", "-o", "-p", "-covermode", "-coverpkg",
		"-asmflags", "-buildmode", "-compiler",
		"-debug-actiongraph", "-debug-runtime-trace", "-debug-trace",
		"-gccgoflags", "-gcflags", "-installsuffix", "-ldflags",
		"-mod", "-modfile", "-overlay", "-pgo", "-pkgdir",
		"-tags", "-toolexec":
		return true
	default:
		return false
	}
}

// BuildContext applies the build's user and sanitizer flags to build.Default.
func BuildContext(goflags, flags []string) build.Context {
	const (
		raceTag = "race"
		msanTag = "msan"
		asanTag = "asan"
	)
	bctx := build.Default
	bctx.BuildTags = UserBuildTags(goflags, flags)
	bctx.ToolTags = slices.DeleteFunc(slices.Clone(bctx.ToolTags), func(tag string) bool {
		return tag == raceTag || tag == msanTag || tag == asanTag
	})
	enabled := map[string]bool{}
	unquoted := make([]string, len(goflags))
	for i, flag := range goflags {
		unquoted[i] = UnquoteGoflagsToken(flag)
	}
	allFlags := slices.Concat(unquoted, flags)
	for i := 0; i < len(allFlags); i++ {
		flag := allFlags[i]
		if IsBuildFlagWithValue(flag) {
			i++
			continue
		}
		name, value, hasValue := strings.Cut(flag, "=")
		name = strings.TrimPrefix(name, "-")
		name = strings.TrimPrefix(name, "-")
		if name != raceTag && name != msanTag && name != asanTag {
			continue
		}
		if !hasValue {
			enabled[name] = true
		} else if v, err := strconv.ParseBool(value); err == nil {
			enabled[name] = v
		}
	}
	for _, tag := range []string{raceTag, msanTag, asanTag} {
		if enabled[tag] {
			bctx.ToolTags = append(bctx.ToolTags, tag)
		}
	}
	return bctx
}

// UserBuildTags returns the build tags of the effective -tags flag. Flags from
// buildFlags (the command line) override GOFLAGS, as they do in the go command.
// A GOFLAGS token may be quoted as a whole, as in GOFLAGS="'-tags=a b'".
func UserBuildTags(goflags, buildFlags []string) []string {
	unquoted := make([]string, len(goflags))
	for i, token := range goflags {
		unquoted[i] = UnquoteGoflagsToken(token)
	}
	value, found := lastTagsValue(unquoted)
	if v, ok := lastTagsValue(buildFlags); ok {
		value, found = v, true
	}
	if !found {
		return nil
	}
	return strings.FieldsFunc(strings.Trim(value, `"'`), func(r rune) bool {
		return r == ',' || r == ' '
	})
}

func lastTagsValue(flags []string) (string, bool) {
	value, found := "", false
	for i := 0; i < len(flags); i++ {
		flag := flags[i]
		if strings.HasPrefix(flag, "--") {
			flag = flag[1:]
		}
		switch {
		case flag == "-tags" && i+1 < len(flags):
			value, found = flags[i+1], true
			i++
		case strings.HasPrefix(flag, "-tags="):
			value, found = strings.TrimPrefix(flag, "-tags="), true
		}
	}
	return value, found
}
