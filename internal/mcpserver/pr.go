package mcpserver

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yasyf/cc-context/internal/ghapi"
	"github.com/yasyf/cc-context/internal/prview"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/vcs"
	"github.com/yasyf/cc-context/internal/workspace"
)

// PRIn is the input for ccx_vcs_pr.
type PRIn struct {
	Repo     string `json:"repo,omitempty" jsonschema:"GitHub repository as owner/name; default the GitHub repository of the call's root"`
	PRs      []int  `json:"prs,omitempty" jsonschema:"pull request numbers to read (any state, in order); omit for the repository's open pull requests"`
	Body     bool   `json:"body,omitempty" jsonschema:"include each pull request's description"`
	Comments bool   `json:"comments,omitempty" jsonschema:"include issue comments, review summaries, and review-thread comments newest first"`
	Budget   int    `json:"budget,omitempty" jsonschema:"token budget for the output; 0 or omitted = default 4000"`
}

func prViewHandler() func(context.Context, *mcp.CallToolRequest, PRIn) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, in PRIn) (*mcp.CallToolResult, any, error) {
		ctx = pinCall(ctx)
		for _, n := range in.PRs {
			if n <= 0 {
				return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, invalidArgs(fmt.Errorf("pull request number %d must be positive", n)))
			}
		}
		repo := strings.TrimSpace(in.Repo)
		if repo == "" {
			root, err := workspace.RootFrom(ctx)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: name repo as owner/name: %w", req.Params.Name, err)
			}
			looked, err := vcs.LookupRepo(ctx, render.Dir(root), false)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: name repo as owner/name: %w", req.Params.Name, err)
			}
			repo = looked.NameWithOwner
		}
		out, err := prview.View(ctx, prview.Options{
			Repo:     repo,
			Numbers:  in.PRs,
			Body:     in.Body,
			Comments: in.Comments,
			Budget:   cmp.Or(in.Budget, prview.DefaultBudget),
			Client:   ghapi.Default(),
		})
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", req.Params.Name, err)
		}
		return textResult(out), nil, nil
	}
}
