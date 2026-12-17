package mcpserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yasyf/cc-context/internal/codeexec"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/workspace"
)

func TestContentBlockMarshalJSONEmitsEmptyText(t *testing.T) {
	t.Parallel()

	emptyText, err := json.Marshal(ContentBlock{Type: "text", Text: ""})
	if err != nil {
		t.Fatalf("Marshal empty text block: %v", err)
	}
	if want := `{"type":"text","text":""}`; string(emptyText) != want {
		t.Fatalf("Marshal(empty text) = %s, want %s", emptyText, want)
	}

	nonEmptyText, err := json.Marshal(ContentBlock{Type: "text", Text: "hello"})
	if err != nil {
		t.Fatalf("Marshal non-empty text block: %v", err)
	}
	if want := `{"type":"text","text":"hello"}`; string(nonEmptyText) != want {
		t.Fatalf("Marshal(text) = %s, want %s", nonEmptyText, want)
	}

	img, err := json.Marshal(ContentBlock{Type: "image", Data: "AQID", MimeType: "image/png"})
	if err != nil {
		t.Fatalf("Marshal image block: %v", err)
	}
	if want := `{"type":"image","data":"AQID","mime_type":"image/png"}`; string(img) != want {
		t.Fatalf("Marshal(image) = %s, want %s", img, want)
	}
}

func TestOpenCatalogAlwaysConstructsEngineWithoutDaemonUV(t *testing.T) {
	emptyDaemonPath := t.TempDir()
	t.Setenv("PATH", emptyDaemonPath)
	if codeexec.Supported(t.Context()) {
		t.Fatal("expected codeexec.Supported to be false under empty daemon PATH")
	}

	daemonCtx := render.WithEnv(t.Context(), "CLAUDE_PLUGIN_DATA="+t.TempDir())
	cat, cleanup, err := OpenCatalog(daemonCtx)
	if err != nil {
		t.Fatalf("OpenCatalog: %v", err)
	}
	t.Cleanup(func() { _ = cleanup(context.Background()) })

	callerBinDir := t.TempDir()
	uvPath := filepath.Join(callerBinDir, "uv")
	if err := os.WriteFile(uvPath, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatalf("write fake uv: %v", err)
	}
	if err := os.Chmod(uvPath, 0o700); err != nil { //nolint:gosec
		t.Fatalf("chmod fake uv: %v", err)
	}

	callerCtx := workspace.WithRoot(
		render.WithEnv(t.Context(), "PATH="+callerBinDir, "CCX_EXEC_MCP=off"),
		t.TempDir(),
	)
	outcome, err := cat.Call(callerCtx, "ccx_exec_tools", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("cat.Call(ccx_exec_tools): %v", err)
	}
	if outcome.IsError {
		t.Fatalf("ccx_exec_tools failed with caller uv on PATH: %+v", outcome)
	}
	if len(outcome.Content) == 0 || !strings.Contains(outcome.Content[0].Text, "sh(cmd)") {
		t.Fatalf("ccx_exec_tools output missing sandbox preamble: %+v", outcome.Content)
	}

	noUVCtx := workspace.WithRoot(t.Context(), t.TempDir())
	unsupported, err := cat.Call(noUVCtx, "ccx_exec_tools", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("cat.Call(ccx_exec_tools without uv): %v", err)
	}
	if !unsupported.IsError || len(unsupported.Content) == 0 || !strings.Contains(unsupported.Content[0].Text, codeexec.UnsupportedReason) {
		t.Fatalf("expected unsupported error without uv on caller PATH, got %+v", unsupported)
	}
}
