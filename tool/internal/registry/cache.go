// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	cacheDirPerm        = 0o700
	cacheFilePerm       = 0o600
	cacheLockTimeout    = 5 * time.Second
	cacheLockRetryDelay = 50 * time.Millisecond
	cacheLockFileName   = "cache.lock"
	tufLockFileName     = "tuf.lock"
)

type cacheStore struct {
	dir string
}

func defaultCacheDir() string {
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		return ""
	}
	return filepath.Join(base, "otelc")
}

func newCacheStore(dir string) *cacheStore {
	if dir == "" {
		dir = defaultCacheDir()
	}
	return &cacheStore{dir: dir}
}

func (c *cacheStore) enabled() bool {
	return c != nil && c.dir != ""
}

func (c *cacheStore) catalogPath() string {
	return filepath.Join(c.dir, "catalog.json")
}

func (c *cacheStore) catalogBundlePath() string {
	return filepath.Join(c.dir, "catalog.json.sigstore.json")
}

func (c *cacheStore) catalogETagPath() string {
	return filepath.Join(c.dir, "catalog.etag")
}

func (c *cacheStore) releasePath(hash string) string {
	return filepath.Join(c.dir, "releases", "registry-"+hash+".json")
}

func (c *cacheStore) releaseBundlePath(hash string) string {
	return filepath.Join(c.dir, "releases", "registry-"+hash+".json.sigstore.json")
}

func withDirReadLock(ctx context.Context, dir string, fn func() error) error {
	return withDirLock(ctx, dir, cacheLockFileName, false, fn)
}

func withDirWriteLock(ctx context.Context, dir string, fn func() error) error {
	return withDirLock(ctx, dir, cacheLockFileName, true, fn)
}

func withTUFReadLock(ctx context.Context, dir string, fn func() error) error {
	return withDirLock(ctx, dir, tufLockFileName, false, fn)
}

func withTUFWriteLock(ctx context.Context, dir string, fn func() error) error {
	return withDirLock(ctx, dir, tufLockFileName, true, fn)
}

func withDirLock(ctx context.Context, dir, lockName string, exclusive bool, fn func() error) error {
	if dir == "" {
		return fn()
	}
	if err := os.MkdirAll(dir, cacheDirPerm); err != nil {
		if exclusive {
			return ex.Wrapf(err, "creating cache directory %q", dir)
		}
		// In read-only/unwritable environments, proceed without cross-process locking
		// rather than failing reads or in-memory fallbacks.
		return fn()
	}
	lockCtx, cancel := context.WithTimeout(ctx, cacheLockTimeout)
	defer cancel()

	fl := flock.New(filepath.Join(dir, lockName))
	var (
		locked  bool
		lockErr error
	)
	if exclusive {
		locked, lockErr = fl.TryLockContext(lockCtx, cacheLockRetryDelay)
	} else {
		locked, lockErr = fl.TryRLockContext(lockCtx, cacheLockRetryDelay)
	}
	if lockErr != nil {
		if !exclusive && !errors.Is(lockErr, context.DeadlineExceeded) && !errors.Is(lockErr, context.Canceled) {
			return fn()
		}
		return ex.Wrapf(lockErr, "acquiring cache lock %q", fl.Path())
	}
	if !locked {
		return ex.Newf("timed out acquiring cache lock %q", fl.Path())
	}
	defer func() { _ = fl.Unlock() }()
	return fn()
}

func (c *cacheStore) readVerifiedCatalog(
	ctx context.Context,
	v *Verifier,
) ([]byte, time.Time, string, bool) {
	if !c.enabled() {
		return nil, time.Time{}, "", false
	}
	var catBytes, bundleBytes, etagBytes []byte
	var readOK bool
	_ = withDirReadLock(ctx, c.dir, func() error {
		var err error
		catBytes, err = os.ReadFile(c.catalogPath())
		if err != nil {
			return err
		}
		bundleBytes, err = os.ReadFile(c.catalogBundlePath())
		if err != nil {
			return err
		}
		etagBytes, _ = os.ReadFile(c.catalogETagPath())
		readOK = true
		return nil
	})
	if !readOK {
		return nil, time.Time{}, "", false
	}
	// Offline cache read: never consume TUF refresh budget.
	ts, err := v.VerifyBundle(ctx, catBytes, bundleBytes, false)
	if err != nil {
		return nil, time.Time{}, "", false
	}
	return catBytes, ts, strings.TrimSpace(string(etagBytes)), true
}

type catalogCacheEntry struct {
	catBytes    []byte
	bundleBytes []byte
	verifiedTS  time.Time
	etag        string
}

// writeCatalog writes catalog.json, catalog.json.sigstore.json, and catalog.etag atomically.
// Under the write lock, it verifies any existing cached catalog so a slower concurrent process
// with an older verifiedTS cannot regress the cache.
func (c *cacheStore) writeCatalog(
	ctx context.Context,
	v *Verifier,
	entry catalogCacheEntry,
) error {
	if !c.enabled() {
		return nil
	}
	return withDirWriteLock(ctx, c.dir, func() error {
		if c.hasNewerCatalogUnlocked(ctx, v, entry.verifiedTS) {
			return nil
		}
		if err := writeCacheFileAtomic(c.catalogPath(), entry.catBytes); err != nil {
			return err
		}
		if err := writeCacheFileAtomic(c.catalogBundlePath(), entry.bundleBytes); err != nil {
			return err
		}
		if entry.etag != "" {
			if err := writeCacheFileAtomic(c.catalogETagPath(), []byte(entry.etag)); err != nil {
				return err
			}
		} else {
			_ = os.Remove(c.catalogETagPath())
		}
		return nil
	})
}

func (c *cacheStore) hasNewerCatalogUnlocked(ctx context.Context, v *Verifier, verifiedTS time.Time) bool {
	if v == nil {
		return false
	}
	existingCat, catErr := os.ReadFile(c.catalogPath())
	existingBundle, bundleErr := os.ReadFile(c.catalogBundlePath())
	if catErr != nil || bundleErr != nil {
		return false
	}
	existingTS, verifyErr := v.VerifyBundle(ctx, existingCat, existingBundle, false)
	if verifyErr != nil {
		return false
	}
	return verifiedTS.IsZero() || verifiedTS.Before(existingTS)
}

func (c *cacheStore) readVerifiedRelease(ctx context.Context, v *Verifier, hash string) ([]byte, bool) {
	if !c.enabled() || ValidateRegistryHash(hash) != nil {
		return nil, false
	}
	var relBytes, bundleBytes []byte
	var readOK bool
	_ = withDirReadLock(ctx, c.dir, func() error {
		var err error
		relBytes, err = os.ReadFile(c.releasePath(hash))
		if err != nil {
			return err
		}
		bundleBytes, err = os.ReadFile(c.releaseBundlePath(hash))
		if err != nil {
			return err
		}
		readOK = true
		return nil
	})
	if !readOK {
		return nil, false
	}
	// Offline cache read: never consume TUF refresh budget.
	if _, verifyErr := v.VerifyBundle(ctx, relBytes, bundleBytes, false); verifyErr != nil {
		return nil, false
	}
	return relBytes, true
}

func (c *cacheStore) writeRelease(ctx context.Context, hash string, relBytes, bundleBytes []byte) error {
	if !c.enabled() {
		return nil
	}
	if err := ValidateRegistryHash(hash); err != nil {
		return err
	}
	return withDirWriteLock(ctx, c.dir, func() error {
		if err := writeCacheFileAtomic(c.releasePath(hash), relBytes); err != nil {
			return err
		}
		return writeCacheFileAtomic(c.releaseBundlePath(hash), bundleBytes)
	})
}

func writeCacheFileAtomic(targetPath string, content []byte) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, cacheDirPerm); err != nil {
		return ex.Wrapf(err, "creating cache directory %q", dir)
	}
	return util.WriteFileAtomic(targetPath, content, cacheFilePerm)
}

// maxTimestamp returns the latest non-zero timestamp among candidates.
func maxTimestamp(candidates ...time.Time) time.Time {
	var best time.Time
	for _, ts := range candidates {
		if ts.IsZero() {
			continue
		}
		if best.IsZero() || ts.After(best) {
			best = ts
		}
	}
	return best
}
