//go:build darwin

package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yasyf/daemonkit/launchd"

	"github.com/yasyf/cc-context/internal/toolserver"
)

func TestServeServiceAgentPlistGeneration(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	agent, err := serveServiceAgent()
	if err != nil {
		t.Fatalf("serveServiceAgent: %v", err)
	}
	if agent.Label != toolserver.ServiceLabel {
		t.Fatalf("Label = %q, want %q", agent.Label, toolserver.ServiceLabel)
	}
	wantSocket := filepath.Join(home, ".local", "state", "agent-core", "tools", "ccx.sock")
	wantArgs := []string{"serve", "--socket", wantSocket}
	if !slices.Equal(agent.Args, wantArgs) {
		t.Fatalf("Args = %v, want %v", agent.Args, wantArgs)
	}
	wantLog := toolserver.DefaultLogPath()
	if agent.LogPath != wantLog {
		t.Fatalf("LogPath = %q, want %q", agent.LogPath, wantLog)
	}
	if agent.RestartPolicy != launchd.RestartAlways {
		t.Fatalf("RestartPolicy = %v, want RestartAlways", agent.RestartPolicy)
	}
	if agent.ProcessType != launchd.ProcessTypeStandard {
		t.Fatalf("ProcessType = %q, want %q", agent.ProcessType, launchd.ProcessTypeStandard)
	}

	raw, err := agent.Plist()
	if err != nil {
		t.Fatalf("agent.Plist: %v", err)
	}
	plist := string(raw)
	for _, want := range []string{
		"<string>" + toolserver.ServiceLabel + "</string>",
		"<string>" + wantSocket + "</string>",
		"<key>KeepAlive</key>\n    <true/>",
		"<key>RunAtLoad</key>\n    <true/>",
		"<key>ProcessType</key>\n    <string>Standard</string>",
		"<string>" + wantLog + "</string>",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("generated plist missing %q:\n%s", want, plist)
		}
	}
}
