package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/workspace"
)

func TestTextOf(t *testing.T) {
	tests := []struct {
		name string
		res  *mcp.CallToolResult
		want string
	}{
		{
			name: "empty result",
			res:  &mcp.CallToolResult{},
			want: "",
		},
		{
			name: "single text",
			res: &mcp.CallToolResult{Content: []mcp.Content{
				&mcp.TextContent{Text: "hello"},
			}},
			want: "hello",
		},
		{
			name: "multiple texts concatenated",
			res: &mcp.CallToolResult{Content: []mcp.Content{
				&mcp.TextContent{Text: "foo"},
				&mcp.TextContent{Text: "bar"},
				&mcp.TextContent{Text: "baz"},
			}},
			want: "foobarbaz",
		},
		{
			name: "non-text content skipped",
			res: &mcp.CallToolResult{Content: []mcp.Content{
				&mcp.TextContent{Text: "a"},
				&mcp.ImageContent{Data: []byte{0x1}, MIMEType: "image/png"},
				&mcp.TextContent{Text: "b"},
			}},
			want: "ab",
		},
		{
			name: "only non-text content",
			res: &mcp.CallToolResult{Content: []mcp.Content{
				&mcp.ImageContent{Data: []byte{0x1}, MIMEType: "image/png"},
			}},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := TextOf(tt.res); got != tt.want {
				t.Errorf("TextOf() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHelperMCPServer(_ *testing.T) {
	if os.Getenv("CCX_TEST_MCP_HELPER") != "1" {
		return
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "helper", Version: "test"}, nil)
	s.AddTool(&mcp.Tool{
		Name:        "inspect",
		Description: "Returns process cwd and env.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
			cwd = resolved
		}
		payload, err := json.Marshal(map[string]string{
			"cwd":        cwd,
			"caller_env": os.Getenv("CCX_CALLER_VAR"),
			"session":    os.Getenv("CLAUDE_CODE_SESSION_ID"),
			"spec_env":   os.Getenv("SPEC_VAR"),
		})
		if err != nil {
			return nil, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(payload)}},
		}, nil
	})
	if err := s.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestConnectWithEnvUsesCallerContextAndResolvesContextPATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper script is POSIX-only")
	}

	writeBin := func(dir, name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		if err := os.Chmod(p, 0o700); err != nil { //nolint:gosec
			t.Fatalf("chmod %s: %v", p, err)
		}
	}

	testExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	daemonBinDir := t.TempDir()
	callerBinDir := t.TempDir()
	writeBin(daemonBinDir, "daemon-only-mcp", "#!/bin/sh\nexit 1\n")
	writeBin(callerBinDir, "caller-mcp", fmt.Sprintf("#!/bin/sh\nexec %q '-test.run=^TestHelperMCPServer$'\n", testExe))

	t.Setenv("PATH", daemonBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	callerCWD, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	ctx := workspace.WithRoot(
		render.WithEnv(
			t.Context(),
			"PATH="+callerBinDir,
			"CCX_TEST_MCP_HELPER=1",
			"CCX_CALLER_VAR=from-caller",
			"CLAUDE_CODE_SESSION_ID=sess-42",
			"SPEC_VAR=from-caller",
		),
		callerCWD,
	)

	session, err := ConnectWithEnv(ctx, "test-client", "caller-mcp", nil, map[string]string{"SPEC_VAR": "from-spec"})
	if err != nil {
		t.Fatalf("ConnectWithEnv(caller-mcp): %v", err)
	}
	defer func() { _ = session.Close() }()

	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "inspect", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("CallTool(inspect): %v", err)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(TextOf(res)), &got); err != nil {
		t.Fatalf("unmarshal inspect: %v", err)
	}
	if got["cwd"] != callerCWD {
		t.Errorf("child cwd = %q, want %q", got["cwd"], callerCWD)
	}
	if got["caller_env"] != "from-caller" {
		t.Errorf("child caller_env = %q, want from-caller", got["caller_env"])
	}
	if got["session"] != "sess-42" {
		t.Errorf("child session = %q, want sess-42", got["session"])
	}
	if got["spec_env"] != "from-spec" {
		t.Errorf("child spec_env = %q, want from-spec", got["spec_env"])
	}

	if _, err := ConnectWithEnv(ctx, "test-client", "daemon-only-mcp", nil, nil); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("ConnectWithEnv(daemon-only-mcp) error = %v, want exec.ErrNotFound", err)
	}
}
