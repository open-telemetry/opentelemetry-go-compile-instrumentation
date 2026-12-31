// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"path/filepath"
	"strings"

	"go.opentelemetry.io/otelc/tool/internal/pkgload"
	"go.opentelemetry.io/otelc/tool/util"
)

// ArgKind represents the semantic category of a command-line argument.
type ArgKind int

const (
	// ArgTarget represents a package pattern or file target (e.g., "./...", "main.go").
	ArgTarget ArgKind = iota

	// ArgBuildFlag represents a recognized Go build/command flag (e.g., "-tags=foo", "-race").
	ArgBuildFlag

	// ArgBuildFlagValue represents the separated value argument for an ArgBuildFlag.
	ArgBuildFlagValue

	// ArgTestFlag represents a recognized go test flag (e.g., "-run", "-test.run", "-v").
	ArgTestFlag

	// ArgTestFlagValue represents the separated value argument for an ArgTestFlag.
	ArgTestFlagValue

	// ArgTestDelimiter represents "--", "-args", or "--args" in go test.
	ArgTestDelimiter

	// ArgTestBinary represents test-binary arguments (tokens following a test delimiter,
	// or unknown/custom test flags and their values/positionals).
	ArgTestBinary

	// ArgFlagTerminator represents "--" in go build / go install / go run.
	ArgFlagTerminator

	// ArgRunFlag represents a go run flag that go build does not accept (-exec).
	ArgRunFlag

	// ArgRunFlagValue represents the separated value argument for an ArgRunFlag.
	ArgRunFlagValue

	// ArgProgramArg represents an argument that go run passes to the program.
	ArgProgramArg
)

// ClassifiedArg contains the classification metadata for a single command-line argument token.
type ClassifiedArg struct {
	Index    int
	Raw      string
	Kind     ArgKind
	FlagName string // normalized single-dash name, e.g. "-tags", "-run", "-test.run"
	HasValue bool   // whether joined =value was present
	Value    string // value from joined =value or separate token
}

// isBuildFlagWithValue reports whether name is a Go build flag that accepts a value.
func isBuildFlagWithValue(name string) bool {
	return pkgload.IsBuildFlagWithValue(name)
}

// isBuildBoolFlag reports whether name is a Go build boolean flag. -buildvcs
// also accepts "auto", but only in the joined -buildvcs=auto form: cmd/go
// marks it as a boolean flag, so a separate next token is a package.
func isBuildBoolFlag(name string) bool {
	switch name {
	case "-a", "-n", "-v", "-x", "-race", "-msan",
		"-asan", "-cover", "-trimpath", "-work", "-linkshared", "-json",
		"-buildvcs", "-modcacherw":
		return true
	default:
		return false
	}
}

// isTestFlagWithValue reports whether name is a go test flag that accepts a value.
func isTestFlagWithValue(name string) bool {
	switch name {
	case "-bench", "-benchtime", "-blockprofile", "-blockprofilerate",
		"-count", "-coverprofile", "-cpu", "-cpuprofile", "-exec",
		"-fuzz", "-fuzzminimizetime", "-fuzztime", "-list",
		"-memprofile", "-memprofilerate", "-mutexprofile",
		"-mutexprofilefraction", "-outputdir", "-parallel",
		"-run", "-shuffle", "-skip", "-timeout", "-trace", "-vet":
		return true
	default:
		return false
	}
}

// isTestBoolFlag reports whether name is a go test boolean flag distinct from buildBoolFlags.
func isTestBoolFlag(name string) bool {
	switch name {
	case "-artifacts", "-benchmem", "-c", "-failfast", "-fullpath", "-short":
		return true
	default:
		return false
	}
}

// isTestAliasFlagWithValue reports whether name is a supported -test.<name> alias taking a value.
// Derived from cmd/go/internal/test/flagdefs.go:passFlagToTest.
func isTestAliasFlagWithValue(name string) bool {
	switch name {
	case "-test.bench", "-test.benchtime", "-test.blockprofile", "-test.blockprofilerate",
		"-test.count", "-test.coverprofile", "-test.cpu", "-test.cpuprofile",
		"-test.fuzz", "-test.fuzzminimizetime", "-test.fuzztime", "-test.list",
		"-test.memprofile", "-test.memprofilerate", "-test.mutexprofile",
		"-test.mutexprofilefraction", "-test.outputdir", "-test.parallel",
		"-test.run", "-test.shuffle", "-test.skip", "-test.timeout", "-test.trace":
		return true
	default:
		return false
	}
}

// isTestAliasBoolFlag reports whether name is a supported -test.<name> boolean alias.
// Derived from cmd/go/internal/test/flagdefs.go:passFlagToTest.
func isTestAliasBoolFlag(name string) bool {
	switch name {
	case "-test.artifacts", "-test.benchmem", "-test.failfast",
		"-test.fullpath", "-test.short", "-test.v":
		return true
	default:
		return false
	}
}

// isBuildContextFlagWithValue reports whether name affects the build context and takes a value.
func isBuildContextFlagWithValue(name string) bool {
	switch name {
	case "-C", flagOverlay, "-tags", flagMod, flagModfile, flagGcflags, flagCovermode, flagCoverpkg:
		return true
	default:
		return false
	}
}

// isBuildContextBoolFlag reports whether name is a boolean flag affecting the build context.
func isBuildContextBoolFlag(name string) bool {
	switch name {
	case "-race", "-msan", "-cover", "-asan", "-trimpath":
		return true
	default:
		return false
	}
}

// forwardRulePathFlags returns a copy of flags suitable for packages.Load calls
// whose Dir is overridden to a module root: -C/--C flags are stripped, and
// relative -overlay/-modfile paths are resolved against the -C build directory
// (or cwd when -C is unset).
func forwardRulePathFlags(flags []string) ([]string, error) {
	if len(flags) == 0 {
		return nil, nil
	}
	baseDir, err := buildCommandDir(flags)
	if err != nil {
		return nil, err
	}
	resolveRel := func(val string) string {
		if val != "" && !filepath.IsAbs(val) {
			return filepath.Join(baseDir, val)
		}
		return val
	}

	out := make([]string, 0, len(flags))
	for _, a := range classifyArgs(subcmdBuild, flags) {
		switch {
		case a.FlagName == "-C" && (a.Kind == ArgBuildFlag || a.Kind == ArgBuildFlagValue):
			continue
		case a.Kind == ArgBuildFlagValue && (a.FlagName == flagOverlay || a.FlagName == flagModfile):
			out = append(out, resolveRel(a.Raw))
		case a.Kind == ArgBuildFlag && a.HasValue && (a.FlagName == flagOverlay || a.FlagName == flagModfile):
			name, _, _ := strings.Cut(a.Raw, "=")
			out = append(out, name+"="+resolveRel(a.Value))
		default:
			out = append(out, a.Raw)
		}
	}
	return out, nil
}

// flagName returns the flag name of arg in single-dash form, without a joined value.
func flagName(arg string) string {
	name, _, _ := strings.Cut(arg, "=")
	if strings.HasPrefix(name, "--") {
		return name[1:]
	}
	return name
}

// isTestDelimiter reports whether arg is an explicit go test delimiter.
func isTestDelimiter(arg string) bool {
	return arg == delimiterDashDash || arg == flagArgs || arg == flagArgsDashDash
}

// takesValue reports whether a flag name requires an argument value.
func takesValue(name string) bool {
	return isBuildFlagWithValue(name) || isTestFlagWithValue(name) || isTestAliasFlagWithValue(name)
}

type flagToken struct {
	normName string
	hasValue bool
	value    string
}

func classifyValueFlag(
	args []string,
	i int,
	tok flagToken,
	isTest bool,
) (int, []ClassifiedArg) {
	flagKind := ArgBuildFlag
	valKind := ArgBuildFlagValue
	if isTest {
		flagKind = ArgTestFlag
		valKind = ArgTestFlagValue
	}
	if tok.hasValue {
		return 1, []ClassifiedArg{{
			Index:    i,
			Raw:      args[i],
			Kind:     flagKind,
			FlagName: tok.normName,
			HasValue: true,
			Value:    tok.value,
		}}
	}
	res := []ClassifiedArg{{
		Index:    i,
		Raw:      args[i],
		Kind:     flagKind,
		FlagName: tok.normName,
		HasValue: false,
	}}
	if i+1 < len(args) {
		res = append(res, ClassifiedArg{
			Index:    i + 1,
			Raw:      args[i+1],
			Kind:     valKind,
			FlagName: tok.normName,
			Value:    args[i+1],
		})
	}
	return len(res), res
}

type testArgState struct {
	packageListStarted bool
	pkgDiscoveryClosed bool
	testArgsFinalized  bool
}

func classifyBuildFlagToken(args []string, i int) (int, []ClassifiedArg) {
	arg := args[i]
	rawName, value, hasValue := strings.Cut(arg, "=")
	tok := flagToken{
		normName: flagName(rawName),
		hasValue: hasValue,
		value:    value,
	}

	if isBuildFlagWithValue(tok.normName) {
		return classifyValueFlag(args, i, tok, false)
	}
	return 1, []ClassifiedArg{{
		Index:    i,
		Raw:      arg,
		Kind:     ArgBuildFlag,
		FlagName: tok.normName,
		HasValue: tok.hasValue,
		Value:    tok.value,
	}}
}

func classifyTestFlagToken(
	args []string,
	i int,
	state *testArgState,
) (int, []ClassifiedArg, bool, string) {
	arg := args[i]
	rawName, value, hasValue := strings.Cut(arg, "=")
	tok := flagToken{
		normName: flagName(rawName),
		hasValue: hasValue,
		value:    value,
	}

	if isBuildFlagWithValue(tok.normName) {
		c, it := classifyValueFlag(args, i, tok, false)
		return c, it, false, ""
	}
	if isBuildBoolFlag(tok.normName) {
		return 1, []ClassifiedArg{{
			Index:    i,
			Raw:      arg,
			Kind:     ArgBuildFlag,
			FlagName: tok.normName,
			HasValue: tok.hasValue,
			Value:    tok.value,
		}}, false, ""
	}
	if isTestFlagWithValue(tok.normName) || isTestAliasFlagWithValue(tok.normName) {
		c, it := classifyValueFlag(args, i, tok, true)
		return c, it, false, ""
	}
	if isTestBoolFlag(tok.normName) || isTestAliasBoolFlag(tok.normName) {
		return 1, []ClassifiedArg{{
			Index:    i,
			Raw:      arg,
			Kind:     ArgTestFlag,
			FlagName: tok.normName,
			HasValue: tok.hasValue,
			Value:    tok.value,
		}}, false, ""
	}

	// Unknown / custom flag: closes the package list region.
	state.pkgDiscoveryClosed = true
	item := ClassifiedArg{
		Index:    i,
		Raw:      arg,
		Kind:     ArgTestBinary,
		FlagName: tok.normName,
		HasValue: tok.hasValue,
		Value:    tok.value,
	}
	return 1, []ClassifiedArg{item}, !tok.hasValue, tok.normName
}

func classifyPositionalTestArg(
	arg string,
	i int,
	state *testArgState,
	wasAfterUnknown bool,
	unknownName string,
) ClassifiedArg {
	if state.pkgDiscoveryClosed {
		if wasAfterUnknown {
			// Optimistically treated as the separated value for the preceding unknown flag.
			return ClassifiedArg{
				Index:    i,
				Raw:      arg,
				Kind:     ArgTestBinary,
				FlagName: unknownName,
				Value:    arg,
			}
		}

		// Definitive positional test argument. All remaining tokens become ArgTestBinary.
		state.testArgsFinalized = true
		return ClassifiedArg{
			Index: i,
			Raw:   arg,
			Kind:  ArgTestBinary,
		}
	}

	// Establishing or adding to the package list.
	state.packageListStarted = true
	return ClassifiedArg{
		Index: i,
		Raw:   arg,
		Kind:  ArgTarget,
	}
}

func classifyBuildArgs(args []string) []ClassifiedArg {
	classified := make([]ClassifiedArg, 0, len(args))
	flagParsingClosed := false

	for i := 0; i < len(args); {
		arg := args[i]
		if flagParsingClosed {
			classified = append(classified, ClassifiedArg{
				Index: i,
				Raw:   arg,
				Kind:  ArgTarget,
			})
			i++
			continue
		}

		if arg == delimiterDashDash {
			classified = append(classified, ClassifiedArg{
				Index: i,
				Raw:   arg,
				Kind:  ArgFlagTerminator,
			})
			flagParsingClosed = true
			i++
			continue
		}

		if strings.HasPrefix(arg, "-") {
			consumed, items := classifyBuildFlagToken(args, i)
			classified = append(classified, items...)
			i += consumed
			continue
		}

		classified = append(classified, ClassifiedArg{
			Index: i,
			Raw:   arg,
			Kind:  ArgTarget,
		})
		i++
	}

	return classified
}

func classifyTestArgs(args []string) []ClassifiedArg {
	classified := make([]ClassifiedArg, 0, len(args))
	var testState testArgState
	afterUnknownFlagWithoutValue := false
	unknownFlagName := ""

	for i := 0; i < len(args); {
		arg := args[i]
		wasAfterUnknown := afterUnknownFlagWithoutValue
		lastUnknownName := unknownFlagName
		afterUnknownFlagWithoutValue = false
		unknownFlagName = ""

		if testState.testArgsFinalized {
			classified = append(classified, ClassifiedArg{
				Index: i,
				Raw:   arg,
				Kind:  ArgTestBinary,
			})
			i++
			continue
		}

		if isTestDelimiter(arg) {
			classified = append(classified, ClassifiedArg{
				Index: i,
				Raw:   arg,
				Kind:  ArgTestDelimiter,
			})
			testState.testArgsFinalized = true
			i++
			continue
		}

		if strings.HasPrefix(arg, "-") {
			// cmd/go ends an established package list at any flag. A later
			// positional starts the test binary's argument tail.
			if testState.packageListStarted {
				testState.pkgDiscoveryClosed = true
			}
			consumed, items, unjoinedUnknown, name := classifyTestFlagToken(
				args, i, &testState,
			)
			classified = append(classified, items...)
			afterUnknownFlagWithoutValue = unjoinedUnknown
			unknownFlagName = name
			i += consumed
			continue
		}

		classified = append(classified, classifyPositionalTestArg(
			arg, i, &testState, wasAfterUnknown, lastUnknownName,
		))
		i++
	}

	return classified
}

// classifyRunFlagToken classifies the flag at args[i] of a go run command line.
// -exec is the only flag that go run adds to the build flags.
func classifyRunFlagToken(args []string, i int) (int, []ClassifiedArg) {
	if flagName(args[i]) != flagExec {
		return classifyBuildFlagToken(args, i)
	}
	_, value, hasValue := strings.Cut(args[i], "=")
	tok := flagToken{normName: flagExec, hasValue: hasValue, value: value}
	consumed, items := classifyValueFlag(args, i, tok, false)
	items[0].Kind = ArgRunFlag
	if len(items) > 1 {
		items[1].Kind = ArgRunFlagValue
	}
	return consumed, items
}

// classifyRunArgs follows `go run [build flags] [-exec xprog] package [arguments...]`.
// The flags end at the first non-flag argument or after "--". The package is
// that argument, or every .go file in a row from there. Everything after the
// package belongs to the program, flags included.
func classifyRunArgs(args []string) []ClassifiedArg {
	classified := make([]ClassifiedArg, 0, len(args))
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		if args[i] == delimiterDashDash {
			classified = append(classified, ClassifiedArg{Index: i, Raw: args[i], Kind: ArgFlagTerminator})
			i++
			break
		}
		consumed, items := classifyRunFlagToken(args, i)
		classified = append(classified, items...)
		i += consumed
	}

	end := i
	for end < len(args) && strings.HasSuffix(args[end], ".go") {
		end++
	}
	if end == i && i < len(args) {
		end++
	}
	for ; i < len(args); i++ {
		kind := ArgProgramArg
		if i < end {
			kind = ArgTarget
		}
		classified = append(classified, ClassifiedArg{Index: i, Raw: args[i], Kind: kind})
	}
	return classified
}

// classifyArgs scans args and classifies each token according to Go command and subcommand semantics.
// It is non-validating: it preserves tokens as-is and lets cmd/go produce canonical validation errors.
func classifyArgs(subcommand string, args []string) []ClassifiedArg {
	if subcommand == subcmdTest {
		return classifyTestArgs(args)
	}
	if subcommand == subcmdRun {
		return classifyRunArgs(args)
	}
	return classifyBuildArgs(args)
}

func stripOverlayFlags(subcommand string, args []string) []string {
	classified := classifyArgs(subcommand, args)
	out := make([]string, 0, len(args))
	for _, a := range classified {
		if a.FlagName == flagOverlay && (a.Kind == ArgBuildFlag || a.Kind == ArgBuildFlagValue) {
			continue
		}
		out = append(out, a.Raw)
	}
	return out
}

type overlayFlag struct {
	path    string
	baseDir string
}

func effectiveOverlayFlag(subcommand string, args []string, goflags string) overlayFlag {
	tokens := util.SplitGoflags(goflags)
	for i, token := range tokens {
		tokens[i] = util.UnquoteGoflagsToken(token)
	}
	val := lastOverlayFlagValue(subcmdBuild, tokens)
	if cliVal, set := lastOverlayFlagValueWithSet(subcommand, args); set {
		val = cliVal
	}
	if val == "" {
		return overlayFlag{}
	}
	baseDir := buildDir(subcommand, args)
	if baseDir != "" && !filepath.IsAbs(val) {
		return overlayFlag{path: filepath.Join(baseDir, val), baseDir: baseDir}
	}
	return overlayFlag{path: val, baseDir: baseDir}
}

func lastOverlayFlagValue(subcommand string, args []string) string {
	val, _ := lastOverlayFlagValueWithSet(subcommand, args)
	return val
}

func lastOverlayFlagValueWithSet(subcommand string, args []string) (string, bool) {
	classified := classifyArgs(subcommand, args)
	var (
		val string
		set bool
	)
	for _, a := range classified {
		if a.FlagName != flagOverlay {
			continue
		}
		if a.Kind == ArgBuildFlag && a.HasValue {
			val, set = a.Value, true
		} else if a.Kind == ArgBuildFlagValue {
			val, set = a.Raw, true
		}
	}
	return val, set
}
