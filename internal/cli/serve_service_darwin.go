//go:build darwin

package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/yasyf/daemonkit/launchd"

	"github.com/yasyf/cc-context/internal/toolserver"
)

func resolveServeProgram(executable string, lookPath func(string) (string, error)) (string, error) {
	execPath, err := filepath.Abs(executable)
	if err != nil {
		return "", fmt.Errorf("ccx serve install: resolve executable path: %w", err)
	}
	execInfo, err := os.Stat(execPath)
	if err != nil {
		return "", fmt.Errorf("ccx serve install: stat executable: %w", err)
	}
	if candidate, err := lookPath(filepath.Base(execPath)); err == nil {
		if absCandidate, err := filepath.Abs(candidate); err == nil {
			if candInfo, err := os.Stat(absCandidate); err == nil && os.SameFile(execInfo, candInfo) { //nolint:gosec
				return absCandidate, nil
			}
		}
	}
	return execPath, nil
}

func serveServiceAgent() (launchd.Agent, error) {
	executable, err := os.Executable()
	if err != nil {
		return launchd.Agent{}, fmt.Errorf("ccx serve install: resolve executable: %w", err)
	}
	program, err := resolveServeProgram(executable, exec.LookPath)
	if err != nil {
		return launchd.Agent{}, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return launchd.Agent{}, fmt.Errorf("ccx serve install: resolve home directory: %w", err)
	}
	return toolserver.ServiceAgent(
		program,
		toolserver.DefaultSocketPath(home),
		toolserver.DefaultLogPath(),
	)
}

func installServeService(ctx context.Context) error {
	agent, err := serveServiceAgent()
	if err != nil {
		return err
	}
	return toolserver.InstallService(ctx, agent)
}

func uninstallServeService(ctx context.Context) error {
	return toolserver.UninstallService(ctx)
}
