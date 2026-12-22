package harness

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/yasyf/cc-context/internal/render"
)

func cleanCtx(t *testing.T, extra ...string) context.Context {
	t.Helper()
	return render.WithEnv(t.Context(), append(ClearEnv(), extra...)...)
}

func TestDetect(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		env  []string
		want Kind
	}{
		{"plain shell", nil, KindUnknown},
		{"claude session", []string{EnvClaudeSessionID + "=sess-1"}, KindClaudeCode},
		{"codex thread", []string{EnvCodexThreadID + "=thread-1"}, KindCodex},
		{"pi session id", []string{EnvPiSessionID + "=pi-1"}, KindPi},
		{"pi session file", []string{EnvPiSessionFile + "=/tmp/pi.jsonl"}, KindPi},
		{"pi coding agent marker", []string{EnvPiCodingAgent + "=true"}, KindPi},
		{"ai agent pi marker", []string{EnvAIAgent + "=pi"}, KindPi},
		{"cursor cloud socket", []string{EnvCursorAgentSocket + "=/tmp/cursor.sock"}, KindCursorCloud},
		{"cursor agent env", []string{EnvCursorAgent + "=1"}, KindCursorIDE},
		{"cursor version env", []string{EnvCursorVersion + "=0.50.0"}, KindCursorIDE},
		{"cursor project dir", []string{EnvCursorProjectDir + "=/repo"}, KindCursorIDE},
		{"cursor conversation id", []string{EnvCursorConversationID + "=conv-1"}, KindCursorIDE},
		{"cursor plugin root", []string{EnvCursorPluginRoot + "=/plugin"}, KindCursorIDE},
		{"grok session", []string{EnvGrokSessionID + "=g-1"}, KindGrok},
		{"claude inside cursor terminal stays claude", []string{EnvClaudeSessionID + "=s1", EnvCursorVersion + "=1.0"}, KindClaudeCode},
		{"codex inside cursor terminal stays codex", []string{EnvCodexThreadID + "=t1", EnvCursorVersion + "=1.0"}, KindCodex},
		{"pi inside cursor terminal stays pi", []string{EnvPiSessionID + "=p1", EnvCursorVersion + "=1.0"}, KindPi},
		{"cloud socket outranks cursor ide vars", []string{EnvCursorAgentSocket + "=/sock", EnvCursorAgent + "=1"}, KindCursorCloud},
		{"explicit override wins", []string{EnvClaudeSessionID + "=s1", EnvOverride + "=cursor"}, KindCursorIDE},
		{"explicit pi override wins", []string{EnvClaudeSessionID + "=s1", EnvOverride + "=pi"}, KindPi},
		{"explicit none forces unknown", []string{EnvCursorAgentSocket + "=/sock", EnvOverride + "=none"}, KindUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := Detect(cleanCtx(t, tt.env...)); got != tt.want {
				t.Errorf("Detect() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPolicyHelpers(t *testing.T) {
	t.Parallel()
	t.Run("plain shell watches CI and allows PRs", func(t *testing.T) {
		t.Parallel()
		ctx := cleanCtx(t, "CCX_SHIP_NO_WATCH=")
		if !ShouldWatchCI(ctx) {
			t.Error("ShouldWatchCI = false, want true")
		}
		if SkipPRCreation(ctx) {
			t.Error("SkipPRCreation = true, want false")
		}
		if got := CIWatchHint(ctx); got != "" {
			t.Errorf("CIWatchHint = %q, want empty", got)
		}
		if got := PRPolicyHint(ctx); got != "" {
			t.Errorf("PRPolicyHint = %q, want empty", got)
		}
	})

	t.Run("cursor ide skips CI watch but keeps PR mutations", func(t *testing.T) {
		t.Parallel()
		ctx := cleanCtx(t, "CCX_SHIP_NO_WATCH=", EnvCursorVersion+"=1.0")
		if ShouldWatchCI(ctx) {
			t.Error("ShouldWatchCI = true, want false")
		}
		if SkipPRCreation(ctx) {
			t.Error("SkipPRCreation = true, want false")
		}
	})

	t.Run("pi skips CI watch and keeps PR mutations", func(t *testing.T) {
		t.Parallel()
		ctx := cleanCtx(t, "CCX_SHIP_NO_WATCH=", EnvPiSessionID+"=pi-1")
		if ShouldWatchCI(ctx) {
			t.Error("ShouldWatchCI = true, want false")
		}
		if SkipPRCreation(ctx) {
			t.Error("SkipPRCreation = true, want false")
		}
	})

	t.Run("cursor cloud skips CI watch and PR creation with hints", func(t *testing.T) {
		t.Parallel()
		ctx := cleanCtx(t, "CCX_SHIP_NO_WATCH=", EnvCursorAgentSocket+"=/tmp/s")
		if ShouldWatchCI(ctx) {
			t.Error("ShouldWatchCI = true, want false")
		}
		if !SkipPRCreation(ctx) {
			t.Error("SkipPRCreation = false, want true")
		}
		if !strings.Contains(CIWatchHint(ctx), "cursor-subscriptions") {
			t.Errorf("CIWatchHint = %q, want cursor-subscriptions hint", CIWatchHint(ctx))
		}
		if !strings.Contains(PRPolicyHint(ctx), "ManagePullRequest") {
			t.Errorf("PRPolicyHint = %q, want ManagePullRequest hint", PRPolicyHint(ctx))
		}
	})
}

func TestSessionTrailerSkipsNonClaude(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// A malformed .claude/settings.json must never be read when on Cursor.
	if err := os.MkdirAll(filepath.Join(root, ".claude"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".claude", "settings.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := cleanCtx(t, EnvCursorAgentSocket+"=/tmp/sock")
	got, err := SessionTrailer(ctx, root)
	if err != nil {
		t.Fatalf("SessionTrailer on cursor: %v", err)
	}
	if got != "" {
		t.Errorf("SessionTrailer = %q, want empty", got)
	}
}

func TestDiscoverMCPServersCursor(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	root := filepath.Join(t.TempDir(), "my-repo")
	if err := os.MkdirAll(filepath.Join(home, ".cursor"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".cursor"), 0o750); err != nil {
		t.Fatal(err)
	}
	userJSON := `{
  "mcpServers": {
    "linear": {
      "url": "https://mcp.linear.app/mcp",
      "headers": {"Authorization": "Bearer ${env:LINEAR_TOKEN}"}
    },
    "shared": {
      "command": "${userHome}/bin/old-tool",
      "args": ["--mode", "user"]
    },
    "removed": {
      "command": "old-bin"
    }
  }
}`
	projectJSON := `{
  "mcpServers": {
    "shared": {
      "command": "npx",
      "args": ["-y", "proj-tool", "--root", "${workspaceFolder}", "--name", "${workspaceFolderBasename}"],
      "env": {"DATA_DIR": "${workspaceFolder}${/}data", "SECRET": "${env:PROJ_SECRET}"}
    },
    "removed": {
      "command": "old-bin",
      "disabled": true
    },
    "empty": {}
  }
}`
	if err := os.WriteFile(filepath.Join(home, ".cursor", "mcp.json"), []byte(userJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".cursor", "mcp.json"), []byte(projectJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := cleanCtx(t,
		"HOME="+home,
		EnvCursorVersion+"=1.0",
		"LINEAR_TOKEN=lin-123",
		"PROJ_SECRET=sec-456",
	)
	got, err := DiscoverMCPServers(ctx, root)
	if err != nil {
		t.Fatalf("DiscoverMCPServers: %v", err)
	}
	want := []MCPServer{
		{
			Name:    "linear",
			URL:     "https://mcp.linear.app/mcp",
			Headers: map[string]string{"Authorization": "Bearer lin-123"},
		},
		{
			Name:    "shared",
			Command: "npx",
			Argv:    []string{"-y", "proj-tool", "--root", root, "--name", "my-repo"},
			Env:     map[string]string{"DATA_DIR": root + string(filepath.Separator) + "data", "SECRET": "sec-456"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DiscoverMCPServers =\n%+v\nwant:\n%+v", got, want)
	}
}

func TestDiscoverMCPServersGrokToml(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".grok"), 0o750); err != nil {
		t.Fatal(err)
	}
	tomlCfg := `
[mcp_servers.docs]
command = "uvx"
args = ["docs-mcp", "--root", "${workspaceFolder}"]

[mcp_servers.remote]
url = "https://example.test/mcp"
`
	if err := os.WriteFile(filepath.Join(root, ".grok", "config.toml"), []byte(tomlCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := cleanCtx(t, "HOME="+home, EnvGrokSessionID+"=g-1")
	got, err := DiscoverMCPServers(ctx, root)
	if err != nil {
		t.Fatalf("DiscoverMCPServers(grok): %v", err)
	}
	want := []MCPServer{
		{Name: "docs", Command: "uvx", Argv: []string{"docs-mcp", "--root", root}},
		{Name: "remote", URL: "https://example.test/mcp"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DiscoverMCPServers(grok) = %+v, want %+v", got, want)
	}
}

func TestDiscoverMCPServersPi(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".cursor"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".pi"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".cursor", "mcp.json"), []byte(`{"mcpServers":{"cursor-only":{"command":"cursor-bin"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	userJSON := `{
  "mcpServers": {
    "cc-notes": {
      "command": "~/bin/cc-notes",
      "args": ["mcp", "--dir", "~/work"],
      "env": {"TOKEN": "${PI_TOKEN}"}
    },
    "remote": {
      "url": "https://example.test/mcp",
      "headers": {"Authorization": "Bearer ${REMOTE_TOKEN}"}
    },
    "disabled-in-proj": {
      "command": "old-bin"
    },
    "hidden-in-proj": {
      "command": "secret-bin"
    }
  }
}`
	projectJSON := `{
  "mcpServers": {
    "cc-notes": {
      "exposure": "direct"
    },
    "disabled-in-proj": {
      "enabled": false
    },
    "hidden-in-proj": {
      "exposure": "hidden"
    },
    "proj-tool": {
      "command": "uvx",
      "args": ["proj-mcp"]
    }
  }
}`
	if err := os.WriteFile(filepath.Join(home, ".pi", "agent", "mcp.json"), []byte(userJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".pi", "mcp.json"), []byte(projectJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := cleanCtx(t, "HOME="+home, EnvPiSessionID+"=pi-1", "PI_TOKEN=tok-1", "REMOTE_TOKEN=rem-2")
	got, err := DiscoverMCPServers(ctx, root)
	if err != nil {
		t.Fatalf("DiscoverMCPServers(pi): %v", err)
	}
	want := []MCPServer{
		{
			Name:    "cc-notes",
			Command: filepath.Join(home, "bin", "cc-notes"),
			Argv:    []string{"mcp", "--dir", filepath.Join(home, "work")},
			Env:     map[string]string{"TOKEN": "tok-1"},
		},
		{
			Name:    "proj-tool",
			Command: "uvx",
			Argv:    []string{"proj-mcp"},
		},
		{
			Name:    "remote",
			URL:     "https://example.test/mcp",
			Headers: map[string]string{"Authorization": "Bearer rem-2"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DiscoverMCPServers(pi) =\n%+v\nwant:\n%+v", got, want)
	}
}

func TestDiscoverMCPServersPiAgentDirOverride(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	agentDir := t.TempDir()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(agentDir, "mcp.json"), []byte(`{"mcpServers":{"cci":{"command":"cci","args":["mcp-stdio"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := cleanCtx(t, "HOME="+home, EnvPiCodingAgentDir+"="+agentDir, EnvPiSessionFile+"=/tmp/s.jsonl")
	got, err := DiscoverMCPServers(ctx, root)
	if err != nil {
		t.Fatalf("DiscoverMCPServers(pi override): %v", err)
	}
	want := []MCPServer{
		{Name: "cci", Command: "cci", Argv: []string{"mcp-stdio"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DiscoverMCPServers(pi override) = %+v, want %+v", got, want)
	}
}

func TestDiscoverMCPServersMalformedJSONErrors(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".cursor"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".cursor", "mcp.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := cleanCtx(t, "HOME="+home, EnvCursorAgent+"=1")
	if _, err := DiscoverMCPServers(ctx, root); err == nil {
		t.Fatal("DiscoverMCPServers on malformed JSON = nil, want error")
	}
}
