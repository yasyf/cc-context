// Package prview reads and renders GitHub pull requests within a token budget.
package prview

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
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
	defaultRetryDelay    = 1500 * time.Millisecond
	unknownMergeability  = "UNKNOWN"
)

// Options configures one pull request view call.
type Options struct {
	Repo       string
	Numbers    []int
	Body       bool
	Comments   bool
	Budget     int
	Client     *ghapi.Client
	Now        func() time.Time
	Sleep      func(context.Context, time.Duration) error
	RetryDelay time.Duration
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
	IsResolved bool   `json:"isResolved"`
	IsOutdated bool   `json:"isOutdated"`
	Path       string `json:"path"`
	Line       *int   `json:"line"`
	Comments   struct {
		TotalCount int         `json:"totalCount"`
		Nodes      []prComment `json:"nodes"`
	} `json:"comments"`
}

type prNode struct {
	Number           int       `json:"number"`
	Title            string    `json:"title"`
	State            string    `json:"state"`
	IsDraft          bool      `json:"isDraft"`
	Mergeable        string    `json:"mergeable"`
	MergeStateStatus string    `json:"mergeStateStatus"`
	ReviewDecision   string    `json:"reviewDecision"`
	Additions        int       `json:"additions"`
	Deletions        int       `json:"deletions"`
	ChangedFiles     int       `json:"changedFiles"`
	BaseRefName      string    `json:"baseRefName"`
	HeadRefName      string    `json:"headRefName"`
	HeadRefOid       string    `json:"headRefOid"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
	Commits          struct {
		Nodes []struct {
			Commit struct {
				StatusCheckRollup *prstate.Rollup `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
	Files struct {
		TotalCount int      `json:"totalCount"`
		Nodes      []prFile `json:"nodes"`
	} `json:"files"`
	Body     string `json:"body"`
	Comments struct {
		TotalCount int         `json:"totalCount"`
		Nodes      []prComment `json:"nodes"`
	} `json:"comments"`
	Reviews struct {
		TotalCount int        `json:"totalCount"`
		Nodes      []prReview `json:"nodes"`
	} `json:"reviews"`
	ReviewThreads struct {
		TotalCount int              `json:"totalCount"`
		Nodes      []prReviewThread `json:"nodes"`
	} `json:"reviewThreads"`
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
	baseClient := opts.Client
	if baseClient == nil {
		baseClient = ghapi.Default()
	}
	client := baseClient.ForRepo(opts.Repo)
	budget := opts.Budget
	if budget <= 0 {
		budget = DefaultBudget
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = sleepCtx
	}
	delay := opts.RetryDelay
	if delay <= 0 {
		delay = defaultRetryDelay
	}

	var (
		prs       []prNode
		totalOpen int
		err       error
	)
	openList := len(opts.Numbers) == 0
	if openList {
		prs, totalOpen, err = fetchOpen(ctx, client, opts.Repo, owner, name, opts.Body, opts.Comments)
		if err != nil {
			return "", err
		}
		if len(prs) == 0 {
			return fmt.Sprintf("no open pull requests in %s\n", opts.Repo), nil
		}
	} else {
		prs, err = fetchNamed(ctx, client, opts.Repo, owner, name, opts.Numbers, opts.Body, opts.Comments)
		if err != nil {
			return "", err
		}
	}

	if err := retryUnknownMergeability(ctx, client, opts.Repo, owner, name, prs, sleepFn, delay); err != nil {
		return "", err
	}

	return formatPRs(opts.Repo, prs, totalOpen, openList, opts.Body, opts.Comments, budget, nowFn()), nil
}

func prFragment(body, comments bool) string {
	var b strings.Builder
	b.WriteString("fragment pr on PullRequest {\n")
	b.WriteString("  number title state isDraft mergeable mergeStateStatus reviewDecision additions deletions changedFiles\n")
	b.WriteString("  baseRefName headRefName headRefOid createdAt updatedAt\n")
	b.WriteString("  commits(last: 1) { nodes { commit { statusCheckRollup { state contexts(last: 100) { totalCount nodes { __typename\n")
	b.WriteString("    ... on CheckRun { name conclusion status startedAt databaseId checkSuite { databaseId workflowRun { workflow { databaseId } } } }\n")
	b.WriteString("    ... on StatusContext { context state targetUrl } } } } } } }\n")
	b.WriteString("  files(first: 100) { totalCount nodes { path additions deletions } }\n")
	if body {
		b.WriteString("  body\n")
	}
	if comments {
		b.WriteString("  comments(last: 20) { totalCount nodes { databaseId author { login } createdAt body } }\n")
		b.WriteString("  reviews(last: 20) { totalCount nodes { databaseId author { login } state submittedAt body } }\n")
		b.WriteString("  reviewThreads(last: 30) { totalCount nodes { isResolved isOutdated path line comments(last: 5) { totalCount nodes { databaseId author { login } createdAt body } } } }\n")
	}
	b.WriteString("}")
	return b.String()
}

func fetchOpen(ctx context.Context, client *ghapi.Client, repo, owner, name string, body, comments bool) ([]prNode, int, error) {
	query := fmt.Sprintf(
		"query($owner: String!, $repo: String!) {\n  repository(owner: $owner, name: $repo) {\n    open: pullRequests(states: OPEN, first: %d, orderBy: {field: UPDATED_AT, direction: DESC}) { totalCount nodes { ...pr } }\n  }\n}\n%s",
		MaxOpenPRs, prFragment(body, comments),
	)
	resp, err := ghapi.GraphQL[struct {
		Repository *struct {
			Open struct {
				TotalCount int      `json:"totalCount"`
				Nodes      []prNode `json:"nodes"`
			} `json:"open"`
		} `json:"repository"`
	}](ctx, client, query, map[string]any{"owner": owner, "repo": name})
	if err != nil {
		return nil, 0, fmt.Errorf("read open pull requests for %s: %w", repo, err)
	}
	if resp.Repository == nil {
		return nil, 0, fmt.Errorf("repository %s: %w", repo, ghapi.ErrNotFound)
	}
	return resp.Repository.Open.Nodes, resp.Repository.Open.TotalCount, nil
}

func fetchNamed(ctx context.Context, client *ghapi.Client, repo, owner, name string, numbers []int, body, comments bool) ([]prNode, error) {
	frag := prFragment(body, comments)
	nodes := make([]prNode, 0, len(numbers))
	for page := range slices.Chunk(numbers, namedPageSize) {
		var (
			decls  strings.Builder
			fields strings.Builder
		)
		vars := make(map[string]any, len(page)+2)
		vars["owner"] = owner
		vars["repo"] = name
		decls.WriteString("$owner: String!, $repo: String!")
		for i, n := range page {
			alias := fmt.Sprintf("p%d", i)
			_, _ = fmt.Fprintf(&decls, ", $%s: Int!", alias)
			_, _ = fmt.Fprintf(&fields, "    %s: pullRequest(number: $%s) { ...pr }\n", alias, alias)
			vars[alias] = n
		}
		query := fmt.Sprintf("query(%s) {\n  repository(owner: $owner, name: $repo) {\n%s  }\n}\n%s", decls.String(), fields.String(), frag)
		resp, err := ghapi.GraphQL[struct {
			Repository map[string]*prNode `json:"repository"`
		}](ctx, client, query, vars)
		if err != nil {
			if missing := missingPRNumbers(err, page); len(missing) > 0 {
				return nil, missingPRError(repo, missing)
			}
			return nil, fmt.Errorf("read pull requests for %s: %w", repo, err)
		}
		if resp.Repository == nil {
			return nil, fmt.Errorf("repository %s: %w", repo, ghapi.ErrNotFound)
		}
		var missing []int
		for i, n := range page {
			node := resp.Repository[fmt.Sprintf("p%d", i)]
			if node == nil {
				missing = append(missing, n)
				continue
			}
			nodes = append(nodes, *node)
		}
		if len(missing) > 0 {
			return nil, missingPRError(repo, missing)
		}
	}
	return nodes, nil
}

func missingPRNumbers(err error, page []int) []int {
	var gql *ghapi.GraphQLError
	if !errors.As(err, &gql) || len(gql.Messages) == 0 {
		return nil
	}
	missing := make([]int, 0, len(gql.Messages))
	for _, m := range gql.Messages {
		if m.Type != "NOT_FOUND" || len(m.Path) != 2 || m.Path[0] != "repository" {
			return nil
		}
		alias, ok := m.Path[1].(string)
		if !ok || !strings.HasPrefix(alias, "p") {
			return nil
		}
		idx, convErr := strconv.Atoi(strings.TrimPrefix(alias, "p"))
		if convErr != nil || idx < 0 || idx >= len(page) {
			return nil
		}
		missing = append(missing, page[idx])
	}
	return missing
}

func missingPRError(repo string, missing []int) error {
	if len(missing) == 1 {
		return fmt.Errorf("pull request %s#%d: %w", repo, missing[0], ghapi.ErrNotFound)
	}
	refs := make([]string, len(missing))
	for i, n := range missing {
		refs[i] = fmt.Sprintf("%s#%d", repo, n)
	}
	return fmt.Errorf("pull requests %s: %w", strings.Join(refs, ", "), ghapi.ErrNotFound)
}

func retryUnknownMergeability(
	ctx context.Context,
	client *ghapi.Client,
	repo, owner, name string,
	prs []prNode,
	sleep func(context.Context, time.Duration) error,
	delay time.Duration,
) error {
	var unknown []int
	for _, pr := range prs {
		if pr.State == "OPEN" && pr.Mergeable == unknownMergeability && !slices.Contains(unknown, pr.Number) {
			unknown = append(unknown, pr.Number)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	if err := sleep(ctx, delay); err != nil {
		return err
	}
	read, err := fetchMergeability(ctx, client, owner, name, unknown)
	if err != nil {
		return fmt.Errorf("re-read mergeability for %s: %w", repo, err)
	}
	for i := range prs {
		if prs[i].State != "OPEN" || prs[i].Mergeable != unknownMergeability {
			continue
		}
		if m, ok := read[prs[i].Number]; ok {
			prs[i].Mergeable = m.Mergeable
			prs[i].MergeStateStatus = m.MergeStateStatus
		}
	}
	return nil
}

func fetchMergeability(ctx context.Context, client *ghapi.Client, owner, name string, numbers []int) (map[int]mergeabilityNode, error) {
	read := make(map[int]mergeabilityNode, len(numbers))
	for page := range slices.Chunk(numbers, mergeabilityPageSize) {
		var fields strings.Builder
		for _, n := range page {
			_, _ = fmt.Fprintf(&fields, "p%d: pullRequest(number: %d) { mergeable mergeStateStatus } ", n, n)
		}
		query := fmt.Sprintf("query($owner: String!, $repo: String!) { repository(owner: $owner, name: $repo) { %s} }", fields.String())
		resp, err := ghapi.GraphQL[struct {
			Repository map[string]*mergeabilityNode `json:"repository"`
		}](ctx, client, query, map[string]any{"owner": owner, "repo": name})
		if err != nil {
			return nil, err
		}
		for _, n := range page {
			if node := resp.Repository[fmt.Sprintf("p%d", n)]; node != nil {
				read[n] = *node
			}
		}
	}
	return read, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
