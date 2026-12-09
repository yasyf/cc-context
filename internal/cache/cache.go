// Package cache manages cc-context's on-disk cache: directory resolution,
// atomic file installs, and cross-process advisory locking.
package cache

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/yasyf/cc-context/internal/render"
)

// Dir resolves (and creates) the cache directory joined from sub, rooted at
// the $CLAUDE_PLUGIN_DATA ctx carries for its children when set, else the
// process's, else the user cache dir under "cc-context".
func Dir(ctx context.Context, sub ...string) (string, error) {
	return dirUnder(render.Getenv(ctx, "CLAUDE_PLUGIN_DATA"), sub...)
}

// UserDir is [Dir] without the CLAUDE_PLUGIN_DATA override, for state every ccx
// invocation of this user must agree on wherever it was launched from.
func UserDir(sub ...string) (string, error) {
	return dirUnder("", sub...)
}

// Roots lists every root Dir can resolve under, the one it uses for ctx first:
// the $CLAUDE_PLUGIN_DATA ctx carries when set, then the user cache dir's
// "cc-context" when it resolves.
func Roots(ctx context.Context) []string {
	var roots []string
	if data := render.Getenv(ctx, "CLAUDE_PLUGIN_DATA"); data != "" {
		roots = append(roots, data)
	}
	if base, err := os.UserCacheDir(); err == nil {
		roots = append(roots, filepath.Join(base, userDirName))
	}
	return roots
}

const userDirName = "cc-context"

func dirUnder(root string, sub ...string) (string, error) {
	if root == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("resolve user cache dir: %w", err)
		}
		root = filepath.Join(base, userDirName)
	}
	dir := filepath.Join(append([]string{root}, sub...)...)
	if err := os.MkdirAll(dir, 0o750); err != nil { //nolint:gosec // rooted at CLAUDE_PLUGIN_DATA or the OS user cache dir, not user free-text
		return "", fmt.Errorf("create cache dir %q: %w", dir, err)
	}
	return dir, nil
}

// Store atomically installs data at path with perm: it writes a sibling temp
// file, chmods it, and renames it over path.
func Store(path string, data []byte, perm os.FileMode) error {
	return StoreFrom(path, perm, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// StoreFrom atomically installs what write produces at path with perm, as Store
// does, streaming it through a buffer instead of holding it whole in memory.
func StoreFrom(path string, perm os.FileMode, write func(io.Writer) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".cache-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()

	buf := bufio.NewWriterSize(tmp, 1<<20)
	if err := write(buf); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %q: %w", path, err)
	}
	if err := buf.Flush(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %q: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %q: %w", path, err)
	}
	if err := os.Chmod(tmp.Name(), perm); err != nil {
		return fmt.Errorf("chmod %q: %w", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("install %q: %w", path, err)
	}
	return nil
}

// WithLock runs fn while holding an exclusive OS advisory lock on
// dir/.<name>.lock, retrying acquisition until it succeeds or ctx is done. The
// kernel releases the lock on process death, so a killed holder leaves no
// stale lock; the lockfile stays in place (removing a locked file is racy).
func WithLock(ctx context.Context, dir, name string, fn func() error) error {
	path := filepath.Join(dir, "."+name+".lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // lockfile path is under the trusted cache dir
	if err != nil {
		return fmt.Errorf("open lock %q: %w", path, err)
	}
	if err := flockExclusive(ctx, f); err != nil {
		_ = f.Close()
		return fmt.Errorf("acquire lock %q: %w", path, err)
	}
	defer func() {
		_ = flockUnlock(f)
		_ = f.Close()
	}()
	return fn()
}

// TryWithLock runs fn while holding an exclusive OS advisory lock on
// dir/.<name>.lock if it can be acquired without waiting, reporting whether fn ran.
func TryWithLock(ctx context.Context, dir, name string, fn func() error) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	path := filepath.Join(dir, "."+name+".lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // lockfile path is under the trusted cache dir
	if err != nil {
		return false, fmt.Errorf("open lock %q: %w", path, err)
	}
	acquired, err := flockTryExclusive(f)
	if err != nil || !acquired {
		_ = f.Close()
		if err != nil {
			return false, fmt.Errorf("acquire lock %q: %w", path, err)
		}
		return false, nil
	}
	defer func() {
		_ = flockUnlock(f)
		_ = f.Close()
	}()
	return true, fn()
}
