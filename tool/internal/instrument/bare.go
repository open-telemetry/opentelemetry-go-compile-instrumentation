// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/build"
	"go/token"
	"hash"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/compileindex"
	"go.opentelemetry.io/otelc/tool/internal/imports"
	"go.opentelemetry.io/otelc/tool/internal/matcher"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	toolruntime "go.opentelemetry.io/otelc/tool/internal/runtime"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	goModFileName                  = "go.mod"
	goWorkFileName                 = "go.work"
	vendorDirName                  = "vendor"
	modulesTxtFileName             = "modules.txt"
	modModeVendor                  = "vendor"
	goEnvOff                       = "off"
	unversionedLocalReplaceVersion = "v0.0.0-00010101000000-000000000000"
	minVendorHeaderFields          = 2
	bareDigestDomainTag            = "bare=1\nignore=1\n"
)

var bareModVersionRegexp = regexp.MustCompile(`@v\d+\.\d+\.\d+([-+][^/]*)?/`)

// IsBareModeActive reports whether serverless bare toolexec mode should handle
// the current invocation instead of setup-prepared artifacts or a build server.
func IsBareModeActive(workDir string) bool {
	if !util.ExperimentalBareEnabled() {
		return false
	}
	candidateDir := candidateInvocationDir(workDir)
	if isBuildServerActiveFor(candidateDir) {
		return false
	}
	if candidateDir != "" && hasPreparedArtifacts(candidateDir) {
		return false
	}
	return true
}

func isBareToolexec() bool {
	return IsBareModeActive("")
}

func candidateInvocationDir(workDir string) string {
	if invDir := os.Getenv(util.EnvOtelcInvocationDir); invDir != "" {
		return invDir
	}
	if workDir != "" {
		return filepath.Join(workDir, util.BuildTempDir)
	}
	if envWorkDir := os.Getenv(util.EnvOtelcWorkDir); envWorkDir != "" {
		return filepath.Join(envWorkDir, util.BuildTempDir)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	if discovered := util.DiscoverWorkDir(cwd); discovered != "" {
		return filepath.Join(discovered, util.BuildTempDir)
	}
	return ""
}

func isBuildServerActiveFor(candidateDir string) bool {
	addr := os.Getenv(util.EnvOtelcBuildServer)
	if addr == "" || addr == util.OtelcBuildServerOff {
		return false
	}
	serverDir := os.Getenv(util.EnvOtelcBuildServerDir)
	if serverDir == "" {
		return true
	}
	return candidateDir != "" && filepath.Clean(serverDir) == filepath.Clean(candidateDir)
}

func hasPreparedArtifacts(invocationDir string) bool {
	return util.PathExists(filepath.Join(invocationDir, util.MatchedRuleFile)) ||
		util.PathExists(filepath.Join(invocationDir, compileindex.IndexFile)) ||
		isDir(filepath.Join(invocationDir, compileindex.PackagesDir))
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

type bareReplace struct {
	oldPath    string
	oldVersion string
	newPath    string
	newVersion string
	isLocal    bool
	fromWork   bool
}

type bareResolver struct {
	cwd               string
	goModCache        string
	goos              string
	goarch            string
	cgoEnabled        bool
	tags              []string
	modMode           string
	modFileFlag       string
	rootModulePaths   []string
	moduleDirs        []string
	localModules      map[string]string
	requires          map[string]string
	replaces          []bareReplace
	vendorActive      bool
	vendorDir         string
	vendorPkgVersions map[string]string
	vendorModVersions map[string]string
	vendorLocalMods   map[string]bool
	manifestFiles     []string
}

type bareLoadedRules struct {
	rules         []rule.InstRule
	fileSources   []string
	localHookDirs []string
}

func newBareResolver(cwd string) (*bareResolver, error) {
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return nil, ex.Wrapf(err, "getting current working directory")
		}
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return nil, ex.Wrapf(err, "resolving working directory %q", cwd)
	}

	goEnv := util.ReadGoEnvFile()
	r := &bareResolver{
		cwd:               absCwd,
		goModCache:        resolveGoModCache(goEnv),
		goos:              cmp.Or(util.GoEnvValue("GOOS", goEnv), runtime.GOOS),
		goarch:            cmp.Or(util.GoEnvValue("GOARCH", goEnv), runtime.GOARCH),
		cgoEnabled:        resolveCgoEnabled(goEnv),
		localModules:      make(map[string]string),
		requires:          make(map[string]string),
		vendorPkgVersions: make(map[string]string),
		vendorModVersions: make(map[string]string),
		vendorLocalMods:   make(map[string]bool),
	}
	r.parseGoflags(effectiveBareGoflags(goEnv))

	if err = r.loadWorkspaceOrModule(goEnv); err != nil {
		return nil, err
	}
	r.finalize()
	return r, nil
}

func effectiveBareGoflags(goEnv map[string]string) string {
	if raw := os.Getenv("GOFLAGS"); raw != "" {
		return raw
	}
	return goEnv["GOFLAGS"]
}

func resolveGoModCache(goEnv map[string]string) string {
	if v := util.GoEnvValue("GOMODCACHE", goEnv); v != "" {
		return v
	}
	if gopath := util.GoEnvValue("GOPATH", goEnv); gopath != "" {
		for entry := range strings.SplitSeq(gopath, string(os.PathListSeparator)) {
			if entry != "" {
				return filepath.Join(entry, "pkg", "mod")
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, "go", "pkg", "mod")
	}
	return ""
}

func resolveCgoEnabled(goEnv map[string]string) bool {
	switch util.GoEnvValue("CGO_ENABLED", goEnv) {
	case "1":
		return true
	case "0":
		return false
	default:
		return build.Default.CgoEnabled
	}
}

func (r *bareResolver) parseGoflags(goflags string) {
	tokens := util.SplitGoflags(goflags)
	tags := slices.Clone(util.UserBuildTags(tokens, nil))
	slices.Sort(tags)
	r.tags = slices.Compact(tags)

	for _, tok := range tokens {
		flag := util.UnquoteGoflagsToken(tok)
		if strings.HasPrefix(flag, "--") {
			flag = flag[1:]
		}
		switch {
		case strings.HasPrefix(flag, "-mod="):
			r.modMode = strings.TrimPrefix(flag, "-mod=")
		case strings.HasPrefix(flag, "-modfile="):
			r.modFileFlag = strings.TrimPrefix(flag, "-modfile=")
		}
	}
	if r.modFileFlag != "" {
		if !filepath.IsAbs(r.modFileFlag) {
			r.modFileFlag = filepath.Join(r.cwd, r.modFileFlag)
		}
		r.modFileFlag = filepath.Clean(r.modFileFlag)
	}
}

func resolveGoWorkPath(cwd, goworkVal string) string {
	if goworkVal == goEnvOff {
		return ""
	}
	if goworkVal == "" {
		return findUpwardFile(cwd, goWorkFileName)
	}
	if !filepath.IsAbs(goworkVal) {
		return filepath.Clean(filepath.Join(cwd, goworkVal))
	}
	return filepath.Clean(goworkVal)
}

func (r *bareResolver) loadWorkspaceOrModule(goEnv map[string]string) error {
	if r.modFileFlag != "" {
		return r.loadSingleModule(r.modFileFlag)
	}

	if goWorkPath := resolveGoWorkPath(r.cwd, util.GoEnvValue("GOWORK", goEnv)); goWorkPath != "" {
		return r.loadWorkspace(goWorkPath)
	}

	if goModPath := findUpwardFile(r.cwd, goModFileName); goModPath != "" {
		return r.loadSingleModule(goModPath)
	}
	return nil
}

func (r *bareResolver) loadWorkspace(goWorkPath string) error {
	data, err := os.ReadFile(goWorkPath)
	if err != nil {
		return ex.Wrapf(err, "reading workspace file %s", goWorkPath)
	}
	wf, err := modfile.ParseWork(goWorkPath, data, nil)
	if err != nil {
		return ex.Wrapf(err, "parsing workspace file %s", goWorkPath)
	}

	r.addManifestIfExists(goWorkPath)

	workDir := filepath.Dir(goWorkPath)
	for _, u := range wf.Use {
		useDir := u.Path
		if !filepath.IsAbs(useDir) {
			useDir = filepath.Join(workDir, filepath.FromSlash(useDir))
		}
		useDir = filepath.Clean(useDir)
		if err = r.loadWorkspaceMember(useDir); err != nil {
			return err
		}
	}

	for _, rep := range wf.Replace {
		r.replaces = append(r.replaces, toBareReplace(rep, workDir, true))
	}
	return r.loadVendorIfActive(workDir)
}

func (r *bareResolver) loadWorkspaceMember(memberDir string) error {
	goModPath := filepath.Join(memberDir, goModFileName)
	data, err := os.ReadFile(goModPath)
	if err != nil {
		return ex.Wrapf(err, "reading workspace member %s", goModPath)
	}
	mf, err := modfile.Parse(goModPath, data, nil)
	if err != nil {
		return ex.Wrapf(err, "parsing workspace member %s", goModPath)
	}

	r.addManifestIfExists(goModPath)
	r.moduleDirs = append(r.moduleDirs, memberDir)
	if mf.Module != nil && mf.Module.Mod.Path != "" {
		r.localModules[mf.Module.Mod.Path] = memberDir
		r.rootModulePaths = append(r.rootModulePaths, mf.Module.Mod.Path)
	}
	r.mergeRequires(mf.Require)
	for _, rep := range mf.Replace {
		r.replaces = append(r.replaces, toBareReplace(rep, memberDir, false))
	}
	return nil
}

func (r *bareResolver) loadSingleModule(goModPath string) error {
	data, err := os.ReadFile(goModPath)
	if err != nil {
		return ex.Wrapf(err, "reading module file %s", goModPath)
	}
	mf, err := modfile.Parse(goModPath, data, nil)
	if err != nil {
		return ex.Wrapf(err, "parsing module file %s", goModPath)
	}

	modRoot := filepath.Dir(goModPath)
	if r.modFileFlag != "" {
		if realMod := findUpwardFile(r.cwd, goModFileName); realMod != "" {
			modRoot = filepath.Dir(realMod)
		}
	}

	r.addManifestIfExists(goModPath)

	r.moduleDirs = append(r.moduleDirs, modRoot)
	if mf.Module != nil && mf.Module.Mod.Path != "" {
		r.localModules[mf.Module.Mod.Path] = modRoot
		r.rootModulePaths = append(r.rootModulePaths, mf.Module.Mod.Path)
	}
	r.mergeRequires(mf.Require)
	for _, rep := range mf.Replace {
		r.replaces = append(r.replaces, toBareReplace(rep, modRoot, false))
	}

	return r.loadVendorIfActive(modRoot)
}

func (r *bareResolver) loadVendorIfActive(modRoot string) error {
	vendorDir := filepath.Join(modRoot, vendorDirName)
	modulesTxt := filepath.Join(vendorDir, modulesTxtFileName)
	modulesTxtExists := isRegularFile(modulesTxt)

	if r.modMode != modModeVendor && (r.modMode != "" || !modulesTxtExists) {
		return nil
	}
	r.vendorActive = true
	r.vendorDir = vendorDir
	if !modulesTxtExists {
		return nil
	}
	r.addManifestIfExists(modulesTxt)
	return r.parseVendorModulesTxt(modulesTxt)
}

func (r *bareResolver) parseVendorModulesTxt(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return ex.Wrapf(err, "opening vendor manifest %s", path)
	}
	defer func() { _ = f.Close() }()

	currentVersion := ""
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "##") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "# "); ok {
			modPath, ver, isLocal := parseBareVendorHeader(rest)
			currentVersion = ver
			if modPath != "" {
				r.vendorModVersions[modPath] = ver
				if isLocal {
					r.vendorLocalMods[modPath] = true
				}
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		r.vendorPkgVersions[line] = currentVersion
	}
	if err = scanner.Err(); err != nil {
		return ex.Wrapf(err, "scanning vendor manifest %s", path)
	}
	return nil
}

//nolint:revive // confusing-results conflicts with nonamedreturns
func parseBareVendorHeader(header string) (string, string, bool) {
	lhs, rhs, hasReplace := strings.Cut(header, " => ")
	lhsFields := strings.Fields(lhs)
	if len(lhsFields) == 0 {
		return "", "", false
	}
	modPath := lhsFields[0]
	lhsVersion := ""
	if len(lhsFields) >= minVendorHeaderFields && semver.IsValid(lhsFields[1]) &&
		lhsFields[1] != unversionedLocalReplaceVersion {
		lhsVersion = lhsFields[1]
	}
	if !hasReplace {
		return modPath, lhsVersion, false
	}
	rhsFields := strings.Fields(rhs)
	if len(rhsFields) >= minVendorHeaderFields && semver.IsValid(rhsFields[1]) {
		return modPath, rhsFields[1], false
	}
	return modPath, "", true
}

func (r *bareResolver) mergeRequires(reqs []*modfile.Require) {
	for _, req := range reqs {
		cur, exists := r.requires[req.Mod.Path]
		if !exists || semver.Compare(req.Mod.Version, cur) > 0 {
			r.requires[req.Mod.Path] = req.Mod.Version
		}
	}
}

func (r *bareResolver) addManifestIfExists(path string) {
	cleaned := filepath.Clean(path)
	if isRegularFile(cleaned) {
		r.manifestFiles = append(r.manifestFiles, cleaned)
	}
}

func (r *bareResolver) finalize() {
	slices.Sort(r.rootModulePaths)
	r.rootModulePaths = slices.Compact(r.rootModulePaths)
	slices.Sort(r.moduleDirs)
	r.moduleDirs = slices.Compact(r.moduleDirs)
	slices.Sort(r.manifestFiles)
	r.manifestFiles = slices.Compact(r.manifestFiles)
}

func toBareReplace(rep *modfile.Replace, baseDir string, fromWork bool) bareReplace {
	isLocal := rep.New.Version == ""
	newPath := rep.New.Path
	if isLocal {
		if !filepath.IsAbs(newPath) {
			newPath = filepath.Join(baseDir, filepath.FromSlash(newPath))
		}
		newPath = filepath.Clean(newPath)
	}
	return bareReplace{
		oldPath:    rep.Old.Path,
		oldVersion: rep.Old.Version,
		newPath:    newPath,
		newVersion: rep.New.Version,
		isLocal:    isLocal,
		fromWork:   fromWork,
	}
}

func findUpwardFile(startDir, name string) string {
	dir := filepath.Clean(startDir)
	for {
		candidate := filepath.Join(dir, name)
		if isRegularFile(candidate) {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func matchModulePrefix(pkgPath, modPath string) (string, bool) {
	if pkgPath == modPath {
		return "", true
	}
	if strings.HasPrefix(pkgPath, modPath+"/") {
		return pkgPath[len(modPath)+1:], true
	}
	return "", false
}

func replaceBetter(cand, cur bareReplace) bool {
	if cur.oldPath == "" {
		return true
	}
	if len(cand.oldPath) != len(cur.oldPath) {
		return len(cand.oldPath) > len(cur.oldPath)
	}
	if cand.fromWork != cur.fromWork {
		return cand.fromWork
	}
	return cand.oldVersion != "" && cur.oldVersion == ""
}

//nolint:revive // confusing-results conflicts with nonamedreturns
func (r *bareResolver) matchLocalModule(pkgPath string) (string, string, string, bool) {
	var bestMod, bestDir, bestRel string
	for modPath, modDir := range r.localModules {
		rel, ok := matchModulePrefix(pkgPath, modPath)
		if ok && len(modPath) > len(bestMod) {
			bestMod, bestDir, bestRel = modPath, modDir, rel
		}
	}
	return bestMod, bestDir, bestRel, bestMod != ""
}

func (r *bareResolver) matchReplace(pkgPath string) (bareReplace, string, bool) {
	var best bareReplace
	var bestRel string
	for _, rep := range r.replaces {
		rel, ok := matchModulePrefix(pkgPath, rep.oldPath)
		if !ok {
			continue
		}
		if rep.oldVersion != "" && r.requires[rep.oldPath] != rep.oldVersion {
			continue
		}
		if replaceBetter(rep, best) {
			best, bestRel = rep, rel
		}
	}
	return best, bestRel, best.oldPath != ""
}

//nolint:revive // confusing-results conflicts with nonamedreturns
func (r *bareResolver) matchRequire(pkgPath string) (string, string, string, bool) {
	var bestMod, bestVer, bestRel string
	for modPath, ver := range r.requires {
		rel, ok := matchModulePrefix(pkgPath, modPath)
		if ok && len(modPath) > len(bestMod) {
			bestMod, bestVer, bestRel = modPath, ver, rel
		}
	}
	return bestMod, bestVer, bestRel, bestMod != ""
}

type barePackageKind uint8

const (
	barePkgLocal barePackageKind = iota + 1
	barePkgVendor
	barePkgReplace
	barePkgRequire
)

type barePackageMatch struct {
	kind    barePackageKind
	pkgDir  string
	modRoot string
	modPath string
	rel     string
	version string
	isLocal bool
	rep     bareReplace
}

//nolint:revive // confusing-results conflicts with nonamedreturns
func (r *bareResolver) matchVendor(pkgPath string) (string, string, bool) {
	var bestMod string
	for modPath := range r.vendorModVersions {
		if _, ok := matchModulePrefix(pkgPath, modPath); ok && len(modPath) > len(bestMod) {
			bestMod = modPath
		}
	}
	ver := r.vendorModVersions[bestMod]
	if exactVer, ok := r.vendorPkgVersions[pkgPath]; ok {
		ver = exactVer
	}
	return bestMod, ver, r.vendorLocalMods[bestMod]
}

func (r *bareResolver) matchVendorPackage(
	pkgPath string,
	rep bareReplace,
	reqMod, reqVer string,
) (barePackageMatch, bool) {
	if !r.vendorActive {
		return barePackageMatch{}, false
	}
	vendorPkgDir := filepath.Join(r.vendorDir, filepath.FromSlash(pkgPath))
	if !isDir(vendorPkgDir) {
		return barePackageMatch{}, false
	}
	hasRep := rep.oldPath != ""
	hasReq := reqMod != ""
	vendorMod, vendorVer, vendorLocal := r.matchVendor(pkgPath)
	modRoot := vendorPkgDir
	switch {
	case vendorMod != "":
		modRoot = filepath.Join(r.vendorDir, filepath.FromSlash(vendorMod))
	case hasRep && (!hasReq || len(rep.oldPath) >= len(reqMod)):
		modRoot = filepath.Join(r.vendorDir, filepath.FromSlash(rep.oldPath))
	case hasReq:
		modRoot = filepath.Join(r.vendorDir, filepath.FromSlash(reqMod))
	}
	if vendorVer == "" && !vendorLocal {
		switch {
		case hasRep && (!hasReq || len(rep.oldPath) >= len(reqMod)) && !rep.isLocal:
			vendorVer = rep.newVersion
		case hasReq:
			vendorVer = reqVer
		}
	}
	return barePackageMatch{
		kind:    barePkgVendor,
		pkgDir:  vendorPkgDir,
		modRoot: modRoot,
		modPath: vendorMod,
		version: vendorVer,
		isLocal: vendorLocal,
	}, true
}

func (r *bareResolver) matchPackage(pkgPath string) (barePackageMatch, bool) {
	localMod, localDir, localRel, hasLocal := r.matchLocalModule(pkgPath)
	rep, repRel, hasRep := r.matchReplace(pkgPath)
	reqMod, reqVer, reqRel, hasReq := r.matchRequire(pkgPath)

	if hasLocal && (!hasRep || len(localMod) >= len(rep.oldPath)) &&
		(!hasReq || len(localMod) >= len(reqMod)) {
		return barePackageMatch{
			kind:    barePkgLocal,
			pkgDir:  filepath.Join(localDir, filepath.FromSlash(localRel)),
			modRoot: localDir,
			modPath: localMod,
			rel:     localRel,
			isLocal: true,
		}, true
	}

	if vm, ok := r.matchVendorPackage(pkgPath, rep, reqMod, reqVer); ok {
		return vm, true
	}

	if hasRep && (!hasReq || len(rep.oldPath) >= len(reqMod)) {
		ver := rep.newVersion
		if rep.isLocal {
			ver = ""
		}
		return barePackageMatch{
			kind:    barePkgReplace,
			modPath: rep.oldPath,
			rel:     repRel,
			version: ver,
			isLocal: rep.isLocal,
			rep:     rep,
		}, true
	}

	if hasReq {
		return barePackageMatch{
			kind:    barePkgRequire,
			modPath: reqMod,
			rel:     reqRel,
			version: reqVer,
		}, true
	}

	return barePackageMatch{}, false
}

//nolint:revive // confusing-results conflicts with nonamedreturns
func (r *bareResolver) resolvePackageLocation(pkgPath string) (string, string, bool, error) {
	m, ok := r.matchPackage(pkgPath)
	if !ok {
		return "", "", false, ex.Newf("cannot resolve package %q in module graph (cwd=%s, GOMODCACHE=%s)",
			pkgPath, r.cwd, r.goModCache)
	}
	switch m.kind {
	case barePkgLocal:
		if !isDir(m.pkgDir) {
			return "", "", false, ex.Newf("cannot resolve package %q in module graph (cwd=%s, GOMODCACHE=%s)",
				pkgPath, r.cwd, r.goModCache)
		}
		return m.pkgDir, m.modRoot, false, nil
	case barePkgVendor:
		return m.pkgDir, m.modRoot, false, nil
	case barePkgReplace:
		if m.rep.isLocal {
			dir := filepath.Join(m.rep.newPath, filepath.FromSlash(m.rel))
			if !isDir(dir) {
				return "", "", false, ex.Newf("replaced package directory %q does not exist for %q", dir, pkgPath)
			}
			return dir, m.rep.newPath, false, nil
		}
		dir, modRoot, err := modCachePackageDir(r.goModCache, m.rep.newPath, m.rep.newVersion, m.rel)
		if err != nil {
			return "", "", false, ex.Wrapf(err, "resolving replaced package %q", pkgPath)
		}
		return dir, modRoot, true, nil
	case barePkgRequire:
		dir, modRoot, err := modCachePackageDir(r.goModCache, m.modPath, m.version, m.rel)
		if err != nil {
			return "", "", false, ex.Wrapf(err, "resolving package %q", pkgPath)
		}
		return dir, modRoot, true, nil
	default:
		return "", "", false, ex.Newf("cannot resolve package %q in module graph (cwd=%s, GOMODCACHE=%s)",
			pkgPath, r.cwd, r.goModCache)
	}
}

//nolint:revive // confusing-results conflicts with nonamedreturns
func modCachePackageDir(goModCache, modPath, modVersion, rel string) (string, string, error) {
	if goModCache == "" {
		return "", "", ex.Newf("GOMODCACHE is empty for %s@%s", modPath, modVersion)
	}
	escPath, err := module.EscapePath(modPath)
	if err != nil {
		return "", "", ex.Wrapf(err, "escaping module path %q", modPath)
	}
	escVer, err := module.EscapeVersion(modVersion)
	if err != nil {
		return "", "", ex.Wrapf(err, "escaping module version %q", modVersion)
	}
	modRoot := filepath.Join(goModCache, filepath.FromSlash(escPath)+"@"+escVer)
	dir := filepath.Join(modRoot, filepath.FromSlash(rel))
	if !isDir(dir) {
		return "", "", ex.Newf(
			"module cache directory %q does not exist for %s@%s (run \"go mod download\")",
			dir, modPath, modVersion,
		)
	}
	return dir, modRoot, nil
}

func (r *bareResolver) isLocalPackage(pkgPath string) bool {
	m, ok := r.matchPackage(pkgPath)
	return ok && m.isLocal
}

func (r *bareResolver) moduleVersionForPackage(pkgPath string) string {
	m, ok := r.matchPackage(pkgPath)
	if !ok {
		return ""
	}
	return m.version
}

func findBareModVersionInPath(path string) string {
	ver := bareModVersionRegexp.FindString(filepath.ToSlash(path))
	if ver == "" {
		return ""
	}
	raw := ver[1 : len(ver)-1]
	if unescaped, err := module.UnescapeVersion(raw); err == nil {
		return unescaped
	}
	return raw
}

func (r *bareResolver) resolveSourceVersion(pkgPath string, sources []string) string {
	if r.isLocalPackage(pkgPath) {
		return ""
	}
	for _, src := range sources {
		if v := findBareModVersionInPath(src); v != "" {
			return v
		}
	}
	return r.moduleVersionForPackage(pkgPath)
}

func loadBareRules(ctx context.Context, resolver *bareResolver) (*bareLoadedRules, error) {
	rules, baseFiles, err := loadBareBaseRules(ctx, resolver)
	if err != nil {
		return nil, err
	}

	if extraPath := os.Getenv(util.EnvOtelcExtraRules); extraPath != "" {
		extraRules, _, extraErr := loadBareCustomRules(ctx, extraPath, baseFiles)
		if extraErr != nil {
			return nil, extraErr
		}
		rules = append(rules, extraRules...)
	}

	return populateBareRulePaths(resolver, rules), nil
}

func loadBareBaseRules(ctx context.Context, resolver *bareResolver) ([]rule.InstRule, map[string]bool, error) {
	if rulePath := os.Getenv(util.EnvOtelcRules); rulePath != "" {
		return loadBareCustomRules(ctx, rulePath, nil)
	}

	toolFiles, err := matcher.FindToolFiles(resolver.moduleDirs)
	if err != nil {
		return nil, nil, err
	}
	if len(toolFiles) == 0 {
		return nil, nil, nil
	}
	return loadBareRulesFromToolFiles(ctx, resolver, toolFiles)
}

func loadBareCustomRules(
	ctx context.Context,
	ruleConfig string,
	excludeFiles map[string]bool,
) ([]rule.InstRule, map[string]bool, error) {
	ruleSet := make(map[string][]rule.InstRule)
	loadedFiles := make(map[string]map[string][]rule.InstRule)
	seenFiles := make(map[string]bool)

	for part := range strings.SplitSeq(ruleConfig, ",") {
		files, err := matcher.CustomRuleFiles(strings.TrimSpace(part))
		if err != nil {
			return nil, nil, err
		}
		for _, file := range files {
			key := matcher.RuleFileKey(file)
			if excludeFiles[key] {
				continue
			}
			seenFiles[key] = true
			grouped, loaded := loadedFiles[key]
			if !loaded {
				grouped, err = matcher.LoadCustomRuleFile(ctx, file, util.Version)
				if err != nil {
					return nil, nil, err
				}
				loadedFiles[key] = grouped
			}
			maps.Copy(ruleSet, grouped)
		}
	}

	total := 0
	for _, rs := range ruleSet {
		total += len(rs)
	}
	result := make([]rule.InstRule, 0, total)
	for _, name := range slices.Sorted(maps.Keys(ruleSet)) {
		result = append(result, ruleSet[name]...)
	}
	return result, seenFiles, nil
}

func loadBareRulesFromToolFiles(
	ctx context.Context,
	resolver *bareResolver,
	toolFiles []string,
) ([]rule.InstRule, map[string]bool, error) {
	queue := slices.Clone(toolFiles)
	seenToolFiles := make(map[string]bool)
	seenImports := make(map[string]bool)
	seenRuleFiles := make(map[string]bool)
	var allRules []rule.InstRule

	for len(queue) > 0 {
		toolFile := queue[0]
		queue = queue[1:]

		tfKey := matcher.RuleFileKey(toolFile)
		if seenToolFiles[tfKey] {
			continue
		}
		seenToolFiles[tfKey] = true

		parsed, err := ast.ParseFileFast(toolFile)
		if err != nil {
			return nil, nil, ex.Wrapf(err, "parsing instrumentation config %s", toolFile)
		}
		impPaths, err := matcher.CollectToolFileImports(toolFile, parsed, seenImports)
		if err != nil {
			return nil, nil, err
		}

		for _, impPath := range impPaths {
			pkgDir, modRoot, _, resolveErr := resolver.resolvePackageLocation(impPath)
			if resolveErr != nil {
				return nil, nil, ex.Wrapf(resolveErr, "resolving import %q from %s", impPath, toolFile)
			}
			dirRules, foundRuleFiles, walkErr := loadBareRuleDir(ctx, pkgDir, seenRuleFiles)
			if walkErr != nil {
				return nil, nil, walkErr
			}
			allRules = append(allRules, dirRules...)

			nestedToolFile, findErr := matcher.FindToolFile(modRoot)
			if findErr != nil {
				return nil, nil, findErr
			}
			if nestedToolFile == "" && !foundRuleFiles {
				return nil, nil, ex.Newf(
					"not an instrumentation package: %s contains neither %s nor any rule files",
					impPath,
					matcher.ToolFileCanonical,
				)
			}
			if nestedToolFile != "" {
				queue = append(queue, nestedToolFile)
			}
		}
	}

	return allRules, seenRuleFiles, nil
}

func loadBareRuleDir(ctx context.Context, dir string, seenRuleFiles map[string]bool) ([]rule.InstRule, bool, error) {
	ruleFiles, err := matcher.RulesFromDir(dir, true)
	if err != nil {
		return nil, false, err
	}
	slices.Sort(ruleFiles)
	var parsedRules []rule.InstRule
	for _, rf := range ruleFiles {
		rfKey := matcher.RuleFileKey(rf)
		if seenRuleFiles[rfKey] {
			continue
		}
		seenRuleFiles[rfKey] = true
		content, readErr := os.ReadFile(rf)
		if readErr != nil {
			return nil, false, ex.Wrapf(readErr, "reading rule file %s", rf)
		}
		rules, parseErr := matcher.ParseRuleFile(ctx, rf, content, util.Version)
		if parseErr != nil {
			return nil, false, parseErr
		}
		parsedRules = append(parsedRules, rules...)
	}
	return parsedRules, len(ruleFiles) > 0, nil
}

func bareRuleImports(r rule.InstRule) map[string]string {
	if withBase, ok := r.(interface{ Base() *rule.InstBaseRule }); ok {
		return withBase.Base().Imports
	}
	return nil
}

func populateBareRulePaths(resolver *bareResolver, rules []rule.InstRule) *bareLoadedRules {
	loaded := &bareLoadedRules{rules: rules}
	localDirSet := make(map[string]struct{})
	fileSourceSet := make(map[string]struct{})

	for _, r := range rules {
		populateOneBareRulePath(resolver, r, localDirSet, fileSourceSet)
	}

	loaded.fileSources = slices.Sorted(maps.Keys(fileSourceSet))
	loaded.localHookDirs = slices.Sorted(maps.Keys(localDirSet))
	return loaded
}

func populateOneBareRulePath(
	resolver *bareResolver,
	r rule.InstRule,
	localDirSet, fileSourceSet map[string]struct{},
) {
	switch rt := r.(type) {
	case *rule.InstFuncRule:
		populateBareFuncRulePath(resolver, rt, localDirSet)
	case *rule.InstFileRule:
		populateBareFileRulePath(resolver, rt, localDirSet, fileSourceSet)
	}
	for _, impPath := range bareRuleImports(r) {
		recordBareLocalImport(resolver, impPath, localDirSet)
	}
}

func populateBareFuncRulePath(
	resolver *bareResolver,
	rt *rule.InstFuncRule,
	localDirSet map[string]struct{},
) {
	if rt.Path == "" || rt.Path == util.InternalPath {
		return
	}
	dir, _, isModCache, err := resolver.resolvePackageLocation(rt.Path)
	if err != nil {
		return
	}
	rt.ResolvedPath = dir
	if !isModCache {
		localDirSet[dir] = struct{}{}
	}
}

func populateBareFileRulePath(
	resolver *bareResolver,
	rt *rule.InstFileRule,
	localDirSet, fileSourceSet map[string]struct{},
) {
	if rt.Path == "" || rt.Path == util.InternalPath {
		return
	}
	dir, _, isModCache, err := resolver.resolvePackageLocation(rt.Path)
	if err != nil {
		return
	}
	rt.ResolvedPath = dir
	fileSourceSet[filepath.Join(dir, rt.File)] = struct{}{}
	if !isModCache {
		localDirSet[dir] = struct{}{}
	}
	for _, linkPath := range rt.LinkPaths() {
		recordBareLocalImport(resolver, linkPath, localDirSet)
	}
}

func recordBareLocalImport(resolver *bareResolver, impPath string, localDirSet map[string]struct{}) {
	if impPath == "" || impPath == util.InternalPath {
		return
	}
	if dir, _, isModCache, err := resolver.resolvePackageLocation(impPath); err == nil && !isModCache {
		localDirSet[dir] = struct{}{}
	}
}

func verifyMatchedBareRulePaths(resolver *bareResolver, matched *rule.InstRuleSet) error {
	for _, file := range slices.Sorted(maps.Keys(matched.FuncRules)) {
		for _, fr := range matched.FuncRules[file] {
			if fr.Path == "" || fr.Path == util.InternalPath || fr.ResolvedPath != "" {
				continue
			}
			dir, _, _, err := resolver.resolvePackageLocation(fr.Path)
			if err != nil {
				return ex.Wrapf(err, "resolving hook path %q for rule %q", fr.Path, fr.GetName())
			}
			fr.ResolvedPath = dir
		}
	}
	for _, fr := range matched.FileRules {
		if fr.Path == "" || fr.Path == util.InternalPath || fr.ResolvedPath != "" {
			continue
		}
		dir, _, _, err := resolver.resolvePackageLocation(fr.Path)
		if err != nil {
			return ex.Wrapf(err, "resolving file rule path %q for rule %q", fr.Path, fr.GetName())
		}
		fr.ResolvedPath = dir
	}
	return nil
}

func validateBareRootTargets(idx *matcher.RuleIndex, rootModulePaths []string) error {
	if !idx.UsesRoot() || len(rootModulePaths) > 0 {
		return nil
	}
	for _, gr := range idx.GlobRules {
		if gr.Target.UsesRoot() {
			return ex.Newf("rule %q uses target %q, but no root module was found",
				gr.Rule.GetName(), rule.TargetRoot)
		}
	}
	return nil
}

func bareRulesDigest(ctx context.Context) (string, error) {
	resolver, err := newBareResolver("")
	if err != nil {
		return "", err
	}
	loaded, err := loadBareRules(ctx, resolver)
	if err != nil {
		return "", err
	}
	return computeBareRulesDigest(resolver, loaded)
}

func computeBareRulesDigest(resolver *bareResolver, loaded *bareLoadedRules) (string, error) {
	idx := matcher.NewRuleIndex(loaded.rules)
	if err := validateBareRootTargets(idx, resolver.rootModulePaths); err != nil {
		return "", err
	}

	h := sha256.New()
	_, _ = h.Write([]byte(bareDigestDomainTag))
	_, _ = fmt.Fprintf(h, "goos=%s\ngoarch=%s\ncgo=%s\ntags=%s\n",
		resolver.goos, resolver.goarch, strconv.FormatBool(resolver.cgoEnabled), strings.Join(resolver.tags, ","))
	if idx.UsesRoot() {
		_, _ = fmt.Fprintf(h, "roots=%s\n", strings.Join(resolver.rootModulePaths, ","))
	}

	if err := hashCanonicalRules(h, "runtime", toolruntime.Rules()); err != nil {
		return "", err
	}
	writeDigestEntry(h, "gls", toolruntime.GLSFileName, toolruntime.RuntimeGLSSource)

	if err := hashCanonicalRules(h, "rules", loaded.rules); err != nil {
		return "", err
	}

	for _, filePath := range loaded.fileSources {
		data, err := os.ReadFile(filePath)
		if err != nil {
			return "", ex.Wrapf(err, "reading add_file source %s for digest", filePath)
		}
		writeDigestEntry(h, "add_file", filepath.Clean(filePath), data)
	}

	if err := hashLocalHookDirs(h, loaded.localHookDirs); err != nil {
		return "", err
	}

	for _, manifest := range resolver.manifestFiles {
		data, err := os.ReadFile(manifest)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", ex.Wrapf(err, "reading manifest %s for digest", manifest)
		}
		writeDigestEntry(h, "manifest", filepath.Clean(manifest), data)
	}

	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	return util.ShortSHA256Sum(sum), nil
}

func hashCanonicalRules(h hash.Hash, section string, rules []rule.InstRule) error {
	keys := make([]string, 0, len(rules))
	for _, r := range rules {
		key, err := matcher.CanonicalRuleJSON(r, nil)
		if err != nil {
			return err
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	_, _ = fmt.Fprintf(h, "%s=%d\n", section, len(keys))
	for _, key := range keys {
		_, _ = fmt.Fprintf(h, "%d:%s\n", len(key), key)
	}
	return nil
}

func hashLocalHookDirs(h hash.Hash, dirs []string) error {
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return ex.Wrapf(err, "reading local hook directory %s for digest", dir)
		}
		files := make([]string, 0, len(entries))
		for _, entry := range entries {
			if util.IsHookSourceFile(entry.Name(), entry.IsDir()) {
				files = append(files, filepath.Join(dir, entry.Name()))
			}
		}
		slices.Sort(files)
		for _, filePath := range files {
			data, readErr := os.ReadFile(filePath)
			if readErr != nil {
				return ex.Wrapf(readErr, "reading local hook source %s for digest", filePath)
			}
			writeDigestEntry(h, "hook", filepath.Clean(filePath), data)
		}
	}
	return nil
}

func writeDigestEntry(h hash.Hash, kind, name string, data []byte) {
	_, _ = fmt.Fprintf(h, "%s:%d:%s:%d\n", kind, len(name), name, len(data))
	_, _ = h.Write(data)
	_, _ = h.Write([]byte("\n"))
}

func bareIndexTargetsPackage(idx *matcher.RuleIndex, pkgPath string, rootModulePaths []string) bool {
	if len(idx.ExactRules[pkgPath]) > 0 {
		return true
	}
	for _, gr := range idx.GlobRules {
		if gr.Target.Matches(pkgPath, rootModulePaths) {
			return true
		}
	}
	return false
}

func (ip *instrumentPhase) prepareBareImportContext(resolver *bareResolver, rules []rule.InstRule) error {
	if err := ip.ensureImportConfig(); err != nil {
		return err
	}
	ip.setBareBuildContext(resolver)
	ip.importNames = resolveBareImportNames(resolver, ip.getBuildContext(), ip.importConfig, rules)
	return nil
}

func (ip *instrumentPhase) matchBarePackage(
	ctx context.Context,
	resolver *bareResolver,
	idx *matcher.RuleIndex,
	rules []rule.InstRule,
	dep *matcher.Dependency,
) (*rule.InstRuleSet, error) {
	if !bareIndexTargetsPackage(idx, dep.ImportPath, resolver.rootModulePaths) {
		set := rule.NewInstRuleSet(dep.ImportPath)
		set.IsTest = dep.IsTest
		if err := matcher.MarkIgnoredCallFiles(dep, set); err != nil {
			return nil, err
		}
		return set, nil
	}
	if err := ip.prepareBareImportContext(resolver, rules); err != nil {
		return nil, err
	}
	m := &matcher.Matcher{
		Logger:          ip.logger,
		ResolvedNames:   ip.importNames,
		RootModulePaths: resolver.rootModulePaths,
		CanCallMethod: func(d *matcher.Dependency, r rule.InstRule) bool {
			cr, ok := r.(*rule.InstCallRule)
			if !ok || cr.MethodCall == "" || d.ImportPath == cr.ImportPath {
				return true
			}
			if !ip.importConfigLoaded || ip.importConfigPath == "" {
				return true
			}
			return len(ip.importConfig.PackageFile) > 0
		},
	}
	return m.RunMatch(ctx, dep, idx.ExactRules, idx.GlobRules)
}

func (ip *instrumentPhase) loadBareCompileRuleSets(
	ctx context.Context,
	pkgPath string,
) ([]*rule.InstRuleSet, bool, error) {
	sources, err := collectCompileSources(ip.compileArgs)
	if err != nil {
		return nil, false, err
	}
	isTest := util.IsTestBuild(sources)

	resolver, err := newBareResolver("")
	if err != nil {
		return nil, false, err
	}
	loaded, err := loadBareRules(ctx, resolver)
	if err != nil {
		return nil, false, err
	}
	idx := matcher.NewRuleIndex(loaded.rules)
	if err = validateBareRootTargets(idx, resolver.rootModulePaths); err != nil {
		return nil, false, err
	}

	dep := &matcher.Dependency{
		ImportPath: pkgPath,
		Version:    resolver.resolveSourceVersion(pkgPath, sources),
		Sources:    sources,
		IsTest:     isTest,
	}

	matched, err := ip.matchBarePackage(ctx, resolver, idx, loaded.rules, dep)
	if err != nil {
		return nil, false, err
	}

	if pkgPath == toolruntime.TargetRuntime && !isTest {
		matched = mergeBareRuntimeGLS(matched, sources)
	}

	if matched == nil || matched.IsEmpty() {
		return nil, true, nil
	}
	if err = verifyMatchedBareRulePaths(resolver, matched); err != nil {
		return nil, false, err
	}
	if ip.importNames == nil {
		if err = ip.prepareBareImportContext(resolver, nil); err != nil {
			return nil, false, err
		}
	}
	return []*rule.InstRuleSet{matched}, false, nil
}

func (ip *instrumentPhase) setBareBuildContext(resolver *bareResolver) {
	if ip.buildContext != nil {
		return
	}
	bctx := build.Default
	bctx.GOOS = resolver.goos
	bctx.GOARCH = resolver.goarch
	bctx.CgoEnabled = resolver.cgoEnabled
	bctx.BuildTags = slices.Clone(resolver.tags)
	ip.buildContext = &bctx
}

func collectCompileSources(args []string) ([]string, error) {
	sources := make([]string, 0)
	for _, arg := range args {
		if !util.IsGoFile(arg) {
			continue
		}
		abs, err := filepath.Abs(arg)
		if err != nil {
			return nil, ex.Wrapf(err, "resolving compile source %q", arg)
		}
		sources = append(sources, abs)
	}
	return sources, nil
}

func mergeBareRuntimeGLS(matched *rule.InstRuleSet, sources []string) *rule.InstRuleSet {
	var runtime2File, procFile string
	for _, src := range sources {
		switch filepath.Base(src) {
		case "runtime2.go":
			runtime2File = src
		case "proc.go":
			procFile = src
		}
	}
	glsSet := toolruntime.BuildRuleSet(runtime2File, procFile)
	if matched == nil || matched.IsEmpty() {
		return glsSet
	}
	matched.Merge(glsSet)
	return matched
}

func resolveBareImportNames(
	resolver *bareResolver,
	bctx *build.Context,
	cfg imports.ImportConfig,
	rules []rule.InstRule,
) map[string]string {
	candidates := make(map[string]struct{}, len(cfg.PackageFile))
	addCandidate := func(impPath string) {
		if impPath == "" || impPath == util.InternalPath || impPath == "C" {
			return
		}
		candidates[impPath] = struct{}{}
	}

	for impPath := range cfg.PackageFile {
		addCandidate(impPath)
	}
	for _, r := range rules {
		for _, impPath := range bareRuleImports(r) {
			addCandidate(impPath)
		}
		switch rt := r.(type) {
		case *rule.InstFuncRule:
			addCandidate(rt.Path)
		case *rule.InstFileRule:
			addCandidate(rt.Path)
			for _, lp := range rt.Links {
				addCandidate(lp)
			}
		case *rule.InstCallRule:
			addCandidate(rt.ImportPath)
		case *rule.InstLitRule:
			addCandidate(rt.ImportPath)
		}
	}

	names := make(map[string]string, len(candidates))
	names[unsafePackageName] = unsafePackageName
	names["C"] = "C"

	var expImporter *exportImporter
	for impPath := range candidates {
		if _, resolved := names[impPath]; resolved {
			continue
		}
		if pkgName, ok := importNameFromArchive(impPath, cfg, &expImporter); ok {
			names[impPath] = pkgName
			continue
		}
		if pkgName := importNameFromSource(resolver, bctx, impPath); pkgName != "" {
			names[impPath] = pkgName
		}
	}

	for srcPath, mappedPath := range cfg.ImportMap {
		if pkgName, ok := names[mappedPath]; ok {
			names[srcPath] = pkgName
		}
	}
	return names
}

func importNameFromArchive(impPath string, cfg imports.ImportConfig, expImporter **exportImporter) (string, bool) {
	if _, hasArchive := cfg.PackageFile[impPath]; !hasArchive {
		return "", false
	}
	if *expImporter == nil {
		*expImporter = newExportImporter(token.NewFileSet(), cfg.PackageFile, cfg.ImportMap)
	}
	pkg, err := (*expImporter).Import(impPath)
	if err != nil || pkg == nil || pkg.Name() == "" {
		return "", false
	}
	return pkg.Name(), true
}

func importNameFromSource(resolver *bareResolver, bctx *build.Context, impPath string) string {
	if dir, _, _, err := resolver.resolvePackageLocation(impPath); err == nil {
		if pkgName := packageNameFromDir(dir, bctx); pkgName != "" {
			return pkgName
		}
	}
	if bctx != nil && bctx.GOROOT != "" {
		gorootDir := filepath.Join(bctx.GOROOT, "src", filepath.FromSlash(impPath))
		if isDir(gorootDir) {
			return packageNameFromDir(gorootDir, bctx)
		}
	}
	return ""
}

func packageNameFromDir(dir string, bctx *build.Context) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	if bctx == nil {
		bctx = &build.Default
	}
	for _, entry := range entries {
		name := entry.Name()
		if !util.IsHookSourceFile(name, entry.IsDir()) {
			continue
		}
		match, matchErr := bctx.MatchFile(dir, name)
		if matchErr != nil || !match {
			continue
		}
		if pkgName, parseErr := ast.ParsePackageName(filepath.Join(dir, name)); parseErr == nil && pkgName != "" {
			return pkgName
		}
	}
	return ""
}
