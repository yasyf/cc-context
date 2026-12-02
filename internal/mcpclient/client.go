// Package mcpclient spawns stdio MCP servers as child processes and extracts
// text from their tool results.
package mcpclient

import (
	"context"
	"os"
	"os/exec"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yasyf/cc-context/internal/version"
)

// Connect spawns bin as a stdio MCP server child process and returns its
// session, identifying the client as clientName.
func Connect(ctx context.Context, clientName, bin string, argv ...string) (*mcp.ClientSession, error) {
	return ConnectWithEnv(ctx, clientName, bin, argv, nil)
}

// ConnectWithEnv spawns bin as a stdio MCP server child process with extra
// environment variables merged over the current process environment.
func ConnectWithEnv(ctx context.Context, clientName, bin string, argv []string, env map[string]string) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: clientName, Version: version.String()}, nil)
	cmd := exec.Command(bin, argv...) //nolint:gosec // bin/argv come from trusted resolution (the fixed semble MCP launch spec and reflected MCP-server specs), not user free-text
	if len(env) > 0 {
		cmd.Env = os.Environ()
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	return client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
}

// TextOf concatenates the text content blocks of a tool result.
func TextOf(res *mcp.CallToolResult) string {
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String()
}
