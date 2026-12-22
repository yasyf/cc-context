package harness

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/yasyf/cc-context/internal/render"
)

// MCPServer is one MCP server declared in a harness configuration file.
type MCPServer struct {
	Name    string
	Command string
	Argv    []string
	URL     string
	Env     map[string]string
	Headers map[string]string
}

type cursorMCPConfig struct {
	MCPServers map[string]cursorMCPEntry `json:"mcpServers"`
}

type cursorMCPEntry struct {
	Command  string            `json:"command"`
	Args     []string          `json:"args"`
	URL      string            `json:"url"`
	Env      map[string]string `json:"env"`
	Headers  map[string]string `json:"headers"`
	Disabled bool              `json:"disabled"`
}

type grokConfig struct {
	MCPServers map[string]grokMCPEntry `toml:"mcp_servers"`
}

type grokMCPEntry struct {
	Command  string            `toml:"command"`
	Args     []string          `toml:"args"`
	URL      string            `toml:"url"`
	Env      map[string]string `toml:"env"`
	Headers  map[string]string `toml:"headers"`
	Disabled bool              `toml:"disabled"`
}

type piMCPConfig struct {
	MCPServers map[string]piMCPEntry `json:"mcpServers"`
}

type piMCPEntry struct {
	Command  string            `json:"command"`
	Args     []string          `json:"args"`
	URL      string            `json:"url"`
	Env      map[string]string `json:"env"`
	Headers  map[string]string `json:"headers"`
	Enabled  *bool             `json:"enabled"`
	Exposure string            `json:"exposure"`
}

var (
	cursorVarPattern = regexp.MustCompile(`\$\{([^}]+)\}`)
	piVarPattern     = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
)

// DiscoverMCPServers reads MCP server declarations directly from the active
// harness's config files (without spawning any external CLI).
//
// For Cursor IDE and Cursor Cloud Agents, ~/.cursor/mcp.json is loaded first
// and <root>/.cursor/mcp.json overrides entries with matching names. For Grok,
// ~/.grok/config.toml and <root>/.grok/config.toml are layered on top. For pi,
// <agent-dir>/mcp.json (PI_CODING_AGENT_DIR or ~/.pi/agent) is loaded first
// and <root>/.pi/mcp.json overrides entries with matching names.
func DiscoverMCPServers(ctx context.Context, root string) ([]MCPServer, error) {
	home, err := render.Home(ctx)
	if err != nil {
		home = ""
	}
	merged := map[string]MCPServer{}

	if Detect(ctx) == KindPi {
		var piPaths []string
		if agentDir := strings.TrimSpace(render.Getenv(ctx, EnvPiCodingAgentDir)); agentDir != "" {
			piPaths = append(piPaths, filepath.Join(agentDir, "mcp.json"))
		} else if home != "" {
			piPaths = append(piPaths, filepath.Join(home, ".pi", "agent", "mcp.json"))
		}
		if root != "" {
			piPaths = append(piPaths, filepath.Join(root, ".pi", "mcp.json"))
		}
		for _, path := range piPaths {
			if err := mergePiMCPFile(ctx, path, home, merged); err != nil {
				return nil, err
			}
		}
	} else {
		var jsonPaths []string
		if home != "" {
			jsonPaths = append(jsonPaths, filepath.Join(home, ".cursor", "mcp.json"))
		}
		if root != "" {
			jsonPaths = append(jsonPaths, filepath.Join(root, ".cursor", "mcp.json"))
		}
		for _, path := range jsonPaths {
			if err := mergeCursorMCPFile(ctx, path, home, root, merged); err != nil {
				return nil, err
			}
		}

		if Detect(ctx) == KindGrok {
			var tomlPaths []string
			if home != "" {
				tomlPaths = append(tomlPaths, filepath.Join(home, ".grok", "config.toml"))
			}
			if root != "" {
				tomlPaths = append(tomlPaths, filepath.Join(root, ".grok", "config.toml"))
			}
			for _, path := range tomlPaths {
				if err := mergeGrokMCPFile(ctx, path, home, root, merged); err != nil {
					return nil, err
				}
			}
		}
	}

	servers := make([]MCPServer, 0, len(merged))
	for _, s := range merged {
		servers = append(servers, s)
	}
	slices.SortFunc(servers, func(a, b MCPServer) int { return cmp.Compare(a.Name, b.Name) })
	return servers, nil
}

func mergeCursorMCPFile(ctx context.Context, path, home, root string, out map[string]MCPServer) error {
	data, err := os.ReadFile(path) //nolint:gosec // user or repository .cursor/mcp.json path
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("harness: read %s: %w", path, err)
	}
	var cfg cursorMCPConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("harness: parse %s: %w", path, err)
	}
	for name, entry := range cfg.MCPServers {
		applyEntry(ctx, name, entry.Command, entry.Args, entry.URL, entry.Env, entry.Headers, entry.Disabled, home, root, out)
	}
	return nil
}

func mergeGrokMCPFile(ctx context.Context, path, home, root string, out map[string]MCPServer) error {
	data, err := os.ReadFile(path) //nolint:gosec // user or repository .grok/config.toml path
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("harness: read %s: %w", path, err)
	}
	var cfg grokConfig
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("harness: parse %s: %w", path, err)
	}
	for name, entry := range cfg.MCPServers {
		applyEntry(ctx, name, entry.Command, entry.Args, entry.URL, entry.Env, entry.Headers, entry.Disabled, home, root, out)
	}
	return nil
}

func mergePiMCPFile(ctx context.Context, path, home string, out map[string]MCPServer) error {
	data, err := os.ReadFile(path) //nolint:gosec // user or repository .pi/mcp.json path
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("harness: read %s: %w", path, err)
	}
	var cfg piMCPConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("harness: parse %s: %w", path, err)
	}
	for name, entry := range cfg.MCPServers {
		applyPiEntry(ctx, name, entry, home, out)
	}
	return nil
}

func applyPiEntry(ctx context.Context, name string, entry piMCPEntry, home string, out map[string]MCPServer) {
	if (entry.Enabled != nil && !*entry.Enabled) || strings.EqualFold(strings.TrimSpace(entry.Exposure), "hidden") {
		delete(out, name)
		return
	}
	cmd := strings.TrimSpace(expandLeadingTilde(entry.Command, home))
	endpoint := strings.TrimSpace(entry.URL)
	if cmd == "" && endpoint == "" {
		return
	}
	var argv []string
	if len(entry.Args) > 0 {
		argv = make([]string, len(entry.Args))
		for i, a := range entry.Args {
			argv[i] = expandLeadingTilde(a, home)
		}
	}
	var expandedEnv map[string]string
	if len(entry.Env) > 0 {
		expandedEnv = make(map[string]string, len(entry.Env))
		for k, v := range entry.Env {
			expandedEnv[k] = expandPiVars(ctx, v)
		}
	}
	var expandedHeaders map[string]string
	if len(entry.Headers) > 0 {
		expandedHeaders = make(map[string]string, len(entry.Headers))
		for k, v := range entry.Headers {
			expandedHeaders[k] = expandPiVars(ctx, v)
		}
	}
	spec := MCPServer{
		Name:    name,
		Command: cmd,
		Argv:    argv,
		URL:     endpoint,
		Env:     expandedEnv,
		Headers: expandedHeaders,
	}
	if spec.URL != "" {
		spec.Command, spec.Argv = "", nil
	} else {
		spec.Headers = nil
	}
	if len(spec.Env) == 0 {
		spec.Env = nil
	} else {
		spec.Env = maps.Clone(spec.Env)
	}
	if len(spec.Headers) == 0 {
		spec.Headers = nil
	} else {
		spec.Headers = maps.Clone(spec.Headers)
	}
	out[name] = spec
}

func expandLeadingTilde(s, home string) string {
	if home == "" || !strings.HasPrefix(s, "~/") {
		return s
	}
	return filepath.Join(home, s[2:])
}

func expandPiVars(ctx context.Context, s string) string {
	if !strings.Contains(s, "${") {
		return s
	}
	return piVarPattern.ReplaceAllStringFunc(s, func(match string) string {
		return render.Getenv(ctx, match[2:len(match)-1])
	})
}

func applyEntry(ctx context.Context, name, command string, args []string, url string, env, headers map[string]string, disabled bool, home, root string, out map[string]MCPServer) {
	if disabled {
		delete(out, name)
		return
	}
	cmd := strings.TrimSpace(expandCursorVars(ctx, command, home, root))
	endpoint := strings.TrimSpace(expandCursorVars(ctx, url, home, root))
	if cmd == "" && endpoint == "" {
		return
	}
	var argv []string
	if len(args) > 0 {
		argv = make([]string, len(args))
		for i, a := range args {
			argv[i] = expandCursorVars(ctx, a, home, root)
		}
	}
	var expandedEnv map[string]string
	if len(env) > 0 {
		expandedEnv = make(map[string]string, len(env))
		for k, v := range env {
			expandedEnv[k] = expandCursorVars(ctx, v, home, root)
		}
	}
	var expandedHeaders map[string]string
	if len(headers) > 0 {
		expandedHeaders = make(map[string]string, len(headers))
		for k, v := range headers {
			expandedHeaders[k] = expandCursorVars(ctx, v, home, root)
		}
	}
	spec := MCPServer{
		Name:    name,
		Command: cmd,
		Argv:    argv,
		URL:     endpoint,
		Env:     expandedEnv,
		Headers: expandedHeaders,
	}
	if spec.URL != "" {
		spec.Command, spec.Argv = "", nil
	} else {
		spec.Headers = nil
	}
	if len(spec.Env) == 0 {
		spec.Env = nil
	} else {
		spec.Env = maps.Clone(spec.Env)
	}
	if len(spec.Headers) == 0 {
		spec.Headers = nil
	} else {
		spec.Headers = maps.Clone(spec.Headers)
	}
	out[name] = spec
}

func expandCursorVars(ctx context.Context, s, home, root string) string {
	if !strings.Contains(s, "${") {
		return s
	}
	return cursorVarPattern.ReplaceAllStringFunc(s, func(match string) string {
		expr := match[2 : len(match)-1]
		switch {
		case strings.HasPrefix(expr, "env:"):
			return render.Getenv(ctx, strings.TrimPrefix(expr, "env:"))
		case expr == "userHome":
			return home
		case expr == "workspaceFolder":
			return root
		case expr == "workspaceFolderBasename":
			if root == "" {
				return ""
			}
			return filepath.Base(root)
		case expr == "/":
			return string(filepath.Separator)
		default:
			return match
		}
	})
}
