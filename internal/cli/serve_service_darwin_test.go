//go:build darwin

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yasyf/daemonkit/launchd"

	"github.com/yasyf/cc-context/internal/toolserver"
)

func writeFakeBinary(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Chmod(path, 0o700); err != nil { //nolint:gosec
		t.Fatalf("Chmod: %v", err)
	}
}

func TestResolveServeProgramPrefersStablePathLink(t *testing.T) {
	root := t.TempDir()
	cellarBin := filepath.Join(root, "Cellar", "ccx", "1.0.0", "bin", "ccx")
	writeFakeBinary(t, cellarBin)

	stableDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(stableDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	stableLink := filepath.Join(stableDir, "ccx")
	if err := os.Symlink(filepath.Join("..", "Cellar", "ccx", "1.0.0", "bin", "ccx"), stableLink); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	otherBin := filepath.Join(root, "dev", "ccx")
	writeFakeBinary(t, otherBin)

	tests := []struct {
		name       string
		executable string
		lookPath   func(string) (string, error)
		want       string
	}{
		{
			name:       "cellar executable resolves to stable PATH link",
			executable: cellarBin,
			lookPath:   func(string) (string, error) { return stableLink, nil },
			want:       stableLink,
		},
		{
			name:       "symlink executable stays un-evaluated when missing from PATH",
			executable: stableLink,
			lookPath:   func(string) (string, error) { return "", exec.ErrNotFound },
			want:       stableLink,
		},
		{
			name:       "different binary on PATH is not substituted",
			executable: otherBin,
			lookPath:   func(string) (string, error) { return stableLink, nil },
			want:       otherBin,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveServeProgram(tt.executable, tt.lookPath)
			if err != nil {
				t.Fatalf("resolveServeProgram: %v", err)
			}
			if got != tt.want {
				t.Fatalf("resolveServeProgram = %q, want %q", got, tt.want)
			}
		})
	}

	program, err := resolveServeProgram(cellarBin, func(string) (string, error) { return stableLink, nil })
	if err != nil {
		t.Fatalf("resolveServeProgram: %v", err)
	}
	agent, err := toolserver.ServiceAgent(
		program,
		filepath.Join(root, "ccx.sock"),
		filepath.Join(root, "daemon.log"),
	)
	if err != nil {
		t.Fatalf("ServiceAgent: %v", err)
	}
	raw, err := agent.Plist()
	if err != nil {
		t.Fatalf("agent.Plist: %v", err)
	}
	plist := string(raw)
	if !strings.Contains(plist, "<string>"+stableLink+"</string>") {
		t.Fatalf("plist missing stable program link %q:\n%s", stableLink, plist)
	}
	if strings.Contains(plist, "Cellar") {
		t.Fatalf("plist pinned Cellar path:\n%s", plist)
	}
}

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
