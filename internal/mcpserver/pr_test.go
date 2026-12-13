package mcpserver

import (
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

func stubMCPPRGitHub(t *testing.T, handle func(query string, vars map[string]any) string) {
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
	prior := prViewAPI
	prViewAPI = func() *ghapi.Client { return ghapi.NewWithToken(srv.URL, "test-token").Unfloored().Unwaiting() }
	t.Cleanup(func() { prViewAPI = prior })
}

func TestVcsPRToolMetadata(t *testing.T) {
	t.Parallel()
	cs := connectTestServer(t.Context(), t)
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tool := range res.Tools {
		if tool.Name != "ccx_vcs_pr" {
			continue
		}
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("ccx_vcs_pr Annotations = %+v, want ReadOnlyHint=true", tool.Annotations)
		}
		for _, want := range []string{"gh pr list", "gh pr view"} {
			if !strings.Contains(tool.Description, want) {
				t.Errorf("ccx_vcs_pr Description missing %q: %q", want, tool.Description)
			}
		}
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("marshal input schema: %v", err)
		}
		for _, field := range []string{`"repo"`, `"prs"`, `"body"`, `"comments"`, `"budget"`} {
			if !strings.Contains(string(raw), field) {
				t.Errorf("ccx_vcs_pr schema missing %s:\n%s", field, raw)
			}
		}
		return
	}
	t.Fatal("ccx_vcs_pr not found in ListTools")
}

func TestVcsPRCalls(t *testing.T) {
	var seenOwner, seenName string
	stubMCPPRGitHub(t, func(query string, vars map[string]any) string {
		seenOwner, _ = vars["owner"].(string)
		seenName, _ = vars["name"].(string)
		if strings.Contains(query, "open: pullRequests") {
			return `{"data":{"repository":{"open":{"totalCount":1,"nodes":[` +
				`{"number":190,"title":"daemon: mcp view","state":"OPEN","isDraft":false,` +
				`"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"APPROVED",` +
				`"additions":12,"deletions":3,"changedFiles":1,` +
				`"headRefName":"yasyf/mcp","baseRefName":"main","headRefOid":"6f945f47c1234",` +
				`"createdAt":"2026-12-12T10:00:00Z","updatedAt":"2026-12-13T09:00:00Z",` +
				`"files":{"totalCount":1,"nodes":[{"path":"mcp.go","additions":12,"deletions":3}]},` +
				`"commits":{"nodes":[]}}]}}}}`
		}
		return `{"data":{"repository":{` +
			`"p0":{"number":171,"title":"named pr","state":"OPEN","isDraft":true,` +
			`"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY","reviewDecision":"REVIEW_REQUIRED",` +
			`"additions":5,"deletions":2,"changedFiles":1,` +
			`"headRefName":"yasyf/171","baseRefName":"main","headRefOid":"abcdef1234567",` +
			`"createdAt":"2026-12-11T10:00:00Z","updatedAt":"2026-12-13T08:00:00Z",` +
			`"body":"Body for 171",` +
			`"files":{"totalCount":1,"nodes":[{"path":"x.go","additions":5,"deletions":2}]},` +
			`"commits":{"nodes":[]},` +
			`"comments":{"totalCount":1,"nodes":[{"databaseId":88,"author":{"login":"bob"},"createdAt":"2026-12-13T11:00:00Z","body":"ping"}]},` +
			`"reviews":{"totalCount":0,"nodes":[]},"reviewThreads":{"totalCount":0,"nodes":[]}}` +
			`}}}`
	})

	t.Run("explicit repo open list", func(t *testing.T) {
		cs := connectTestServer(t.Context(), t)
		out, isErr := callText(t, cs, "ccx_vcs_pr", map[string]any{"repo": "yasyf/cc-unichat"})
		if isErr {
			t.Fatalf("ccx_vcs_pr error: %s", out)
		}
		if seenOwner != "yasyf" || seenName != "cc-unichat" {
			t.Fatalf("repo vars = %s/%s, want yasyf/cc-unichat", seenOwner, seenName)
		}
		for _, want := range []string{
			"yasyf/cc-unichat#190  daemon: mcp view",
			"ready · mergeable (clean) · ci none · approved · +12 -3 in 1 file",
			"  files: mcp.go +12 -3",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("named prs with body and comments", func(t *testing.T) {
		cs := connectTestServer(t.Context(), t)
		out, isErr := callText(t, cs, "ccx_vcs_pr", map[string]any{
			"repo":     "yasyf/cc-unichat",
			"prs":      []int{171},
			"body":     true,
			"comments": true,
			"budget":   4000,
		})
		if isErr {
			t.Fatalf("ccx_vcs_pr named error: %s", out)
		}
		for _, want := range []string{
			"yasyf/cc-unichat#171  named pr",
			"draft · conflicting (dirty) · ci none · review required",
			"Body for 171",
			"bob · comment · id 88",
			"ping",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("non-positive pr number errors", func(t *testing.T) {
		cs := connectTestServer(t.Context(), t)
		out, isErr := callText(t, cs, "ccx_vcs_pr", map[string]any{"repo": "yasyf/cc-unichat", "prs": []int{0}})
		if !isErr || !strings.Contains(out, "ccx_vcs_pr:") {
			t.Errorf("out = %q, isErr = %v, want ccx_vcs_pr error", out, isErr)
		}
	})

	t.Run("default repo resolves from call root", func(t *testing.T) {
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
		seenOwner, seenName = "", ""
		cs := connectTestServer(ctx, t)
		out, isErr := callText(t, cs, "ccx_vcs_pr", map[string]any{})
		if isErr {
			t.Fatalf("ccx_vcs_pr default repo error: %s", out)
		}
		if seenOwner != "yasyf" || seenName != "cc-unichat" {
			t.Fatalf("repo vars = %s/%s, want yasyf/cc-unichat", seenOwner, seenName)
		}
		if !strings.Contains(out, "yasyf/cc-unichat#190  daemon: mcp view") {
			t.Errorf("unexpected output:\n%s", out)
		}
	})
}
