// Package prview reads and renders GitHub pull requests within a token budget.
package prview

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/yasyf/cc-context/internal/ghapi"
	"github.com/yasyf/cc-context/internal/prstate"
)

// DefaultBudget is the default token budget for a pull request view.
const DefaultBudget = 4000

// MaxOpenPRs is the maximum number of open pull requests read when no numbers
// are named.
const MaxOpenPRs = 30

const (
	namedPageSize        = 30
	mergeabilityPageSize = 100
	unknownMergeability  = "UNKNOWN"
)

const prCoreFields = `  number title state isDraft mergeable mergeStateStatus reviewDecision additions deletions changedFiles
  baseRefName headRefName headRefOid createdAt updatedAt
  commits(last: 1) { nodes { commit { statusCheckRollup { state contexts(last: 100) { totalCount nodes { __typename
    ... on CheckRun { name conclusion status startedAt databaseId checkSuite { databaseId workflowRun { workflow { databaseId } } } }
    ... on StatusContext { context state targetUrl } } } } } } }
  files(first: 100) { totalCount nodes { path additions deletions } }
`

const prCommentFields = `  comments(last: 20) { totalCount nodes { databaseId author { login } createdAt body } }
  reviews(last: 20) { totalCount nodes { databaseId author { login } state submittedAt body } }
  reviewThreads(last: 30) { totalCount nodes { isResolved isOutdated path line comments(last: 5) { totalCount nodes { databaseId author { login } createdAt body } } } }
`

var (
	nowFunc    = time.Now
	retryDelay = 1500 * time.Millisecond
)

// Options configures one pull request view call.
type Options struct {
	Repo     string
	Numbers  []int
	Body     bool
	Comments bool
	Budget   int
	Client   *ghapi.Client
}

type connection[T any] struct {
	TotalCount int `json:"totalCount"`
	Nodes      []T `json:"nodes"`
}

type prAuthor struct {
	Login string `json:"login"`
}

type prFile struct {
	Path      string `json:"path"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

type prComment struct {
	DatabaseID int64     `json:"databaseId"`
	Author     *prAuthor `json:"author"`
	CreatedAt  time.Time `json:"createdAt"`
	Body       string    `json:"body"`
}

type prReview struct {
	DatabaseID  int64     `json:"databaseId"`
	Author      *prAuthor `json:"author"`
	State       string    `json:"state"`
	SubmittedAt time.Time `json:"submittedAt"`
	Body        string    `json:"body"`
}

type prReviewThread struct {
	IsResolved bool                  `json:"isResolved"`
	IsOutdated bool                  `json:"isOutdated"`
	Path       string                `json:"path"`
	Line       *int                  `json:"line"`
	Comments   connection[prComment] `json:"comments"`
}

type prCommit struct {
	Commit struct {
		StatusCheckRollup *prstate.Rollup `json:"statusCheckRollup"`
	} `json:"commit"`
}

type prNode struct {
	Number           int                        `json:"number"`
	Title            string                     `json:"title"`
	State            string                     `json:"state"`
	IsDraft          bool                       `json:"isDraft"`
	Mergeable        string                     `json:"mergeable"`
	MergeStateStatus string                     `json:"mergeStateStatus"`
	ReviewDecision   string                     `json:"reviewDecision"`
	Additions        int                        `json:"additions"`
	Deletions        int                        `json:"deletions"`
	ChangedFiles     int                        `json:"changedFiles"`
	BaseRefName      string                     `json:"baseRefName"`
	HeadRefName      string                     `json:"headRefName"`
	HeadRefOid       string                     `json:"headRefOid"`
	CreatedAt        time.Time                  `json:"createdAt"`
	UpdatedAt        time.Time                  `json:"updatedAt"`
	Commits          connection[prCommit]       `json:"commits"`
	Files            connection[prFile]         `json:"files"`
	Body             string                     `json:"body"`
	Comments         connection[prComment]      `json:"comments"`
	Reviews          connection[prReview]       `json:"reviews"`
	ReviewThreads    connection[prReviewThread] `json:"reviewThreads"`
}

type mergeabilityNode struct {
	Mergeable        string `json:"mergeable"`
	MergeStateStatus string `json:"mergeStateStatus"`
}

// View reads the requested pull requests from GitHub and renders them within
// opts.Budget tokens.
func View(ctx context.Context, opts Options) (string, error) {
	owner, name, ok := strings.Cut(opts.Repo, "/")
	if !ok || owner == "" || name == "" {
		return "", fmt.Errorf("repo %q must be owner/name", opts.Repo)
	}
	client := opts.Client.ForRepo(opts.Repo)
	openList := len(opts.Numbers) == 0

	var (
		prs       []prNode
		totalOpen int
		err       error
	)
	if openList {
		prs, totalOpen, err = fetchOpen(ctx, client, owner, name, opts.Body, opts.Comments)
	} else {
		prs, err = fetchNamed(ctx, client, owner, name, opts.Numbers, opts.Body, opts.Comments)
	}
	if err != nil {
		return "", fmt.Errorf("read pull requests for %s: %w", opts.Repo, err)
	}
	if openList && len(prs) == 0 {
		return fmt.Sprintf("no open pull requests in %s\n", opts.Repo), nil
	}
	if err := retryUnknownMergeability(ctx, client, opts.Repo, owner, name, prs); err != nil {
		return "", err
	}
	return formatPRs(opts.Repo, prs, totalOpen, openList, opts.Body, opts.Comments, opts.Budget, nowFunc()), nil
}

func prFragment(body, comments bool) string {
	out := "fragment pr on PullRequest {\n" + prCoreFields
	if body {
		out += "  body\n"
	}
	if comments {
		out += prCommentFields
	}
	return out + "}"
}

func fetchOpen(ctx context.Context, client *ghapi.Client, owner, name string, body, comments bool) ([]prNode, int, error) {
	query := fmt.Sprintf(
		"query($owner: String!, $repo: String!) {\n  repository(owner: $owner, name: $repo) {\n    open: pullRequests(states: OPEN, first: %d, orderBy: {field: UPDATED_AT, direction: DESC}) { totalCount nodes { ...pr } }\n  }\n}\n%s",
		MaxOpenPRs, prFragment(body, comments),
	)
	resp, err := ghapi.GraphQL[struct {
		Repository struct {
			Open connection[prNode] `json:"open"`
		} `json:"repository"`
	}](ctx, client, query, map[string]any{"owner": owner, "repo": name})
	if err != nil {
		return nil, 0, err
	}
	return resp.Repository.Open.Nodes, resp.Repository.Open.TotalCount, nil
}

func fetchNamed(ctx context.Context, client *ghapi.Client, owner, name string, numbers []int, body, comments bool) ([]prNode, error) {
	frag := prFragment(body, comments)
	nodes := make([]prNode, 0, len(numbers))
	for page := range slices.Chunk(numbers, namedPageSize) {
		var decls, fields strings.Builder
		vars := map[string]any{"owner": owner, "repo": name}
		decls.WriteString("$owner: String!, $repo: String!")
		for i, n := range page {
			alias := fmt.Sprintf("p%d", i)
			_, _ = fmt.Fprintf(&decls, ", $%s: Int!", alias)
			_, _ = fmt.Fprintf(&fields, "    %s: pullRequest(number: $%s) { ...pr }\n", alias, alias)
			vars[alias] = n
		}
		query := fmt.Sprintf("query(%s) {\n  repository(owner: $owner, name: $repo) {\n%s  }\n}\n%s", decls.String(), fields.String(), frag)
		resp, err := ghapi.GraphQL[struct {
			Repository map[string]prNode `json:"repository"`
		}](ctx, client, query, vars)
		if err != nil {
			return nil, err
		}
		for i := range page {
			nodes = append(nodes, resp.Repository[fmt.Sprintf("p%d", i)])
		}
	}
	return nodes, nil
}

func retryUnknownMergeability(ctx context.Context, client *ghapi.Client, repo, owner, name string, prs []prNode) error {
	var unknown []int
	for _, pr := range prs {
		if pr.State == "OPEN" && pr.Mergeable == unknownMergeability && !slices.Contains(unknown, pr.Number) {
			unknown = append(unknown, pr.Number)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	if err := sleepCtx(ctx, retryDelay); err != nil {
		return err
	}
	read := make(map[int]mergeabilityNode, len(unknown))
	for page := range slices.Chunk(unknown, mergeabilityPageSize) {
		var fields strings.Builder
		for _, n := range page {
			_, _ = fmt.Fprintf(&fields, "p%d: pullRequest(number: %d) { mergeable mergeStateStatus } ", n, n)
		}
		query := fmt.Sprintf("query($owner: String!, $repo: String!) { repository(owner: $owner, name: $repo) { %s} }", fields.String())
		resp, err := ghapi.GraphQL[struct {
			Repository map[string]mergeabilityNode `json:"repository"`
		}](ctx, client, query, map[string]any{"owner": owner, "repo": name})
		if err != nil {
			return fmt.Errorf("re-read mergeability for %s: %w", repo, err)
		}
		for _, n := range page {
			read[n] = resp.Repository[fmt.Sprintf("p%d", n)]
		}
	}
	for i := range prs {
		if prs[i].State == "OPEN" && prs[i].Mergeable == unknownMergeability {
			prs[i].Mergeable = read[prs[i].Number].Mergeable
			prs[i].MergeStateStatus = read[prs[i].Number].MergeStateStatus
		}
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
