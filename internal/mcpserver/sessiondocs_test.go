package mcpserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/sessiondocs"
)

func writeSessionDocsFixture(t *testing.T, stateRoot, sessionID string) {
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

func TestListCreatedDocuments(t *testing.T) {
	t.Parallel()

	stateRoot := t.TempDir()
	const sid = "sess-mcp-1"
	writeSessionDocsFixture(t, stateRoot, sid)

	t.Run("explicit session argument sorted newest first", func(t *testing.T) {
		t.Parallel()
		ctx := render.WithEnv(t.Context(), "CAPTAIN_HOOK_STATE_DIR="+stateRoot, "CLAUDE_CODE_SESSION_ID=")
		cs := connectTestServer(ctx, t)

		out, isErr := callText(t, cs, "list_created_documents", map[string]any{"session": sid})
		if isErr {
			t.Fatalf("list_created_documents returned error: %s", out)
		}
		var docs []sessiondocs.Document
		if err := json.Unmarshal([]byte(out), &docs); err != nil {
			t.Fatalf("json.Unmarshal(%q): %v", out, err)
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

	t.Run("defaults to CLAUDE_CODE_SESSION_ID", func(t *testing.T) {
		t.Parallel()
		ctx := render.WithEnv(t.Context(), "CAPTAIN_HOOK_STATE_DIR="+stateRoot, "CLAUDE_CODE_SESSION_ID="+sid, "PI_SESSION_ID=")
		cs := connectTestServer(ctx, t)

		out, isErr := callText(t, cs, "list_created_documents", map[string]any{})
		if isErr {
			t.Fatalf("list_created_documents returned error: %s", out)
		}
		var docs []sessiondocs.Document
		if err := json.Unmarshal([]byte(out), &docs); err != nil {
			t.Fatalf("json.Unmarshal(%q): %v", out, err)
		}
		if len(docs) != 3 || docs[0].Path != "/tmp/briefs/newest.md" {
			t.Errorf("docs = %+v, want 3 docs starting with newest.md", docs)
		}
	})

	t.Run("defaults to PI_SESSION_ID", func(t *testing.T) {
		t.Parallel()
		ctx := render.WithEnv(t.Context(), "CAPTAIN_HOOK_STATE_DIR="+stateRoot, "CLAUDE_CODE_SESSION_ID=", "PI_SESSION_ID="+sid)
		cs := connectTestServer(ctx, t)

		out, isErr := callText(t, cs, "list_created_documents", map[string]any{})
		if isErr {
			t.Fatalf("list_created_documents returned error: %s", out)
		}
		var docs []sessiondocs.Document
		if err := json.Unmarshal([]byte(out), &docs); err != nil {
			t.Fatalf("json.Unmarshal(%q): %v", out, err)
		}
		if len(docs) != 3 || docs[0].Path != "/tmp/briefs/newest.md" {
			t.Errorf("docs = %+v, want 3 docs starting with newest.md", docs)
		}
	})

	t.Run("missing session id errors", func(t *testing.T) {
		t.Parallel()
		ctx := render.WithEnv(t.Context(), "CAPTAIN_HOOK_STATE_DIR="+stateRoot, "CLAUDE_CODE_SESSION_ID=", "PI_SESSION_ID=")
		cs := connectTestServer(ctx, t)

		out, isErr := callText(t, cs, "list_created_documents", map[string]any{})
		if !isErr {
			t.Fatalf("expected error without session id, got: %s", out)
		}
		if !strings.Contains(out, "list_created_documents:") || !strings.Contains(out, "session id") {
			t.Errorf("error = %q, want tool prefix and session id message", out)
		}
	})

	t.Run("missing file returns empty array", func(t *testing.T) {
		t.Parallel()
		ctx := render.WithEnv(t.Context(), "CAPTAIN_HOOK_STATE_DIR="+stateRoot, "CLAUDE_CODE_SESSION_ID=")
		cs := connectTestServer(ctx, t)

		out, isErr := callText(t, cs, "list_created_documents", map[string]any{"session": "missing-session"})
		if isErr {
			t.Fatalf("missing file should not error, got: %s", out)
		}
		if out != "[]" {
			t.Errorf("out = %q, want %q", out, "[]")
		}
	})

	t.Run("marked read-only in tool metadata", func(t *testing.T) {
		t.Parallel()
		cs := connectTestServer(t.Context(), t)
		res, err := cs.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatalf("ListTools: %v", err)
		}
		for _, tool := range res.Tools {
			if tool.Name == "list_created_documents" {
				if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
					t.Errorf("list_created_documents Annotations = %+v, want ReadOnlyHint=true", tool.Annotations)
				}
				return
			}
		}
		t.Fatal("list_created_documents not found in ListTools")
	})
}
