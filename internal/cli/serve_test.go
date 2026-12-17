package cli_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yasyf/cc-context/internal/cli"
)

func TestServeCommand(t *testing.T) {
	dir, err := os.MkdirTemp("", "ccxcli-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	toolsDir := filepath.Join(dir, "tools")
	sockPath := filepath.Join(toolsDir, "ccx.sock")

	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "sample.txt"), []byte("hello from ccx serve\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	root := cli.NewRootCmd()
	root.SetArgs([]string{"serve", "--tools-dir", toolsDir})
	errCh := make(chan error, 1)
	go func() {
		errCh <- root.ExecuteContext(ctx)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sockPath); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	conn, err := net.DialTimeout("unix", sockPath, 2*time.Second)
	if err != nil {
		t.Fatalf("Dial %s: %v", sockPath, err)
	}
	reader := bufio.NewReader(conn)

	send := func(v any) map[string]any {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		if _, err := conn.Write(append(b, '\n')); err != nil {
			t.Fatalf("Write: %v", err)
		}
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("ReadBytes: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal(line, &out); err != nil {
			t.Fatalf("Unmarshal %q: %v", line, err)
		}
		return out
	}

	listed := send(map[string]any{"v": 1, "type": "tools.list", "id": "tl-1"})
	if listed["type"] != "tools.list.ok" {
		t.Fatalf("tools.list = %v", listed)
	}
	tools := listed["tools"].([]any)
	if len(tools) != 20 {
		t.Fatalf("tool count = %d, want 20", len(tools))
	}

	called := send(map[string]any{
		"v":         1,
		"type":      "tools.call",
		"id":        "tc-1",
		"name":      "ccx_code_read",
		"arguments": map[string]any{"path": "sample.txt"},
		"context": map[string]any{
			"harness":    "pi",
			"session_id": "cli-test",
			"cwd":        repoDir,
		},
	})
	if called["type"] != "tools.result" || called["is_error"] != false {
		t.Fatalf("tools.call = %v", called)
	}
	content := called["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(content, "hello from ccx serve") {
		t.Fatalf("ccx_code_read content = %q", content)
	}

	_ = conn.Close()
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ExecuteContext: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("ccx serve did not exit after cancel")
	}
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("socket still exists after shutdown: %v", err)
	}
}
