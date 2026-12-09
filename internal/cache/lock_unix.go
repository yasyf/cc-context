//go:build !windows

package cache

import (
	"context"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

func flockTryExclusive(f *os.File) (bool, error) {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err == nil {
		return true, nil
	}
	if err == unix.EWOULDBLOCK {
		return false, nil
	}
	return false, err
}

func flockExclusive(ctx context.Context, f *os.File) error {
	for {
		acquired, err := flockTryExclusive(f)
		if err != nil {
			return err
		}
		if acquired {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// flockUnlock releases the advisory lock held on f.
func flockUnlock(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_UN)
}
