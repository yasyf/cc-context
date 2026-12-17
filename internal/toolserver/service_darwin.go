//go:build darwin

package toolserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/yasyf/daemonkit/launchd"
	"github.com/yasyf/daemonkit/paths"
)

const (
	// ServiceAgentName names the ccx serve LaunchAgent state directory under daemonkit.
	ServiceAgentName = "ccx-serve"
	// ServiceLabel is the launchd label for the ccx serve LaunchAgent.
	ServiceLabel = "com.yasyf.ccx.serve"

	servicePath        = "/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	serviceExitTimeout = 30 * time.Second
)

// DefaultSocketPath returns the default Agent Core tool socket path under home.
func DefaultSocketPath(home string) string {
	return filepath.Join(home, ".local", "state", "agent-core", "tools", "ccx.sock")
}

// DefaultLogPath returns the LaunchAgent log path under ccx serve's daemonkit state directory.
func DefaultLogPath() string {
	return filepath.Join(paths.Agent(ServiceAgentName).StateDir(), "daemon.log")
}

// ServiceAgent builds and validates the KeepAlive LaunchAgent specification for ccx serve.
func ServiceAgent(program, socketPath, logPath string) (launchd.Agent, error) {
	if socketPath == "" || !filepath.IsAbs(socketPath) || filepath.Clean(socketPath) != socketPath {
		return launchd.Agent{}, fmt.Errorf("toolserver: socket path %q is not exact and absolute", socketPath)
	}
	agent := launchd.Agent{
		Label:         ServiceLabel,
		Program:       program,
		Args:          []string{"serve", "--socket", socketPath},
		LogPath:       logPath,
		Env:           map[string]string{"PATH": servicePath},
		RestartPolicy: launchd.RestartAlways,
		ExitTimeOut:   serviceExitTimeout,
		ProcessType:   launchd.ProcessTypeStandard,
	}
	if _, err := agent.Plist(); err != nil {
		return launchd.Agent{}, err
	}
	return agent, nil
}

// InstallService reconciles the ccx serve LaunchAgent with launchd.
func InstallService(ctx context.Context, agent launchd.Agent) error {
	if err := os.MkdirAll(filepath.Dir(agent.LogPath), 0o700); err != nil { //nolint:gosec
		return fmt.Errorf("toolserver: ensure log directory: %w", err)
	}
	return launchd.Apply(ctx, launchctlRunner, agent)
}

// UninstallService removes the ccx serve LaunchAgent from launchd.
func UninstallService(ctx context.Context) error {
	return launchd.Remove(ctx, launchctlRunner, ServiceLabel)
}

func launchctlRunner(ctx context.Context, path string, args ...string) (string, int, error) {
	out, err := exec.CommandContext(ctx, path, args...).CombinedOutput() //nolint:gosec
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(out), exit.ExitCode(), nil
	}
	if err != nil {
		return string(out), -1, err
	}
	return string(out), 0, nil
}
