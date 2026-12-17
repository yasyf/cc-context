//go:build !windows

package format

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestRunCancelKillsProcessGroupAndDoesNotHangOnDescendantPipes(t *testing.T) {
	t.Parallel()

	holdPath := filepath.Join(t.TempDir(), "hold.fifo")
	if err := syscall.Mkfifo(holdPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	ready := make(chan struct{})
	descendantDead := make(chan struct{})
	readerErr := make(chan error, 1)
	go func() {
		f, err := os.Open(holdPath)
		if err != nil {
			readerErr <- err
			return
		}
		defer func() { _ = f.Close() }()
		buf := make([]byte, 1)
		if _, err := io.ReadFull(f, buf); err != nil {
			readerErr <- err
			return
		}
		close(ready)
		_, _ = io.ReadAll(f)
		close(descendantDead)
	}()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	script := `trap "" TERM; (trap "" TERM; exec 3>"$1"; printf r >&3; exec sleep 30) & wait`
	done := make(chan error, 1)
	go func() {
		_, _, _, err := Run(ctx, []string{"/bin/sh", "-c", script, "_", holdPath}, defaultOpts(), nil, &bytes.Buffer{})
		done <- err
	}()

	select {
	case <-ready:
	case err := <-readerErr:
		t.Fatalf("fifo reader: %v", err)
	case err := <-done:
		if f, oerr := os.OpenFile(holdPath, os.O_WRONLY, 0); oerr == nil {
			_ = f.Close()
		}
		t.Fatalf("Run exited before descendant was ready: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for descendant to start")
	}

	cancelStart := time.Now()
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run() error = %v, want context.Canceled", err)
		}
		if elapsed := time.Since(cancelStart); elapsed >= 3*time.Second {
			t.Fatalf("Run() took %v after cancel, expected prompt return", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run() hung on descendant-held pipes after cancel")
	}

	select {
	case <-descendantDead:
	case <-time.After(2 * time.Second):
		t.Fatal("descendant process survived cancel")
	}
}
