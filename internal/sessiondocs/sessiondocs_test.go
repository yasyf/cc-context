package sessiondocs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/yasyf/cc-context/internal/render"
)

func TestStateDirPrecedence(t *testing.T) {
	t.Parallel()

	ctx := render.WithEnv(t.Context(), "CAPTAIN_HOOK_STATE_DIR=/custom/state", "XDG_STATE_HOME=/xdg/state", "HOME=/home/u")
	got, err := StateDir(ctx)
	if err != nil {
		t.Fatalf("StateDir() error = %v", err)
	}
	if got != "/custom/state" {
		t.Errorf("StateDir() = %q, want %q", got, "/custom/state")
	}

	ctx = render.WithEnv(t.Context(), "CAPTAIN_HOOK_STATE_DIR=", "XDG_STATE_HOME=/xdg/state", "HOME=/home/u")
	got, err = StateDir(ctx)
	if err != nil {
		t.Fatalf("StateDir() error = %v", err)
	}
	wantXDG := filepath.Join("/xdg/state", "captain-hook")
	if got != wantXDG {
		t.Errorf("StateDir() = %q, want %q", got, wantXDG)
	}

	ctx = render.WithEnv(t.Context(), "CAPTAIN_HOOK_STATE_DIR=", "XDG_STATE_HOME=", "HOME=/home/u")
	got, err = StateDir(ctx)
	if err != nil {
		t.Fatalf("StateDir() error = %v", err)
	}
	wantDefault := filepath.Join("/home/u", ".local", "state", "captain-hook")
	if got != wantDefault {
		t.Errorf("StateDir() = %q, want %q", got, wantDefault)
	}
}

func TestLoadRejectsTraversalSessionID(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	ctx := render.WithEnv(t.Context(), "CAPTAIN_HOOK_STATE_DIR="+root, "CLAUDE_CODE_SESSION_ID=")
	if _, err := Load(ctx, "../escape"); err == nil {
		t.Fatal("Load(../escape) = nil, want error")
	}
	if err := os.MkdirAll(filepath.Join(root, "hooks", "sessions"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, err := Load(ctx, "a/b"); err == nil {
		t.Fatal("Load(a/b) = nil, want error")
	}
}
