package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-context/internal/toolserver"
	"github.com/yasyf/cc-context/internal/version"
)

func defaultToolsDir() (string, error) {
	if dir := os.Getenv(toolserver.ToolsDirEnv); dir != "" {
		return filepath.Clean(dir), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".local", "state", "agent-core", "tools"), nil
}

func newServeCmd() *cobra.Command {
	var socketPath, toolsDir string
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the long-lived ccx tool protocol daemon over a Unix socket",
		Long: "Serve the ccx tool surface over a local Unix domain socket using\n" +
			"Agent Core Protocol v1 (hello, health.ping, tools.list, tools.call,\n" +
			"tools.progress, tools.cancel, tools.changed). One daemon serves all\n" +
			"sessions and repositories on the machine, resolving each call against\n" +
			"context.cwd.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			writePointer := socketPath != "" && cmd.Flags().Changed("tools-dir")
			if socketPath == "" && toolsDir == "" {
				var err error
				toolsDir, err = defaultToolsDir()
				if err != nil {
					return err
				}
			}
			return toolserver.ServeUDS(cmd.Context(), toolserver.ListenOptions{
				Name:         "ccx",
				Version:      version.String(),
				SocketPath:   socketPath,
				ToolsDir:     toolsDir,
				WritePointer: writePointer,
			})
		},
	}
	cmd.Flags().StringVar(&socketPath, "socket", "", "Unix domain socket path (default: <tools-dir>/ccx.sock)")
	cmd.Flags().StringVar(&toolsDir, "tools-dir", "", "agent-core tools discovery directory (default: $AGENT_CORE_TOOLS_DIR or ~/.local/state/agent-core/tools)")
	cmd.AddCommand(
		&cobra.Command{
			Use:   "install",
			Short: "Install or reconcile the launchd agent that runs ccx serve",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				if err := installServeService(cmd.Context()); err != nil {
					return err
				}
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "installed: the launchd agent for ccx serve")
				return err
			},
		},
		&cobra.Command{
			Use:   "uninstall",
			Short: "Uninstall the launchd agent that runs ccx serve",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				if err := uninstallServeService(cmd.Context()); err != nil {
					return err
				}
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "uninstalled: the launchd agent for ccx serve")
				return err
			},
		},
	)
	return cmd
}
