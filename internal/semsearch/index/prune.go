package index

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/yasyf/cc-context/internal/cache"
)

const pruneLockWait = time.Second

// Prune deletes the index files of caches whose worktree is gone or that went
// unused for maxAge, keeping the newest index of each family and variant as a
// seed and skipping any another process holds locked, then the shared segments
// no remaining index names.
func Prune(ctx context.Context, maxAge time.Duration) error {
	base, err := semsearchDir(ctx)
	if err != nil {
		return err
	}
	repos, err := os.ReadDir(base)
	if err != nil {
		return err
	}
	keep := newestFamilySeeds(base)
	cutoff := time.Now().Add(-maxAge)
	for _, repo := range repos {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !repo.IsDir() || !isKey(repo.Name()) {
			continue
		}
		pruneRepo(ctx, filepath.Join(base, repo.Name()), cutoff, keep)
	}
	sweepSegments(ctx, base)
	return nil
}

func pruneRepo(ctx context.Context, repoDir string, cutoff time.Time, keep map[string]bool) {
	if unversioned := func() bool { return hasManifest(repoDir) }; unversioned() {
		removeLocked(ctx, repoDir, unversioned)
	}
	variants, err := os.ReadDir(repoDir)
	if err != nil {
		return
	}
	for _, v := range variants {
		if !v.IsDir() {
			continue
		}
		dir := filepath.Join(repoDir, v.Name())
		if keep[filepath.Clean(dir)] {
			continue
		}
		stale := func() bool { return hasManifest(dir) && (worktreeGone(repoDir) || lastUsedBefore(dir, cutoff)) }
		if stale() {
			removeLocked(ctx, dir, stale)
		}
	}
}

func newestFamilySeeds(base string) map[string]bool {
	families, err := os.ReadDir(filepath.Join(base, seedsDir))
	if err != nil {
		return nil
	}
	keep := map[string]bool{}
	for _, fam := range families {
		if !fam.IsDir() || !isKey(fam.Name()) {
			continue
		}
		famPath := filepath.Join(base, seedsDir, fam.Name())
		variants, err := os.ReadDir(famPath)
		if err != nil {
			continue
		}
		for _, v := range variants {
			if !v.IsDir() || !isKey(v.Name()) {
				continue
			}
			if dir := newestPointer(filepath.Join(famPath, v.Name())); dir != "" {
				keep[dir] = true
			}
		}
	}
	return keep
}

func newestPointer(varDir string) string {
	entries, err := os.ReadDir(varDir)
	if err != nil {
		return ""
	}
	var newest string
	var newestTime time.Time
	for _, e := range entries {
		if !isKey(e.Name()) {
			continue
		}
		raw := readPointer(filepath.Join(varDir, e.Name()))
		if raw == "" {
			continue
		}
		dir := filepath.Clean(raw)
		fi, err := os.Stat(filepath.Join(dir, manifestFile))
		if err != nil {
			continue
		}
		if newest == "" || fi.ModTime().After(newestTime) {
			newest, newestTime = dir, fi.ModTime()
		}
	}
	return newest
}

func worktreeGone(repoDir string) bool {
	root, err := os.ReadFile(filepath.Join(repoDir, rootFile)) //nolint:gosec // path is under the trusted cache dir
	if err != nil {
		return true
	}
	_, err = os.Stat(string(root)) //nolint:gosec // root is the path Load recorded, read back from the trusted cache dir
	return errors.Is(err, os.ErrNotExist)
}

func lastUsedBefore(dir string, cutoff time.Time) bool {
	fi, err := os.Stat(filepath.Join(dir, lastUsedFile))
	return err != nil || fi.ModTime().Before(cutoff)
}

// removeLocked deletes the index files but keeps dir and its lockfile, so a Load
// already queued on the lock still excludes every later one.
func removeLocked(ctx context.Context, dir string, stale func() bool) {
	lockCtx, cancel := context.WithTimeout(ctx, pruneLockWait)
	defer cancel()
	_ = cache.WithLock(lockCtx, dir, "index", func() error {
		if !stale() {
			return nil
		}
		for _, name := range []string{manifestFile, chunksFile, legacyChunksFile, vectorsFile, termsFile, lastUsedFile} {
			_ = os.Remove(filepath.Join(dir, name))
		}
		return nil
	})
}

func isKey(name string) bool {
	_, err := hex.DecodeString(name)
	return len(name) == 64 && err == nil
}
