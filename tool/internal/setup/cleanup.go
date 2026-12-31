// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"fmt"
	"os"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
)

// Cleanup removes artifacts created by the setup and build phases.
// It is idempotent and best-effort: individual failures are logged as warnings
// but do not stop the overall cleanup.
//
// When cleanAll is false, backed-up files are restored and the generated runtime
// file is removed, but the build files are kept for debugging. When cleanAll is
// true, they are also removed.
//
// Cleanup runs under the build lock; GoBuild's deferred call reuses the
// surrounding lock via the context marker instead of re-acquiring it.
func Cleanup(ctx context.Context, cleanAll bool) error {
	return withBuildLock(ctx, "", func(ctx context.Context) error {
		return cleanupLocked(ctx, cleanAll)
	})
}

func cleanupLocked(ctx context.Context, cleanAll bool) error {
	logger := util.LoggerFromContext(ctx)
	stateManager, found := stateManagerFromContext(ctx)
	if !found {
		var err error
		stateManager, err = loadStateManager()
		if err != nil {
			return err
		}
	}

	reverted := true
	var revertErr error
	if stateManager != nil {
		if err := stateManager.Revert(); err != nil {
			reverted = false
			revertErr = err
			logger.WarnContext(ctx, "failed to revert state", "error", err)
		}

		// If Revert succeeded, discard the consumed state.
		if reverted {
			if discardErr := stateManager.Discard(); discardErr != nil {
				logger.WarnContext(ctx, "failed to discard consumed state", "error", discardErr)
			}
		}
	}

	if !reverted {
		// The manifest and snapshots under .otelc-build/state are the only
		// way left to restore go.mod/go.sum; deleting them now would strand
		// the tree with replace directives pointing at removed directories.
		_, _ = fmt.Fprintf(os.Stderr, "Warning: state could not be fully reverted; "+
			"original file snapshots remain available for recovery at: %s\n",
			util.GetWorkTemp(stateDir))
		if !cleanAll {
			return ex.Wrapf(revertErr, "reverting modified project files (snapshots kept at %s)",
				util.GetWorkTemp(stateDir))
		}
		return nil
	}

	if cleanAll {
		// Remove the build files last, both the ones in the project and the
		// ones a go build or go install keeps in the user cache directory.
		dirs := []string{util.GetWorkTempDir()}
		if cached, err := util.CachedBuildDir(); err == nil {
			dirs = append(dirs, cached)
		}
		for _, dir := range dirs {
			if err := os.RemoveAll(dir); err != nil {
				logger.WarnContext(ctx, "failed to remove build temp dir", "error", err)
			}
		}
	} else {
		logger.InfoContext(ctx, "keeping build working directory for debugging",
			"path", util.GetBuildTempDir(),
			"cleanup", "otelc cleanup")
	}

	return nil
}

// removeCachedBuildDir removes the files of a successful build when they are
// not in the project, where the user would look for them. It must run under the
// build lock, because builds with the same work directory share the directory.
// Builds that compile outside the lock can still be using it, so it stays when
// they are enabled. A failure is ignored: the next build replaces the files.
func removeCachedBuildDir(ctx context.Context) {
	if !util.BuildDirInCache() || unlockedCompileEnabled() {
		return
	}
	// Windows cannot delete the open debug.log.
	if writer := util.LogWriterFromContext(ctx); writer != nil {
		_ = writer.Close()
	}
	_ = os.RemoveAll(util.GetBuildTempDir())
}

// reportCachedBuildDir tells the user where the files of a failed build are
// when they are not in the project.
func reportCachedBuildDir() {
	dir := util.GetBuildTempDir()
	if !util.BuildDirInCache() || !util.PathExists(dir) {
		return
	}
	_, _ = fmt.Fprintf(os.Stderr,
		"otelc: the files of the failed build are in %s; run \"otelc cleanup\" to remove them\n", dir)
}

// restoreInterruptedBuild restores the files that an earlier build changed
// and did not restore, because it was killed or its restore failed. Such a
// build leaves its manifest behind. A new build snapshots go.mod as it finds
// it, so without this step the replace directives of the earlier build would
// become the original go.mod of this one, and every later restore would put
// them back.
//
// It runs under the build lock, before the build tracks any file. Nothing is
// done when no manifest exists.
func restoreInterruptedBuild(ctx context.Context) error {
	stateManager, err := loadStateManager()
	if err != nil {
		return err
	}
	if stateManager == nil {
		return nil
	}

	logger := util.LoggerFromContext(ctx)
	logger.WarnContext(ctx, "restoring the files of an interrupted build")
	_, _ = fmt.Fprintf(os.Stderr, "Warning: a previous otelc build did not finish; restoring its go.mod and "+
		"related files before building\n")

	if err = stateManager.Revert(); err != nil {
		return ex.Wrapf(err, "restoring the files of an interrupted build; "+
			"the snapshots are kept in %s", util.GetWorkTemp(stateDir))
	}
	if err = stateManager.Discard(); err != nil {
		logger.WarnContext(ctx, "failed to discard consumed state", "error", err)
	}
	return nil
}
