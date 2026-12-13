package prview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yasyf/cc-context/internal/ghapi"
)

var fixedNow = time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)

type graphqlReq struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

type stubGitHub struct {
	mu      sync.Mutex
	queries []graphqlReq
	replies []string
	client  *ghapi.Client
}

func newStubGitHub(t *testing.T, replies ...string) *stubGitHub {
	t.Helper()
	stub := &stubGitHub{replies: replies}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphqlReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode graphql request: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		stub.mu.Lock()
		idx := len(stub.queries)
		stub.queries = append(stub.queries, req)
		var reply string
		if idx < len(stub.replies) {
			reply = stub.replies[idx]
		}
		stub.mu.Unlock()
		if reply == "" {
			t.Errorf("unexpected graphql request #%d: %s", idx, req.Query)
			http.Error(w, "unexpected request", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(srv.Close)
	stub.client = ghapi.NewWithToken(srv.URL, "test-token").Unfloored().Unwaiting()
	return stub
}

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(raw)
}

func noSleep(t *testing.T, recorded *[]time.Duration) func(context.Context, time.Duration) error {
	t.Helper()
	return func(_ context.Context, d time.Duration) error {
		if recorded != nil {
			*recorded = append(*recorded, d)
		}
		return nil
	}
}

func TestViewOpenList(t *testing.T) {
	t.Parallel()
	gh := newStubGitHub(t, loadFixture(t, "open.json"))
	var sleeps []time.Duration

	got, err := View(t.Context(), Options{
		Repo:   "yasyf/cc-unichat",
		Client: gh.client,
		Now:    func() time.Time { return fixedNow },
		Sleep:  noSleep(t, &sleeps),
	})
	if err != nil {
		t.Fatalf("View: %v", err)
	}

	want := strings.Join([]string{
		"yasyf/cc-unichat#190  daemon: resume followers after empty reconnect",
		"  ready · conflicting (dirty) · ci red: test (3.13) job 150123052436, test (3.14) job 150123052702 · no review · +410 -72 in 2 files · head 6f945f47c on yasyf/some-branch → main · opened 2d ago · updated 3h ago",
		"  files: src/a.py +10 -2, src/b.py +400 -70",
		"",
		"yasyf/cc-unichat#189  reduce: forward-only writing advice",
		"  draft · mergeable (clean) · ci pending: 2 running · review required · +12 -4 in 1 file · head 9d0064821 on yasyf/advice → main · opened 1d ago · updated 20m ago",
		"  files: src/reduce.py +12 -4",
		"",
		"read a failing job's log with: ccx vcs job-log <job-id> -R yasyf/cc-unichat",
		"… +30 more open pull requests not shown — read any by number with: ccx vcs pr view yasyf/cc-unichat#<number>",
		"",
	}, "\n")
	if got != want {
		t.Errorf("View(open) =\n%s\nwant:\n%s", got, want)
	}
	if len(gh.queries) != 1 {
		t.Fatalf("graphql requests = %d, want 1", len(gh.queries))
	}
	if len(sleeps) != 0 {
		t.Errorf("sleeps = %v, want none", sleeps)
	}
	q := gh.queries[0].Query
	for _, unwanted := range []string{"\n  body\n", "reviewThreads", "comments(last:"} {
		if strings.Contains(q, unwanted) {
			t.Errorf("default query should omit %q:\n%s", unwanted, q)
		}
	}
}

func TestViewEmptyOpenList(t *testing.T) {
	t.Parallel()
	gh := newStubGitHub(t, `{"data":{"repository":{"open":{"totalCount":0,"nodes":[]}}}}`)
	got, err := View(t.Context(), Options{
		Repo:   "yasyf/cc-unichat",
		Client: gh.client,
		Now:    func() time.Time { return fixedNow },
		Sleep:  noSleep(t, nil),
	})
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	if want := "no open pull requests in yasyf/cc-unichat\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestViewNamedBodyAndComments(t *testing.T) {
	t.Parallel()
	gh := newStubGitHub(t, loadFixture(t, "named.json"))
	var sleeps []time.Duration

	got, err := View(t.Context(), Options{
		Repo:     "yasyf/cc-unichat",
		Numbers:  []int{175, 166},
		Body:     true,
		Comments: true,
		Client:   gh.client,
		Now:      func() time.Time { return fixedNow },
		Sleep:    noSleep(t, &sleeps),
	})
	if err != nil {
		t.Fatalf("View: %v", err)
	}

	want := strings.Join([]string{
		"yasyf/cc-unichat#175  fix: close race",
		"  merged · ci green · approved · +5 -3 in 1 file · head daf60673e on yasyf/fix → main · opened 3d ago · updated 1h ago",
		"  files: pkg/a.go +5 -3",
		"  body:",
		"    Fix the race.",
		"    Second line.",
		"  comments (5):",
		"    1h ago · alice · comment · id 7001",
		"      Looks good after rebase.",
		"    2h ago · bob · review (approved) · review 6001",
		"    3h ago · bot · review (commented) · review 6002",
		"      One small nit.",
		"    4h ago · carol · thread pkg/a.go:42 · resolved · id 4001",
		"      Rename this helper.",
		"    5h ago · ghost · thread pkg/old.go · outdated · id 4002",
		"      Old path note.",
		"",
		"yasyf/cc-unichat#166  old experiment",
		"  closed · ci none · changes requested · +0 -0 in 0 files · head abcdef123 on yasyf/closed → main · opened moments ago · updated moments ago",
		"  body: (empty)",
		"  comments: none",
		"",
	}, "\n")
	if got != want {
		t.Errorf("View(named) =\n%s\nwant:\n%s", got, want)
	}
	if len(gh.queries) != 1 {
		t.Fatalf("graphql requests = %d, want 1", len(gh.queries))
	}
	if len(sleeps) != 0 {
		t.Errorf("closed/merged UNKNOWN mergeability should not sleep, got %v", sleeps)
	}
	q := gh.queries[0].Query
	for _, wantSel := range []string{"\n  body\n", "comments(last: 20)", "reviews(last: 20)", "reviewThreads(last: 30)"} {
		if !strings.Contains(q, wantSel) {
			t.Errorf("query missing %q:\n%s", wantSel, q)
		}
	}
}

func TestViewMissingNumber(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		numbers []int
		reply   string
		wantErr string
	}{
		{
			name:    "graphql NOT_FOUND error",
			numbers: []int{175, 9999},
			reply:   `{"data":{"repository":{"p0":null,"p1":null}},"errors":[{"type":"NOT_FOUND","path":["repository","p1"],"message":"Could not resolve to a PullRequest with the number of 9999."}]}`,
			wantErr: "pull request yasyf/cc-unichat#9999: not found",
		},
		{
			name:    "null alias without graphql errors",
			numbers: []int{9999},
			reply:   `{"data":{"repository":{"p0":null}}}`,
			wantErr: "pull request yasyf/cc-unichat#9999: not found",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gh := newStubGitHub(t, tt.reply)
			_, err := View(t.Context(), Options{
				Repo:    "yasyf/cc-unichat",
				Numbers: tt.numbers,
				Client:  gh.client,
				Now:     func() time.Time { return fixedNow },
				Sleep:   noSleep(t, nil),
			})
			if err == nil {
				t.Fatal("View succeeded, want missing PR error")
			}
			if !errors.Is(err, ghapi.ErrNotFound) {
				t.Errorf("err = %v, want errors.Is(ghapi.ErrNotFound)", err)
			}
			if err.Error() != tt.wantErr {
				t.Errorf("err = %q, want %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestViewRetriesUnknownMergeabilityOnce(t *testing.T) {
	t.Parallel()
	initial := `{"data":{"repository":{"open":{"totalCount":2,"nodes":[` +
		`{"number":10,"title":"first","state":"OPEN","isDraft":false,"mergeable":"UNKNOWN","mergeStateStatus":"UNKNOWN","additions":1,"deletions":0,"changedFiles":1,"baseRefName":"main","headRefName":"b1","headRefOid":"1111111111","createdAt":"2026-12-13T14:00:00Z","updatedAt":"2026-12-13T14:00:00Z","commits":{"nodes":[]},"files":{"totalCount":0,"nodes":[]}},` +
		`{"number":11,"title":"second","state":"OPEN","isDraft":false,"mergeable":"UNKNOWN","mergeStateStatus":"UNKNOWN","additions":1,"deletions":0,"changedFiles":1,"baseRefName":"main","headRefName":"b2","headRefOid":"2222222222","createdAt":"2026-12-13T14:00:00Z","updatedAt":"2026-12-13T14:00:00Z","commits":{"nodes":[]},"files":{"totalCount":0,"nodes":[]}}` +
		`]}}}}`
	retry := `{"data":{"repository":{"p10":{"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN"},"p11":{"mergeable":"UNKNOWN","mergeStateStatus":"UNKNOWN"}}}}`

	gh := newStubGitHub(t, initial, retry)
	var sleeps []time.Duration
	got, err := View(t.Context(), Options{
		Repo:   "yasyf/cc-unichat",
		Client: gh.client,
		Now:    func() time.Time { return fixedNow },
		Sleep:  noSleep(t, &sleeps),
	})
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	if len(gh.queries) != 2 {
		t.Fatalf("graphql requests = %d, want 2 (initial + one re-ask)", len(gh.queries))
	}
	if want := []time.Duration{defaultRetryDelay}; !slices.Equal(sleeps, want) {
		t.Errorf("sleeps = %v, want %v", sleeps, want)
	}
	if !strings.Contains(got, "yasyf/cc-unichat#10  first\n  ready · mergeable (clean) · ") {
		t.Errorf("PR #10 should resolve to mergeable (clean):\n%s", got)
	}
	if !strings.Contains(got, "yasyf/cc-unichat#11  second\n  ready · mergeable unknown · ") {
		t.Errorf("PR #11 still uncomputed should print mergeable unknown:\n%s", got)
	}
}

func TestViewBudgetInvariants(t *testing.T) {
	t.Parallel()

	makePR := func(num int, body string, comments int) prNode {
		pr := prNode{
			Number:           num,
			Title:            fmt.Sprintf("pr title %d", num),
			State:            "OPEN",
			Mergeable:        "MERGEABLE",
			MergeStateStatus: "CLEAN",
			ReviewDecision:   "APPROVED",
			Additions:        10,
			Deletions:        2,
			ChangedFiles:     3,
			BaseRefName:      "main",
			HeadRefName:      fmt.Sprintf("branch-%d", num),
			HeadRefOid:       fmt.Sprintf("%09d0000", num),
			CreatedAt:        fixedNow.Add(-2 * time.Hour),
			UpdatedAt:        fixedNow.Add(-1 * time.Hour),
			Body:             body,
		}
		pr.Files.TotalCount = 3
		pr.Files.Nodes = []prFile{
			{Path: fmt.Sprintf("pkg/pr%d/alpha.go", num), Additions: 4, Deletions: 1},
			{Path: fmt.Sprintf("pkg/pr%d/beta.go", num), Additions: 3, Deletions: 1},
			{Path: fmt.Sprintf("pkg/pr%d/gamma.go", num), Additions: 3, Deletions: 0},
		}
		pr.Comments.TotalCount = comments
		pr.Comments.Nodes = make([]prComment, 0, comments)
		for i := range comments {
			pr.Comments.Nodes = append(pr.Comments.Nodes, prComment{
				DatabaseID: int64(num*1000 + i),
				Author:     &prAuthor{Login: "reviewer"},
				CreatedAt:  fixedNow.Add(-time.Duration(i+1) * time.Minute),
				Body:       fmt.Sprintf("comment-%d-item-%d %s", num, i, strings.Repeat("detail ", 30)),
			})
		}
		return pr
	}

	t.Run("every title and status line survives a tiny budget and every cut names its call", func(t *testing.T) {
		t.Parallel()
		prs := []prNode{
			makePR(1, strings.Repeat("line of description\n", 40), 4),
			makePR(2, strings.Repeat("another description\n", 40), 4),
			makePR(3, strings.Repeat("third description\n", 40), 4),
		}
		out := formatPRs("yasyf/cc-unichat", prs, 3, true, true, true, 40, fixedNow)
		for _, n := range []int{1, 2, 3} {
			wantHeader := fmt.Sprintf("yasyf/cc-unichat#%d  pr title %d\n  ready · mergeable (clean) · ci none · approved · +10 -2 in 3 files · head %09d on branch-%d → main · opened 2h ago · updated 1h ago\n", n, n, n, n)
			if !strings.Contains(out, wantHeader) {
				t.Errorf("missing uncut header/status for #%d:\n%s", n, out)
			}
			for _, flag := range []string{"--budget", "--body --budget", "--comments --budget"} {
				wantCall := fmt.Sprintf("ccx vcs pr view yasyf/cc-unichat#%d %s", n, flag)
				if !strings.Contains(out, wantCall) {
					t.Errorf("missing explicit cut call %q:\n%s", wantCall, out)
				}
			}
		}
	})

	t.Run("a long body on the first PR never starves the last PR", func(t *testing.T) {
		t.Parallel()
		huge := strings.Repeat("first-pr-long-line-of-text-for-budget-pressure\n", 120)
		filler := strings.Repeat("filler line of text\n", 100)
		prs := []prNode{
			makePR(1, huge, 0),
			makePR(2, "marker-pr-2\n"+filler, 0),
			makePR(3, "marker-pr-3\n"+filler, 0),
			makePR(4, "marker-pr-4\n"+filler, 0),
		}
		out := formatPRs("yasyf/cc-unichat", prs, 4, true, true, false, 550, fixedNow)
		if !strings.Contains(out, "ccx vcs pr view yasyf/cc-unichat#1 --body --budget") {
			t.Errorf("expected PR #1 body to be cut with explicit call:\n%s", out)
		}
		for _, want := range []string{"marker-pr-2", "marker-pr-3", "marker-pr-4"} {
			if !strings.Contains(out, want) {
				t.Errorf("later PR lost its body %q due to PR #1:\n%s", want, out)
			}
		}
	})

	t.Run("comments keep newest first and name narrower call when cut", func(t *testing.T) {
		t.Parallel()
		prs := []prNode{makePR(171, "", 6)}
		out := formatPRs("yasyf/cc-unichat", prs, 1, false, false, true, 160, fixedNow)
		if !strings.Contains(out, "comment-171-item-0") {
			t.Errorf("newest comment should appear first:\n%s", out)
		}
		if strings.Contains(out, "comment-171-item-5") {
			t.Errorf("oldest comment should have been cut under tight budget:\n%s", out)
		}
		if !strings.Contains(out, "ccx vcs pr view yasyf/cc-unichat#171 --comments --budget") {
			t.Errorf("cut comments should name narrower call:\n%s", out)
		}
	})
}
