package toolserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yasyf/cc-context/internal/codeexec"
	"github.com/yasyf/cc-context/internal/mcpserver"
	"github.com/yasyf/cc-context/internal/proxy"
)

type testClient struct {
	t      *testing.T
	conn   net.Conn
	reader *bufio.Reader
	mu     sync.Mutex
}

func dialTestServer(t *testing.T, srv *Server) (*testClient, func()) {
	t.Helper()
	sock := filepath.Join(shortTestDir(t), "ccx.sock")
	ln, err := Listen(ListenOptions{Name: "ccx", Version: "test", SocketPath: sock})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(ctx, ln)
	}()
	conn, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		cancel()
		_ = ln.Close()
		t.Fatalf("Dial: %v", err)
	}
	tc := &testClient{t: t, conn: conn, reader: bufio.NewReader(conn)}
	cleanup := func() {
		_ = conn.Close()
		cancel()
		_ = ln.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve returned error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("Serve did not stop in time")
		}
	}
	return tc, cleanup
}

func shortTestDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ccxts-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func (c *testClient) sendRaw(line string) {
	c.t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := io.WriteString(c.conn, line); err != nil {
		c.t.Fatalf("write raw: %v", err)
	}
}

func (c *testClient) sendJSON(v any) {
	c.t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		c.t.Fatalf("marshal: %v", err)
	}
	c.sendRaw(string(b) + "\n")
}

func (c *testClient) readFrame() map[string]any {
	c.t.Helper()
	raw := c.readRawLine()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		c.t.Fatalf("unmarshal frame %q: %v", raw, err)
	}
	return m
}

func (c *testClient) readRawLine() []byte {
	c.t.Helper()
	if err := c.conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		c.t.Fatalf("SetReadDeadline: %v", err)
	}
	line, err := readLine(c.reader, DefaultMaxFrameBytes)
	if err != nil {
		c.t.Fatalf("readLine: %v", err)
	}
	return line
}

func newTestServer(t *testing.T) (*Server, *proxy.Proxy) {
	t.Helper()
	p := proxy.New()
	t.Cleanup(func() { _ = p.Close(context.Background()) })
	cat := mcpserver.NewCatalog(p, nil)
	srv := New(Options{
		Name:    "cc-context",
		Version: "0.96.66-test",
		Namespace: ToolNamespace{
			Name:        "cc-context",
			Aliases:     []string{"cc_context", "ccx"},
			Description: "Token-bounded codebase context tools.",
		},
		DefaultExposure: "direct",
		Catalog:         cat,
	})
	return srv, p
}

func assertAllowedKeys(t *testing.T, frame map[string]any, allowed []string) {
	t.Helper()
	for k := range frame {
		if !slices.Contains(allowed, k) {
			t.Errorf("unexpected key %q in frame %v", k, frame)
		}
	}
}

func initGitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	realDir, err := filepath.EvalSymlinks(dir)
	if err == nil {
		dir = realDir
	}
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...) //nolint:gosec // fixed git argv; dir is a test TempDir, args are literals
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("add", ".")
	runGit("commit", "-q", "-m", "init")
	return dir
}

func TestHandshakeHealthAndVersionErrors(t *testing.T) {
	srv, _ := newTestServer(t)
	tc, cleanup := dialTestServer(t, srv)
	defer cleanup()

	tc.sendJSON(map[string]any{
		"v":     1,
		"type":  "hello",
		"id":    "h-1",
		"min_v": 1,
		"max_v": 1,
		"client": map[string]any{
			"name":       "pi-cc",
			"version":    "0.1.0",
			"harness":    "pi",
			"session_id": "sess-1",
			"pid":        os.Getpid(),
		},
		"capabilities": []string{"streaming", "cancel", "structured_content", "tools_changed"},
	})
	helloOK := tc.readFrame()
	assertAllowedKeys(t, helloOK, []string{"v", "type", "id", "selected_v", "server", "capabilities", "limits"})
	if helloOK["type"] != "hello.ok" || helloOK["id"] != "h-1" || helloOK["selected_v"] != float64(1) {
		t.Fatalf("hello.ok = %v", helloOK)
	}
	serverObj := helloOK["server"].(map[string]any)
	assertAllowedKeys(t, serverObj, []string{"name", "version", "pid", "role", "instructions"})
	if serverObj["name"] != "cc-context" || serverObj["role"] != "tool_daemon" || serverObj["version"] != "0.96.66-test" {
		t.Fatalf("server = %v", serverObj)
	}
	if int(serverObj["pid"].(float64)) != os.Getpid() {
		t.Fatalf("pid = %v, want %d", serverObj["pid"], os.Getpid())
	}
	if instr, _ := serverObj["instructions"].(string); instr == "" {
		t.Fatalf("expected non-empty instructions")
	}
	limitsObj := helloOK["limits"].(map[string]any)
	if int(limitsObj["max_frame_bytes"].(float64)) != DefaultMaxFrameBytes {
		t.Fatalf("max_frame_bytes = %v", limitsObj["max_frame_bytes"])
	}
	if int(limitsObj["default_timeout_ms"].(float64)) != DefaultTimeoutMS {
		t.Fatalf("default_timeout_ms = %v", limitsObj["default_timeout_ms"])
	}

	tc.sendJSON(map[string]any{"v": 1, "type": "health.ping", "id": "p-1"})
	pingOK := tc.readFrame()
	assertAllowedKeys(t, pingOK, []string{"v", "type", "id", "ok", "pid", "uptime_ms"})
	if pingOK["type"] != "health.ok" || pingOK["id"] != "p-1" || pingOK["ok"] != true {
		t.Fatalf("health.ok = %v", pingOK)
	}

	tc.sendRaw("{not json\n")
	errFrame := tc.readFrame()
	assertAllowedKeys(t, errFrame, []string{"v", "type", "id", "code", "message", "retryable", "details"})
	if errFrame["type"] != "error" || errFrame["code"] != "invalid_json" {
		t.Fatalf("invalid_json frame = %v", errFrame)
	}

	tc.sendJSON(map[string]any{"v": 1, "type": "no.such.type", "id": "u-1"})
	errFrame = tc.readFrame()
	if errFrame["code"] != "unknown_type" || errFrame["id"] != "u-1" {
		t.Fatalf("unknown_type frame = %v", errFrame)
	}

	tc.sendJSON(map[string]any{"v": 1, "type": "tools.list", "id": "tl-bad", "extra": true})
	errFrame = tc.readFrame()
	if errFrame["code"] != "invalid_request" {
		t.Fatalf("strict decode frame = %v", errFrame)
	}

	tc.sendJSON(map[string]any{
		"v":         1,
		"type":      "tools.call",
		"id":        "tc-unk",
		"name":      "ccx_does_not_exist",
		"arguments": map[string]any{},
		"context":   map[string]any{"harness": "pi", "session_id": "s1", "cwd": "/tmp"},
	})
	errFrame = tc.readFrame()
	if errFrame["code"] != "unknown_tool" || errFrame["id"] != "tc-unk" {
		t.Fatalf("unknown_tool frame = %v", errFrame)
	}

	tc.sendJSON(map[string]any{
		"v":         1,
		"type":      "tools.call",
		"id":        "tc-bad-harness",
		"name":      "ccx_repo_overview",
		"arguments": map[string]any{},
		"context":   map[string]any{"harness": "bogus", "session_id": "s1", "cwd": "/tmp"},
	})
	errFrame = tc.readFrame()
	if errFrame["code"] != "invalid_request" || errFrame["id"] != "tc-bad-harness" {
		t.Fatalf("bad harness frame = %v", errFrame)
	}

	tc.sendJSON(map[string]any{
		"v":     2,
		"type":  "hello",
		"id":    "h-2",
		"min_v": 2,
		"max_v": 3,
		"client": map[string]any{
			"name":    "future-client",
			"version": "2.0.0",
			"pid":     os.Getpid(),
		},
	})
	errFrame = tc.readFrame()
	if errFrame["type"] != "error" || errFrame["code"] != "unsupported_version" || errFrame["id"] != "h-2" {
		t.Fatalf("unsupported_version frame = %v", errFrame)
	}
	details, ok := errFrame["details"].(map[string]any)
	if !ok || details["supported_min_v"] != float64(1) || details["supported_max_v"] != float64(1) {
		t.Fatalf("unsupported_version details = %v", errFrame["details"])
	}
	if err := tc.conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	buf := make([]byte, 1)
	if _, err := tc.reader.Read(buf); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF after unsupported_version, got %v", err)
	}
}

func TestDirectRequestWithoutHello(t *testing.T) {
	srv, _ := newTestServer(t)
	tc, cleanup := dialTestServer(t, srv)
	defer cleanup()

	tc.sendJSON(map[string]any{"v": 1, "type": "health.ping", "id": "direct-1"})
	res := tc.readFrame()
	if res["type"] != "health.ok" || res["id"] != "direct-1" || res["ok"] != true {
		t.Fatalf("direct health.ok = %v", res)
	}

	tc.sendJSON(map[string]any{"v": 1, "type": "tools.list", "id": "direct-2"})
	listRes := tc.readFrame()
	if listRes["type"] != "tools.list.ok" || listRes["id"] != "direct-2" {
		t.Fatalf("direct tools.list.ok = %v", listRes)
	}
}

func TestToolsListMatchesMCPServer(t *testing.T) {
	srv, p := newTestServer(t)
	tc, cleanup := dialTestServer(t, srv)
	defer cleanup()

	tc.sendJSON(map[string]any{"v": 1, "type": "tools.list", "id": "tl-1"})
	raw := tc.readRawLine()

	var listMap map[string]any
	if err := json.Unmarshal(raw, &listMap); err != nil {
		t.Fatalf("unmarshal tools.list.ok: %v", err)
	}
	assertAllowedKeys(t, listMap, []string{"v", "type", "id", "namespace", "tools"})

	var listOK ToolsListOK
	if err := json.Unmarshal(raw, &listOK); err != nil {
		t.Fatalf("unmarshal ToolsListOK: %v", err)
	}
	if listOK.Namespace.Name != "cc-context" {
		t.Fatalf("namespace.name = %q, want cc-context", listOK.Namespace.Name)
	}
	if !slices.Equal(listOK.Namespace.Aliases, []string{"cc_context", "ccx"}) {
		t.Fatalf("namespace.aliases = %v", listOK.Namespace.Aliases)
	}

	mcpSrv := mcpserver.NewServer(p, nil)
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := mcpSrv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("mcpSrv.Connect: %v", err)
	}
	defer func() { _ = ss.Close() }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer func() { _ = cs.Close() }()

	if got, want := listOK.Namespace.Instructions, cs.InitializeResult().Instructions; got != want {
		t.Errorf("instructions mismatch:\nUDS: %q\nMCP: %q", got, want)
	}

	mcpList, err := cs.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("MCP ListTools: %v", err)
	}

	udsByName := make(map[string]ToolDescriptor, len(listOK.Tools))
	for _, td := range listOK.Tools {
		udsByName[td.Name] = td
		if td.Exposure != "direct" {
			t.Errorf("tool %s exposure = %q, want direct", td.Name, td.Exposure)
		}
		if td.Annotations == nil {
			t.Errorf("tool %s missing annotations", td.Name)
		}
		if td.ExecutionMode != "parallel" && td.ExecutionMode != "sequential" {
			t.Errorf("tool %s execution_mode = %q", td.Name, td.ExecutionMode)
		}
		if td.InputSchema == nil || td.InputSchema.Type != "object" {
			t.Errorf("tool %s input_schema = %#v, want type object", td.Name, td.InputSchema)
		}
	}

	if len(listOK.Tools) != len(mcpList.Tools) {
		t.Fatalf("tool count UDS=%d MCP=%d", len(listOK.Tools), len(mcpList.Tools))
	}

	mcpNames := make([]string, 0, len(mcpList.Tools))
	udsNames := make([]string, 0, len(listOK.Tools))
	for _, mt := range mcpList.Tools {
		mcpNames = append(mcpNames, mt.Name)
		td, ok := udsByName[mt.Name]
		if !ok {
			t.Errorf("MCP tool %q missing from UDS tools.list", mt.Name)
			continue
		}
		if td.Description != mt.Description {
			t.Errorf("tool %s description mismatch", mt.Name)
		}
		mcpSchemaJSON, err := json.Marshal(mt.InputSchema)
		if err != nil {
			t.Fatalf("marshal MCP schema %s: %v", mt.Name, err)
		}
		udsSchemaJSON, err := json.Marshal(td.InputSchema)
		if err != nil {
			t.Fatalf("marshal UDS schema %s: %v", mt.Name, err)
		}
		var mcpSchemaVal, udsSchemaVal any
		if err := json.Unmarshal(mcpSchemaJSON, &mcpSchemaVal); err != nil {
			t.Fatalf("unmarshal MCP schema %s: %v", mt.Name, err)
		}
		if err := json.Unmarshal(udsSchemaJSON, &udsSchemaVal); err != nil {
			t.Fatalf("unmarshal UDS schema %s: %v", mt.Name, err)
		}
		if !reflect.DeepEqual(mcpSchemaVal, udsSchemaVal) {
			t.Errorf("tool %s schema mismatch:\nMCP: %s\nUDS: %s", mt.Name, mcpSchemaJSON, udsSchemaJSON)
		}
		mcpMetaJSON, _ := json.Marshal(mt.Meta)
		udsMetaJSON, _ := json.Marshal(td.Meta)
		if string(mcpMetaJSON) != string(udsMetaJSON) {
			t.Errorf("tool %s meta mismatch:\nMCP: %s\nUDS: %s", mt.Name, mcpMetaJSON, udsMetaJSON)
		}
	}
	for _, td := range listOK.Tools {
		udsNames = append(udsNames, td.Name)
	}
	slices.Sort(mcpNames)
	slices.Sort(udsNames)
	if !slices.Equal(mcpNames, udsNames) {
		t.Fatalf("tool name sets differ:\nMCP: %v\nUDS: %v", mcpNames, udsNames)
	}

	alwaysLoadTools := []string{"ccx_code_search", "ccx_code_outline", "ccx_code_read", "ccx_code_grep"}
	for _, name := range alwaysLoadTools {
		td := udsByName[name]
		if td.Meta["anthropic/alwaysLoad"] != true {
			t.Errorf("tool %s missing anthropic/alwaysLoad meta: %v", name, td.Meta)
		}
	}
}

func TestToolsCallMultiRepoConcurrent(t *testing.T) {
	repoA := initGitRepo(t, map[string]string{
		"main.go": "package main\n\nfunc AlphaMarker() string { return \"ALPHA_VALUE\" }\n",
		"doc.txt": "line1\nALPHA_LINE\nline3\n",
	})
	repoB := initGitRepo(t, map[string]string{
		"main.go": "package main\n\nfunc BetaMarker() string { return \"BETA_VALUE\" }\n",
		"doc.txt": "line1\nBETA_LINE\nline3\n",
	})

	srv, _ := newTestServer(t)
	sock := filepath.Join(shortTestDir(t), "ccx.sock")
	ln, err := Listen(ListenOptions{Name: "ccx", Version: "test", SocketPath: sock})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	defer func() {
		cancel()
		_ = ln.Close()
		<-done
	}()

	dial := func() *testClient {
		conn, err := net.DialTimeout("unix", sock, 2*time.Second)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return &testClient{t: t, conn: conn, reader: bufio.NewReader(conn)}
	}

	callTool := func(c *testClient, id, name string, args map[string]any, cwd string, env map[string]string) ToolsResult {
		ctxObj := map[string]any{
			"harness":    "pi",
			"session_id": "sess-" + id,
			"cwd":        cwd,
		}
		if len(env) > 0 {
			ctxObj["env"] = env
		}
		c.sendJSON(map[string]any{
			"v":         1,
			"type":      "tools.call",
			"id":        id,
			"name":      name,
			"arguments": args,
			"context":   ctxObj,
		})
		raw := c.readRawLine()
		var frameMap map[string]any
		if err := json.Unmarshal(raw, &frameMap); err != nil {
			t.Fatalf("unmarshal frame: %v", err)
		}
		assertAllowedKeys(t, frameMap, []string{"v", "type", "id", "is_error", "content", "structured_content", "details", "error", "terminate", "usage", "elapsed_ms"})
		var res ToolsResult
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatalf("unmarshal ToolsResult: %v", err)
		}
		if res.IsError && res.Error == nil {
			t.Fatalf("is_error=true without error object: %s", raw)
		}
		if !res.IsError && res.Error != nil {
			t.Fatalf("is_error=false with error object: %s", raw)
		}
		return res
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		c := dial()
		r := callTool(c, "a-read", "ccx_code_read", map[string]any{"path": "main.go"}, repoA, nil)
		if r.IsError || !strings.Contains(r.Content[0].Text, "ALPHA_VALUE") || !strings.Contains(r.Content[0].Text, repoA) {
			t.Errorf("repoA ccx_code_read unexpected: %+v", r)
		}
		r = callTool(c, "a-grep", "ccx_code_grep", map[string]any{"text": "AlphaMarker"}, repoA, nil)
		if r.IsError || !strings.Contains(r.Content[0].Text, "AlphaMarker") || strings.Contains(r.Content[0].Text, "BetaMarker") {
			t.Errorf("repoA ccx_code_grep unexpected: %+v", r)
		}
		r = callTool(c, "a-find", "ccx_repo_find", map[string]any{"globs": []string{"*.go"}}, repoA, nil)
		if r.IsError || !strings.Contains(r.Content[0].Text, "main.go") || !strings.Contains(r.Content[0].Text, repoA) {
			t.Errorf("repoA ccx_repo_find unexpected: %+v", r)
		}
		r = callTool(c, "a-edit", "ccx_code_edit", map[string]any{
			"path":    "doc.txt",
			"match":   "ALPHA_LINE",
			"content": "ALPHA_EDITED",
		}, repoA, nil)
		if r.IsError || !strings.Contains(r.Content[0].Text, "ALPHA_EDITED") {
			t.Errorf("repoA ccx_code_edit unexpected: %+v", r)
		}
	}()
	go func() {
		defer wg.Done()
		c := dial()
		r := callTool(c, "b-read", "ccx_code_read", map[string]any{"path": "main.go"}, repoB, nil)
		if r.IsError || !strings.Contains(r.Content[0].Text, "BETA_VALUE") || !strings.Contains(r.Content[0].Text, repoB) {
			t.Errorf("repoB ccx_code_read unexpected: %+v", r)
		}
		r = callTool(c, "b-overview", "ccx_repo_overview", map[string]any{}, repoB, nil)
		if r.IsError || !strings.Contains(r.Content[0].Text, repoB) {
			t.Errorf("repoB ccx_repo_overview unexpected: %+v", r)
		}
		r = callTool(c, "b-bash", "BashFormat", map[string]any{
			"command": []string{"/bin/sh", "-c", `printf '{"cwd":"%s","env":"%s"}\n' "$(pwd)" "$CCX_TEST_ENV"`},
			"format":  "json",
		}, repoB, map[string]string{"CCX_TEST_ENV": "from-context-env"})
		if r.IsError || !strings.Contains(r.Content[0].Text, "from-context-env") || !strings.Contains(r.Content[0].Text, repoB) {
			t.Errorf("repoB BashFormat unexpected: %+v", r)
		}
	}()
	wg.Wait()

	dataA, err := os.ReadFile(filepath.Join(repoA, "doc.txt"))
	if err != nil || !strings.Contains(string(dataA), "ALPHA_EDITED") {
		t.Fatalf("repoA doc.txt = %q, err = %v", dataA, err)
	}
	dataB, err := os.ReadFile(filepath.Join(repoB, "doc.txt"))
	if err != nil || !strings.Contains(string(dataB), "BETA_LINE") {
		t.Fatalf("repoB doc.txt unexpectedly changed: %q, err = %v", dataB, err)
	}

	c := dial()
	invalidRes := callTool(c, "err-invalid", "ccx_code_read", map[string]any{}, repoA, nil)
	if !invalidRes.IsError || invalidRes.Error.Code != "invalid_arguments" {
		t.Fatalf("expected invalid_arguments, got %+v", invalidRes)
	}

	notFoundRes := callTool(c, "err-notfound", "ccx_code_read", map[string]any{"path": "does-not-exist.txt"}, repoA, nil)
	if !notFoundRes.IsError || notFoundRes.Error.Code != "not_found" {
		t.Fatalf("expected not_found, got %+v", notFoundRes)
	}

	docsRes := callTool(c, "docs-1", "list_created_documents", map[string]any{}, repoA, nil)
	if docsRes.IsError {
		t.Fatalf("list_created_documents with session_id failed: %+v", docsRes)
	}
}

func TestToolsCancelTimeoutProgressAndToolsChanged(t *testing.T) {
	srv, _ := newTestServer(t)
	tc, cleanup := dialTestServer(t, srv)
	defer cleanup()

	repo := t.TempDir()

	tc.sendJSON(map[string]any{
		"v":    1,
		"type": "tools.call",
		"id":   "cancel-1",
		"name": "BashFormat",
		"arguments": map[string]any{
			"command": []string{"/bin/sh", "-c", "sleep 10"},
		},
		"context": map[string]any{
			"harness":    "pi",
			"session_id": "sess-cancel",
			"cwd":        repo,
		},
	})
	time.Sleep(50 * time.Millisecond)
	tc.sendJSON(map[string]any{
		"v":         1,
		"type":      "tools.cancel",
		"target_id": "cancel-1",
		"reason":    "user_abort",
	})
	tc.sendJSON(map[string]any{
		"v":         1,
		"type":      "tools.cancel",
		"target_id": "nonexistent-id",
		"reason":    "ignored",
	})

	cancelRaw := tc.readRawLine()
	var cancelRes ToolsResult
	if err := json.Unmarshal(cancelRaw, &cancelRes); err != nil {
		t.Fatalf("unmarshal cancel result: %v", err)
	}
	if cancelRes.ID != "cancel-1" || !cancelRes.IsError || cancelRes.Error == nil || cancelRes.Error.Code != "cancelled" {
		t.Fatalf("cancel result = %+v", cancelRes)
	}
	if cancelRes.Error.Retryable == nil || *cancelRes.Error.Retryable {
		t.Fatalf("cancelled retryable = %v, want false", cancelRes.Error.Retryable)
	}

	tc.sendJSON(map[string]any{
		"v":    1,
		"type": "tools.call",
		"id":   "timeout-1",
		"name": "BashFormat",
		"arguments": map[string]any{
			"command": []string{"/bin/sh", "-c", "sleep 5"},
		},
		"context": map[string]any{
			"harness":          "pi",
			"session_id":       "sess-timeout",
			"cwd":              repo,
			"deadline_unix_ms": time.Now().Add(80 * time.Millisecond).UnixMilli(),
		},
	})
	timeoutRaw := tc.readRawLine()
	var timeoutRes ToolsResult
	if err := json.Unmarshal(timeoutRaw, &timeoutRes); err != nil {
		t.Fatalf("unmarshal timeout result: %v", err)
	}
	if timeoutRes.ID != "timeout-1" || !timeoutRes.IsError || timeoutRes.Error == nil || timeoutRes.Error.Code != "timeout" {
		t.Fatalf("timeout result = %+v", timeoutRes)
	}
	if timeoutRes.Error.Retryable == nil || !*timeoutRes.Error.Retryable {
		t.Fatalf("timeout retryable = %v, want true", timeoutRes.Error.Retryable)
	}

	srv.NotifyToolsChanged("binary_upgraded")
	changedFrame := tc.readFrame()
	assertAllowedKeys(t, changedFrame, []string{"v", "type", "reason"})
	if changedFrame["type"] != "tools.changed" || changedFrame["reason"] != "binary_upgraded" {
		t.Fatalf("tools.changed = %v", changedFrame)
	}

	var got []mcpserver.Progress
	pctx := mcpserver.WithProgress(context.Background(), func(p mcpserver.Progress) {
		got = append(got, p)
	})
	w := &slowProgressWriter{ctx: pctx}
	_, _ = io.WriteString(w, "ccx: still waiting on rg\n\nccx: done\n")
	if len(got) != 2 || got[0].Message != "ccx: still waiting on rg" || got[1].Message != "ccx: done" {
		t.Fatalf("slowProgressWriter emitted %+v", got)
	}
}

func TestFramingRules(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.maxFrameBytes = 4096
	tc, cleanup := dialTestServer(t, srv)
	defer cleanup()

	tc.sendRaw("{\"v\":1,\"type\":\"health.ping\",\"id\":\"crlf-1\"}\r\n")
	frame := tc.readFrame()
	if frame["type"] != "health.ok" || frame["id"] != "crlf-1" {
		t.Fatalf("CRLF response = %v", frame)
	}

	sep := "hello\u2028world\u2029end"
	repo := initGitRepo(t, map[string]string{"sep.txt": sep + "\n"})
	tc.sendRaw(`{"v":1,"type":"tools.call","id":"ls-1","name":"ccx_code_grep","arguments":{"text":"` + sep + `"},"context":{"harness":"pi","session_id":"s1","cwd":"` + repo + `"}}` + "\n")
	res := tc.readFrame()
	if res["type"] != "tools.result" || res["id"] != "ls-1" || res["is_error"] != false {
		t.Fatalf("U+2028/U+2029 response = %v", res)
	}

	oversized := `{"v":1,"type":"health.ping","id":"` + strings.Repeat("a", 5000) + `"}` + "\n"
	tc.sendRaw(oversized)
	errFrame := tc.readFrame()
	if errFrame["type"] != "error" || errFrame["code"] != "frame_too_large" {
		t.Fatalf("oversized frame response = %v", errFrame)
	}
}

func TestListenPermissionsStaleSocketAndPointerFile(t *testing.T) {
	dir := shortTestDir(t)
	toolsDir := filepath.Join(dir, "tools")

	ln, err := Listen(ListenOptions{Name: "ccx", Version: "1.0.0", ToolsDir: toolsDir})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	dirInfo, err := os.Stat(toolsDir)
	if err != nil {
		t.Fatalf("Stat toolsDir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("toolsDir perm = %o, want 700", perm)
	}
	sockInfo, err := os.Stat(ln.SocketPath)
	if err != nil {
		t.Fatalf("Stat socket: %v", err)
	}
	if perm := sockInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket perm = %o, want 600", perm)
	}
	if filepath.Base(ln.SocketPath) != "ccx.sock" {
		t.Fatalf("socket basename = %q, want ccx.sock", filepath.Base(ln.SocketPath))
	}

	if _, err := Listen(ListenOptions{Name: "ccx", Version: "1.0.0", ToolsDir: toolsDir}); err == nil {
		t.Fatalf("expected live socket collision error")
	}

	sockPath := ln.SocketPath
	if err := ln.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("socket still exists after Close: %v", err)
	}

	staleLn, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("seed stale socket: %v", err)
	}
	staleLn.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = staleLn.Close()
	ln2, err := Listen(ListenOptions{Name: "ccx", Version: "1.0.0", ToolsDir: toolsDir})
	if err != nil {
		t.Fatalf("Listen over stale socket: %v", err)
	}
	_ = ln2.Close()

	longToolsDir := filepath.Join(t.TempDir(), strings.Repeat("a", 90))
	lnLong, err := Listen(ListenOptions{Name: "ccx", Version: "1.2.3", ToolsDir: longToolsDir})
	if err != nil {
		t.Fatalf("Listen longToolsDir: %v", err)
	}
	defer func() { _ = lnLong.Close() }()
	if len(lnLong.SocketPath) > MaxSunPathBytes {
		t.Fatalf("short socket path len = %d > %d", len(lnLong.SocketPath), MaxSunPathBytes)
	}
	if lnLong.PointerPath != filepath.Join(longToolsDir, "ccx.json") {
		t.Fatalf("pointer path = %q", lnLong.PointerPath)
	}
	rawPtr, err := os.ReadFile(lnLong.PointerPath)
	if err != nil {
		t.Fatalf("read pointer: %v", err)
	}
	var ptr PointerFile
	if err := json.Unmarshal(rawPtr, &ptr); err != nil {
		t.Fatalf("unmarshal pointer: %v", err)
	}
	if ptr.V != 1 || ptr.Name != "ccx" || ptr.Socket != lnLong.SocketPath || ptr.PID != os.Getpid() || ptr.Version != "1.2.3" {
		t.Fatalf("pointer = %+v", ptr)
	}
}

func TestProtocolGoldenRequests(t *testing.T) {
	srv, _ := newTestServer(t)
	tc, cleanup := dialTestServer(t, srv)
	defer cleanup()

	repo := initGitRepo(t, map[string]string{
		"hello.go": "package main\n\nfunc Greet() string { return \"hi\" }\n",
	})

	tc.sendRaw(`{"v":1,"type":"hello","id":"ctrl-1","min_v":1,"max_v":1,"client":{"name":"pi-core-hub","version":"1.0.0","harness":"pi","session_id":"01a27f6a-0cc4-76cb-b549-24642e3367ab","pid":57474},"capabilities":["streaming","cancel","structured_content","tools_changed"]}` + "\n")
	hello := tc.readFrame()
	if hello["v"] != float64(1) || hello["type"] != "hello.ok" || hello["id"] != "ctrl-1" || hello["selected_v"] != float64(1) {
		t.Fatalf("golden hello.ok = %v", hello)
	}

	tc.sendRaw(`{"v":1,"type":"health.ping","id":"ctrl-2"}` + "\n")
	health := tc.readFrame()
	if health["v"] != float64(1) || health["type"] != "health.ok" || health["id"] != "ctrl-2" || health["ok"] != true {
		t.Fatalf("golden health.ok = %v", health)
	}

	tc.sendRaw(`{"v":1,"type":"tools.list","id":"tl-1","cwd":"` + repo + `","session_id":"01a27f6a-0cc4-76cb-b549-24642e3367ab"}` + "\n")
	listed := tc.readFrame()
	if listed["v"] != float64(1) || listed["type"] != "tools.list.ok" || listed["id"] != "tl-1" {
		t.Fatalf("golden tools.list.ok = %v", listed)
	}
	tools := listed["tools"].([]any)
	if len(tools) == 0 {
		t.Fatalf("golden tools.list.ok returned empty tools")
	}

	tc.sendRaw(`{"v":1,"type":"tools.call","id":"tc-1","name":"ccx_code_read","arguments":{"path":"hello.go"},"context":{"harness":"pi","session_id":"01a27f6a-0cc4-76cb-b549-24642e3367ab","cwd":"` + repo + `","tool_call_id":"toolu_019DSsEehKyNGVnzAW2HjYTr","client_pid":57474,"stream_progress":true}}` + "\n")
	called := tc.readFrame()
	assertAllowedKeys(t, called, []string{"v", "type", "id", "is_error", "content", "structured_content", "details", "error", "terminate", "usage", "elapsed_ms"})
	if called["v"] != float64(1) || called["type"] != "tools.result" || called["id"] != "tc-1" || called["is_error"] != false {
		t.Fatalf("golden tools.result = %v", called)
	}
	if _, hasErr := called["error"]; hasErr {
		t.Fatalf("golden ok tools.result must omit error key: %v", called)
	}
	blocks := called["content"].([]any)
	if len(blocks) == 0 {
		t.Fatalf("golden tools.result empty content")
	}
	firstBlock := blocks[0].(map[string]any)
	if firstBlock["type"] != "text" || !strings.Contains(firstBlock["text"].(string), "func Greet()") {
		t.Fatalf("golden tools.result text = %v", firstBlock)
	}
}

func TestListenRefusesNonSocketAndOnlyUnlinksStaleSocket(t *testing.T) {
	dir := shortTestDir(t)

	regPath := filepath.Join(dir, "regular.sock")
	if err := os.WriteFile(regPath, []byte("do-not-delete"), 0o600); err != nil {
		t.Fatalf("write regular file: %v", err)
	}
	if _, err := Listen(ListenOptions{SocketPath: regPath}); err == nil {
		t.Fatal("Listen succeeded on a regular file, want error")
	}
	content, err := os.ReadFile(regPath)
	if err != nil || string(content) != "do-not-delete" {
		t.Fatalf("regular file was modified or removed: content=%q err=%v", content, err)
	}

	targetPath := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(targetPath, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	linkPath := filepath.Join(dir, "link.sock")
	if err := os.Symlink(targetPath, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := Listen(ListenOptions{SocketPath: linkPath}); err == nil {
		t.Fatal("Listen succeeded on a symlink, want error")
	}
	if info, err := os.Lstat(linkPath); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink was removed or altered: info=%v err=%v", info, err)
	}

	dirPath := filepath.Join(dir, "subdir.sock")
	if err := os.Mkdir(dirPath, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, err := Listen(ListenOptions{SocketPath: dirPath}); err == nil {
		t.Fatal("Listen succeeded on a directory, want error")
	}
	if info, err := os.Lstat(dirPath); err != nil || !info.IsDir() {
		t.Fatalf("directory was removed: info=%v err=%v", info, err)
	}

	if os.Geteuid() != 0 {
		noPermPath := filepath.Join(dir, "noperm.sock")
		noPermLn, err := net.Listen("unix", noPermPath)
		if err != nil {
			t.Fatalf("create noperm socket: %v", err)
		}
		noPermLn.(*net.UnixListener).SetUnlinkOnClose(false)
		_ = noPermLn.Close()
		if err := os.Chmod(noPermPath, 0o000); err != nil {
			t.Fatalf("chmod noperm: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(noPermPath, 0o600) })
		if _, err := Listen(ListenOptions{SocketPath: noPermPath}); err == nil {
			t.Fatal("Listen succeeded on EACCES socket, want error")
		}
		if _, err := os.Lstat(noPermPath); err != nil {
			t.Fatalf("EACCES socket was unlinked: %v", err)
		}
	}

	stalePath := filepath.Join(dir, "stale.sock")
	staleLn, err := net.Listen("unix", stalePath)
	if err != nil {
		t.Fatalf("create stale socket: %v", err)
	}
	staleLn.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = staleLn.Close()

	recovered, err := Listen(ListenOptions{SocketPath: stalePath})
	if err != nil {
		t.Fatalf("Listen did not recover confirmed stale socket: %v", err)
	}
	_ = recovered.Close()
}

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, 0o700); err != nil { //nolint:gosec
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func fakeUVDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeExecutable(t, filepath.Join(dir, "uv"), "#!/bin/sh\nexit 0\n")
	return dir
}

func TestDefaultDeadlineAppliedWhenOmittedOrZero(t *testing.T) {
	if DefaultTimeoutMS != 120_000 {
		t.Fatalf("DefaultTimeoutMS = %d, want 120000", DefaultTimeoutMS)
	}
	p := proxy.New()
	t.Cleanup(func() { _ = p.Close(context.Background()) })
	cat := mcpserver.NewCatalog(p, nil)

	defaultSrv := New(Options{Catalog: cat})
	if defaultSrv.defaultTimeoutMS != 120_000 {
		t.Fatalf("New defaultTimeoutMS = %d, want 120000", defaultSrv.defaultTimeoutMS)
	}

	srv := New(Options{
		Catalog:          cat,
		DefaultTimeoutMS: 80,
	})
	tc, cleanup := dialTestServer(t, srv)
	defer cleanup()

	repo := t.TempDir()

	tc.sendJSON(map[string]any{
		"v":         1,
		"type":      "tools.call",
		"id":        "omit-deadline",
		"name":      "BashFormat",
		"arguments": map[string]any{"command": []string{"/bin/sh", "-c", "sleep 5"}},
		"context": map[string]any{
			"harness":    "pi",
			"session_id": "sess-omit",
			"cwd":        repo,
		},
	})
	var omitRes ToolsResult
	if err := json.Unmarshal(tc.readRawLine(), &omitRes); err != nil {
		t.Fatalf("unmarshal omit result: %v", err)
	}
	if omitRes.ID != "omit-deadline" || !omitRes.IsError || omitRes.Error == nil || omitRes.Error.Code != "timeout" {
		t.Fatalf("omitted deadline result = %+v, want timeout", omitRes)
	}

	tc.sendJSON(map[string]any{
		"v":         1,
		"type":      "tools.call",
		"id":        "zero-deadline",
		"name":      "BashFormat",
		"arguments": map[string]any{"command": []string{"/bin/sh", "-c", "sleep 5"}},
		"context": map[string]any{
			"harness":          "pi",
			"session_id":       "sess-zero",
			"cwd":              repo,
			"deadline_unix_ms": 0,
		},
	})
	var zeroRes ToolsResult
	if err := json.Unmarshal(tc.readRawLine(), &zeroRes); err != nil {
		t.Fatalf("unmarshal zero result: %v", err)
	}
	if zeroRes.ID != "zero-deadline" || !zeroRes.IsError || zeroRes.Error == nil || zeroRes.Error.Code != "timeout" {
		t.Fatalf("zero deadline result = %+v, want timeout", zeroRes)
	}

	tc.sendJSON(map[string]any{
		"v":         1,
		"type":      "tools.call",
		"id":        "neg-deadline",
		"name":      "BashFormat",
		"arguments": map[string]any{"command": []string{"/bin/sh", "-c", "true"}},
		"context": map[string]any{
			"harness":          "pi",
			"session_id":       "sess-neg",
			"cwd":              repo,
			"deadline_unix_ms": -1,
		},
	})
	negFrame := tc.readFrame()
	if negFrame["type"] != "error" || negFrame["code"] != "invalid_request" || negFrame["id"] != "neg-deadline" {
		t.Fatalf("negative deadline frame = %v, want invalid_request", negFrame)
	}
}

type stallWriteConn struct {
	net.Conn
	stall atomic.Bool

	mu            sync.Mutex
	writeDeadline time.Time
	closeOnce     sync.Once
	closed        chan struct{}
}

func newStallWriteConn(c net.Conn) *stallWriteConn {
	return &stallWriteConn{
		Conn:   c,
		closed: make(chan struct{}),
	}
}

func (c *stallWriteConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.writeDeadline = t
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(t)
}

func (c *stallWriteConn) Write(p []byte) (int, error) {
	if !c.stall.Load() {
		return c.Conn.Write(p)
	}
	c.mu.Lock()
	dl := c.writeDeadline
	c.mu.Unlock()
	if dl.IsZero() {
		<-c.closed
		return 0, net.ErrClosed
	}
	wait := time.Until(dl)
	if wait <= 0 {
		return 0, os.ErrDeadlineExceeded
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	case <-timer.C:
		return 0, os.ErrDeadlineExceeded
	}
}

func (c *stallWriteConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

type interceptFirstListener struct {
	net.Listener
	firstOnce sync.Once
	wrappedCh chan *stallWriteConn
}

func (l *interceptFirstListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.firstOnce.Do(func() {
		sc := newStallWriteConn(conn)
		conn = sc
		l.wrappedCh <- sc
	})
	return conn, nil
}

func TestStalledPeerWriteDeadlineClosesStalledAndUnblocksHealthy(t *testing.T) {
	p := proxy.New()
	t.Cleanup(func() { _ = p.Close(context.Background()) })
	srv := New(Options{
		Catalog:      mcpserver.NewCatalog(p, nil),
		WriteTimeout: 400 * time.Millisecond,
	})

	sock := filepath.Join(shortTestDir(t), "ccx.sock")
	rawLn, err := Listen(ListenOptions{Name: "ccx", Version: "test", SocketPath: sock})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ln := &interceptFirstListener{
		Listener:  rawLn,
		wrappedCh: make(chan *stallWriteConn, 1),
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	defer func() {
		cancel()
		_ = rawLn.Close()
		<-done
	}()

	dial := func() *testClient {
		conn, err := net.DialTimeout("unix", sock, 2*time.Second)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return &testClient{t: t, conn: conn, reader: bufio.NewReader(conn)}
	}

	stalledClient := dial()
	stalledConn := <-ln.wrappedCh
	stalledClient.sendJSON(map[string]any{"v": 1, "type": "health.ping", "id": "s-1"})
	if frame := stalledClient.readFrame(); frame["type"] != "health.ok" {
		t.Fatalf("stalled client ping = %v", frame)
	}

	healthyClient := dial()
	healthyClient.sendJSON(map[string]any{"v": 1, "type": "health.ping", "id": "h-1"})
	if frame := healthyClient.readFrame(); frame["type"] != "health.ok" {
		t.Fatalf("healthy client ping = %v", frame)
	}

	stalledConn.stall.Store(true)

	start := time.Now()
	srv.NotifyToolsChanged("reload")
	if elapsed := time.Since(start); elapsed >= 150*time.Millisecond {
		t.Fatalf("NotifyToolsChanged blocked for %v on stalled peer", elapsed)
	}

	changed := healthyClient.readFrame()
	if changed["type"] != "tools.changed" || changed["reason"] != "reload" {
		t.Fatalf("healthy client frame = %v, want tools.changed", changed)
	}
	if elapsed := time.Since(start); elapsed >= 250*time.Millisecond {
		t.Fatalf("healthy peer received tools.changed after %v, stalled by slow peer", elapsed)
	}

	select {
	case <-stalledConn.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("stalled peer was not closed after WriteTimeout")
	}

	srv.connsMu.Lock()
	remaining := len(srv.conns)
	srv.connsMu.Unlock()
	if remaining != 1 {
		t.Fatalf("remaining conns = %d, want 1", remaining)
	}

	healthyClient.sendJSON(map[string]any{"v": 1, "type": "health.ping", "id": "h-2"})
	if frame := healthyClient.readFrame(); frame["type"] != "health.ok" || frame["id"] != "h-2" {
		t.Fatalf("healthy client follow-up ping = %v", frame)
	}
}

func TestUpgradeDrainsInFlightRejectsNewCallsAndExits(t *testing.T) {
	p := proxy.New()
	t.Cleanup(func() { _ = p.Close(context.Background()) })

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	eng := codeexec.NewEngine(p, codeexec.NewMemoryStore(), codeexec.WithDiscover(func(ctx context.Context) (codeexec.Inventory, error) {
		enterOnce.Do(func() { close(entered) })
		select {
		case <-release:
			return codeexec.Inventory{}, nil
		case <-ctx.Done():
			return codeexec.Inventory{}, ctx.Err()
		}
	}))
	t.Cleanup(func() { _ = eng.Close() })

	var upgraded atomic.Bool
	srv := New(Options{
		Catalog:              mcpserver.NewCatalog(p, eng),
		UpgradeCheckInterval: 20 * time.Millisecond,
		Successor: func() string {
			if upgraded.Load() {
				return "/usr/local/bin/ccx-new"
			}
			return ""
		},
	})

	sock := filepath.Join(shortTestDir(t), "ccx.sock")
	ln, err := Listen(ListenOptions{Name: "ccx", Version: "test", SocketPath: sock})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()

	dial := func() *testClient {
		conn, err := net.DialTimeout("unix", sock, 2*time.Second)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return &testClient{t: t, conn: conn, reader: bufio.NewReader(conn)}
	}

	busyClient := dial()
	idleClient := dial()
	busyClient.sendJSON(map[string]any{"v": 1, "type": "health.ping", "id": "b-1"})
	_ = busyClient.readFrame()
	idleClient.sendJSON(map[string]any{"v": 1, "type": "health.ping", "id": "i-1"})
	_ = idleClient.readFrame()

	uvDir := fakeUVDir(t)
	repo := t.TempDir()
	busyClient.sendJSON(map[string]any{
		"v":         1,
		"type":      "tools.call",
		"id":        "inflight-1",
		"name":      "ccx_exec_tools",
		"arguments": map[string]any{},
		"context": map[string]any{
			"harness":    "pi",
			"session_id": "sess-busy",
			"cwd":        repo,
			"env":        map[string]string{"PATH": uvDir},
		},
	})

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight call never entered discover")
	}

	upgraded.Store(true)

	if err := idleClient.conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline idle: %v", err)
	}
	if _, err := idleClient.reader.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("idle peer read = %v, want EOF", err)
	}

	select {
	case err := <-done:
		t.Fatalf("Serve exited prematurely while call was in-flight: %v", err)
	default:
	}

	if conn, err := net.DialTimeout("unix", sock, 200*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatal("dial succeeded while daemon is draining for upgrade")
	}

	busyClient.sendJSON(map[string]any{
		"v":         1,
		"type":      "tools.call",
		"id":        "rejected-call",
		"name":      "ccx_repo_overview",
		"arguments": map[string]any{},
		"context": map[string]any{
			"harness":    "pi",
			"session_id": "sess-busy",
			"cwd":        repo,
		},
	})
	rejCall := busyClient.readFrame()
	if rejCall["type"] != "error" || rejCall["id"] != "rejected-call" || rejCall["code"] != "session_closing" || rejCall["retryable"] != true {
		t.Fatalf("rejected call frame = %v, want retryable session_closing", rejCall)
	}

	busyClient.sendJSON(map[string]any{"v": 1, "type": "tools.list", "id": "rejected-list"})
	rejList := busyClient.readFrame()
	if rejList["type"] != "error" || rejList["id"] != "rejected-list" || rejList["code"] != "session_closing" || rejList["retryable"] != true {
		t.Fatalf("rejected list frame = %v, want retryable session_closing", rejList)
	}

	close(release)

	var res ToolsResult
	if err := json.Unmarshal(busyClient.readRawLine(), &res); err != nil {
		t.Fatalf("unmarshal inflight result: %v", err)
	}
	if res.ID != "inflight-1" || res.IsError {
		t.Fatalf("in-flight result = %+v, want success", res)
	}

	if err := busyClient.conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline busy: %v", err)
	}
	if _, err := busyClient.reader.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("busy peer after drain = %v, want EOF", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned error after drain: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not exit after draining in-flight call")
	}
}

func TestSuccessorDetectsBinaryReplacement(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "ccx")
	writeExecutable(t, bin, "#!/bin/sh\necho v1\n")
	t.Setenv("PATH", dir)

	succ, err := binarySuccessor(bin, "ccx")
	if err != nil {
		t.Fatalf("binarySuccessor: %v", err)
	}
	if got := succ(); got != "" {
		t.Fatalf("before upgrade Successor() = %q, want empty", got)
	}

	next := filepath.Join(dir, "ccx.new")
	writeExecutable(t, next, "#!/bin/sh\necho v2\n")
	if err := os.Rename(next, bin); err != nil {
		t.Fatalf("rename replacement: %v", err)
	}
	if got := succ(); got != bin {
		t.Fatalf("after upgrade Successor() = %q, want %q", got, bin)
	}
}

func TestSuccessorDetectsHomebrewSymlinkUpgrade(t *testing.T) {
	root := t.TempDir()
	v1Bin := filepath.Join(root, "Cellar", "ccx", "1.0.0", "bin", "ccx")
	if err := os.MkdirAll(filepath.Dir(v1Bin), 0o700); err != nil {
		t.Fatalf("MkdirAll v1: %v", err)
	}
	writeExecutable(t, v1Bin, "#!/bin/sh\necho v1\n")

	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatalf("MkdirAll bin: %v", err)
	}
	stableLink := filepath.Join(binDir, "ccx")
	if err := os.Symlink(filepath.Join("..", "Cellar", "ccx", "1.0.0", "bin", "ccx"), stableLink); err != nil {
		t.Fatalf("Symlink v1: %v", err)
	}

	succ, err := binarySuccessor(stableLink, stableLink)
	if err != nil {
		t.Fatalf("binarySuccessor: %v", err)
	}
	if got := succ(); got != "" {
		t.Fatalf("before upgrade Successor() = %q, want empty", got)
	}

	v2Bin := filepath.Join(root, "Cellar", "ccx", "2.0.0", "bin", "ccx")
	if err := os.MkdirAll(filepath.Dir(v2Bin), 0o700); err != nil {
		t.Fatalf("MkdirAll v2: %v", err)
	}
	writeExecutable(t, v2Bin, "#!/bin/sh\necho v2\n")

	tmpLink := filepath.Join(binDir, "ccx.next")
	if err := os.Symlink(filepath.Join("..", "Cellar", "ccx", "2.0.0", "bin", "ccx"), tmpLink); err != nil {
		t.Fatalf("Symlink v2: %v", err)
	}
	if err := os.Rename(tmpLink, stableLink); err != nil {
		t.Fatalf("Rename symlink: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(root, "Cellar", "ccx", "1.0.0")); err != nil {
		t.Fatalf("RemoveAll v1: %v", err)
	}

	if got := succ(); got != stableLink {
		t.Fatalf("after upgrade Successor() = %q, want %q", got, stableLink)
	}
}

func TestProgressSerializedBeforeToolsResult(t *testing.T) {
	p := proxy.New()
	t.Cleanup(func() { _ = p.Close(context.Background()) })

	stopSpam := make(chan struct{})
	var spamWG sync.WaitGroup
	t.Cleanup(func() {
		close(stopSpam)
		spamWG.Wait()
	})

	eng := codeexec.NewEngine(p, codeexec.NewMemoryStore(), codeexec.WithDiscover(func(ctx context.Context) (codeexec.Inventory, error) {
		mcpserver.ReportProgress(ctx, mcpserver.Progress{Message: "step-1"})
		mcpserver.ReportProgress(ctx, mcpserver.Progress{Message: "step-2"})
		for range 4 {
			spamWG.Add(1)
			go func() {
				defer spamWG.Done()
				for {
					select {
					case <-stopSpam:
						return
					default:
						mcpserver.ReportProgress(ctx, mcpserver.Progress{Message: "tick"})
					}
				}
			}()
		}
		time.Sleep(10 * time.Millisecond)
		return codeexec.Inventory{}, nil
	}))
	t.Cleanup(func() { _ = eng.Close() })

	srv := New(Options{Catalog: mcpserver.NewCatalog(p, eng)})
	tc, cleanup := dialTestServer(t, srv)
	defer cleanup()

	stream := true
	tc.sendJSON(map[string]any{
		"v":         1,
		"type":      "tools.call",
		"id":        "prog-1",
		"name":      "ccx_exec_tools",
		"arguments": map[string]any{},
		"context": map[string]any{
			"harness":         "pi",
			"session_id":      "sess-prog",
			"cwd":             t.TempDir(),
			"stream_progress": stream,
			"env":             map[string]string{"PATH": fakeUVDir(t)},
		},
	})

	sawResult := false
	lastSeq := 0
	progressCount := 0
	for {
		frame := tc.readFrame()
		switch frame["type"] {
		case "tools.progress":
			if sawResult {
				t.Fatalf("received tools.progress after tools.result: %v", frame)
			}
			seq := int(frame["seq"].(float64))
			if seq != lastSeq+1 {
				t.Fatalf("non-monotonic progress seq = %d after %d", seq, lastSeq)
			}
			lastSeq = seq
			progressCount++
		case "tools.result":
			if sawResult {
				t.Fatalf("duplicate tools.result: %v", frame)
			}
			if frame["id"] != "prog-1" || frame["is_error"] != false {
				t.Fatalf("unexpected tools.result: %v", frame)
			}
			sawResult = true
			time.Sleep(15 * time.Millisecond)
			tc.sendJSON(map[string]any{"v": 1, "type": "health.ping", "id": "after-1"})
		case "health.ok":
			if frame["id"] == "after-1" {
				if progressCount < 2 {
					t.Fatalf("progressCount = %d, want >= 2", progressCount)
				}
				return
			}
		default:
			t.Fatalf("unexpected frame: %v", frame)
		}
	}
}

func TestToolsResultEmptyTextEmitsTextField(t *testing.T) {
	srv, _ := newTestServer(t)
	tc, cleanup := dialTestServer(t, srv)
	defer cleanup()

	tc.sendJSON(map[string]any{
		"v":    1,
		"type": "tools.call",
		"id":   "empty-text-1",
		"name": "BashFormat",
		"arguments": map[string]any{
			"command": []string{"/bin/sh", "-c", "true"},
		},
		"context": map[string]any{
			"harness":    "pi",
			"session_id": "sess-empty",
			"cwd":        t.TempDir(),
		},
	})
	frame := tc.readFrame()
	if frame["type"] != "tools.result" || frame["id"] != "empty-text-1" || frame["is_error"] != false {
		t.Fatalf("unexpected frame = %v", frame)
	}
	content, ok := frame["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("content = %v, want 1 block", frame["content"])
	}
	block, ok := content[0].(map[string]any)
	if !ok {
		t.Fatalf("content[0] = %T, want object", content[0])
	}
	if block["type"] != "text" {
		t.Fatalf("content[0].type = %v, want text", block["type"])
	}
	textVal, hasText := block["text"]
	if !hasText || textVal != "" {
		t.Fatalf("content[0] = %v, want explicit empty text field", block)
	}
}

func TestBuildCallEnvMapsHarnessAndSession(t *testing.T) {
	got := buildCallEnv(map[string]string{"FOO": "bar"}, "cursor-ide", "sess-1")
	want := []string{"FOO=bar", "CLAUDE_CODE_SESSION_ID=sess-1", "CCX_HARNESS=cursor"}
	if !slices.Equal(got, want) {
		t.Fatalf("buildCallEnv(cursor-ide) = %v, want %v", got, want)
	}

	gotPi := buildCallEnv(nil, "pi", "sess-2")
	wantPi := []string{"PI_SESSION_ID=sess-2", "CCX_HARNESS=pi"}
	if !slices.Equal(gotPi, wantPi) {
		t.Fatalf("buildCallEnv(pi) = %v, want %v", gotPi, wantPi)
	}

	gotPiOverride := buildCallEnv(map[string]string{"PI_SESSION_ID": "explicit-pi"}, "pi", "sess-4")
	wantPiOverride := []string{"PI_SESSION_ID=explicit-pi", "CCX_HARNESS=pi"}
	if !slices.Equal(gotPiOverride, wantPiOverride) {
		t.Fatalf("buildCallEnv(pi override) = %v, want %v", gotPiOverride, wantPiOverride)
	}

	gotOverride := buildCallEnv(map[string]string{"CCX_HARNESS": "claude", "CLAUDE_CODE_SESSION_ID": "explicit"}, "pi", "sess-3")
	wantOverride := []string{"CCX_HARNESS=claude", "CLAUDE_CODE_SESSION_ID=explicit"}
	if !slices.Equal(gotOverride, wantOverride) {
		t.Fatalf("buildCallEnv(override) = %v, want %v", gotOverride, wantOverride)
	}
}
