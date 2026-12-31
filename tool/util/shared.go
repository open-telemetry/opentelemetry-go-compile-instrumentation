// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otelc/tool/ex"
	"golang.org/x/mod/semver"
)

const (
	EnvOtelcWorkDir = "OTELC_WORK_DIR"
	// EnvOtelcInvocationDir holds one build's extracted bundle, metadata,
	// import tracking files, runtime packages, and session.
	// otelc sets it for the go command of a build that runs after it
	// released the build lock, so the next build's setup cannot change them.
	// When it is unset, these files are in the build temp directory.
	EnvOtelcInvocationDir = "OTELC_INVOCATION_DIR"
	EnvOtelcRules         = "OTELC_RULES"
	EnvOtelcExtraRules    = "OTELC_EXTRA_RULES"
	EnvOtelcBuildFlags    = "OTELC_BUILD_FLAGS"
	// EnvOtelcStats enables per-toolexec timing stats when set to "1".
	// Set automatically when --stats is used; propagated to child processes.
	EnvOtelcStats = "OTELC_STATS"
	// EnvOtelcDebug enables debug-level logging when set to "1".
	// Set automatically when --debug is used; propagated to child processes.
	EnvOtelcDebug = "OTELC_DEBUG"
	// EnvOtelcNestedToolexec marks toolexec invocations spawned by a go
	// command otelc itself ran (e.g. `go list -export`).
	EnvOtelcNestedToolexec = "OTELC_NESTED_TOOLEXEC"
	// EnvOtelcHeldBuildLocks lists the build lock files that a parent otelc
	// invocation holds, as a JSON array of paths. otelc sets it for
	// the go command it runs, so an otelc invocation started under that
	// command (for example from a test) does not wait for its own parent.
	EnvOtelcHeldBuildLocks = "OTELC_HELD_BUILD_LOCKS"
	// EnvOtelcParentWorkDirs lists the work dirs of the parent otelc
	// invocations, in the format of EnvOtelcHeldBuildLocks. An otelc
	// invocation that uses one of them fails, because it would overwrite the
	// .otelc-build of that parent.
	EnvOtelcParentWorkDirs = "OTELC_PARENT_WORK_DIRS"
	// EnvOtelcNestedResolving lists, outermost first, the compiles waiting on
	// a nested build to resolve an import a rule added, as comma-separated
	// "package>added import" entries. Import paths cannot contain "," or ">",
	// so the entries need no escaping.
	EnvOtelcNestedResolving = "OTELC_NESTED_RESOLVING"
	// EnvOtelcSessionDir names the session directory the outermost otelc
	// build owns and every otelc process under it inherits: its toolexec
	// processes, nested go commands, and nested otelc builds such as the
	// ones a test binary runs. It holds the export memo and the load slots.
	// SessionOff disables both.
	EnvOtelcSessionDir = "OTELC_SESSION_DIR"
	// EnvOtelcMaxParallelLoads bounds how many heavy package loads otelc
	// processes of one session run at once. A positive integer sets the
	// bound, 0 removes it, and anything else falls back to runtime.NumCPU().
	EnvOtelcMaxParallelLoads = "OTELC_MAX_PARALLEL_LOADS"
	// EnvOtelcBuildServer carries the address of the in-memory build server
	// started by `otelc go` ("unix:<path>" or "tcp:<host:port>").
	EnvOtelcBuildServer = "OTELC_BUILD_SERVER"
	// OtelcBuildServerOff disables the build server for this build and nested builds.
	OtelcBuildServerOff = "off"
	// EnvOtelcBuildServerAuth carries the bearer secret required by a TCP
	// build server listener.
	EnvOtelcBuildServerAuth = "OTELC_BUILD_SERVER_AUTH"
	// EnvOtelcBuildServerDir carries the cleaned invocation directory that owns
	// the build server, so a toolexec running against a different invocation
	// directory ignores an inherited server.
	EnvOtelcBuildServerDir = "OTELC_BUILD_SERVER_DIR"
	// EnvOtelcBuildDeadline carries the absolute deadline (RFC 3339, nanosecond
	// precision) that --timeout/OTELC_BUILD_TIMEOUT computed for the whole
	// build, set once by the outermost `otelc go` and inherited by every
	// process under it: the go command it runs, the toolexec processes that
	// spawns, and any nested otelc build. Carrying an absolute deadline
	// rather than a duration means a nested build shares the outer build's
	// remaining budget instead of restarting its own full timeout.
	EnvOtelcBuildDeadline = "OTELC_BUILD_DEADLINE"
	// SessionOff is the EnvOtelcSessionDir value that disables the session.
	SessionOff = "off"
	// SessionTempDir is the build temp entry an owning build uses as its
	// session directory.
	SessionTempDir = "session"
	BuildTempDir   = ".otelc-build"
	BuildLockFile  = BuildTempDir + ".lock"
	// HookImportPath is the hook package that exposes link-time embedded values
	// (such as the normalized configuration snapshot and tool identity) to an
	// instrumented application.
	HookImportPath = "go.opentelemetry.io/otelc/pkg/hook"
	// ConfigurationSnapshotLinkerVariable is populated by the linker's -X
	// option when the build has a non-empty configuration snapshot.
	ConfigurationSnapshotLinkerVariable = HookImportPath + ".embeddedConfigurationSnapshot"
	// ToolNameLinkerVariable and ToolVersionLinkerVariable are populated by the
	// linker's -X option so injected hooks can report the compile-time tool
	// identity without AST rewriting.
	ToolNameLinkerVariable    = HookImportPath + ".embeddedToolName"
	ToolVersionLinkerVariable = HookImportPath + ".embeddedToolVersion"
	DefaultToolName           = "opentelemetry-go-compile-instrumentation"
	OtelcRoot                 = "go.opentelemetry.io/otelc"
	OtelcPkgRoot              = OtelcRoot + "/pkg"
	OtelcInstRoot             = OtelcRoot + "/instrumentation"
	OtelcToolCmdRoot          = OtelcRoot + "/tool/cmd/otelc"
	OtelcToolExe              = "otelc"
	DebugLogFilename          = "debug.log"
	// InternalPath is a sentinel Path value for compiler-internal rules and
	// synthetic files (e.g. runtime GLS context propagation) injected directly
	// by otelc rather than loaded from an external Go package.
	InternalPath = "<internal>"
)

// DirectiveIgnore and DirectiveInstrument live in util, not ast or rule. ast
// already imports rule, so rule importing ast back would cycle. Both
// packages import util instead.
const (
	DirectivePrefix     = "otelc:"
	DirectiveIgnore     = DirectivePrefix + "ignore"
	DirectiveInstrument = DirectivePrefix + "instrument"
	// DirectiveGoNosplit marks Go functions whose stack must not grow/split.
	DirectiveGoNosplit = "go:nosplit"
)

// BuiltinDirectives lists directive names reserved for otelc. A directive
// rule using one of these names fails validation.
//
//nolint:gochecknoglobals // read-only lookup table
var BuiltinDirectives = []string{DirectiveIgnore, DirectiveInstrument}

const (
	// OtelcRuntimeFile is the generated runtime file written into selected
	// packages during setup.
	OtelcRuntimeFile = "otelc.runtime.go"
	// StackHelperGetSymbol is the canonical linkname symbol for the stack
	// capture helper shared between otelc.runtime.go and otelc.globals.go.
	StackHelperGetSymbol = "go.opentelemetry.io/otelc/runtime.OtelGetStackImpl"
	// StackHelperPrintSymbol is the canonical linkname symbol for the stack
	// printing helper shared between otelc.runtime.go and otelc.globals.go.
	StackHelperPrintSymbol = "go.opentelemetry.io/otelc/runtime.OtelPrintStackImpl"
)

// IsRuleFile reports whether name identifies an otelc rule file.
func IsRuleFile(name string) bool {
	return name == "otelc.yml" ||
		name == "otelc.yaml" ||
		strings.HasSuffix(name, ".otelc.yml") ||
		strings.HasSuffix(name, ".otelc.yaml")
}

// LinknameSymbolPrefix returns the symbol prefix the Go toolchain uses for the
// package at importPath, i.e. the part before the final "." of a //go:linkname
// target. It mirrors cmd/internal/objabi.PathToPrefix: control characters,
// space, '%', '"', DEL and non-ASCII bytes become %xx, and '.' becomes %2e only in
// the last path element. A linkname target built from the raw import path of a
// package such as ".../nats.go" names a symbol the compiler never emits (it
// emits ".../nats%2ego.F"), so the link fails with "relocation target not
// defined".
func LinknameSymbolPrefix(importPath string) string {
	lastSlash := strings.LastIndex(importPath, "/")
	var sb strings.Builder
	for i := range len(importPath) {
		c := importPath[i]
		if c <= ' ' || c >= 0x7f || c == '%' || c == '"' || (c == '.' && i > lastSlash) {
			_, _ = fmt.Fprintf(&sb, "%%%02x", c)
			continue
		}
		_ = sb.WriteByte(c)
	}
	return sb.String()
}

func GetMatchedRuleFile() string {
	const matchedRuleFile = "matched.json"
	return GetInvocationTemp(matchedRuleFile)
}

// GetImportNamesFile returns the path to the import name table file.
func GetImportNamesFile() string {
	const importNamesFile = "import_names.json"
	return GetInvocationTemp(importNamesFile)
}

// GetApplicationConfigurationFile returns the invocation-local normalized
// application configuration snapshot consumed by the link to embed it.
func GetApplicationConfigurationFile() string {
	const applicationConfigurationFile = "application_configuration.json"
	return GetInvocationTemp(applicationConfigurationFile)
}

// GetApplicationConfigurationStateFile returns the invocation-local state that
// tells toolexec whether an application snapshot is required and validates it.
func GetApplicationConfigurationStateFile() string {
	const applicationConfigurationStateFile = "application_configuration_state.json"
	return GetInvocationTemp(applicationConfigurationStateFile)
}

// GetPGOProfileFile returns the path to the file that records the build's PGO
// profile for the nested builds toolexec runs.
func GetPGOProfileFile() string {
	const pgoProfileFile = "pgo_profile"
	return GetInvocationTemp(pgoProfileFile)
}

// GetInjectedHashFile returns the path to the file that records the content
// hash of the packages rules add to the build.
func GetInjectedHashFile() string {
	const injectedHashFile = "injected_hash"
	return GetInvocationTemp(injectedHashFile)
}

// GetRulesDigestFile returns the path to the file that records the stable
// digest of loaded rules and build inputs used in the -V=full tool ID.
func GetRulesDigestFile() string {
	const rulesDigestFile = "rules_digest"
	return GetInvocationTemp(rulesDigestFile)
}

// GetAddedImportsFileForProcess returns the per-process import tracking file.
// Each compile process writes to its own file to avoid inter-process race conditions.
func GetAddedImportsFileForProcess() string {
	pid := os.Getpid()
	return GetInvocationTemp(fmt.Sprintf("added_imports.%d.json", pid))
}

func StatsEnabled() bool {
	stats, err := strconv.ParseBool(os.Getenv(EnvOtelcStats))
	return err == nil && stats
}

// FormatBuildDeadline encodes deadline for EnvOtelcBuildDeadline.
func FormatBuildDeadline(deadline time.Time) string {
	return deadline.Format(time.RFC3339Nano)
}

// BuildDeadlineFromEnv returns the deadline a parent otelc process set in
// EnvOtelcBuildDeadline, and whether one was set and well formed.
func BuildDeadlineFromEnv() (time.Time, bool) {
	value := os.Getenv(EnvOtelcBuildDeadline)
	if value == "" {
		return time.Time{}, false
	}
	deadline, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, false
	}
	return deadline, true
}

// GetOtelcWorkDir returns the otelc working directory. It first checks the
// OTELC_WORK_DIR environment variable; if unset, it falls back to the current
// working directory. If the working directory cannot be determined, the process
// exits via ex.Fatalf, since otelc cannot safely place build artifacts without
// a known base path.
func GetOtelcWorkDir() string {
	wd := os.Getenv(EnvOtelcWorkDir)
	if wd == "" {
		var err error
		wd, err = os.Getwd()
		if err != nil {
			ex.Fatalf("failed to get working directory: %v", err)
		}
	}
	return wd
}

// DiscoverWorkDir finds the work directory prepared by `otelc setup` when
// otelc runs as a bare `-toolexec` (OTELC_WORK_DIR unset because the build
// was started by `go build`).
//
// Needed because the go toolchain runs some tools (asm, cgo) from the package
// source directory, which may be the read-only module cache.
func DiscoverWorkDir(dir string) string {
	dir = filepath.Clean(dir)
	for {
		if PathExists(filepath.Join(dir, BuildTempDir)) {
			return dir
		}
		if PathExists(filepath.Join(dir, "go.mod")) {
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// GetBuildTempDir returns the path to the build temp directory,
// $OTELC_WORK_DIR/.otelc-build.
func GetBuildTempDir() string {
	return filepath.Join(GetOtelcWorkDir(), BuildTempDir)
}

// GetInvocationDir returns the directory of the files that belong to one
// build: $OTELC_INVOCATION_DIR, else the build temp directory.
func GetInvocationDir() string {
	if dir := os.Getenv(EnvOtelcInvocationDir); dir != "" {
		return dir
	}
	return GetBuildTempDir()
}

// GetInvocationTemp returns the path of name in GetInvocationDir.
func GetInvocationTemp(name string) string {
	return filepath.Join(GetInvocationDir(), name)
}

// GetBuildTemp returns the path to the build temp directory $BUILD_TEMP/name
func GetBuildTemp(name string) string {
	return filepath.Join(GetOtelcWorkDir(), BuildTempDir, name)
}

// GetDebugLogFile returns the path to the debug log file,
// $OTELC_WORK_DIR/.otelc-build/debug.log.
func GetDebugLogFile() string {
	return GetBuildTemp(DebugLogFilename)
}

// GetSessionDir returns the session directory of this otelc process: the
// inherited EnvOtelcSessionDir value, else the build temp session directory.
// It returns SessionOff when the session is disabled.
func GetSessionDir() string {
	if dir := os.Getenv(EnvOtelcSessionDir); dir != "" {
		return dir
	}
	return GetInvocationTemp(SessionTempDir)
}

// InheritedSession reports whether this process runs under a session an outer
// otelc build owns, as opposed to one it owns itself or none at all.
func InheritedSession() bool {
	dir := os.Getenv(EnvOtelcSessionDir)
	return dir != "" && dir != SessionOff
}

// GetResolutionScopeFile returns the path to the file in which setup records
// the digest that scopes the export memo to this build's inputs.
func GetResolutionScopeFile() string {
	const resolutionScopeFile = "resolution_scope"
	return GetInvocationTemp(resolutionScopeFile)
}

// GetSetupGenerationFile returns the path to the file in which each setup
// records a fresh token. The resolution scope carries the token of the setup
// that wrote it, so a scope left by an earlier setup is recognized as stale.
func GetSetupGenerationFile() string {
	const setupGenerationFile = "setup_generation"
	return GetInvocationTemp(setupGenerationFile)
}

// GetBuildFlags returns the build flags from OTELC_BUILD_FLAGS environment variable.
// The flags are stored as a JSON-encoded string array to preserve arguments that contain spaces.
// Returns nil if not set or on decode error.
func GetBuildFlags() []string {
	encoded := os.Getenv(EnvOtelcBuildFlags)
	if encoded == "" {
		return nil
	}
	var flags []string
	if err := json.Unmarshal([]byte(encoded), &flags); err != nil {
		// Malformed JSON, return nil
		return nil
	}
	return flags
}

// EncodeBuildFlags encodes build flags as a JSON string for storage in an environment variable.
// This preserves arguments that contain spaces (e.g., -tags "foo bar").
func EncodeBuildFlags(flags []string) string {
	if len(flags) == 0 {
		return ""
	}
	encoded, err := json.Marshal(flags)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// ValidateVersionRange validates the supported rule version syntax.
//
// Supported forms:
//   - "" (empty string): match all versions
//   - "v1.2.3": minimal supported version (>= v1.2.3)
//   - "v1.2.3,v2.0.0": half-open range [v1.2.3, v2.0.0)
func ValidateVersionRange(versionRange string) error {
	if versionRange == "" {
		return nil
	}

	if strings.Count(versionRange, ",") > 1 {
		return ex.Newf("version %q must contain at most one comma", versionRange)
	}

	if startInclusive, endExclusive, ok := strings.Cut(versionRange, ","); ok {
		if strings.TrimSpace(startInclusive) == "" || strings.TrimSpace(endExclusive) == "" {
			return ex.Newf("version %q must use non-empty start and end bounds", versionRange)
		}
		if !semver.IsValid(startInclusive) || !semver.IsValid(endExclusive) {
			return ex.Newf("version %q must use valid semantic versions", versionRange)
		}
		if semver.Compare(startInclusive, endExclusive) >= 0 {
			return ex.Newf("version %q must have a lower bound below the upper bound", versionRange)
		}
		return nil
	}

	if !semver.IsValid(versionRange) {
		return ex.Newf("version %q must be a valid semantic version", versionRange)
	}

	return nil
}

// VersionInRange checks if a given version is within a specified version range.
// The version range can be in one of the following formats:
// - "" (empty string): means all versions are supported.
// - "v0.11.0": means all versions >= v0.11.0 are supported.
// - "v0.11.0,v0.12.0": means versions >= v0.11.0 and < v0.12.0 are supported.
func VersionInRange(version, versionRange string) bool {
	// No version specified, so it's always applicable
	if versionRange == "" {
		return true
	}

	// Version range? i.e. "v0.11.0,v0.12.0"
	if startInclusive, endExclusive, ok := strings.Cut(versionRange, ","); ok {
		return semver.Compare(version, startInclusive) >= 0 &&
			semver.Compare(version, endExclusive) < 0
	}

	// Minimal version only? i.e. "v0.11.0"
	return semver.Compare(version, versionRange) >= 0
}

// EscapePackagePath turns a package or module import path into a filesystem-safe
// directory name for debug artifacts, e.g. "a/b.c" -> "a_b_c".
func EscapePackagePath(s string) string {
	s = strings.ReplaceAll(s, "/", "_")
	return strings.ReplaceAll(s, ".", "_")
}

// IsHookSourceFile reports whether hook lookup reads the directory entry.
func IsHookSourceFile(name string, isDir bool) bool {
	return !isDir && IsGoFile(name) && !strings.HasSuffix(name, "_test.go") &&
		!strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_")
}

// ShortSHA256 returns the first eight bytes of the SHA-256 digest as lowercase hex.
func ShortSHA256(data []byte) string {
	return ShortSHA256Sum(sha256.Sum256(data))
}

// ShortSHA256Sum formats the first eight bytes of a SHA-256 sum as lowercase hex.
func ShortSHA256Sum(sum [32]byte) string {
	return hex.EncodeToString(sum[:8])
}

const (
	minSHA256StreamBufSize = 512
	sha256StreamBufSize    = 32 * 1024
)

// SHA256File streams the contents of path into a SHA-256 digest without
// allocating a buffer for the whole file.
func SHA256File(path string) ([32]byte, error) {
	return sha256RegularFile(path, -1)
}

// ShortSHA256File returns the first eight bytes of the file's SHA-256 digest
// as lowercase hex without reading the whole file into memory at once.
func ShortSHA256File(path string) (string, error) {
	sum, err := SHA256File(path)
	if err != nil {
		return "", err
	}
	return ShortSHA256Sum(sum), nil
}

// VerifyFileSHA256 checks that path is a regular file matching wantSize (when
// non-negative) and want's SHA-256 digest without allocating a full-file buffer.
func VerifyFileSHA256(path string, wantSize int64, want [32]byte) bool {
	sum, err := sha256RegularFile(path, wantSize)
	return err == nil && sum == want
}

func sha256RegularFile(path string, wantSize int64) ([32]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return [32]byte{}, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return [32]byte{}, err
	}
	if !info.Mode().IsRegular() {
		return [32]byte{}, ex.Newf("not a regular file: %s", path)
	}
	if wantSize >= 0 && info.Size() != wantSize {
		return [32]byte{}, ex.Newf("size mismatch for %s", path)
	}

	bufSize := sha256StreamBufSize
	if sz := info.Size(); sz >= 0 && sz < int64(sha256StreamBufSize) {
		bufSize = max(int(sz), minSHA256StreamBufSize)
	}
	h := sha256.New()
	buf := make([]byte, bufSize)
	for {
		n, readErr := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return [32]byte{}, readErr
		}
	}

	var sum [32]byte
	h.Sum(sum[:0])
	return sum, nil
}
