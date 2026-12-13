package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yasyf/cc-context/internal/ghapi"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/vcs"
	"github.com/yasyf/cc-context/internal/workspace"
)

func runPRViewCmd(ctx context.Context, t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newVcsPRCmd()
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(append([]string{"view"}, args...))
	err := cmd.ExecuteContext(ctx)
	return out.String(), err
}

func stubPRViewGitHub(t *testing.T, handle func(query string, vars map[string]any) string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(handle(req.Query, req.Variables)))
	}))
	t.Cleanup(srv.Close)
	prior := reviewsAPI
	reviewsAPI = func() *ghapi.Client { return ghapi.NewWithToken(srv.URL, "test-token").Unfloored().Unwaiting() }
	t.Cleanup(func() { reviewsAPI = prior })
}

func TestPRViewOpenAndNamed(t *testing.T) {
	var seenOwner, seenName string
	var seenQuery string
	stubPRViewGitHub(t, func(query string, vars map[string]any) string {
		seenQuery = query
		seenOwner, _ = vars["owner"].(string)
		seenName, _ = vars["name"].(string)
		if strings.Contains(query, "open: pullRequests") {
			return `{"data":{"repository":{"open":{"totalCount":1,"nodes":[` +
				`{"number":190,"title":"daemon: fix retry","state":"OPEN","isDraft":false,` +
				`"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY","reviewDecision":"",` +
				`"additions":20,"deletions":5,"changedFiles":1,` +
				`"headRefName":"yasyf/retry","baseRefName":"main","headRefOid":"6f945f47c1234",` +
				`"createdAt":"2026-12-11T10:00:00Z","updatedAt":"2026-12-13T09:00:00Z",` +
				`"files":{"totalCount":1,"nodes":[{"path":"cmd/daemon.go","additions":20,"deletions":5}]},` +
				`"commits":{"nodes":[{"commit":{"statusCheckRollup":{"state":"FAILURE","contexts":{"nodes":[` +
				`{"__typename":"CheckRun","databaseId":150123052436,"name":"test","status":"COMPLETED","conclusion":"FAILURE","startedAt":"2026-12-13T09:01:00Z"}` +
				`]}}}}]}}]}}}}`
		}
		return `{"data":{"repository":{` +
			`"p0":{"number":175,"title":"second requested","state":"OPEN","isDraft":true,` +
			`"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"APPROVED",` +
			`"additions":4,"deletions":1,"changedFiles":1,` +
			`"headRefName":"yasyf/175","baseRefName":"main","headRefOid":"abcdef1234567",` +
			`"createdAt":"2026-12-12T10:00:00Z","updatedAt":"2026-12-13T08:00:00Z",` +
			`"body":"PR 175 description",` +
			`"files":{"totalCount":1,"nodes":[{"path":"a.go","additions":4,"deletions":1}]},` +
			`"commits":{"nodes":[]},` +
			`"comments":{"totalCount":1,"nodes":[{"databaseId":901,"author":{"login":"alice"},"createdAt":"2026-12-13T10:00:00Z","body":"looks good"}]},` +
			`"reviews":{"totalCount":0,"nodes":[]},"reviewThreads":{"totalCount":0,"nodes":[]}},` +
			`"p1":{"number":166,"title":"first closed","state":"MERGED","isDraft":false,` +
			`"mergeable":"UNKNOWN","mergeStateStatus":"UNKNOWN","reviewDecision":"APPROVED",` +
			`"additions":2,"deletions":2,"changedFiles":1,` +
			`"headRefName":"yasyf/166","baseRefName":"main","headRefOid":"1111222233334",` +
			`"createdAt":"2026-12-10T10:00:00Z","updatedAt":"2026-12-11T10:00:00Z",` +
			`"body":"PR 166 description",` +
			`"files":{"totalCount":1,"nodes":[{"path":"b.go","additions":2,"deletions":2}]},` +
			`"commits":{"nodes":[]},` +
			`"comments":{"totalCount":0,"nodes":[]},"reviews":{"totalCount":0,"nodes":[]},"reviewThreads":{"totalCount":0,"nodes":[]}}` +
			`}}}`
	})

	t.Run("open list via -R", func(t *testing.T) {
		out, err := runPRViewCmd(t.Context(), t, "-R", "yasyf/cc-unichat")
		if err != nil {
			t.Fatalf("pr view: %v", err)
		}
		if seenOwner != "yasyf" || seenName != "cc-unichat" {
			t.Fatalf("repo vars = %s/%s, want yasyf/cc-unichat", seenOwner, seenName)
		}
		for _, want := range []string{
			"yasyf/cc-unichat#190  daemon: fix retry\n",
			"ready · conflicting (dirty) · ci red: test job 150123052436 · no review · +20 -5 in 1 file · head 6f945f47c on yasyf/retry → main",
			"  files: cmd/daemon.go +20 -5\n",
			"read a failing job's log with: ccx vcs job-log <job-id> -R yasyf/cc-unichat\n",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("named owner/name#N with --body and --comments preserves order", func(t *testing.T) {
		out, err := runPRViewCmd(t.Context(), t, "yasyf/cc-unichat#175", "#166", "--body", "--comments", "--budget", "4000")
		if err != nil {
			t.Fatalf("pr view named: %v", err)
		}
		if !strings.Contains(seenQuery, "reviewThreads") {
			t.Errorf("expected comments fields in query:\n%s", seenQuery)
		}
		idx175 := strings.Index(out, "yasyf/cc-unichat#175  second requested")
		idx166 := strings.Index(out, "yasyf/cc-unichat#166  first closed")
		if idx175 < 0 || idx166 < 0 || idx175 > idx166 {
			t.Fatalf("expected #175 before #166:\n%s", out)
		}
		for _, want := range []string{
			"PR 175 description",
			"alice · comment · id 901",
			"looks good",
			"PR 166 description",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("invalid ref returns error", func(t *testing.T) {
		_, err := runPRViewCmd(t.Context(), t, "not-a-pr")
		if err == nil || !strings.Contains(err.Error(), "pr view:") {
			t.Errorf("err = %v, want pr view error", err)
		}
	})
}

func TestPRViewResolvesCheckoutRepo(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o750); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	ctx := render.WithEnv(t.Context(), "CLAUDE_PLUGIN_DATA="+t.TempDir(), "GH_TOKEN=", "GITHUB_TOKEN=")
	ctx = workspace.WithRoot(ctx, dir)
	repoPath, err := vcs.RepoCachePath(ctx, dir)
	if err != nil {
		t.Fatalf("RepoCachePath: %v", err)
	}
	record := fmt.Sprintf(
		`{"schema":4,"repo":{"name_with_owner":"yasyf/cc-unichat","owner":"yasyf","is_private":true,"viewer_login":"yasyf","viewer_permission":"ADMIN","affiliated":true,"default_branch":"main","fetched_at":%q}}`,
		time.Now().Format(time.RFC3339Nano),
	)
	if err := os.WriteFile(repoPath, []byte(record), 0o600); err != nil {
		t.Fatalf("write repo cache: %v", err)
	}

	var seenOwner, seenName string
	stubPRViewGitHub(t, func(_ string, vars map[string]any) string {
		seenOwner, _ = vars["owner"].(string)
		seenName, _ = vars["name"].(string)
		return `{"data":{"repository":{"open":{"totalCount":0,"nodes":[]}}}}`
	})

	out, err := runPRViewCmd(ctx, t)
	if err != nil {
		t.Fatalf("pr view default repo: %v", err)
	}
	if seenOwner != "yasyf" || seenName != "cc-unichat" {
		t.Fatalf("repo vars = %s/%s, want yasyf/cc-unichat", seenOwner, seenName)
	}
	if out != "no open pull requests in yasyf/cc-unichat\n" {
		t.Errorf("out = %q", out)
	}
}
