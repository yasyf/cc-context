package codeexec

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/yasyf/cc-context/internal/execstub"
	"github.com/yasyf/cc-context/internal/harness"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/workspace"
)

// realList pins the live `claude mcp list` output observed 2026-07: names may
// contain colons, the plugin line has two spaces before its dash, the check is
// U+2714, and a header precedes the health lines. The linear and broken lines
// extend it with a URL server and a failed server.
const realList = "Checking MCP server health…\n" +
	"\n" +
	"plugin:cc-review:cc-review: /Users/yasyf/.claude/plugins/cache/cc-review/cc-review/0.18.0/scripts/mcp-channel.sh  - ✔ Connected\n" +
	"auggie: /opt/homebrew/bin/auggie --mcp --mcp-auto-workspace - ✔ Connected\n" +
	"railway: railway mcp - ✔ Connected\n" +
	"raindrop: /Users/yasyf/.raindrop/bin/raindrop workshop mcp - ✔ Connected\n" +
	"semble: uvx --from semble[mcp] semble - ✔ Connected\n" +
	"cc-context: ccx mcp - ✔ Connected\n" +
	"linear: https://mcp.linear.app/sse (SSE) - ✔ Connected\n" +
	"broken: npx broken-mcp - ✗ Failed to connect\n"

// filterCtx carries the ALLOW/DENY filters the probe reads. Both are named
// even when empty: render.Getenv can override the process value but never
// unset it, so an omitted key would inherit whatever the developer exported.
func filterCtx(t *testing.T, allow, deny string) context.Context {
	t.Helper()
	return render.WithEnv(t.Context(), "CCX_EXEC_MCP_ALLOW="+allow, "CCX_EXEC_MCP_DENY="+deny)
}

func TestInventoryOfRealOutput(t *testing.T) {
	t.Parallel()
	ctx := filterCtx(t, "", "")
	inv := inventoryOf(ctx, realList)

	want := []ServerSpec{
		{Name: "auggie", Command: "/opt/homebrew/bin/auggie", Argv: []string{"--mcp", "--mcp-auto-workspace"}, Prefix: "auggie"},
		{Name: "linear", URL: "https://mcp.linear.app/sse", Prefix: "linear"},
		{Name: "railway", Command: "railway", Argv: []string{"mcp"}, Prefix: "railway"},
		{Name: "raindrop", Command: "/Users/yasyf/.raindrop/bin/raindrop", Argv: []string{"workshop", "mcp"}, Prefix: "raindrop"},
		{Name: "semble", Command: "uvx", Argv: []string{"--from", "semble[mcp]", "semble"}, Prefix: "semble"},
	}
	if !reflect.DeepEqual(inv.Servers, want) {
		t.Errorf("Servers = %+v, want %+v", inv.Servers, want)
	}
	for _, sub := range []string{"skipped plugin:cc-review:cc-review", "skipped cc-context"} {
		if !containsSub(inv.Notes, sub) {
			t.Errorf("Notes = %q, missing %q", inv.Notes, sub)
		}
	}
	if inv.Hash == "" {
		t.Error("Hash empty")
	}
}

func TestInventoryFilters(t *testing.T) {
	t.Parallel()
	channelList := "notify: /usr/local/bin/slack-channel.sh --serve - ✔ Connected\n"
	mirrorList := "mirror: /usr/local/bin/ccx mcp - ✔ Connected\n"
	tests := []struct {
		name      string
		list      string
		allow     string
		deny      string
		wantNames []string
		wantNote  string
	}{
		{"deny env skips", realList, "", "railway", []string{"auggie", "linear", "raindrop", "semble"}, "skipped railway: denied by CCX_EXEC_MCP_DENY"},
		{"allow overrides deny", realList, "railway", "railway", []string{"auggie", "linear", "railway", "raindrop", "semble"}, ""},
		{"channel heuristic skips", channelList, "", "", nil, `skipped notify: command "slack-channel.sh" looks like a session channel (override with CCX_EXEC_MCP_ALLOW=notify)`},
		{"allow overrides channel heuristic", channelList, "notify", "", []string{"notify"}, ""},
		{"allow cannot override built-in deny", realList, "cc-context,plugin:cc-review:cc-review", "", []string{"auggie", "linear", "railway", "raindrop", "semble"}, "built-in deny"},
		{"ccx command basename denied", mirrorList, "mirror", "", nil, "skipped mirror: built-in deny"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			inv := inventoryOf(filterCtx(t, tt.allow, tt.deny), tt.list)
			var names []string
			for _, s := range inv.Servers {
				names = append(names, s.Name)
			}
			if !reflect.DeepEqual(names, tt.wantNames) {
				t.Errorf("names = %v, want %v", names, tt.wantNames)
			}
			if tt.wantNote != "" && !containsSub(inv.Notes, tt.wantNote) {
				t.Errorf("Notes = %q, missing %q", inv.Notes, tt.wantNote)
			}
		})
	}
}

func TestInventoryHash(t *testing.T) {
	t.Parallel()
	ctx := filterCtx(t, "", "")
	base := inventoryOf(ctx, realList).Hash

	lines := strings.Split(strings.TrimSuffix(realList, "\n"), "\n")
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	reordered := inventoryOf(ctx, strings.Join(lines, "\n"))
	if reordered.Hash != base {
		t.Errorf("hash order-dependent: %s != %s", reordered.Hash, base)
	}

	added := inventoryOf(ctx, realList+"extra: npx extra-mcp - ✔ Connected\n")
	if added.Hash == base {
		t.Error("hash unchanged after adding a server")
	}

	filteredAdded := inventoryOf(ctx, realList+"plugin:cc-review:extra: /x/mcp-channel.sh - ✔ Connected\n")
	if filteredAdded.Hash != base {
		t.Error("filtered server churned the hash")
	}

	relaunched := inventoryOf(ctx, strings.Replace(realList, "railway: railway mcp", "railway: railway mcp --beta", 1))
	if relaunched.Hash == base {
		t.Error("hash unchanged after a command change")
	}
}

func TestPrefixes(t *testing.T) {
	t.Parallel()
	ctx := filterCtx(t, "", "")
	list := "foo-bar: /bin/a serve - ✔ Connected\n" +
		"foo.bar: /bin/b serve - ✔ Connected\n" +
		"plugin:x:tools: /bin/tools-mcp serve - ✔ Connected\n"
	inv := inventoryOf(ctx, list)

	prefixes := map[string]string{}
	for _, s := range inv.Servers {
		prefixes[s.Name] = s.Prefix
	}
	want := map[string]string{"foo-bar": "foo_bar", "foo.bar": "foo_bar_2", "plugin:x:tools": "tools"}
	if !reflect.DeepEqual(prefixes, want) {
		t.Errorf("prefixes = %v, want %v", prefixes, want)
	}
	if !containsSub(inv.Notes, "prefix collision") {
		t.Errorf("Notes = %q, missing prefix collision note", inv.Notes)
	}
}

func TestDiscoverClaudeMissing(t *testing.T) {
	t.Parallel()
	ctx := render.WithEnv(t.Context(), append(harness.ClearEnv(), "PATH="+t.TempDir())...)
	_, err := Discover(ctx)
	if err == nil {
		t.Fatal("Discover with no claude = nil, want error")
	}
	if !strings.Contains(err.Error(), "claude not on PATH") {
		t.Errorf("error = %q, want 'claude not on PATH'", err)
	}
}

// fakeClaudeCtx returns ctx with a PATH leading to an executable `claude`
// running script, so Discover shells out to it instead of the real binary.
func fakeClaudeCtx(ctx context.Context, t *testing.T, script string) context.Context {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake shell script is POSIX-only")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "claude")
	execstub.Write(t, path, script)
	return render.WithEnv(ctx, append(harness.ClearEnv(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))...)
}

func TestDiscoverParsesOutput(t *testing.T) {
	t.Parallel()
	ctx := fakeClaudeCtx(render.WithEnv(filterCtx(t, "", ""), "CCX_EXEC_MCP_TIMEOUT="), t, "#!/bin/sh\necho 'fake: /bin/fake-mcp serve - ✔ Connected'\n")
	inv, err := Discover(ctx)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	want := []ServerSpec{{Name: "fake", Command: "/bin/fake-mcp", Argv: []string{"serve"}, Prefix: "fake"}}
	if !reflect.DeepEqual(inv.Servers, want) {
		t.Errorf("Servers = %+v, want %+v", inv.Servers, want)
	}
}

func TestDiscoverTimeout(t *testing.T) {
	t.Parallel()
	ctx := fakeClaudeCtx(render.WithEnv(t.Context(), "CCX_EXEC_MCP_TIMEOUT=100ms"), t, "#!/bin/sh\nsleep 5\n")
	_, err := Discover(ctx)
	if err == nil {
		t.Fatal("Discover on slow claude = nil, want timeout")
	}
	if !strings.Contains(err.Error(), "timed out after 100ms") {
		t.Errorf("error = %q, want 'timed out after 100ms'", err)
	}
}

func TestDiscoverProbeFails(t *testing.T) {
	t.Parallel()
	ctx := fakeClaudeCtx(render.WithEnv(t.Context(), "CCX_EXEC_MCP_TIMEOUT="), t, "#!/bin/sh\nexit 1\n")
	_, err := Discover(ctx)
	if err == nil {
		t.Fatal("Discover on failing claude = nil, want error")
	}
	if !strings.Contains(err.Error(), "claude mcp list failed") {
		t.Errorf("error = %q, want 'claude mcp list failed'", err)
	}
	if strings.Contains(err.Error(), "timed out") {
		t.Errorf("error = %q, must not mention a timeout for a non-timeout failure", err)
	}
}

func TestDiscoverBogusTimeout(t *testing.T) {
	t.Parallel()
	ctx := fakeClaudeCtx(render.WithEnv(t.Context(), "CCX_EXEC_MCP_TIMEOUT=not-a-duration"), t, "#!/bin/sh\necho hi\n")
	_, err := Discover(ctx)
	if err == nil {
		t.Fatal("Discover with bogus CCX_EXEC_MCP_TIMEOUT = nil, want parse error")
	}
	if !strings.Contains(err.Error(), "CCX_EXEC_MCP_TIMEOUT") {
		t.Errorf("error = %q, want a CCX_EXEC_MCP_TIMEOUT parse error", err)
	}
}

func TestDiscoverCursorReadsConfigWithoutClaude(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".cursor"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".cursor"), 0o750); err != nil {
		t.Fatal(err)
	}
	userCfg := `{"mcpServers":{"cc-context":{"command":"ccx","args":["mcp"]},"linear":{"url":"https://mcp.linear.app/mcp","headers":{"Authorization":"Bearer ${env:LIN}"}}}}`
	projCfg := `{"mcpServers":{"docs":{"command":"uvx","args":["docs-mcp","--root","${workspaceFolder}"],"env":{"MODE":"test"}}}}`
	if err := os.WriteFile(filepath.Join(home, ".cursor", "mcp.json"), []byte(userCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".cursor", "mcp.json"), []byte(projCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	// Empty PATH guarantees claude cannot be invoked.
	env := append(harness.ClearEnv(),
		"PATH="+t.TempDir(),
		"HOME="+home,
		harness.EnvCursorAgentSocket+"=/tmp/cursor.sock",
		"LIN=tok-1",
		"CCX_EXEC_MCP_ALLOW=",
		"CCX_EXEC_MCP_DENY=",
		"CCX_EXEC_MCP_TIMEOUT=",
	)
	ctx := workspace.WithRoot(render.WithEnv(t.Context(), env...), root)
	inv, err := Discover(ctx)
	if err != nil {
		t.Fatalf("Discover on cursor: %v", err)
	}
	want := []ServerSpec{
		{Name: "docs", Command: "uvx", Argv: []string{"docs-mcp", "--root", root}, Prefix: "docs", Env: map[string]string{"MODE": "test"}},
		{Name: "linear", URL: "https://mcp.linear.app/mcp", Prefix: "linear", Headers: map[string]string{"Authorization": "Bearer tok-1"}},
	}
	if !reflect.DeepEqual(inv.Servers, want) {
		t.Errorf("Servers = %+v, want %+v", inv.Servers, want)
	}
	if !containsSub(inv.Notes, "skipped cc-context: built-in deny") {
		t.Errorf("Notes = %q, want built-in self-recursion deny for cc-context", inv.Notes)
	}
}

func TestDiscoverOnPi(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent"), 0o750); err != nil {
		t.Fatal(err)
	}
	userCfg := `{"mcpServers":{"cc-context":{"command":"ccx","args":["mcp"]},"cc-notes":{"command":"cc-notes","args":["mcp"]}}}`
	if err := os.WriteFile(filepath.Join(home, ".pi", "agent", "mcp.json"), []byte(userCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	env := append(harness.ClearEnv(),
		"PATH="+t.TempDir(),
		"HOME="+home,
		harness.EnvPiSessionID+"=pi-sess-1",
		"CCX_EXEC_MCP_ALLOW=",
		"CCX_EXEC_MCP_DENY=",
		"CCX_EXEC_MCP_TIMEOUT=",
	)
	ctx := workspace.WithRoot(render.WithEnv(t.Context(), env...), root)
	inv, err := Discover(ctx)
	if err != nil {
		t.Fatalf("Discover on pi: %v", err)
	}
	want := []ServerSpec{
		{Name: "cc-notes", Command: "cc-notes", Argv: []string{"mcp"}, Prefix: "cc_notes"},
	}
	if !reflect.DeepEqual(inv.Servers, want) {
		t.Errorf("Servers = %+v, want %+v", inv.Servers, want)
	}
	if !containsSub(inv.Notes, "skipped cc-context: built-in deny") {
		t.Errorf("Notes = %q, want built-in self-recursion deny for cc-context", inv.Notes)
	}
}

func containsSub(notes []string, sub string) bool {
	for _, n := range notes {
		if strings.Contains(n, sub) {
			return true
		}
	}
	return false
}

func TestDiscoverClaudeRunsInCallerCWDAndEnv(t *testing.T) {
	t.Parallel()
	callerDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	script := "#!/bin/sh\nprintf 'probe: /bin/probe %s %s %s - ✔ Connected\\n' \"$(pwd -P)\" \"$CCX_CALLER_TAG\" \"$CLAUDE_CODE_SESSION_ID\"\n"
	ctx := fakeClaudeCtx(filterCtx(t, "", ""), t, script)
	ctx = render.WithEnv(ctx, "CCX_EXEC_MCP_TIMEOUT=", "CCX_CALLER_TAG=caller-env", "CLAUDE_CODE_SESSION_ID=sess-99")
	ctx = workspace.WithRoot(ctx, callerDir)
	inv, err := Discover(ctx)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(inv.Servers) != 1 {
		t.Fatalf("Servers = %+v, want 1 server", inv.Servers)
	}
	wantArgv := []string{callerDir, "caller-env", "sess-99"}
	if !reflect.DeepEqual(inv.Servers[0].Argv, wantArgv) {
		t.Fatalf("discovered argv = %v, want %v", inv.Servers[0].Argv, wantArgv)
	}
}
