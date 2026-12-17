//go:build darwin

package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/yasyf/daemonkit/launchd"

	"github.com/yasyf/cc-context/internal/toolserver"
)

func serveServiceAgent() (launchd.Agent, error) {
	executable, err := os.Executable()
	if err != nil {
		return launchd.Agent{}, fmt.Errorf("ccx serve install: resolve executable: %w", err)
	}
	program, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return launchd.Agent{}, fmt.Errorf("ccx serve install: resolve executable links: %w", err)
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
