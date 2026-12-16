package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yasyf/cc-context/internal/execstub"

	"github.com/yasyf/cc-context/internal/gtapi"
	"github.com/yasyf/cc-context/internal/gtmeta"
	"github.com/yasyf/cc-context/internal/harness"
	"github.com/yasyf/cc-context/internal/prstate"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/vcs"
	"github.com/yasyf/cc-context/internal/vcstest"
)

func TestJJWorkingCopyFlag(t *testing.T) {
	tests := []struct {
		name   string
		run    func(t *testing.T) *vcstest.Fixture
		wantAt string
	}{
		{
			name: "commit and push",
			run: func(t *testing.T) *vcstest.Fixture {
				f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
				_, _ = runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
				return f
			},
			wantAt: "fix: frobnicate",
		},
		{
			name: "track the push target",
			run: func(t *testing.T) *vcstest.Fixture {
				f := shipRepo(t, vcstest.JJ(), vcstest.Dirty())
				shipJJRemotes(t, f, "backup")
				_, _ = runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
				return f
			},
			wantAt: "fix: frobnicate",
		},
		{
			name: "amend",
			run: func(t *testing.T) *vcstest.Fixture {
				f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
				shipAmendable(t, f, vcs.JJ)
				_, _ = runShipCmd(f.Context(), t, "--amend", "--no-push")
				return f
			},
			wantAt: "wip",
		},
		{
			name: "create a bookmark",
			run: func(t *testing.T) *vcstest.Fixture {
				f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
				_, _ = runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch", "--bookmark", "someone/probe")
				return f
			},
			wantAt: "fix: frobnicate",
		},
		{
			name: "conflicted rebase rolls back",
			run: func(t *testing.T) *vcstest.Fixture {
				f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
				shipDivergeRemote(t, f, "main", "f.txt", "upstream\n")
				shipResetLog(t, f)
				_, _ = runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
				return f
			},
			wantAt: "fix: frobnicate",
		},
		{
			name: "hunk-scoped",
			run: func(t *testing.T) *vcstest.Fixture {
				f := jjHunkRepo(t, hunkBase, hunkCurrent)
				ref := hunkRefFor(t, "f.txt", hunkBase, hunkCurrent, 0)
				_, _ = runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--skip-hunk", ref, "f.txt")
				return f
			},
			wantAt: "fix: frobnicate",
		},
	}
	seen := map[string]bool{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.run(t)
			for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
				if inv[0] != "jj" {
					continue
				}
				argv := inv[1:]
				flagged := argv[0] == "--ignore-working-copy"
				if flagged {
					argv = argv[1:]
				}
				verb := jjVerb(argv)
				want, ok := jjIgnoresWorkingCopy[verb]
				if !ok {
					t.Errorf("unclassified jj verb %q: %v", verb, inv)
					continue
				}
				if flagged != want {
					t.Errorf("jj %s: --ignore-working-copy = %v, want %v: %v", verb, flagged, want, inv)
				}
				seen[verb] = true
			}
			if subject := jjAt(t, f.Env(), f.Dir, "@-", "description.first_line()"); subject != tt.wantAt {
				t.Errorf("@- = %q, want %q — the scenario never reached the repository", subject, tt.wantAt)
			}
		})
	}
	for verb := range jjIgnoresWorkingCopy {
		if !seen[verb] {
			t.Errorf("no scenario ran jj %s", verb)
		}
	}
}

// swept is the segment an unscoped git ship prepends. The jj lane stages
// through jj and never runs git add, so it reports nothing.
func swept(kind vcs.Kind, paths ...string) string {
	if kind != vcs.Git {
		return ""
	}
	return fmt.Sprintf("swept %d path(s): %s%s", len(paths), strings.Join(paths, ", "), shipSep)
}

// sweptUnscoped is swept for a table whose cases differ in scoping: a ship that
// names paths on the command line reports no sweep.
func sweptUnscoped(kind vcs.Kind, args []string, paths ...string) string {
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") && !slices.Contains([]string{"fix: frobnicate"}, arg) {
			return ""
		}
	}
	return swept(kind, paths...)
}

func TestShipCommitPushWatch(t *testing.T) {
	tests := []struct {
		name string
		jj   bool
		want func(sha string) [][]string
	}{
		{
			name: "jj happy path",
			jj:   true,
			want: func(sha string) [][]string {
				return append([][]string{
					{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
					{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
					{"jj", "--ignore-working-copy", "log", "-r", `bookmarks(exact:"main")`, "--no-graph", "-T", jjStackLineTemplate},
					{"jj", "diff", "--name-only"},
					{"jj", "commit", "-m", "fix: frobnicate"},
					{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
					{"jj", "bookmark", "list", vcs.JJExactPattern("main"), "--all-remotes", "-T", jjRemoteBookmarkTemplate},
					{"jj", "git", "fetch"},
					{"jj", "--ignore-working-copy", "log", "-r", `bookmarks(exact:"main")`, "--no-graph", "-T", jjStackLineTemplate},
					{"jj", "--ignore-working-copy", "log", "-r", jjAncestorRevset("main"), "--no-graph", "-T", jjBookmarkTemplate},
					{"jj", "--ignore-working-copy", "config", "get", "git.push"},
					{"jj", "--ignore-working-copy", "log", "-r", jjRewrittenRevset("main", "origin"), "--no-graph", "-T", jjStackLineTemplate},
					{"jj", "bookmark", "move", vcs.JJExactPattern("main"), "--to", "@-"},
					{"jj", "--ignore-working-copy", "op", "log", "-n", "1", "--no-graph", "-T", jjOpIDTemplate},
					{"jj", "git", "push", "--bookmark", vcs.JJExactPattern("main")},
					{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", "commit_id"},
				}, ghCIWatchInv(sha)...)
			},
		},
		{
			name: "git happy path",
			want: func(sha string) [][]string {
				return append([][]string{
					{"git", "branch", "--show-current"},
					gitTrunkArgv,
					{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
					{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
					{"git", "add", "-A", "--verbose", "--", ":/"},
					{"git", "commit", "-m", "fix: frobnicate"},
					{"git", "branch", "--show-current"},
					{"git", "log", "-1", "--format=%h%x00%s"},
					{"git", "config", "--get", "branch.main.remote"},
					{"git", "ls-remote", "--heads", "origin", "refs/heads/main"},
					gitForEachRefStdinArgv,
					{"git", "merge-base", "--is-ancestor", "refs/remotes/origin/main", "HEAD"},
					{"git", "push", "--no-follow-tags", "--quiet", "--no-thin", "origin", "main"},
					gitRecordPushArgv,
					{"git", "rev-parse", "HEAD"},
				}, ghCIWatchInv(sha)...)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := shipRepo(t, shipOptsFor(tt.jj, vcstest.Remote(), vcstest.Dirty())...)
			writeShipGH(t, f)
			t.Setenv("GH_RUN_LIST_JSON", fakeRunListJSON)
			t.Setenv("GH_RUN_VIEW_JSON", ghStdout(t, "run-view-success"))
			shipCIPollInterval = 0

			got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate")
			if err != nil {
				t.Fatalf("ship error = %v", err)
			}
			invocations := vcstest.Invocations(t, f.ArgvLog)
			assertInvocations(t, invocations, tt.want(shipHead(t, f)))
			if want := swept(shipKind(tt.jj), "f.txt") + shipCommitted(t, f, shipKind(tt.jj)) + " · pushed main → origin · CI success"; got != want {
				t.Errorf("summary = %q, want %q", got, want)
			}
			if n := remoteCount(t, f, "main"); n != 2 {
				t.Errorf("origin main holds %d commits, want the pushed one on top of init", n)
			}
		})
	}
}

func TestShipHooksPass(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		jj   bool
		want [][]string
	}{
		{
			name: "jj",
			jj:   true,
			want: [][]string{
				{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
				{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
				{"jj", "diff", "--name-only"},
				{"jj", "diff", "--name-only"},
				{"uvx", "prek", "run", "--cd", "ROOT", "--files", "f1.go"},
				{"jj", "commit", "-m", "fix: frobnicate"},
				{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
				{"jj", "bookmark", "move", vcs.JJExactPattern("main"), "--to", "@-"},
			},
		},
		{
			name: "git",
			want: [][]string{
				{"git", "branch", "--show-current"},
				gitTrunkArgv,
				{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
				{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
				{"git", "add", "-A", "--verbose", "--", ":/"},
				{"git", "diff", "--cached", "--name-only", "--diff-filter=d", "-z"},
				shipSparseProbeArgv,
				{"uvx", "prek", "run", "--cd", "ROOT", "--files", "f1.go"},
				{"git", "commit", "-m", "fix: frobnicate", "--no-verify"},
				{"git", "branch", "--show-current"},
				{"git", "log", "-1", "--format=%h%x00%s"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind := shipKind(tt.jj)
			f := shipRepo(t, shipOptsFor(tt.jj, vcstest.Remote())...)
			shipHookRepo(t, f, kind, 0, "", "f1.go")

			for i, rec := range tt.want {
				for j, field := range rec {
					if field == "ROOT" {
						tt.want[i][j] = f.Dir
					}
				}
			}

			got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
			if err != nil {
				t.Fatalf("ship error = %v", err)
			}
			assertInvocations(t, vcstest.Invocations(t, f.ArgvLog), tt.want)
			if want := swept(kind, "f1.go") + "hooks ok · " + shipCommitted(t, f, kind) + " · branch main · not pushed"; got != want {
				t.Errorf("summary = %q, want %q", got, want)
			}
			if status := gitAt(t, f.Env(), f.Dir, "status", "--porcelain"); status != "" {
				t.Errorf("working copy left dirty: %q", status)
			}
		})
	}
}

func TestShipHooksJJAmend(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote())
	shipHookRepo(t, f, vcs.JJ, 0, "", "folded.go")

	got, err := runShipCmd(f.Context(), t, "--amend", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	assertInvocations(t, vcstest.Invocations(t, f.ArgvLog), [][]string{
		{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
		{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
		{"jj", "diff", "--name-only"},
		{"uvx", "prek", "run", "--cd", f.Dir, "--files", "folded.go"},
		{"jj", "squash", "--use-destination-message"},
		{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
		{"jj", "bookmark", "move", vcs.JJExactPattern("main"), "--to", "@-"},
	})
	if want := "hooks ok · " + shipCommitted(t, f, vcs.JJ) + " · branch main · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if files := jjAt(t, f.Env(), f.Dir, "@-", `diff.files().map(|e| e.path()).join(" ")`); !strings.Contains(files, "folded.go") {
		t.Errorf("@- touches %q, want folded.go squashed into it", files)
	}
}

// TestShipHooksSubdirRunsAtRoot proves ship runs from the repository root
// whatever directory it was invoked in: jj resolves a -- path against the
// process's own cwd, so a path typed from sub/ is rebased onto the root every
// child runs in — handed through as typed it would match nothing there, and the
// ship would refuse with nothing to commit.
func TestShipHooksSubdirRunsAtRoot(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote())
	shipHookRepo(t, f, vcs.JJ, 0, "", "sub/x.go")
	got, err := runShipCmd(f.ContextIn(filepath.Join(f.Dir, "sub")), t, "-m", "fix: frobnicate", "--no-push", "x.go")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	assertInvocations(t, vcstest.Invocations(t, f.ArgvLog), [][]string{
		{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
		{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
		{"jj", "diff", "--name-only", "--", "sub/x.go"},
		{"jj", "diff", "--name-only", "--", "sub/x.go"},
		{"uvx", "prek", "run", "--cd", f.Dir, "--files", "sub/x.go"},
		{"jj", "commit", "-m", "fix: frobnicate", "--", "sub/x.go"},
		{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
		{"jj", "bookmark", "move", vcs.JJExactPattern("main"), "--to", "@-"},
	})
	if want := "hooks ok · " + shipCommitted(t, f, vcs.JJ) + " · branch main · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
}

func TestShipHooksAutoFixLeavingNothingAborts(t *testing.T) {
	t.Parallel()
	for _, jj := range []bool{true, false} {
		t.Run(kindLabel(shipKind(jj)), func(t *testing.T) {
			kind := shipKind(jj)
			f := shipRepo(t, shipOptsFor(jj, vcstest.Remote())...)
			shipHookRepo(t, f, kind, 1, "rm f1.go", "f1.go")

			_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
			if err == nil || !strings.Contains(err.Error(), "nothing to commit") {
				t.Fatalf("ship error = %v, want nothing-to-commit", err)
			}
			uvxCount, jjDiffCount := 0, 0
			for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
				if inv[0] == "uvx" {
					uvxCount++
				}
				if len(inv) >= 3 && inv[0] == "jj" && inv[1] == "diff" && inv[2] == "--name-only" {
					jjDiffCount++
				}
				if inv[0] == "jj" && (inv[1] == "commit" || inv[1] == "squash") {
					t.Errorf("jj commit ran after hooks emptied the change: %v", inv)
				}
				if inv[0] == "git" && inv[1] == "commit" {
					t.Errorf("git commit ran after hooks emptied the change: %v", inv)
				}
			}
			if uvxCount != 1 {
				t.Errorf("uvx invocation count = %d, want 1 (no retry on an empty re-derive)", uvxCount)
			}
			if jj && jjDiffCount != 3 {
				t.Errorf("jj diff --name-only invocation count = %d, want 3", jjDiffCount)
			}
			if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s", "main"); subject != "hooks" {
				t.Errorf("main tip = %q, want no commit cut", subject)
			}
		})
	}
}

func TestShipHooksAutoFixThenPass(t *testing.T) {
	t.Parallel()
	for _, jj := range []bool{true, false} {
		t.Run(kindLabel(shipKind(jj)), func(t *testing.T) {
			kind := shipKind(jj)
			f := shipRepo(t, shipOptsFor(jj, vcstest.Remote())...)
			shipHookRepo(t, f, kind, 1, "printf 'fixed' > f1.go", "f1.go")

			got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
			if err != nil {
				t.Fatalf("ship error = %v", err)
			}
			uvxCount, gitAddCount := 0, 0
			for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
				if inv[0] == "uvx" {
					uvxCount++
				}
				if !jj && len(inv) >= 3 && inv[0] == "git" && inv[1] == "add" && inv[2] == "-A" {
					gitAddCount++
				}
			}
			if want := swept(kind, "f1.go") + "hooks fixed · " + shipCommitted(t, f, kind) + " · branch main · not pushed"; got != want {
				t.Errorf("summary = %q, want %q", got, want)
			}
			if uvxCount != 1 {
				t.Errorf("uvx invocation count = %d, want 1 (the suite runs once)", uvxCount)
			}
			if !jj && gitAddCount != 2 {
				t.Errorf("git add -A invocation count = %d, want 2", gitAddCount)
			}
			if got := gitAt(t, f.Env(), f.Dir, "show", "HEAD:f1.go"); got != "fixed" {
				t.Errorf("committed f1.go = %q, want the auto-fixer's content", got)
			}
		})
	}
}

// TestShipHooksRetryRederivesFiles proves the post-hook re-derive still decides
// what gets committed even though it no longer feeds a second prek pass: the
// fixer deletes the file ship staged and writes another, and the commit carries
// the replacement alone.
func TestShipHooksRetryRederivesFiles(t *testing.T) {
	t.Parallel()
	for _, jj := range []bool{true, false} {
		t.Run(kindLabel(shipKind(jj)), func(t *testing.T) {
			kind := shipKind(jj)
			f := shipRepo(t, shipOptsFor(jj, vcstest.Remote())...)
			shipHookRepo(t, f, kind, 1, "rm first.go && printf x > generated.go", "first.go")

			got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
			if err != nil {
				t.Fatalf("ship error = %v", err)
			}
			jjDiffCount := 0
			for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
				if len(inv) >= 3 && inv[0] == "jj" && inv[1] == "diff" && inv[2] == "--name-only" {
					jjDiffCount++
				}
			}
			assertInvocations(t, shipInvocationsOf(vcstest.Invocations(t, f.ArgvLog), "uvx"), [][]string{
				{"uvx", "prek", "run", "--cd", f.Dir, "--files", "first.go"},
			})
			if want := swept(kind, "first.go") + "hooks fixed · " + shipCommitted(t, f, kind) + " · branch main · not pushed"; got != want {
				t.Errorf("summary = %q, want %q", got, want)
			}
			if jj && jjDiffCount != 3 {
				t.Errorf("jj diff --name-only invocation count = %d, want 3", jjDiffCount)
			}
			if files := gitAt(t, f.Env(), f.Dir, "show", "--name-only", "--format=", "HEAD"); files != "generated.go" {
				t.Errorf("committed files = %q, want the re-derived generated.go alone", files)
			}
		})
	}
}

// TestShipHooksPersistentFailure proves a hook finding no longer blocks the
// commit: ship runs the suite once, commits anyway, and surfaces the output so
// the finding is not swallowed. CI grades it. A pass that changed no file fixed
// nothing, so the summary says the hooks failed rather than that they fixed it.
func TestShipHooksPersistentFailure(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote())
	shipHookRepo(t, f, vcs.Git, 2, "", "f1.go")

	got, errStr, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v, want the commit to proceed (stderr=%q)", err, errStr)
	}
	if !strings.Contains(got, "hooks failed") {
		t.Errorf("summary = %q, want it to carry %q", got, "hooks failed")
	}
	if !strings.Contains(errStr, shipHookFindingsLead) {
		t.Errorf("stderr = %q, want the findings lead-in", errStr)
	}
	if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s"); subject != "fix: frobnicate" {
		t.Errorf("HEAD subject = %q, want the commit cut", subject)
	}
}

func TestShipHooksNoVerify(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote())
	shipHookRepo(t, f, vcs.Git, 0, "", "f1.go")

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--no-verify")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := vcstest.Invocations(t, f.ArgvLog)
	if want := swept(vcs.Git, "f1.go") + shipCommitted(t, f, vcs.Git) + " · branch main · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	var commit []string
	for _, inv := range invocations {
		if inv[0] == "uvx" {
			t.Errorf("uvx invoked with --no-verify: %v", inv)
		}
		if len(inv) > 1 && inv[0] == "git" && inv[1] == "commit" {
			commit = inv
		}
	}
	wantCommit := []string{"git", "commit", "-m", "fix: frobnicate", "--no-verify"}
	if !reflect.DeepEqual(commit, wantCommit) {
		t.Errorf("commit argv = %v, want %v", commit, wantCommit)
	}
}

// TestShipVerifyDefault pins that the repository's hooks run wherever the commit
// lands, unless --no-verify or --yolo opts out. Whether prek ran is the
// assertion — telling the commit verb to skip its own run saves nothing when ship
// already paid for the same suite.
func TestShipVerifyDefault(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		branch   string
		args     []string
		noRemote bool
		want     bool
	}{
		{name: "trunk append", want: true},
		{name: "feature append", branch: "feature", want: true},
		{name: "new branch off trunk", args: []string{"--new-branch=feature"}, want: true},
		{name: "feature append under --verify", branch: "feature", args: []string{"--verify"}, want: true},
		{name: "feature append under --no-verify", branch: "feature", args: []string{"--no-verify"}},
		{name: "trunk append under --no-verify", args: []string{"--no-verify"}},
		{name: "trunk append under --yolo", args: []string{"--yolo"}},
		{name: "no trunk to name", noRemote: true, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opts []vcstest.Opt
			if !tt.noRemote {
				opts = append(opts, vcstest.Remote())
			}
			f := shipRepo(t, opts...)
			if tt.branch != "" {
				mustRun(t, f.Env(), f.Dir, "git", "switch", "-qc", tt.branch)
			}
			shipHookRepo(t, f, vcs.Git, 0, "", "f1.go")

			got, err := runShipCmd(f.Context(), t, append([]string{"-m", "fix: frobnicate", "--no-push"}, tt.args...)...)
			if err != nil {
				t.Fatalf("ship error = %v", err)
			}
			ran := false
			for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
				if inv[0] == "uvx" {
					ran = true
				}
			}
			if ran != tt.want {
				t.Errorf("prek ran = %v, want %v", ran, tt.want)
			}
			if reported := strings.Contains(got, "hooks ok"+shipSep); reported != tt.want {
				t.Errorf("summary = %q, want a hook segment = %v", got, tt.want)
			}
		})
	}
}

func TestShipHooksNoConfig(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
	writeShipUvx(t, f, 0, "")

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := vcstest.Invocations(t, f.ArgvLog)
	if want := swept(vcs.Git, "f.txt") + shipCommitted(t, f, vcs.Git) + " · branch main · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	var commit []string
	for _, inv := range invocations {
		if inv[0] == "uvx" {
			t.Errorf("uvx invoked without a config file: %v", inv)
		}
		if len(inv) > 1 && inv[0] == "git" && inv[1] == "commit" {
			commit = inv
		}
	}
	wantCommit := []string{"git", "commit", "-m", "fix: frobnicate"}
	if !reflect.DeepEqual(commit, wantCommit) {
		t.Errorf("commit argv = %v, want %v — a repo's own git hooks must still run", commit, wantCommit)
	}
}

// TestShipHooksCommitMsgStage pins the one config shape ship must not suppress:
// prek run --files never reaches the message stages --no-verify would silence.
func TestShipHooksCommitMsgStage(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote())
	shipHookRepo(t, f, vcs.Git, 0, "", "f1.go")
	writeShipFile(t, f.Dir, ".pre-commit-config.yaml", "repos:\n  - repo: local\n    hooks:\n      - id: gitlint\n        stages: [commit-msg]\n")

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := vcstest.Invocations(t, f.ArgvLog)
	if want := swept(vcs.Git, ".pre-commit-config.yaml", "f1.go") + "hooks ok · " + shipCommitted(t, f, vcs.Git) + " · branch main · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	var commit []string
	for _, inv := range invocations {
		if len(inv) > 1 && inv[0] == "git" && inv[1] == "commit" {
			commit = inv
		}
	}
	wantCommit := []string{"git", "commit", "-m", "fix: frobnicate"}
	if !reflect.DeepEqual(commit, wantCommit) {
		t.Errorf("commit argv = %v, want %v — a commit-msg stage still needs git's hook run", commit, wantCommit)
	}
}

// TestShipHooksUvxMissing takes the fixture's uvx away entirely: vcstest's PATH
// carries the system directories alone, where uvx never lives.
func TestShipHooksUvxMissing(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote())
	shipHookRepo(t, f, vcs.Git, 0, "", "f1.go")
	if err := os.Remove(filepath.Join(f.ShimBin, "uvx")); err != nil {
		t.Fatalf("remove uvx: %v", err)
	}

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := vcstest.Invocations(t, f.ArgvLog)
	if want := swept(vcs.Git, "f1.go") + "hooks uvx-missing · " + shipCommitted(t, f, vcs.Git) + " · branch main · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	var commit []string
	for _, inv := range invocations {
		if len(inv) > 1 && inv[0] == "git" && inv[1] == "commit" {
			commit = inv
		}
	}
	wantCommit := []string{"git", "commit", "-m", "fix: frobnicate"}
	if !reflect.DeepEqual(commit, wantCommit) {
		t.Errorf("commit argv = %v, want %v — hooks ccx could not run stay git's job", commit, wantCommit)
	}
}

func TestShipHooksJJNoGitMarker(t *testing.T) {
	f := shipJJPlainRepo(t)
	writeShipHookFiles(t, f.Dir, "f1.go")
	writeShipUvx(t, f, 0, "")

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := vcstest.Invocations(t, f.ArgvLog)
	if want := "hooks no-git · " + shipCommitted(t, f, vcs.JJ) + " · branch main · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	for _, inv := range invocations {
		if inv[0] == "uvx" {
			t.Errorf("uvx invoked for a jj repo without a .git marker: %v", inv)
		}
	}
	if files := jjAt(t, f.Env(), f.Dir, "@-", `diff.files().map(|e| e.path()).join(" ")`); !strings.Contains(files, "f1.go") {
		t.Errorf("@- touches %q, want the unhooked change committed", files)
	}
}

// TestShipHooksEmptyFilesSkipSoftGuards covers the two ways a hook run reaches
// an empty file list: a jj working copy with nothing in it at all, and a git
// change that is a deletion alone, which --diff-filter=d empties.
func TestShipHooksEmptyFilesSkipSoftGuards(t *testing.T) {
	t.Parallel()
	t.Run("jj with nothing to commit", func(t *testing.T) {
		f := shipRepo(t, vcstest.JJ(), vcstest.Remote())
		shipHookRepo(t, f, vcs.JJ, 0, "")

		_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
		if err == nil || !strings.Contains(err.Error(), "nothing to commit") {
			t.Fatalf("ship error = %v, want nothing-to-commit", err)
		}
		invocations := vcstest.Invocations(t, f.ArgvLog)
		assertInvocations(t, invocations, [][]string{
			{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
			{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
			{"jj", "diff", "--name-only"},
			{"jj", "--ignore-working-copy", "log", "-r", "@", "--no-graph", "-T", jjAtStateTemplate},
			{"jj", "--ignore-working-copy", "log", "-r", jjStackRevset("main"), "--no-graph", "-T", jjStackLineTemplate},
			{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
		})
		for _, inv := range invocations {
			if inv[0] == "uvx" || inv[0] == "jj" && (inv[1] == "commit" || inv[1] == "squash") {
				t.Errorf("empty jj ship ran hooks or committed: %v", inv)
			}
		}
	})

	t.Run("git deleting its only change, without uvx", func(t *testing.T) {
		f := shipRepo(t, vcstest.Remote())
		writeShipFile(t, f.Dir, "doomed.go", "x")
		shipHookRepo(t, f, vcs.Git, 0, "")
		if err := os.Remove(filepath.Join(f.ShimBin, "uvx")); err != nil {
			t.Fatalf("remove uvx: %v", err)
		}
		if err := os.Remove(filepath.Join(f.Dir, "doomed.go")); err != nil {
			t.Fatalf("remove doomed.go: %v", err)
		}

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		invocations := vcstest.Invocations(t, f.ArgvLog)
		if want := swept(vcs.Git, "doomed.go") + shipCommitted(t, f, vcs.Git) + " · branch main · not pushed"; got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		for _, inv := range invocations {
			if inv[0] == "uvx" {
				t.Errorf("uvx invoked with no changed files: %v", inv)
			}
		}
		if files := gitAt(t, f.Env(), f.Dir, "show", "--name-only", "--format=", "HEAD"); files != "doomed.go" {
			t.Errorf("committed files = %q, want the deletion", files)
		}
	})
}

func TestShipHooksScopedPaths(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote())
	shipHookRepo(t, f, vcs.Git, 0, "", "src/a.go", "unscoped.go")

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "src/a.go")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	assertInvocations(t, vcstest.Invocations(t, f.ArgvLog), [][]string{
		{"git", "branch", "--show-current"},
		gitTrunkArgv,
		{"git", "ls-files", "-z", "--cached", "--", ":(literal)src/a.go"},
		{"git", "ls-files", "-z", "--others", "--exclude-standard", "--", ":(literal)src/a.go"},
		{"git", "add", "--pathspec-from-file=-", "--pathspec-file-nul"},
		{"git", "diff", "--cached", "--name-only", "--diff-filter=d", "-z", "--", "src/a.go"},
		shipSparseProbeArgv,
		{"uvx", "prek", "run", "--cd", f.Dir, "--files", "src/a.go"},
		{"git", "commit", "-m", "fix: frobnicate", "--no-verify", "--", "src/a.go"},
		{"git", "branch", "--show-current"},
		{"git", "log", "-1", "--format=%h%x00%s"},
	})
	if want := "hooks ok · " + shipCommitted(t, f, vcs.Git) + " · branch main · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if files := gitAt(t, f.Env(), f.Dir, "show", "--name-only", "--format=", "HEAD"); files != "src/a.go" {
		t.Errorf("committed files = %q, want the scoped path alone", files)
	}
}

func TestShipScopedPathsCommitAStagedSymlinkByItsOwnName(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote())
	writeShipFile(t, f.Dir, "real.txt", "payload\n")
	if err := os.Symlink("real.txt", filepath.Join(f.Dir, "link.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	mustRun(t, f.Env(), f.Dir, "git", "add", "link.txt")

	if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "real.txt", "link.txt"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if files := gitAt(t, f.Env(), f.Dir, "show", "--name-only", "--format=", "HEAD"); files != "link.txt\nreal.txt" {
		t.Errorf("committed files = %q, want the symlink and its target", files)
	}
	if staged := gitAt(t, f.Env(), f.Dir, "diff", "--cached", "--name-only"); staged != "" {
		t.Errorf("staged after ship = %q, want nothing left behind", staged)
	}
}

// TestShipScopedPathsInsideAnIgnoredDirectory reproduces a macOS checkout, where
// core.ignorecase makes a VERSION rule match the version/ directory: git add
// refuses that directory whole, though the file shipped under it is tracked.
func TestShipScopedPathsInsideAnIgnoredDirectory(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote())
	mustRun(t, f.Env(), f.Dir, "git", "config", "core.ignorecase", "true")
	writeShipFile(t, f.Dir, ".gitignore", "VERSION\n")
	writeShipFile(t, f.Dir, "version/version.go", "package version\n")
	mustRun(t, f.Env(), f.Dir, "git", "add", "-f", ".gitignore", "version/version.go")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qm", "version")
	writeShipFile(t, f.Dir, "version/version.go", "package version\n\nconst V = 1\n")
	writeShipFile(t, f.Dir, "version/new.go", "package version\n")
	writeShipFile(t, f.Dir, "src/VERSION", "1.2.3\n")

	for _, paths := range [][]string{{"version"}, {"version/version.go"}} {
		_, err := runShipCmd(f.Context(), t, append([]string{"-m", "fix: bump", "--no-push"}, paths...)...)
		if err != nil {
			t.Fatalf("ship %v error = %v", paths, err)
		}
		if files := gitAt(t, f.Env(), f.Dir, "show", "--name-only", "--format=", "HEAD"); files != "version/version.go" {
			t.Errorf("ship %v committed %q, want the tracked file alone", paths, files)
		}
		writeShipFile(t, f.Dir, "version/version.go", "package version\n\nconst V = 2\n")
	}

	_, err := runShipCmd(f.Context(), t, "-m", "fix: stamp", "--no-push", "src/VERSION")
	if want := "src/VERSION is ignored by .gitignore:1:VERSION"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("ship of an ignored untracked file error = %v, want a refusal containing %q", err, want)
	}
}

// TestShipHooksFiltersMissingFile runs the jj lane, where a deletion reaches the
// hook file list at all: git's own --diff-filter=d has already dropped it.
func TestShipHooksFiltersMissingFile(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote())
	writeShipFile(t, f.Dir, "gone.go", "x")
	shipHookRepo(t, f, vcs.JJ, 0, "", "f1.go")
	if err := os.Remove(filepath.Join(f.Dir, "gone.go")); err != nil {
		t.Fatalf("remove gone.go: %v", err)
	}

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	assertInvocations(t, shipInvocationsOf(vcstest.Invocations(t, f.ArgvLog), "uvx"), [][]string{
		{"uvx", "prek", "run", "--cd", f.Dir, "--files", "f1.go"},
	})
	if want := "hooks ok · " + shipCommitted(t, f, vcs.JJ) + " · branch main · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
}

func TestShipHooksPreserveHookableFilenames(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		filename string
		create   func(*testing.T, string)
	}{
		{
			name:     "non-ASCII",
			filename: "café.go",
			create: func(t *testing.T, path string) {
				t.Helper()
				if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
					t.Fatalf("write %s: %v", path, err)
				}
			},
		},
		{
			name:     "broken symlink",
			filename: "broken.go",
			create: func(t *testing.T, path string) {
				t.Helper()
				if err := os.Symlink("missing-target", path); err != nil {
					t.Fatalf("symlink %s: %v", path, err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := shipRepo(t, vcstest.Remote())
			shipHookRepo(t, f, vcs.Git, 0, "")
			tt.create(t, filepath.Join(f.Dir, tt.filename))

			got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
			if err != nil {
				t.Fatalf("ship error = %v", err)
			}
			invocations := vcstest.Invocations(t, f.ArgvLog)
			if want := swept(vcs.Git, tt.filename) + "hooks ok · " + shipCommitted(t, f, vcs.Git) + " · branch main · not pushed"; got != want {
				t.Errorf("summary = %q, want %q", got, want)
			}
			assertInvocations(t, shipInvocationsOf(invocations, "uvx"), [][]string{
				{"uvx", "prek", "run", "--cd", f.Dir, "--files", tt.filename},
			})
		})
	}
}

func TestShipJJNeverInvokesGitCommit(t *testing.T) {
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	writeShipGH(t, f)
	t.Setenv("GH_RUN_LIST_JSON", fakeRunListJSON)
	t.Setenv("GH_RUN_VIEW_JSON", ghStdout(t, "run-view-success"))
	shipCIPollInterval = 0

	if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
		if inv[0] == "git" && !slices.Equal(inv, originURLArgv) {
			t.Errorf("jj path invoked git: %v", inv)
		}
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want the jj-lane push to have landed", n)
	}
}

func TestShipCommitOnlyVariants(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		jj   bool
		args []string
		want [][]string
	}{
		{
			name: "jj no-push",
			jj:   true,
			args: []string{"-m", "fix: frobnicate", "--no-push"},
			want: [][]string{
				{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
				{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
				{"jj", "diff", "--name-only"},
				{"jj", "commit", "-m", "fix: frobnicate"},
				{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
				{"jj", "bookmark", "move", vcs.JJExactPattern("main"), "--to", "@-"},
			},
		},
		{
			name: "git no-push",
			args: []string{"-m", "fix: frobnicate", "--no-push"},
			want: [][]string{
				{"git", "branch", "--show-current"},
				gitTrunkArgv,
				{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
				{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
				{"git", "add", "-A", "--verbose", "--", ":/"},
				{"git", "commit", "-m", "fix: frobnicate"},
				{"git", "branch", "--show-current"},
				{"git", "log", "-1", "--format=%h%x00%s"},
			},
		},
		{
			name: "jj amend no message",
			jj:   true,
			args: []string{"--amend", "--no-push"},
			want: [][]string{
				{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
				{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
				{"jj", "squash", "--use-destination-message"},
				{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
				{"jj", "bookmark", "move", vcs.JJExactPattern("main"), "--to", "@-"},
			},
		},
		{
			name: "jj amend with message",
			jj:   true,
			args: []string{"--amend", "-m", "fix: frobnicate", "--no-push"},
			want: [][]string{
				{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
				{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
				{"jj", "squash", "-m", "fix: frobnicate"},
				{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
				{"jj", "bookmark", "move", vcs.JJExactPattern("main"), "--to", "@-"},
			},
		},
		{
			name: "git amend no message",
			args: []string{"--amend", "--no-push"},
			want: [][]string{
				{"git", "branch", "--show-current"},
				gitTrunkArgv,
				{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
				{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
				{"git", "add", "-A", "--verbose", "--", ":/"},
				{"git", "commit", "--amend", "--no-edit"},
				{"git", "branch", "--show-current"},
				{"git", "log", "-1", "--format=%h%x00%s"},
			},
		},
		{
			name: "git amend no verify",
			args: []string{"--amend", "--no-verify", "--no-push"},
			want: [][]string{
				{"git", "branch", "--show-current"},
				gitTrunkArgv,
				{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
				{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
				{"git", "add", "-A", "--verbose", "--", ":/"},
				{"git", "commit", "--amend", "--no-edit", "--no-verify"},
				{"git", "branch", "--show-current"},
				{"git", "log", "-1", "--format=%h%x00%s"},
			},
		},
		{
			name: "jj scoped paths",
			jj:   true,
			args: []string{"-m", "fix: frobnicate", "--no-push", "src/a.go", "docs"},
			want: [][]string{
				{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
				{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
				{"jj", "diff", "--name-only", "--", "src/a.go", "docs"},
				{"jj", "commit", "-m", "fix: frobnicate", "--", "src/a.go", "docs"},
				{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
				{"jj", "bookmark", "move", vcs.JJExactPattern("main"), "--to", "@-"},
			},
		},
		{
			name: "git scoped paths",
			args: []string{"-m", "fix: frobnicate", "--no-push", "src/a.go", "docs"},
			want: [][]string{
				{"git", "branch", "--show-current"},
				gitTrunkArgv,
				{"git", "ls-files", "-z", "--cached", "--", ":(literal)src/a.go", ":(literal)docs"},
				{"git", "ls-files", "-z", "--others", "--exclude-standard", "--", ":(literal)src/a.go", ":(literal)docs"},
				{"git", "add", "--pathspec-from-file=-", "--pathspec-file-nul"},
				{"git", "commit", "-m", "fix: frobnicate", "--", "src/a.go", "docs"},
				{"git", "branch", "--show-current"},
				{"git", "log", "-1", "--format=%h%x00%s"},
			},
		},
		{
			name: "jj amend scoped no message",
			jj:   true,
			args: []string{"--amend", "--no-push", "src/a.go"},
			want: [][]string{
				{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
				{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
				{"jj", "squash", "--use-destination-message", "--", "src/a.go"},
				{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
				{"jj", "bookmark", "move", vcs.JJExactPattern("main"), "--to", "@-"},
			},
		},
		{
			name: "jj amend scoped with message",
			jj:   true,
			args: []string{"--amend", "-m", "fix: frobnicate", "--no-push", "src/a.go"},
			want: [][]string{
				{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
				{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
				{"jj", "squash", "-m", "fix: frobnicate", "--", "src/a.go"},
				{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
				{"jj", "bookmark", "move", vcs.JJExactPattern("main"), "--to", "@-"},
			},
		},
		{
			name: "git amend scoped",
			args: []string{"--amend", "-m", "fix: frobnicate", "--no-push", "src/a.go"},
			want: [][]string{
				{"git", "branch", "--show-current"},
				gitTrunkArgv,
				{"git", "ls-files", "-z", "--cached", "--", ":(literal)src/a.go"},
				{"git", "ls-files", "-z", "--others", "--exclude-standard", "--", ":(literal)src/a.go"},
				{"git", "add", "--pathspec-from-file=-", "--pathspec-file-nul"},
				{"git", "commit", "--amend", "-m", "fix: frobnicate", "--", "src/a.go"},
				{"git", "branch", "--show-current"},
				{"git", "log", "-1", "--format=%h%x00%s"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind := shipKind(tt.jj)
			f := shipRepo(t, shipOptsFor(tt.jj, vcstest.Remote(), vcstest.Dirty())...)
			if tt.jj && slices.Contains(tt.args, "--amend") {
				// jj protects the commit origin's bookmark carries, so an amend
				// needs a local commit of its own to fold into.
				mustRun(t, f.Env(), f.Dir, "jj", "commit", "-m", "wip")
				writeShipFile(t, f.Dir, "f.txt", "amended\n")
				shipResetLog(t, f)
			}
			writeShipFile(t, f.Dir, "src/a.go", "x")
			writeShipFile(t, f.Dir, "docs/d.md", "x")

			got, err := runShipCmd(f.Context(), t, tt.args...)
			if err != nil {
				t.Fatalf("ship error = %v", err)
			}
			assertInvocations(t, vcstest.Invocations(t, f.ArgvLog), tt.want)
			if want := sweptUnscoped(kind, tt.args, "f.txt", "docs/d.md", "src/a.go") + shipCommitted(t, f, kind) + " · branch main · not pushed"; got != want {
				t.Errorf("summary = %q, want %q", got, want)
			}
			if n := remoteCount(t, f, "main"); n != 1 {
				t.Errorf("origin main holds %d commits, want the commit-only ship to have pushed nothing", n)
			}
		})
	}
}

// TestShipJJNoPushMovesBookmarkLive proves a --no-push ship lands the bookmark
// on the commit it just made. The failure is silent and deferred: a bookmark
// left behind pushes clean later, reporting "Nothing changed" over commits that
// were never pushed.
func TestShipJJNoPushMovesBookmarkLive(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "commit", args: []string{"-m", "second", "--no-push"}},
		{name: "amend", args: []string{"--amend", "-m", "amended", "--no-push"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireLiveVCS(t, "git", "jj")
			dir := setupLiveJJRepo(t, "base\n", "edited\n")
			mustRun(t, nil, dir, "jj", "bookmark", "create", "main", "-r", "@-")
			mustRun(t, nil, dir, "jj", "commit", "-m", "unbookmarked")
			if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("edited again\n"), 0o644); err != nil { //nolint:gosec // test fixture
				t.Fatalf("write second edit: %v", err)
			}

			if _, err := runShipCmd(context.Background(), t, tt.args...); err != nil {
				t.Fatalf("ship error = %v", err)
			}

			if got, want := jjRevID(t, nil, dir, `bookmarks(exact:"main")`), jjRevID(t, nil, dir, "@-"); got != want {
				t.Errorf("bookmark main = %s, want @- %s", got, want)
			}
		})
	}
}

// TestShipJJNoPushMovesAtNamedBookmarkLive proves the --no-push move quotes the
// bookmark name it hands jj: a bare exact:foo@bar reads as bookmark@remote and
// fails to parse, so the move never happens. The name arrives through git, which
// accepts an '@' in a branch name where jj bookmark create refuses it.
func TestShipJJNoPushMovesAtNamedBookmarkLive(t *testing.T) {
	requireLiveVCS(t, "git", "jj")
	dir := setupLiveJJRepo(t, "base\n", "edited\n")
	mustRun(t, nil, dir, "git", "branch", "foo@bar", jjRevID(t, nil, dir, "@-"))
	mustRun(t, nil, dir, "jj", "bookmark", "list")
	mustRun(t, nil, dir, "jj", "commit", "-m", "unbookmarked")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("edited again\n"), 0o644); err != nil { //nolint:gosec // test fixture
		t.Fatalf("write second edit: %v", err)
	}

	if _, err := runShipCmd(context.Background(), t, "-m", "second", "--no-push", "--bookmark", "foo@bar"); err != nil {
		t.Fatalf("ship error = %v", err)
	}

	if got, want := jjRevID(t, nil, dir, `bookmarks(exact:"foo@bar")`), jjRevID(t, nil, dir, "@-"); got != want {
		t.Errorf("bookmark foo@bar = %s, want @- %s", got, want)
	}
}

// TestJJBookmarkNamesAtNameLive proves the readback undoes the quoting jj's
// template applies to a name it would otherwise reread as a symbol. A name that
// arrives with its quotes still attached matches no bookmark in any argument
// built from it, so auto-discovery of such a bookmark is broken on its own.
func TestJJBookmarkNamesAtNameLive(t *testing.T) {
	requireLiveVCS(t, "git", "jj")
	dir := setupLiveJJRepo(t, "base\n", "edited\n")
	mustRun(t, nil, dir, "git", "branch", "foo@bar", jjRevID(t, nil, dir, "@-"))
	mustRun(t, nil, dir, "jj", "bookmark", "list")

	names, err := jjBookmarkNames(context.Background(), render.Dir(dir), "test", jjNearestBookmarkRevset)
	if err != nil {
		t.Fatalf("jjBookmarkNames error = %v", err)
	}
	if want := []string{"foo@bar"}; !reflect.DeepEqual(names, want) {
		t.Errorf("jjBookmarkNames = %q, want %q", names, want)
	}
}

// TestJJTrunkBookmarkNamesAtNameLive is TestJJBookmarkNamesAtNameLive for the
// trunk readback, which quotes the same names off the same template. A trunk
// name that arrives quoted is compared against --branch and the nearest
// bookmarks as a name no repository holds, so ship reads the trunk it is on as
// a branch off trunk.
func TestJJTrunkBookmarkNamesAtNameLive(t *testing.T) {
	requireLiveVCS(t, "git", "jj")
	dir := setupLiveJJRepo(t, "base\n", "edited\n")
	remote := filepath.Join(t.TempDir(), "remote.git")
	mustRun(t, nil, dir, "git", "init", "--bare", "--initial-branch=main", remote)
	mustRun(t, nil, dir, "git", "branch", "main", jjRevID(t, nil, dir, "@-"))
	mustRun(t, nil, dir, "git", "branch", "foo@bar", jjRevID(t, nil, dir, "@-"))
	mustRun(t, nil, dir, "git", "remote", "add", "origin", remote)
	mustRun(t, nil, dir, "git", "push", "origin", "main", "foo@bar")
	mustRun(t, nil, dir, "jj", "bookmark", "list")

	names, err := jjTrunkBookmarkNames(context.Background(), render.Dir(dir), "test")
	if err != nil {
		t.Fatalf("jjTrunkBookmarkNames error = %v", err)
	}
	if want := []string{"foo@bar", "main"}; !reflect.DeepEqual(names, want) {
		t.Errorf("jjTrunkBookmarkNames = %q, want %q", names, want)
	}
}

// TestShipJJPushesAtNamedBookmarkLive proves an '@'-named bookmark survives the
// whole push path: discovered by name out of the template, moved onto the new
// commit, and pushed. A bare --bookmark exact:foo@bar reads as bookmark@remote and
// fails to parse, with the commit already landed.
func TestShipJJPushesAtNamedBookmarkLive(t *testing.T) {
	requireLiveVCS(t, "git", "jj")
	const branch = "foo@bar"
	dir := setupLiveJJRepo(t, "base\n", "edited\n")
	remote := filepath.Join(t.TempDir(), "remote.git")
	mustRun(t, nil, dir, "git", "init", "--bare", "--initial-branch=main", remote)
	mustRun(t, nil, dir, "git", "branch", branch, jjRevID(t, nil, dir, "@-"))
	mustRun(t, nil, dir, "git", "remote", "add", "origin", remote)
	mustRun(t, nil, dir, "git", "push", "origin", branch)
	mustRun(t, nil, dir, "jj", "bookmark", "list")

	got, err := runShipCmd(context.Background(), t, "-m", "second", "--no-watch")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if want := `committed ` + jjRevID(t, nil, dir, "@-")[:12] + ` "second" · pushed foo@bar → origin`; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	pushed := strings.TrimSpace(mustRun(t, nil, dir, "git", "--git-dir="+remote, "rev-parse", "refs/heads/"+branch))
	if want := jjRevID(t, nil, dir, "@-"); pushed != want {
		t.Errorf("remote %s = %s, want the shipped commit %s", branch, pushed, want)
	}
}

// TestShipJJNothingToCommitHintPastesLive runs the recovery hint ship printed,
// as an operator would: through a shell, verbatim. For an '@'-named bookmark an
// unquoted exact:foo@bar is refused by jj's own pattern parser, so the advice
// ship gives is unusable exactly where the commit is already landed and only
// the bookmark is behind.
func TestShipJJNothingToCommitHintPastesLive(t *testing.T) {
	requireLiveVCS(t, "git", "jj")
	const branch = "foo@bar"
	dir := setupLiveJJRepo(t, "base\n", "edited\n")
	remote := filepath.Join(t.TempDir(), "remote.git")
	mustRun(t, nil, dir, "git", "init", "--bare", "--initial-branch=main", remote)
	mustRun(t, nil, dir, "git", "branch", branch, jjRevID(t, nil, dir, "@-"))
	mustRun(t, nil, dir, "git", "remote", "add", "origin", remote)
	mustRun(t, nil, dir, "git", "push", "origin", branch)
	mustRun(t, nil, dir, "jj", "bookmark", "list")
	if _, err := runShipCmd(context.Background(), t, "-m", "second", "--no-watch"); err != nil {
		t.Fatalf("first ship error = %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("edited again\n"), 0o644); err != nil { //nolint:gosec // test fixture
		t.Fatalf("write third edit: %v", err)
	}
	mustRun(t, nil, dir, "jj", "commit", "-m", "landed outside ship")

	_, err := runShipCmd(context.Background(), t, "-m", "third", "--no-watch")
	if err == nil {
		t.Fatal("second ship error = nil, want nothing to commit")
	}
	_, hint, ok := strings.Cut(err.Error(), "push it: ")
	if !ok {
		t.Fatalf("second ship error = %q, want a push hint", err)
	}

	mustRun(t, nil, dir, "sh", "-c", hint)

	pushed := strings.TrimSpace(mustRun(t, nil, dir, "git", "--git-dir="+remote, "rev-parse", "refs/heads/"+branch))
	if want := jjRevID(t, nil, dir, "@-"); pushed != want {
		t.Errorf("remote %s = %s, want the commit the hint recovers %s", branch, pushed, want)
	}
}

// TestShipJJExplicitMissingBookmarkRefuses covers the append an amend forms
// without consulting the repository. jj bookmark move exits 0 on a name that
// matches nothing, so an unrefused --no-push ship would report a branch the
// repository never had, over a commit already landed.
func TestShipJJExplicitMissingBookmarkRefuses(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())

	_, err := runShipCmd(f.Context(), t, "--amend", "--no-push", "--branch", "missing")
	if err == nil || err.Error() != `ship: bookmark "missing" not found` {
		t.Errorf("ship error = %v, want bookmark \"missing\" not found", err)
	}
	got := vcstest.Invocations(t, f.ArgvLog)
	assertNoShipMutation(t, got)
	assertInvocations(t, got, [][]string{
		{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
		{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
		{"jj", "--ignore-working-copy", "log", "-r", `bookmarks(exact:"missing")`, "--no-graph", "-T", jjStackLineTemplate},
	})
}

// TestShipJJEmptyRefuses proves an empty working copy is refused before any
// mutation, with the hint naming the bookmark the plan resolved, and that a
// merge working copy is the one shape that commits anyway.
func TestShipJJEmptyRefuses(t *testing.T) {
	t.Parallel()
	stack := func(target string) []string {
		return []string{"jj", "--ignore-working-copy", "log", "-r", jjBookmarksRevset(target), "--no-graph", "-T", jjStackLineTemplate}
	}
	atState := []string{"jj", "--ignore-working-copy", "log", "-r", "@", "--no-graph", "-T", jjAtStateTemplate}
	aboveTrunk := []string{"jj", "--ignore-working-copy", "log", "-r", jjStackRevset("main"), "--no-graph", "-T", jjStackLineTemplate}
	conflicted := []string{"jj", "--ignore-working-copy", "log", "-r", jjConflictRevset("main"), "--no-graph", "-T", jjStackLineTemplate}
	describe := []string{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate}
	diff := []string{"jj", "diff", "--name-only"}
	const nothingAbove = "@- carries nothing above main"
	tests := []struct {
		name     string
		args     []string
		opts     []vcstest.Opt
		build    func(t *testing.T, f *vcstest.Fixture)
		target   string
		scope    string
		standing string
		commits  bool
		want     [][]string
	}{
		{
			name:     "unscoped",
			args:     []string{"-m", "fix: frobnicate", "--no-watch"},
			target:   "main",
			standing: nothingAbove,
			want:     append(jjPlanArgv(), stack("main"), diff, atState, aboveTrunk, describe),
		},
		{
			name: "path scoped",
			args: []string{"-m", "fix: frobnicate", "--no-watch", "src/a.go"},
			build: func(t *testing.T, f *vcstest.Fixture) {
				writeShipFile(t, f.Dir, "src/a.go", "package a\n")
				mustRun(t, f.Env(), f.Dir, "jj", "commit", "-m", "add a")
				mustRun(t, f.Env(), f.Dir, "jj", "bookmark", "move", "main", "--to", "@-")
			},
			target:   "main",
			scope:    " in src/a.go",
			standing: nothingAbove,
			want: append(jjPlanArgv(), stack("main"),
				[]string{"jj", "diff", "--name-only", "--", "src/a.go"}, atState, aboveTrunk, describe),
		},
		{
			name: "explicit bookmark resolves",
			args: []string{"-m", "fix: frobnicate", "--no-watch", "--bookmark", "someone/probe"},
			build: func(t *testing.T, f *vcstest.Fixture) {
				mustRun(t, f.Env(), f.Dir, "jj", "bookmark", "create", "someone/probe", "-r", "@-")
			},
			target:   "someone/probe",
			standing: nothingAbove,
			want:     append(jjPlanArgv(), stack("someone/probe"), diff, atState, aboveTrunk, describe),
		},
		{
			// The branch plan resolves the named bookmark under --no-push too,
			// once for every lane, push or not.
			name: "no push still resolves the target",
			args: []string{"-m", "fix: frobnicate", "--no-push", "--bookmark", "someone/probe"},
			build: func(t *testing.T, f *vcstest.Fixture) {
				mustRun(t, f.Env(), f.Dir, "jj", "bookmark", "create", "someone/probe", "-r", "@-")
			},
			target:   "someone/probe",
			standing: nothingAbove,
			want:     append(jjPlanArgv(), stack("someone/probe"), diff, atState, aboveTrunk, describe),
		},
		{
			name: "description only working copy refuses",
			args: []string{"-m", "description only", "--no-push"},
			build: func(t *testing.T, f *vcstest.Fixture) {
				mustRun(t, f.Env(), f.Dir, "jj", "describe", "-m", "description only")
			},
			target:   "main",
			standing: nothingAbove,
			want:     append(jjPlanArgv(), diff, atState, aboveTrunk, describe),
		},
		{
			name:    "merge working copy commits",
			args:    []string{"-m", "fix: frobnicate", "--no-push"},
			build:   shipJJMergeWorkingCopy,
			target:  "main",
			commits: true,
			want: append(jjPlanArgv(), diff, atState,
				[]string{"jj", "commit", "-m", "fix: frobnicate"}, describe,
				[]string{"jj", "bookmark", "move", vcs.JJExactPattern("main"), "--to", "@-"}),
		},
		{
			// Its commits above trunk are work already committed, but they
			// conflict, so the refusal stands rather than submitting them.
			name: "conflicted single-parent working copy refuses",
			args: []string{"-m", "fix: frobnicate", "--no-push"},
			opts: []vcstest.Opt{vcstest.Conflicted()},
			build: func(t *testing.T, f *vcstest.Fixture) {
				mustRun(t, f.Env(), f.Dir, "jj", "new")
			},
			target:   "main",
			standing: "the commits above main, or their descendants, are conflicted",
			want:     append(jjPlanArgv(), diff, atState, aboveTrunk, conflicted, describe),
		},
		{
			// @- is the root commit, whose id is all zeros and whose description
			// is empty — the describe has to parse that rather than report it
			// malformed.
			name: "empty root refuses",
			args: []string{"-m", "fix: frobnicate", "--no-push"},
			build: func(t *testing.T, f *vcstest.Fixture) {
				mustRun(t, f.Env(), f.Dir, "jj", "new", "root()")
			},
			target:   "main",
			standing: nothingAbove,
			want:     append(jjPlanArgv(), diff, atState, aboveTrunk, describe),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := shipRepo(t, append([]vcstest.Opt{vcstest.JJ(), vcstest.Remote()}, tt.opts...)...)
			if tt.build != nil {
				tt.build(t, f)
			}
			before := ""
			if !tt.commits {
				before = jjRevID(t, f.Env(), f.Dir, "@-")
			}
			shipResetLog(t, f)

			got, err := runShipCmd(f.Context(), t, tt.args...)
			invocations := vcstest.Invocations(t, f.ArgvLog)
			assertInvocations(t, invocations, tt.want)
			if tt.commits {
				if err != nil {
					t.Fatalf("ship error = %v", err)
				}
				if want := shipCommitted(t, f, vcs.JJ) + " · branch main · not pushed"; got != want {
					t.Errorf("summary = %q, want %q", got, want)
				}
				if n := remoteCount(t, f, "main"); n != 1 {
					t.Errorf("origin main holds %d commits, want the pre-ship 1 — --no-push pushed anyway", n)
				}
				return
			}
			if err == nil {
				t.Fatal("expected empty ship refusal, got nil")
			}
			if want := shipEmptyRefusal(t, f, tt.scope, tt.target, tt.standing); err.Error() != want {
				t.Errorf("error = %q, want %q", err, want)
			}
			assertNoShipMutation(t, invocations)
			if head := jjRevID(t, f.Env(), f.Dir, "@-"); head != before {
				t.Errorf("@- = %s, want it unmoved at %s", head, before)
			}
		})
	}
}

// TestSplitDescribeTruncated proves a describe read cut short of its separator
// is reported as malformed rather than parsed as a bare short id. The bytes are
// jj's own, truncated where a partial read ends.
func TestSplitDescribeTruncated(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ())
	out := mustRun(t, f.Env(), f.Dir, "jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate)
	short, _, ok := strings.Cut(out, "\n")
	if !ok {
		t.Fatalf("jj describe output %q carries no separator", out)
	}
	_, _, err := splitDescribe(short, "\n")
	if want := fmt.Sprintf("ship: malformed commit description %q", short); err == nil || err.Error() != want {
		t.Errorf("splitDescribe(%q) error = %v, want %q", short, err, want)
	}
}

// TestShipJJEmptyAmendExempt proves --amend skips the empty-working-copy
// refusal: the amend's whole point is folding a change that is already there.
func TestShipJJEmptyAmendExempt(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	mustRun(t, f.Env(), f.Dir, "jj", "commit", "-m", "wip")
	shipResetLog(t, f)

	got, err := runShipCmd(f.Context(), t, "--amend", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := vcstest.Invocations(t, f.ArgvLog)
	if want := shipCommitted(t, f, vcs.JJ) + " · branch main · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	assertInvocations(t, invocations, [][]string{
		{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
		{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
		{"jj", "squash", "--use-destination-message"},
		{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
		{"jj", "bookmark", "move", vcs.JJExactPattern("main"), "--to", "@-"},
	})
}

// TestShipGitDetachedHeadRefusesBeforeCommit proves a detached HEAD is refused
// rather than guessed at, under --no-push too: the plan resolves before any
// mutation on every lane.
func TestShipGitDetachedHeadRefusesBeforeCommit(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--no-watch"}, {"--no-push"}} {
		t.Run(args[0], func(t *testing.T) {
			f := shipRepo(t, vcstest.Remote(), vcstest.Detached(), vcstest.Dirty())
			before := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD")

			_, err := runShipCmd(f.Context(), t, append([]string{"-m", "fix: frobnicate"}, args...)...)
			if err == nil || err.Error() != "ship: detached HEAD — check out a branch before shipping, or name the one to push HEAD as with --branch <name>" {
				t.Fatalf("ship error = %v, want detached HEAD refusal", err)
			}
			assertNoShipMutation(t, vcstest.Invocations(t, f.ArgvLog))
			if head := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD"); head != before {
				t.Errorf("HEAD = %s, want it unmoved at %s", head, before)
			}
			if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != "" {
				t.Errorf("branch = %q, want HEAD left detached", branch)
			}
			if gitAt(t, f.Env(), f.Dir, "status", "--porcelain") == "" {
				t.Error("the refused edit must stay uncommitted")
			}
		})
	}
}

// TestShipDetachedHeadAfterCommitSelfHeals proves a commit that leaves HEAD
// detached — twice observed from a gt-lane ship in a linked worktree — is
// repaired with git checkout -B instead of reported as a success.
func TestShipDetachedHeadAfterCommitSelfHeals(t *testing.T) {
	f := shipGTFeature(t)
	shipDetachHook(t, f, "")
	shipResetLog(t, f)

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := shipGTInvocations(t, f)
	head := shipHead(t, f)
	if want := swept(vcs.Git, "f.txt") + shipCommitted(t, f, vcs.Git) + " · branch feature · healed detached HEAD onto feature · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	var healed []string
	for _, inv := range invocations {
		if inv[0] == "git" && inv[1] == "checkout" {
			healed = inv
		}
	}
	if want := []string{"git", "checkout", "-B", "feature", head}; !reflect.DeepEqual(healed, want) {
		t.Errorf("heal argv = %v, want %v", healed, want)
	}
	if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != "feature" {
		t.Errorf("branch = %q, want HEAD reattached to feature", branch)
	}
	if tip := gitAt(t, f.Env(), f.Dir, "rev-parse", "feature"); tip != head {
		t.Errorf("feature = %s, want it moved to the commit at %s", tip, head)
	}
}

// TestShipGitUsesPostCommitBranch proves ship re-reads the branch after the
// commit rather than reusing the one it planned against. A repository's own
// post-commit hook is what moves it here, which is the shape that produced the
// bug: the branch under HEAD is not ship's to assume across a commit.
func TestShipGitUsesPostCommitBranch(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
	writeShipExecutable(t, filepath.Join(f.Dir, ".git", "hooks"), "post-commit",
		"#!/bin/sh\ngit branch -f other HEAD\ngit symbolic-ref HEAD refs/heads/other\n")

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := vcstest.Invocations(t, f.ArgvLog)
	if want := swept(vcs.Git, "f.txt") + shipCommitted(t, f, vcs.Git) + " · pushed other → origin"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if n := remoteCount(t, f, "other"); n != 2 {
		t.Errorf("origin other holds %d commits, want the branch the hook left ship on", n)
	}
	assertInvocations(t, invocations, [][]string{
		{"git", "branch", "--show-current"},
		gitTrunkArgv,
		{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
		{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
		{"git", "add", "-A", "--verbose", "--", ":/"},
		{"git", "commit", "-m", "fix: frobnicate"},
		{"git", "branch", "--show-current"},
		{"git", "log", "-1", "--format=%h%x00%s"},
		{"git", "config", "--get", "branch.other.remote"},
		{"git", "ls-remote", "--heads", "origin", "refs/heads/other", "refs/heads/main"},
		gitForEachRefStdinArgv,
		{"git", "push", "--no-follow-tags", "--quiet", "--no-thin", "origin", "other"},
		gitRecordPushArgv,
	})
}

func TestShipSessionTrailer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		jj   bool
		args []string
		want [][]string
		body string
	}{
		{
			name: "jj commit appends trailer",
			jj:   true,
			args: []string{"-m", "fix: frobnicate", "--no-push"},
			want: [][]string{
				{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
				{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
				{"jj", "diff", "--name-only"},
				{"jj", "commit", "-m", "fix: frobnicate\n\nClaude-Session-Id: some-uuid"},
				{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
				{"jj", "bookmark", "move", vcs.JJExactPattern("main"), "--to", "@-"},
			},
			body: "fix: frobnicate\n\nClaude-Session-Id: some-uuid",
		},
		{
			name: "git commit appends trailer",
			args: []string{"-m", "fix: frobnicate", "--no-push"},
			want: [][]string{
				{"git", "branch", "--show-current"},
				gitTrunkArgv,
				{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
				{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
				{"git", "add", "-A", "--verbose", "--", ":/"},
				{"git", "commit", "-m", "fix: frobnicate\n\nClaude-Session-Id: some-uuid"},
				{"git", "branch", "--show-current"},
				{"git", "log", "-1", "--format=%h%x00%s"},
			},
			body: "fix: frobnicate\n\nClaude-Session-Id: some-uuid",
		},
		{
			name: "jj amend with message appends trailer",
			jj:   true,
			args: []string{"--amend", "-m", "fix: frobnicate", "--no-push"},
			want: [][]string{
				{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
				{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
				{"jj", "squash", "-m", "fix: frobnicate\n\nClaude-Session-Id: some-uuid"},
				{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
				{"jj", "bookmark", "move", vcs.JJExactPattern("main"), "--to", "@-"},
			},
			body: "fix: frobnicate\n\nClaude-Session-Id: some-uuid",
		},
		{
			name: "git amend with message appends trailer",
			args: []string{"--amend", "-m", "fix: frobnicate", "--no-push"},
			want: [][]string{
				{"git", "branch", "--show-current"},
				gitTrunkArgv,
				{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
				{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
				{"git", "add", "-A", "--verbose", "--", ":/"},
				{"git", "commit", "--amend", "-m", "fix: frobnicate\n\nClaude-Session-Id: some-uuid"},
				{"git", "branch", "--show-current"},
				{"git", "log", "-1", "--format=%h%x00%s"},
			},
			body: "fix: frobnicate\n\nClaude-Session-Id: some-uuid",
		},
		{
			name: "jj amend without message carries no trailer",
			jj:   true,
			args: []string{"--amend", "--no-push"},
			want: [][]string{
				{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
				{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
				{"jj", "squash", "--use-destination-message"},
				{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
				{"jj", "bookmark", "move", vcs.JJExactPattern("main"), "--to", "@-"},
			},
			body: "wip",
		},
		{
			name: "git amend without message carries no trailer",
			args: []string{"--amend", "--no-push"},
			want: [][]string{
				{"git", "branch", "--show-current"},
				gitTrunkArgv,
				{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
				{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
				{"git", "add", "-A", "--verbose", "--", ":/"},
				{"git", "commit", "--amend", "--no-edit"},
				{"git", "branch", "--show-current"},
				{"git", "log", "-1", "--format=%h%x00%s"},
			},
			body: "wip",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind := shipKind(tt.jj)
			f := shipRepo(t, shipOptsFor(tt.jj, vcstest.Remote(), vcstest.Dirty())...)
			if slices.Contains(tt.args, "--amend") {
				shipAmendable(t, f, kind)
			}
			f.Setenv(envClaudeSessionKey, "some-uuid")

			got, err := runShipCmd(f.Context(), t, tt.args...)
			if err != nil {
				t.Fatalf("ship error = %v", err)
			}
			assertInvocations(t, vcstest.Invocations(t, f.ArgvLog), tt.want)
			if want := swept(kind, "f.txt") + shipCommitted(t, f, kind) + " · branch main · not pushed"; got != want {
				t.Errorf("summary = %q, want %q", got, want)
			}
			if body := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%B"); body != tt.body {
				t.Errorf("commit message = %q, want %q", body, tt.body)
			}
		})
	}
}

// TestShipGitAmendFastForwardPush amends a commit origin has never seen, so the
// amended tip still fast-forwards the remote branch.
func TestShipGitAmendFastForwardPush(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
	shipAmendable(t, f, vcs.Git)

	got, err := runShipCmd(f.Context(), t, "--amend", "-m", "fix: frobnicate", "--no-watch")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := vcstest.Invocations(t, f.ArgvLog)
	if want := swept(vcs.Git, "f.txt") + shipCommitted(t, f, vcs.Git) + " · pushed main → origin"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want the amended commit on top of init", n)
	}
	if subject := gitAt(t, f.Env(), f.Dir, "--git-dir="+f.RemoteDir, "log", "-1", "--format=%s", "main"); subject != "fix: frobnicate" {
		t.Errorf("origin main tip = %q, want the amended commit", subject)
	}
	assertInvocations(t, invocations, [][]string{
		{"git", "branch", "--show-current"},
		gitTrunkArgv,
		{"git", "rev-parse", "HEAD"},
		{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
		{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
		{"git", "add", "-A", "--verbose", "--", ":/"},
		{"git", "commit", "--amend", "-m", "fix: frobnicate"},
		{"git", "branch", "--show-current"},
		{"git", "log", "-1", "--format=%h%x00%s"},
		{"git", "config", "--get", "branch.main.remote"},
		{"git", "push", "--no-follow-tags", "--quiet", "--no-thin", "origin", "main"},
		gitRecordPushArgv,
	})
	// An amend of an unpushed commit fast-forwards: a plain push lands with no
	// force at all, and the lane must never fetch (a fetch would refresh the lease).
	for _, inv := range invocations {
		if len(inv) >= 2 && inv[0] == "git" && inv[1] == "fetch" {
			t.Errorf("fast-forward amend must not fetch, got %v", inv)
		}
		for _, arg := range inv {
			if strings.HasPrefix(arg, "--force-with-lease") {
				t.Errorf("fast-forward amend must not force-push, got %v", inv)
			}
		}
	}
}

// TestShipGitRebase covers the git lane's fetch-rebase-push sequence against a
// remote that moved: a divergence is replayed onto the real tip, a conflicting
// one aborts back to where it started, and a rebase that never begins is
// reported as itself rather than as a conflict.
func TestShipGitRebase(t *testing.T) {
	plan := [][]string{
		{"git", "branch", "--show-current"},
		gitTrunkArgv,
		{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
		{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
		{"git", "add", "-A", "--verbose", "--", ":/"},
		{"git", "commit", "-m", "fix: frobnicate"},
		{"git", "branch", "--show-current"},
		{"git", "log", "-1", "--format=%h%x00%s"},
	}
	remoteRef := "refs/remotes/origin/main"
	tests := []struct {
		name    string
		args    []string
		opts    []vcstest.Opt
		build   func(t *testing.T, f *vcstest.Fixture)
		want    [][]string
		branch  string
		remote  string
		rebased int
		wantErr []string
	}{
		{
			name:   "no divergence pushes clean",
			branch: "main",
			remote: "origin",
			want: append(plan,
				[]string{"git", "config", "--get", "branch.main.remote"},
				[]string{"git", "ls-remote", "--heads", "origin", "refs/heads/main"},
				gitForEachRefStdinArgv,
				[]string{"git", "merge-base", "--is-ancestor", remoteRef, "HEAD"},
				[]string{"git", "push", "--no-follow-tags", "--quiet", "--no-thin", "origin", "main"},
				gitRecordPushArgv),
		},
		{
			name: "diverged rebases then pushes",
			build: func(t *testing.T, f *vcstest.Fixture) {
				shipDivergeRemote(t, f, "main", "u.txt", "upstream\n")
			},
			branch:  "main",
			remote:  "origin",
			rebased: 1,
			want: append(plan,
				[]string{"git", "config", "--get", "branch.main.remote"},
				[]string{"git", "ls-remote", "--heads", "origin", "refs/heads/main"},
				gitForEachRefStdinArgv,
				[]string{"git", "rev-parse", "--path-format=absolute", "--git-path", "objects"},
				shipFetchArgv("origin", "main"),
				[]string{"git", "merge-base", "--is-ancestor", remoteRef, "HEAD"},
				rewriteProbe("main"),
				[]string{"git", "rev-parse", "--path-format=absolute", "--git-path", "rebase-merge"},
				[]string{"git", "rev-parse", "--path-format=absolute", "--git-path", "rebase-apply"},
				[]string{"git", "rev-list", "--count", remoteRef + "..HEAD"},
				[]string{"git", "diff", "--name-only", "HEAD"},
				replayPromisorArgv,
				[]string{"git", "rebase", remoteRef},
				[]string{"git", "push", "--no-follow-tags", "--quiet", "--no-thin", "origin", "main"},
				gitRecordPushArgv,
				[]string{"git", "log", "-1", "--format=%h%x00%s"}),
		},
		{
			name: "rebase conflict aborts and reports",
			build: func(t *testing.T, f *vcstest.Fixture) {
				shipDivergeRemote(t, f, "main", "f.txt", "upstream\n")
			},
			want: append(plan,
				[]string{"git", "config", "--get", "branch.main.remote"},
				[]string{"git", "ls-remote", "--heads", "origin", "refs/heads/main"},
				gitForEachRefStdinArgv,
				[]string{"git", "rev-parse", "--path-format=absolute", "--git-path", "objects"},
				shipFetchArgv("origin", "main"),
				[]string{"git", "merge-base", "--is-ancestor", remoteRef, "HEAD"},
				rewriteProbe("main"),
				[]string{"git", "rev-parse", "--path-format=absolute", "--git-path", "rebase-merge"},
				[]string{"git", "rev-parse", "--path-format=absolute", "--git-path", "rebase-apply"},
				[]string{"git", "rev-list", "--count", remoteRef + "..HEAD"},
				[]string{"git", "diff", "--name-only", "HEAD"},
				replayPromisorArgv,
				[]string{"git", "rebase", remoteRef},
				[]string{"git", "rev-parse", "--verify", "--quiet", "REBASE_HEAD"},
				[]string{"git", "diff", "--name-only", "--diff-filter=U"},
				[]string{"git", "rebase", "--abort"}),
			wantErr: []string{"rebase onto origin/main conflicts in: f.txt", "resolve manually", "if you rewrote main on purpose, ccx vcs push moves origin/main onto your head"},
		},
		{
			// ls-remote reports no branch nobody has pushed, so the rebase is
			// skipped.
			name:   "missing remote branch skips rebase",
			opts:   []vcstest.Opt{vcstest.Branch("feature")},
			branch: "feature",
			remote: "origin",
			want: [][]string{
				{"git", "branch", "--show-current"},
				gitTrunkArgv,
				{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
				{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
				{"git", "add", "-A", "--verbose", "--", ":/"},
				{"git", "commit", "-m", "fix: frobnicate"},
				{"git", "branch", "--show-current"},
				{"git", "log", "-1", "--format=%h%x00%s"},
				{"git", "config", "--get", "branch.feature.remote"},
				{"git", "ls-remote", "--heads", "origin", "refs/heads/feature", "refs/heads/main"},
				gitForEachRefStdinArgv,
				{"git", "push", "--no-follow-tags", "--quiet", "--no-thin", "origin", "feature"},
				gitRecordPushArgv,
			},
		},
		{
			name: "resolves the configured remote",
			build: func(t *testing.T, f *vcstest.Fixture) {
				shipSecondRemote(t, f, "backup")
				mustRun(t, f.Env(), f.Dir, "git", "config", "branch.main.remote", "backup")
			},
			branch: "main",
			remote: "backup",
			want: append(plan,
				[]string{"git", "config", "--get", "branch.main.remote"},
				[]string{"git", "ls-remote", "--heads", "backup", "refs/heads/main"},
				gitForEachRefStdinArgv,
				[]string{"git", "merge-base", "--is-ancestor", "refs/remotes/backup/main", "HEAD"},
				[]string{"git", "push", "--no-follow-tags", "--quiet", "--no-thin", "backup", "main"},
				gitRecordPushArgv),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := shipRepo(t, append([]vcstest.Opt{vcstest.Remote(), vcstest.Dirty()}, tt.opts...)...)
			if tt.build != nil {
				tt.build(t, f)
			}
			before := shipHead(t, f)
			remoteBefore := remoteCount(t, f, "main")
			shipResetLog(t, f)
			buf := captureSlog(t)

			got, err := runShipCmd(f.Context(), t, append([]string{"-m", "fix: frobnicate", "--no-watch"}, tt.args...)...)
			invocations := vcstest.Invocations(t, f.ArgvLog)
			assertInvocations(t, collapseRewriteProbes(invocations), tt.want)
			if strings.Contains(buf.String(), "git stash pop") {
				t.Errorf("log advises git stash pop (%q), which takes the top of a stack every working copy shares", buf.String())
			}
			if len(tt.wantErr) > 0 {
				if err == nil {
					t.Fatal("expected ship error, got nil")
				}
				for _, want := range tt.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error = %q, want it to contain %q", err, want)
					}
				}
				if parent := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD^"); parent != before {
					t.Errorf("HEAD^ = %s, want the pre-ship %s — the branch did not come back", parent, before)
				}
				if n := remoteCount(t, f, "main"); n != remoteBefore {
					t.Errorf("origin main holds %d commits, want the pre-ship %d", n, remoteBefore)
				}
				return
			}
			if err != nil {
				t.Fatalf("ship error = %v", err)
			}
			want := swept(vcs.Git, "f.txt") + shipCommitted(t, f, vcs.Git)
			if tt.rebased > 0 {
				want += fmt.Sprintf(" · rebased %d commit(s) onto %s", tt.rebased, tt.branch)
			}
			want += fmt.Sprintf(" · pushed %s → %s", tt.branch, tt.remote)
			if got != want {
				t.Errorf("summary = %q, want %q", got, want)
			}
			bare := gitAt(t, f.Env(), f.Dir, "remote", "get-url", tt.remote)
			pushed := gitAt(t, f.Env(), f.Dir, "--git-dir="+bare, "rev-parse", "refs/heads/"+tt.branch)
			if head := shipHead(t, f); pushed != head {
				t.Errorf("%s/%s = %s, want the shipped HEAD %s", tt.remote, tt.branch, pushed, head)
			}
			if pushed == before {
				t.Errorf("%s/%s still sits at the pre-ship %s", tt.remote, tt.branch, before)
			}
		})
	}
}

// TestShipGitRebaseNamesWorkItCannotPutBack pins the contract for work a ship
// deliberately left behind: a path-scoped ship leaves every other file in the
// tree, the rebase has to move it, and a restore that will not apply names the
// commit holding it and the files in it.
func TestShipGitRebaseNamesWorkItCannotPutBack(t *testing.T) {
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
	writeShipFile(t, f.Dir, "b.txt", "base\n")
	mustRun(t, f.Env(), f.Dir, "git", "add", "b.txt")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qm", "add b")
	mustRun(t, f.Env(), f.Dir, "git", "push", "-q", "origin", "main")
	shipDivergeRemote(t, f, "main", "b.txt", "upstream\n")
	writeShipFile(t, f.Dir, "b.txt", "mine\n")
	shipResetLog(t, f)
	buf := captureSlog(t)

	_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch", "f.txt")
	if err == nil {
		t.Fatal("ship succeeded over work it could not put back, want a refusal")
	}
	for _, want := range []string{"b.txt", "does not apply to the rebased branch", "git stash apply", "never git stash pop"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to name %q", err, want)
		}
	}
	if strings.Contains(buf.String(), "git stash pop") {
		t.Errorf("log advises git stash pop: %q", buf.String())
	}
	if list := gitAt(t, f.Env(), f.Dir, "stash", "list"); list != "" {
		t.Errorf("stash list = %q, want nothing left on the stack every working copy shares", list)
	}
	sha := regexp.MustCompile(`[0-9a-f]{40}`).FindString(err.Error())
	if sha == "" {
		t.Fatalf("error = %q, want it to name the commit holding the work", err)
	}
	if files := gitAt(t, f.Env(), f.Dir, "stash", "show", "--name-only", sha); !strings.Contains(files, "b.txt") {
		t.Errorf("%s holds %q, want the work it was keeping", sha, files)
	}
}

// TestPushArgvLeavesUnseenRemoteTipsUnfetched pushes from a blob:none partial
// clone that follows tags by config while origin carries a branch tip the
// clone never fetched. A push that resolves that tip lazily fetches its whole
// history, one fetch per unseen branch.
func TestPushArgvLeavesUnseenRemoteTipsUnfetched(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	seed := filepath.Join(root, "seed")
	clone := filepath.Join(root, "clone")
	env := []string{"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"}
	commit := func(dir, msg string) {
		writeShipFile(t, dir, "f.txt", msg+"\n")
		mustRun(t, env, dir, "git", "add", "f.txt")
		mustRun(t, env, dir, "git", "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", msg)
	}
	mustRun(t, env, root, "git", "init", "-q", "--bare", "--initial-branch=main", origin)
	mustRun(t, env, origin, "git", "config", "uploadpack.allowFilter", "true")
	mustRun(t, env, root, "git", "init", "-q", "--initial-branch=main", seed)
	commit(seed, "base")
	mustRun(t, env, seed, "git", "push", "-q", origin, "main")
	mustRun(t, env, root, "git", "clone", "-q", "--filter=blob:none", "file://"+origin, clone)
	mustRun(t, env, clone, "git", "config", "push.followTags", "true")
	mustRun(t, env, seed, "git", "switch", "-qc", "other")
	commit(seed, "unseen")
	mustRun(t, env, seed, "git", "push", "-q", origin, "other")
	unseen := gitAt(t, env, seed, "rev-parse", "HEAD")
	commit(clone, "mine")

	mustRun(t, env, clone, "git", pushArgv("origin", "main")...)

	check := exec.Command("git", "cat-file", "-e", unseen) //nolint:gosec // fixed argv over a sha the test made
	check.Dir = clone
	check.Env = append(append(os.Environ(), env...), "GIT_NO_LAZY_FETCH=1")
	if check.Run() == nil {
		t.Errorf("push fetched %s, a remote tip it never needed", unseen)
	}
}

// TestShipGitPushRetry covers the git lane against a remote that advances
// mid-ship: a rejected push re-fetches, rebases onto the tip that beat it, and
// pushes again, while a hook decline, a conflicting replay, and an amend are
// each terminal on the first refusal.
func TestShipGitPushRetry(t *testing.T) {
	t.Parallel()
	plan := [][]string{
		{"git", "branch", "--show-current"},
		gitTrunkArgv,
		{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
		{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
		{"git", "add", "-A", "--verbose", "--", ":/"},
		{"git", "commit", "-m", "fix: frobnicate"},
		{"git", "branch", "--show-current"},
		{"git", "log", "-1", "--format=%h%x00%s"},
		{"git", "config", "--get", "branch.main.remote"},
	}
	remoteRef := "refs/remotes/origin/main"
	attempt := [][]string{
		{"git", "ls-remote", "--heads", "origin", "refs/heads/main"},
		gitForEachRefStdinArgv,
		{"git", "merge-base", "--is-ancestor", remoteRef, "HEAD"},
		{"git", "push", "--no-follow-tags", "--quiet", "--no-thin", "origin", "main"},
	}
	rebasingAttempt := [][]string{
		{"git", "ls-remote", "--heads", "origin", "refs/heads/main"},
		gitForEachRefStdinArgv,
		{"git", "rev-parse", "--path-format=absolute", "--git-path", "objects"},
		shipFetchArgv("origin", "main"),
		{"git", "merge-base", "--is-ancestor", remoteRef, "HEAD"},
		rewriteProbe("main"),
		{"git", "rev-parse", "--path-format=absolute", "--git-path", "rebase-merge"},
		{"git", "rev-parse", "--path-format=absolute", "--git-path", "rebase-apply"},
		{"git", "rev-list", "--count", remoteRef + "..HEAD"},
		{"git", "diff", "--name-only", "HEAD"},
		replayPromisorArgv,
		{"git", "rebase", remoteRef},
		{"git", "push", "--no-follow-tags", "--quiet", "--no-thin", "origin", "main"},
	}
	describe := []string{"git", "log", "-1", "--format=%h%x00%s"}
	tests := []struct {
		name        string
		args        []string
		build       func(t *testing.T, f *vcstest.Fixture)
		want        [][]string
		rebased     int
		remoteCount int
		wantErr     []string
	}{
		{
			name: "rejected push refetches and lands",
			build: func(t *testing.T, f *vcstest.Fixture) {
				shipRaceRemote(t, f, "git", "push*", "u.txt", 1)
			},
			rebased:     1,
			remoteCount: 3,
			want:        slices.Concat(plan, attempt, rebasingAttempt, [][]string{gitRecordPushArgv, describe}),
		},
		{
			name: "retries exhausted names the remedy",
			build: func(t *testing.T, f *vcstest.Fixture) {
				shipRaceRemote(t, f, "git", "push*", "u.txt", 3)
			},
			remoteCount: 4,
			want:        slices.Concat(plan, attempt, rebasingAttempt, rebasingAttempt),
			wantErr:     []string{"rejected 3 times", "git fetch origin && git rebase --autostash origin/main && git push", "non-fast-forward"},
		},
		{
			name: "conflict during retry rebase is terminal",
			build: func(t *testing.T, f *vcstest.Fixture) {
				shipRaceRemote(t, f, "git", "push*", "f.txt", 1)
			},
			remoteCount: 2,
			want: slices.Concat(plan, attempt, [][]string{
				{"git", "ls-remote", "--heads", "origin", "refs/heads/main"},
				gitForEachRefStdinArgv,
				{"git", "rev-parse", "--path-format=absolute", "--git-path", "objects"},
				shipFetchArgv("origin", "main"),
				{"git", "merge-base", "--is-ancestor", remoteRef, "HEAD"},
				rewriteProbe("main"),
				{"git", "rev-parse", "--path-format=absolute", "--git-path", "rebase-merge"},
				{"git", "rev-parse", "--path-format=absolute", "--git-path", "rebase-apply"},
				{"git", "rev-list", "--count", remoteRef + "..HEAD"},
				{"git", "diff", "--name-only", "HEAD"},
				replayPromisorArgv,
				{"git", "rebase", remoteRef},
				{"git", "rev-parse", "--verify", "--quiet", "REBASE_HEAD"},
				{"git", "diff", "--name-only", "--diff-filter=U"},
				{"git", "rebase", "--abort"},
			}),
			wantErr: []string{"rebase onto origin/main conflicts", "f.txt"},
		},
		{
			// The amend push never fetches, so the upstream commit the remote moved
			// to is one this branch never held, and no lease is offered over it.
			name: "amend over a foreign head never fetches or retries",
			args: []string{"--amend"},
			build: func(t *testing.T, f *vcstest.Fixture) {
				shipAmendable(t, f, vcs.Git)
				mustRun(t, f.Env(), f.Dir, "git", "push", "-q", "origin", "main")
				shipDivergeRemote(t, f, "main", "u.txt", "upstream\n")
			},
			remoteCount: 3,
			want: [][]string{
				{"git", "branch", "--show-current"},
				gitTrunkArgv,
				{"git", "rev-parse", "HEAD"},
				{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
				{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
				{"git", "add", "-A", "--verbose", "--", ":/"},
				{"git", "commit", "--amend", "-m", "fix: frobnicate"},
				{"git", "branch", "--show-current"},
				{"git", "log", "-1", "--format=%h%x00%s"},
				{"git", "config", "--get", "branch.main.remote"},
				{"git", "push", "--no-follow-tags", "--quiet", "--no-thin", "origin", "main"},
				{"git", "ls-remote", "--heads", "origin", "refs/heads/main"},
				{"git", "cat-file", "-e", "@UPSTREAM^{commit}"},
			},
			wantErr: []string{"built on the commit you amended"},
		},
		{
			name: "hook decline does not retry",
			build: func(t *testing.T, f *vcstest.Fixture) {
				shipDeclineRemote(t, f)
			},
			remoteCount: 1,
			want:        slices.Concat(plan, attempt),
			wantErr:     []string{"ship: git push:", "pre-receive hook declined"},
		},
		{
			name: "both attempts rebase reports the count once",
			build: func(t *testing.T, f *vcstest.Fixture) {
				shipDivergeRemote(t, f, "main", "u.txt", "upstream\n")
				shipRaceRemote(t, f, "git", "push*", "r.txt", 1)
			},
			rebased:     1,
			remoteCount: 4,
			want:        slices.Concat(plan, rebasingAttempt, rebasingAttempt, [][]string{gitRecordPushArgv, describe}),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
			tt.build(t, f)
			before := shipHead(t, f)
			shipResetLog(t, f)

			got, err := runShipCmd(f.Context(), t, append([]string{"-m", "fix: frobnicate", "--no-watch"}, tt.args...)...)
			upstream := gitAt(t, f.Env(), f.Dir, "--git-dir="+f.RemoteDir, "rev-parse", "refs/heads/main")
			want := make([][]string, len(tt.want))
			for i, argv := range tt.want {
				want[i] = make([]string, len(argv))
				for j, arg := range argv {
					want[i][j] = strings.ReplaceAll(arg, "@UPSTREAM", upstream)
				}
			}
			assertInvocations(t, collapseRewriteProbes(vcstest.Invocations(t, f.ArgvLog)), want)
			if n := remoteCount(t, f, "main"); n != tt.remoteCount {
				t.Errorf("origin main holds %d commits, want %d", n, tt.remoteCount)
			}
			if len(tt.wantErr) > 0 {
				if err == nil {
					t.Fatal("expected ship error, got nil")
				}
				for _, want := range tt.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error = %q, want it to contain %q", err, want)
					}
				}
				if tip := gitAt(t, f.Env(), f.Dir, "--git-dir="+f.RemoteDir, "log", "-1", "--format=%s"); tip == "fix: frobnicate" {
					t.Error("origin main carries the refused commit")
				}
				return
			}
			if err != nil {
				t.Fatalf("ship error = %v", err)
			}
			summary := swept(vcs.Git, "f.txt") + shipCommitted(t, f, vcs.Git) +
				fmt.Sprintf(" · rebased %d commit(s) onto main · pushed main → origin", tt.rebased)
			if got != summary {
				t.Errorf("summary = %q, want %q", got, summary)
			}
			pushed := gitAt(t, f.Env(), f.Dir, "--git-dir="+f.RemoteDir, "rev-parse", "refs/heads/main")
			if head := shipHead(t, f); pushed != head {
				t.Errorf("origin main = %s, want the shipped HEAD %s", pushed, head)
			}
			if pushed == before {
				t.Errorf("origin main still sits at the pre-ship %s", before)
			}
		})
	}
}

// TestGitPushRejectedClassifies proves the retry veto reads git's per-ref reason
// tokens: a push that mixes a non-fast-forward ref with a hook-declined one is
// terminal, however the two lines are ordered. The bytes are one real git push's.
func TestGitPushRejectedClassifies(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote(), vcstest.Branch("feature"))
	writeShipFile(t, f.Dir, "g.txt", "feature\n")
	mustRun(t, f.Env(), f.Dir, "git", "add", "-A")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qm", "feature")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "main")
	writeShipFile(t, f.Dir, "f.txt", "mine\n")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qam", "mine")
	shipDivergeRemote(t, f, "main", "u.txt", "upstream\n")
	writeShipExecutable(t, filepath.Join(f.RemoteDir, "hooks"), "update",
		"#!/bin/sh\ntest \"$1\" != refs/heads/feature\n")

	mustRun(t, f.Env(), f.Dir, "git", "fetch", "-q", "origin")

	lone, err := combinedRun(t, f.Env(), f.Dir, "git", "push", "origin", "main")
	if err == nil {
		t.Fatalf("git push succeeded, want main refused:\n%s", lone)
	}
	if !strings.Contains(lone, "(non-fast-forward)") {
		t.Fatalf("git push output carries no (non-fast-forward):\n%s", lone)
	}
	if !gitPushRejected(errors.New(lone)) {
		t.Errorf("gitPushRejected = false for a lone non-fast-forward rejection:\n%s", lone)
	}

	mixed, err := combinedRun(t, f.Env(), f.Dir, "git", "push", "origin", "main", "feature")
	if err == nil {
		t.Fatalf("git push succeeded, want both refs refused:\n%s", mixed)
	}
	if !strings.Contains(mixed, "[remote rejected]") {
		t.Fatalf("git push output carries no [remote rejected]:\n%s", mixed)
	}
	if gitPushRejected(errors.New(mixed)) {
		t.Errorf("gitPushRejected = true for a push carrying a remote rejection:\n%s", mixed)
	}
}

// TestShipNoWatchSkipsCI proves --no-watch still lands the whole jj lane: the
// commit is cut, the trunk bookmark moves onto it, and the bare origin gains
// the commit — with no gh call to confirm anything afterwards.
func TestShipNoWatchSkipsCI(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	before := remoteCount(t, f, "main")

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
		if inv[0] == "gh" {
			t.Errorf("--no-watch must reach no gh call, got %v", inv)
		}
	}
	head := strings.TrimSpace(mustRun(t, f.Env(), f.Dir, "jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", "commit_id.short()"))
	if want := fmt.Sprintf(`committed %s "fix: frobnicate" · pushed main → origin`, head); got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if after := remoteCount(t, f, "main"); after != before+1 {
		t.Errorf("remote main count = %d, want %d", after, before+1)
	}
	if subject := gitAt(t, f.Env(), f.Dir, "--git-dir="+f.RemoteDir, "log", "-1", "--format=%s", "main"); subject != "fix: frobnicate" {
		t.Errorf("remote main tip = %q, want the shipped commit", subject)
	}
}

func TestShipCIStates(t *testing.T) {
	tests := []struct {
		name     string
		withGh   bool
		runList  string
		viewJSON string
		ci       string
		wantErr  bool
	}{
		{
			name:   "gh missing",
			withGh: false,
			ci:     "gh-missing",
		},
		{
			name:    "no run",
			withGh:  true,
			runList: "[]",
			ci:      "no-run",
		},
		{
			name:     "failure",
			withGh:   true,
			runList:  fakeRunListJSON,
			viewJSON: ghStdout(t, "run-view-failed"),
			ci:       "failure",
			wantErr:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
			if tt.withGh {
				writeShipGH(t, f)
			} else {
				f.OnlyShimPATH(t)
				t.Setenv("PATH", f.PATH())
				if path, err := exec.LookPath("gh"); err == nil {
					t.Fatalf("gh resolved to %s; this row must run with none on PATH", path)
				}
			}
			if tt.runList != "" {
				t.Setenv("GH_RUN_LIST_JSON", tt.runList)
			}
			if tt.viewJSON != "" {
				t.Setenv("GH_RUN_VIEW_JSON", tt.viewJSON)
			}
			shipCIPollInterval = 0

			got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate")
			if tt.wantErr && err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error = %v", err)
			}
			if want := shipCommitted(t, f, vcs.JJ) + " · pushed main → origin · CI " + tt.ci; got != want {
				t.Errorf("summary = %q, want %q", got, want)
			}
			for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
				if len(inv) >= 3 && inv[0] == "gh" && inv[1] == "run" && inv[2] == "watch" {
					t.Errorf("ship spawned %v; it waits in-process", inv)
				}
			}
			if n := remoteCount(t, f, "main"); n != 2 {
				t.Errorf("origin main holds %d commits, want the pushed one on top of init", n)
			}
		})
	}
}

func TestShipCINoRunWithWorkflowIsUnconfirmed(t *testing.T) {
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	writeShipGH(t, f)
	writeShipFile(t, f.Dir, filepath.Join(".github", "workflows", "ci.yml"), "name: ci\n")
	t.Setenv("GH_RUN_LIST_JSON", "[]")
	shipCIPollInterval = 0

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate")
	if err == nil {
		t.Fatal("expected error when workflows exist but no run was registered")
	}
	if want := "· CI unconfirmed"; !strings.Contains(got, want) {
		t.Errorf("summary = %q, want it to contain %q", got, want)
	}
	for _, want := range []string{"no CI run was registered", "paths-filtered", "dispatch-only", "on: workflow_dispatch", "gh run list --commit " + shipHead(t, f)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err, want)
		}
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want the push an unconfirmed CI must not undo", n)
	}
}

func TestShipHeadSHAFailurePrintsCommitPushSummary(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	writeShipGH(t, f)
	shipJJFails(t, f, "*commit_id")

	out, _, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate")
	if err == nil {
		t.Fatal("expected head SHA error, got nil")
	}
	if want := "committed "; !strings.HasPrefix(out, want) {
		t.Errorf("output = %q, want it to open with the commit segment", out)
	}
	if want := " · pushed main → origin\n"; !strings.HasSuffix(out, want) {
		t.Errorf("output = %q, want it to end at the push segment", out)
	}
	if strings.Contains(out, "CI ") {
		t.Errorf("head SHA failure must not print a CI segment, got %q", out)
	}
	if !strings.Contains(err.Error(), "jj log commit_id") {
		t.Errorf("error = %v, want jj log commit_id failure", err)
	}
	for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
		if inv[0] == "gh" {
			t.Errorf("head SHA failure must stop before gh, got invocation %v", inv)
		}
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want the push that landed before the read failed", n)
	}
}

func TestJJExactPattern(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "main", `exact:"main"`},
		{"slash", "someone/probe", `exact:"someone/probe"`},
		{"at sign", "foo@bar", `exact:"foo@bar"`},
		{"double quote", `has"quote`, `exact:"has\"quote"`},
		{"backslash", `back\slash`, `exact:"back\\slash"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := vcs.JJExactPattern(tt.in); got != tt.want {
				t.Errorf("vcs.JJExactPattern(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// TestJJRevsetsParseLive pins every revset ship builds to the grammar jj
// actually parses. Go's %q spells a rune it considers unprintable as \a, \b,
// \f, \v, \u, or \U, and jj 0.43's revset parser accepts none of those — while
// git happily allows several of them in a ref name, so a bookmark carrying one
// turned every revset built for it into a syntax error.
func TestJJRevsetsParseLive(t *testing.T) {
	requireLiveVCS(t, "git", "jj")
	dir := setupLiveJJRepo(t, "a\n", "b\n")
	// jj's own bookmark-name parser refuses a non-breaking space, so the branch
	// enters through git and jj imports it on the next command.
	const branch = "feat\u00a0x"
	mustRun(t, nil, dir, "git", "branch", branch)
	head := strings.TrimSpace(mustRun(t, nil, dir, "jj", "log", "-r", "@-", "-T", "commit_id.short()", "--no-graph"))

	tests := []struct {
		name   string
		revset string
		want   string
	}{
		{"bookmarks", jjBookmarksRevset(branch), head},
		{"ancestor", jjAncestorRevset(branch), head},
		{"stack", jjStackRevset(branch), ""},
		{"conflict", jjConflictRevset(branch), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := strings.TrimSpace(mustRun(t, nil, dir, "jj", "log", "-r", tt.revset, "-T", "commit_id.short()", "--no-graph"))
			if got != tt.want {
				t.Errorf("jj log -r %s = %q, want %q", tt.revset, got, tt.want)
			}
		})
	}
}

// TestGitIsAncestorPrefix pins the caller's own prefix onto the ancestry error:
// restack shares the helper, and a hardcoded one reads "restack: … : ship: …".
// TestGitIsAncestorPrefix pins the caller's own prefix onto the ancestry error:
// restack shares the helper, and a hardcoded one reads "restack: … : ship: …".
// git answers a ref no repository holds with a fatal at exit 128.
func TestGitIsAncestorPrefix(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote())
	for _, prefix := range []string{"ship", "restack"} {
		t.Run(prefix, func(t *testing.T) {
			shipResetLog(t, f)

			_, err := gitIsAncestor(f.Context(), render.Dir(f.Dir), prefix, "refs/heads/no-such-ref", "HEAD")
			want := prefix + ": git merge-base --is-ancestor: exit 128: fatal: Not a valid object name refs/heads/no-such-ref"
			if err == nil || err.Error() != want {
				t.Fatalf("gitIsAncestor error = %v, want %q", err, want)
			}
			assertInvocations(t, vcstest.Invocations(t, f.ArgvLog), [][]string{
				{"git", "merge-base", "--is-ancestor", "refs/heads/no-such-ref", "HEAD"},
			})
		})
	}
}

// TestShipJJRebase covers the jj lane's fetch-rebase-move-push sequence: an
// untracked counterpart is tracked before the fetch that needs it, a divergence
// is replayed and the bookmark advanced only after, and every refusal past the
// commit leaves the bookmark where the fetch found it.
func TestShipJJRebase(t *testing.T) {
	t.Parallel()
	stack := func(target string) []string {
		return []string{"jj", "--ignore-working-copy", "log", "-r", jjBookmarksRevset(target), "--no-graph", "-T", jjStackLineTemplate}
	}
	ancestors := func(target string) []string {
		return []string{"jj", "--ignore-working-copy", "log", "-r", jjAncestorRevset(target), "--no-graph", "-T", jjBookmarkTemplate}
	}
	stackRevset := func(target string) []string {
		return []string{"jj", "--ignore-working-copy", "log", "-r", jjStackRevset(target), "--no-graph", "-T", jjStackLineTemplate}
	}
	conflicts := func(target string) []string {
		return []string{"jj", "--ignore-working-copy", "log", "-r", jjConflictRevset(target), "--no-graph", "-T", jjStackLineTemplate}
	}
	describe := []string{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate}
	opLog := []string{"jj", "--ignore-working-copy", "op", "log", "-n", "1", "--no-graph", "-T", jjOpIDTemplate}
	fetch := []string{"jj", "git", "fetch"}
	revert := []string{"jj", "op", "revert", shipOpIDMark}
	prologue := func(target string) [][]string {
		return slices.Concat(jjPlanArgv(), [][]string{
			stack(target),
			{"jj", "diff", "--name-only"},
			{"jj", "commit", "-m", "fix: frobnicate"},
			describe,
			{"jj", "bookmark", "list", vcs.JJExactPattern(target), "--all-remotes", "-T", jjRemoteBookmarkTemplate},
		})
	}
	advance := func(target string) [][]string {
		return [][]string{
			{"jj", "bookmark", "move", vcs.JJExactPattern(target), "--to", "@-"},
			opLog,
			{"jj", "git", "push", "--bookmark", vcs.JJExactPattern(target)},
		}
	}
	unrewritten := func(target, remote string) [][]string {
		return [][]string{
			{"jj", "--ignore-working-copy", "config", "get", "git.push"},
			{"jj", "--ignore-working-copy", "log", "-r", jjRewrittenRevset(target, remote), "--no-graph", "-T", jjStackLineTemplate},
		}
	}
	plainAttempt := func(target string) [][]string {
		return slices.Concat([][]string{fetch, stack(target), ancestors(target)}, unrewritten(target, "origin"), advance(target))
	}
	replay := func(target string) [][]string {
		return [][]string{
			stackRevset(target),
			{"jj", "rebase", "-b", "@-", "--destination", jjBookmarksRevset(target)},
			opLog,
			conflicts(target),
		}
	}
	rebasingAttempt := func(target string) [][]string {
		return slices.Concat([][]string{fetch, stack(target), ancestors(target)}, replay(target), unrewritten(target, "origin"), advance(target))
	}

	tests := []struct {
		name    string
		args    []string
		opts    []vcstest.Opt
		build   func(t *testing.T, f *vcstest.Fixture)
		target  string
		pushed  string
		want    [][]string
		rebased int
		wantErr []string
	}{
		{
			name:  "untracked trunk auto-tracks before fetch then pushes",
			build: func(t *testing.T, f *vcstest.Fixture) { shipJJRemotes(t, f, "", "backup") },
			want: slices.Concat(prologue("main"), [][]string{
				{"jj", "bookmark", "track", vcs.JJExactPattern("main"), "--remote=origin"},
			}, plainAttempt("main")),
		},
		{
			// The trunk's counterpart is untracked on a non-origin remote while
			// main@origin is tracked: ship tracks the remote the untracked
			// counterpart actually sits on, not a hard-coded origin.
			name:  "untracked counterpart on a non-origin remote tracks that remote",
			build: func(t *testing.T, f *vcstest.Fixture) { shipJJRemotes(t, f, "", "origin") },
			want: slices.Concat(prologue("main"), [][]string{
				{"jj", "bookmark", "track", vcs.JJExactPattern("main"), "--remote=backup"},
			}, plainAttempt("main")),
		},
		{
			// Two remotes carry an untracked counterpart, so ship breaks the tie on
			// the remote jj git push targets — the git.push config setting.
			name:   "multiple untracked counterparts track the push target",
			pushed: "backup",
			build:  func(t *testing.T, f *vcstest.Fixture) { shipJJRemotes(t, f, "backup") },
			want: slices.Concat(prologue("main"), [][]string{
				{"jj", "--ignore-working-copy", "config", "get", "git.push"},
				{"jj", "bookmark", "track", vcs.JJExactPattern("main"), "--remote=backup"},
				fetch, stack("main"), ancestors("main"),
			}, unrewritten("main", "backup"), advance("main")),
		},
		{
			name: "diverged trunk rebases",
			opts: []vcstest.Opt{vcstest.Remote()},
			build: func(t *testing.T, f *vcstest.Fixture) {
				shipDivergeRemote(t, f, "main", "u.txt", "upstream\n")
			},
			rebased: 1,
			want:    slices.Concat(prologue("main"), rebasingAttempt("main"), [][]string{describe}),
		},
		{
			name: "diverged --bookmark rebases",
			args: []string{"--bookmark", "someone/probe"},
			opts: []vcstest.Opt{vcstest.Remote()},
			build: func(t *testing.T, f *vcstest.Fixture) {
				mustRun(t, f.Env(), f.Dir, "jj", "bookmark", "create", "someone/probe", "-r", "@-")
				mustRun(t, f.Env(), f.Dir, "jj", "git", "push", "--bookmark", "someone/probe")
				shipDivergeRemote(t, f, "someone/probe", "u.txt", "upstream\n")
			},
			target:  "someone/probe",
			rebased: 1,
			want: slices.Concat(prologue("someone/probe"), rebasingAttempt("someone/probe"),
				[][]string{describe}),
		},
		{
			name: "rewritten published bookmark refuses",
			args: []string{"--bookmark", "someone/probe"},
			opts: []vcstest.Opt{vcstest.Remote()},
			build: func(t *testing.T, f *vcstest.Fixture) {
				mustRun(t, f.Env(), f.Dir, "jj", "commit", "-m", "probe work")
				mustRun(t, f.Env(), f.Dir, "jj", "bookmark", "create", "someone/probe", "-r", "@-")
				mustRun(t, f.Env(), f.Dir, "jj", "git", "push", "--bookmark", "someone/probe")
				mustRun(t, f.Env(), f.Dir, "jj", "describe", "-r", "@-", "-m", "probe work reworded")
				writeShipFile(t, f.Dir, "g.txt", "more\n")
			},
			target: "someone/probe",
			want: slices.Concat(prologue("someone/probe"), [][]string{fetch, stack("someone/probe"), ancestors("someone/probe")},
				unrewritten("someone/probe", "origin")),
			wantErr: []string{"@- no longer holds someone/probe@origin", "probe work", "jj git push --bookmark"},
		},
		{
			name:    "conflicted target refuses",
			opts:    []vcstest.Opt{vcstest.Remote(), vcstest.ConflictedBookmark()},
			target:  "feat",
			want:    append(jjPlanArgv(), stack("feat")),
			wantErr: []string{`bookmark "feat" is conflicted (2 heads)`, "resolve it"},
		},
		{
			name: "conflicted rebase rolls back",
			opts: []vcstest.Opt{vcstest.Remote()},
			build: func(t *testing.T, f *vcstest.Fixture) {
				shipDivergeRemote(t, f, "main", "f.txt", "upstream\n")
			},
			want: slices.Concat(prologue("main"), [][]string{fetch, stack("main"), ancestors("main")},
				replay("main"), [][]string{revert}),
			wantErr: []string{`rebase onto "main" conflicts in 2 commit(s)`, "rolled back"},
		},
		{
			name: "conflict check failure rolls back",
			opts: []vcstest.Opt{vcstest.Remote()},
			build: func(t *testing.T, f *vcstest.Fixture) {
				shipDivergeRemote(t, f, "main", "u.txt", "upstream\n")
				shipJJFails(t, f, `*"conflicts()"*`)
			},
			want: slices.Concat(prologue("main"), [][]string{fetch, stack("main"), ancestors("main")},
				replay("main"), [][]string{revert}),
			wantErr: []string{`conflict check after rebase onto "main" failed (rebase rolled back)`},
		},
		{
			// Someone else pushed this very commit and one more on top, so the
			// stack the rebase would replay is empty.
			name:  "already landed refuses",
			opts:  []vcstest.Opt{vcstest.Remote()},
			build: shipRaceLanded,
			want: slices.Concat(prologue("main"),
				[][]string{fetch, stack("main"), ancestors("main"), stackRevset("main")}),
			wantErr: []string{"already landed", "refusing to move the bookmark backwards"},
		},
		{
			name: "fetch failure is fatal",
			opts: []vcstest.Opt{vcstest.Remote()},
			build: func(t *testing.T, f *vcstest.Fixture) {
				mustRun(t, f.Env(), f.Dir, "git", "remote", "set-url", "origin", filepath.Join(t.TempDir(), "absent.git"))
			},
			want:    slices.Concat(prologue("main"), [][]string{fetch}),
			wantErr: []string{"ship: jj git fetch", "Could not find repository"},
		},
		{
			name: "rejected push restores and lands",
			opts: []vcstest.Opt{vcstest.Remote()},
			build: func(t *testing.T, f *vcstest.Fixture) {
				shipRaceRemote(t, f, "jj", `"git push"*`, "u.txt", 1)
			},
			rebased: 1,
			want: slices.Concat(prologue("main"), plainAttempt("main"), [][]string{revert},
				rebasingAttempt("main"), [][]string{describe}),
		},
		{
			name: "retries exhausted restores last state",
			opts: []vcstest.Opt{vcstest.Remote()},
			build: func(t *testing.T, f *vcstest.Fixture) {
				shipRaceRemote(t, f, "jj", `"git push"*`, "u.txt", 3)
			},
			want: slices.Concat(prologue("main"), plainAttempt("main"), [][]string{revert},
				rebasingAttempt("main"), [][]string{revert},
				rebasingAttempt("main"), [][]string{revert}),
			wantErr: []string{"rejected 3 times", "jj git fetch && jj rebase -b @-", "unexpectedly moved"},
		},
		{
			name: "amend rejection refuses",
			args: []string{"--amend"},
			opts: []vcstest.Opt{vcstest.Remote()},
			build: func(t *testing.T, f *vcstest.Fixture) {
				shipAmendable(t, f, vcs.JJ)
				shipRaceRemote(t, f, "jj", `"git push"*`, "u.txt", 1)
			},
			want: slices.Concat(jjPlanArgv(), [][]string{
				stack("main"),
				{"jj", "squash", "-m", "fix: frobnicate"},
				describe,
				{"jj", "bookmark", "list", vcs.JJExactPattern("main"), "--all-remotes", "-T", jjRemoteBookmarkTemplate},
				fetch, stack("main"), ancestors("main"),
			}, advance("main"), [][]string{revert}),
			wantErr: []string{"not force-retrying over their work"},
		},
		{
			name:    "permission failure passes through",
			opts:    []vcstest.Opt{vcstest.Remote()},
			build:   shipDeclineRemote,
			want:    slices.Concat(prologue("main"), plainAttempt("main")),
			wantErr: []string{"ship: jj git push:", "pre-receive hook declined"},
		},
		{
			name: "conflict during retry rebase rolls back",
			opts: []vcstest.Opt{vcstest.Remote()},
			build: func(t *testing.T, f *vcstest.Fixture) {
				shipRaceRemote(t, f, "jj", `"git push"*`, "f.txt", 1)
			},
			want: slices.Concat(prologue("main"), plainAttempt("main"), [][]string{revert},
				[][]string{fetch, stack("main"), ancestors("main")}, replay("main"), [][]string{revert}),
			wantErr: []string{`rebase onto "main" conflicts`, "rolled back"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := shipRepo(t, append([]vcstest.Opt{vcstest.JJ(), vcstest.Dirty()}, tt.opts...)...)
			if tt.build != nil {
				tt.build(t, f)
			}
			shipResetLog(t, f)

			got, err := runShipCmd(f.Context(), t, append([]string{"-m", "fix: frobnicate", "--no-watch"}, tt.args...)...)
			assertInvocations(t, shipMaskOpIDs(vcstest.Invocations(t, f.ArgvLog)), tt.want)
			target, remote := "main", "origin"
			if tt.target != "" {
				target = tt.target
			}
			if tt.pushed != "" {
				remote = tt.pushed
			}
			if len(tt.wantErr) > 0 {
				if err == nil {
					t.Fatal("expected ship error, got nil")
				}
				for _, want := range tt.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error = %q, want it to contain %q", err, want)
					}
				}
				if tip := shipRemoteTip(t, f, remote, target); tip == jjRevID(t, f.Env(), f.Dir, "@-") {
					t.Errorf("%s %s carries the commit ship refused to land", remote, target)
				}
				return
			}
			if err != nil {
				t.Fatalf("ship error = %v", err)
			}
			want := shipCommitted(t, f, vcs.JJ)
			if tt.rebased > 0 {
				want += fmt.Sprintf(" · rebased %d commit(s) onto %s", tt.rebased, target)
			}
			want += fmt.Sprintf(" · pushed %s → origin", target)
			if got != want {
				t.Errorf("summary = %q, want %q", got, want)
			}
			if tip, at := shipRemoteTip(t, f, remote, target), jjRevID(t, f.Env(), f.Dir, "@-"); tip != at {
				t.Errorf("%s %s = %s, want the shipped commit %s", remote, target, tip, at)
			}
		})
	}
}

// TestShipJJPushRevertTargetsBookmarkMove proves a rejected push undoes only
// the bookmark move: the first attempt rebases and then moves, and the
// operation the rollback names is the move, so the rebase survives to be
// replayed onto the tip that beat it.
func TestShipJJPushRevertTargetsBookmarkMove(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	shipDivergeRemote(t, f, "main", "u.txt", "upstream\n")
	shipRaceRemote(t, f, "jj", `"git push"*`, "u.txt", 1)
	shipResetLog(t, f)

	if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	reverted := shipRevertedOps(vcstest.Invocations(t, f.ArgvLog))
	if len(reverted) != 1 {
		t.Fatalf("op revert targets = %v, want exactly the bookmark move", reverted)
	}
	if desc := shipOpDescription(t, f, reverted[0]); !strings.HasPrefix(desc, "point bookmark main to commit") {
		t.Errorf("reverted operation = %q, want the bookmark move", desc)
	}
	if tip, at := shipRemoteTip(t, f, "origin", "main"), jjRevID(t, f.Env(), f.Dir, "@-"); tip != at {
		t.Errorf("origin main = %s, want the replayed commit %s", tip, at)
	}
}

// TestShipJJPushRevertFailureIsTerminal proves a rollback that itself fails ends
// the ship where it stands: the manual revert is named and no second attempt
// fetches.
func TestShipJJPushRevertFailureIsTerminal(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	shipJJFails(t, f, `"op revert"*`)
	shipRaceRemote(t, f, "jj", `"git push"*`, "u.txt", 1)
	shipResetLog(t, f)

	_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
	if err == nil {
		t.Fatal("expected terminal error when op revert fails")
	}
	invocations := vcstest.Invocations(t, f.ArgvLog)
	reverted := shipRevertedOps(invocations)
	if len(reverted) != 1 {
		t.Fatalf("op revert targets = %v, want the one that failed", reverted)
	}
	if want := "jj op revert " + reverted[0]; !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want it to name %q", err, want)
	}
	fetches := 0
	for _, inv := range invocations {
		if len(inv) >= 3 && inv[0] == "jj" && inv[1] == "git" && inv[2] == "fetch" {
			fetches++
		}
	}
	if fetches != 1 {
		t.Errorf("jj git fetch count = %d, want 1 (a failed undo must not retry)", fetches)
	}
	if tip := shipRemoteTip(t, f, "origin", "main"); tip == jjRevID(t, f.Env(), f.Dir, "@-") {
		t.Error("origin main carries the commit the rejected push never landed")
	}
}

// TestShipJJRebasePreservesHookSummary proves the hook segment survives the
// rebase the push runs into: the report carries one hooks segment and one
// commit segment, not a second pass's copy of either.
func TestShipJJRebasePreservesHookSummary(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	shipHookRepo(t, f, vcs.JJ, 0, "", "f1.go")
	mustRun(t, f.Env(), f.Dir, "jj", "git", "push", "--bookmark", "main")
	shipDivergeRemote(t, f, "main", "u.txt", "upstream\n")
	shipResetLog(t, f)

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	want := "hooks ok · " + shipCommitted(t, f, vcs.JJ) + " · rebased 1 commit(s) onto main · pushed main → origin"
	if got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if count := strings.Count(got, "hooks ok"); count != 1 {
		t.Errorf("hooks segment count = %d, want 1 in %q", count, got)
	}
	if count := strings.Count(got, "committed "); count != 1 {
		t.Errorf("committed segment count = %d, want 1 in %q", count, got)
	}
	if tip, at := shipRemoteTip(t, f, "origin", "main"), jjRevID(t, f.Env(), f.Dir, "@-"); tip != at {
		t.Errorf("origin main = %s, want the rebased commit %s", tip, at)
	}
}

// TestShipJJNonTrunkBookmarkAppends proves the old "nearest bookmark is not
// trunk" refusal is gone: the answer it demanded was always the bookmark the
// working copy already sat on, so ship appends to it and names it in the report.
func TestShipJJNonTrunkBookmarkAppends(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	shipJJBookmarks(t, f, "someone/probe")

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := vcstest.Invocations(t, f.ArgvLog)
	if want := shipCommitted(t, f, vcs.JJ) + " · branch someone/probe · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	assertInvocations(t, invocations, append(
		jjPlanArgv(),
		[]string{"jj", "diff", "--name-only"},
		[]string{"jj", "commit", "-m", "fix: frobnicate"},
		[]string{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
		[]string{"jj", "bookmark", "move", vcs.JJExactPattern("someone/probe"), "--to", "@-"},
	))
	if got, want := jjRevID(t, f.Env(), f.Dir, `bookmarks(exact:"someone/probe")`), jjRevID(t, f.Env(), f.Dir, "@-"); got != want {
		t.Errorf("someone/probe = %s, want the commit at @- %s", got, want)
	}
	if got, want := jjRevID(t, f.Env(), f.Dir, `bookmarks(exact:"main")`), jjRevID(t, f.Env(), f.Dir, "@--"); got == want {
		t.Errorf("trunk main moved to %s, want it left behind", got)
	}
}

// TestShipJJNonTrunkBookmarkPushesItself proves the appended bookmark is the one
// pushed, not trunk.
func TestShipJJNonTrunkBookmarkPushesItself(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	shipJJBookmarks(t, f, "someone/probe")

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := vcstest.Invocations(t, f.ArgvLog)
	if want := shipCommitted(t, f, vcs.JJ) + " · pushed someone/probe → origin"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	for _, inv := range invocations {
		if inv[0] == "jj" && inv[1] == "git" && inv[2] == "push" && inv[len(inv)-1] != vcs.JJExactPattern("someone/probe") {
			t.Errorf("push argv = %v, want it to target %s", inv, vcs.JJExactPattern("someone/probe"))
		}
	}
	if n := remoteCount(t, f, "someone/probe"); n != 3 {
		t.Errorf("origin someone/probe holds %d commits, want init, wip, and the shipped one", n)
	}
	if n := remoteCount(t, f, "main"); n != 1 {
		t.Errorf("origin main holds %d commits, want the trunk left where it was", n)
	}
}

func TestShipJJMultipleNearestBookmarksFails(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	shipJJBookmarks(t, f, "feat-a", "feat-b")

	_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate")
	if err == nil {
		t.Fatal("expected error when several bookmarks are nearest, got nil")
	}
	if !strings.Contains(err.Error(), "multiple nearest bookmarks feat-a, feat-b (trunk main is not among them)") {
		t.Errorf("error = %v, want it to name every candidate and the trunk none of them is", err)
	}
	invocations := vcstest.Invocations(t, f.ArgvLog)
	assertInvocations(t, invocations, [][]string{
		{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
		{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
		{"git", "--git-dir", filepath.Join(f.Dir, ".git"), "config", "--bool", "core.bare"},
	})
	assertNoShipMutation(t, invocations)
	if subject := jjAt(t, f.Env(), f.Dir, "@-", "description.first_line()"); subject != "wip" {
		t.Errorf("@- = %q, want no commit cut", subject)
	}
}

func TestShipJJNearestBookmarksResolve(t *testing.T) {
	t.Parallel()
	t.Run("trunk among the candidates wins, and the report says so", func(t *testing.T) {
		f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
		shipJJBookmarks(t, f, "feat-a", "main", "feat-b")

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		if want := "bookmark main (trunk, chosen over feat-a, feat-b) · " + shipCommitted(t, f, vcs.JJ) + " · pushed main → origin"; got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		if n := remoteCount(t, f, "main"); n != 3 {
			t.Errorf("origin main holds %d commits, want init, wip, and the shipped one", n)
		}
	})

	t.Run("--branch naming a candidate picks it", func(t *testing.T) {
		f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
		shipJJBookmarks(t, f, "feat-a", "feat-b")

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch", "--branch", "feat-b")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		invocations := vcstest.Invocations(t, f.ArgvLog)
		if want := shipCommitted(t, f, vcs.JJ) + " · pushed feat-b → origin"; got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		for _, inv := range invocations {
			if inv[0] == "jj" && inv[1] == "git" && inv[2] == "push" && inv[len(inv)-1] != vcs.JJExactPattern("feat-b") {
				t.Errorf("push argv = %v, want it to target %s", inv, vcs.JJExactPattern("feat-b"))
			}
		}
		if n := remoteCount(t, f, "feat-b"); n != 3 {
			t.Errorf("origin feat-b holds %d commits, want init, wip, and the shipped one", n)
		}
		if gitBranchExists(t, f.Env(), f.RemoteDir, "feat-a") {
			t.Error("origin carries feat-a — the candidate --branch passed over was pushed")
		}
	})

	t.Run("--branch naming a bookmark elsewhere retracts the trunk segment", func(t *testing.T) {
		f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
		mustRun(t, f.Env(), f.Dir, "jj", "bookmark", "create", "other", "-r", "@-")
		shipJJBookmarks(t, f, "main", "feat-a")

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch", "--branch", "other")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		if want := shipCommitted(t, f, vcs.JJ) + " · pushed other → origin"; got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		if n := remoteCount(t, f, "other"); n != 3 {
			t.Errorf("origin other holds %d commits, want init, wip, and the shipped one", n)
		}
	})
}

// TestShipJJBookmarkTieHolders pins the holder tiebreak as a layer over the
// trunk-alias rule, not a replacement: a nearest bookmark another working copy
// has checked out is that copy's rather than an equal alternative, while a tie
// no holder answers for is still decided exactly as it was before — the common
// case, since git names a holder only while some checkout holds the branch.
func TestShipJJBookmarkTieHolders(t *testing.T) {
	t.Parallel()
	t.Run("a candidate another working copy holds loses the tie", func(t *testing.T) {
		f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
		shipJJBookmarks(t, f, "main", "feat-a")
		other := shipHoldBranch(t, f, "main")
		shipResetLog(t, f)

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		invocations := vcstest.Invocations(t, f.ArgvLog)
		if want := fmt.Sprintf("bookmark feat-a (chosen over main held in %s) · ", other) + shipCommitted(t, f, vcs.JJ) + " · pushed feat-a → origin"; got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		if n := holderLookups(invocations); n != 1 {
			t.Errorf("holder lookups = %d, want the one the tie needed", n)
		}
		if n := remoteCount(t, f, "feat-a"); n != 3 {
			t.Errorf("origin feat-a holds %d commits, want the candidate no checkout held", n)
		}
		if n := remoteCount(t, f, "main"); n != 1 {
			t.Errorf("origin main holds %d commits, want the held candidate left alone", n)
		}
	})

	t.Run("no holder leaves the trunk alias to decide", func(t *testing.T) {
		f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
		shipJJBookmarks(t, f, "feat-a", "main", "feat-b")

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		invocations := vcstest.Invocations(t, f.ArgvLog)
		if want := "bookmark main (trunk, chosen over feat-a, feat-b) · " + shipCommitted(t, f, vcs.JJ) + " · pushed main → origin"; got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		if n := holderLookups(invocations); n != 1 {
			t.Errorf("holder lookups = %d, want the one the tie needed", n)
		}
		if n := remoteCount(t, f, "main"); n != 3 {
			t.Errorf("origin main holds %d commits, want the trunk alias's pick pushed", n)
		}
	})

	t.Run("a lone candidate never asks who holds it", func(t *testing.T) {
		f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
		shipHoldBranch(t, f, "main")
		shipResetLog(t, f)

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		invocations := vcstest.Invocations(t, f.ArgvLog)
		if want := shipCommitted(t, f, vcs.JJ) + " · pushed main → origin"; got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		if n := holderLookups(invocations); n != 0 {
			t.Errorf("holder lookups = %d, want none when there is no tie to break", n)
		}
		if n := remoteCount(t, f, "main"); n != 2 {
			t.Errorf("origin main holds %d commits, want the lone candidate pushed", n)
		}
	})

	t.Run("--branch settles the tie before any holder is asked", func(t *testing.T) {
		f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
		shipJJBookmarks(t, f, "feat-a", "feat-b")
		shipHoldBranch(t, f, "feat-b")
		shipResetLog(t, f)

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch", "--branch", "feat-b")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		invocations := vcstest.Invocations(t, f.ArgvLog)
		if want := shipCommitted(t, f, vcs.JJ) + " · pushed feat-b → origin"; got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		if n := holderLookups(invocations); n != 0 {
			t.Errorf("holder lookups = %d, want none when the caller already chose", n)
		}
		if n := remoteCount(t, f, "feat-b"); n != 3 {
			t.Errorf("origin feat-b holds %d commits, want the branch the caller named pushed", n)
		}
	})
}

// TestShipHealRefusedNamesHolder covers the guard on the self-heal's failure
// path: a heal git refuses because a sibling checkout has the branch out says
// which one, and a refusal no holder explains keeps the message it always had.
func TestShipHealRefusedNamesHolder(t *testing.T) {
	// git reports a worktree by its canonical path, so the fixture spells the
	// sibling checkout the same way rather than through the symlinked temp root.
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	other := filepath.Join(base, "wt")
	tests := []struct {
		name string
		// rest is what the post-commit hook does after detaching HEAD, which is
		// what makes git refuse the heal: a sibling checkout takes the branch, or
		// a stale index.lock blocks the checkout with no holder to blame.
		rest string
		want string
	}{
		{
			name: "a sibling checkout holds the branch",
			rest: "git worktree add -q '" + other + "' feature\n",
			want: "git checkout -B feature failed — that branch is checked out in " + other,
		},
		{
			name: "nobody holds it",
			rest: ": > \"$(git rev-parse --git-dir)/index.lock\"\n",
			want: "git checkout -B feature failed: ",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := shipGTFeature(t)
			shipDetachHook(t, f, tt.rest)
			shipResetLog(t, f)

			_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
			if err == nil {
				t.Fatal("expected an error when the heal checkout is refused, got nil")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want it to contain %q", err, tt.want)
			}
			if n := holderLookups(shipGTInvocations(t, f)); n != 1 {
				t.Errorf("holder lookups = %d, want the one the refusal needed", n)
			}
			if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != "" {
				t.Errorf("branch = %q, want HEAD left detached by the refused heal", branch)
			}
		})
	}
}

// TestShipHealSuccessAsksNoHolder proves the guard sits on the failure path
// alone: a heal that works spawns no holder lookup.
func TestShipHealSuccessAsksNoHolder(t *testing.T) {
	f := shipGTFeature(t)
	shipDetachHook(t, f, "")
	shipResetLog(t, f)

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := shipGTInvocations(t, f)
	if want := swept(vcs.Git, "f.txt") + shipCommitted(t, f, vcs.Git) + " · branch feature · healed detached HEAD onto feature · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if n := holderLookups(invocations); n != 0 {
		t.Errorf("holder lookups = %d, want none from a heal that succeeded", n)
	}
	if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != "feature" {
		t.Errorf("branch = %q, want HEAD reattached to feature", branch)
	}
}

// TestShipJJAmbiguousTrunkFails proves several trunk candidates are refused,
// listing them: that is genuine ambiguity, not something to guess at.
func TestShipJJAmbiguousTrunkFails(t *testing.T) {
	t.Parallel()
	t.Run("two real remotes refuse", func(t *testing.T) {
		f := shipAmbiguousTrunk(t)

		_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate")
		if err == nil {
			t.Fatal("expected error when trunk is ambiguous, got nil")
		}
		if !strings.Contains(err.Error(), `cannot resolve the trunk bookmark from ["dev" "main"]`) {
			t.Errorf("error = %v, want it to list both candidates", err)
		}
		invocations := vcstest.Invocations(t, f.ArgvLog)
		assertInvocations(t, invocations, [][]string{
			{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
		})
		assertNoShipMutation(t, invocations)
		if subject := jjAt(t, f.Env(), f.Dir, "@-", "description.first_line()"); subject != "init" {
			t.Errorf("@- = %q, want no commit cut", subject)
		}
	})

	// A colocated repository gives every local bookmark a counterpart on jj's
	// @git pseudo-remote, so feat-x reaches the unfiltered trunk template and
	// the filter is the only thing keeping it out of the candidate set.
	t.Run("a local branch resting on trunk is not a candidate", func(t *testing.T) {
		f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
		mustRun(t, f.Env(), f.Dir, "jj", "bookmark", "create", "feat-x", "-r", "@-")
		shipResetLog(t, f)

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		if want := "bookmark main (trunk, chosen over feat-x) · " + shipCommitted(t, f, vcs.JJ) + " · pushed main → origin"; got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		if n := remoteCount(t, f, "main"); n != 2 {
			t.Errorf("origin main holds %d commits, want the trunk the filter resolved", n)
		}
	})
}

// TestShipJJAmbiguousTrunkBranch proves --branch settles several trunk
// candidates only by naming one of them, and that the name it picks becomes the
// trunk every guard downstream compares against.
func TestShipJJAmbiguousTrunkBranch(t *testing.T) {
	t.Parallel()
	t.Run("a --branch naming no candidate still refuses", func(t *testing.T) {
		f := shipAmbiguousTrunk(t)

		_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--branch", "feature")
		if err == nil || !strings.Contains(err.Error(), `cannot resolve the trunk bookmark from ["dev" "main"]`) {
			t.Fatalf("error = %v, want the trunk resolution refusal", err)
		}
		invocations := vcstest.Invocations(t, f.ArgvLog)
		assertInvocations(t, invocations, [][]string{
			{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
		})
		assertNoShipMutation(t, invocations)
		if subject := jjAt(t, f.Env(), f.Dir, "@-", "description.first_line()"); subject != "init" {
			t.Errorf("@- = %q, want no commit cut", subject)
		}
	})

	t.Run("the candidate it names is the trunk the guards weigh", func(t *testing.T) {
		f := shipAmbiguousTrunk(t)
		seedLaneRecords(f.Context(), t, f.Dir, laneSeed{nameWithOwner: "anthropics/claude-code", owner: "anthropics", public: true, permission: "WRITE", unaffiliated: true})

		_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--branch", "main")
		if err == nil || !strings.Contains(err.Error(), "pass --allow-trunk to advance it deliberately") {
			t.Fatalf("error = %v, want the org-trunk refusal", err)
		}
		assertNoShipMutation(t, vcstest.Invocations(t, f.ArgvLog))
		if subject := jjAt(t, f.Env(), f.Dir, "@-", "description.first_line()"); subject != "init" {
			t.Errorf("@- = %q, want no commit cut", subject)
		}
	})

	t.Run("a trunk of your own it names is committed onto", func(t *testing.T) {
		f := shipAmbiguousTrunk(t)

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch", "--branch", "main", "--pr-title", "Better title")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		if want := shipCommitted(t, f, vcs.JJ) + " · pushed main → origin · no PR (on trunk)"; got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		if n := remoteCount(t, f, "main"); n != 2 {
			t.Errorf("origin main holds %d commits, want the candidate --branch named", n)
		}
		if n := remoteCount(t, f, "dev"); n != 1 {
			t.Errorf("origin dev holds %d commits, want the candidate it passed over left alone", n)
		}
	})
}

// TestShipJJNoTrunkBookmark proves an unnamed trunk stops mattering once the
// working copy sits on a bookmark: only a push with nothing at all to target
// still refuses. jj's trunk() revset knows main, master, and trunk by name, so
// a repository whose branch is none of those has no trunk bookmark at all.
func TestShipJJNoTrunkBookmark(t *testing.T) {
	t.Parallel()
	t.Run("a nearest bookmark is pushed regardless", func(t *testing.T) {
		f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Trunk("mainline"), vcstest.Dirty())

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		if want := shipCommitted(t, f, vcs.JJ) + " · pushed mainline → origin"; got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		if n := remoteCount(t, f, "mainline"); n != 2 {
			t.Errorf("origin mainline holds %d commits, want the nearest bookmark pushed", n)
		}
	})

	t.Run("no bookmark at all still commits under --no-push", func(t *testing.T) {
		f := shipRepo(t, vcstest.JJ(), vcstest.Dirty())
		mustRun(t, f.Env(), f.Dir, "jj", "bookmark", "delete", "main")
		shipResetLog(t, f)

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		if want := shipCommitted(t, f, vcs.JJ) + " · not pushed"; got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		if subject := jjAt(t, f.Env(), f.Dir, "@-", "description.first_line()"); subject != "fix: frobnicate" {
			t.Errorf("@- = %q, want the commit ship cut", subject)
		}
	})

	t.Run("no bookmark at all refuses a push", func(t *testing.T) {
		f := shipRepo(t, vcstest.JJ(), vcstest.Dirty())
		mustRun(t, f.Env(), f.Dir, "jj", "bookmark", "delete", "main")
		shipResetLog(t, f)

		_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
		if err == nil || !strings.Contains(err.Error(), "cannot resolve the trunk bookmark") {
			t.Fatalf("error = %v, want the trunk resolution refusal", err)
		}
		assertNoShipMutation(t, vcstest.Invocations(t, f.ArgvLog))
		if subject := jjAt(t, f.Env(), f.Dir, "@-", "description.first_line()"); subject != "init" {
			t.Errorf("@- = %q, want no commit cut", subject)
		}
	})
}

func TestShipJJBookmarkOverride(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	mustRun(t, f.Env(), f.Dir, "jj", "bookmark", "create", "someone/probe", "-r", "@-")
	shipResetLog(t, f)

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch", "--bookmark", "someone/probe")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := vcstest.Invocations(t, f.ArgvLog)
	if want := shipCommitted(t, f, vcs.JJ) + " · pushed someone/probe → origin"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if n := remoteCount(t, f, "someone/probe"); n != 2 {
		t.Errorf("origin someone/probe holds %d commits, want the override pushed", n)
	}
	assertInvocations(t, invocations, [][]string{
		{"jj", "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", jjTrunkBookmarkTemplate},
		{"jj", "--ignore-working-copy", "log", "-r", jjNearestBookmarkRevset, "--no-graph", "-T", jjBookmarkTemplate},
		{"jj", "--ignore-working-copy", "log", "-r", `bookmarks(exact:"someone/probe")`, "--no-graph", "-T", jjStackLineTemplate},
		{"jj", "diff", "--name-only"},
		{"jj", "commit", "-m", "fix: frobnicate"},
		{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
		{"jj", "bookmark", "list", vcs.JJExactPattern("someone/probe"), "--all-remotes", "-T", jjRemoteBookmarkTemplate},
		{"jj", "git", "fetch"},
		{"jj", "--ignore-working-copy", "log", "-r", `bookmarks(exact:"someone/probe")`, "--no-graph", "-T", jjStackLineTemplate},
		{"jj", "--ignore-working-copy", "log", "-r", jjAncestorRevset("someone/probe"), "--no-graph", "-T", jjBookmarkTemplate},
		{"jj", "--ignore-working-copy", "config", "get", "git.push"},
		{"jj", "--ignore-working-copy", "log", "-r", jjRewrittenRevset("someone/probe", "origin"), "--no-graph", "-T", jjStackLineTemplate},
		{"jj", "bookmark", "move", vcs.JJExactPattern("someone/probe"), "--to", "@-"},
		{"jj", "--ignore-working-copy", "op", "log", "-n", "1", "--no-graph", "-T", jjOpIDTemplate},
		{"jj", "git", "push", "--bookmark", vcs.JJExactPattern("someone/probe")},
	})
}

// TestShipJJNewBranch proves a --bookmark naming no existing bookmark now
// creates it: jj bookmark create -r @- runs after the commit, and the push
// targets the new bookmark rather than trunk.
func TestShipJJNewBranch(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch", "--bookmark", "someone/probe")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := vcstest.Invocations(t, f.ArgvLog)
	if want := shipCommitted(t, f, vcs.JJ) + " · created someone/probe · pushed someone/probe → origin"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if n := remoteCount(t, f, "someone/probe"); n != 2 {
		t.Errorf("origin someone/probe holds %d commits, want the bookmark ship created and pushed", n)
	}
	if n := remoteCount(t, f, "main"); n != 1 {
		t.Errorf("origin main holds %d commits, want trunk left where it was", n)
	}

	create, push := -1, -1
	for i, inv := range invocations {
		switch {
		case inv[0] == "jj" && inv[1] == "bookmark" && inv[2] == "create":
			create = i
			if want := []string{"jj", "bookmark", "create", "someone/probe", "-r", "@-"}; !reflect.DeepEqual(inv, want) {
				t.Errorf("create argv = %v, want %v", inv, want)
			}
		case inv[0] == "jj" && inv[1] == "git" && inv[2] == "push":
			push = i
			if want := []string{"jj", "git", "push", "--bookmark", vcs.JJExactPattern("someone/probe")}; !reflect.DeepEqual(inv, want) {
				t.Errorf("push argv = %v, want %v", inv, want)
			}
		}
	}
	switch {
	case create < 0:
		t.Fatalf("no jj bookmark create in %v", invocations)
	case push < 0:
		t.Fatalf("no jj git push in %v", invocations)
	case create > push:
		t.Errorf("jj bookmark create ran after the push (%d > %d)", create, push)
	}
}

func TestShipGitBookmarkFlagFails(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
	head := shipHead(t, f)
	shipResetLog(t, f)

	_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--bookmark", "main")
	if err == nil {
		t.Fatal("expected error for --bookmark in a git repo, got nil")
	}
	if !strings.Contains(err.Error(), "applies only to jj") {
		t.Errorf("error = %v, want it to say --bookmark applies only to jj", err)
	}
	if inv := vcstest.Invocations(t, f.ArgvLog); inv != nil {
		t.Errorf("no VCS command should run when --bookmark is rejected, got %v", inv)
	}
	assertShipRefusedClean(t, f, head)
}

func TestShipRefusesGraphiteFlagsOutsideTheGraphiteLane(t *testing.T) {
	t.Parallel()
	for _, lane := range []struct {
		name string
		opts []vcstest.Opt
	}{
		{"git", nil},
		{"jj", []vcstest.Opt{vcstest.JJ()}},
	} {
		for _, flag := range [][]string{
			{"--tip-only"},
			{"--restack"},
			{"--landed", "base"},
			{"--new-pr", "base"},
			{"--all-lanes"},
			{"--include", "base"},
		} {
			t.Run(lane.name+" "+flag[0], func(t *testing.T) {
				t.Parallel()
				f := shipRepo(t, append([]vcstest.Opt{vcstest.Remote(), vcstest.Dirty()}, lane.opts...)...)
				head := shipHead(t, f)
				shipResetLog(t, f)

				_, err := runShipCmd(f.Context(), t, append([]string{"-m", "fix: frobnicate"}, flag...)...)
				want := "ship: " + flag[0] + " applies only in the gt and github-stack lanes, and this ship runs in the " + lane.name + " lane — drop it"
				if err == nil || err.Error() != want {
					t.Fatalf("ship = %v, want %q", err, want)
				}
				for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
					if len(inv) > 1 && slices.Contains([]string{"commit", "push", "git"}, inv[1]) {
						t.Errorf("ship ran %v before refusing %s", inv, flag[0])
					}
				}
				if got := shipHead(t, f); got != head {
					t.Errorf("HEAD moved to %s, want the pre-ship %s", got, head)
				}
			})
		}
	}
}

// TestShipBookmarkGuardReadsTheSpelling pins the guard to the flag the caller
// typed rather than the field it binds. --bookmark and --branch share o.branch,
// and the jj-only rule belongs to the --bookmark spelling alone; it also reads
// the detected lane kind, never the graphite lane's coercion to git, which is
// what once reported "applies only to jj repositories" inside a jj repository.
func TestShipBookmarkGuardReadsTheSpelling(t *testing.T) {
	t.Run("--bookmark refuses in a colocated jj graphite repo", func(t *testing.T) {
		f := shipRepo(t, vcstest.JJ(), vcstest.GT(), vcstest.Remote())
		shipGTReady(t, f)
		head := shipHead(t, f)

		_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--bookmark", "main")
		wantErr := "ship: --bookmark does not apply in the graphite lane; pass --no-gt to advance a jj bookmark instead"
		if err == nil || err.Error() != wantErr {
			t.Fatalf("error = %v, want %q", err, wantErr)
		}
		assertNoCommit(t, shipGTInvocations(t, f))
		assertShipRefusedClean(t, f, head)
	})

	t.Run("--branch carries no such restriction", func(t *testing.T) {
		f := shipGTFeature(t)
		if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--branch", "feature"); err != nil {
			t.Fatalf("ship error = %v", err)
		}
		assertGTCommit(t, shipGTInvocations(t, f))
		if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s"); subject != "fix: frobnicate" {
			t.Errorf("HEAD subject = %q, want the commit gt cut on feature", subject)
		}
	})
}

func TestShipRequiresMessage(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	head := shipHead(t, f)
	shipResetLog(t, f)

	_, err := runShipCmd(f.Context(), t)
	if err == nil {
		t.Fatal("expected error when message missing, got nil")
	}
	if err.Error() != errShipMessageRequired.Error() {
		t.Errorf("error = %v, want %v", err, errShipMessageRequired)
	}
	if inv := vcstest.Invocations(t, f.ArgvLog); inv != nil {
		t.Errorf("no VCS command should run when message is missing, got %v", inv)
	}
	assertShipRefusedClean(t, f, head)
}

// TestShipRepeatableMessage pins -m to git commit's own semantics: several
// values are the paragraphs of one message, not a value each one overwrites.
func TestShipRepeatableMessage(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "-m", "Context: the widget drifted.", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if want := swept(vcs.Git, "f.txt") + shipCommitted(t, f, vcs.Git) + " · branch main · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	body := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%B")
	if want := "fix: frobnicate\n\nContext: the widget drifted."; !strings.HasPrefix(body, want) {
		t.Errorf("commit message = %q, want it to open with %q", body, want)
	}
}

// TestShipNoRepoFails ships from a directory outside every repository the test
// built: the fixture's shim still leads PATH, so a VCS call ship made would be
// recorded.
func TestShipNoRepoFails(t *testing.T) {
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote())
	writeShipGH(t, f)
	outside := t.TempDir()
	t.Chdir(outside)
	shipResetLog(t, f)

	_, err := runShipCmd(f.ContextIn(outside), t, "-m", "fix: frobnicate")
	if err == nil {
		t.Fatal("expected error outside a repo, got nil")
	}
	if !strings.Contains(err.Error(), "no git or jj repository") {
		t.Errorf("error = %v, want it to mention no repository", err)
	}
	if inv := vcstest.Invocations(t, f.ArgvLog); inv != nil {
		t.Errorf("no VCS command should run outside a repo, got %v", inv)
	}
	if n := remoteCount(t, f, "main"); n != 1 {
		t.Errorf("origin main holds %d commits, want the untouched fixture", n)
	}
}

func TestShipCISuccessReportLine(t *testing.T) {
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	writeShipGH(t, f)
	t.Setenv("GH_RUN_LIST_JSON", fakeRunListJSON)
	t.Setenv("GH_RUN_VIEW_JSON", ghStdout(t, "run-view-success"))
	shipCIPollInterval = 0

	out, _, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	want := "Guides · success · 12s · https://github.com/yasyf/cc-context/actions/runs/30744524405"
	if !strings.Contains(out, want) {
		t.Errorf("output missing run line %q\ngot:\n%s", want, out)
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want the commit the run reports on", n)
	}
}

func TestShipCIFailureDetail(t *testing.T) {
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	writeShipGH(t, f)
	t.Setenv("GH_RUN_LIST_JSON", fakeRunListJSON)
	t.Setenv("GH_RUN_VIEW_JSON", ghStdout(t, "run-view-failed"))
	t.Setenv("GH_LOG_FAILED", ghStdout(t, "run-log-failed"))
	shipCIPollInterval = 0

	out, _, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate", "--budget", "0")
	if err == nil {
		t.Fatal("expected error on CI failure, got nil")
	}
	for _, want := range []string{
		"· CI failure",
		"failed: autobump / autobump · Detect drift and bump",
		"##[error]Process completed with exit code 1.",
		"full log: gh run view 42 --log-failed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q\ngot:\n%s", want, out)
		}
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want a red CI to leave the push alone", n)
	}
}

func TestShipCIBudgetCapsLog(t *testing.T) {
	bigLog := strings.Repeat("a padded log line stretched to about fifty chars\n", 900) // ~44 KB

	tests := []struct {
		name       string
		args       []string
		wantCapped bool
	}{
		{"default budget caps the excerpt", nil, true},
		{"budget 0 leaves it uncapped", []string{"--budget", "0"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
			writeShipGH(t, f)
			t.Setenv("GH_RUN_LIST_JSON", fakeRunListJSON)
			t.Setenv("GH_RUN_VIEW_JSON", ghStdout(t, "run-view-failed"))
			t.Setenv("GH_LOG_FAILED", bigLog)
			shipCIPollInterval = 0

			args := append([]string{"-m", "fix: frobnicate"}, tt.args...)
			out, _, err := runShipCmdFull(f.Context(), t, args...)
			if err == nil {
				t.Fatal("expected error on CI failure, got nil")
			}
			capped := strings.Contains(out, "tokens omitted")
			if capped != tt.wantCapped {
				t.Errorf("capped = %v, want %v", capped, tt.wantCapped)
			}
			if !tt.wantCapped && !strings.Contains(out, bigLog[:len(bigLog)-1]) {
				t.Errorf("uncapped output should contain the whole log")
			}
			// The pointer line survives regardless of capping.
			if !strings.Contains(out, "full log: gh run view 42 --log-failed") {
				t.Errorf("missing full-log pointer\ngot tail:\n%s", out[max(0, len(out)-200):])
			}
			if n := remoteCount(t, f, "main"); n != 2 {
				t.Errorf("origin main holds %d commits, want the commit the excerpt reports on", n)
			}
		})
	}
}

func TestShipCIStripsANSI(t *testing.T) {
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	writeShipGH(t, f)
	t.Setenv("GH_RUN_LIST_JSON", fakeRunListJSON)
	t.Setenv("GH_RUN_VIEW_JSON", ghStdout(t, "run-view-failed"))
	t.Setenv("GH_LOG_FAILED", "\x1b[31mERROR\x1b[0m the build \x1b[1mboom\x1b[0m\n")
	shipCIPollInterval = 0

	out, _, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate")
	if err == nil {
		t.Fatal("expected error on CI failure, got nil")
	}
	if strings.Contains(out, "\x1b") {
		t.Errorf("ANSI escapes leaked into output: %q", out)
	}
	if !strings.Contains(out, "ERROR the build boom") {
		t.Errorf("stripped log text missing\ngot:\n%s", out)
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want the commit the excerpt reports on", n)
	}
}

func TestShipCITransientPollTolerated(t *testing.T) {
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	writeShipGH(t, f)
	marker := filepath.Join(t.TempDir(), "fail-once")
	if err := os.WriteFile(marker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	t.Setenv("GH_LIST_FAIL_MARKER", marker)
	t.Setenv("GH_RUN_LIST_JSON", fakeRunListJSON)
	t.Setenv("GH_RUN_VIEW_JSON", ghStdout(t, "run-view-success"))
	shipCIPollInterval = 0

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate")
	if err != nil {
		t.Fatalf("transient list error should be tolerated, got %v", err)
	}
	if want := "· CI success"; !strings.Contains(got, want) {
		t.Errorf("summary = %q, want it to contain %q", got, want)
	}
	listCalls := 0
	for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
		if len(inv) >= 3 && inv[0] == "gh" && inv[1] == "run" && inv[2] == "list" {
			listCalls++
		}
	}
	if listCalls < 2 {
		t.Errorf("expected the poll to retry (>=2 list calls), got %d", listCalls)
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want the commit the poll retried for", n)
	}
}

func TestShipCIAllPollsFailStillReports(t *testing.T) {
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	writeShipGH(t, f)
	t.Setenv("GH_LIST_FAIL", "1")
	shipCIPollTries = 3
	shipCIPollInterval = 0
	t.Cleanup(func() { shipCIPollTries = 12 })

	out, _, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate")
	if err == nil {
		t.Fatal("expected error when every poll fails, got nil")
	}
	summary := out
	if i := strings.IndexByte(summary, '\n'); i >= 0 {
		summary = summary[:i]
	}
	if want := "· CI error"; !strings.Contains(summary, want) {
		t.Errorf("summary = %q, want it to contain %q (abort-before-summary regression)", summary, want)
	}
	if want := "check: gh run list --commit " + shipHead(t, f); !strings.Contains(out, want) {
		t.Errorf("output missing %q\ngot:\n%s", want, out)
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want the push the watch could not confirm", n)
	}
}

func TestShipCIViewFailureIsError(t *testing.T) {
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	writeShipGH(t, f)
	t.Setenv("GH_RUN_LIST_JSON", fakeRunListJSON)
	// GH_RUN_VIEW_JSON unset: gh run view emits empty stdout, so the parse fails.
	shipCIPollInterval = 0

	out, _, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate")
	if err == nil {
		t.Fatal("expected error when gh run view cannot be parsed, got nil")
	}
	if want := "· CI error"; !strings.Contains(out, want) {
		t.Errorf("output missing %q\ngot:\n%s", want, out)
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want the push an unreadable view must not undo", n)
	}
}

func ghRunViews(t *testing.T, log string) map[string]int {
	t.Helper()
	views := map[string]int{}
	for _, inv := range vcstest.Invocations(t, log) {
		if len(inv) >= 3 && inv[0] == "gh" && inv[1] == "run" && inv[2] == "watch" {
			t.Errorf("ship spawned %v; it waits in-process", inv)
		}
		if len(inv) >= 5 && inv[0] == "gh" && inv[1] == "run" && inv[2] == "view" && inv[4] == "--json" {
			views[inv[3]]++
		}
	}
	return views
}

func TestShipCIReadsARunUntilItConcludes(t *testing.T) {
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	writeShipGH(t, f)
	marker := filepath.Join(t.TempDir(), "pending")
	if err := os.WriteFile(marker, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GH_RUN_LIST_JSON", fakeRunListJSON)
	t.Setenv("GH_RUN_VIEW_PENDING_MARKER", marker)
	t.Setenv("GH_RUN_VIEW_PENDING_JSON", `{"workflowName":"ci","conclusion":"","startedAt":"2026-07-08T18:00:00Z","updatedAt":"2026-07-08T18:00:05Z","url":"https://x/42","jobs":[]}`)
	t.Setenv("GH_RUN_VIEW_JSON", ghStdout(t, "run-view-success"))
	shipCIPollInterval = 0
	oldInterval := shipCIWatchInterval
	shipCIWatchInterval = 0
	t.Cleanup(func() { shipCIWatchInterval = oldInterval })

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate")
	if err != nil {
		t.Fatalf("a run that concludes on its second read should pass, got %v", err)
	}
	if want := "· CI success"; !strings.Contains(got, want) {
		t.Errorf("summary = %q, want it to contain %q", got, want)
	}
	if views := ghRunViews(t, f.ArgvLog); views["42"] != 2 {
		t.Errorf("run 42 read %d times, want the open read and the concluded one", views["42"])
	}
}

func TestShipCIMultiRunWatchesAll(t *testing.T) {
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	writeShipGH(t, f)
	t.Setenv("GH_RUN_LIST_JSON", `[`+
		`{"databaseId":42,"workflowName":"ci","status":"completed","url":"https://x/42"},`+
		`{"databaseId":43,"workflowName":"cc-notes","status":"completed","url":"https://x/43"}]`)
	t.Setenv("GH_RUN_VIEW_JSON_42", ghStdout(t, "run-view-success"))
	t.Setenv("GH_RUN_VIEW_JSON_43", ghStdout(t, "run-view-failed"))
	t.Setenv("GH_LOG_FAILED_43", ghStdout(t, "run-log-failed"))
	shipCIPollInterval = 0

	out, _, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate")
	if err == nil {
		t.Fatal("expected error when one of several runs is red, got nil")
	}
	if views := ghRunViews(t, f.ArgvLog); views["42"] == 0 || views["43"] == 0 {
		t.Errorf("expected both runs read, got %v", views)
	}
	for _, want := range []string{
		"· CI failure",
		"Guides · success",
		"Autobump · failure",
		"failed: autobump / autobump · Detect drift and bump",
		"full log: gh run view 43 --log-failed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q\ngot:\n%s", want, out)
		}
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want the commit both runs report on", n)
	}
}

func TestShipCIMoreThanTenRunsWatchesAll(t *testing.T) {
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	writeShipGH(t, f)
	var runList strings.Builder
	runList.WriteByte('[')
	for id := 100; id < 112; id++ {
		if id > 100 {
			runList.WriteByte(',')
		}
		fmt.Fprintf(&runList, `{"databaseId":%d,"workflowName":"workflow-%d","status":"completed","url":"https://x/%d"}`, id, id, id)
		t.Setenv(fmt.Sprintf("GH_RUN_VIEW_JSON_%d", id), fmt.Sprintf(`{"workflowName":"workflow-%d","conclusion":"success","startedAt":"2026-07-08T18:00:00Z","updatedAt":"2026-07-08T18:00:01Z","url":"https://x/%d","jobs":[]}`, id, id))
	}
	runList.WriteByte(']')
	t.Setenv("GH_RUN_LIST_JSON", runList.String())
	shipCIPollInterval = 0

	out, _, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	watched := ghRunViews(t, f.ArgvLog)
	limit50 := false
	for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
		if len(inv) >= 3 && inv[0] == "gh" && inv[1] == "run" && inv[2] == "list" {
			for i := 3; i+1 < len(inv); i++ {
				if inv[i] == "--limit" && inv[i+1] == "50" {
					limit50 = true
				}
			}
		}
	}
	if !limit50 {
		t.Error("gh run list did not use --limit 50")
	}
	if len(watched) != 12 {
		t.Errorf("read %d runs, want 12: %v", len(watched), watched)
	}
	for id := 100; id < 112; id++ {
		key := fmt.Sprintf("%d", id)
		if watched[key] != 1 {
			t.Errorf("run %s read %d times, want 1", key, watched[key])
		}
		want := fmt.Sprintf("workflow-%d · success · 1s · https://x/%d", id, id)
		if !strings.Contains(out, want) {
			t.Errorf("output missing report line %q\ngot:\n%s", want, out)
		}
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want the commit all twelve runs report on", n)
	}
}

func TestShipCISettleWatchesLateRuns(t *testing.T) {
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	writeShipGH(t, f)
	marker := filepath.Join(t.TempDir(), "settle")
	t.Setenv("GH_LIST_SETTLE_MARKER", marker)
	t.Setenv("GH_LIST_SETTLE_AFTER", "2")
	t.Setenv("GH_RUN_LIST_JSON", fakeRunListJSON) // first list: run 42 only
	t.Setenv("GH_RUN_LIST_JSON_2", `[`+
		`{"databaseId":42,"workflowName":"ci","status":"completed","url":"https://x/42"},`+
		`{"databaseId":44,"workflowName":"settle-late","status":"completed","url":"https://x/44"}]`)
	t.Setenv("GH_RUN_VIEW_JSON_42", ghStdout(t, "run-view-success"))
	t.Setenv("GH_RUN_VIEW_JSON_44", `{"workflowName":"settle-late","conclusion":"success","startedAt":"2026-07-08T18:00:00Z","updatedAt":"2026-07-08T18:00:10Z","url":"https://x/44","jobs":[]}`)
	shipCIPollInterval = 0

	out, _, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	listCalls := 0
	for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
		if len(inv) >= 3 && inv[0] == "gh" && inv[1] == "run" && inv[2] == "list" {
			listCalls++
		}
	}
	if listCalls < 5 {
		t.Errorf("expected initial discovery, a quiet re-list, the straggler, and the quiet horizon; got %d list calls", listCalls)
	}
	if views := ghRunViews(t, f.ArgvLog); views["42"] == 0 || views["44"] == 0 {
		t.Errorf("expected the settle pass to read both runs, got %v", views)
	}
	for _, want := range []string{"Guides · success", "settle-late · success"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing settle report line %q\ngot:\n%s", want, out)
		}
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want the commit the straggler reports on", n)
	}
}

func TestShipCISupersededRunFollowsTheNewHead(t *testing.T) {
	const oldHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const newHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	cancelledAt := time.Date(2026, 7, 8, 18, 0, 5, 0, time.UTC)
	tests := []struct {
		name     string
		head     string
		wantCI   string
		wantErr  bool
		wantRuns []string
		wantText []string
	}{
		{
			name:     "head moved on",
			head:     newHead,
			wantCI:   "CI success",
			wantRuns: []string{"42", "43"},
			wantText: []string{"ci · cancelled", "superseded by bbbbbbbb: watching its runs", "Guides · success"},
		},
		{
			name:     "cancelled on the current head",
			head:     oldHead,
			wantCI:   "CI failure",
			wantErr:  true,
			wantRuns: []string{"42"},
			wantText: []string{"ci · cancelled", "failed: vet"},
		},
		{
			name:     "no pull request",
			head:     "",
			wantCI:   "CI failure",
			wantErr:  true,
			wantRuns: []string{"42"},
			wantText: []string{"ci · cancelled", "failed: vet"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
			writeShipGH(t, f)
			t.Setenv("GH_RUN_LIST_JSON_"+oldHead, `[{"databaseId":42,"workflowName":"ci","status":"completed","url":"https://x/42"}]`)
			t.Setenv("GH_RUN_LIST_JSON_"+newHead, `[{"databaseId":43,"workflowName":"ci","status":"completed","url":"https://x/43"}]`)
			t.Setenv("GH_RUN_VIEW_JSON_42", `{"workflowName":"ci","conclusion":"cancelled","startedAt":"2026-07-08T18:00:00Z","updatedAt":"2026-07-08T18:00:05Z","url":"https://x/42","jobs":[{"name":"vet","conclusion":"cancelled","steps":[]}]}`)
			t.Setenv("GH_RUN_VIEW_JSON_43", ghStdout(t, "run-view-success"))
			shipCIPollInterval = 0
			var readAfter time.Time
			prevHead := shipPRHead
			shipPRHead = func(_ context.Context, pr ciPR, after time.Time) (string, error) {
				if pr.nwo != "yasyf/cc-context" || pr.branch != "feature" {
					t.Errorf("head read for %+v, want yasyf/cc-context feature", pr)
				}
				readAfter = after
				return tt.head, nil
			}
			t.Cleanup(func() { shipPRHead = prevHead })

			var errW bytes.Buffer
			segment, report, err := shipWatchCIHead(f.Context(), &errW, render.Dir(f.Dir), ciPR{nwo: "yasyf/cc-context", branch: "feature"}, oldHead, 0)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, want error %v", err, tt.wantErr)
			}
			if segment != tt.wantCI {
				t.Errorf("segment = %q, want %q", segment, tt.wantCI)
			}
			if !readAfter.Equal(cancelledAt) {
				t.Errorf("head read after %v, want the cancellation at %v", readAfter, cancelledAt)
			}
			out := strings.Join(report, "\n")
			for _, want := range tt.wantText {
				if !strings.Contains(out, want) {
					t.Errorf("report missing %q\ngot:\n%s", want, out)
				}
			}
			var read []string
			for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
				if len(inv) >= 5 && inv[0] == "gh" && inv[1] == "run" && inv[2] == "view" && inv[4] == "--json" {
					read = append(read, inv[3])
				}
			}
			if !slices.Equal(read, tt.wantRuns) {
				t.Errorf("read runs = %v, want %v", read, tt.wantRuns)
			}
		})
	}
}

func TestShipCIVerdictIsTheHeadsStatusRollup(t *testing.T) {
	const head = "cccccccccccccccccccccccccccccccccccccccc"
	const redBuild = "https://buildkite.com/forge/test/builds/117948"
	rollup := func(state, buildkite, url string) string {
		return `{"state":"` + state + `","contexts":{"nodes":[` +
			`{"__typename":"CheckRun","name":"PR Events","conclusion":"SUCCESS","status":"COMPLETED","checkSuite":{"databaseId":9,"workflowRun":{"workflow":{"databaseId":7}}}},` +
			`{"__typename":"StatusContext","context":"buildkite/test","state":"` + buildkite + `","targetUrl":"` + url + `"}]}}`
	}
	red := rollup("FAILURE", "FAILURE", redBuild)
	pending := rollup("PENDING", "PENDING", redBuild)
	green := rollup("SUCCESS", "SUCCESS", prFullBuild)
	tests := []struct {
		name      string
		reads     []string
		wantCI    string
		wantErr   bool
		wantReads int
		wantText  string
	}{
		{"Actions green, Buildkite red", []string{red}, "CI failure", true, 1, "buildkite/test · failure · " + redBuild},
		{"Actions green, Buildkite pending", []string{pending, pending, red}, "CI failure", true, 3, "buildkite/test · failure · " + redBuild},
		{"both green", []string{green}, "CI success", false, 2, "buildkite/test · success · " + prFullBuild},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
			writeShipGH(t, f)
			t.Setenv("GH_RUN_LIST_JSON_"+head, `[{"databaseId":42,"workflowName":"PR Events","status":"completed","url":"https://x/42"}]`)
			t.Setenv("GH_RUN_VIEW_JSON_42", ghStdout(t, "run-view-success"))
			stubBuildkite(t, "bk-test")
			priorPoll, priorWatch, priorCache := shipCIPollInterval, shipCIWatchInterval, shipPRCache
			shipCIPollInterval, shipCIWatchInterval = 0, 0
			reads := 0
			shipPRCache = func(context.Context, string) (func(context.Context, prstate.Want) (prstate.State, error), error) {
				return func(_ context.Context, want prstate.Want) (prstate.State, error) {
					var r prstate.Rollup
					if err := json.Unmarshal([]byte(tt.reads[min(reads, len(tt.reads)-1)]), &r); err != nil {
						t.Fatal(err)
					}
					reads++
					pr := prstate.PR{Number: 52013, State: "OPEN", HeadRefName: "feature", HeadRefOid: head, Rollup: &r, PolledAt: want.After.Add(time.Duration(reads) * time.Minute)}
					return prstate.State{Lanes: map[string]prstate.Lane{"feature": {PRs: []int{52013}}}, PRs: map[int]prstate.PR{52013: pr}}, nil
				}, nil
			}
			t.Cleanup(func() { shipCIPollInterval, shipCIWatchInterval, shipPRCache = priorPoll, priorWatch, priorCache })

			var errW bytes.Buffer
			segment, report, err := shipWatchCIHead(f.Context(), &errW, render.Dir(f.Dir), ciPR{nwo: "Forge-AI/monorepo", branch: "feature"}, head, 0)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, want error %v", err, tt.wantErr)
			}
			if segment != tt.wantCI {
				t.Errorf("segment = %q, want %q", segment, tt.wantCI)
			}
			if reads != tt.wantReads {
				t.Errorf("read the rollup %d times, want %d", reads, tt.wantReads)
			}
			out := strings.Join(report, "\n")
			for _, want := range []string{"Guides · success", tt.wantText} {
				if !strings.Contains(out, want) {
					t.Errorf("report missing %q\ngot:\n%s", want, out)
				}
			}
		})
	}
}

func TestShipCIBudgetFloorsPerRunShare(t *testing.T) {
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	writeShipGH(t, f)
	bigLog := strings.Repeat("a padded log line stretched to about fifty chars\n", 900) // ~44 KB
	t.Setenv("GH_RUN_LIST_JSON", `[`+
		`{"databaseId":42,"workflowName":"ci","status":"completed","url":"https://x/42"},`+
		`{"databaseId":43,"workflowName":"cc-notes","status":"completed","url":"https://x/43"}]`)
	t.Setenv("GH_RUN_VIEW_JSON_42", ghStdout(t, "run-view-failed"))
	t.Setenv("GH_RUN_VIEW_JSON_43", `{"workflowName":"cc-notes","conclusion":"failure","startedAt":"2026-07-08T18:00:00Z","updatedAt":"2026-07-08T18:00:05Z","url":"https://x/43","jobs":[{"name":"notes","conclusion":"failure","steps":[{"name":"sync","conclusion":"failure"}]}]}`)
	t.Setenv("GH_LOG_FAILED_42", bigLog)
	t.Setenv("GH_LOG_FAILED_43", bigLog)
	shipCIPollInterval = 0

	// --budget 1 with two red runs floors the per-run share to 1 (not 0 = uncapped).
	out, _, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate", "--budget", "1")
	if err == nil {
		t.Fatal("expected error on CI failure, got nil")
	}
	if !strings.Contains(out, "tokens omitted") {
		t.Errorf("expected both excerpts capped (tokens omitted footer)\ngot tail:\n%s", out[max(0, len(out)-400):])
	}
	if strings.Contains(out, bigLog[:len(bigLog)-1]) {
		t.Errorf("full log leaked past the floored budget")
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want the commit both excerpts report on", n)
	}
}

func TestShipCIEmptyConclusionIsIndeterminate(t *testing.T) {
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	writeShipGH(t, f)
	t.Setenv("GH_RUN_LIST_JSON", fakeRunListJSON)
	t.Setenv("GH_RUN_VIEW_JSON", `{"workflowName":"ci","conclusion":"","startedAt":"2026-07-08T18:00:00Z","updatedAt":"2026-07-08T18:00:05Z","url":"https://x/42","jobs":[]}`)
	shipCIPollInterval = 0
	oldInterval, oldTimeout := shipCIWatchInterval, shipCIWatchTimeout
	shipCIWatchInterval, shipCIWatchTimeout = 10*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { shipCIWatchInterval, shipCIWatchTimeout = oldInterval, oldTimeout })

	out, _, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate")
	if err == nil {
		t.Fatal("expected error when a run has not concluded, got nil")
	}
	summary := out
	if i := strings.IndexByte(summary, '\n'); i >= 0 {
		summary = summary[:i]
	}
	if want := "· CI error"; !strings.Contains(summary, want) {
		t.Errorf("summary = %q, want it to contain %q", summary, want)
	}
	if want := "run 42 has not concluded; check: gh run view 42"; !strings.Contains(out, want) {
		t.Errorf("output missing not-concluded pointer %q\ngot:\n%s", want, out)
	}
	for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
		for _, a := range inv {
			if a == "--log-failed" {
				t.Errorf("indeterminate run must not fetch --log-failed, got %v", inv)
			}
		}
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want the push an unconcluded run must not undo", n)
	}
}

func TestAwaitCIRunBounded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake shell scripts are POSIX-only")
	}
	if shipCIWatchTimeout < 6*time.Hour {
		t.Errorf("shipCIWatchTimeout = %s, want it past GitHub's 6h job ceiling", shipCIWatchTimeout)
	}
	tests := []struct {
		name string
		gh   string
	}{
		{"a read that never answers", "#!/bin/sh\nexec /bin/sleep 30\n"},
		{"a run that never concludes", "#!/bin/sh\nprintf '%s' '{\"workflowName\":\"ci\",\"conclusion\":\"\",\"url\":\"https://x/42\",\"jobs\":[]}'\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			binDir := t.TempDir()
			execstub.Write(t, filepath.Join(binDir, "gh"), tt.gh)
			t.Setenv("PATH", binDir)

			oldInterval, oldTimeout := shipCIWatchInterval, shipCIWatchTimeout
			shipCIWatchInterval, shipCIWatchTimeout = 10*time.Millisecond, 100*time.Millisecond
			t.Cleanup(func() { shipCIWatchInterval, shipCIWatchTimeout = oldInterval, oldTimeout })

			start := time.Now()
			view, err := awaitCIRun(context.Background(), render.Ambient, "42")
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("awaitCIRun = %v, want the deadline to end the wait with no error", err)
			}
			if view.Conclusion != "" {
				t.Fatalf("conclusion = %q, want none from a run still open", view.Conclusion)
			}
			if elapsed > 10*time.Second {
				t.Errorf("awaitCIRun returned after %s; the wait outlived its bound", elapsed)
			}
		})
	}
}

func TestShipAwaitChecks(t *testing.T) {
	const sha, other = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	rollup := func(state string, unfinished int, vet string) *prstate.Rollup {
		r := &prstate.Rollup{State: state, UnfinishedActions: unfinished}
		if vet != "" {
			r.Contexts.Nodes = []prstate.Context{{Typename: "CheckRun", Name: "vet", Conclusion: vet}}
		}
		return r
	}
	tests := []struct {
		name     string
		pr       prstate.PR
		want     prstate.CIState
		wantWait bool
	}{
		{"closed", prstate.PR{State: "MERGED", HeadRefOid: sha}, "", false},
		{"head moved on", prstate.PR{State: "OPEN", HeadRefOid: other, Rollup: rollup("PENDING", 1, "")}, "", false},
		{"pushed head GitHub has not shown yet", prstate.PR{State: "OPEN", HeadRefOid: other, PushedHead: sha, Rollup: rollup("SUCCESS", 0, "SUCCESS")}, "", true},
		{"no checks read yet", prstate.PR{State: "OPEN", HeadRefOid: sha}, "", true},
		{"no check state yet", prstate.PR{State: "OPEN", HeadRefOid: sha, Rollup: rollup("", 0, "")}, "", true},
		{"an Actions suite still open", prstate.PR{State: "OPEN", HeadRefOid: sha, Rollup: rollup("SUCCESS", 1, "SUCCESS")}, "", true},
		{"checks still running", prstate.PR{State: "OPEN", HeadRefOid: sha, Rollup: rollup("PENDING", 0, "IN_PROGRESS")}, "", true},
		{"green", prstate.PR{State: "OPEN", HeadRefOid: sha, Rollup: rollup("SUCCESS", 0, "SUCCESS")}, prstate.CIGreen, false},
		{"red", prstate.PR{State: "OPEN", HeadRefOid: sha, Rollup: rollup("FAILURE", 0, "FAILURE")}, prstate.CIRed, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			priorCache, priorInterval, priorTimeout := shipPRCache, shipCIWatchInterval, shipCIWatchTimeout
			shipCIWatchInterval, shipCIWatchTimeout = time.Millisecond, 100*time.Millisecond
			reads := 0
			shipPRCache = func(context.Context, string) (func(context.Context, prstate.Want) (prstate.State, error), error) {
				return func(_ context.Context, want prstate.Want) (prstate.State, error) {
					reads++
					pr := tt.pr
					pr.Number, pr.HeadRefName, pr.PolledAt = 7, "feature", want.After.Add(time.Duration(reads)*time.Minute)
					return prstate.State{Lanes: map[string]prstate.Lane{"feature": {PRs: []int{7}}}, PRs: map[int]prstate.PR{7: pr}}, nil
				}, nil
			}
			t.Cleanup(func() { shipPRCache, shipCIWatchInterval, shipCIWatchTimeout = priorCache, priorInterval, priorTimeout })

			var errW bytes.Buffer
			_, ci, err := shipAwaitChecks(t.Context(), &errW, ciPR{nwo: "yasyf/cc-context", branch: "feature"}, sha)
			if waited := errors.Is(err, context.DeadlineExceeded); waited != tt.wantWait || err != nil && !waited {
				t.Fatalf("error = %v, want a wait to the deadline %v", err, tt.wantWait)
			}
			if ci.State != tt.want {
				t.Errorf("verdict = %q, want %q", ci.State, tt.want)
			}
		})
	}
}

func TestCIDuration(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 7, 8, 18, 0, 0, 0, time.UTC)
	tests := []struct {
		name  string
		start time.Time
		end   time.Time
		want  string
	}{
		{"normal span", start, start.Add(58 * time.Second), "58s"},
		{"zero start omits", time.Time{}, start, ""},
		{"negative span omits", start, start.Add(-time.Second), ""},
		{"equal is zero seconds", start, start, "0s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ciDuration(tt.start, tt.end); got != tt.want {
				t.Errorf("ciDuration = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWithSessionTrailer(t *testing.T) {
	const trailed = "fix: frobnicate\n\nClaude-Session-Id: sess-abc"
	off := `{"attribution":{"commit":"","pr":""}}`
	on := `{"attribution":{"commit":"Generated with Claude Code"}}`
	tests := []struct {
		name     string
		id       string
		message  string
		settings map[string]string
		want     string
	}{
		{"env set appends trailer", "sess-abc", "fix: frobnicate", nil, trailed},
		{"env empty leaves message", "", "fix: frobnicate", nil, "fix: frobnicate"},
		{"empty message stays empty", "sess-abc", "", nil, ""},
		{"user attribution off drops trailer", "sess-abc", "fix: frobnicate", map[string]string{"user": off}, "fix: frobnicate"},
		{"user attribution text keeps trailer", "sess-abc", "fix: frobnicate", map[string]string{"user": on}, trailed},
		{"settings without commit key fall through", "sess-abc", "fix: frobnicate", map[string]string{"project": `{"attribution":{"pr":""}}`, "user": off}, "fix: frobnicate"},
		{"project overrides user", "sess-abc", "fix: frobnicate", map[string]string{"project": on, "user": off}, trailed},
		{"local overrides project", "sess-abc", "fix: frobnicate", map[string]string{"local": off, "project": on}, "fix: frobnicate"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, userDir := t.TempDir(), t.TempDir()
			t.Setenv(envClaudeSessionKey, tt.id)
			t.Setenv(envClaudeConfigDir, userDir)
			paths := map[string]string{
				"local":   filepath.Join(root, ".claude", "settings.local.json"),
				"project": filepath.Join(root, ".claude", "settings.json"),
				"user":    filepath.Join(userDir, "settings.json"),
			}
			for scope, body := range tt.settings {
				if err := os.MkdirAll(filepath.Dir(paths[scope]), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(paths[scope], []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := withSessionTrailer(context.Background(), root, tt.message)
			if err != nil {
				t.Fatalf("withSessionTrailer(%q): %v", tt.message, err)
			}
			if got != tt.want {
				t.Errorf("withSessionTrailer(%q) = %q, want %q", tt.message, got, tt.want)
			}
		})
	}
}

func TestWithSessionTrailerRefusesMalformedSettings(t *testing.T) {
	root := t.TempDir()
	t.Setenv(envClaudeSessionKey, "sess-abc")
	t.Setenv(envClaudeConfigDir, t.TempDir())
	if err := os.MkdirAll(filepath.Join(root, ".claude"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".claude", "settings.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := withSessionTrailer(context.Background(), root, "fix: frobnicate"); err == nil {
		t.Fatal("withSessionTrailer with malformed settings: want an error, got nil")
	}
}

func TestCIGreen(t *testing.T) {
	t.Parallel()
	tests := []struct {
		conclusion string
		want       bool
	}{
		{"success", true},
		{"skipped", true},
		{"neutral", true},
		{"failure", false},
		{"cancelled", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.conclusion, func(t *testing.T) {
			if got := ciGreen(tt.conclusion); got != tt.want {
				t.Errorf("ciGreen(%q) = %v, want %v", tt.conclusion, got, tt.want)
			}
		})
	}
}

func TestShipGTPrecedenceOverJJ(t *testing.T) {
	t.Parallel()
	// jj git init --colocate leaves git's HEAD detached, so the graphite half
	// checks a branch out with git first: the gt lane commits onto a git branch,
	// and ship refuses a detached HEAD before it ever reaches one.
	t.Run("graphite wins over a colocated jj repository", func(t *testing.T) {
		f := shipRepo(t, vcstest.JJ(), vcstest.GT(), vcstest.Remote())
		mustRun(t, f.Env(), f.Dir, "git", "switch", "-qc", "feature")
		mustRun(t, f.Env(), f.Dir, "gt", "track", "-f", "--no-interactive")
		shipGTReady(t, f)

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		invocations := shipGTInvocations(t, f)
		if want := swept(vcs.Git, "f.txt") + shipCommitted(t, f, vcs.Git) + " · branch feature · not pushed"; got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		assertInvocations(t, invocations, [][]string{
			nogtProbe,
			gitVersionProbe,
			{"git", "branch", "--show-current"},
			gtRealRefsArgv(t, f),
			{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
			{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
			{"git", "add", "-A", "--verbose", "--", ":/"},
			{"git", "diff", "--cached", "--quiet"},
			{"git", "commit", "-m", "fix: frobnicate"},
			gtCommonDirArgv,
			gtRealRefsArgv(t, f),
			{"git", "branch", "--show-current"},
			{"git", "log", "-1", "--format=%h%x00%s"},
		})
	})

	t.Run("--no-gt falls back to jj", func(t *testing.T) {
		f := shipRepo(t, vcstest.JJ(), vcstest.GT(), vcstest.Remote())
		shipGTReady(t, f)

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--no-gt")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		invocations := shipGTInvocations(t, f)
		if want := shipCommitted(t, f, vcs.JJ) + " · branch main · not pushed"; got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		assertInvocations(t, invocations, append(
			jjPlanArgv(),
			[]string{"jj", "diff", "--name-only"},
			[]string{"jj", "commit", "-m", "fix: frobnicate"},
			[]string{"jj", "--ignore-working-copy", "log", "-r", "@-", "--no-graph", "-T", jjDescribeTemplate},
			[]string{"jj", "bookmark", "move", vcs.JJExactPattern("main"), "--to", "@-"},
		))
		if tip := jjAt(t, f.Env(), f.Dir, "main", "description.first_line()"); tip != "fix: frobnicate" {
			t.Errorf("main = %q, want the bookmark moved onto the new commit", tip)
		}
	})
}

func TestShipGTStackedHappyPath(t *testing.T) {
	tests := []struct {
		name       string
		branch     string
		stateJSON  string
		prBranches []string
		parentInv  [][]string
		submitInv  [][]string
		receiptInv [][]string
		wantSeg    string
	}{
		{
			name:       "depth 1",
			branch:     "feature",
			stateJSON:  `{"main":{"trunk":true},"feature":{"parents":[{"ref":"main","sha":"deadbeef"}]}}`,
			prBranches: []string{"feature"},
			submitInv: append(
				gtShipSubmitInv("main", vcstest.GraphiteLeafSHA),
				gtCreateLogInv(gtRemoteTrunk("main"), vcstest.GraphiteLeafSHA),
				gtCherryInv("main", vcstest.GraphiteLeafSHA, fakeTrunkSHA),
				[]string{"git", "merge-base", "--is-ancestor", fakeTrunkSHA, vcstest.GraphiteLeafSHA},
				gtPushInv(gtHead("feature", vcstest.GraphiteLeafSHA)),
			),
			receiptInv: gtReceiptInv("feature"),
			wantSeg:    "submitted feature → PR #100 " + gtStubPRURL(100),
		},
		{
			name:   "depth 2",
			branch: "feature2",
			stateJSON: `{"main":{"trunk":true},"feature":{"parents":[{"ref":"main","sha":"deadbeef"}]},` +
				`"feature2":{"parents":[{"ref":"feature","sha":"beadfeed"}]}}`,
			prBranches: []string{"feature", "feature2"},
			parentInv:  [][]string{{"git", "rev-parse", "--verify", "--quiet", "refs/remotes/origin/feature"}},
			submitInv: append(
				gtShipSubmitInv("main", "beadfeed", vcstest.GraphiteLeafSHA),
				gtCreateLogInv(gtRemoteTrunk("main"), "beadfeed"),
				gtCreateLogInv("beadfeed", vcstest.GraphiteLeafSHA),
				gtCherryInv("main", "beadfeed", fakeTrunkSHA),
				gtCherryInv("main", vcstest.GraphiteLeafSHA, "beadfeed"),
				[]string{"git", "merge-base", "--is-ancestor", fakeTrunkSHA, "beadfeed"},
				[]string{"git", "merge-base", "--is-ancestor", "beadfeed", vcstest.GraphiteLeafSHA},
				gtPushInv(gtHead("feature", "beadfeed"), gtHead("feature2", vcstest.GraphiteLeafSHA)),
			),
			receiptInv: gtReceiptInv("feature", "feature2"),
			wantSeg:    "submitted feature2 → PR #100 " + gtStubPRURL(100) + " (stack of 2: feature, feature2)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log, gt := setupShipGT(t, true)
			t.Setenv("GIT_BRANCH", tt.branch)
			setGTState(t, tt.stateJSON)
			t.Setenv("GH_RUN_LIST_JSON", fakeRunListJSON)
			t.Setenv("GH_RUN_VIEW_JSON", ghStdout(t, "run-view-success"))
			t.Setenv("GIT_LOG_BODY", "why")
			if tt.parentInv != nil {
				t.Setenv("GIT_REMOTE_REF_MISSING", "1")
			}
			shipCIPollInterval = 0

			got, err := runShipCmd(gt.ctx(context.Background()), t, "-m", "fix: frobnicate")
			if err != nil {
				t.Fatalf("ship error = %v", err)
			}
			if summary := `committed a1b2c3d "fix: frobnicate" · ` + tt.wantSeg + ` · CI success`; got != summary {
				t.Errorf("summary = %q, want %q", got, summary)
			}
			want := [][]string{
				nogtProbe,
				gitVersionProbe,
				{"git", "branch", "--show-current"},
				gtCommonDirArgv,
				gtRefsArgv(),
				{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
				{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
				{"git", "add", "-A", "--verbose", "--", ":/"},
				{"git", "diff", "--cached", "--quiet"},
				{"git", "commit", "-m", "fix: frobnicate"},
				gtCommonDirArgv,
				gtRefsArgv(),
				{"git", "branch", "--show-current"},
				gtRefsArgv(),
				{"git", "merge-base", "--is-ancestor", gtRemoteTrunk("main"), vcstest.GraphiteLeafSHA},
				gtQueueGateInv(tt.branch),
			}
			want = append(want, tt.parentInv...)
			want = append(want, []string{"git", "log", "-1", "--format=%h%x00%s"})
			submit := tt.submitInv
			if len(tt.prBranches) > 1 {
				submit = slices.Insert(slices.Clone(submit), 1, []string{"git", "--git-dir", filepath.Join(os.Getenv("SHIP_FAKE_ROOT"), ".git"), "config", "--bool", "core.bare"})
			}
			want = append(want, submit...)
			want = append(want, tt.receiptInv...)
			want = append(want, []string{"git", "rev-parse", "HEAD"})
			want = append(want, ghCIWatchInv(fakeHeadSHA)...)
			assertInvocations(t, gtDropTrunkInv(t, readInvocations(t, log), "main", tt.prBranches...), want)
		})
	}
}

// TestShipGTTrunkStacksBranch replaces TestShipGTTrunkAutoCreate: the branch
// is named by ccx rather than left to gt's message-derived guess, and the
// report says so before the submit.
func TestShipGTTrunkStacksBranch(t *testing.T) {
	log, gt := setupShipGT(t, true)
	t.Setenv("GIT_BRANCH", "main")
	setGTState(t, `{"main":{"trunk":true}}`)
	setGTStateAfterCreate(t, `{"main":{"trunk":true},"fix-frobnicate":{"parents":[{"ref":"main","sha":"deadbeef"}]}}`)
	t.Setenv("GH_RUN_LIST_JSON", fakeRunListJSON)
	t.Setenv("GH_RUN_VIEW_JSON", ghStdout(t, "run-view-success"))
	t.Setenv("GIT_LOG_BODY", "why")
	shipCIPollInterval = 0

	got, err := runShipCmd(gt.ctx(context.Background()), t, "-m", "fix: frobnicate")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	want := `committed a1b2c3d "fix: frobnicate" · created fix-frobnicate · submitted fix-frobnicate → PR #100 ` + gtStubPRURL(100) + ` · CI success`
	if got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	wantInv := slices.Concat([][]string{
		nogtProbe,
		gitVersionProbe,
		{"git", "branch", "--show-current"},
		gtCommonDirArgv,
		gtRefsArgv(),
		{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
		{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
		{"git", "add", "-A", "--verbose", "--", ":/"},
		{"git", "diff", "--cached", "--quiet"},
		{"gt", "create", "fix-frobnicate", "-m", "fix: frobnicate", "--no-ai", "--no-interactive"},
		{"git", "branch", "--show-current"},
		gtRefsArgv(),
		{"git", "merge-base", "--is-ancestor", gtRemoteTrunk("main"), vcstest.GraphiteLeafSHA},
		{"git", "log", "-1", "--format=%h%x00%s"},
	}, gtShipSubmitInv("main", vcstest.GraphiteLeafSHA), [][]string{
		gtCreateLogInv(gtRemoteTrunk("main"), vcstest.GraphiteLeafSHA),
		gtCherryInv("main", vcstest.GraphiteLeafSHA, fakeTrunkSHA),
		{"git", "merge-base", "--is-ancestor", fakeTrunkSHA, vcstest.GraphiteLeafSHA},
		gtPushInv(gtHead("fix-frobnicate", vcstest.GraphiteLeafSHA)),
	}, gtReceiptInv("fix-frobnicate"), [][]string{
		{"git", "rev-parse", "HEAD"},
	}, ghCIWatchInv(fakeHeadSHA))
	assertInvocations(t, gtDropTrunkInv(t, readInvocations(t, log), "main", "fix-frobnicate"), wantInv)
}

func TestShipGTBodylessPR(t *testing.T) {
	url := func(n int) string { return gtStubPRURL(n) }
	t.Run("a bodyless submit is reported", func(t *testing.T) {
		_, gt := setupShipGT(t, true)
		gt.prs["feature"], gt.bodies["feature"] = 7, "  "

		got, err := runShipCmd(gt.ctx(context.Background()), t, "-m", "fix: frobnicate", "--no-watch")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		want := `committed a1b2c3d "fix: frobnicate" · submitted feature → PR #7 ` + url(7) + ` · bodyless PR #7 feature`
		if got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
	})

	t.Run("a new pull request with no body is refused before the push", func(t *testing.T) {
		_, gt := setupShipGT(t, true)
		t.Setenv("GIT_LOG_BODY", "")

		_, err := runShipCmd(gt.ctx(context.Background()), t, "-m", "fix: frobnicate", "--no-watch")
		if err == nil || !strings.Contains(err.Error(), "feature has no pull request, and ship opens none without a body — pass --pr-body-file <body.md>") {
			t.Fatalf("error = %v, want the refusal naming --pr-body-file", err)
		}
		if bodies := gt.submitBodies(); len(bodies) != 0 {
			t.Errorf("submit posts = %d, want none", len(bodies))
		}
	})

	t.Run("a body file opens the new pull request", func(t *testing.T) {
		_, gt := setupShipGT(t, true)
		t.Setenv("GIT_LOG_BODY", "")
		body := writePRBody(t, "body.md", "why this change\n")

		got, err := runShipCmd(gt.ctx(context.Background()), t, "-m", "fix: frobnicate", "--no-watch", "--pr-body-file", body)
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		if !strings.Contains(got, "submitted feature → PR #") || strings.Contains(got, "bodyless") {
			t.Errorf("summary = %q, want feature's new pull request opened with its body", got)
		}
	})

	t.Run("a body this ship writes settles it", func(t *testing.T) {
		_, gt := setupShipGT(t, true)
		gt.prs["feature"] = 7
		body := writePRBody(t, "body.md", "why this change\n")

		got, err := runShipCmd(gt.ctx(context.Background()), t, "-m", "fix: frobnicate", "--no-watch", "--replace-pr-text", "--pr-body-file", body)
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		want := `committed a1b2c3d "fix: frobnicate" · submitted feature → PR #7 ` + url(7) + ` · set PR #7 body`
		if got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
	})

	t.Run("an empty body file settles nothing", func(t *testing.T) {
		_, gt := setupShipGT(t, true)
		gt.prs["feature"] = 7
		body := writePRBody(t, "empty.md", "  \n\t\n")

		got, err := runShipCmd(gt.ctx(context.Background()), t, "-m", "fix: frobnicate", "--no-watch", "--replace-pr-text", "--pr-body-file", body)
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		want := `committed a1b2c3d "fix: frobnicate" · submitted feature → PR #7 ` + url(7) + ` · ` +
			`set PR #7 body · bodyless PR #7 feature`
		if got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
	})

	t.Run("a bodyless downstack under a bodied tip is named too", func(t *testing.T) {
		_, gt := setupShipGT(t, true)
		t.Setenv("GIT_BRANCH", "feature2")
		setGTState(t, `{"main":{"trunk":true},"feature":{"parents":[{"ref":"main","sha":"deadbeef"}]},`+
			`"feature2":{"parents":[{"ref":"feature","sha":"beadfeed"}]}}`)
		gt.prs["feature"], gt.prs["feature2"] = 6, 7
		gt.bodies["feature2"] = "why"

		got, err := runShipCmd(gt.ctx(context.Background()), t, "-m", "fix: frobnicate", "--no-watch")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		want := `committed a1b2c3d "fix: frobnicate" · submitted feature2 → PR #7 ` + url(7) + ` ` +
			`(stack of 2: feature, feature2) · bodyless PR #6 feature`
		if got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
	})
}

// TestShipTrunkPersonalAppends and TestShipTrunkOrgCreates are the Personal()
// split: outside the graphite lane, trunk in your own repository is committed
// to directly, and an org trunk gets a branch instead.
func TestShipTrunkPersonalAppends(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	head := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%h")
	if want := swept(vcs.Git, "f.txt") + fmt.Sprintf(`committed %s "fix: frobnicate" · branch main · not pushed`, head); got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != "main" {
		t.Errorf("branch after ship = %q, want main", branch)
	}
	if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s", "main"); subject != "fix: frobnicate" {
		t.Errorf("main tip = %q, want the shipped commit", subject)
	}
}

func TestShipTrunkOrgCreates(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
	seedLaneRecords(f.Context(), t, f.Dir, laneSeed{nameWithOwner: "anthropics/claude-code", owner: "anthropics", public: true, permission: "WRITE", unaffiliated: true})

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	head := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%h")
	if want := swept(vcs.Git, "f.txt") + fmt.Sprintf(`committed %s "fix: frobnicate" · created fix-frobnicate · not pushed`, head); got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != "fix-frobnicate" {
		t.Errorf("branch after ship = %q, want the branch ship cut", branch)
	}
	if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s", "main"); subject != "init" {
		t.Errorf("main tip = %q, want the org trunk left where it was", subject)
	}
}

// TestShipGitNewBranch proves --new-branch cuts the branch before the commit,
// so the commit lands on it rather than on trunk.
func TestShipGitNewBranch(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--new-branch=feat-x")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	head := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%h")
	if want := swept(vcs.Git, "f.txt") + fmt.Sprintf(`committed %s "fix: frobnicate" · created feat-x · not pushed`, head); got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != "feat-x" {
		t.Errorf("branch after ship = %q, want feat-x", branch)
	}
	if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s", "feat-x"); subject != "fix: frobnicate" {
		t.Errorf("feat-x tip = %q, want the shipped commit", subject)
	}
	if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s", "main"); subject != "init" {
		t.Errorf("main tip = %q, want trunk left where it was", subject)
	}
}

func TestShipNewBranchCutsFromADetachedHead(t *testing.T) {
	for _, tt := range []struct {
		name  string
		fixup func(t *testing.T) *vcstest.Fixture
		want  string
	}{
		{
			name: "git",
			fixup: func(t *testing.T) *vcstest.Fixture {
				return shipRepo(t, vcstest.Remote(), vcstest.Detached(), vcstest.Dirty())
			},
		},
		{
			name: "graphite",
			fixup: func(t *testing.T) *vcstest.Fixture {
				f := shipGTRepo(t, vcstest.GTStack("base"))
				mustRun(t, f.Env(), f.Dir, "git", "checkout", "-q", "--detach")
				shipGTReady(t, f)
				return f
			},
			want: "tracked feat-x onto base · ",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.fixup(t)
			before := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD")

			got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--new-branch=feat-x")
			if err != nil {
				t.Fatalf("ship error = %v", err)
			}
			if !strings.HasPrefix(got, tt.want) {
				t.Errorf("summary = %q, want it to lead with %q", got, tt.want)
			}
			if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != "feat-x" {
				t.Errorf("branch after ship = %q, want feat-x", branch)
			}
			if parent := gitAt(t, f.Env(), f.Dir, "rev-parse", "feat-x^"); parent != before {
				t.Errorf("feat-x^ = %s, want the detached HEAD %s", parent, before)
			}
			if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s", "feat-x"); subject != "fix: frobnicate" {
				t.Errorf("feat-x tip = %q, want the shipped commit", subject)
			}
		})
	}
}

func TestShipNewBranchFromADetachedHeadRollsBackARefusal(t *testing.T) {
	f := shipRepo(t, vcstest.Remote(), vcstest.Detached())
	before := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD")

	if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--new-branch=feat-x"); err == nil {
		t.Fatal("ship of a clean working copy succeeded, want a refusal")
	}
	if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != "" {
		t.Errorf("branch = %q, want HEAD back detached", branch)
	}
	if head := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD"); head != before {
		t.Errorf("HEAD = %s, want %s", head, before)
	}
	if gitBranchExists(t, f.Env(), f.Dir, "feat-x") {
		t.Error("feat-x was left behind after the refusal")
	}
}

// TestShipGitNewBranchRollback proves a refusal after the branch cut leaves the
// repository where it started: ship switches back, deletes the branch it cut,
// and still reports the failure that refused it. The rollback undoes ship's own
// branch cut and nothing else — the file the hook removed stays removed, since
// restoring a hook's edits is not the rollback's job.
func TestShipGitNewBranchRollback(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote())
	// A finding no longer refuses; an auto-fix that empties the change still does.
	// shipHookRepo commits the prek config, so f1.go is the only pending change
	// and removing it leaves the re-derive genuinely empty.
	shipHookRepo(t, f, vcs.Git, 1, "rm -f f1.go", "f1.go")

	_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--verify", "--new-branch=feat-x")
	if err == nil || !strings.Contains(err.Error(), "ship: hooks:") {
		t.Fatalf("ship error = %v, want the hook refusal", err)
	}
	if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != "main" {
		t.Errorf("branch after rollback = %q, want main", branch)
	}
	if gitBranchExists(t, f.Env(), f.Dir, "feat-x") {
		t.Error("feat-x survived the rollback")
	}
	if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s"); subject != "hooks" {
		t.Errorf("HEAD subject = %q, want no commit cut", subject)
	}
	if _, err := os.Stat(filepath.Join(f.Dir, "f1.go")); !os.IsNotExist(err) {
		t.Errorf("stat f1.go = %v, want it still removed; the rollback must not restore the hook's edits", err)
	}
}

// TestShipGitNewBranchRollbackFailure proves a rollback that cannot finish is
// reported alongside the refusal that triggered it, never instead of it. The
// hook run leaves an index.lock behind, which is what makes git refuse the
// switch back — the same state a crashed git process leaves.
func TestShipGitNewBranchRollbackFailure(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote())
	writeShipHookFiles(t, f.Dir, "f1.go")
	lock := filepath.Join(f.Dir, ".git", "index.lock")
	writeShipUvx(t, f, 1, "rm -f f1.go; : > "+lock)

	_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--verify", "--new-branch=feat-x")
	if err == nil {
		t.Fatal("expected a refusal, got nil")
	}
	for _, want := range []string{"ship: rollback: git switch main", "the working copy is left on feat-x"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err.Error(), want)
		}
	}
	if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != "feat-x" {
		t.Errorf("branch = %q, want the working copy left where the failed rollback put it", branch)
	}
	if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s"); subject != "init" {
		t.Errorf("HEAD subject = %q, want no commit cut", subject)
	}
}

// TestShipGTCreateNamesExplicitly proves ship always hands gt a branch name, so
// gt never derives one from a message carrying the session trailer.
func TestShipGTCreateNamesExplicitly(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{"explicit name", []string{"--new-branch=newbranch"}, []string{"gt", "create", "newbranch", "-m", "fix: frobnicate", "--no-ai", "--no-interactive"}},
		{"bare new-branch derives from the subject", []string{"--new-branch"}, []string{"gt", "create", "fix-frobnicate", "-m", "fix: frobnicate", "--no-ai", "--no-interactive"}},
		{"the deprecated --create alias still works", []string{"--create=newbranch"}, []string{"gt", "create", "newbranch", "-m", "fix: frobnicate", "--no-ai", "--no-interactive"}},
		{"space-separated name", []string{"--new-branch", "newbranch"}, []string{"gt", "create", "newbranch", "-m", "fix: frobnicate", "--no-ai", "--no-interactive"}},
		{"space-separated name before another flag", []string{"--new-branch", "newbranch", "--parent", "base"}, []string{"gt", "create", "newbranch", "--onto", "base", "-m", "fix: frobnicate", "--no-ai", "--no-interactive"}},
		{"--parent stacks the branch onto it", []string{"--new-branch=newbranch", "--parent", "base"}, []string{"gt", "create", "newbranch", "--onto", "base", "-m", "fix: frobnicate", "--no-ai", "--no-interactive"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := shipGTRepo(t, vcstest.GTStack("base", "feature"))
			shipGTReady(t, f)
			args := append([]string{"-m", "fix: frobnicate", "--no-push"}, tt.args...)
			if _, err := runShipCmd(f.Context(), t, args...); err != nil {
				t.Fatalf("ship error = %v", err)
			}
			var commit []string
			for _, inv := range shipGTInvocations(t, f) {
				if inv[0] == "gt" && inv[1] == "create" {
					commit = inv
				}
			}
			if !reflect.DeepEqual(commit, tt.want) {
				t.Errorf("commit argv = %v, want %v", commit, tt.want)
			}
			if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != tt.want[2] {
				t.Errorf("branch = %q, want the created %q", branch, tt.want[2])
			}
			if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s"); subject != "fix: frobnicate" {
				t.Errorf("HEAD subject = %q, want the commit gt cut on the new branch", subject)
			}
		})
	}
}

func TestShipCreateExplicitEmpty(t *testing.T) {
	for _, flag := range []string{"--create=", "--new-branch="} {
		t.Run(flag, func(t *testing.T) {
			f := shipGTFeature(t)
			head := shipHead(t, f)

			_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", flag)
			wantErr := "ship: " + strings.TrimSuffix(flag, "=") + " requires a branch name or no value"
			if err == nil || err.Error() != wantErr {
				t.Fatalf("error = %v, want %q", err, wantErr)
			}
			assertNoCommit(t, shipGTInvocations(t, f))
			assertShipRefusedClean(t, f, head)
		})
	}
}

// TestShipNewBranchPositionalName covers the space-separated spelling: cobra's
// NoOptDefVal never consumes the next token, so ship takes the positional after
// a bare --new-branch as its name, and refuses one that is also a path.
func TestShipNewBranchPositionalName(t *testing.T) {
	for _, flag := range []string{"--new-branch", "--create"} {
		t.Run(flag+" name takes the next positional, leaving the rest as paths", func(t *testing.T) {
			f := shipGTFeature(t)
			writeShipFile(t, f.Dir, "g.txt", "g\n")

			if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", flag, "docs", "f.txt"); err != nil {
				t.Fatalf("ship error = %v", err)
			}
			if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != "docs" {
				t.Errorf("branch = %q, want the created docs", branch)
			}
			if names := gitAt(t, f.Env(), f.Dir, "show", "--name-only", "--format=", "HEAD"); names != "f.txt" {
				t.Errorf("committed %q, want the path after the name alone", names)
			}
		})

		t.Run(flag+" path is ambiguous", func(t *testing.T) {
			f := shipGTFeature(t)
			head := shipHead(t, f)
			shipResetLog(t, f)

			_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", flag, "f.txt")
			wantErr := `ship: --new-branch f.txt is ambiguous: "f.txt" is a path — spell --new-branch=f.txt for the name, or --new-branch -- f.txt for the path`
			if err == nil || err.Error() != wantErr {
				t.Fatalf("error = %v, want %q", err, wantErr)
			}
			if invocations := shipGTInvocations(t, f); invocations != nil {
				t.Errorf("no VCS command may run before the ambiguity refusal, got %v", invocations)
			}
			assertShipRefusedClean(t, f, head)
		})
	}

	t.Run("-- keeps a path a path", func(t *testing.T) {
		f := shipGTFeature(t)
		writeShipFile(t, f.Dir, "docs/d.md", "d\n")

		if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--new-branch", "--", "docs"); err != nil {
			t.Fatalf("ship error = %v", err)
		}
		if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != "fix-frobnicate" {
			t.Errorf("branch = %q, want the name derived from the subject", branch)
		}
		if names := gitAt(t, f.Env(), f.Dir, "show", "--name-only", "--format=", "HEAD"); names != "docs/d.md" {
			t.Errorf("committed %q, want the path operand alone", names)
		}
		if status := gitAt(t, f.Env(), f.Dir, "status", "--porcelain"); status != "M f.txt" {
			t.Errorf("working copy = %q, want the unscoped edit left behind", status)
		}
	})

	t.Run("a path before the flag stays a path", func(t *testing.T) {
		f := shipGTFeature(t)
		writeShipFile(t, f.Dir, "docs/d.md", "d\n")

		if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "docs", "--new-branch"); err != nil {
			t.Fatalf("ship error = %v", err)
		}
		if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != "fix-frobnicate" {
			t.Errorf("branch = %q, want the name derived from the subject", branch)
		}
		if names := gitAt(t, f.Env(), f.Dir, "show", "--name-only", "--format=", "HEAD"); names != "docs/d.md" {
			t.Errorf("committed %q, want the path operand alone", names)
		}
	})
}

// TestShipIllegalBranchName proves an explicit branch name is refused by ship,
// before any lane work: only a derived name passes through legalBranchName
// otherwise, leaving the refusal to whichever backend's argv parser ran first.
func TestShipIllegalBranchName(t *testing.T) {
	t.Parallel()
	// Every row refuses before touching the repository, so one fixture serves
	// the whole matrix.
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
	head := shipHead(t, f)
	for _, flag := range []struct{ spelling, canonical string }{
		{"--branch", "--branch"},
		{"--bookmark", "--branch"},
		{"--new-branch", "--new-branch"},
		{"--create", "--new-branch"},
	} {
		for _, name := range []string{"--force", "a..b", "x.lock", "feature/", "feature."} {
			t.Run(flag.spelling+"="+name, func(t *testing.T) {
				shipResetLog(t, f)

				_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", flag.spelling+"="+name)
				wantErr := fmt.Sprintf("ship: %s %q is not a legal branch name", flag.canonical, name)
				if err == nil || err.Error() != wantErr {
					t.Fatalf("error = %v, want %q", err, wantErr)
				}
				invocations := vcstest.Invocations(t, f.ArgvLog)
				assertNoShipMutation(t, invocations)
				if invocations != nil {
					t.Errorf("no VCS command may run before the illegal-name refusal, got %v", invocations)
				}
				assertShipRefusedClean(t, f, head)
			})
		}
	}
}

// TestShipValueWordBranchName proves a value word given as a branch name is
// refused before any lane work, though git would accept it.
func TestShipValueWordBranchName(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
	head := shipHead(t, f)
	for _, row := range []struct {
		args      []string
		canonical string
		name      string
	}{
		{[]string{"--new-branch=false"}, "--new-branch", "false"},
		{[]string{"--new-branch", "false"}, "--new-branch", "false"},
		{[]string{"--create=TRUE"}, "--new-branch", "TRUE"},
		{[]string{"--new-branch=null"}, "--new-branch", "null"},
		{[]string{"--branch=None"}, "--branch", "None"},
		{[]string{"--bookmark", "false"}, "--branch", "false"},
	} {
		t.Run(strings.Join(row.args, " "), func(t *testing.T) {
			shipResetLog(t, f)

			_, err := runShipCmd(f.Context(), t, append([]string{"-m", "fix: frobnicate", "--no-push"}, row.args...)...)
			wantErr := fmt.Sprintf("ship: %s %q reads as a flag value, not a branch name: omit %s to commit where ship otherwise would, or name the branch", row.canonical, row.name, row.canonical)
			if err == nil || err.Error() != wantErr {
				t.Fatalf("error = %v, want %q", err, wantErr)
			}
			invocations := vcstest.Invocations(t, f.ArgvLog)
			assertNoShipMutation(t, invocations)
			if invocations != nil {
				t.Errorf("no VCS command may run before the value-word refusal, got %v", invocations)
			}
			assertShipRefusedClean(t, f, head)
		})
	}
}

// TestShipBranchFlag covers --branch's three outcomes: appending to the branch
// already checked out, committing onto another existing one from this working
// copy, and cutting one that does not exist.
func TestShipBranchFlag(t *testing.T) {
	t.Parallel()
	t.Run("naming the current branch appends", func(t *testing.T) {
		f := shipRepo(t, vcstest.Remote(), vcstest.Branch("feature"), vcstest.Dirty())

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--branch", "feature")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
			if inv[0] == "git" && inv[1] == "switch" {
				t.Errorf("git switch ran for a branch already checked out: %v", inv)
			}
		}
		head := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%h")
		if want := swept(vcs.Git, "f.txt") + fmt.Sprintf(`committed %s "fix: frobnicate" · branch feature · not pushed`, head); got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s", "feature"); subject != "fix: frobnicate" {
			t.Errorf("feature tip = %q, want the shipped commit", subject)
		}
	})

	t.Run("naming an existing branch commits onto it and comes back", func(t *testing.T) {
		f := shipRepo(t, vcstest.Remote(), vcstest.Branch("feature"), vcstest.Dirty())
		mustRun(t, f.Env(), f.Dir, "git", "branch", "other")
		before := gitAt(t, f.Env(), f.Dir, "rev-parse", "feature")

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--branch", "other")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		head := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%h", "other")
		if want := swept(vcs.Git, "f.txt") + fmt.Sprintf(`committed %s "fix: frobnicate" · branch other · not pushed`, head); got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s", "other"); subject != "fix: frobnicate" {
			t.Errorf("other tip = %q, want the shipped commit", subject)
		}
		if tip := gitAt(t, f.Env(), f.Dir, "rev-parse", "feature"); tip != before {
			t.Errorf("feature = %s, want it unmoved at %s", tip, before)
		}
		if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != "feature" {
			t.Errorf("branch after ship = %q, want feature", branch)
		}
	})

	t.Run("naming a missing branch creates it here", func(t *testing.T) {
		f := shipRepo(t, vcstest.Remote(), vcstest.Branch("feature"), vcstest.Dirty())

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--branch", "other")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		head := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%h")
		if want := swept(vcs.Git, "f.txt") + fmt.Sprintf(`committed %s "fix: frobnicate" · created other · not pushed`, head); got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		if branch := gitAt(t, f.Env(), f.Dir, "branch", "--show-current"); branch != "other" {
			t.Errorf("branch after ship = %q, want other", branch)
		}
	})

	t.Run("naming an org trunk refuses without --allow-trunk", func(t *testing.T) {
		f := shipRepo(t, vcstest.Remote(), vcstest.Branch("feature"), vcstest.Dirty())
		seedLaneRecords(f.Context(), t, f.Dir, laneSeed{nameWithOwner: "anthropics/claude-code", owner: "anthropics", public: true, permission: "WRITE", unaffiliated: true})
		before := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD")

		_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--branch", "main")
		if err == nil || !strings.Contains(err.Error(), "pass --allow-trunk to advance it deliberately") {
			t.Fatalf("error = %v, want the org-trunk refusal", err)
		}
		assertNoShipMutation(t, vcstest.Invocations(t, f.ArgvLog))
		if head := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD"); head != before {
			t.Errorf("HEAD = %s, want it unmoved at %s", head, before)
		}
	})
}

// TestShipAppendFlag proves --append refuses on trunk, where the branch it
// would append to is the one ship exists to keep commits off.
// TestShipTrunkTagRefuses drives the whole ship through an origin/HEAD pointed
// at a tag — a state one git command reaches and no fake that prefixes its
// answer with "origin/" can produce. symbolic-ref --short prints the tag at
// exit 0, so ship must refuse rather than ship onto it.
func TestShipTrunkTagRefuses(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
	mustRun(t, f.Env(), f.Dir, "git", "tag", "v1")
	mustRun(t, f.Env(), f.Dir, "git", "symbolic-ref", "refs/remotes/origin/HEAD", "refs/tags/v1")
	before := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD")
	setup := len(vcstest.Invocations(t, f.ArgvLog))

	_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err == nil || !strings.Contains(err.Error(), `points at "v1", which names no branch of origin`) {
		t.Fatalf("ship error = %v, want the tag-trunk refusal", err)
	}
	assertNoShipMutation(t, vcstest.Invocations(t, f.ArgvLog)[setup:])
	if head := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD"); head != before {
		t.Errorf("HEAD = %s, want it unmoved at %s", head, before)
	}
}

func TestShipAppendFlag(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
	before := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD")

	_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--append")
	wantErr := "ship: append would commit onto trunk — pass --new-branch"
	if err == nil || err.Error() != wantErr {
		t.Fatalf("error = %v, want %q", err, wantErr)
	}
	assertNoShipMutation(t, vcstest.Invocations(t, f.ArgvLog))
	if head := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD"); head != before {
		t.Errorf("HEAD = %s, want it unmoved at %s", head, before)
	}
}

// TestShipGTTrackReportsParent proves the parent gt track -f picked is named in
// the report, and that --parent replaces -f rather than being overridden by it.
func TestShipGTAdoptsPastATrackedBranchDeletedMidWalk(t *testing.T) {
	f := shipGTRepo(t, vcstest.GTStack("base"))
	shipGTStack(t, f, "gone")
	shipGTUntracked(t, f, "feature")
	shipGTReady(t, f)
	bin := t.TempDir()
	writeExecutable(t, filepath.Join(bin, "git"), "#!/bin/sh\nPATH=${PATH#"+bin+":}\n"+
		"case \"$*\" in *cat-file\\ --batch-check=*) git \"$@\"; rc=$?; git update-ref -d refs/heads/gone; exit $rc ;; esac\n"+
		"exec git \"$@\"\n")
	f.PrependPATH(bin)

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if want := "tracked feature onto base · "; !strings.HasPrefix(got, want) {
		t.Errorf("summary = %q, want it to lead with %q", got, want)
	}
}

func TestShipGTAdoptsABranchCutFromANewerRemoteTrunkPastAnEmptyLane(t *testing.T) {
	f := shipGTRepo(t)
	shipGTLevel(t, f, "triage")
	stackAdvanceTrunk(t, f, "upstream.txt", "upstream\n")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-qc", "adopt", "origin/main")
	shipGTReady(t, f)

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if want := "tracked adopt onto main"; !strings.HasPrefix(got, want) {
		t.Errorf("summary = %q, want it to lead with %q", got, want)
	}
}

func TestShipGTNewBranchFromAnUntrackedBaseLevelWithTrunk(t *testing.T) {
	f := shipGTRepo(t)
	api := stubGTAPI(t)
	f.Decorate(api.ctx)
	writeShipGH(t, f)
	api.prs["lane-fix"] = 7
	seedPRViews(t, map[string]string{"lane-fix": `{"number":7,"url":"https://github.com/x/pull/7","body":""}`})
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-qc", "v3-lane-base", "origin/main")
	stackAdvanceTrunk(t, f, "upstream.txt", "upstream\n")
	shipGTReady(t, f)

	got, _, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate", "--new-branch=lane-fix", "--replace-pr-text", "--pr-title", "Lane fix", "--no-watch")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if !strings.Contains(got, "tracked lane-fix onto main · ") || !strings.Contains(got, "submitted lane-fix") {
		t.Errorf("summary = %q, want lane-fix tracked onto main and submitted", got)
	}
	var edits []string
	for _, inv := range shipGTInvocations(t, f) {
		if isPREdit(inv) {
			edits = append(edits, strings.Join(inv[4:], " "))
		}
	}
	if want := "repos/" + fakePRRepo + "/pulls/7 --silent -f title=Lane fix"; !slices.Equal(edits, []string{want}) {
		t.Errorf("restates = %q, want %q", edits, want)
	}
	var state gtState
	if err := json.Unmarshal([]byte(mustRun(t, f.Env(), f.Dir, "gt", "state")), &state); err != nil {
		t.Fatalf("parse gt state: %v", err)
	}
	if parents := state["lane-fix"].Parents; len(parents) != 1 || parents[0].Ref != "main" {
		t.Errorf("gt state lane-fix parents = %v, want main", parents)
	}
	if _, tracked := state["v3-lane-base"]; tracked {
		t.Error("gt tracks v3-lane-base, the base lane-fix was cut from")
	}
}

func TestShipGTAdoptsABranchCutFromTrunkThatGTRecordsAChildOf(t *testing.T) {
	f := shipGTRepo(t)
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-qc", "adopt")
	mustRun(t, f.Env(), f.Dir, "gt", "track", "-f", "--no-interactive")
	shipGTLevel(t, f, "triage")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "adopt")
	common, err := gtCommonDir(f.Context(), render.Dir(f.Dir), "test")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(common, ".graphite_metadata.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE branch_metadata SET parent_branch_name = NULL, validation_result = 'BAD_PARENT_NAME' WHERE branch_name = 'adopt'`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	shipGTReady(t, f)

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if want := "tracked adopt onto main"; !strings.HasPrefix(got, want) {
		t.Errorf("summary = %q, want it to lead with %q", got, want)
	}
}

func TestShipGTTrackReportsParent(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		fromTrunk bool
		wantTrack []string
		wantSeg   string
	}{
		{
			name:      "an untracked branch is tracked onto the nearest tracked ancestor",
			wantTrack: []string{"gt", "track", "feature", "--parent", "base", "--no-interactive"},
			wantSeg:   "tracked feature onto base",
		},
		{
			name:      "a branch cut from trunk is adopted without gt track",
			fromTrunk: true,
			wantSeg:   "tracked feature onto main",
		},
		{
			name:      "--parent drops -f, which would take precedence over it",
			args:      []string{"--parent", "base"},
			wantTrack: []string{"gt", "track", "feature", "--parent", "base", "--no-interactive"},
			wantSeg:   "tracked feature onto base",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := shipGTRepo(t, vcstest.GTStack("base"))
			if tt.fromTrunk {
				mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "main")
			}
			shipGTUntracked(t, f, "feature")
			shipGTReady(t, f)

			got, err := runShipCmd(f.Context(), t, append([]string{"-m", "fix: frobnicate", "--no-push"}, tt.args...)...)
			if err != nil {
				t.Fatalf("ship error = %v", err)
			}
			invocations := shipGTInvocations(t, f)
			if !strings.HasPrefix(got, tt.wantSeg+" · ") {
				t.Errorf("summary = %q, want it to lead with %q", got, tt.wantSeg)
			}
			var track []string
			for _, inv := range invocations {
				if inv[0] == "gt" && inv[1] == "track" {
					track = inv
				}
			}
			if !reflect.DeepEqual(track, tt.wantTrack) {
				t.Errorf("track argv = %v, want %v", track, tt.wantTrack)
			}
			var state gtState
			if err := json.Unmarshal([]byte(mustRun(t, f.Env(), f.Dir, "gt", "state")), &state); err != nil {
				t.Fatalf("parse gt state: %v", err)
			}
			want := "base"
			if tt.fromTrunk {
				want = "main"
			}
			if parents := state["feature"].Parents; len(parents) != 1 || parents[0].Ref != want {
				t.Errorf("gt state feature parents = %v, want the adopted base", parents)
			}
		})
	}
}

func TestShipGTAdoptsTheUntrackedBranchBelow(t *testing.T) {
	f := shipGTRepo(t, vcstest.GTStack("base"))
	shipGTUntracked(t, f, "middle")
	shipGTUntracked(t, f, "top")
	shipGTReady(t, f)

	out, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship: %v", err)
	}
	if !strings.Contains(out, "tracked middle onto base"+shipSep) || !strings.Contains(out, "tracked top onto middle") {
		t.Errorf("summary = %q, want middle adopted onto base before top onto middle", out)
	}
	var state gtState
	if err := json.Unmarshal([]byte(mustRun(t, f.Env(), f.Dir, "gt", "state")), &state); err != nil {
		t.Fatalf("parse gt state: %v", err)
	}
	for child, parent := range map[string]string{"middle": "base", "top": "middle"} {
		if parents := state[child].Parents; len(parents) != 1 || parents[0].Ref != parent {
			t.Errorf("gt state %s parents = %v, want %s", child, parents, parent)
		}
	}
}

func TestShipGTAdoptsEmptyRootWithoutTrack(t *testing.T) {
	f := shipGTRepo(t)
	base := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-qc", "feature")
	shipGTReady(t, f)

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--parent", "main", "--tip-only", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if !strings.Contains(got, "tracked feature onto main") {
		t.Errorf("summary = %q, want root adoption", got)
	}
	for _, argv := range shipGTInvocations(t, f) {
		if argv[0] == "gt" {
			t.Fatalf("empty root adoption started graphite: %v", argv)
		}
	}
	state, err := gtStateQuery(t.Context(), render.Dir(f.Dir), "test")
	if err != nil {
		t.Fatal(err)
	}
	if parents := state["feature"].Parents; len(parents) != 1 || parents[0].Ref != "main" || parents[0].SHA != base {
		t.Errorf("feature parents = %v, want main at %s", parents, base)
	}
}

func TestShipGTAdoptsEmptyRootOntoAdvancedRemoteTrunk(t *testing.T) {
	f := shipGTRepo(t)
	base := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-qc", "feature")
	advanced := gitAt(t, f.Env(), f.Dir, "commit-tree", "HEAD^{tree}", "-p", base, "-m", "advance trunk")
	mustRun(t, f.Env(), f.Dir, "git", "push", "-q", "origin", advanced+":refs/heads/main")
	mustRun(t, f.Env(), f.Dir, "git", "fetch", "-q", "origin", "main")
	shipGTReady(t, f)

	got, _, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate", "--parent", "main", "--tip-only", "--no-watch", "--pr-body-file", writePRBody(t, "body.md", "why\n"))
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if !strings.Contains(got, "tracked feature onto main") || !strings.Contains(got, "submitted feature") {
		t.Errorf("summary = %q, want tracked and submitted feature", got)
	}
	for _, argv := range shipGTInvocations(t, f) {
		if argv[0] == "gt" {
			t.Fatalf("empty root adoption started graphite: %v", argv)
		}
	}
	mustRun(t, f.Env(), f.Dir, "git", "fetch", "-q", "origin", "feature")
	if count := gitAt(t, f.Env(), f.Dir, "rev-list", "--count", "origin/main..origin/feature"); count != "1" {
		t.Errorf("origin/main..origin/feature has %s commits, want only the new change", count)
	}
}

func TestShipGTAdoptsPublishedSingleCommitRootWithoutTrack(t *testing.T) {
	f := shipGTRepo(t)
	base := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-qc", "feature")
	writeShipFile(t, f.Dir, "feature.txt", "work\n")
	mustRun(t, f.Env(), f.Dir, "git", "add", "feature.txt")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qm", "feature")
	published := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD")
	mustRun(t, f.Env(), f.Dir, "git", "push", "-q", "origin", "feature")
	stubStackPRs(t, f, map[string]*stackPR{"feature": {Number: 42, Title: "feature", State: "OPEN", Base: "main", Head: published}})
	api := stubGTAPI(t)
	f.Decorate(api.ctx)
	api.prs["feature"] = 42
	advanced := gitAt(t, f.Env(), f.Dir, "commit-tree", base+"^{tree}", "-p", base, "-m", "advance trunk")
	mustRun(t, f.Env(), f.Dir, "git", "push", "-q", "origin", advanced+":refs/heads/main")
	mustRun(t, f.Env(), f.Dir, "git", "fetch", "-q", "origin", "main")
	shipResetLog(t, f)
	preview, _, err := runShipCmdFull(f.Context(), t, "--dry-run", "--no-commit", "--parent", "main", "--tip-only", "--no-watch")
	if err != nil || !strings.Contains(preview, "ccx records it without gt track") {
		t.Fatalf("dry run = %q, %v", preview, err)
	}

	got, _, err := runShipCmdFull(f.Context(), t, "--no-commit", "--parent", "main", "--tip-only", "--no-watch")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if !strings.Contains(got, "tracked feature onto main") || !strings.Contains(got, "submitted feature") {
		t.Errorf("summary = %q, want tracked and submitted feature", got)
	}
	if len(api.submits) != 1 || api.submits[0].entry.Action != gtapi.SubmitUpdate || api.submits[0].entry.PRNumber != 42 {
		t.Errorf("graphite submissions = %+v, want an update of existing PR #42", api.submits)
	}
	for _, argv := range shipGTInvocations(t, f) {
		if argv[0] == "gt" {
			t.Fatalf("published root adoption started graphite: %v", argv)
		}
	}
	mustRun(t, f.Env(), f.Dir, "git", "fetch", "-q", "origin", "feature")
	if count := gitAt(t, f.Env(), f.Dir, "rev-list", "--count", "origin/main..origin/feature"); count != "1" {
		t.Errorf("origin/main..origin/feature has %s commits, want only the published change", count)
	}
}

func TestShipGTAmend(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{"with message", []string{"--amend", "-m", "fix: frobnicate"}, []string{"git", "commit", "--amend", "-m", "fix: frobnicate"}},
		{"without message", []string{"--amend"}, []string{"git", "commit", "--amend", "--no-edit"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := shipGTFeature(t)
			args := append(append([]string{}, tt.args...), "--no-push")
			if _, err := runShipCmd(f.Context(), t, args...); err != nil {
				t.Fatalf("ship error = %v", err)
			}
			var commit []string
			for _, inv := range shipGTInvocations(t, f) {
				if inv[0] == "git" && inv[1] == "commit" {
					commit = inv
				}
				if inv[0] == "git" && inv[1] == "diff" && slices.Contains(inv, "--quiet") {
					t.Errorf("amend must not probe git diff --cached --quiet: %v", inv)
				}
			}
			if !reflect.DeepEqual(commit, tt.want) {
				t.Errorf("commit argv = %v, want %v", commit, tt.want)
			}
			if n := gitAt(t, f.Env(), f.Dir, "rev-list", "--count", "main..feature"); n != "1" {
				t.Errorf("feature holds %s commits over main, want the amended one", n)
			}
			if content := gitAt(t, f.Env(), f.Dir, "show", "HEAD:f.txt"); content != "dirty" {
				t.Errorf("HEAD:f.txt = %q, want the amended edit", content)
			}
		})
	}

	t.Run("amend on trunk refuses", func(t *testing.T) {
		f := shipGTRepo(t)
		shipGTReady(t, f)
		head := shipHead(t, f)

		_, err := runShipCmd(f.Context(), t, "--amend", "-m", "fix: frobnicate", "--no-push")
		if err == nil {
			t.Fatal("expected refusal, got nil")
		}
		wantErr := "ship: --amend on trunk is refused in the graphite lane — create a stacked branch instead (gt create)"
		if err.Error() != wantErr {
			t.Errorf("error = %q, want %q", err.Error(), wantErr)
		}
		assertNoCommit(t, shipGTInvocations(t, f))
		assertShipRefusedClean(t, f, head)
	})
}

func TestShipGTPathScoped(t *testing.T) {
	f := shipGTFeature(t)
	writeShipFile(t, f.Dir, "src/a.go", "a\n")
	writeShipFile(t, f.Dir, "docs/d.md", "d\n")

	if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "src/a.go", "docs"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := shipGTInvocations(t, f)
	assertInvocations(t, invocations, [][]string{
		nogtProbe,
		gitVersionProbe,
		{"git", "branch", "--show-current"},
		gtRealRefsArgv(t, f),
		{"git", "diff", "--cached", "--name-only", "--no-renames", "-z", "--", ":/", ":(top,exclude,literal)src/a.go", ":(top,exclude,literal)docs"},
		{"git", "ls-files", "-z", "--cached", "--", ":(literal)src/a.go", ":(literal)docs"},
		{"git", "ls-files", "-z", "--others", "--exclude-standard", "--", ":(literal)src/a.go", ":(literal)docs"},
		{"git", "add", "--pathspec-from-file=-", "--pathspec-file-nul"},
		{"git", "diff", "--cached", "--quiet", "--", "src/a.go", "docs"},
		{"git", "commit", "-m", "fix: frobnicate"},
		gtCommonDirArgv,
		gtRealRefsArgv(t, f),
		{"git", "branch", "--show-current"},
		{"git", "log", "-1", "--format=%h%x00%s"},
	})
	if names := gitAt(t, f.Env(), f.Dir, "show", "--name-only", "--format=", "HEAD"); names != "docs/d.md\nsrc/a.go" {
		t.Errorf("committed %q, want the scoped paths alone", names)
	}
	if status := gitAt(t, f.Env(), f.Dir, "status", "--porcelain"); status != "M f.txt" {
		t.Errorf("working copy = %q, want the unscoped edit left behind", status)
	}
}

func TestShipGTPathScopedPassesOverAnEmptyDirectory(t *testing.T) {
	f := shipGTFeature(t)
	writeShipFile(t, f.Dir, "src/a.go", "a\n")
	if err := os.Mkdir(filepath.Join(f.Dir, "empty"), 0o750); err != nil {
		t.Fatalf("mkdir empty: %v", err)
	}

	if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "src/a.go", "empty"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if names := gitAt(t, f.Env(), f.Dir, "show", "--name-only", "--format=", "HEAD"); names != "src/a.go" {
		t.Errorf("committed %q, want the file beside the empty directory", names)
	}
}

func TestShipGTPathScopedTakesAStagedDeletion(t *testing.T) {
	f := shipGTFeature(t)
	writeShipFile(t, f.Dir, "src/a.go", "a\n")
	gitAt(t, f.Env(), f.Dir, "rm", "-qf", "f.txt")

	if _, err := runShipCmd(f.Context(), t, "-m", "fix: drop f", "--no-push", "f.txt", "src/a.go"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if names := gitAt(t, f.Env(), f.Dir, "show", "--name-status", "--format=", "HEAD"); names != "D\tf.txt\nA\tsrc/a.go" {
		t.Errorf("committed %q, want the staged deletion and the added path", names)
	}
	if status := gitAt(t, f.Env(), f.Dir, "status", "--porcelain"); status != "" {
		t.Errorf("working copy = %q, want everything shipped", status)
	}
}

// TestShipGTHunkScoped drives the throwaway-index technique the gt lane borrows
// from the git lane: only the named hunk reaches the commit, the working copy
// file is never rewritten, and the real index is restored afterwards — which is
// what the temp GIT_INDEX_FILE buys, and what the repository can attest to.
func TestShipGTHunkScoped(t *testing.T) {
	f := shipGTRepo(t, vcstest.GTStack("feature"))
	writeShipFile(t, f.Dir, "f.txt", hunkBase)
	mustRun(t, f.Env(), f.Dir, "git", "add", "f.txt")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qm", "base")
	writeShipFile(t, f.Dir, "f.txt", hunkCurrent)
	writeShipHookFiles(t, f.Dir)
	shipResetLog(t, f)
	ref := hunkRefFor(t, "f.txt", hunkBase, hunkCurrent, 0)

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--only-hunk", ref, "f.txt")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := shipGTInvocations(t, f)
	blob := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD:f.txt")
	if want := "hooks hunk-skip · " + shipCommitted(t, f, vcs.Git) + " · branch feature · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	assertInvocations(t, invocations, [][]string{
		nogtProbe,
		{"git", "rev-parse", "--show-toplevel"},
		{"git", "ls-tree", "--full-tree", "-z", "--end-of-options", "HEAD", "--", "f.txt"},
		{"git", "show", "--end-of-options", "HEAD:f.txt"},
		gitVersionProbe,
		{"git", "branch", "--show-current"},
		gtRealRefsArgv(t, f),
		{"git", "read-tree", "HEAD"},
		{"git", "ls-tree", "--full-tree", "-z", "--end-of-options", "HEAD", "--", "f.txt"},
		{"git", "show", "--end-of-options", "HEAD:f.txt"},
		{"git", "ls-tree", "--full-tree", "-z", "--end-of-options", "HEAD", "--", "f.txt"},
		{"git", "hash-object", "-w", "--stdin"},
		{"git", "update-index", "--add", "--cacheinfo", "100644," + blob + ",f.txt"},
		{"git", "commit", "-m", "fix: frobnicate"},
		gtCommonDirArgv,
		gtRealRefsArgv(t, f),
		{"git", "restore", "--staged", "--", "f.txt"},
		{"git", "branch", "--show-current"},
		{"git", "log", "-1", "--format=%h%x00%s"},
	})
	if committed := gitAt(t, f.Env(), f.Dir, "show", "HEAD:f.txt"); committed != "A\nb\nc\nd\ne" {
		t.Errorf("HEAD:f.txt = %q, want the first hunk alone", committed)
	}
	if worktree := readFileStr(t, filepath.Join(f.Dir, "f.txt")); worktree != hunkCurrent {
		t.Errorf("worktree f.txt = %q, want it never rewritten", worktree)
	}
	if status := gitAt(t, f.Env(), f.Dir, "status", "--porcelain", "--", "f.txt"); status != "M f.txt" {
		t.Errorf("f.txt = %q, want the unselected hunk left uncommitted and unstaged", status)
	}
}

// TestShipGTHunkScopedRefusesALyingExitZero pins the hunk-scoped commit to the
// same gt boundary every other verb runs on. The verb here carries an env-only
// GIT_INDEX_FILE, and a runner that took the env but returned stdout alone would
// both trust the exit 0 and discard the sentence that contradicts it.
func TestShipGTHunkScopedRefusesALyingExitZero(t *testing.T) {
	_, gt := setupShipGT(t, false)
	if err := os.WriteFile("f.txt", []byte(hunkCurrent), 0o600); err != nil {
		t.Fatalf("write f.txt: %v", err)
	}
	t.Setenv("GIT_FILE_SHOW_BASE", hunkBase)
	root, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	writeShipHookFiles(t, root)
	ref := hunkRefFor(t, "f.txt", hunkBase, hunkCurrent, 0)
	const diagnostic = gtErrorPrefix + "Could not create newbranch: its parent is frozen."
	t.Setenv("GT_CREATE_STDERR", diagnostic)

	got, stderr, err := runShipCmdFull(gt.ctx(context.Background()), t, "-m", "fix: frobnicate", "--no-push", "--new-branch=newbranch", "--only-hunk", ref, "f.txt")
	if err == nil {
		t.Fatalf("ship reported %q, want a refusal", got)
	}
	want := "ship: gt create: exit 0 but reported an error: " + diagnostic
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
	if !strings.Contains(stderr, diagnostic) {
		t.Errorf("stderr = %q, want it to carry gt's own diagnostic", stderr)
	}
}

func shipGTUnrestacked(t *testing.T, file, content string) *vcstest.Fixture {
	t.Helper()
	f := shipGTRepo(t, vcstest.GTStack("base", "feature"))
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "base")
	writeShipFile(t, f.Dir, file, content)
	mustRun(t, f.Env(), f.Dir, "git", "add", file)
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qm", "base2")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "feature")
	shipGTReady(t, f)
	return f
}

func TestShipGTAutoRestack(t *testing.T) {
	f := shipGTUnrestacked(t, "base2.txt", "base2\n")

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if want := swept(vcs.Git, "f.txt") + shipCommitted(t, f, vcs.Git) + " · branch feature · restacked 1 branch · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if ran := shipGTRestackRuns(t, f); len(ran) > 0 {
		t.Errorf("ship ran gt restack in %v — the restack is git's now", ran)
	}
	if behind := gitAt(t, f.Env(), f.Dir, "rev-list", "--count", "feature..base"); behind != "0" {
		t.Errorf("base holds %s commit(s) feature does not, want the restack to have landed them under it", behind)
	}
}

// shipGTHeldParent is the parallel-lane shape: a two-branch stack whose lower
// branch a second working copy holds, and a trunk that moved under both. git
// refuses to rebase a branch a sibling checkout holds, so this is the topology
// every gt-driven restack stumbles on — declining the branch at exit 0 for
// some, dying on git's own exit 128 for others.
func shipGTHeldParent(t *testing.T) (*vcstest.Fixture, string) {
	t.Helper()
	f := shipGTRepo(t, vcstest.GTStack("base", "feature"))
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "main")
	writeShipFile(t, f.Dir, "trunk2.txt", "trunk2\n")
	mustRun(t, f.Env(), f.Dir, "git", "add", "trunk2.txt")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qm", "trunk2")
	mustRun(t, f.Env(), f.Dir, "git", "push", "-q", "origin", "main")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "feature")
	held := f.WorktreePath("held")
	mustRun(t, f.Env(), f.Dir, "git", "worktree", "add", "-q", held, "base")
	shipGTReady(t, f)
	return f, held
}

// TestShipGTRestacksAcrossWorktrees is build-docker-2x: a --no-push ship from a
// child refused "is checked out in …" over a parent another worktree held. The
// parent is that lane's, so the ship leaves it and says so.
func TestShipGTRestacksAcrossWorktrees(t *testing.T) {
	f, held := shipGTHeldParent(t)
	before := gitAt(t, f.Env(), held, "rev-parse", "HEAD")
	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--restack")
	if err != nil {
		t.Fatalf("ship = %v", err)
	}
	if want := "left base (checked out in " + held + ")"; !strings.Contains(got, want) {
		t.Errorf("summary = %q, want it to name %q", got, want)
	}
	if after := gitAt(t, f.Env(), held, "rev-parse", "HEAD"); after != before {
		t.Fatal("other checkout moved")
	}
	if dirt := gitAt(t, f.Env(), held, "status", "--porcelain"); dirt != "" {
		t.Fatalf("other checkout changed: %s", dirt)
	}
}

// shipGTRestackRuns names every working copy ship drove gt restack in. The
// restack moves refs with git replay and never checks a branch out, so the
// answer is always none — a gt run here is the sweep this replaced.
func shipGTRestackRuns(t *testing.T, f *vcstest.Fixture) []string {
	t.Helper()
	var dirs []string
	for _, r := range shipGTRecords(t, f) {
		if len(r.Argv) > 1 && r.Argv[0] == "gt" && r.Argv[1] == "restack" {
			dirs = append(dirs, r.Dir)
		}
	}
	return dirs
}

func TestShipGTRestacksAStackSpreadAcrossWorkingCopies(t *testing.T) {
	f := shipGTRepo(t, vcstest.GTStack("one", "two", "three"))
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "main")
	writeShipFile(t, f.Dir, "trunk2.txt", "trunk2\n")
	mustRun(t, f.Env(), f.Dir, "git", "add", "trunk2.txt")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qm", "trunk2")
	mustRun(t, f.Env(), f.Dir, "git", "push", "-q", "origin", "main")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "three")
	held := map[string]string{"one": f.WorktreePath("one"), "two": f.WorktreePath("two")}
	for branch, dir := range held {
		mustRun(t, f.Env(), f.Dir, "git", "worktree", "add", "-q", dir, branch)
	}
	shipGTReady(t, f)

	before := map[string]string{}
	for branch, dir := range held {
		before[branch] = gitAt(t, f.Env(), dir, "rev-parse", "HEAD")
	}
	if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push"); err != nil {
		t.Fatalf("ship = %v", err)
	}
	for branch, dir := range held {
		if got := gitAt(t, f.Env(), dir, "rev-parse", "HEAD"); got != before[branch] {
			t.Fatalf("%s moved", branch)
		}
		if dirt := gitAt(t, f.Env(), dir, "status", "--porcelain"); dirt != "" {
			t.Fatalf("%s changed: %s", branch, dirt)
		}
	}
}

func TestShipGTRestackAppliesPrintedRefUpdates(t *testing.T) {
	f, held := shipGTHeldParent(t)
	before := gitAt(t, f.Env(), held, "rev-parse", "HEAD")
	mustRun(t, f.Env(), held, "git", "switch", "--detach", "-q")
	mustRun(t, f.Env(), f.Dir, "git", "config", "replay.refAction", "print")
	shipResetLog(t, f)

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--restack")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if want := swept(vcs.Git, "f.txt") + shipCommitted(t, f, vcs.Git) + " · branch feature · restacked 2 branches · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	for _, pair := range [][2]string{{"base", "main"}, {"feature", "base"}} {
		if behind := gitAt(t, f.Env(), f.Dir, "rev-list", "--count", pair[0]+".."+pair[1]); behind != "0" {
			t.Errorf("%s sits off %s by %s commit(s) — the printed ref updates were not applied", pair[0], pair[1], behind)
		}
	}
	if head, want := gitAt(t, f.Env(), held, "rev-parse", "HEAD"), before; head != want {
		t.Errorf("held HEAD = %s, want the restacked base %s", head, want)
	}
}

// TestShipGTRestackLeavesARestackedBranchAlone pins that a restack rewrites only
// what sits off its parent. A branch moved needlessly is a branch whose shas no
// longer match the pull request they were pushed as, and the force-push that
// follows is one nobody asked for.
func TestShipGTRestackLeavesARestackedBranchAlone(t *testing.T) {
	f := shipGTRepo(t, vcstest.GTStack("base", "feature"))
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "base")
	writeShipFile(t, f.Dir, "base2.txt", "base2\n")
	mustRun(t, f.Env(), f.Dir, "git", "add", "base2.txt")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qm", "base2")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "feature")
	shipGTReady(t, f)
	before := gitAt(t, f.Env(), f.Dir, "rev-parse", "base")

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if want := swept(vcs.Git, "f.txt") + shipCommitted(t, f, vcs.Git) + " · branch feature · restacked 1 branch · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if after := gitAt(t, f.Env(), f.Dir, "rev-parse", "base"); after != before {
		t.Errorf("base moved from %s to %s — it already sat on trunk and nothing asked it to move", before, after)
	}
}

func TestShipGTRestackKeepsAHolderUncommittedWork(t *testing.T) {
	f, held := shipGTHeldParent(t)
	writeShipFile(t, held, "scratch.txt", "work in progress\n")
	writeShipFile(t, held, "base.txt", "edited\n")
	writeShipFile(t, held, "staged.txt", "staged\n")
	mustRun(t, f.Env(), held, "git", "add", "staged.txt")
	before := gitAt(t, f.Env(), held, "status", "--porcelain")

	if _, shipErr := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push"); shipErr != nil {
		t.Fatalf("ship = %v", shipErr)
	}
	if after := gitAt(t, f.Env(), held, "status", "--porcelain"); after != before {
		t.Errorf("held status = %q, want %q — every kind of pending work back as it was, staged work included", after, before)
	}
	for name, want := range map[string]string{"scratch.txt": "work in progress\n", "base.txt": "edited\n", "staged.txt": "staged\n"} {
		body, err := os.ReadFile(filepath.Join(held, name))
		if err != nil || string(body) != want {
			t.Errorf("%s = %q (%v), want %q", name, body, err, want)
		}
	}
	if head, want := gitAt(t, f.Env(), held, "rev-parse", "HEAD"), gitAt(t, f.Env(), f.Dir, "rev-parse", "base"); head != want {
		t.Errorf("held HEAD = %s, want the restacked base %s", head, want)
	}
	if stashes := gitAt(t, f.Env(), f.Dir, "stash", "list"); stashes != "" {
		t.Errorf("stash list = %q, want nothing — the snapshot is a commit, never an entry on the shared stack", stashes)
	}
}

func shipGTConflicting(t *testing.T) *vcstest.Fixture {
	t.Helper()
	f := shipGTRepo(t, vcstest.GTStack("base"))
	writeShipFile(t, f.Dir, "c.txt", "base\n")
	mustRun(t, f.Env(), f.Dir, "git", "add", "c.txt")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qm", "c")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-qc", "feature")
	writeShipFile(t, f.Dir, "c.txt", "feature\n")
	mustRun(t, f.Env(), f.Dir, "git", "add", "c.txt")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qm", "feature")
	mustRun(t, f.Env(), f.Dir, "gt", "track", "-f", "--no-interactive")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "base")
	writeShipFile(t, f.Dir, "c.txt", "conflicting\n")
	mustRun(t, f.Env(), f.Dir, "git", "add", "c.txt")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qm", "c conflict")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "feature")
	shipGTReady(t, f)
	return f
}

// TestShipGTRestackConflictRestoresAHolder pins the failure path's own promise.
// A holder whose branch the replay never reached is left exactly as it was:
// the snapshot taken from it is a commit that touched neither its tree nor the
// stash stack, so there is nothing to put back and nothing left behind.
func TestShipGTRestackConflictRestoresAHolder(t *testing.T) {
	f := shipGTConflicting(t)
	held := f.WorktreePath("held")
	mustRun(t, f.Env(), f.Dir, "git", "worktree", "add", "-q", held, "base")
	writeShipFile(t, held, "scratch.txt", "work in progress\n")
	shipResetLog(t, f)

	if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push"); err == nil {
		t.Fatal("want the restack conflict")
	}
	if dirt := gitAt(t, f.Env(), held, "status", "--porcelain"); dirt != "?? scratch.txt" {
		t.Errorf("held status = %q, want the untracked scratch.txt back after the conflict", dirt)
	}
	if stashes := gitAt(t, f.Env(), f.Dir, "stash", "list"); stashes != "" {
		t.Errorf("stash list = %q, want nothing left behind", stashes)
	}
}

func TestShipGTAutoRestackConflict(t *testing.T) {
	f := shipGTConflicting(t)

	_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	want := gtStuck("ship", (&errRestackConflict{Branch: "feature", Onto: "base", Dir: f.Dir}).Error(), gtStuckSuffix(shipOpts{noPush: true}))
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
	if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s", "feature"); subject != "fix: frobnicate" {
		t.Errorf("feature tip = %q, want the commit that ran before the restack", subject)
	}
}

func TestShipGTNoCommitRestackConflict(t *testing.T) {
	f := shipGTConflicting(t)
	mustRun(t, f.Env(), f.Dir, "git", "checkout", "--", "f.txt")
	shipResetLog(t, f)

	_, err := runShipCmd(f.Context(), t, "--no-commit", "--no-watch", "--no-pr")

	if err == nil || !strings.Contains(err.Error(), "ccx vcs stack continue") || strings.Contains(err.Error(), "gt restack") {
		t.Fatalf("conflict = %v", err)
	}
	if strings.Contains(err.Error(), gtResumeCmd(shipOpts{})) {
		t.Errorf("error = %v, want no resume line — it would restate the command that just ran", err)
	}
}

func TestShipGTLandedRestackConflictResumes(t *testing.T) {
	for _, tt := range []struct {
		name  string
		paths []string
	}{
		{name: "unscoped"},
		{name: "path scoped", paths: []string{"f.txt"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := shipGTConflicting(t)
			mustRun(t, f.Env(), f.Dir, "git", "checkout", "--", "f.txt")
			shipResetLog(t, f)

			_, err := runShipCmd(f.Context(), t, append([]string{"-m", "fix: frobnicate", "--no-watch", "--no-pr"}, tt.paths...)...)

			if err == nil || !strings.Contains(err.Error(), "ccx vcs stack continue") || strings.Contains(err.Error(), "gt restack") {
				t.Fatalf("conflict = %v", err)
			}
		})
	}
}

func TestShipGTResumeAfterRestackConflict(t *testing.T) {
	f := shipGTConflicting(t)

	_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch", "--no-pr")
	if err == nil {
		t.Fatal("want the restack conflict")
	}
	if !strings.Contains(err.Error(), "ccx vcs stack continue") {
		t.Fatalf("conflict = %v", err)
	}
	run, err := stackOnlyTestRun(filepath.Join(f.Dir, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	source := shipHead(t, f)
	writeShipFile(t, run.Conflict.Workspace, "c.txt", "resolved\n")
	mustRun(t, f.Env(), run.Conflict.Workspace, "git", "add", "c.txt")
	shipResetLog(t, f)
	if _, _, err := runStackCmd(t, f, "continue"); err != nil {
		t.Fatalf("continue: %v", err)
	}

	invocations := shipGTInvocations(t, f)
	var verbs []string
	for _, inv := range invocations {
		if len(inv) > 1 && inv[0] == "gt" {
			verbs = append(verbs, inv[1])
		}
	}
	if slices.Contains(verbs, "restack") {
		t.Errorf("resume restacked again: %v", verbs)
	}
	for _, cut := range []string{"create", "modify", "add"} {
		if slices.Contains(verbs, cut) {
			t.Errorf("resume ran gt %s, but --no-commit cuts no commit: %v", cut, verbs)
		}
	}
	if refs := gtPushedRefs(invocations); !slices.Equal(refs, []string{"base", "feature"}) {
		t.Errorf("resume pushed %v, want the whole downstack base, feature", refs)
	}
	for _, branch := range []string{"base", "feature"} {
		if !gitBranchExists(t, f.Env(), f.RemoteDir, branch) {
			t.Errorf("origin lacks %s — the resume submit never pushed it", branch)
		}
	}
	if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s", "feature"); subject != "fix: frobnicate" {
		t.Errorf("feature tip = %q, want the commit the first ship landed", subject)
	}
	published := gitAt(t, f.Env(), f.RemoteDir, "rev-parse", "feature")
	base := gitAt(t, f.Env(), f.RemoteDir, "rev-parse", "base")
	if behind := gitAt(t, f.Env(), f.Dir, "rev-list", "--count", published+".."+base); behind != "0" {
		t.Errorf("published base holds %s commit(s) published feature does not", behind)
	}
	if got := gitAt(t, f.Env(), f.Dir, "show", published+":c.txt"); got != "resolved" {
		t.Fatalf("published conflict resolution = %q", got)
	}
	if got := shipHead(t, f); got == source || got != published {
		t.Fatalf("source = %s, want it moved onto the published resolution %s", got, published)
	}
}

func TestGTStuck(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		o    shipOpts
		want string
	}{
		{
			name: "no-commit cut nothing, so the same command is the way back in",
			o:    shipOpts{noCommit: true, prTitle: []string{"fix: 🐛 the widget"}},
			want: "ship: stuck. Nothing was committed and the working copy is untouched, so re-run this same command once it is fixed.",
		},
		{
			name: "no-push has nothing to resume",
			o:    shipOpts{noPush: true},
			want: "ship: stuck. The commit already landed and nothing was pushed, so there is nothing left to re-run.",
		},
		{
			name: "a push names the resume that submits it",
			o:    shipOpts{},
			want: "ship: stuck. The commit already landed, so a plain re-run refuses as an empty commit — submit it with: ccx vcs ship --no-commit",
		},
		{
			name: "the pr flags are restated as the caller spelled them",
			o:    shipOpts{draft: true, prTitle: []string{"fix: 🐛 the widget"}, prBodyFile: []string{"-"}},
			want: `ship: stuck. The commit already landed, so a plain re-run refuses as an empty commit — submit it with: ccx vcs ship --no-commit --draft --pr-title "fix: 🐛 the widget" --pr-body-file "-"`,
		},
		{
			name: "tip-only recovery preserves the ancestor boundary and pr flags",
			o:    shipOpts{tipOnly: true, draft: true, prTitle: []string{"fix: 🐛 the widget"}, prBodyFile: []string{"-"}},
			want: `ship: stuck. The commit already landed, so a plain re-run refuses as an empty commit — submit it with: ccx vcs ship --no-commit --tip-only --draft --pr-title "fix: 🐛 the widget" --pr-body-file "-"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := gtStuck("ship", "stuck", gtStuckSuffix(tt.o)); got != tt.want {
				t.Errorf("gtStuck() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestShipGTYoloImpliesNoVerify(t *testing.T) {
	f := shipGTRepo(t, vcstest.GTStack("feature"))
	shipHookRepo(t, f, vcs.Git, 0, "", "f1.go")

	if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--yolo"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	var commit []string
	for _, inv := range shipGTInvocations(t, f) {
		if inv[0] == "uvx" {
			t.Errorf("uvx invoked despite --yolo: %v", inv)
		}
		if inv[0] == "git" && inv[1] == "commit" {
			commit = inv
		}
	}
	want := []string{"git", "commit", "-m", "fix: frobnicate", "--no-verify"}
	if !reflect.DeepEqual(commit, want) {
		t.Errorf("commit argv = %v, want %v", commit, want)
	}
}

func TestShipGTRefusals(t *testing.T) {
	t.Run("staged empty", func(t *testing.T) {
		f := shipGTRepo(t)
		shipGTLevel(t, f, "feature")
		shipResetLog(t, f)
		head := shipHead(t, f)

		_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
		wantErr := "ship: nothing to commit, and the branch carries nothing above main — nothing to submit"
		if err == nil || err.Error() != wantErr {
			t.Fatalf("error = %v, want %q", err, wantErr)
		}
		assertNoCommit(t, shipGTInvocations(t, f))
		if got := shipHead(t, f); got != head {
			t.Errorf("HEAD moved to %s, want the pre-ship %s", got, head)
		}
	})

	t.Run("untracked branch auto-tracks", func(t *testing.T) {
		f := shipGTRepo(t)
		shipGTUntracked(t, f, "feature")
		oldFeature := gitAt(t, f.Env(), f.Dir, "rev-parse", "feature")
		shipGTReady(t, f)

		got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		invocations := shipGTInvocations(t, f)
		if want := `tracked feature onto main · ` + swept(vcs.Git, "f.txt") + shipCommitted(t, f, vcs.Git) + " · branch feature · not pushed"; got != want {
			t.Errorf("summary = %q, want %q", got, want)
		}
		mainHead := gitAt(t, f.Env(), f.Dir, "rev-parse", "main")
		assertInvocations(t, invocations, [][]string{
			nogtProbe,
			gitVersionProbe,
			{"git", "branch", "--show-current"},
			gtRealRefsArgv(t, f),
			gtRealRefsArgv(t, f),
			{"git", "rev-parse", "--verify", "refs/heads/feature"},
			{"git", "config", "--get", "branch.HEAD.remote"},
			{"git", "show-ref", "--verify", "--quiet", "refs/remotes/origin/main"},
			{"git", "rev-list", "refs/remotes/origin/main..refs/heads/feature"},
			{"git", "config", "--get", "branch.HEAD.remote"},
			{"git", "show-ref", "--verify", "--quiet", "refs/remotes/origin/main"},
			{"git", "rev-parse", "--verify", "refs/heads/feature"},
			{"git", "rev-list", "--parents", "refs/remotes/origin/main.." + oldFeature},
			{"git", "for-each-ref", "--format=%(objectname) %(refname:lstrip=2)", "refs/heads/"},
			{"git", "merge-base", oldFeature, "refs/remotes/origin/main"},
			{"git", "rev-parse", "--verify", "--quiet", "refs/heads/main"},
			{"git", "rev-parse", "--path-format=absolute", "--git-path", "rebase-merge"},
			{"git", "rev-parse", "--path-format=absolute", "--git-path", "rebase-apply"},
			{"git", "rev-parse", "--verify", "--quiet", "refs/heads/main"},
			{"git", "merge-base", mainHead, "refs/heads/feature"},
			{"git", "merge-base", "--is-ancestor", mainHead, "refs/heads/feature"},
			{"git", "rev-parse", "--verify", "--quiet", "refs/heads/main"},
			{"git", "rev-parse", "--path-format=absolute", "--git-path", "rebase-merge"},
			{"git", "rev-parse", "--path-format=absolute", "--git-path", "rebase-apply"},
			{"git", "rev-parse", "--verify", "--quiet", "refs/heads/main"},
			{"git", "merge-base", mainHead, "refs/heads/feature"},
			{"git", "merge-base", "--is-ancestor", mainHead, "refs/heads/feature"},
			{"git", "config", "--get", "branch.HEAD.remote"},
			{"git", "show-ref", "--verify", "--quiet", "refs/remotes/origin/main"},
			{"git", "rev-parse", "--verify", "refs/heads/feature"},
			{"git", "merge-base", "--is-ancestor", oldFeature, "refs/remotes/origin/main"},
			{"git", "show", "-s", "--format=%P", "refs/heads/feature"},
			{"git", "merge-base", "--is-ancestor", mainHead, "refs/remotes/origin/main"},
			gtCommonDirArgv,
			gtRealRefsArgv(t, f),
			{"git", "rev-parse", "--verify", "refs/heads/feature"},
			{"git", "diff", "--cached", "--name-status", "--no-renames", "-z"},
			{"git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/"},
			{"git", "add", "-A", "--verbose", "--", ":/"},
			{"git", "diff", "--cached", "--quiet"},
			{"git", "commit", "-m", "fix: frobnicate"},
			gtCommonDirArgv,
			gtRealRefsArgv(t, f),
			{"git", "branch", "--show-current"},
			{"git", "log", "-1", "--format=%h%x00%s"},
		})
	})

	// --parent names a branch gt cannot find, which is a track gt itself refuses
	// — the refusal below is ccx's answer to gt's own exit 1, not to a knob.
	t.Run("untracked branch auto-track fails", func(t *testing.T) {
		f := shipGTRepo(t)
		shipGTUntracked(t, f, "feature")
		shipGTReady(t, f)
		head := shipHead(t, f)
		shipResetLog(t, f)

		_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--parent", "nope")
		if err == nil {
			t.Fatal("expected refusal, got nil")
		}
		wantErr := "ship: gt track could not adopt feature onto nope — pass --no-gt to ship it without graphite"
		if err.Error() != wantErr {
			t.Errorf("error = %q, want %q", err.Error(), wantErr)
		}
		invocations := shipGTInvocations(t, f)
		assertInvocations(t, invocations, [][]string{
			nogtProbe,
			gitVersionProbe,
			{"git", "branch", "--show-current"},
			gtRealRefsArgv(t, f),
			gtRealRefsArgv(t, f),
			{"git", "branch", "--show-current"},
			{"git", "rev-parse", "--verify", "refs/heads/feature"},
			{"git", "rev-parse", "--verify", "--quiet", "refs/heads/nope"},
			{"git", "ls-remote", "--heads", "origin", "refs/heads/nope"},
			{"gt", "track", "feature", "--parent", "nope", "--no-interactive"},
		})
		assertShipRefusedClean(t, f, head)
	})

	// The refusal above replaces gt's sentence with the one step that fixes it,
	// which is exactly why gt's own words must reach the reader some other way:
	// on stderr as gt wrote them, and behind the advice as its cause.
	t.Run("an auto-track failure surfaces gt's error and keeps it as the cause", func(t *testing.T) {
		f := shipGTRepo(t)
		shipGTUntracked(t, f, "feature")
		shipGTReady(t, f)
		head := shipHead(t, f)

		_, errOut, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--parent", "nope")
		if err == nil {
			t.Fatal("expected refusal, got nil")
		}
		wantErr := "ship: gt track could not adopt feature onto nope — pass --no-gt to ship it without graphite"
		if err.Error() != wantErr {
			t.Errorf("error = %q, want %q", err.Error(), wantErr)
		}
		if line := gtErrorPrefix + "Could not find branch nope."; !strings.Contains(errOut, line) {
			t.Errorf("stderr = %q, want it to carry gt's own error %q", errOut, line)
		}
		var gtErr *gtError
		if !errors.As(err, &gtErr) {
			t.Errorf("errors.As reached no *gtError through %#v — the advice discarded gt's failure", err)
		}
		assertNoCommit(t, shipGTInvocations(t, f))
		assertShipRefusedClean(t, f, head)
	})

	// gt track exits 0 while reporting a branch it refused to adopt, and ccx has
	// no second oracle for a parent gt never wrote — so the ERROR: is the verdict.
	t.Run("a track that reports an error at exit 0 still refuses", func(t *testing.T) {
		log, gt := setupShipGT(t, false)
		setGTState(t, `{"main":{"trunk":true}}`)
		line := gtErrorPrefix + "Cannot track feature: it has no commits of its own."
		t.Setenv("GT_TRACK_STDERR", line)
		t.Setenv("GIT_NO_REMOTE_TRUNK", "1")

		_, errOut, err := runShipCmdFull(gt.ctx(context.Background()), t, "-m", "fix: frobnicate", "--no-push")
		if err == nil {
			t.Fatal("expected refusal, got nil")
		}
		wantErr := "ship: gt track could not adopt feature — name the branch it was cut from with --parent <branch>, or pass --no-gt"
		if err.Error() != wantErr {
			t.Errorf("error = %q, want %q", err.Error(), wantErr)
		}
		if !strings.Contains(errOut, line) {
			t.Errorf("stderr = %q, want it to carry gt's own error %q", errOut, line)
		}
		var gtErr *gtError
		if !errors.As(err, &gtErr) || gtErr.Code != 0 {
			t.Errorf("errors.As reached %#v, want the exit-0 gt failure — the ERROR: was read as a success", err)
		}
		// The refusal lands on gt's word alone: a state re-read never runs, so
		// nothing but the ERROR: could have produced it.
		assertInvocations(t, readInvocations(t, log), [][]string{
			nogtProbe,
			gitVersionProbe,
			{"git", "branch", "--show-current"},
			gtCommonDirArgv,
			gtRefsArgv(),
			gtRefsArgv(),
			{"git", "rev-parse", "--verify", "refs/heads/feature"},
			{"git", "config", "--get", "branch.HEAD.remote"},
			{"git", "show-ref", "--verify", "--quiet", "refs/remotes/origin/main"},
			{"gt", "track", "feature", "-f", "--no-interactive"},
		})
	})
}

// TestShipGTExitZeroErrorRefuses covers the gt verbs ship has no second oracle
// for. gt exits 0 while printing an ERROR: naming work it did not do, so for
// these the sentence is the verdict — and the policy is a per-call-site
// argument, which is why each site is pinned rather than one standing in for
// the rest.
func TestShipGTExitZeroErrorRefuses(t *testing.T) {
	tests := []struct {
		name       string
		env        string
		wantPrefix string
	}{
		{name: "gt create", env: "GT_CREATE_STDERR", wantPrefix: "ship: gt create: exit 0 but reported an error:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, gt := setupShipGT(t, false)
			line := gtErrorPrefix + "Could not reach the Graphite server."
			t.Setenv(tt.env, line)

			out, _, err := runShipCmdFull(gt.ctx(context.Background()), t, "-m", "fix: frobnicate", "--no-push", "--new-branch=newbranch")
			if err == nil {
				t.Fatalf("ship reported %q, want a refusal — gt exited 0 saying it did not do the work", out)
			}
			if !strings.HasPrefix(err.Error(), tt.wantPrefix) || !strings.Contains(err.Error(), line) {
				t.Errorf("error = %q, want it to lead with %q and carry %q", err.Error(), tt.wantPrefix, line)
			}
		})
	}
}

func submitAdvice(problem string) string {
	return gtStuck("ship", problem, gtStuckSuffix(shipOpts{}))
}

// TestShipGTSubmitFailures drives every refusal the API submit path can meet:
// the typed gtapi errors, the stale push lease, and the per-branch refusal
// whose report must name both the branches that landed and the ones that did
// not.
func TestShipGTSubmitFailures(t *testing.T) {
	t.Run("unauthorized becomes the auth advice", func(t *testing.T) {
		setupShipGT(t, false)
		api := stubGTAPI(t)
		api.unauthorized = true

		_, err := runShipCmd(api.ctx(context.Background()), t, "-m", "fix: frobnicate")
		want := submitAdvice("graphite auth required — run gt auth")
		if err == nil || err.Error() != want {
			t.Fatalf("error = %v, want %q", err, want)
		}
		if !errors.Is(err, gtapi.ErrUnauthorized) {
			t.Error("errors.Is did not reach gtapi.ErrUnauthorized behind the advice")
		}
	})

	t.Run("an unsynced repo refuses before any push", func(t *testing.T) {
		log, _ := setupShipGT(t, false)
		api := stubGTAPI(t)
		api.synced = gtapi.RepoNotSyncedAddable

		_, err := runShipCmd(api.ctx(context.Background()), t, "-m", "fix: frobnicate")
		want := submitAdvice("graphite does not sync yasyf/cc-context (NOT_SYNCED_ADDABLE) — add the repo at app.graphite.dev, or stack it on GitHub with git config ccx.stack github")
		if err == nil || err.Error() != want {
			t.Fatalf("error = %v, want %q", err, want)
		}
		if refs := gtPushedRefs(readInvocations(t, log)); refs != nil {
			t.Errorf("pushed %v before the sync refusal", refs)
		}
	})

	t.Run("a synced verdict is asked for once", func(t *testing.T) {
		setupShipGT(t, false)
		api := stubGTAPI(t)

		for range 2 {
			if _, err := runShipCmd(api.ctx(context.Background()), t, "-m", "fix: frobnicate"); err != nil {
				t.Fatalf("ship error = %v", err)
			}
		}
		if n := api.routeCount("/graphite/cli/is-repo-synced"); n != 1 {
			t.Errorf("is-repo-synced requests = %d, want the second ship served from cache", n)
		}
		if n := api.routeCount("/graphite/cli/pull-request-info"); n != 3 {
			t.Errorf("pull-request-info requests = %d, want one per ship plus the second's queue check on the branch the first submitted — only the sync verdict caches", n)
		}
	})

	t.Run("an unsynced verdict is re-asked", func(t *testing.T) {
		setupShipGT(t, false)
		api := stubGTAPI(t)
		api.synced = gtapi.RepoNotSyncedAddable

		for range 2 {
			if _, err := runShipCmd(api.ctx(context.Background()), t, "-m", "fix: frobnicate"); err == nil {
				t.Fatal("ship succeeded against an unsynced repo")
			}
		}
		if n := api.routeCount("/graphite/cli/is-repo-synced"); n != 2 {
			t.Errorf("is-repo-synced requests = %d, want a refusal nobody caches", n)
		}
	})

	t.Run("a pre-submit refusal wraps verbatim", func(t *testing.T) {
		log, _ := setupShipGT(t, false)
		api := stubGTAPI(t)
		api.presubmitError = "repo not initialized"

		_, err := runShipCmd(api.ctx(context.Background()), t, "-m", "fix: frobnicate")
		if err == nil || !strings.Contains(err.Error(), "ship: gtapi: pre-submit-pull-requests: repo not initialized") {
			t.Fatalf("error = %v, want the pre-submit refusal wrapped verbatim", err)
		}
		if refs := gtPushedRefs(readInvocations(t, log)); refs != nil {
			t.Errorf("pushed %v before the pre-submit refusal", refs)
		}
	})

	t.Run("a stale lease is the remote-changed advice", func(t *testing.T) {
		log, _ := setupShipGT(t, false)
		api := stubGTAPI(t)
		lease := "cafecafecafecafecafecafecafecafecafecafe"
		recorded := gtmeta.Version{HeadSha: lease, BaseSha: "deadbeef", BaseName: "main"}
		if err := gtmeta.RecordSubmitted(api.ctx(t.Context()), os.Getenv("GT_META_DIR"), map[string]gtmeta.Version{"feature": recorded}); err != nil {
			t.Fatalf("seed last_submitted_version: %v", err)
		}
		t.Setenv("GIT_LEASE_STALE", "1")

		_, err := runShipCmd(api.ctx(context.Background()), t, "-m", "fix: frobnicate")
		want := submitAdvice("remote feature changed since last submit, by a push this repository did not make — fetch it and fold in what it added, then submit again")
		if err == nil || err.Error() != want {
			t.Fatalf("error = %v, want %q", err, want)
		}
		var push []string
		for _, inv := range readInvocations(t, log) {
			if len(inv) > 1 && inv[0] == "git" && inv[1] == "push" {
				push = inv
			}
		}
		if want := gtPushInv(gtLeasedHead("feature", vcstest.GraphiteLeafSHA, lease)); !reflect.DeepEqual(push, want) {
			t.Errorf("push argv = %v, want the recorded lease pinned: %v", push, want)
		}
	})

	t.Run("a per-branch refusal names both sides", func(t *testing.T) {
		setupShipGT(t, true)
		api := stubGTAPI(t)
		t.Setenv("GIT_BRANCH", "feature2")
		setGTState(t, `{"main":{"trunk":true},"feature":{"parents":[{"ref":"main","sha":"deadbeef"}]},`+
			`"feature2":{"parents":[{"ref":"feature","sha":"beadfeed"}]}}`)
		api.submitErrors["feature2"] = "base branch not found"
		api.prs["feature"] = 41

		_, err := runShipCmd(api.ctx(context.Background()), t, "-m", "fix: frobnicate")
		want := submitAdvice("graphite refused feature2 (base branch not found); every branch is already pushed; landed feature → PR #41")
		if err == nil || err.Error() != want {
			t.Fatalf("error = %v, want %q", err, want)
		}
		// Both branches pushed before the refusal, so both leases track the
		// remote heads this run moved; feature sits on trunk, so its base is
		// the remote trunk's head.
		last, lerr := gtmeta.LastSubmitted(api.ctx(t.Context()), os.Getenv("GT_META_DIR"))
		if lerr != nil {
			t.Fatalf("LastSubmitted: %v", lerr)
		}
		want1 := gtmeta.Version{HeadSha: "beadfeed", BaseSha: fakeTrunkSHA, BaseName: "main"}
		if last["feature"] != want1 {
			t.Errorf("feature last_submitted_version = %+v, want %+v", last["feature"], want1)
		}
		want2 := gtmeta.Version{HeadSha: vcstest.GraphiteLeafSHA, BaseSha: "beadfeed", BaseName: "feature"}
		if last["feature2"] != want2 {
			t.Errorf("feature2 last_submitted_version = %+v, want %+v", last["feature2"], want2)
		}
	})
}

// TestShipGTResubmitUpdates covers the entry contract's other half: a branch
// whose pull request is already open submits as an update naming it, and
// restates no title, so a hand-edited description survives the re-ship.
func TestShipGTResubmitUpdates(t *testing.T) {
	setupShipGT(t, false)
	api := stubGTAPI(t)
	api.prs["feature"] = 41

	if _, err := runShipCmd(api.ctx(context.Background()), t, "-m", "fix: frobnicate"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	entry := api.submitEntry("feature")
	if entry.Action != gtapi.SubmitUpdate || entry.PRNumber != 41 {
		t.Errorf("entry = %+v, want an update naming PR 41", entry)
	}
	if entry.Title != nil {
		t.Errorf("entry restated the title %q, which would overwrite a hand-edited one", *entry.Title)
	}
}

// TestShipGTSubmitsAnUpdateAndACreateSeparately covers the mixed stack that
// broke in production: the branch below already has a pull request and the one
// above does not, so the two actions have to go up as two posts rather than as
// one array carrying both.
func TestShipGTSubmitsAnUpdateAndACreateSeparately(t *testing.T) {
	setupShipGT(t, false)
	api := stubGTAPI(t)
	api.prs["feature"] = 41
	t.Setenv("GIT_BRANCH", "feature2")
	setGTState(t, `{"main":{"trunk":true},"feature":{"parents":[{"ref":"main","sha":"deadbeef"}]},`+
		`"feature2":{"parents":[{"ref":"feature","sha":"beadfeed"}]}}`)

	if _, err := runShipCmd(api.ctx(context.Background()), t, "-m", "fix: frobnicate"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if heads := api.submitHeads(); !slices.Equal(heads, []string{"feature", "feature2"}) {
		t.Fatalf("submit posts = %v, want one per branch bottom-up: feature, feature2", heads)
	}
	for i, body := range api.submitBodies() {
		var req struct {
			PRs []json.RawMessage `json:"prs"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatalf("decode submit %d: %v", i, err)
		}
		if len(req.PRs) != 1 {
			t.Errorf("submit %d carried %d entries, want the update and the create posted apart", i, len(req.PRs))
		}
	}
	if update := api.submitEntry("feature"); update.Action != gtapi.SubmitUpdate || update.PRNumber != 41 {
		t.Errorf("feature entry = %+v, want an update naming PR 41", update)
	}
	create := api.submitEntry("feature2")
	if create.Action != gtapi.SubmitCreate || create.PRNumber != 0 {
		t.Errorf("feature2 entry = %+v, want a create naming no pull request", create)
	}
	if create.Title == nil || *create.Title != "fix: frobnicate" {
		t.Errorf("feature2 title = %v, want the commit subject graphite needs to create", create.Title)
	}
}

func TestShipGTClaimsWhatTheSubmitOpenedAndUpdated(t *testing.T) {
	log, _ := setupShipGT(t, false)
	writeShipExecutable(t, "bin", "cci", "#!/bin/sh\nprintf '%s\\0' cci \"$@\" '' >> \"$SHIP_LOG\"\n")
	t.Setenv(envClaudeSessionKey, "sess-abc")
	t.Setenv(envCodexThreadKey, "")
	api := stubGTAPI(t)
	api.prs["feature"] = 41
	t.Setenv("GIT_BRANCH", "feature2")
	setGTState(t, `{"main":{"trunk":true},"feature":{"parents":[{"ref":"main","sha":"deadbeef"}]},`+
		`"feature2":{"parents":[{"ref":"feature","sha":"beadfeed"}]}}`)

	if _, err := runShipCmd(api.ctx(context.Background()), t, "-m", "fix: frobnicate"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	var claims [][]string
	for _, inv := range readInvocations(t, log) {
		if inv[0] == "cci" && inv[1] == "claim" {
			claims = append(claims, inv)
		}
	}
	assertInvocations(t, claims, [][]string{
		{"cci", "claim", "--rel", "opened", "--pr", fakePRRepo + "#100", "--branch", "feature2"},
		{"cci", "claim", "--rel", "updated", "--pr", fakePRRepo + "#41"},
	})
}

// TestShipGTEmptySubjectRefusesBeforeTheSubmit covers the one field graphite
// requires on a create that ccx derives rather than being given: a commit with
// no subject leaves no title, so the submit refuses before it pushes anything.
func TestShipGTEmptySubjectRefusesBeforeTheSubmit(t *testing.T) {
	log, _ := setupShipGT(t, false)
	api := stubGTAPI(t)
	t.Setenv("GIT_LOG_SUBJECT", "")

	_, err := runShipCmd(api.ctx(context.Background()), t, "-m", "fix: frobnicate")
	want := "ship: the first commit on feature above main has an empty subject, and graphite needs a title to create a pull request — give that commit a subject line"
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
	if refs := gtPushedRefs(readInvocations(t, log)); refs != nil {
		t.Errorf("pushed %v despite having no title to submit", refs)
	}
	if heads := api.submitHeads(); len(heads) != 0 {
		t.Errorf("submitted %v despite having no title", heads)
	}
}

// TestShipGTSubmitsOneEntryPerPost pins the contract recovered from
// graphite-cli: a stack goes up one entry per POST, base first, however deep it
// is, and every branch moves in one atomic push before the first POST.
func TestShipGTSubmitsOneEntryPerPost(t *testing.T) {
	log, _ := setupShipGT(t, false)
	api := stubGTAPI(t)
	t.Setenv("GIT_BRANCH", "feature2")
	setGTState(t, `{"main":{"trunk":true},"base":{"parents":[{"ref":"main","sha":"deadbeef"}]},`+
		`"feature":{"parents":[{"ref":"base","sha":"beadfeed"}]},`+
		`"feature2":{"parents":[{"ref":"feature","sha":"cafebabe"}]}}`)
	api.openPRs("base", "feature")

	if _, err := runShipCmd(api.ctx(context.Background()), t, "-m", "fix: frobnicate"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if heads := api.submitHeads(); !slices.Equal(heads, []string{"base", "feature", "feature2"}) {
		t.Errorf("submit posts = %v, want one per branch bottom-up: base, feature, feature2", heads)
	}
	for i, body := range api.submitBodies() {
		var req struct {
			PRs []json.RawMessage `json:"prs"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatalf("decode submit %d: %v", i, err)
		}
		if len(req.PRs) != 1 {
			t.Errorf("submit %d carried %d entries, want exactly 1 — graphite refuses a batched array", i, len(req.PRs))
		}
	}
	var pushes [][]string
	for _, inv := range readInvocations(t, log) {
		if len(inv) > 1 && inv[0] == "git" && inv[1] == "push" {
			pushes = append(pushes, inv)
		}
	}
	want := [][]string{{
		"git", "push", "--no-follow-tags", "--quiet", "--no-thin", "origin",
		"--force-with-lease", "--force-with-lease", "--force-with-lease",
		"--progress",
		"beadfeed:refs/heads/base", "cafebabe:refs/heads/feature", vcstest.GraphiteLeafSHA + ":refs/heads/feature2",
		"--atomic",
	}}
	if !reflect.DeepEqual(pushes, want) {
		t.Errorf("pushes = %v, want the one atomic multi-ref push %v", pushes, want)
	}
}

// TestShipGTSubmitBodyMatchesGT holds the stacked create's JSON against the body
// gt itself was captured posting, adapted to what ccx legitimately sends: no
// shouldRetarget and no reviewers, and a body derived from the commit rather
// than the empty one gt submit --no-edit leaves.
func TestShipGTSubmitBodyMatchesGT(t *testing.T) {
	setupShipGT(t, false)
	api := stubGTAPI(t)
	t.Setenv("GIT_BRANCH", "feature2")
	t.Setenv("GIT_LOG_BODY", "why this change")
	setGTState(t, `{"main":{"trunk":true},"feature":{"parents":[{"ref":"main","sha":"deadbeef"}]},`+
		`"feature2":{"parents":[{"ref":"feature","sha":"beadfeed"}]}}`)
	api.prs["feature"] = 41

	if _, err := runShipCmd(api.ctx(context.Background()), t, "-m", "fix: frobnicate"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	bodies := api.submitBodies()
	if len(bodies) != 2 {
		t.Fatalf("submit posts = %d, want one per branch", len(bodies))
	}
	want := `{"repoOwner":"yasyf","repoName":"cc-context","trunkBranchName":"main","mergeWhenReady":false,` +
		`"rerequestReview":false,"prs":[{"action":"create","head":"feature2","headSha":"` + vcstest.GraphiteLeafSHA +
		`","base":"feature","baseSha":"beadfeed","title":"fix: frobnicate","body":"why this change","draft":false}]}`
	if got := string(bodies[1]); got != want {
		t.Errorf("stacked create body =\n%s\nwant\n%s", got, want)
	}
}

// TestShipGTMidStackRefusalNamesWhatLanded covers what one entry per POST makes
// possible: a refusal part-way up leaves the branches below it holding open pull
// requests, and stops before the ones above, whose base pull request never
// opened.
func TestShipGTMidStackRefusalNamesWhatLanded(t *testing.T) {
	setupShipGT(t, true)
	api := stubGTAPI(t)
	t.Setenv("GIT_BRANCH", "feature2")
	setGTState(t, `{"main":{"trunk":true},"base":{"parents":[{"ref":"main","sha":"deadbeef"}]},`+
		`"feature":{"parents":[{"ref":"base","sha":"beadfeed"}]},`+
		`"feature2":{"parents":[{"ref":"feature","sha":"cafebabe"}]}}`)
	api.submitErrors["feature"] = "base branch not found"
	api.openPRs("base", "feature")

	_, err := runShipCmd(api.ctx(context.Background()), t, "-m", "fix: frobnicate")
	want := submitAdvice("graphite refused feature (base branch not found); every branch is already pushed; landed base → PR #9000")
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
	if heads := api.submitHeads(); !slices.Equal(heads, []string{"base", "feature"}) {
		t.Errorf("submit posts = %v, want the loop to stop at the branch graphite refused", heads)
	}
}

// TestShipGTRefusalOfAPullRequestGitHubAlreadyServes is the #35552 refusal:
// Graphite answered "Pull request not found" for an open pull request the push
// had already moved, and ship reported that landed push as a failure. A refusal
// counts as submitted only when GitHub's pull request carries the pushed head;
// one on a stale base moves onto the planned base through GitHub.
func TestShipGTRefusalOfAPullRequestGitHubAlreadyServes(t *testing.T) {
	const notFound = "GitHub returned an error: Pull request not found"
	t.Run("the pushed head on the planned base is submitted", func(t *testing.T) {
		log, api := setupShipGT(t, true)
		api.prs["feature"] = 41
		api.submitErrors["feature"] = notFound
		t.Setenv("GH_PULLS_JSON", ghOpenPullAt(t, 41, vcstest.GraphiteLeafSHA, "main"))
		body := writePRBody(t, "body.md", "why this change\n")

		got, errStr, err := runShipCmdFull(api.ctx(context.Background()), t, "-m", "fix: frobnicate", "--no-watch", "--replace-pr-text", "--pr-body-file", body)
		if err != nil {
			t.Fatalf("ship error = %v (stderr=%q)", err, errStr)
		}
		url := "https://github.com/yasyf/cc-context/pull/41"
		if want := "ship: graphite refused feature (" + notFound + "), but GitHub's PR #41 " + url + " already carries the pushed head " + shortOID(vcstest.GraphiteLeafSHA) + " on main, so the push alone submitted it"; !strings.Contains(errStr, want) {
			t.Errorf("stderr = %q, want it to carry %q", errStr, want)
		}
		if want := "submitted feature → PR #41 " + url; !strings.Contains(got, want) {
			t.Errorf("summary = %q, want it to carry %q", got, want)
		}
		restated := false
		for _, inv := range readInvocations(t, log) {
			if len(inv) > 4 && inv[0] == "gh" && inv[2] == "-X" && inv[3] == "PATCH" && strings.HasSuffix(inv[4], "/pulls/41") {
				restated = true
			}
		}
		if !restated {
			t.Errorf("ship never restated #41's body, want --pr-body-file applied to the pull request GitHub serves")
		}
	})

	t.Run("the pushed head on a stale base moves onto the planned base", func(t *testing.T) {
		log, api := setupShipGT(t, true)
		api.prs["feature"] = 41
		api.submitErrors["feature"] = notFound
		t.Setenv("GH_PULLS_JSON", ghOpenPullAt(t, 41, vcstest.GraphiteLeafSHA, "graphite-base/41"))

		_, errStr, err := runShipCmdFull(api.ctx(context.Background()), t, "-m", "fix: frobnicate", "--no-watch")
		if err != nil {
			t.Fatalf("ship error = %v (stderr=%q)", err, errStr)
		}
		if want := "ship: warning: graphite refused feature (" + notFound + "), so ccx moved GitHub's PR #41 https://github.com/yasyf/cc-context/pull/41 carrying the pushed head " + shortOID(vcstest.GraphiteLeafSHA) + " onto main through GitHub alone; Graphite does not track it, so run ccx vcs stack submit after each parent lands to re-set its base"; !strings.Contains(errStr, want) {
			t.Errorf("stderr = %q, want it to carry %q", errStr, want)
		}
		moved := slices.ContainsFunc(readInvocations(t, log), func(inv []string) bool {
			return len(inv) > 4 && inv[0] == "gh" && inv[3] == "PATCH" && strings.HasSuffix(inv[4], "/pulls/41") && slices.Contains(inv, "base=main")
		})
		if !moved {
			t.Errorf("invocations = %v, want #41 moved onto main", readInvocations(t, log))
		}
		if marked, err := gtUnrecorded(gtCapCommonDir(t), "feature"); err != nil || !marked {
			t.Errorf("unrecorded mark = %v, %v; want feature marked for a stack submit", marked, err)
		}
	})

	t.Run("a head GitHub does not carry stays refused", func(t *testing.T) {
		_, api := setupShipGT(t, true)
		api.prs["feature"] = 41
		api.submitErrors["feature"] = notFound
		t.Setenv("GH_PULLS_JSON", ghOpenPullAt(t, 41, "beadfeed", "main"))

		_, err := runShipCmd(api.ctx(context.Background()), t, "-m", "fix: frobnicate")
		want := submitAdvice("graphite refused feature (" + notFound + "); every branch is already pushed")
		if err == nil || err.Error() != want {
			t.Fatalf("error = %v, want %q", err, want)
		}
	})
}

// ghOpenPullAt replays the recorded open pull request of a head-filtered pulls
// list, renumbered and moved onto this repository's head and base.
func ghOpenPullAt(t *testing.T, number int, head, base string) string {
	t.Helper()
	var pulls []map[string]any
	if err := json.Unmarshal([]byte(ghStdout(t, "rest-pulls-head-open")), &pulls); err != nil {
		t.Fatalf("decode rest-pulls-head-open: %v", err)
	}
	pulls[0]["number"] = number
	pulls[0]["html_url"] = fmt.Sprintf("https://github.com/yasyf/cc-context/pull/%d", number)
	pulls[0]["head"].(map[string]any)["sha"] = head
	pulls[0]["base"].(map[string]any)["ref"] = base
	out, err := json.Marshal(pulls)
	if err != nil {
		t.Fatalf("encode pulls: %v", err)
	}
	return string(out)
}

// TestShipGTSubmitCarriesTheHookDecision pins the skip to the push half of the
// lane: a push that did not carry it would run the pre-push hooks the commit
// was told to skip.
func TestShipGTSubmitCarriesTheHookDecision(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "a stacked branch runs them"},
		{name: "--no-verify skips them", args: []string{"--no-verify"}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log, gt := setupShipGT(t, false)
			if _, err := runShipCmd(gt.ctx(context.Background()), t, append([]string{"-m", "fix: frobnicate"}, tt.args...)...); err != nil {
				t.Fatalf("ship error = %v", err)
			}
			var push []string
			for _, inv := range readInvocations(t, log) {
				if len(inv) > 1 && inv[0] == "git" && inv[1] == "push" {
					push = inv
				}
			}
			if push == nil {
				t.Fatal("ship made no push")
			}
			if got := slices.Contains(push, "--no-verify"); got != tt.want {
				t.Errorf("push argv = %v, want --no-verify present = %v", push, tt.want)
			}
		})
	}
}

func TestShipGTDraftPublish(t *testing.T) {
	tests := []struct {
		name  string
		args  []string
		draft bool
	}{
		{"draft", []string{"--draft"}, true},
		{"default publishes", nil, false},
		{"explicit publish", []string{"--publish"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupShipGT(t, false)
			api := stubGTAPI(t)
			args := append([]string{"-m", "fix: frobnicate"}, tt.args...)
			if _, err := runShipCmd(api.ctx(context.Background()), t, args...); err != nil {
				t.Fatalf("ship error = %v", err)
			}
			pr := api.submitEntry("feature")
			if pr.Draft == nil {
				t.Fatal("submit omitted draft — it must be explicit either way, since omitting it leaves an existing draft PR a draft")
			}
			if *pr.Draft != tt.draft {
				t.Errorf("submitted draft = %v, want %v", *pr.Draft, tt.draft)
			}
		})
	}

	t.Run("draft and publish are mutually exclusive", func(t *testing.T) {
		log, gt := setupShipGT(t, false)
		_, err := runShipCmd(gt.ctx(context.Background()), t, "-m", "fix: frobnicate", "--no-push", "--draft", "--publish")
		wantErr := "if any flags in the group [draft publish] are set none of the others can be; [draft publish] were all set"
		if err == nil || err.Error() != wantErr {
			t.Errorf("error = %v, want %q", err, wantErr)
		}
		if inv := readInvocations(t, log); inv != nil {
			t.Errorf("no VCS command may run before flag validation, got %v", inv)
		}
	})
}

func TestShipParentOutsideGTLaneRequiresPush(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
	head := shipHead(t, f)
	shipResetLog(t, f)
	wantErr := "ship: --parent outside the graphite lane sets the pull request's base, which requires push (drop --no-push)"
	_, err := runShipCmd(f.Context(), t, "--parent", "base", "--no-push")
	if err == nil || err.Error() != wantErr {
		t.Errorf("error = %v, want %q", err, wantErr)
	}
	if inv := vcstest.Invocations(t, f.ArgvLog); inv != nil {
		t.Errorf("no VCS command may run before the graphite-only flag check, got %v", inv)
	}
	assertShipRefusedClean(t, f, head)
}

func TestShipGTGHMissing(t *testing.T) {
	log, gt := setupShipGT(t, false)
	got, err := runShipCmd(gt.ctx(context.Background()), t, "-m", "fix: frobnicate")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	want := `committed a1b2c3d "fix: frobnicate" · submitted feature → PR #100 ` + gtStubPRURL(100) +
		` · CI gh-missing`
	if got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	for _, inv := range readInvocations(t, log) {
		if inv[0] == "gh" {
			t.Errorf("gh invoked despite missing from PATH: %v", inv)
		}
	}
}

func TestShipGTNoPush(t *testing.T) {
	f := shipGTFeature(t)
	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	invocations := shipGTInvocations(t, f)
	if want := swept(vcs.Git, "f.txt") + shipCommitted(t, f, vcs.Git) + " · branch feature · not pushed"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	sawState := false
	for _, inv := range invocations {
		if reflect.DeepEqual(inv, gtCommonDirArgv) {
			sawState = true
		}
	}
	if !sawState {
		t.Error("the graphite state read never ran — preflight must run even under --no-push")
	}
	if refs := gtPushedRefs(invocations); refs != nil {
		t.Errorf("pushed %v despite --no-push", refs)
	}
	if gitBranchExists(t, f.Env(), f.RemoteDir, "feature") {
		t.Error("origin carries feature — the commit was pushed despite --no-push")
	}
}

func TestShipGTTipOnlyRootUsesDirectSubmit(t *testing.T) {
	f := shipGTFeature(t)
	got, _, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate", "--tip-only", "--no-watch")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if strings.Contains(got, "restacked in isolation") || !strings.Contains(got, "submitted feature") {
		t.Errorf("summary = %q, want a direct feature submit", got)
	}
	if !gitBranchExists(t, f.Env(), f.RemoteDir, "feature") {
		t.Error("feature was not pushed")
	}
	receipt, err := stackReadPublication(f.Context(), render.Dir(f.Dir), "feature")
	if err != nil {
		t.Fatal(err)
	}
	if head := shipHead(t, f); receipt == nil || receipt.Source != head || receipt.Head != head {
		t.Errorf("receipt = %#v, want the direct submit's pushed head %s as both source and head", receipt, head)
	}
}

func TestShipGTNoVerify(t *testing.T) {
	f := shipGTRepo(t, vcstest.GTStack("feature"))
	shipHookRepo(t, f, vcs.Git, 0, "", "f1.go")

	if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--no-verify"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	var commit []string
	for _, inv := range shipGTInvocations(t, f) {
		if inv[0] == "uvx" {
			t.Errorf("uvx invoked despite --no-verify: %v", inv)
		}
		if inv[0] == "git" && inv[1] == "commit" {
			commit = inv
		}
	}
	want := []string{"git", "commit", "-m", "fix: frobnicate", "--no-verify"}
	if !reflect.DeepEqual(commit, want) {
		t.Errorf("commit argv = %v, want %v", commit, want)
	}
	if names := gitAt(t, f.Env(), f.Dir, "show", "--name-only", "--format=", "HEAD"); names != "f1.go" {
		t.Errorf("committed %q, want the unverified change", names)
	}
}

// TestShipGTHooksSuppressGitRun pins the gt lane's half of the single-run
// guarantee: ccx's own prek pass, then --no-verify so gt's commit does not
// fire the same hooks again through git.
func TestShipGTHooksSuppressGitRun(t *testing.T) {
	f := shipGTRepo(t, vcstest.GTStack("feature"))
	shipHookRepo(t, f, vcs.Git, 0, "", "f1.go")

	if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--verify"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	var uvx, commit []string
	for _, inv := range shipGTInvocations(t, f) {
		if inv[0] == "uvx" {
			if uvx != nil {
				t.Errorf("uvx invoked more than once: %v", inv)
			}
			uvx = inv
		}
		if inv[0] == "git" && inv[1] == "commit" {
			commit = inv
		}
	}
	wantUVX := []string{"uvx", "prek", "run", "--cd", f.Dir, "--files", "f1.go"}
	if !reflect.DeepEqual(uvx, wantUVX) {
		t.Errorf("uvx argv = %v, want %v", uvx, wantUVX)
	}
	want := []string{"git", "commit", "-m", "fix: frobnicate", "--no-verify"}
	if !reflect.DeepEqual(commit, want) {
		t.Errorf("commit argv = %v, want %v", commit, want)
	}
	if names := gitAt(t, f.Env(), f.Dir, "show", "--name-only", "--format=", "HEAD"); names != "f1.go" {
		t.Errorf("committed %q, want the hooked change", names)
	}
}

func TestShipGTSessionTrailer(t *testing.T) {
	f := shipGTFeature(t)
	f.Setenv(envClaudeSessionKey, "some-uuid")

	if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	var commit []string
	for _, inv := range shipGTInvocations(t, f) {
		if inv[0] == "git" && inv[1] == "commit" {
			commit = inv
		}
	}
	want := []string{"git", "commit", "-m", "fix: frobnicate\n\nClaude-Session-Id: some-uuid"}
	if !reflect.DeepEqual(commit, want) {
		t.Errorf("commit argv = %v, want %v", commit, want)
	}
	if body := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%B"); body != "fix: frobnicate\n\nClaude-Session-Id: some-uuid" {
		t.Errorf("commit message = %q, want the trailer gt recorded", body)
	}
}

func TestShipReviewsWiring(t *testing.T) {
	t.Run("--reviews requires push", func(t *testing.T) {
		f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
		head := shipHead(t, f)
		shipResetLog(t, f)

		_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push", "--reviews")
		wantErr := "ship: --reviews requires push (drop --no-push)"
		if err == nil || err.Error() != wantErr {
			t.Errorf("error = %v, want %q", err, wantErr)
		}
		if inv := vcstest.Invocations(t, f.ArgvLog); inv != nil {
			t.Errorf("no VCS command may run before the --reviews/--no-push refusal, got %v", inv)
		}
		assertShipRefusedClean(t, f, head)
	})

	t.Run("git lane with no open PR", func(t *testing.T) {
		f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
		writeShipGH(t, f)
		stubReviewsAPI(t)
		t.Setenv("GH_RUN_LIST_JSON", fakeRunListJSON)
		t.Setenv("GH_RUN_VIEW_JSON", ghStdout(t, "run-view-success"))
		shipCIPollInterval = 0

		out, _, err := runShipCmdFull(f.Context(), t, "-m", "fix: frobnicate", "--reviews")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		if n := remoteCount(t, f, "main"); n != 2 {
			t.Errorf("origin main holds %d commits, want the commit the reviews watch attached to", n)
		}
		summaryIdx := strings.Index(out, shipCommitted(t, f, vcs.Git)+" · pushed main → origin · CI success")
		notFoundIdx := strings.Index(out, "reviews: no open PR for main")
		if summaryIdx < 0 || notFoundIdx < 0 {
			t.Fatalf("stdout missing expected lines:\n%s", out)
		}
		if notFoundIdx < summaryIdx {
			t.Errorf("the ship report must print before the reviews no-PR note:\n%s", out)
		}
		if !strings.HasSuffix(strings.TrimRight(out, "\n"), "reviews: no open PR for main") {
			t.Errorf("the reviews no-PR note must be the last line:\n%s", out)
		}
	})

	t.Run("gt lane watches every downstack branch", func(t *testing.T) {
		log, gt := setupShipGT(t, true)
		api := stubReviewsAPI(t)
		t.Setenv("GIT_BRANCH", "feature2")
		setGTState(t, `{"main":{"trunk":true},"feature":{"parents":[{"ref":"main","sha":"deadbeef"}]},`+
			`"feature2":{"parents":[{"ref":"feature","sha":"beadfeed"}]}}`)
		t.Setenv("GH_RUN_LIST_JSON", fakeRunListJSON)
		t.Setenv("GH_RUN_VIEW_JSON", ghStdout(t, "run-view-success"))
		t.Setenv("GH_PR_VIEW_NOT_FOUND", "1")
		shipCIPollInterval = 0

		out, _, err := runShipCmdFull(gt.ctx(context.Background()), t, "-m", "fix: frobnicate", "--reviews")
		if err != nil {
			t.Fatalf("ship error = %v", err)
		}
		var batched [][]string
		for _, inv := range readInvocations(t, log) {
			if len(inv) > 2 && inv[0] == "gh" && inv[1] == "api" && inv[2] == "graphql" {
				batched = append(batched, inv)
			}
		}
		if len(batched) != 0 {
			t.Errorf("ship asked GitHub for the downstack's pull requests %v — Graphite's submit already answered", batched)
		}

		calls := api.graphQLCalls()
		if len(calls) != 1 {
			t.Fatalf("reviews GraphQL calls = %d, want 1 batch for the whole downstack", len(calls))
		}
		want := map[string]any{"owner": "yasyf", "repo": "cc-context", "p0": "feature2", "p1": "feature"}
		if !reflect.DeepEqual(calls[0].vars, want) {
			t.Errorf("reviews batch vars = %v, want %v", calls[0].vars, want)
		}
		for _, w := range []string{"reviews: no open PR for feature2", "reviews: no open PR for feature"} {
			if !strings.Contains(out, w) {
				t.Errorf("stdout %q missing %q", out, w)
			}
		}
	})

	t.Run("red CI plus clean reviews watch preserves the CI error", func(t *testing.T) {
		_, gt := setupShipGT(t, true)
		stubReviewsAPI(t)
		t.Setenv("GH_RUN_LIST_JSON", fakeRunListJSON)
		t.Setenv("GH_RUN_VIEW_JSON", ghStdout(t, "run-view-failed"))
		t.Setenv("GH_LOG_FAILED", "go test failed\n")
		t.Setenv("GH_PR_VIEW_NOT_FOUND", "1")
		shipCIPollInterval = 0

		_, _, err := runShipCmdFull(gt.ctx(context.Background()), t, "-m", "fix: frobnicate", "--reviews")
		if err == nil {
			t.Fatal("expected a non-nil error from the failed CI run")
		}
		if !strings.Contains(err.Error(), "ship: CI failed for 1 run(s) on the pushed commit") {
			t.Errorf("error = %q, want it to preserve the CI failure", err.Error())
		}
	})
}

// TestShipReviewsWatchExitCodeFirewall proves shipReviewsWatch's %v wrap keeps
// an ErrNotFound-shaped cause from leaking through errors.Join: joined with a
// red-CI error, ExitCode must pick the CI failure's code (1), not the reviews
// watch's would-be 3.
func TestShipReviewsWatchExitCodeFirewall(t *testing.T) {
	s := setupReviews(t)
	s.branch("main", 5)

	var out bytes.Buffer
	reviewsErr := shipReviewsWatch(context.Background(), &out, []string{"main"})
	if reviewsErr == nil {
		t.Fatal("expected shipReviewsWatch to return a non-nil error")
	}
	if errors.Is(reviewsErr, ErrNotFound) {
		t.Errorf("shipReviewsWatch error = %v, must not still match ErrNotFound", reviewsErr)
	}

	ciErr := errors.New("ship: CI failed for 1 run(s) on the pushed commit")
	if code := ExitCode(errors.Join(ciErr, reviewsErr)); code != 1 {
		t.Errorf("ExitCode(errors.Join(ciErr, reviewsErr)) = %d, want 1 (the CI failure's code)", code)
	}
}

// TestGitTrunkBranchLive proves gitTrunkBranch reads origin/HEAD's target rather
// than trusting the prefix strip: git accepts
// `git symbolic-ref refs/remotes/origin/HEAD refs/tags/v1` and `--short` prints
// `v1` at exit 0, so a discarded CutPrefix ok made ship adopt a tag as trunk and
// ship onto it. An origin/HEAD that does not resolve at all stays the documented
// empty answer — that is the local-only repository, which has no trunk.
func TestGitTrunkBranchLive(t *testing.T) {
	tests := []struct {
		name    string
		target  string
		want    string
		wantErr bool
	}{
		{name: "branch target", target: "refs/remotes/origin/main", want: "main"},
		{name: "tag target refuses", target: "refs/tags/v1", wantErr: true},
		{name: "unresolved origin/HEAD has no trunk", target: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireLiveVCS(t, "git")
			dir := setupLiveGitRepo(t, "base\n", "edited\n")
			mustRun(t, nil, dir, "git", "tag", "v1")
			mustRun(t, nil, dir, "git", "update-ref", "refs/remotes/origin/main", "HEAD")
			if tt.target != "" {
				mustRun(t, nil, dir, "git", "symbolic-ref", "refs/remotes/origin/HEAD", tt.target)
			}

			got, err := gitTrunkBranch(context.Background(), render.Dir(dir))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("gitTrunkBranch() = %q, nil; want an error naming %s", got, tt.target)
				}
				return
			}
			if err != nil {
				t.Fatalf("gitTrunkBranch(): %v", err)
			}
			if got != tt.want {
				t.Errorf("gitTrunkBranch() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestShipGTStackNamedBeforeSubmit pins the announcement: the branches a
// submit will force-push are named from the downstack ship already resolved,
// and each of them goes to Graphite in a submit call of its own.
func TestShipGTStackNamedBeforeSubmit(t *testing.T) {
	for _, tt := range []struct {
		name      string
		branch    string
		stateJSON string
		wantLine  string
		wantHeads []string
	}{
		{
			name:      "depth 1 names nothing",
			branch:    "feature",
			stateJSON: `{"main":{"trunk":true},"feature":{"parents":[{"ref":"main","sha":"deadbeef"}]}}`,
			wantHeads: []string{"feature"},
		},
		{
			name:   "depth 2 names the whole chain",
			branch: "feature2",
			stateJSON: `{"main":{"trunk":true},"feature":{"parents":[{"ref":"main","sha":"deadbeef"}]},` +
				`"feature2":{"parents":[{"ref":"feature","sha":"beadfeed"}]}}`,
			wantLine:  "ship: submitting 2 branches: feature, feature2\n",
			wantHeads: []string{"feature", "feature2"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setupShipGT(t, true)
			api := stubGTAPI(t)
			t.Setenv("GIT_BRANCH", tt.branch)
			setGTState(t, tt.stateJSON)
			api.openPRs(tt.wantHeads[:len(tt.wantHeads)-1]...)

			_, errStr, err := runShipCmdFull(api.ctx(context.Background()), t, "-m", "fix: frobnicate", "--no-watch")
			if err != nil {
				t.Fatalf("ship error = %v (stderr=%q)", err, errStr)
			}
			if tt.wantLine == "" {
				if strings.Contains(errStr, "ship: submitting") {
					t.Errorf("stderr names a stack for a lone branch: %q", errStr)
				}
			} else if !strings.Contains(errStr, tt.wantLine) {
				t.Errorf("stderr = %q, want it to carry %q", errStr, tt.wantLine)
			}
			if heads := api.submitHeads(); !slices.Equal(heads, tt.wantHeads) {
				t.Errorf("the submit posted %v, want one post per branch: %v", heads, tt.wantHeads)
			}
		})
	}
}

// TestShipGTAnchorsTheBaseOnTheRemoteTrunk pins where a trunk-based branch's
// base comes from: the remote-tracking trunk the submit fetched, never gt's
// record of a local trunk a stale checkout leaves behind origin's.
func TestShipGTAnchorsTheBaseOnTheRemoteTrunk(t *testing.T) {
	log, _ := setupShipGT(t, false)
	api := stubGTAPI(t)

	if _, err := runShipCmd(api.ctx(context.Background()), t, "-m", "fix: frobnicate", "--no-watch"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	entry := api.submitEntry("feature")
	if entry.Base != "main" {
		t.Errorf("entry base = %q, want the plain branch name graphite takes", entry.Base)
	}
	if entry.BaseSha != fakeTrunkSHA {
		t.Errorf("entry baseSha = %q, want the remote trunk %q rather than gt's recorded deadbeef", entry.BaseSha, fakeTrunkSHA)
	}
	if want := gtCreateLogInv(gtRemoteTrunk("main"), vcstest.GraphiteLeafSHA); !hasInvocation(readInvocations(t, log), want) {
		t.Errorf("no invocation matched %v — the create's title came from a range against the local trunk", want)
	}
	last, err := gtmeta.LastSubmitted(api.ctx(t.Context()), os.Getenv("GT_META_DIR"))
	if err != nil {
		t.Fatalf("LastSubmitted: %v", err)
	}
	want := gtmeta.Version{HeadSha: vcstest.GraphiteLeafSHA, BaseSha: fakeTrunkSHA, BaseName: "main"}
	if last["feature"] != want {
		t.Errorf("feature last_submitted_version = %+v, want %+v", last["feature"], want)
	}
}

func TestShipGTLeavesAnotherLanesBranchUnpushed(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{name: "this lane", want: []string{"l18/feature"}},
		{name: "all lanes", args: []string{"--all-lanes"}, want: []string{"l30/base", "l18/feature"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log, _ := setupShipGT(t, true)
			api := stubGTAPI(t)
			t.Setenv("GIT_BRANCH", "l18/feature")
			setGTState(t, `{"main":{"trunk":true},"l30/base":{"parents":[{"ref":"main","sha":"deadbeef"}]},`+
				`"l18/feature":{"parents":[{"ref":"l30/base","sha":"beadfeed"}]}}`)
			api.prs["l30/base"] = 41
			ctx := withStackPRs(api.ctx(context.Background()), func(context.Context, render.Dir, string, []string) (map[string]*stackPR, error) {
				return map[string]*stackPR{"l30/base": {Number: 41, State: "OPEN"}}, nil
			})

			_, errStr, err := runShipCmdFull(ctx, t, append([]string{"-m", "fix: frobnicate", "--no-watch"}, tt.args...)...)
			if err != nil {
				t.Fatalf("ship error = %v (stderr=%q)", err, errStr)
			}
			if heads := api.submitHeads(); !slices.Equal(heads, tt.want) {
				t.Errorf("submit posts = %v, want %v", heads, tt.want)
			}
			if refs := gtPushedRefs(readInvocations(t, log)); !slices.Equal(refs, tt.want) {
				t.Errorf("pushed %v, want %v", refs, tt.want)
			}
			if mentioned := strings.Contains(errStr, "ship: not pushing l30/base — another lane's"); mentioned != (tt.args == nil) {
				t.Errorf("stderr = %q, want the other lane named: %t", errStr, tt.args == nil)
			}
		})
	}
}

// TestShipGTSkipsBranchesTrunkContains is the incident the anchoring exists
// for: a harness worktree branch holding nothing origin's trunk lacks sat in
// the chain, read as a stack member against a local trunk nine commits behind,
// and the empty pull request that followed made graphite refuse the submit —
// so the branch actually being shipped never got one.
func TestShipGTSkipsBranchesTrunkContains(t *testing.T) {
	log, _ := setupShipGT(t, true)
	api := stubGTAPI(t)
	setGTState(t, `{"main":{"trunk":true},"junk":{"parents":[{"ref":"main","sha":"deadbeef"}]},`+
		`"feature":{"parents":[{"ref":"junk","sha":"beadfeed"}]}}`)
	t.Setenv("GIT_CONTAINED", "beadfeed")

	out, errStr, err := runShipCmdFull(api.ctx(context.Background()), t, "-m", "fix: frobnicate", "--no-watch")
	if err != nil {
		t.Fatalf("ship error = %v (stderr=%q)", err, errStr)
	}
	if want := "ship: skipping 1 branch already in origin/main: junk\n"; !strings.Contains(errStr, want) {
		t.Errorf("stderr = %q, want it to carry %q", errStr, want)
	}
	if heads := api.submitHeads(); !slices.Equal(heads, []string{"feature"}) {
		t.Errorf("the submit posted %v, want feature alone — junk has no commit to open a pull request over", heads)
	}
	if refs := gtPushedRefs(readInvocations(t, log)); !slices.Equal(refs, []string{"feature"}) {
		t.Errorf("pushed %v, want feature alone", refs)
	}
	entry := api.submitEntry("feature")
	if entry.Base != "main" || entry.BaseSha != fakeTrunkSHA {
		t.Errorf("entry base = %s at %s, want main at %s — a skipped parent leaves the remote trunk as the base", entry.Base, entry.BaseSha, fakeTrunkSHA)
	}
	if want := gtCreateLogInv(gtRemoteTrunk("main"), vcstest.GraphiteLeafSHA); !hasInvocation(readInvocations(t, log), want) {
		t.Errorf("no invocation matched %v — the create's title came from a range against the skipped parent", want)
	}
	if want := "(stack of 2: junk, feature)"; !strings.Contains(out, want) {
		t.Errorf("report = %q, want it to keep naming the true downstack %q", out, want)
	}
}

// TestShipGTRefusesAShippedBranchTrunkContains stops the one skip that would be
// silent: dropping the branch the run exists to submit would report a submit
// that pushed nothing at all.
func TestShipGTRefusesAShippedBranchTrunkContains(t *testing.T) {
	log, gt := setupShipGT(t, false)
	t.Setenv("GIT_STAGED_EMPTY", "1")
	t.Setenv("GIT_CONTAINED", vcstest.GraphiteLeafSHA)

	_, err := runShipCmd(gt.ctx(context.Background()), t, "-m", "fix: frobnicate", "--no-watch")
	problem := "origin/main already contains feature, so it has no commit left to submit — clear it out with ccx vcs prune, or ship a branch carrying commits of its own"
	want := gtStuck("ship", problem, gtStuckSuffix(shipOpts{noCommit: true}))
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
	if refs := gtPushedRefs(readInvocations(t, log)); refs != nil {
		t.Errorf("pushed %v before the refusal", refs)
	}
}

// TestGTTrackLeavesTheParentToGTWithoutARemoteTrunk pins the one adopt ship
// still hands gt track -f: with no remote trunk ref to measure the branch
// against, ship cannot tell a root from a stacked branch, so gt picks.
func TestGTTrackLeavesTheParentToGTWithoutARemoteTrunk(t *testing.T) {
	setupShipGT(t, false)
	setGTState(t, `{"main":{"trunk":true},"junk":{"parents":[{"ref":"main","sha":"deadbeef"}]},`+
		`"feature":{"parents":[{"ref":"junk","sha":"beadfeed"}]}}`)
	t.Setenv("GIT_NO_REMOTE_TRUNK", "1")

	checkout, err := vcs.ResolveCheckout(workingDir(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	c := newGTCache(lane{root: checkout.Root, checkout: checkout}, "ship")
	var errW bytes.Buffer
	_, seg, err := gtTrack(t.Context(), &errW, lane{}, shipOpts{}, "feature", c)
	if err != nil {
		t.Fatalf("gtTrack error = %v", err)
	}
	if want := "tracked feature onto junk"; seg != want {
		t.Errorf("segment = %q, want %q", seg, want)
	}
}

// shipHandCommit commits the working copy the way a user would, without ship:
// the commit exists, the working copy is clean, and on jj the bookmark is left
// behind at its old position — the exact state --no-commit is for.
func shipHandCommit(t *testing.T, f *vcstest.Fixture, kind vcs.Kind, message string) {
	t.Helper()
	if kind == vcs.JJ {
		mustRun(t, f.Env(), f.Dir, "jj", "commit", "-m", message)
		return
	}
	mustRun(t, f.Env(), f.Dir, "git", "add", "-A")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qm", message)
}

// TestShipNoCommitShipsCommittedChange proves the flag does what the empty
// refusal's manual hint describes: the commit already in place is pushed, and
// no new one is cut.
func TestShipNoCommitShipsCommittedChange(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		jj   bool
	}{{name: "git"}, {name: "jj", jj: true}} {
		t.Run(tt.name, func(t *testing.T) {
			kind := shipKind(tt.jj)
			f := shipRepo(t, shipOptsFor(tt.jj, vcstest.Remote(), vcstest.Dirty())...)
			shipHandCommit(t, f, kind, "fix: the change already committed")
			head := shipHead(t, f)
			shipResetLog(t, f)

			got, err := runShipCmd(f.Context(), t, "--no-commit", "--no-watch", "--no-pr")
			if err != nil {
				t.Fatalf("ship error = %v", err)
			}
			if want := "already " + shipCommitted(t, f, kind); !strings.HasPrefix(got, want) {
				t.Errorf("summary = %q, want it to open with %q", got, want)
			}
			for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
				if len(inv) > 1 && (inv[1] == "commit" || inv[1] == "squash") {
					t.Errorf("--no-commit cut a commit: %v", inv)
				}
			}
			if got := shipHead(t, f); got != head {
				t.Errorf("HEAD moved to %s, want the hand-made %s", got, head)
			}
			if n := remoteCount(t, f, "main"); n != 2 {
				t.Errorf("origin main holds %d commits, want the hand-made one pushed", n)
			}
		})
	}
}

// TestShipAlreadyCommittedSubmitsInPlace is the other half of the contract: the
// same clean, already-committed branch needs no flag at all, scoped to paths or
// not. A delegate that commits in its own working copy hands back this state,
// so ship submits what is there rather than refusing the commit it cannot cut.
func TestShipAlreadyCommittedSubmitsInPlace(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		jj    bool
		paths []string
		scope string
	}{
		{name: "git"},
		{name: "jj", jj: true},
		{name: "git path scoped", paths: []string{"f.txt"}, scope: " in f.txt"},
		{name: "jj path scoped", jj: true, paths: []string{"f.txt"}, scope: " in f.txt"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			kind := shipKind(tt.jj)
			f := shipRepo(t, shipOptsFor(tt.jj, vcstest.Remote(), vcstest.Dirty())...)
			// A git branch follows the commit its own checkout made, so only a
			// branch off trunk carries commits trunk does not; a jj bookmark
			// stays where it was, which leaves main itself behind @-.
			target := "main"
			if !tt.jj {
				target = "feature"
				mustRun(t, f.Env(), f.Dir, "git", "switch", "-qc", target)
			}
			shipHandCommit(t, f, kind, "fix: the change already committed")
			head := shipHead(t, f)
			shipResetLog(t, f)

			got, err := runShipCmd(f.Context(), t, append([]string{"-m", "fix: frobnicate", "--no-watch", "--no-pr"}, tt.paths...)...)
			if err != nil {
				t.Fatalf("ship error = %v", err)
			}
			want := "nothing to commit" + tt.scope + " — shipping as --no-commit · -m left unused: --amend -m rewords the tip · already " + shipCommitted(t, f, kind)
			if !strings.HasPrefix(got, want) {
				t.Errorf("summary = %q, want it to open with %q", got, want)
			}
			// The git lane reaches the empty commit through git's own refusal,
			// so the attempt is in the log; what neither lane may do is land one.
			if got := shipHead(t, f); got != head {
				t.Errorf("HEAD moved to %s, want the hand-made %s", got, head)
			}
			if n := remoteCount(t, f, target); n != 2 {
				t.Errorf("origin %s holds %d commits, want the hand-made one pushed", target, n)
			}
		})
	}
}

// TestShipAmendFailureIsReported pins that a git refusal under --amend reaches
// the caller. git amends an unchanged tree happily, so an amend that fails never
// means there was nothing to commit, and reading it as one pushes the commit the
// amend was meant to replace.
func TestShipAmendFailureIsReported(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		paths []string
	}{
		{name: "unscoped"},
		{name: "path scoped", paths: []string{"f.txt"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
			mustRun(t, f.Env(), f.Dir, "git", "switch", "-qc", "feature")
			shipHandCommit(t, f, vcs.Git, "fix: the real commit")
			head := shipHead(t, f)
			// A merge in progress is the refusal git states outright — "you are
			// in the middle of a merge -- cannot amend" — over a clean tree.
			if err := os.WriteFile(filepath.Join(f.Dir, ".git", "MERGE_HEAD"), []byte(head+"\n"), 0o600); err != nil {
				t.Fatalf("write MERGE_HEAD: %v", err)
			}
			shipResetLog(t, f)

			_, err := runShipCmd(f.Context(), t, append([]string{"--amend", "-m", "fix: the replacement", "--no-watch", "--no-pr"}, tt.paths...)...)
			if err == nil || !strings.Contains(err.Error(), "ship: git commit:") {
				t.Fatalf("ship error = %v, want git's amend refusal reported", err)
			}
			if got := shipHead(t, f); got != head {
				t.Errorf("HEAD moved to %s, want the un-amended %s", got, head)
			}
			if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s"); subject != "fix: the real commit" {
				t.Errorf("subject = %q, want the commit the failed amend left in place", subject)
			}
		})
	}
}

// TestShipPathScopedLandedIgnoresUnrelatedStaged pins the empty-commit probe to
// the ship's own paths. A shared working copy is where path scoping earns its
// keep, so a concurrent session's staged work may not decide whether the scoped
// paths have anything left to commit — nor be swept into the report.
func TestShipPathScopedLandedIgnoresUnrelatedStaged(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-qc", "feature")
	shipHandCommit(t, f, vcs.Git, "fix: the change already committed")
	head := shipHead(t, f)
	writeShipFile(t, f.Dir, "other.txt", "a concurrent session's work\n")
	mustRun(t, f.Env(), f.Dir, "git", "add", "other.txt")
	shipResetLog(t, f)

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch", "--no-pr", "f.txt")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	want := "nothing to commit in f.txt — shipping as --no-commit · -m left unused: --amend -m rewords the tip · already " + shipCommitted(t, f, vcs.Git)
	if !strings.HasPrefix(got, want) {
		t.Errorf("summary = %q, want it to open with %q", got, want)
	}
	if got := shipHead(t, f); got != head {
		t.Errorf("HEAD moved to %s, want the hand-made %s", got, head)
	}
	if staged := gitAt(t, f.Env(), f.Dir, "diff", "--cached", "--name-only"); staged != "other.txt" {
		t.Errorf("staged = %q, want the concurrent session's work left staged", staged)
	}
}

// TestShipEmptyLevelWithTrunkRefuses is where the refusal still belongs: a clean
// working copy over a branch carrying nothing above trunk has nothing to submit
// either, so the empty commit is refused — and the refusal states that standing
// rather than asking whether a prior ship landed something.
func TestShipEmptyLevelWithTrunkRefuses(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		paths []string
		scope string
	}{
		{name: "unscoped"},
		{name: "path scoped", paths: []string{"f.txt"}, scope: " in f.txt"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := shipRepo(t, vcstest.Remote())
			mustRun(t, f.Env(), f.Dir, "git", "switch", "-qc", "feature")
			head := shipHead(t, f)
			shipResetLog(t, f)

			_, err := runShipCmd(f.Context(), t, append([]string{"-m", "fix: frobnicate", "--no-push"}, tt.paths...)...)
			want := fmt.Sprintf("ship: nothing to commit%s, and the branch carries nothing above main — nothing to submit", tt.scope)
			if err == nil || err.Error() != want {
				t.Fatalf("ship error = %v, want %q", err, want)
			}
			if got := shipHead(t, f); got != head {
				t.Errorf("HEAD moved to %s, want the pre-ship %s", got, head)
			}
		})
	}
}

// TestShipNoCommitRefusesDirtyWorkingCopy pins the refusal that keeps uncommitted
// work from being silently left out of a branch and a PR this same run updates.
// git's leftover has to be a tracked file — a new one there is untracked scratch
// the mode exempts — where jj's new file is already part of the commit it pushes.
func TestShipNoCommitRefusesDirtyWorkingCopy(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		jj       bool
		leftover string
	}{
		{name: "git", leftover: "f.txt"},
		{name: "jj", jj: true, leftover: "leftover.go"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			kind := shipKind(tt.jj)
			f := shipRepo(t, shipOptsFor(tt.jj, vcstest.Remote(), vcstest.Dirty())...)
			shipHandCommit(t, f, kind, "fix: the change already committed")
			writeShipFile(t, f.Dir, tt.leftover, "still working on this\n")
			shipResetLog(t, f)

			_, err := runShipCmd(f.Context(), t, "--no-commit", "--no-watch", "--no-pr")
			if err == nil {
				t.Fatal("ship error = nil, want a refusal naming the uncommitted work")
			}
			if !strings.Contains(err.Error(), "--no-commit needs a clean working copy") {
				t.Errorf("ship error = %q, want it to refuse a dirty working copy", err)
			}
			if !strings.Contains(err.Error(), tt.leftover) {
				t.Errorf("ship error = %q, want it to name %s", err, tt.leftover)
			}
			if n := remoteCount(t, f, "main"); n != 1 {
				t.Errorf("origin main holds %d commits, want the refusal to have pushed nothing", n)
			}
		})
	}
}

// TestShipNoCommitShipsOverUntrackedScratch is the worktree a lane leaves behind:
// a committed branch beside a probe directory deliberately never staged. The
// submit goes through, the report names what it left, and the scratch stays put.
func TestShipNoCommitShipsOverUntrackedScratch(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
	shipHandCommit(t, f, vcs.Git, "fix: the change already committed")
	writeShipFile(t, f.Dir, ".xlprobe/fixture.bin", "hundreds of megabytes, pretend\n")
	shipResetLog(t, f)

	got, err := runShipCmd(f.Context(), t, "--no-commit", "--no-watch", "--no-pr")
	if err != nil {
		t.Fatalf("ship error = %v, want untracked scratch to leave the submit alone", err)
	}
	if !strings.Contains(got, "left untracked: .xlprobe/") {
		t.Errorf("summary = %q, want it to name the scratch it left out", got)
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want the already-made commit pushed", n)
	}
	if st := gitAt(t, f.Env(), f.Dir, "status", "--porcelain"); st != "?? .xlprobe/" {
		t.Errorf("status = %q, want the scratch left in the worktree and nothing else", st)
	}
}

// TestShipUntrackedSegment pins the cap: a worktree carrying scratch carries more
// of it than a report should hold.
func TestShipUntrackedSegment(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		paths []string
		want  string
	}{
		{name: "none"},
		{name: "named", paths: []string{".xlprobe/", "scratch.bin"}, want: "left untracked: .xlprobe/, scratch.bin"},
		{name: "capped", paths: []string{"a", "b", "c", "d", "e"}, want: "left untracked: a, b, c and 2 more"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := shipUntrackedSegment(tt.paths); got != tt.want {
				t.Errorf("shipUntrackedSegment(%v) = %q, want %q", tt.paths, got, tt.want)
			}
		})
	}
}

// TestShipNoCommitRepeatsCleanly re-runs the mode against a branch already fully
// pushed. Nothing upstream needs moving, which is a state no other ship reaches:
// every other path advances the bookmark onto a commit it just cut.
func TestShipNoCommitRepeatsCleanly(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	shipHandCommit(t, f, vcs.JJ, "fix: the change already committed")
	shipResetLog(t, f)

	if _, err := runShipCmd(f.Context(), t, "--no-commit", "--no-watch", "--no-pr"); err != nil {
		t.Fatalf("first ship error = %v", err)
	}
	got, err := runShipCmd(f.Context(), t, "--no-commit", "--no-watch", "--no-pr")
	if err != nil {
		t.Fatalf("second ship error = %v, want a clean no-op re-run", err)
	}
	if !strings.HasPrefix(got, "already committed") {
		t.Errorf("summary = %q, want it to open with the already-committed segment", got)
	}
	if n := remoteCount(t, f, "main"); n != 2 {
		t.Errorf("origin main holds %d commits, want the re-run to have added none", n)
	}
}

// TestShipNoCommitFlagConflicts keeps --no-commit from combining with the flags
// that only mean something when a commit is being formed.
func TestShipNoCommitFlagConflicts(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"--no-commit", "-m", "fix: frobnicate"},
		{"--no-commit", "--amend"},
		{"--no-commit", "--no-push"},
		{"--no-commit", "--new-branch=feature"},
		{"--no-commit", "--append"},
		{"--no-commit", "--skip-hunk", "f.txt:1-2#abcd"},
		{"--no-commit", "--only-hunk", "f.txt:1-2#abcd"},
	} {
		t.Run(strings.Join(args[1:], " "), func(t *testing.T) {
			f := shipRepo(t, vcstest.JJ(), vcstest.Remote())
			shipResetLog(t, f)
			_, err := runShipCmd(f.Context(), t, args...)
			if err == nil {
				t.Fatalf("ship %v error = nil, want a mutual-exclusion refusal", args)
			}
			if !strings.Contains(err.Error(), "no-commit") {
				t.Errorf("ship error = %q, want it to name no-commit", err)
			}
			if inv := vcstest.Invocations(t, f.ArgvLog); len(inv) > 0 {
				t.Errorf("flag validation touched the repository: %v", inv)
			}
		})
	}
}

// TestShipJJNewBranchClearsNearestAmbiguity is the companion to
// TestShipJJMultipleNearestBookmarksFails: --new-branch names the branch
// outright, so a tie among the nearest bookmarks settles nothing it uses.
// Refusing there asked the caller to disambiguate a current branch they had just
// said to leave, and the refusal's own advice could not be followed — --branch
// only breaks the tie by naming one of the tied bookmarks, which in a repository
// whose candidates are all held by worktrees means hijacking one of them.
func TestShipJJNewBranchClearsNearestAmbiguity(t *testing.T) {
	t.Parallel()
	f := shipRepo(t, vcstest.JJ(), vcstest.Remote(), vcstest.Dirty())
	shipJJBookmarks(t, f, "feat-a", "feat-b")
	shipResetLog(t, f)

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--new-branch=feat-c", "--no-pr", "--no-watch")
	if err != nil {
		t.Fatalf("ship error = %v, want --new-branch to settle the tie itself", err)
	}
	if want := shipCommitted(t, f, vcs.JJ) + " · created feat-c · pushed feat-c → origin"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if n := remoteCount(t, f, "feat-c"); n != 3 {
		t.Errorf("origin feat-c holds %d commits, want init, wip, and the shipped one", n)
	}
	// The tied bookmarks are the point: ship must touch neither, since moving
	// either one is exactly the hijack --branch would have forced.
	for _, inv := range vcstest.Invocations(t, f.ArgvLog) {
		for _, name := range []string{"feat-a", "feat-b"} {
			if slices.Contains(inv, vcs.JJExactPattern(name)) {
				t.Errorf("ship touched tied bookmark %s: %v", name, inv)
			}
		}
	}
}

// TestShipGTFromALinkedWorktreeTracksItsOwnBranch pins the failure that made
// ccx name one branch and gt track another: an inherited GIT_DIR outranks the
// working directory for git and for gt through it, so a ship from a linked
// worktree adopted whatever the poisoned checkout had checked out.
func TestShipGTFromALinkedWorktreeTracksItsOwnBranch(t *testing.T) {
	f := shipGTRepo(t)
	lane := f.WorktreePath("lane")
	mustRun(t, f.Env(), f.Dir, "git", "worktree", "add", "-q", "-b", "lane", lane)
	writeShipFile(t, lane, "lane.txt", "lane\n")
	mustRun(t, f.Env(), lane, "git", "add", "lane.txt")
	mustRun(t, f.Env(), lane, "git", "commit", "-qm", "lane")
	writeShipFile(t, lane, "f.txt", "dirty\n")
	shipResetLog(t, f)
	t.Setenv("GIT_DIR", filepath.Join(f.Dir, ".git"))
	t.Setenv("GIT_WORK_TREE", f.Dir)
	t.Chdir(lane)

	got, err := runShipCmd(f.ContextIn(lane), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if !strings.HasPrefix(got, "tracked lane onto main · ") {
		t.Errorf("summary = %q, want it to lead with the worktree's own branch", got)
	}
	for _, inv := range shipGTInvocations(t, f) {
		if len(inv) > 2 && inv[0] == "gt" && inv[1] == "track" {
			t.Fatalf("linked worktree started gt track: %v", inv)
		}
	}
	state, err := gtStateQuery(t.Context(), render.Dir(lane), "test")
	if err != nil {
		t.Fatal(err)
	}
	if parents := state["lane"].Parents; len(parents) != 1 || parents[0].Ref != "main" {
		t.Errorf("lane parents = %v, want main", parents)
	}
	if subject := gitAt(t, f.Env(), lane, "log", "-1", "--format=%s", "lane"); subject != "fix: frobnicate" {
		t.Errorf("lane tip = %q, want the commit ship cut", subject)
	}
	if subject := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%s", "main"); subject == "fix: frobnicate" {
		t.Error("the commit landed on main, the branch GIT_DIR named rather than the one checked out")
	}
}

// TestShipWatchCIReadsContextPATH pins both CI watch entry points to the PATH
// the context carries: with no gh there they report gh-missing before asking
// git for a head, whatever the process PATH holds.
func TestShipWatchCIReadsContextPATH(t *testing.T) {
	t.Parallel()
	ctx := render.WithEnv(t.Context(), "PATH="+t.TempDir())
	dir := render.Dir(t.TempDir())
	var errW bytes.Buffer
	for _, tc := range []struct {
		name string
		run  func() (string, []string, error)
	}{
		{"shipWatchCI", func() (string, []string, error) {
			return shipWatchCI(ctx, &errW, dir, vcs.Git, ciPR{}, 0)
		}},
		{"shipWatchCIHead", func() (string, []string, error) {
			return shipWatchCIHead(ctx, &errW, dir, ciPR{}, "deadbeef", 0)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			segment, report, err := tc.run()
			if err != nil {
				t.Fatalf("%s error = %v", tc.name, err)
			}
			if segment != "CI gh-missing" || report != nil {
				t.Errorf("%s = %q, %v, want \"CI gh-missing\", nil", tc.name, segment, report)
			}
		})
	}
}

// shipStopRebase leaves dir in a conflicted rebase whose resolution is staged:
// a REBASE_HEAD that resolves, a rebase state directory, and no unmerged path.
func shipStopRebase(t *testing.T, f *vcstest.Fixture) {
	t.Helper()
	shipDivergeRemote(t, f, "main", "f.txt", "upstream\n")
	writeShipFile(t, f.Dir, "f.txt", "local\n")
	mustRun(t, f.Env(), f.Dir, "git", "add", "-A")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qm", "local")
	mustRun(t, f.Env(), f.Dir, "git", "fetch", "-q", "origin")
	rebase := exec.Command("git", "rebase", "refs/remotes/origin/main") //nolint:gosec // fixed argv against the fixture's TempDir
	rebase.Dir = f.Dir
	rebase.Env = append(os.Environ(), f.Env()...)
	if err := rebase.Run(); err == nil {
		t.Fatal("the seeded rebase did not conflict")
	}
	writeShipFile(t, f.Dir, "f.txt", "resolved\n")
	mustRun(t, f.Env(), f.Dir, "git", "add", "f.txt")
	if unmerged := gitAt(t, f.Env(), f.Dir, "diff", "--name-only", "--diff-filter=U"); unmerged != "" {
		t.Fatalf("seeded rebase still lists %q unmerged, want the resolution staged", unmerged)
	}
}

func TestGitRebaseOntoRefusesARebaseItDidNotStart(t *testing.T) {
	f := shipRepo(t, vcstest.Remote())
	shipStopRebase(t, f)
	head := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD")

	_, err := gitRebaseOnto(f.Context(), render.Dir(f.Dir), "ship", "origin", "main")
	if err == nil || !strings.Contains(err.Error(), "a rebase is already in progress here") {
		t.Fatalf("gitRebaseOnto = %v, want a refusal naming the rebase already running", err)
	}
	if strings.Contains(err.Error(), "conflicts in") {
		t.Errorf("refusal claims conflicts: %v", err)
	}
	if state := gitAt(t, f.Env(), f.Dir, "rev-parse", "--path-format=absolute", "--git-path", "rebase-merge"); !dirExists(state) {
		t.Error("ship aborted the rebase it found in progress")
	}
	if staged := gitAt(t, f.Env(), f.Dir, "diff", "--cached", "--name-only"); staged != "f.txt" {
		t.Errorf("staged resolution = %q, want f.txt still staged", staged)
	}
	if got := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD = %s, want the pre-refusal %s", got, head)
	}
}

// TestShipRefusesARebaseItDidNotStartBeforeCommitting is DA4's Oct 19 lane: a
// predecessor's rebase was left stopped in the worktree, and ship misread its
// detached HEAD as downstack trouble instead of naming it.
func TestShipRefusesARebaseItDidNotStartBeforeCommitting(t *testing.T) {
	f := shipRepo(t, vcstest.Remote())
	shipStopRebase(t, f)
	onto := gitAt(t, f.Env(), f.Dir, "rev-parse", "refs/remotes/origin/main")
	head := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD")

	_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
	want := fmt.Sprintf("ship: a git rebase of main onto %.12s is in progress in %s, and ccx did not start it", onto, f.Dir)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("ship = %v, want %q", err, want)
	}
	if got := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD = %s, want the stopped rebase's %s", got, head)
	}
	if state := gitAt(t, f.Env(), f.Dir, "rev-parse", "--path-format=absolute", "--git-path", "rebase-merge"); !dirExists(state) {
		t.Error("ship touched the rebase it found in progress")
	}
}

func TestShipRefusesTheStateDirectoryACrashedRebaseLeft(t *testing.T) {
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty())
	if err := os.MkdirAll(filepath.Join(f.Dir, ".git", "rebase-merge"), 0o750); err != nil {
		t.Fatalf("mkdir rebase-merge: %v", err)
	}
	head := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD")

	_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch")
	if want := "ship: a git rebase is in progress in " + f.Dir; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("ship = %v, want %q", err, want)
	}
	if got := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD = %s, want nothing committed over %s", got, head)
	}
}

func TestGitRebaseFailureNamesAStopWithNoConflictedFile(t *testing.T) {
	f := shipRepo(t, vcstest.Remote())
	shipStopRebase(t, f)

	err := gitRebaseFailure(f.Context(), render.Dir(f.Dir), "ship", "origin", "main", errors.New("exit status 128"))
	if err == nil {
		t.Fatal("gitRebaseFailure = nil, want the stopped rebase reported")
	}
	if strings.Contains(err.Error(), "conflicts in") {
		t.Errorf("gitRebaseFailure = %v, want no conflict claim when it listed no conflicted file", err)
	}
	if !strings.Contains(err.Error(), "stopped with no conflicted file") {
		t.Errorf("gitRebaseFailure = %v, want it to name the stop it found", err)
	}
	if !strings.Contains(err.Error(), "ccx vcs push moves origin/main onto your head") {
		t.Errorf("gitRebaseFailure = %v, want the recovery kept", err)
	}
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// TestShipRefusesToReplayALandedTrunkCommitOntoItsBranch pins the sequence that
// put a foreign commit into a pull request: the branch is pushed, trunk lands a
// squash, the branch is rebased onto it, and ship then finds its pushed head no
// longer an ancestor. Replaying onto that head moves the branch back off trunk
// and re-applies the squash as the branch's own commit.
func TestShipRefusesToReplayALandedTrunkCommitOntoItsBranch(t *testing.T) {
	f := shipStackedOnALandedTrunk(t, true)
	pushedBefore := gitAt(t, f.Env(), f.Dir, "rev-parse", "refs/remotes/origin/feature")
	landed := gitAt(t, f.Env(), f.Dir, "rev-parse", "refs/remotes/origin/main")

	_, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch", "--no-pr")

	// The damage first, so it is asserted whether or not ship refused: a
	// verdict read only off the error reads a silent corruption as a pass.
	if got := gitAt(t, f.Env(), f.Dir, "rev-parse", "refs/remotes/origin/feature"); got != pushedBefore {
		t.Errorf("origin/feature moved to %s, want nothing pushed", got)
	}
	if !gitContains(t, f, "HEAD", landed) {
		t.Error("the branch was moved back off the trunk it was rebased onto")
	}
	if got := gitLogSubjects(t, f, landed+"..HEAD"); slices.Contains(got, landedTrunkSubject) {
		t.Errorf("HEAD carries %v above the landed trunk, want no copy of %q", got, landedTrunkSubject)
	}

	if err == nil {
		t.Fatal("ship = nil, want a refusal rather than a replay of the landed commit")
	}
	for _, want := range []string{"predates refs/remotes/origin/main", "propose", "ccx vcs push"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("ship error = %v, want it to contain %q", err, want)
		}
	}
}

// TestShipRefusesToForcePushItsOwnRewrittenHistory is the ship that put a
// parent's commit into its child's pull request, and then the one that
// force-pushed a rewrite no flag asked for: viewed is pushed, rebased locally
// onto its updated parent, and shipped. Ship neither replays onto the stale
// origin/viewed nor forces over it; it names ccx vcs push, which publishes a
// rewrite under a lease.
func TestShipRefusesToForcePushItsOwnRewrittenHistory(t *testing.T) {
	for _, tt := range []struct {
		name   string
		build  func(t *testing.T) (f *vcstest.Fixture, args []string, want []string)
		branch string
	}{
		{name: "rebased onto its updated parent", branch: "viewed", build: func(t *testing.T) (*vcstest.Fixture, []string, []string) {
			return shipViewedRebasedOntoItsParent(t, false)
		}},
		{name: "patch copies with no reflog", branch: "viewed", build: func(t *testing.T) (*vcstest.Fixture, []string, []string) {
			return shipViewedRebasedOntoItsParent(t, true)
		}},
		{name: "rebased onto a landed trunk", branch: "feature", build: func(t *testing.T) (*vcstest.Fixture, []string, []string) {
			f := shipStackedOnALandedTrunk(t, false)
			return f, []string{"-m", "fix: frobnicate"}, []string{"fix: frobnicate", "branch work"}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, args, want := tt.build(t)
			pushed := gitAt(t, f.Env(), f.Dir, "rev-parse", "refs/remotes/origin/"+tt.branch)
			shipResetLog(t, f)

			_, err := runShipCmd(f.Context(), t, append(args, "--no-watch", "--no-pr")...)
			if got := gitAt(t, f.Env(), f.Dir, "--git-dir="+f.RemoteDir, "rev-parse", "refs/heads/"+tt.branch); got != pushed {
				t.Errorf("remote %s = %s, want its published head %s left alone", tt.branch, got, pushed)
			}
			if slices.ContainsFunc(vcstest.Invocations(t, f.ArgvLog), func(inv []string) bool {
				return len(inv) > 1 && (inv[1] == "push" || inv[1] == "rebase")
			}) {
				t.Error("ship pushed or rebased over the published head it no longer holds")
			}
			var refusal *shipRefusal
			if !errors.As(err, &refusal) {
				t.Fatalf("ship = %v, want a refusal", err)
			}
			for _, part := range []string{"rewrote origin/" + tt.branch, "published head " + pushed[:12], "ccx vcs push"} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("refusal = %q, want it to contain %q", err, part)
				}
			}
			if got := gitLogSubjects(t, f, "refs/remotes/origin/main..HEAD"); !slices.Equal(got, want) {
				t.Errorf("local history = %v, want %v kept for ccx vcs push", got, want)
			}
		})
	}
}

// shipViewedRebasedOntoItsParent builds viewed on code-src, pushes it, then
// rebases it onto code-src's next commit and adds one more, ready for a
// --no-commit ship. Without a reflog only patch identity marks origin/viewed
// as viewed's own.
func shipViewedRebasedOntoItsParent(t *testing.T, dropReflog bool) (*vcstest.Fixture, []string, []string) {
	t.Helper()
	f := shipRepo(t, vcstest.Remote())
	mustRun(t, f.Env(), f.Dir, "git", "checkout", "-qb", "code-src")
	shipCommitOwnWork(t, f, "src.txt", "code-src base")
	mustRun(t, f.Env(), f.Dir, "git", "push", "-q", "origin", "code-src")
	mustRun(t, f.Env(), f.Dir, "git", "checkout", "-qb", "viewed")
	shipCommitOwnWork(t, f, "viewed.txt", "viewed work")
	mustRun(t, f.Env(), f.Dir, "git", "push", "-qu", "origin", "viewed")
	mustRun(t, f.Env(), f.Dir, "git", "checkout", "-q", "code-src")
	shipCommitOwnWork(t, f, "src2.txt", "code-src update")
	mustRun(t, f.Env(), f.Dir, "git", "push", "-q", "origin", "code-src")
	mustRun(t, f.Env(), f.Dir, "git", "checkout", "-q", "viewed")
	mustRun(t, f.Env(), f.Dir, "git", "rebase", "-q", "code-src")
	shipCommitOwnWork(t, f, "viewed2.txt", "viewed follow-up")
	if dropReflog {
		mustRun(t, f.Env(), f.Dir, "git", "reflog", "expire", "--expire=now", "--all")
	}
	return f, []string{"--no-commit", "--parent", "code-src"}, []string{"viewed follow-up", "viewed work", "code-src update", "code-src base"}
}

// TestShipStillReplaysWhenTheRemoteBranchCarriesRealWork keeps the other case
// honest: a pushed head the local branch lacks is somebody's work, and ship
// must still rebase onto it rather than refuse.
func TestShipStillReplaysWhenTheRemoteBranchCarriesRealWork(t *testing.T) {
	f := shipRepo(t, vcstest.Remote(), vcstest.Branch("feature"))
	shipCommitOwnWork(t, f, "own.txt", "branch work")
	mustRun(t, f.Env(), f.Dir, "git", "push", "-q", "origin", "feature")
	shipPushFromAnotherClone(t, f, "feature", "theirs.txt", "theirs")
	mustRun(t, f.Env(), f.Dir, "git", "fetch", "-q", "origin")
	theirs := gitAt(t, f.Env(), f.Dir, "rev-parse", "refs/remotes/origin/feature")
	writeShipFile(t, f.Dir, "f.txt", "changed\n")

	if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch", "--no-pr"); err != nil {
		t.Fatalf("ship error = %v, want the replay onto the remote branch's own work", err)
	}
	if !gitContains(t, f, "HEAD", theirs) {
		t.Error("ship dropped the work the remote branch carried")
	}
}

const landedTrunkSubject = "upstream"

// shipStackedOnALandedTrunk leaves feature pushed at a head that predates a
// commit trunk has since landed, with the branch already rebased onto it and
// an edit waiting for ship to commit. With collaborated, the pushed head also
// carries a collaborator's commit the branch never held.
func shipStackedOnALandedTrunk(t *testing.T, collaborated bool) *vcstest.Fixture {
	t.Helper()
	f := shipRepo(t, vcstest.Remote(), vcstest.Branch("feature"))
	shipCommitOwnWork(t, f, "own.txt", "branch work")
	mustRun(t, f.Env(), f.Dir, "git", "push", "-q", "origin", "feature")
	if collaborated {
		shipPushFromAnotherClone(t, f, "feature", "theirs.txt", "theirs")
	}
	shipDivergeRemote(t, f, "main", "landed.txt", "landed\n")
	mustRun(t, f.Env(), f.Dir, "git", "fetch", "-q", "origin")
	mustRun(t, f.Env(), f.Dir, "git", "rebase", "-q", "refs/remotes/origin/main")
	writeShipFile(t, f.Dir, "f.txt", "changed\n")
	return f
}

// shipPushFromAnotherClone lands a commit on branch from a clone standing on
// it, the collaborator push shipDivergeRemote cannot make: its clone stands on
// the default branch, so a push to a branch ahead of it is rejected.
func shipPushFromAnotherClone(t *testing.T, f *vcstest.Fixture, branch, name, subject string) {
	t.Helper()
	clone := filepath.Join(filepath.Dir(f.Dir), "collaborator")
	mustRun(t, f.Env(), filepath.Dir(f.Dir), "git", "clone", "-q", "--branch", branch, f.RemoteDir, clone)
	mustRun(t, f.Env(), clone, "git", "config", "user.email", "t@t.t")
	mustRun(t, f.Env(), clone, "git", "config", "user.name", "t")
	writeShipFile(t, clone, name, subject+"\n")
	mustRun(t, f.Env(), clone, "git", "add", name)
	mustRun(t, f.Env(), clone, "git", "commit", "-qm", subject)
	mustRun(t, f.Env(), clone, "git", "push", "-q", "origin", branch)
}

func shipCommitOwnWork(t *testing.T, f *vcstest.Fixture, name, subject string) {
	t.Helper()
	writeShipFile(t, f.Dir, name, subject+"\n")
	mustRun(t, f.Env(), f.Dir, "git", "add", name)
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qm", subject)
}

func gitContains(t *testing.T, f *vcstest.Fixture, ref, maybe string) bool {
	t.Helper()
	cmd := exec.Command("git", "merge-base", "--is-ancestor", maybe, ref) //nolint:gosec // fixture TempDir, literal argv
	cmd.Dir = f.Dir
	cmd.Env = append(os.Environ(), f.Env()...)
	return cmd.Run() == nil
}

func gitLogSubjects(t *testing.T, f *vcstest.Fixture, revRange string) []string {
	t.Helper()
	out := gitAt(t, f.Env(), f.Dir, "log", "--format=%s", revRange)
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

func TestShipGitFetchesOnlyTheRefsItReads(t *testing.T) {
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty(), vcstest.Branch("feature"))
	mustRun(t, f.Env(), f.Dir, "git", "push", "-q", "origin", "main:gone")
	mustRun(t, f.Env(), f.Dir, "git", "config", "remote.origin.fetch", "+refs/heads/main:refs/remotes/origin/main")
	mustRun(t, f.Env(), f.Dir, "git", "config", "--add", "remote.origin.fetch", "+refs/heads/gone:refs/remotes/origin/gone")
	mustRun(t, f.Env(), f.Dir, "git", "push", "-q", "origin", "--delete", "gone")

	if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch", "--no-pr"); err != nil {
		t.Fatalf("ship error = %v, want the push unaffected by a refspec naming a deleted branch", err)
	}
	if got, want := gitAt(t, f.Env(), f.RemoteDir, "rev-parse", "refs/heads/feature"), gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD"); got != want {
		t.Errorf("remote feature = %s, want the shipped head %s", got, want)
	}
}

// shipPushedFeature commits feature work, pushes it, and moves main past it on
// the remote and locally, returning the feature head the remote holds.
func shipPushedFeature(t *testing.T) (*vcstest.Fixture, string) {
	t.Helper()
	f := shipRepo(t, vcstest.Remote(), vcstest.Branch("feature"))
	writeShipFile(t, f.Dir, "feature.txt", "feature\n")
	mustRun(t, f.Env(), f.Dir, "git", "add", "feature.txt")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qm", "feature")
	mustRun(t, f.Env(), f.Dir, "git", "push", "-q", "origin", "feature")
	pushed := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD")
	shipDivergeRemote(t, f, "main", "u.txt", "upstream\n")
	mustRun(t, f.Env(), f.Dir, "git", "fetch", "-q", "origin", "+refs/heads/main:refs/remotes/origin/main")
	writeShipFile(t, f.Dir, "feature.txt", "amended\n")
	return f, pushed
}

func TestShipGitAmendAfterALocalRebaseLeasesTheLastPush(t *testing.T) {
	f, pushed := shipPushedFeature(t)
	mustRun(t, f.Env(), f.Dir, "git", "rebase", "-q", "--autostash", "origin/main")

	if _, err := runShipCmd(f.Context(), t, "--amend", "-m", "feature", "--no-watch", "--no-pr"); err != nil {
		t.Fatalf("ship error = %v, want the amend published over this branch's own last push", err)
	}
	head := gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD")
	if got := gitAt(t, f.Env(), f.Dir, "--git-dir="+f.RemoteDir, "rev-parse", "refs/heads/feature"); got != head {
		t.Errorf("remote feature = %s, want the amended head %s", got, head)
	}
	lease := []string{"git", "push", "--no-follow-tags", "--quiet", "--no-thin", "origin", "--force-with-lease=feature:" + pushed, "feature"}
	if !slices.ContainsFunc(vcstest.Invocations(t, f.ArgvLog), func(inv []string) bool { return slices.Equal(inv, lease) }) {
		t.Errorf("invocations lack %v, the lease on the last push", lease)
	}
}

func TestShipGitAmendRefusesAFetchedForeignHead(t *testing.T) {
	f, _ := shipPushedFeature(t)
	foreign := shipFetchedForeignFeature(t, f)
	mustRun(t, f.Env(), f.Dir, "git", "rebase", "-q", "--autostash", "origin/main")

	_, err := runShipCmd(f.Context(), t, "--amend", "-m", "feature", "--no-watch", "--no-pr")
	if err == nil || !strings.Contains(err.Error(), "origin/feature is not a head feature has held") {
		t.Fatalf("error = %v, want the foreign-head refusal", err)
	}
	if got := gitAt(t, f.Env(), f.Dir, "--git-dir="+f.RemoteDir, "rev-parse", "refs/heads/feature"); got != foreign {
		t.Errorf("remote feature = %s, want the foreign head %s untouched", got, foreign)
	}
}

func TestShipGitPushesALocallyTrackingBranchToOrigin(t *testing.T) {
	f := shipRepo(t, vcstest.Remote(), vcstest.Dirty(), vcstest.Branch("feature"))
	mustRun(t, f.Env(), f.Dir, "git", "config", "branch.feature.remote", ".")

	if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-watch", "--no-pr"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if got, want := gitAt(t, f.Env(), f.RemoteDir, "rev-parse", "refs/heads/feature"), gitAt(t, f.Env(), f.Dir, "rev-parse", "HEAD"); got != want {
		t.Errorf("origin feature = %s, want the shipped head %s", got, want)
	}
}

// shipFetchedForeignFeature lands a commit on origin's feature from another
// clone and fetches it, returning that foreign head.
func shipFetchedForeignFeature(t *testing.T, f *vcstest.Fixture) string {
	t.Helper()
	theirs := filepath.Join(filepath.Dir(f.Dir), "theirs")
	mustRun(t, f.Env(), filepath.Dir(f.Dir), "git", "clone", "-q", "-b", "feature", f.RemoteDir, theirs)
	writeShipFile(t, theirs, "theirs.txt", "theirs\n")
	mustRun(t, f.Env(), theirs, "git", "add", "theirs.txt")
	mustRun(t, f.Env(), theirs, "git", "-c", "user.email=t@t.t", "-c", "user.name=t", "commit", "-qm", "theirs")
	mustRun(t, f.Env(), theirs, "git", "push", "-q", "origin", "feature")
	mustRun(t, f.Env(), f.Dir, "git", "fetch", "-q", "origin", "+refs/heads/feature:refs/remotes/origin/feature")
	return gitAt(t, f.Env(), f.Dir, "rev-parse", "refs/remotes/origin/feature")
}

func TestShipGitAmendRefusesAForeignHeadSplicedIntoTheReflog(t *testing.T) {
	for _, splice := range []string{"replace", "graft"} {
		t.Run(splice, func(t *testing.T) {
			f, pushed := shipPushedFeature(t)
			tree := gitAt(t, f.Env(), f.Dir, "rev-parse", pushed+"^{tree}")
			side := gitAt(t, f.Env(), f.Dir, "commit-tree", tree, "-p", pushed, "-m", "side")
			mustRun(t, f.Env(), f.Dir, "git", "update-ref", "-m", "side", "refs/heads/feature", side)
			mustRun(t, f.Env(), f.Dir, "git", "update-ref", "-m", "back", "refs/heads/feature", pushed)
			foreign := shipFetchedForeignFeature(t, f)
			if splice == "replace" {
				mustRun(t, f.Env(), f.Dir, "git", "replace", "--graft", side, foreign)
			} else {
				grafts := gitAt(t, f.Env(), f.Dir, "rev-parse", "--git-path", "info/grafts")
				writeShipFile(t, f.Dir, grafts, side+" "+foreign+"\n")
			}

			_, err := runShipCmd(f.Context(), t, "--amend", "-m", "feature", "--no-watch", "--no-pr")
			if err == nil || !strings.Contains(err.Error(), "origin/feature is not a head feature has held") {
				t.Fatalf("error = %v, want the foreign-head refusal", err)
			}
			if got := gitAt(t, f.Env(), f.Dir, "--git-dir="+f.RemoteDir, "rev-parse", "refs/heads/feature"); got != foreign {
				t.Errorf("remote feature = %s, want the foreign head %s untouched", got, foreign)
			}
		})
	}
}

// TestShipGTNoPushLeavesAPublishedParentWhereItStands is the adopted stack's
// --no-push ship: a published parent sat off its own parent, and the restack
// that followed the commit rewrote it and its parent revision locally though
// the ship pushed nothing.
func TestShipGTNoPushLeavesAPublishedParentWhereItStands(t *testing.T) {
	f := shipGTRepo(t, vcstest.GTStack("base", "mid", "feature"))
	mustRun(t, f.Env(), f.Dir, "git", "push", "-q", "origin", "base", "mid")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "base")
	writeShipFile(t, f.Dir, "base.txt", "amended\n")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qa", "--amend", "--no-edit")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "feature")
	heads := func() []string {
		return []string{
			gitAt(t, f.Env(), f.Dir, "rev-parse", "base"),
			gitAt(t, f.Env(), f.Dir, "rev-parse", "mid"),
		}
	}
	before := heads()
	shipGTReady(t, f)

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if after := heads(); !slices.Equal(after, before) {
		t.Errorf("base and mid = %v, want them left at %v: both are published and the ship pushed nothing", after, before)
	}
	if want := "left mid (" + gtHeldPublished + ") off its parent"; !strings.Contains(got, want) {
		t.Errorf("summary = %q, want it to name %q", got, want)
	}
}

func TestShipGTNoPushCommitsAPublishedBranchOnItsHeadWhenItsParentMoved(t *testing.T) {
	f := shipGTRepo(t, vcstest.GTStack("base", "feature"))
	mustRun(t, f.Env(), f.Dir, "git", "push", "-q", "origin", "base", "feature")
	published := gitAt(t, f.Env(), f.Dir, "rev-parse", "feature")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "base")
	writeShipFile(t, f.Dir, "base.txt", "amended\n")
	mustRun(t, f.Env(), f.Dir, "git", "commit", "-qa", "--amend", "--no-edit")
	moved := gitAt(t, f.Env(), f.Dir, "rev-parse", "base")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "feature")
	shipGTReady(t, f)

	got, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push")
	if err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if parent := gitAt(t, f.Env(), f.Dir, "rev-parse", "feature^"); parent != published {
		t.Errorf("the commit sits on %s, want feature's published head %s", parent, published)
	}
	if after := gitAt(t, f.Env(), f.Dir, "rev-parse", "base"); after != moved {
		t.Errorf("base = %s, want its moved head %s left alone", after, moved)
	}
	if want := "kept feature on its published base though base moved — run ccx vcs stack rebase to replay it onto base"; !strings.Contains(got, want) {
		t.Errorf("summary = %q, want it to name %q", got, want)
	}
	if strings.Contains(got, "restacked") {
		t.Errorf("summary = %q, want no restack reported", got)
	}
}

// TestShipGTNoPushRestacksOntoTheFetchedTrunk is monorepo-consumer-2's
// --no-push ship: base was restacked onto a trunk this clone's origin/main has
// not fetched, so replaying against the stale ref moved base back onto it as a
// second copy of its own commit and the child onto that copy.
func TestShipGTNoPushRestacksOntoTheFetchedTrunk(t *testing.T) {
	f := shipGTRepo(t, vcstest.GTStack("base", "feature"))
	stale := gitAt(t, f.Env(), f.Dir, "rev-parse", "refs/remotes/origin/main")
	restackAdvanceRemote(t, f, "main", "trunk2.txt", "trunk2\n")
	mustRun(t, f.Env(), f.Dir, "git", "fetch", "-q", "origin", "+refs/heads/main:refs/remotes/origin/main")
	trunk := gitAt(t, f.Env(), f.Dir, "rev-parse", "refs/remotes/origin/main")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "base")
	mustRun(t, f.Env(), f.Dir, "git", "rebase", "-q", "origin/main")
	commonDir := gitAt(t, f.Env(), f.Dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err := gtmeta.RecordRestacked(t.Context(), commonDir, map[string]string{"base": trunk}); err != nil {
		t.Fatalf("record base as restacked: %v", err)
	}
	published := gitAt(t, f.Env(), f.Dir, "rev-parse", "base")
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-q", "feature")
	mustRun(t, f.Env(), f.Dir, "git", "update-ref", "refs/remotes/origin/main", stale)
	shipGTReady(t, f)

	if _, err := runShipCmd(f.Context(), t, "-m", "fix: frobnicate", "--no-push"); err != nil {
		t.Fatalf("ship error = %v", err)
	}
	if got := gitAt(t, f.Env(), f.Dir, "rev-parse", "base"); got != published {
		t.Errorf("base = %s, want it left on the fetched trunk at %s", got, published)
	}
	if got := gitAt(t, f.Env(), f.Dir, "rev-list", "--count", "base..feature"); got != "2" {
		t.Errorf("feature carries %s commits above base, want its own commit and the shipped one", got)
	}
	if got := gitAt(t, f.Env(), f.Dir, "merge-base", "base", "feature"); got != published {
		t.Errorf("feature forks from base at %s, want base's head %s", got, published)
	}
	if got := gitAt(t, f.Env(), f.Dir, "rev-parse", "refs/remotes/origin/main"); got != trunk {
		t.Errorf("origin/main = %s, want the fetched trunk %s", got, trunk)
	}
}

func TestShipNoWatchDefaultsFromTheEnvironmentUnlessTheFlagIsNamed(t *testing.T) {
	tests := []struct {
		name    string
		env     []string
		named   bool
		noWatch bool
		want    bool
	}{
		{"a person's shell watches", nil, false, false, false},
		{"env set skips the watch", []string{envShipNoWatch + "=1"}, false, false, true},
		{"other env value watches", []string{envShipNoWatch + "=0"}, false, false, false},
		{"a Claude Code session skips the watch", []string{envClaudeSessionKey + "=s1"}, false, false, true},
		{"a Codex session skips the watch", []string{envCodexThreadKey + "=t1"}, false, false, true},
		{"a Cursor IDE session skips the watch", []string{harness.EnvCursorVersion + "=1.0"}, false, false, true},
		{"a Cursor Cloud Agent skips the watch", []string{harness.EnvCursorAgentSocket + "=/tmp/s"}, false, false, true},
		{"a Grok session skips the watch", []string{harness.EnvGrokSessionID + "=g1"}, false, false, true},
		{"a pi session skips the watch", []string{harness.EnvPiSessionID + "=p1"}, false, false, true},
		{"named --no-watch=false watches in an agent session", []string{envClaudeSessionKey + "=s1", envShipNoWatch + "=1"}, true, false, false},
		{"named --no-watch skips in a person's shell", nil, true, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := append(append([]string{envShipNoWatch + "="}, harness.ClearEnv()...), tt.env...)
			ctx := render.WithEnv(t.Context(), env...)
			if got := shipNoWatch(ctx, tt.named, tt.noWatch); got != tt.want {
				t.Errorf("shipNoWatch() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestShipOnCursorCloudSkipsPRAndAddsSubscriptionHint(t *testing.T) {
	f := shipRepo(t, vcstest.Remote())
	mustRun(t, f.Env(), f.Dir, "git", "switch", "-qc", "feat/cloud-ship")
	writeShipFile(t, f.Dir, "cloud.txt", "hello\n")
	f.Setenv(harness.EnvCursorAgentSocket, "/tmp/cursor-agent.sock")

	out, err := runShipCmd(f.Context(), t, "-m", "feat: cloud change", "--pr-title", "feat: cloud change")
	if err != nil {
		t.Fatalf("ship on cursor cloud: %v (out=%q)", err, out)
	}
	if !strings.Contains(out, "PR skipped (use ManagePullRequest)") {
		t.Errorf("output = %q, want ManagePullRequest hint", out)
	}
	if !strings.Contains(out, "watch skipped (use cursor-subscriptions)") {
		t.Errorf("output = %q, want cursor-subscriptions hint", out)
	}
	body := gitAt(t, f.Env(), f.Dir, "log", "-1", "--format=%B")
	if strings.Contains(body, "Claude-Session-Id:") {
		t.Errorf("commit message unexpectedly carried Claude-Session-Id: %q", body)
	}
}
