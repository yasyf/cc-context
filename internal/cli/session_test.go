package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/sessiondocs"
)

func writeCreatedDocumentsFixture(t *testing.T, stateRoot, sessionID string) {
	t.Helper()
	dir := filepath.Join(stateRoot, "hooks", "sessions", sessionID)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir session dir: %v", err)
	}
	payload := `{
  "documents": [
    {
      "path": "/tmp/briefs/older.md",
      "modified": "2026-12-09T10:00:00-08:00",
      "title": "Older plan",
      "recorded": true
    },
    {
      "path": "/tmp/briefs/newest.md",
      "modified": "2026-12-09T19:30:00+00:00",
      "title": "Newest brief",
      "recorded": false
    },
    {
      "path": "/tmp/briefs/middle.md",
      "modified": "2026-12-09T18:45:00Z",
      "title": "Middle note",
      "recorded": true
    }
  ],
  "started": "2026-12-09T18:00:00Z",
  "backfilled": true
}`
	if err := os.WriteFile(filepath.Join(dir, "created_documents.json"), []byte(payload), 0o600); err != nil {
		t.Fatalf("write created_documents.json: %v", err)
	}
}

func TestSessionDocsCLI(t *testing.T) {
	t.Parallel()

	stateRoot := t.TempDir()
	const sid = "sess-cli-1"
	writeCreatedDocumentsFixture(t, stateRoot, sid)

	t.Run("argument json sorted newest first", func(t *testing.T) {
		t.Parallel()
		ctx := render.WithEnv(t.Context(), "CAPTAIN_HOOK_STATE_DIR="+stateRoot, "CLAUDE_CODE_SESSION_ID=")
		root := NewRootCmd()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs([]string{"session", "docs", sid, "--json"})

		if err := root.ExecuteContext(ctx); err != nil {
			t.Fatalf("ExecuteContext() error = %v", err)
		}
		var docs []sessiondocs.Document
		if err := json.Unmarshal(out.Bytes(), &docs); err != nil {
			t.Fatalf("json.Unmarshal(%q): %v", out.String(), err)
		}
		if len(docs) != 3 {
			t.Fatalf("len(docs) = %d, want 3", len(docs))
		}
		wantPaths := []string{"/tmp/briefs/newest.md", "/tmp/briefs/middle.md", "/tmp/briefs/older.md"}
		wantTitles := []string{"Newest brief", "Middle note", "Older plan"}
		wantRecorded := []bool{false, true, true}
		for i := range wantPaths {
			if docs[i].Path != wantPaths[i] {
				t.Errorf("docs[%d].Path = %q, want %q", i, docs[i].Path, wantPaths[i])
			}
			if docs[i].Title != wantTitles[i] {
				t.Errorf("docs[%d].Title = %q, want %q", i, docs[i].Title, wantTitles[i])
			}
			if docs[i].Recorded != wantRecorded[i] {
				t.Errorf("docs[%d].Recorded = %v, want %v", i, docs[i].Recorded, wantRecorded[i])
			}
		}
		if !docs[0].Modified.Equal(time.Date(2026, 12, 9, 19, 30, 0, 0, time.UTC)) {
			t.Errorf("docs[0].Modified = %v, want 2026-12-09T19:30:00Z", docs[0].Modified)
		}
	})

	t.Run("env session id human output", func(t *testing.T) {
		t.Parallel()
		ctx := render.WithEnv(t.Context(), "CAPTAIN_HOOK_STATE_DIR="+stateRoot, "CLAUDE_CODE_SESSION_ID="+sid)
		root := NewRootCmd()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs([]string{"session", "docs"})

		if err := root.ExecuteContext(ctx); err != nil {
			t.Fatalf("ExecuteContext() error = %v", err)
		}
		lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
		if len(lines) != 3 {
			t.Fatalf("len(lines) = %d, want 3: %q", len(lines), out.String())
		}
		newestTS := time.Date(2026, 12, 9, 19, 30, 0, 0, time.UTC).Local().Format("01-02 15:04 MST")
		wantFirst := "/tmp/briefs/newest.md | " + newestTS + " | Newest brief"
		if lines[0] != wantFirst {
			t.Errorf("lines[0] = %q, want %q", lines[0], wantFirst)
		}
	})

	t.Run("missing session id errors", func(t *testing.T) {
		t.Parallel()
		ctx := render.WithEnv(t.Context(), "CAPTAIN_HOOK_STATE_DIR="+stateRoot, "CLAUDE_CODE_SESSION_ID=", "PI_SESSION_ID=")
		root := NewRootCmd()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs([]string{"session", "docs"})

		err := root.ExecuteContext(ctx)
		if !errors.Is(err, sessiondocs.ErrNoSession) {
			t.Fatalf("ExecuteContext() error = %v, want ErrNoSession", err)
		}
	})

	t.Run("missing file returns empty list", func(t *testing.T) {
		t.Parallel()
		ctx := render.WithEnv(t.Context(), "CAPTAIN_HOOK_STATE_DIR="+stateRoot, "CLAUDE_CODE_SESSION_ID=")
		root := NewRootCmd()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs([]string{"session", "docs", "unknown-session", "--json"})

		if err := root.ExecuteContext(ctx); err != nil {
			t.Fatalf("ExecuteContext() error = %v", err)
		}
		if got := strings.TrimSpace(out.String()); got != "[]" {
			t.Errorf("stdout = %q, want %q", got, "[]")
		}
	})
}
