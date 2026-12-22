// Package sessiondocs reads created-document records saved by captain-hook.
package sessiondocs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/yasyf/cc-context/internal/harness"
	"github.com/yasyf/cc-context/internal/render"
)

// ErrNoSession indicates neither an explicit session id nor a harness session env var was set.
var ErrNoSession = errors.New("session id required: pass a session id or set CLAUDE_CODE_SESSION_ID or PI_SESSION_ID")

// Document is one markdown document recorded in captain-hook session state.
type Document struct {
	Path     string    `json:"path"`
	Modified time.Time `json:"modified"`
	Title    string    `json:"title"`
	Recorded bool      `json:"recorded"`
}

type stateFile struct {
	Documents []Document `json:"documents"`
}

// ResolveSessionID returns session if non-empty, else CLAUDE_CODE_SESSION_ID or PI_SESSION_ID from ctx's environment.
func ResolveSessionID(ctx context.Context, session string) (string, error) {
	if id := strings.TrimSpace(session); id != "" {
		return id, nil
	}
	if id := strings.TrimSpace(render.Getenv(ctx, harness.EnvClaudeSessionID)); id != "" {
		return id, nil
	}
	if id := strings.TrimSpace(render.Getenv(ctx, harness.EnvPiSessionID)); id != "" {
		return id, nil
	}
	return "", ErrNoSession
}

// StateDir returns captain-hook's state directory for ctx's environment.
func StateDir(ctx context.Context) (string, error) {
	if override := render.Getenv(ctx, "CAPTAIN_HOOK_STATE_DIR"); override != "" {
		return override, nil
	}
	if xdg := render.Getenv(ctx, "XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, "captain-hook"), nil
	}
	home, err := render.Home(ctx)
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".local", "state", "captain-hook"), nil
}

// Load reads the created documents for session (or CLAUDE_CODE_SESSION_ID), sorted newest first.
func Load(ctx context.Context, session string) ([]Document, error) {
	id, err := ResolveSessionID(ctx, session)
	if err != nil {
		return nil, err
	}
	if strings.ContainsAny(id, `/\`) || id == "." || id == ".." {
		return nil, fmt.Errorf("invalid session id %q", id)
	}
	stateDir, err := StateDir(ctx)
	if err != nil {
		return nil, err
	}
	sessionsDir := filepath.Join(stateDir, "hooks", "sessions")
	root, err := os.OpenRoot(sessionsDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []Document{}, nil
		}
		return nil, fmt.Errorf("open sessions dir: %w", err)
	}
	defer func() { _ = root.Close() }()

	raw, err := root.ReadFile(filepath.Join(id, "created_documents.json"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []Document{}, nil
		}
		return nil, fmt.Errorf("read created_documents.json: %w", err)
	}
	var sf stateFile
	if err := json.Unmarshal(raw, &sf); err != nil {
		return nil, fmt.Errorf("parse created_documents.json: %w", err)
	}
	docs := sf.Documents
	if docs == nil {
		return []Document{}, nil
	}
	slices.SortFunc(docs, func(a, b Document) int {
		if c := b.Modified.Compare(a.Modified); c != 0 {
			return c
		}
		return cmp.Compare(b.Path, a.Path)
	})
	return docs, nil
}

// FormatJSON encodes docs as a JSON array.
func FormatJSON(docs []Document) (string, error) {
	if docs == nil {
		docs = []Document{}
	}
	b, err := json.Marshal(docs)
	if err != nil {
		return "", fmt.Errorf("marshal created documents: %w", err)
	}
	return string(b), nil
}

// FormatLines renders docs as one human-readable line per document.
func FormatLines(docs []Document) string {
	var sb strings.Builder
	for _, doc := range docs {
		ts := doc.Modified.Local().Format("01-02 15:04 MST")
		if doc.Title != "" {
			fmt.Fprintf(&sb, "%s | %s | %s\n", doc.Path, ts, doc.Title)
		} else {
			fmt.Fprintf(&sb, "%s | %s\n", doc.Path, ts)
		}
	}
	return sb.String()
}
