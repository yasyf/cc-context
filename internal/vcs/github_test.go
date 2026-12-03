package vcs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yasyf/cc-context/internal/execstub"

	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/vcstest"
)

// ghGoldenDir holds the gh runs internal/cli recorded from the real binary, one
// JSON container per scenario. It resolves once, before a fixture chdirs out of
// the package directory.
var ghGoldenDir = func() string {
	dir, err := filepath.Abs(filepath.Join("..", "cli", "testdata", "gh", "cli"))
	if err != nil {
		panic("resolve gh golden dir: " + err.Error())
	}
	return dir
}()

// ghGolden is one recorded gh run: the argv it was given and the streams and
// status it answered with, byte for byte.
type ghGolden struct {
	Argv   []string `json:"argv"`
	Exit   int      `json:"exit"`
	Stdout string   `json:"stdout"`
	Stderr string   `json:"stderr"`
}

func loadGHGolden(t *testing.T, name string) ghGolden {
	t.Helper()
	path := filepath.Join(ghGoldenDir, name+".json")
	data, err := os.ReadFile(path) //nolint:gosec // path is the checked-in golden corpus, named by a test literal
	if err != nil {
		t.Fatalf("read gh golden %s: %v", name, err)
	}
	var g ghGolden
	if err := json.Unmarshal(data, &g); err != nil {
		t.Fatalf("decode gh golden %s: %v", name, err)
	}
	return g
}

// ghArgvDeviation is the one argument a scenario could not be captured with:
// recorded is what the capture had to pass, production what the real call passes
// in its place — empty when production passes nothing there at all.
type ghArgvDeviation struct{ recorded, production string }

// ghArgvDeviations names every golden whose recorded argv cannot equal the
// invocation production makes, so ghAssertServed still holds a served golden
// against every other argument of the call it answers. testdata/gh/README.md,
// "Where a recording deviates from production argv", carries the reason: the
// foreign-repository reads must name their repository, because production's
// repos/{owner}/{repo} resolves to the working directory's and none of those is
// it.
var ghArgvDeviations = map[string]ghArgvDeviation{
	"repo-api-foreign": {recorded: "repos/cli/cli", production: ghRepoPath},
	"repo-api-missing": {recorded: "repos/yasyf/cc-context-does-not-exist", production: ghRepoPath},
}

// ghRepoPath is the REST path production reads the repository through; gh fills
// the placeholders from the working directory's remote.
const ghRepoPath = "repos/{owner}/{repo}"

// ghRepoVerb is the replay key of that read.
const ghRepoVerb = "api " + ghRepoPath

// ghWantArgv is the invocation a golden may honestly answer: the argv it was
// recorded with, carrying whatever deviation it declares.
func ghWantArgv(t *testing.T, name string) []string {
	t.Helper()
	argv := slices.Clone(loadGHGolden(t, name).Argv)
	dev, ok := ghArgvDeviations[name]
	if !ok {
		return argv
	}
	i := slices.Index(argv, dev.recorded)
	if i < 0 {
		t.Fatalf("golden %s no longer holds the recorded %q — its ghArgvDeviations entry is stale", name, dev.recorded)
	}
	if dev.production == "" {
		return slices.Delete(argv, i, i+1)
	}
	argv[i] = dev.production
	return argv
}

// ghAssertServed holds every call the replay answered against the golden that
// answered it. The script keys a response on the "$1 $2" pair alone, so without
// this a golden recorded for one invocation is served for another and
// production asking GitHub a different question passes unnoticed.
func ghAssertServed(t *testing.T, log string, runs map[string][]string) {
	t.Helper()
	served := map[string]int{}
	for i, argv := range ghCalls(t, log) {
		verb := argv[0] + " " + argv[1]
		served[verb]++
		names := runs[verb]
		if served[verb] > len(names) {
			t.Errorf("gh call %d %q: the recorded %q runs are exhausted", i+1, argv, verb)
			continue
		}
		name := names[served[verb]-1]
		if want := ghWantArgv(t, name); !slices.Equal(argv, want) {
			t.Errorf("gh call %d argv = %q, but golden %s answers %q", i+1, argv, name, want)
		}
	}
}

// ghReplay installs a gh that answers the Nth call for a verb — the "$1 $2" pair
// keying runs — with the Nth golden named for it, and records every argv it saw
// as an argc-prefixed NUL-framed record. GitHub is a network boundary, so the
// binary stays a script; every byte it prints came off a real gh run, a call
// past the recorded runs exits 2 rather than inventing an answer, and every call
// is held against its golden's own argv when the test ends. It lands on f's PATH
// too, for a call driving f.Context() rather than the process's own.
func ghReplay(t *testing.T, f *vcstest.Fixture, runs map[string][]string) (argvLog string) {
	t.Helper()
	dir := t.TempDir()
	argvLog = filepath.Join(dir, "argv")
	state := filepath.Join(dir, "state")
	for verb, names := range runs {
		slug := strings.NewReplacer(" ", "-", "/", "_").Replace(verb)
		mustMkdir(t, state)
		mustWriteFile(t, filepath.Join(state, slug+".n"), "0")
		for i, name := range names {
			g := loadGHGolden(t, name)
			run := filepath.Join(state, slug, strconv.Itoa(i+1))
			mustMkdir(t, run)
			mustWriteFile(t, filepath.Join(run, "stdout"), g.Stdout)
			mustWriteFile(t, filepath.Join(run, "stderr"), g.Stderr)
			mustWriteFile(t, filepath.Join(run, "exit"), strconv.Itoa(g.Exit))
		}
	}

	script := "#!/bin/sh\n" +
		`printf '%s\0' "$#" "$@" >> ` + shQuote(argvLog) + "\n" +
		`state=` + shQuote(state) + "\n" +
		`key=$(printf '%s-%s' "$1" "$2" | tr / _)` + "\n" +
		`counter="$state/$key.n"` + "\n" +
		`if [ ! -f "$counter" ]; then` + "\n" +
		`  printf 'gh replay: no recorded runs for: %s\n' "$*" >&2` + "\n" +
		"  exit 2\n" +
		"fi\n" +
		`n=$(($(cat "$counter") + 1))` + "\n" +
		`printf '%s' "$n" > "$counter"` + "\n" +
		`run="$state/$key/$n"` + "\n" +
		`if [ ! -d "$run" ]; then` + "\n" +
		`  printf 'gh replay: call %s of "%s %s" exhausts the recorded runs\n' "$n" "$1" "$2" >&2` + "\n" +
		"  exit 2\n" +
		"fi\n" +
		`cat "$run/stdout"` + "\n" +
		`cat "$run/stderr" >&2` + "\n" +
		`exit "$(cat "$run/exit")"` + "\n"

	binDir := filepath.Join(dir, "bin")
	mustMkdir(t, binDir)
	execstub.Write(t, filepath.Join(binDir, "gh"), script)
	f.PrependPATH(binDir)
	t.Cleanup(func() { ghAssertServed(t, argvLog, runs) })
	return argvLog
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ghCalls decodes the replay's log into one argv per invocation, in order. A log
// never written reads as no calls.
func ghCalls(t *testing.T, log string) [][]string {
	t.Helper()
	data, err := os.ReadFile(log) //nolint:gosec // log is the replay's own path, minted under the test's TempDir
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read gh argv log: %v", err)
	}
	if len(data) == 0 {
		return nil
	}
	if data[len(data)-1] != 0 {
		t.Fatalf("gh argv log %s: final record missing its trailing NUL", log)
	}
	fields := strings.Split(string(data[:len(data)-1]), "\x00")
	var out [][]string
	for i := 0; i < len(fields); {
		argc, err := strconv.Atoi(fields[i])
		if err != nil {
			t.Fatalf("gh argv log %s: argc %q at field %d: %v", log, fields[i], i, err)
		}
		if i+1+argc > len(fields) {
			t.Fatalf("gh argv log %s: argc %d at field %d overruns the log", log, argc, i)
		}
		out = append(out, slices.Clone(fields[i+1:i+1+argc]))
		i += 1 + argc
	}
	return out
}

// ghVerbCount counts the recorded calls whose leading argument pair is verb.
func ghVerbCount(t *testing.T, log, verb string) int {
	t.Helper()
	n := 0
	for _, argv := range ghCalls(t, log) {
		if argv[0]+" "+argv[1] == verb {
			n++
		}
	}
	return n
}

// withoutFetchTime drops the timestamp so a record read back off the cache
// compares equal to the one that wrote it: the fetched value carries a monotonic
// reading the JSON round trip does not.
func withoutFetchTime(r Repo) Repo {
	r.FetchedAt = time.Time{}
	return r
}

func TestRepoOwnership(t *testing.T) {
	tests := []struct {
		name                            string
		repo                            Repo
		writable, mine, personal, known bool
	}{
		{
			name:     "admin on own public repo",
			repo:     Repo{Owner: "yasyf", ViewerLogin: "yasyf", ViewerPermission: "ADMIN", Affiliated: true},
			writable: true, mine: true, personal: true,
		},
		{
			name:     "maintainer on an org repo",
			repo:     Repo{Owner: "poetic", ViewerLogin: "yasyf", ViewerPermission: "MAINTAIN", Affiliated: true},
			writable: true, mine: true,
		},
		{
			name:  "write collaborator on a foreign public repo",
			repo:  Repo{Owner: "cli", ViewerLogin: "yasyf", ViewerPermission: "WRITE"},
			known: true,
		},
		{
			name:  "read on a foreign public repo",
			repo:  Repo{Owner: "cli", ViewerLogin: "yasyf", ViewerPermission: "READ"},
			known: true,
		},
		{
			name: "read on a private repo",
			repo: Repo{Owner: "acme", ViewerLogin: "yasyf", ViewerPermission: "READ", IsPrivate: true},
			mine: true,
		},
		{
			name:  "zero value is nobody's",
			repo:  Repo{},
			known: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.repo.Writable(); got != tt.writable {
				t.Errorf("Writable() = %v, want %v", got, tt.writable)
			}
			if got := tt.repo.Mine(); got != tt.mine {
				t.Errorf("Mine() = %v, want %v", got, tt.mine)
			}
			if got := tt.repo.Personal(); got != tt.personal {
				t.Errorf("Personal() = %v, want %v", got, tt.personal)
			}
			if got := tt.repo.AffiliationKnown(); got != tt.known {
				t.Errorf("AffiliationKnown() = %v, want %v", got, tt.known)
			}
		})
	}
}

// TestViewerAffiliation runs the ownership predicates against the membership
// gh really answered for each owner rather than a literal Affiliated. GitHub
// spells each account in the case its owner chose and compares them without
// one, so the recorded yasyf must still affiliate an owner spelled YASYF.
func TestViewerAffiliation(t *testing.T) {
	tests := []struct {
		name, golden, asked, owner string
		affiliated, mine, personal bool
	}{
		{name: "the viewer itself", golden: "viewer-graphql-own", asked: "yasyf", owner: "yasyf", affiliated: true, mine: true, personal: true},
		{name: "the viewer in another case", golden: "viewer-graphql-own", asked: "yasyf", owner: "YASYF", affiliated: true, mine: true, personal: true},
		{name: "an organization the viewer belongs to", golden: "viewer-graphql-member", asked: "PostPushr", owner: "PostPushr", affiliated: true, mine: true},
		{name: "an owner the viewer has nothing to do with", golden: "viewer-graphql-foreign", asked: "cli", owner: "cli"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := vcstest.Repo(t)
			f.Isolate(t)
			ghReplay(t, f, map[string][]string{"api graphql": {tt.golden}})

			v, err := fetchViewer(f.Context(), tt.asked)
			if err != nil {
				t.Fatalf("fetchViewer: %v", err)
			}
			if v.Login != "yasyf" {
				t.Fatalf("viewer = %+v, want the login the golden recorded", v)
			}
			repo := Repo{Owner: tt.owner, ViewerLogin: v.Login, ViewerPermission: "READ"}
			repo.Affiliated = affiliated(repo.Owner, v)
			if repo.Affiliated != tt.affiliated {
				t.Errorf("Affiliated = %v, want %v", repo.Affiliated, tt.affiliated)
			}
			if got := repo.Mine(); got != tt.mine {
				t.Errorf("Mine() = %v, want %v", got, tt.mine)
			}
			if got := repo.Personal(); got != tt.personal {
				t.Errorf("Personal() = %v, want %v", got, tt.personal)
			}
		})
	}
}

// TestViewerWithRepoScopeToken replays the membership query recorded with a
// classic token holding only the repo scope, the token CI jobs ship with. It is
// the one GitHub read a lookup makes whose answer depends on the token's
// scopes: asking for the viewer's organizations failed that token with
// INSUFFICIENT_SCOPES, so a query that needs read:org cannot be re-recorded
// here.
func TestViewerWithRepoScopeToken(t *testing.T) {
	f := vcstest.Repo(t)
	f.Isolate(t)
	ghReplay(t, f, map[string][]string{"api graphql": {"viewer-graphql-repo-scope"}})

	v, err := fetchViewer(f.Context(), "cli")
	if err != nil {
		t.Fatalf("fetchViewer: %v", err)
	}
	if want := (viewer{Login: "poetic-svc"}); v != want {
		t.Fatalf("fetchViewer = %+v, want %+v", v, want)
	}
}

func TestLookupRepoCachesExplicitRepositoryContext(t *testing.T) {
	f := vcstest.Repo(t, vcstest.Worktree("feat"))
	f.Isolate(t)
	t.Setenv("GH_REPO", "yasyf/cc-context")
	log := ghReplay(t, f, map[string][]string{
		ghRepoVerb:    {"repo-api-foreign", "repo-api-own"},
		"api graphql": {"viewer-graphql-foreign"},
		"api user":    {"user-api-own"},
	})
	ctx := f.Context()
	foreign, err := LookupRepo(ctx, render.Dir(f.Dir), false)
	if err != nil || foreign.NameWithOwner != "cli/cli" {
		t.Fatalf("named repository with ambient GH_REPO = %+v, %v", foreign, err)
	}
	forkContext := render.WithEnv(ctx, "GH_REPO=yasyf/cc-context")
	fork, err := LookupRepo(forkContext, render.Dir(f.Dir), false)
	if err != nil || fork.NameWithOwner != "yasyf/cc-context" {
		t.Fatalf("explicit repository = %+v, %v", fork, err)
	}
	cached, err := LookupRepo(forkContext, render.Dir(f.WorktreePath("feat")), false)
	if err != nil || withoutFetchTime(cached) != withoutFetchTime(fork) {
		t.Fatalf("same context in linked worktree = %+v, %v", cached, err)
	}
	defaultRepo, err := LookupRepo(ctx, render.Dir(f.Dir), false)
	if err != nil || withoutFetchTime(defaultRepo) != withoutFetchTime(foreign) {
		t.Fatalf("default repository after override = %+v, %v", defaultRepo, err)
	}
	if got := ghVerbCount(t, log, ghRepoVerb); got != 2 {
		t.Fatalf("repository reads = %d, want 2", got)
	}
}

func TestLookupRepoCachesCommandScopedRouting(t *testing.T) {
	for _, key := range []string{
		"remote.origin.url",
		"remote.origin.pushurl",
		"url.https://github.com/yasyf/.insteadOf",
		"url.https://github.com/yasyf/.pushInsteadOf",
	} {
		t.Run(key, func(t *testing.T) {
			f := vcstest.Repo(t)
			f.Isolate(t)
			log := ghReplay(t, f, map[string][]string{
				ghRepoVerb:    {"repo-api-foreign", "repo-api-own"},
				"api graphql": {"viewer-graphql-foreign"},
				"api user":    {"user-api-own"},
			})
			ctx := f.Context()
			foreign, err := LookupRepo(ctx, render.Dir(f.Dir), false)
			if err != nil || foreign.NameWithOwner != "cli/cli" {
				t.Fatalf("default repository = %+v, %v", foreign, err)
			}
			scoped := render.WithEnv(ctx,
				"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0="+key,
				"GIT_CONFIG_VALUE_0=https://github.com/yasyf/cc-context.git")
			fork, err := LookupRepo(scoped, render.Dir(f.Dir), false)
			if err != nil || fork.NameWithOwner != "yasyf/cc-context" {
				t.Fatalf("scoped repository = %+v, %v", fork, err)
			}
			cached, err := LookupRepo(scoped, render.Dir(f.Dir), false)
			if err != nil || withoutFetchTime(cached) != withoutFetchTime(fork) {
				t.Fatalf("repeated scoped repository = %+v, %v", cached, err)
			}
			defaultRepo, err := LookupRepo(ctx, render.Dir(f.Dir), false)
			if err != nil || withoutFetchTime(defaultRepo) != withoutFetchTime(foreign) {
				t.Fatalf("default repository after scoped lookup = %+v, %v", defaultRepo, err)
			}
			if got := ghVerbCount(t, log, ghRepoVerb); got != 2 {
				t.Fatalf("repository reads = %d, want 2", got)
			}
		})
	}
}

func TestLookupRepoCachesCommandScopedIncludes(t *testing.T) {
	for _, key := range []string{"include.path", "includeIf.gitdir:**.path"} {
		t.Run(key, func(t *testing.T) {
			f := vcstest.Repo(t, vcstest.Remote(), vcstest.Worktree("feat"))
			f.Isolate(t)
			f.Out(t, "git", "config", "--unset-all", "remote.origin.url")
			log := ghReplay(t, f, map[string][]string{
				ghRepoVerb:    {"repo-api-foreign", "repo-api-own"},
				"api graphql": {"viewer-graphql-foreign"},
				"api user":    {"user-api-own"},
			})
			replay := render.LookPath(f.Context(), "gh")
			bin := t.TempDir()
			execstub.Write(t, filepath.Join(bin, "gh"), "#!/bin/sh\n"+
				`remote=$(git remote get-url origin) || exit`+"\n"+
				`test "$remote" = "$CCX_EXPECT_REMOTE" || exit 2`+"\n"+
				`exec `+shQuote(replay)+` "$@"`+"\n")
			f.PrependPATH(bin)
			ctx := f.Context()
			contexts := make([]context.Context, 0, 2)
			for _, owner := range []string{"cli/cli", "yasyf/cc-context"} {
				remote := "https://github.com/" + owner + ".git"
				include := filepath.Join(t.TempDir(), "routing.gitconfig")
				mustWriteFile(t, include, "[remote \"origin\"]\n\turl = "+remote+"\n")
				scoped := render.WithEnv(ctx, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0="+key, "GIT_CONFIG_VALUE_0="+include, "CCX_EXPECT_REMOTE="+remote)
				effective, err := render.RunCLI(scoped, render.Dir(f.Dir), "git", []string{"remote", "get-url", "origin"})
				if err != nil || strings.TrimSpace(effective) != remote {
					t.Fatalf("included effective remote = %q, %v; want %q", effective, err, remote)
				}
				repo, err := LookupRepo(scoped, render.Dir(f.Dir), false)
				if err != nil || repo.NameWithOwner != owner {
					t.Fatalf("included repository = %+v, %v; want %q", repo, err, owner)
				}
				contexts = append(contexts, scoped)
			}
			for i, owner := range []string{"cli/cli", "yasyf/cc-context"} {
				repo, err := LookupRepo(contexts[i], render.Dir(f.WorktreePath("feat")), false)
				if err != nil || repo.NameWithOwner != owner {
					t.Fatalf("repeated included repository in linked worktree = %+v, %v; want %q", repo, err, owner)
				}
			}
			if got := ghVerbCount(t, log, ghRepoVerb); got != 2 {
				t.Fatalf("repository reads = %d, want 2", got)
			}
		})
	}
}

func TestLookupRepoCaches(t *testing.T) {
	f := vcstest.Repo(t)
	f.Isolate(t)
	ghReplay(t, f, map[string][]string{
		ghRepoVerb:    {"repo-api-own", "repo-api-foreign", "repo-api-own"},
		"api user":    {"user-api-own", "user-api-own"},
		"api graphql": {"viewer-graphql-foreign"},
	})
	ctx := f.Context()

	own := Repo{
		NameWithOwner:    "yasyf/cc-context",
		Owner:            "yasyf",
		ViewerLogin:      "yasyf",
		ViewerPermission: "ADMIN",
		Affiliated:       true,
		DefaultBranch:    "main",
	}
	foreign := Repo{
		NameWithOwner:    "cli/cli",
		Owner:            "cli",
		ViewerLogin:      "yasyf",
		ViewerPermission: "READ",
		DefaultBranch:    "trunk",
	}

	cold, err := LookupRepo(ctx, render.Dir(f.Dir), false)
	if err != nil {
		t.Fatalf("cold LookupRepo: %v", err)
	}
	if got := withoutFetchTime(cold); got != own {
		t.Fatalf("cold LookupRepo = %+v, want %+v", got, own)
	}
	if cold.FetchedAt.IsZero() {
		t.Error("FetchedAt is zero, want the moment of the fetch")
	}
	if !cold.Writable() || !cold.Mine() || !cold.Personal() {
		t.Errorf("own repo: Writable() = %v, Mine() = %v, Personal() = %v, want all true", cold.Writable(), cold.Mine(), cold.Personal())
	}

	warm, err := LookupRepo(ctx, render.Dir(f.Dir), false)
	if err != nil {
		t.Fatalf("warm LookupRepo: %v", err)
	}
	if got := withoutFetchTime(warm); got != own {
		t.Fatalf("warm LookupRepo = %+v, want the cached %+v — a second fetch would have answered cli/cli", got, own)
	}

	refreshed, err := LookupRepo(ctx, render.Dir(f.Dir), true)
	if err != nil {
		t.Fatalf("refreshed LookupRepo: %v", err)
	}
	if got := withoutFetchTime(refreshed); got != foreign {
		t.Fatalf("refreshed LookupRepo = %+v, want the second recorded run %+v", got, foreign)
	}
	if refreshed.Writable() || refreshed.Mine() || refreshed.Personal() {
		t.Errorf("foreign repo: Writable() = %v, Mine() = %v, Personal() = %v, want all false", refreshed.Writable(), refreshed.Mine(), refreshed.Personal())
	}

	bumpRepoSchema(t, f.Dir)
	bumped, err := LookupRepo(ctx, render.Dir(f.Dir), false)
	if err != nil {
		t.Fatalf("post-schema-bump LookupRepo: %v", err)
	}
	if got := withoutFetchTime(bumped); got != own {
		t.Fatalf("post-schema-bump LookupRepo = %+v, want the third recorded run %+v — a record of an unknown schema was served", got, own)
	}
}

// TestLookupRepoSharesOneRecordAcrossWorktrees pins the cache key to the
// repository rather than the checkout: the replay holds one recorded run per
// verb, so a linked worktree paying its own lookup exits 2.
func TestLookupRepoSharesOneRecordAcrossWorktrees(t *testing.T) {
	f := vcstest.Repo(t, vcstest.Worktree("feat"))
	log := ghReplay(t, f, map[string][]string{
		ghRepoVerb: {"repo-api-own"},
		"api user": {"user-api-own"},
	})
	ctx := f.Context()

	main, err := LookupRepo(ctx, render.Dir(f.Dir), false)
	if err != nil {
		t.Fatalf("LookupRepo(main): %v", err)
	}
	linked, err := LookupRepo(ctx, render.Dir(f.WorktreePath("feat")), false)
	if err != nil {
		t.Fatalf("LookupRepo(worktree): %v", err)
	}
	if withoutFetchTime(linked) != withoutFetchTime(main) {
		t.Errorf("worktree lookup = %+v, want the main checkout's %+v", linked, main)
	}
	if got := ghVerbCount(t, log, ghRepoVerb); got != 1 {
		t.Errorf("gh %s calls = %d, want 1 for both checkouts of one repository", ghRepoVerb, got)
	}
}

// TestLookupRepoUnresolvableName drives the path gh takes when the repository
// does not resolve: an unknowable answer wraps ErrNoGitHub and carries GitHub's
// own diagnostic, and the viewer is never asked, so the replay records none.
func TestLookupRepoUnresolvableName(t *testing.T) {
	f := vcstest.Repo(t)
	log := ghReplay(t, f, map[string][]string{ghRepoVerb: {"repo-api-missing"}})

	repo, err := LookupRepo(f.Context(), render.Dir(f.Dir), false)
	if !errors.Is(err, ErrNoGitHub) {
		t.Fatalf("LookupRepo = %+v, %v; want an error wrapping ErrNoGitHub", repo, err)
	}
	if want := "Not Found (HTTP 404)"; !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want it to carry gh's own %q", err, want)
	}
	if got := ghVerbCount(t, log, "api graphql") + ghVerbCount(t, log, "api user"); got != 0 {
		t.Errorf("viewer calls = %d, want 0: a repository that does not resolve needs no viewer", got)
	}
}

func TestLookupRepoWithoutGH(t *testing.T) {
	t.Parallel()
	ctx := render.WithEnv(t.Context(), "CLAUDE_PLUGIN_DATA="+t.TempDir(), "PATH="+t.TempDir())

	_, err := LookupRepo(ctx, render.Dir(t.TempDir()), false)
	if !errors.Is(err, ErrNoGitHub) {
		t.Fatalf("error = %v, want it to wrap ErrNoGitHub", err)
	}
	if want := "gh not on PATH"; !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want %q: gh must be absent from the PATH the context carries, not merely unable to answer", err, want)
	}
}

// bumpRepoSchema rewrites root's cached record with an unknown schema, the
// shape a future format change leaves behind.
func bumpRepoSchema(t *testing.T, root string) {
	t.Helper()
	path, err := RepoCachePath(context.Background(), root)
	if err != nil {
		t.Fatalf("repo cache path: %v", err)
	}
	var rec repoRecord
	data, err := os.ReadFile(path) //nolint:gosec // path is the test's own cache dir
	if err != nil {
		t.Fatalf("read cached record: %v", err)
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatalf("decode cached record: %v", err)
	}
	rec.Schema = githubSchema + 1
	bumped, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("encode bumped record: %v", err)
	}
	if err := os.WriteFile(path, bumped, 0o600); err != nil {
		t.Fatalf("write bumped record: %v", err)
	}
}

func TestInstallationTokenReadsRepositoryWithoutHumanIdentity(t *testing.T) {
	f := vcstest.Repo(t)
	f.Isolate(t)
	f.Setenv("GH_TOKEN", "ghs_installation")
	f.Setenv("GITHUB_TOKEN", "github_pat_ignored")
	log := ghReplay(t, f, map[string][]string{ghRepoVerb: {"repo-api-own"}})
	repo, err := fetchRepo(f.Context(), render.Dir(f.Dir))
	if err != nil {
		t.Fatal(err)
	}
	if !repo.Installation || repo.ViewerLogin != "" || repo.Personal() || !repo.Mine() {
		t.Fatalf("repo=%+v", repo)
	}
	if len(ghCalls(t, log)) != 1 {
		t.Fatalf("installation performed human lookup: %v", ghCalls(t, log))
	}
}

func TestHumanTokenKeepsUserLookupDespiteLowerPriorityInstallationToken(t *testing.T) {
	f := vcstest.Repo(t)
	f.Isolate(t)
	f.Setenv("GH_TOKEN", "github_pat_human")
	f.Setenv("GITHUB_TOKEN", "ghs_ignored")
	ghReplay(t, f, map[string][]string{ghRepoVerb: {"repo-api-own"}, "api user": {"user-api-own"}})
	repo, err := fetchRepo(f.Context(), render.Dir(f.Dir))
	if err != nil {
		t.Fatal(err)
	}
	if repo.Installation || repo.ViewerLogin != "yasyf" || !repo.Personal() {
		t.Fatalf("repo=%+v", repo)
	}
}

func TestInstallationRepositoryCacheIsSeparateWithoutStoringTokenIdentity(t *testing.T) {
	f := vcstest.Repo(t)
	f.Isolate(t)
	human := render.WithEnv(f.Context(), "GH_TOKEN=", "GITHUB_TOKEN=")
	first := render.WithEnv(human, "GH_TOKEN=ghs_first_installation")
	second := render.WithEnv(human, "GITHUB_TOKEN=ghs_second_installation")
	humanPath, err := RepoCachePath(human, f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	firstPath, err := RepoCachePath(first, f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	secondPath, err := RepoCachePath(second, f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if firstPath == humanPath || firstPath != secondPath {
		t.Fatalf("human=%s first=%s second=%s", humanPath, firstPath, secondPath)
	}
	if strings.Contains(firstPath, "ghs_") {
		t.Fatalf("cache path contains token: %s", firstPath)
	}
}

func TestHumanLookupDiscardsInstallationRecordAtOriginalCachePath(t *testing.T) {
	f := vcstest.Repo(t)
	f.Isolate(t)
	f.Setenv("GH_TOKEN", "")
	f.Setenv("GITHUB_TOKEN", "")
	ghReplay(t, f, map[string][]string{ghRepoVerb: {"repo-api-own"}, "api user": {"user-api-own"}})
	ctx := f.Context()
	path, err := RepoCachePath(ctx, f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	err = storeRecord(path, repoRecord{Schema: githubSchema, Repo: Repo{NameWithOwner: "yasyf/cc-context", Owner: "yasyf", Installation: true, FetchedAt: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := LookupRepo(ctx, render.Dir(f.Dir), false)
	if err != nil {
		t.Fatal(err)
	}
	if repo.Installation || repo.ViewerLogin != "yasyf" {
		t.Fatalf("cached installation leaked to human context: %+v", repo)
	}
}

func TestFetchRepoDegradesOnUserIdentity403(t *testing.T) {
	const (
		privateOrgRepo = `{"full_name":"Forge-AI/monorepo","owner":{"login":"Forge-AI","type":"Organization"},"private":true,"default_branch":"dev","permissions":{"admin":false,"maintain":false,"push":false,"triage":false,"pull":false}}`
		publicUserRepo = `{"full_name":"yasyf/cc-context","owner":{"login":"yasyf","type":"User"},"private":false,"default_branch":"main","permissions":{"admin":false,"maintain":false,"push":false,"triage":false,"pull":false}}`
		publicOrgRepo  = `{"full_name":"cli/cli","owner":{"login":"cli","type":"Organization"},"private":false,"default_branch":"trunk","permissions":{"admin":false,"maintain":false,"push":false,"triage":false,"pull":false}}`
		foreignRead    = `{"full_name":"cli/cli","owner":{"login":"cli","type":"User"},"private":false,"default_branch":"trunk","permissions":{"admin":false,"maintain":false,"push":false,"triage":false,"pull":true}}`
	)

	tests := []struct {
		name             string
		repoJSON         string
		identityVerb     string
		identityStderr   string
		wantErr          bool
		wantInstallation bool
		wantMine         bool
		wantPermission   string
	}{
		{
			name:             "installation 403 on api user for private org repo",
			repoJSON:         privateOrgRepo,
			identityVerb:     "api user",
			identityStderr:   "gh: Resource not accessible by integration (HTTP 403)\n",
			wantInstallation: true,
			wantMine:         true,
		},
		{
			name:             "installation 403 on api user for public user repo",
			repoJSON:         publicUserRepo,
			identityVerb:     "api user",
			identityStderr:   "gh: Resource not accessible by integration (HTTP 403)\n",
			wantInstallation: true,
			wantMine:         true,
		},
		{
			name:             "installation 403 on graphql viewer for public org repo",
			repoJSON:         publicOrgRepo,
			identityVerb:     "api graphql",
			identityStderr:   "gh: Resource not accessible by integration (HTTP 403)\n",
			wantInstallation: true,
			wantMine:         true,
		},
		{
			name:           "restricted non-integration 403 on api user omits viewer without marking installation",
			repoJSON:       foreignRead,
			identityVerb:   "api user",
			identityStderr: "gh: Resource not accessible by personal access token (HTTP 403)\n",
			wantPermission: "READ",
		},
		{
			name:           "rate limit 403 on api user still fails",
			repoJSON:       privateOrgRepo,
			identityVerb:   "api user",
			identityStderr: "gh: API rate limit exceeded (HTTP 403)\n",
			wantErr:        true,
		},
		{
			name:           "secondary rate limit 403 on api user still fails",
			repoJSON:       privateOrgRepo,
			identityVerb:   "api user",
			identityStderr: "gh: You have exceeded a secondary rate limit. Please wait a few minutes before you try again. (HTTP 403)\n",
			wantErr:        true,
		},
		{
			name:           "401 on api user still fails",
			repoJSON:       privateOrgRepo,
			identityVerb:   "api user",
			identityStderr: "gh: Bad Credentials (HTTP 401)\n",
			wantErr:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := vcstest.Repo(t)
			f.Setenv("GH_TOKEN", "")
			f.Setenv("GITHUB_TOKEN", "")
			binDir := filepath.Join(t.TempDir(), "bin")
			mustMkdir(t, binDir)
			script := "#!/bin/sh\n" +
				`case "$1 $2" in` + "\n" +
				`  "` + ghRepoVerb + `") printf '%s' ` + shQuote(tt.repoJSON) + ` ;;` + "\n" +
				`  ` + shQuote(tt.identityVerb) + `) printf '%s' ` + shQuote(tt.identityStderr) + ` >&2; exit 1 ;;` + "\n" +
				`  *) printf 'unexpected gh invocation: %s\n' "$*" >&2; exit 2 ;;` + "\n" +
				"esac\n"
			execstub.Write(t, filepath.Join(binDir, "gh"), script)
			f.PrependPATH(binDir)

			repo, err := fetchRepo(f.Context(), render.Dir(f.Dir))
			if tt.wantErr {
				if !errors.Is(err, ErrNoGitHub) {
					t.Fatalf("fetchRepo() = (%+v, %v), want error wrapping ErrNoGitHub", repo, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("fetchRepo() error = %v, want nil", err)
			}
			if repo.Installation != tt.wantInstallation {
				t.Errorf("Installation = %v, want %v", repo.Installation, tt.wantInstallation)
			}
			if repo.ViewerLogin != "" {
				t.Errorf("ViewerLogin = %q, want empty", repo.ViewerLogin)
			}
			if repo.Affiliated {
				t.Errorf("Affiliated = true, want false")
			}
			if repo.ViewerPermission != tt.wantPermission {
				t.Errorf("ViewerPermission = %q, want %q", repo.ViewerPermission, tt.wantPermission)
			}
			if repo.Mine() != tt.wantMine {
				t.Errorf("Mine() = %v, want %v", repo.Mine(), tt.wantMine)
			}
			if repo.Personal() {
				t.Errorf("Personal() = true, want false")
			}
		})
	}
}
