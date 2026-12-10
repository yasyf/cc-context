package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-context/internal/sessiondocs"
)

func newSessionCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "session",
		Short: "Inspect Claude session state recorded by captain-hook",
		Args:  cobra.NoArgs,
		RunE:  groupHelp,
	}
	cmd.AddCommand(
		newSessionDocsCmd(),
	)
	return cmd
}

func newSessionDocsCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "docs [session-id]",
		Short: "List markdown documents created by a Claude session",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			session := ""
			if len(args) == 1 {
				session = args[0]
			}
			docs, err := sessiondocs.Load(cmd.Context(), session)
			if err != nil {
				return err
			}
			if asJSON {
				out, err := sessiondocs.FormatJSON(docs)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), out)
				return err
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), sessiondocs.FormatLines(docs))
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	return cmd
}
