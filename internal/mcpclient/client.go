// Package mcpclient spawns stdio MCP servers as child processes and extracts
// text from their tool results.
package mcpclient

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yasyf/cc-context/internal/lookpath"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/version"
	"github.com/yasyf/cc-context/internal/workspace"
)

// Connect spawns bin as a stdio MCP server child process and returns its
// session, identifying the client as clientName.
func Connect(ctx context.Context, clientName, bin string, argv ...string) (*mcp.ClientSession, error) {
	return ConnectWithEnv(ctx, clientName, bin, argv, nil)
}

// ConnectWithEnv spawns bin as a stdio MCP server child process with extra
// environment variables merged over the context and process environment.
func ConnectWithEnv(ctx context.Context, clientName, bin string, argv []string, env map[string]string) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: clientName, Version: version.String()}, nil)
	merged := mergeEnv(ctx, env)
	resolved, err := resolveBin(bin, merged)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(resolved, argv...) //nolint:gosec
	cmd.Env = merged
	if root := workspace.DeclaredFrom(ctx); root != "" {
		cmd.Dir = root
	}
	return client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
}

func mergeEnv(ctx context.Context, extra map[string]string) []string {
	merged := slices.Concat(os.Environ(), render.EnvFrom(ctx))
	if len(extra) == 0 {
		return merged
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		merged = append(merged, k+"="+extra[k])
	}
	return merged
}

func resolveBin(name string, env []string) (string, error) {
	if strings.ContainsRune(name, filepath.Separator) {
		return name, nil
	}
	lp := lookpath.For(env)
	if name == "git" && lp.Git != "" {
		return lp.Git, nil
	}
	if resolved := lp.Find(name); resolved != "" {
		return resolved, nil
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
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
