//go:build darwin

package toolserver_test

import (
	"strings"
	"testing"

	"github.com/yasyf/daemonkit/launchd"

	"github.com/yasyf/cc-context/internal/toolserver"
)

func TestServiceAgentPlistGeneration(t *testing.T) {
	program := "/opt/homebrew/Cellar/ccx/1.0.0/bin/ccx"
	socketPath := toolserver.DefaultSocketPath("/Users/example")
	logPath := "/Users/example/.daemonkit/a/ccx-serve/daemon.log"

	wantSocket := "/Users/example/.local/state/agent-core/tools/ccx.sock"
	if socketPath != wantSocket {
		t.Fatalf("DefaultSocketPath = %q, want %q", socketPath, wantSocket)
	}

	agent, err := toolserver.ServiceAgent(program, socketPath, logPath)
	if err != nil {
		t.Fatalf("ServiceAgent: %v", err)
	}
	if agent.Label != toolserver.ServiceLabel {
		t.Fatalf("Label = %q, want %q", agent.Label, toolserver.ServiceLabel)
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
		"<key>Label</key>\n    <string>com.yasyf.ccx.serve</string>",
		"<string>" + program + "</string>",
		"<string>serve</string>",
		"<string>--socket</string>",
		"<string>" + wantSocket + "</string>",
		"<key>RunAtLoad</key>\n    <true/>",
		"<key>KeepAlive</key>\n    <true/>",
		"<key>ExitTimeOut</key>\n    <integer>30</integer>",
		"<key>ProcessType</key>\n    <string>Standard</string>",
		"<key>StandardOutPath</key>\n    <string>" + logPath + "</string>",
		"<key>StandardErrorPath</key>\n    <string>" + logPath + "</string>",
		"<key>" + launchd.OwnerEnvKey + "</key>\n        <string>daemonkit</string>",
		"<key>PATH</key>\n        <string>/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("generated plist missing %q:\n%s", want, plist)
		}
	}

	if _, err := toolserver.ServiceAgent("relative/ccx", socketPath, logPath); err == nil {
		t.Fatal("ServiceAgent accepted relative program path")
	}
	if _, err := toolserver.ServiceAgent(program, "relative/ccx.sock", logPath); err == nil {
		t.Fatal("ServiceAgent accepted relative socket path")
	}
	if _, err := toolserver.ServiceAgent(program, "/Users/example/../ccx.sock", logPath); err == nil {
		t.Fatal("ServiceAgent accepted unclean socket path")
	}
	if _, err := toolserver.ServiceAgent(program, socketPath, "relative/daemon.log"); err == nil {
		t.Fatal("ServiceAgent accepted relative log path")
	}
}
