package prview

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yasyf/cc-context/internal/ghapi"
)

var fixedNow = time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)

type stubGitHub struct {
	mu      sync.Mutex
	queries []string
	replies []string
	client  *ghapi.Client
}

func newStubGitHub(t *testing.T, replies ...string) *stubGitHub {
	t.Helper()
	stub := &stubGitHub{replies: replies}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode graphql request: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		stub.mu.Lock()
		idx := len(stub.queries)
		stub.queries = append(stub.queries, req.Query)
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

func pinViewTest(t *testing.T) {
	t.Helper()
	prevNow, prevDelay := nowFunc, retryDelay
	nowFunc = func() time.Time { return fixedNow }
	retryDelay = 0
	t.Cleanup(func() { nowFunc, retryDelay = prevNow, prevDelay })
}

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(raw)
}

func TestViewOpenList(t *testing.T) {
	pinViewTest(t)
	gh := newStubGitHub(t, loadFixture(t, "open.json"))

	got, err := View(t.Context(), Options{
		Repo:   "yasyf/cc-unichat",
		Budget: DefaultBudget,
		Client: gh.client,
	})
	if err != nil {
		t.Fatalf("View: %v", err)
	}

	want := strings.Join([]string{
		"yasyf/cc-unichat#190  daemon: resume followers after empty reconnect",
		"  ready · conflicting (dirty) · ci red: test (3.13) job 150123052436, test (3.14) job 150123052702 · no review · +410 -72 in 2 files · head 6f945f47c on yasyf/some-branch → main · opened 2d ago · updated 3h ago",
		"  files (2):",
		"    src/a.py +10 -2",
		"    src/b.py +400 -70",
		"",
		"yasyf/cc-unichat#189  reduce: forward-only writing advice",
		"  draft · mergeable (clean) · ci pending: 2 running · review required · +12 -4 in 1 file · head 9d0064821 on yasyf/advice → main · opened 1d ago · updated 20m ago",
		"  files (1):",
		"    src/reduce.py +12 -4",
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
	for _, unwanted := range []string{"\n  body\n", "reviewThreads", "comments(last:"} {
		if strings.Contains(gh.queries[0], unwanted) {
			t.Errorf("default query should omit %q:\n%s", unwanted, gh.queries[0])
		}
	}
}

func TestViewNamedBodyAndComments(t *testing.T) {
	pinViewTest(t)
	gh := newStubGitHub(t, loadFixture(t, "named.json"))

	got, err := View(t.Context(), Options{
		Repo:     "yasyf/cc-unichat",
		Numbers:  []int{175, 166},
		Body:     true,
		Comments: true,
		Budget:   DefaultBudget,
		Client:   gh.client,
	})
	if err != nil {
		t.Fatalf("View: %v", err)
	}

	want := strings.Join([]string{
		"yasyf/cc-unichat#175  fix: close race",
		"  merged · ci green · approved · +5 -3 in 1 file · head daf60673e on yasyf/fix → main · opened 3d ago · updated 1h ago",
		"  files (1):",
		"    pkg/a.go +5 -3",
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
}

func TestViewMissingNumber(t *testing.T) {
	pinViewTest(t)
	gh := newStubGitHub(t, `{"data":{"repository":{"p0":null,"p1":null}},"errors":[{"type":"NOT_FOUND","path":["repository","p1"],"message":"Could not resolve to a PullRequest with the number of 9999."}]}`)
	_, err := View(t.Context(), Options{
		Repo:    "yasyf/cc-unichat",
		Numbers: []int{175, 9999},
		Budget:  DefaultBudget,
		Client:  gh.client,
	})
	if !errors.Is(err, ghapi.ErrNotFound) || !strings.Contains(err.Error(), "9999") {
		t.Fatalf("err = %v, want ErrNotFound naming 9999", err)
	}
}

func TestViewRetriesUnknownMergeabilityOnce(t *testing.T) {
	pinViewTest(t)
	initial := `{"data":{"repository":{"open":{"totalCount":2,"nodes":[` +
		`{"number":10,"title":"first","state":"OPEN","mergeable":"UNKNOWN","mergeStateStatus":"UNKNOWN","additions":1,"changedFiles":1,"baseRefName":"main","headRefName":"b1","headRefOid":"1111111111","createdAt":"2026-12-13T14:00:00Z","updatedAt":"2026-12-13T14:00:00Z"},` +
		`{"number":11,"title":"second","state":"OPEN","mergeable":"UNKNOWN","mergeStateStatus":"UNKNOWN","additions":1,"changedFiles":1,"baseRefName":"main","headRefName":"b2","headRefOid":"2222222222","createdAt":"2026-12-13T14:00:00Z","updatedAt":"2026-12-13T14:00:00Z"}` +
		`]}}}}`
	retry := `{"data":{"repository":{"p10":{"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN"},"p11":{"mergeable":"UNKNOWN","mergeStateStatus":"UNKNOWN"}}}}`

	gh := newStubGitHub(t, initial, retry)
	got, err := View(t.Context(), Options{
		Repo:   "yasyf/cc-unichat",
		Budget: DefaultBudget,
		Client: gh.client,
	})
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	if len(gh.queries) != 2 {
		t.Fatalf("graphql requests = %d, want 2", len(gh.queries))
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
		pr.Files.Nodes = []prFile{
			{Path: fmt.Sprintf("pkg/pr%d/alpha.go", num), Additions: 4, Deletions: 1},
			{Path: fmt.Sprintf("pkg/pr%d/beta.go", num), Additions: 3, Deletions: 1},
			{Path: fmt.Sprintf("pkg/pr%d/gamma.go", num), Additions: 3, Deletions: 0},
		}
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

	t.Run("every header survives a tiny budget and cuts are named", func(t *testing.T) {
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
				t.Errorf("missing uncut header for #%d:\n%s", n, out)
			}
		}
		for _, want := range []string{
			"  … 3 files omitted\n",
			"  … body (40 lines) omitted\n",
			"  … 4 comments omitted\n",
			"\nnarrow the read with: ccx vcs pr view yasyf/cc-unichat#<number> [--body] [--comments] --budget <N>\n",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q:\n%s", want, out)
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
		for _, want := range []string{
			"omitted — re-run with a larger --budget\n",
			"marker-pr-2",
			"marker-pr-3",
			"marker-pr-4",
			"\nnarrow the read with: ccx vcs pr view yasyf/cc-unichat#<number> [--body] [--comments] --budget <N>\n",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q:\n%s", want, out)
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
			t.Errorf("oldest comment should have been cut:\n%s", out)
		}
		for _, want := range []string{
			"omitted — re-run with a larger --budget\n",
			"\nnarrow the read with: ccx vcs pr view yasyf/cc-unichat#171 [--body] [--comments] --budget <N>\n",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q:\n%s", want, out)
			}
		}
	})
}
