package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-context/internal/prview"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/vcs"
)

type vcsPRViewOpts struct {
	repo     string
	body     bool
	comments bool
	budget   int
}

func newVcsPRViewCmd() *cobra.Command {
	var o vcsPRViewOpts
	cmd := &cobra.Command{
		Use:   "view [<number> | <owner/name#number>...]",
		Short: "Read open or named pull requests in one token-bounded call",
		Long: `Read a repository's open pull requests (up to 30, most recently updated first)
or a named set in any state, in input order, all inside one token budget.

Each pull request reports its title, state (draft, ready, merged, closed),
mergeability, rolled-up CI with failing job IDs for ccx vcs job-log, review
decision, diff size, head SHA and branches, age, and touched files. Pass --body
for descriptions and --comments for issue comments, review summaries, and
review-thread comments merged newest first.

The repository is the one owner/name#number or --repo names, else the current
checkout's. Every pull request's title and status line always print; files
(one per line), body, and comments share the remaining budget fairly across
pull requests, cutting any section over its share with an omission footer and
ending with one closing line naming the narrower ccx vcs pr view call.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runVcsPRView(cmd, args, o)
		},
	}
	cmd.Flags().StringVarP(&o.repo, "repo", "R", "", "the owner/name repository (default: the current checkout's)")
	cmd.Flags().BoolVar(&o.body, "body", false, "include each pull request's description")
	cmd.Flags().BoolVar(&o.comments, "comments", false, "include issue comments, review summaries, and review-thread comments newest first")
	cmd.Flags().IntVar(&o.budget, "budget", prview.DefaultBudget, "token budget for the output")
	return cmd
}

func runVcsPRView(cmd *cobra.Command, args []string, o vcsPRViewOpts) error {
	ctx := cmd.Context()
	repo, numbers, err := prRefs(args, o.repo)
	if err != nil {
		return fmt.Errorf("pr view: %w", err)
	}
	if repo == "" {
		looked, err := vcs.LookupRepo(ctx, render.Dir(workingDir(ctx)), false)
		if err != nil {
			return fmt.Errorf("pr view: name the repository with --repo: %w", err)
		}
		repo = looked.NameWithOwner
	}
	out, err := prview.View(ctx, prview.Options{
		Repo:     repo,
		Numbers:  numbers,
		Body:     o.body,
		Comments: o.comments,
		Budget:   o.budget,
		Client:   reviewsAPI(),
	})
	if err != nil {
		return err
	}
	cmd.Print(out)
	return nil
}
