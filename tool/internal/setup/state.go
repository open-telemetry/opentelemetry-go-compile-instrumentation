// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	stateDir      = "state"
	stateFileName = "state.json"
	goWorkOff     = "off"
	goWorkSumFile = "go.work.sum"
)

// stateManager tracks the original state of files so they can later be restored.
//
// Files that exist when tracked are snapshotted into the state directory. It is
// always in the work directory, also when the other files of the build are not:
// the state is only valid for the checkout it was taken from, and git clean or
// a new clone at the same path must remove it.
//
// Files that do not exist when tracked are recorded and removed during Revert if
// they are later created.
//
// stateManager is not safe for concurrent use.
type stateManager struct {
	files map[string]bool // true = existed when tracked
}

// newStateManager returns an empty stateManager.
func newStateManager() *stateManager {
	return &stateManager{
		files: make(map[string]bool),
	}
}

// loadStateManager loads a previously committed stateManager from disk.
//
// If no state has been committed, it returns (nil, nil).
//
//nolint:nilnil // nil is returned when the state file does not exist
func loadStateManager() (*stateManager, error) {
	f := util.GetWorkTemp(stateFileName)
	if !util.PathExists(f) {
		return nil, nil
	}

	file, err := os.Open(f)
	if err != nil {
		return nil, ex.Wrapf(err, "failed to open state file %s", f)
	}
	defer file.Close()

	var entries []string
	if err = json.NewDecoder(file).Decode(&entries); err != nil {
		return nil, ex.Wrapf(err, "failed to decode state JSON from file %s", f)
	}

	s := newStateManager()
	for _, entry := range entries {
		if e, ok := strings.CutPrefix(entry, "-"); ok {
			s.files[e] = false
		} else {
			s.files[entry] = true
		}
	}

	return s, nil
}

type stateManagerKey struct{}

// contextWithStateManager returns a copy of ctx containing s.
func contextWithStateManager(ctx context.Context, s *stateManager) context.Context {
	return context.WithValue(ctx, stateManagerKey{}, s)
}

// stateManagerFromContext returns the stateManager stored in ctx.
//
// If ctx does not contain a stateManager, a new empty stateManager is returned
// along with false.
func stateManagerFromContext(ctx context.Context) (*stateManager, bool) {
	s, ok := ctx.Value(stateManagerKey{}).(*stateManager)
	if !ok {
		return newStateManager(), false
	}
	return s, true
}

// getBackupFiles lists the files setup may rewrite for the modules in moduleDirs
// and for the go.work.sum of the workspace that dir belongs to. dir is the
// directory the go command builds in (see buildDir), "" for the current one.
func getBackupFiles(ctx context.Context, dir string, moduleDirs []string) ([]string, error) {
	var files []string

	dirs := normalizeModuleDirs(moduleDirs)
	// Find all go.mod, go.sum, and tool files
	for _, moduleDir := range dirs {
		goModFile := modFilePath(ctx, moduleDir)
		goSumFile := sumFilePath(ctx, moduleDir)
		canonical := filepath.Join(moduleDir, toolFileCanonical)
		alias := filepath.Join(moduleDir, toolFileAlias)

		if util.PathExists(goModFile) {
			files = append(files, goModFile)
			files = append(files, goSumFile)

			// If otelc.tool.go exists, use it (it may get modified)
			// Otherwise, use the canonical path (it may get generated or modified)
			toolFile := canonical
			if !util.PathExists(canonical) && util.PathExists(alias) {
				toolFile = alias
			}

			files = append(files, toolFile)
		}
	}

	// Find go.work.sum if go.work exists
	goWorkCmd := exec.CommandContext(ctx, "go", "env", "GOWORK")
	goWorkCmd.Dir = dir
	goWorkOutput, err := goWorkCmd.Output()
	if err != nil {
		return nil, ex.Wrapf(err, "failed to get GOWORK environment variable")
	}
	goWorkPath := strings.TrimSpace(string(goWorkOutput))
	if goWorkPath != "" && goWorkPath != goWorkOff {
		goWorkSumPath := filepath.Join(filepath.Dir(goWorkPath), goWorkSumFile)
		files = append(files, goWorkSumPath)
	}

	return files, nil
}

// tracksWorkspace reports whether s tracks the go.work.sum of a workspace.
func (s *stateManager) tracksWorkspace() bool {
	for path := range s.files {
		if filepath.Base(path) == goWorkSumFile {
			return true
		}
	}
	return false
}

func stateSnapshotPath(path string) string {
	p := filepath.Clean(path)
	sum := sha256.Sum256([]byte(p))
	return filepath.Base(p) + "." + hex.EncodeToString(sum[:])
}

// TrackAll calls Track for each path.
func (s *stateManager) TrackAll(paths ...string) error {
	var err error
	for _, path := range paths {
		err = ex.Join(err, s.Track(path))
	}
	return err
}

// Track records the current state of path.
//
// If path exists, it is snapshotted and will be restored by Revert.
// If path does not exist, it is recorded so Revert will remove it if it is
// later created.
//
// The updated state is persisted to disk before Track returns, so a build
// killed at any later point (SIGKILL, OOM, CI cancellation) leaves behind a
// manifest from which `otelc cleanup` or the next build can restore the tree.
//
// Duplicate calls for the same path are ignored.
func (s *stateManager) Track(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return ex.Wrapf(err, "failed to get absolute path for %s", path)
	}

	abs = filepath.Clean(abs)
	if _, ok := s.files[abs]; ok {
		return nil
	}

	// If the file doesn't exist, mark it for removal
	if !util.PathExists(abs) {
		s.files[abs] = false
		return s.Commit()
	}

	// If the file exists, snapshot it
	if err = util.EnsureWorkTempDir(); err != nil {
		return err
	}
	dst := filepath.Join(util.GetWorkTemp(stateDir), stateSnapshotPath(abs))
	if err = util.CopyFile(abs, dst); err != nil {
		return err
	}

	s.files[abs] = true
	return s.Commit()
}

// Commit persists the tracked state to disk so it can be restored by a future
// process. The manifest is written atomically (temp file + rename) so a crash
// mid-write never leaves a truncated manifest behind.
//
// Track calls Commit automatically; calling it directly is only needed to
// re-persist after external changes.
func (s *stateManager) Commit() error {
	if len(s.files) == 0 {
		return nil
	}

	entries := make([]string, 0, len(s.files))

	for path, exists := range s.files {
		if exists {
			entries = append(entries, path)
		} else {
			entries = append(entries, "-"+path)
		}
	}

	// Sort the entries for deterministic behavior
	sort.Strings(entries)

	bs, err := json.Marshal(entries)
	if err != nil {
		return ex.Wrapf(err, "failed to marshal state to JSON")
	}

	f := util.GetWorkTemp(stateFileName)
	if err = util.EnsureWorkTempDir(); err != nil {
		return err
	}

	return util.WriteFileAtomic(f, bs)
}

// Discard removes the persisted manifest and snapshots. Call it only after a
// successful Revert: the state is consumed, and leaving it behind would let a
// later `otelc cleanup` re-apply snapshots from a finished build.
func (s *stateManager) Discard() error {
	if len(s.files) == 0 {
		return nil
	}

	var err error
	if rmErr := os.Remove(util.GetWorkTemp(stateFileName)); rmErr != nil && !os.IsNotExist(rmErr) {
		err = ex.Join(err, rmErr)
	}
	if rmErr := os.RemoveAll(util.GetWorkTemp(stateDir)); rmErr != nil {
		err = ex.Join(err, rmErr)
	}
	if err == nil && util.BuildDirInCache() {
		// The state was the only thing this build kept in the project. The
		// directory does no harm there, so a failure to remove it is ignored.
		_ = util.RemoveUnusedWorkTempDir()
	}
	return err
}

// Revert restores all tracked files to the state they were in when tracked.
//
// Files that originally existed are restored from their snapshots. Files that
// did not exist when tracked are removed if they exist.
func (s *stateManager) Revert() error {
	if len(s.files) == 0 {
		return nil
	}

	var err error

	stateDir := util.GetWorkTemp(stateDir)

	for path, existed := range s.files {
		if !existed {
			if util.PathExists(path) {
				err = ex.Join(err, os.Remove(path))
			}
			continue
		}

		src := filepath.Join(stateDir, stateSnapshotPath(path))
		err = ex.Join(err, util.CopyFile(src, path))
	}

	return err
}
