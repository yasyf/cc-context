package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yasyf/cc-notes/model"
	"github.com/yasyf/cc-notes/notes"
	"golang.org/x/sync/errgroup"
	_ "modernc.org/sqlite"

	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/semsearch/engine"
	"github.com/yasyf/cc-context/internal/semsearch/index"
	"github.com/yasyf/cc-context/internal/vcstest"
)

func reindexAnswerAuthority(ctx context.Context, dir string, args ...string) error {
	_, err := render.RunCLI(ctx, render.Dir(dir), "cc-notes", append([]string{"reindex"}, args...))
	return err
}

func openAnswerWriter(t *testing.T, f *vcstest.Fixture) *notes.Client {
	t.Helper()
	if err := reindexAnswerAuthority(t.Context(), f.Dir); err != nil {
		t.Fatal(err)
	}
	writer, err := notes.Open(f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	return writer
}

func TestAnswerMatchFramesBeforeSearch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		input   string
		invalid bool
	}{
		{name: "eof"},
		{name: "partial", input: `{"type":"query"`, invalid: true},
		{name: "wrong type", input: `{"type":"other","query":"x"}`, invalid: true},
		{name: "missing query", input: `{"type":"query"}`, invalid: true},
		{name: "invalid UTF-8", input: "{\"type\":\"query\",\"query\":\"\xff\"}", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			called := false
			search := func(context.Context, index.OnlineAnswerFeed, string, string, []string, int) ([]index.OnlineAnswer, error) {
				called = true
				return nil, nil
			}
			err := answerMatchSession(t.Context(), strings.NewReader(tc.input), &output, index.OnlineAnswerFeed{}, t.TempDir(), 5, search)
			if (err != nil) != tc.invalid {
				t.Fatalf("error=%v invalid=%v", err, tc.invalid)
			}
			if called {
				t.Fatal("search called before a valid query")
			}
			if !strings.HasPrefix(output.String(), "{\"type\":\"ready\",\"protocol\":1}\n") {
				t.Fatalf("ready missing: %s", output.String())
			}
		})
	}
}

func TestAnswerMatchPreservesPythonPolicyInputs(t *testing.T) {
	queries := []string{"éaaaaaaaé", "αaaaaaaaβ", "\u0301aaaaaaa\u0301", "_aaaaaaa_", "1aaaaaaa2", strings.Repeat("界", 2000)}
	for _, query := range queries {
		excluded := []string{" AAAAAAA ", "aaaaaaa-extra", "12345678", "aaaaaaa"}
		input, err := json.Marshal(answerMatchQuery{Type: "query", Query: &query, Exclude: excluded})
		if err != nil {
			t.Fatal(err)
		}
		feed := index.OnlineAnswerFeed{Filter: `{"labels":["scope:durable"]}`}
		var output bytes.Buffer
		sentinel := errors.New("rank boundary")
		called := false
		search := func(_ context.Context, gotFeed index.OnlineAnswerFeed, _, got string, excludes []string, k int) ([]index.OnlineAnswer, error) {
			called = true
			if got != query || fmt.Sprint(excludes) != fmt.Sprint(excluded) || k != 9 || gotFeed.Filter != feed.Filter {
				t.Fatalf("policy input changed: %q %v %d %q", got, excludes, k, gotFeed.Filter)
			}
			return nil, sentinel
		}
		if err := answerMatchSession(t.Context(), bytes.NewReader(input), &output, feed, t.TempDir(), 9, search); !errors.Is(err, sentinel) {
			t.Fatalf("search error=%v", err)
		}
		if !called {
			t.Fatal("search skipped")
		}
	}
}

func testServerAnswerSearcher(t *testing.T, emb index.Embedder, noBuild bool) answerMatchSearcher {
	t.Helper()
	cache := index.NewOnlineAnswerCache()
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Fatal(err)
		}
	})
	s := &answerServer{
		embedder: &answerEmbedder{provider: func(context.Context) (index.Embedder, error) { return emb, nil }},
		cache:    cache,
	}
	return s.searcher(noBuild)
}

func TestAnswerMatchSourceFailureBeforeReady(t *testing.T) {
	var output bytes.Buffer
	err := runAnswerMatchWith(t.Context(), strings.NewReader(""), &output, t.TempDir(), notes.AnswerCorpusFilter{Program: "p", CacheDir: t.TempDir()}, 5, testServerAnswerSearcher(t, testAnswerEmbedder{}, false))
	if err == nil || output.Len() != 0 {
		t.Fatalf("source failure=%v output=%q", err, output.String())
	}
}

func TestAnswerMatchSnapshotHydrationDuringConcurrentEdit(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	answer, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "old title", Body: "old body", Tags: []string{"scope:durable", "program:p"}})
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	_, _, err = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--program", "p", "--corpus-dir", root, "--build-only")
	if err != nil {
		t.Fatal(err)
	}

	var hookErr error
	edited := false
	emb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		if !edited {
			edited = true
			title, body := "new title", "new body"
			if _, editErr := writer.EditAnswer(t.Context(), answer.ID, notes.AnswerEdit{Title: &title, Body: &body}); editErr != nil {
				hookErr = editErr
			} else {
				_, _, hookErr = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--program", "p", "--corpus-dir", root, "--build-only")
			}
		}
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}

	res, _, err := runMatchAnswersCmdTest(t, emb, "old", "--repo", f.Dir, "--program", "p", "--corpus-dir", root, "--json-session", "-k", "5")
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Answers) != 1 || res.Answers[0].ID != string(answer.ID) || res.Answers[0].Title != "old title" || res.Answers[0].Body != "old body" {
		t.Fatalf("mixed snapshot hydration: %+v", res)
	}

	nextRes, _, err := runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "new", "--repo", f.Dir, "--program", "p", "--corpus-dir", root, "--json-session", "--no-build", "-k", "5")
	if err != nil {
		t.Fatal(err)
	}
	if len(nextRes.Answers) != 1 || nextRes.Answers[0].Title != "new title" || nextRes.Answers[0].Body != "new body" {
		t.Fatalf("next query stale: %+v", nextRes)
	}
}

func TestAnswerMatchNonPositiveKReachesSource(t *testing.T) {
	for _, k := range []int{0, -1} {
		t.Run(fmt.Sprint(k), func(t *testing.T) {
			var direct, output bytes.Buffer
			repo, root := t.TempDir(), t.TempDir()
			filter := notes.AnswerCorpusFilter{Program: "p", CacheDir: root}
			want := runAnswerMatchWith(t.Context(), strings.NewReader(""), &direct, repo, filter, k, testServerAnswerSearcher(t, testAnswerEmbedder{}, false))
			runSession := func(ctx context.Context, input io.Reader, out io.Writer, r string, f notes.AnswerCorpusFilter, limit int, noBuild bool) error {
				return runAnswerSessionOnTestServer(ctx, t, testAnswerEmbedder{}, input, out, r, f, limit, noBuild)
			}
			cmd := newMatchAnswersCmdWith(runSession, buildAnswerMatch)
			cmd.SetIn(strings.NewReader(""))
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			cmd.SetArgs([]string{"--repo", repo, "--program", "p", "--corpus-dir", root, "--json-session", "-k", fmt.Sprint(k)})
			got := cmd.ExecuteContext(t.Context())
			if want == nil || got == nil || got.Error() != want.Error() {
				t.Fatalf("source error changed for k=%d: got=%v want=%v", k, got, want)
			}
		})
	}
}

type testAnswerEmbedder struct {
	encode func([]string) [][]float32
}

func (testAnswerEmbedder) Dims() int { return 2 }

func (e testAnswerEmbedder) Encode(_ context.Context, texts []string) ([][]float32, error) {
	if e.encode != nil {
		return e.encode(texts), nil
	}
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = []float32{1, 0}
	}
	return vectors, nil
}

type countingAnswerFeed struct {
	source      index.AnswerFeedSource
	mu          sync.Mutex
	calls       int
	lastSince   index.AnswerFeedCursor
	lastNext    index.AnswerFeedCursor
	lastReset   bool
	lastChanges int
}

func (f *countingAnswerFeed) AnswerChanges(ctx context.Context, since index.AnswerFeedCursor) ([]index.AnswerChange, index.AnswerFeedCursor, bool, error) {
	changes, next, reset, err := f.source.AnswerChanges(ctx, since)
	if err == nil {
		f.mu.Lock()
		f.calls++
		f.lastSince = since
		f.lastNext = next
		f.lastReset = reset
		f.lastChanges = len(changes)
		f.mu.Unlock()
	}
	return changes, next, reset, err
}

func decodeMatchAnswersOutput(t *testing.T, output *bytes.Buffer) answerMatchResult {
	t.Helper()
	decoder := json.NewDecoder(output)
	var ready map[string]any
	if err := decoder.Decode(&ready); err != nil {
		t.Fatalf("decode ready: %v", err)
	}
	if ready["type"] != "ready" {
		t.Fatalf("ready=%v", ready)
	}
	var result answerMatchResult
	if err := decoder.Decode(&result); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	return result
}

func runMatchAnswersCmdTest(t *testing.T, emb index.Embedder, query string, args ...string) (answerMatchResult, string, error) {
	t.Helper()
	return runMatchAnswersCmdTestWithWrap(t, emb, nil, query, args...)
}

func runMatchAnswersCmdTestWithWrap(t *testing.T, emb index.Embedder, wrap func(index.OnlineAnswerFeed) index.OnlineAnswerFeed, query string, args ...string) (answerMatchResult, string, error) {
	t.Helper()
	applyWrap := func(feed index.OnlineAnswerFeed) index.OnlineAnswerFeed {
		if wrap != nil {
			return wrap(feed)
		}
		return feed
	}
	runSession := func(ctx context.Context, input io.Reader, output io.Writer, repo string, filter notes.AnswerCorpusFilter, k int, noBuild bool) error {
		return runAnswerSessionOnTestServerWithWrap(ctx, t, emb, wrap, input, output, repo, filter, k, noBuild)
	}
	build := func(ctx context.Context, feed index.OnlineAnswerFeed, root string) error {
		return engine.SyncOwnedAnswers(ctx, emb, applyWrap(feed), root)
	}
	cmd := newMatchAnswersCmdWith(runSession, build)
	var stdout, stderr bytes.Buffer
	input := ""
	if query != "" {
		raw, err := json.Marshal(answerMatchQuery{Type: "query", Query: &query, Exclude: []string{}})
		if err != nil {
			t.Fatal(err)
		}
		input = string(raw) + "\n"
	}
	cmd.SetIn(strings.NewReader(input))
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(t.Context())
	out := stdout.String()
	if err != nil || query == "" {
		return answerMatchResult{}, out, err
	}
	return decodeMatchAnswersOutput(t, bytes.NewBufferString(out)), out, nil
}

func TestAnswerMatchLabelFilterExcludesUnlabeled(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	both, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Deploy freeze", Body: "freeze deploys on Friday", Tags: []string{"scope:durable", "from:owner"}})
	if err != nil {
		t.Fatal(err)
	}
	durableOnly, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Deploy freeze", Body: "freeze deploys on Friday", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}
	unlabeled, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Deploy freeze", Body: "freeze deploys on Friday"})
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	res, _, err := runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "deploy freeze Friday",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "-k", "10",
	)
	if err != nil {
		t.Fatal(err)
	}
	gotIDs := make([]string, len(res.Answers))
	for i, a := range res.Answers {
		gotIDs[i] = a.ID
	}
	slices.Sort(gotIDs)
	wantIDs := []string{string(both.ID), string(durableOnly.ID)}
	slices.Sort(wantIDs)
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("single label ids=%v want=%v (unlabeled=%s)", gotIDs, wantIDs, unlabeled.ID)
	}

	res, _, err = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "deploy freeze Friday",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--label", "from:owner", "--json-session", "-k", "10",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Answers) != 1 || res.Answers[0].ID != string(both.ID) {
		t.Fatalf("multi label answers=%+v want=[%s]", res.Answers, both.ID)
	}
}

func TestAnswerMatchMisspelledBodyMatchesRetrievalText(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	distractor, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Unrelated", Body: "unrelated", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}
	target, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Decision", Body: "nonraise it by 2500", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}

	emb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		vectors := make([][]float32, len(texts))
		for i, text := range texts {
			if strings.Contains(text, "unrelated") || text == "spend cap limit" {
				vectors[i] = []float32{1, 0}
			} else {
				vectors[i] = []float32{0, 1}
			}
		}
		return vectors
	}}

	root := t.TempDir()
	before, _, err := runMatchAnswersCmdTest(t, emb, "spend cap limit",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "-k", "1",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Answers) != 1 || before.Answers[0].ID != string(distractor.ID) {
		t.Fatalf("before retrieval_text=%+v want distractor %s", before.Answers, distractor.ID)
	}

	rt := "Spend cap limit: no, raise the spend cap by 2500."
	if _, err := writer.EditAnswer(t.Context(), target.ID, notes.AnswerEdit{RetrievalText: &rt}); err != nil {
		t.Fatal(err)
	}

	after, _, err := runMatchAnswersCmdTest(t, emb, "spend cap limit",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "-k", "1",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Answers) != 1 || after.Answers[0].ID != string(target.ID) || after.Answers[0].Body != "nonraise it by 2500" {
		t.Fatalf("after retrieval_text=%+v want target %s with verbatim body", after.Answers, target.ID)
	}
}

func TestAnswerMatchRefusesLabelWithProgramOrBranch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "label with program", args: []string{"--label", "scope:durable", "--program", "p", "--json-session"}, wantErr: "--label cannot combine with --program or --branch"},
		{name: "label with branch", args: []string{"--label", "scope:durable", "--branch", "main", "--json-session"}, wantErr: "--label cannot combine with --program or --branch"},
		{name: "label with program build-only", args: []string{"--label", "scope:durable", "--program", "p", "--build-only"}, wantErr: "--label cannot combine with --program or --branch"},
		{name: "build-only with json-session", args: []string{"--label", "scope:durable", "--build-only", "--json-session"}, wantErr: "--build-only cannot combine with --json-session"},
		{name: "no-build with build-only", args: []string{"--label", "scope:durable", "--no-build", "--build-only"}, wantErr: "--no-build cannot combine with --build-only"},
		{name: "no-build without session", args: []string{"--label", "scope:durable", "--no-build"}, wantErr: "match-answers requires --json-session or --build-only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			cmd := newMatchAnswersCmd()
			cmd.SilenceUsage = true
			cmd.SetIn(strings.NewReader(""))
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetArgs(append([]string{"--repo", t.TempDir(), "--corpus-dir", t.TempDir()}, tc.args...))
			err := cmd.ExecuteContext(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error=%v want substring %q", err, tc.wantErr)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout=%q want empty", stdout.String())
			}
		})
	}
}

func TestAnswerMatchBuildOnlyPublishesWarmIndex(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	answer, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Spend cap?", Body: "raise spend cap by 2500", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	var buildTexts []string
	buildEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		buildTexts = append(buildTexts, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	_, stdout, err := runMatchAnswersCmdTest(t, buildEmb, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only")
	if err != nil {
		t.Fatal(err)
	}
	if stdout != "" {
		t.Fatalf("build-only stdout=%q want empty", stdout)
	}
	if len(buildTexts) != 1 {
		t.Fatalf("build-only encoded %d chunks, want 1", len(buildTexts))
	}

	var queryTexts []string
	queryEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		queryTexts = append(queryTexts, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	res, _, err := runMatchAnswersCmdTest(t, queryEmb, "spend cap", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "-k", "5")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(queryTexts, []string{"spend cap"}) {
		t.Fatalf("warm session after build-only encoded %q, want only query", queryTexts)
	}
	if len(res.Answers) != 1 || res.Answers[0].ID != string(answer.ID) || res.Answers[0].Title != "Spend cap?" || res.Answers[0].Body != "raise spend cap by 2500" {
		t.Fatalf("warm session answers=%+v want [%s]", res.Answers, answer.ID)
	}
}

func TestAnswerMatchCaughtUpMakesNoCutOrFullDiff(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	first, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Deploy freeze", Body: "freeze deploys on Friday", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Rollback rule", Body: "never roll back schema migrations", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	_, _, err = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only")
	if err != nil {
		t.Fatal(err)
	}

	var counter *countingAnswerFeed
	var queryTexts []string
	queryEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		queryTexts = append(queryTexts, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	res, _, err := runMatchAnswersCmdTestWithWrap(t, queryEmb, func(feed index.OnlineAnswerFeed) index.OnlineAnswerFeed {
		counter = &countingAnswerFeed{source: feed.Source}
		feed.Source = counter
		return feed
	}, "deploy freeze Friday",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "5",
	)
	if err != nil {
		t.Fatal(err)
	}
	if counter == nil || counter.calls != 1 || counter.lastSince.Epoch == "" || counter.lastSince.Seq == 0 || counter.lastReset || counter.lastChanges != 0 {
		t.Fatalf("caught-up feed observation=%+v, want 1 caught-up call with non-zero cursor and 0 changes", counter)
	}
	if !slices.Equal(queryTexts, []string{"deploy freeze Friday"}) {
		t.Fatalf("caught-up encoded %q, want only query", queryTexts)
	}
	if len(res.Answers) == 0 || res.Answers[0].ID != string(first.ID) || res.Answers[0].Title != "Deploy freeze" || res.Answers[0].Body != "freeze deploys on Friday" {
		t.Fatalf("caught-up answers=%+v want top hit %s", res.Answers, first.ID)
	}

	cutFiles, err := filepath.Glob(filepath.Join(root, "*.sqlite"))
	if err != nil || len(cutFiles) != 0 {
		t.Fatalf("unexpected cut files in corpus-dir=%v err=%v", cutFiles, err)
	}
}

func TestAnswerMatchNoBuildFindsNewlyAddedAnswerWithoutBuildOnly(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	first, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{
		Title: "Deploy freeze",
		Body:  "freeze deploys on Friday",
		Tags:  []string{"scope:durable"},
	})
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	res, _, err := runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "deploy freeze Friday",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "5",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Answers) != 1 || res.Answers[0].ID != string(first.ID) {
		t.Fatalf("initial --no-build answers=%+v want [%s]", res.Answers, first.ID)
	}

	second, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{
		Title: "Spend cap",
		Body:  "raise spend cap by 2500",
		Tags:  []string{"scope:durable"},
	})
	if err != nil {
		t.Fatal(err)
	}

	var encodedTexts []string
	emb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		encodedTexts = append(encodedTexts, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	res, _, err = runMatchAnswersCmdTest(t, emb, "spend cap",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "5",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Answers) == 0 || res.Answers[0].ID != string(second.ID) || res.Answers[0].Title != "Spend cap" || res.Answers[0].Body != "raise spend cap by 2500" {
		t.Fatalf("--no-build after addition answers=%+v want top hit %s", res.Answers, second.ID)
	}
	if len(encodedTexts) != 2 {
		t.Fatalf("--no-build after addition encoded %d texts (%q), want 1 added doc + 1 query", len(encodedTexts), encodedTexts)
	}
	databases, err := filepath.Glob(filepath.Join(root, "ccx", "answers-*.sqlite"))
	if err != nil || len(databases) != 1 {
		t.Fatalf("sqlite files=%v err=%v, want 1", databases, err)
	}
}

func TestAnswerMatchNoBuildRemovesAndSupersedesMembers(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	keep, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Keep rule", Body: "deploy freeze policy", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}
	removed, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Removed rule", Body: "deploy freeze policy", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}
	superseded, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Old rule", Body: "deploy freeze policy", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}
	replacement, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "New rule", Body: "deploy freeze policy", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	_, _, err = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := writer.RemoveAnswer(t.Context(), removed.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.SupersedeAnswer(t.Context(), superseded.ID, replacement.ID); err != nil {
		t.Fatal(err)
	}

	var queryTexts []string
	queryEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		queryTexts = append(queryTexts, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	res, _, err := runMatchAnswersCmdTest(t, queryEmb, "deploy freeze policy",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "10",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(queryTexts, []string{"deploy freeze policy"}) {
		t.Fatalf("--no-build after remove+supersede encoded %q, want only query", queryTexts)
	}
	gotIDs := make([]string, len(res.Answers))
	for i, a := range res.Answers {
		gotIDs[i] = a.ID
	}
	slices.Sort(gotIDs)
	wantIDs := []string{string(keep.ID), string(replacement.ID)}
	slices.Sort(wantIDs)
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("--no-build after remove+supersede ids=%v want=%v", gotIDs, wantIDs)
	}
}

func TestAnswerMatchReindexNewEpochReconciles(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	keep, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Keep rule", Body: "deploy freeze policy", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}
	removed, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Removed rule", Body: "deploy freeze policy", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}
	edited, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Editable rule", Body: "deploy freeze old body", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	_, _, err = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := writer.RemoveAnswer(t.Context(), removed.ID); err != nil {
		t.Fatal(err)
	}
	newBody := "deploy freeze updated body"
	if _, err := writer.EditAnswer(t.Context(), edited.ID, notes.AnswerEdit{Body: &newBody}); err != nil {
		t.Fatal(err)
	}
	if err := reindexAnswerAuthority(t.Context(), f.Dir); err != nil {
		t.Fatal(err)
	}
	added, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Post-reindex rule", Body: "deploy freeze new epoch", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}

	var counter *countingAnswerFeed
	var encodedTexts []string
	emb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		encodedTexts = append(encodedTexts, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	res, _, err := runMatchAnswersCmdTestWithWrap(t, emb, func(feed index.OnlineAnswerFeed) index.OnlineAnswerFeed {
		counter = &countingAnswerFeed{source: feed.Source}
		feed.Source = counter
		return feed
	}, "deploy freeze",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "10",
	)
	if err != nil {
		t.Fatal(err)
	}
	if counter == nil || !counter.lastReset {
		t.Fatalf("post-reindex feed=%+v, want reset=true", counter)
	}
	if len(encodedTexts) != 3 {
		t.Fatalf("post-reindex encoded %d texts (%q), want 2 changed/added docs + 1 query", len(encodedTexts), encodedTexts)
	}
	gotIDs := make([]string, len(res.Answers))
	for i, a := range res.Answers {
		gotIDs[i] = a.ID
	}
	slices.Sort(gotIDs)
	wantIDs := []string{string(keep.ID), string(edited.ID), string(added.ID)}
	slices.Sort(wantIDs)
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("post-reindex ids=%v want=%v", gotIDs, wantIDs)
	}
}

func TestAnswerMatchConcurrentQueriesOverOneDelta(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	_, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "First rule", Body: "deploy freeze policy", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	_, _, err = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only")
	if err != nil {
		t.Fatal(err)
	}

	second, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Delta rule", Body: "unique_concurrent_delta deploy freeze", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}

	_, wantNext, _, err := writer.AnswerChanges(t.Context(), notes.AnswerCorpusFilter{Labels: []string{"scope:durable"}}, notes.AnswerFeedCursor{})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	waiting := 0
	ready := make(chan struct{})
	barrierEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		if len(texts) == 1 && strings.Contains(texts[0], "unique_concurrent_delta") && texts[0] != "unique_concurrent_delta" {
			mu.Lock()
			waiting++
			if waiting == 2 {
				close(ready)
			}
			mu.Unlock()
			<-ready
		}
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}

	results := make([]answerMatchResult, 2)
	var group errgroup.Group
	for i := range 2 {
		group.Go(func() error {
			res, _, runErr := runMatchAnswersCmdTest(t, barrierEmb, "unique_concurrent_delta",
				"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "5",
			)
			results[i] = res
			return runErr
		})
	}
	if err := group.Wait(); err != nil {
		t.Fatal(err)
	}
	for i, res := range results {
		if len(res.Answers) == 0 || res.Answers[0].ID != string(second.ID) || res.Answers[0].Title != "Delta rule" {
			t.Fatalf("concurrent query %d answers=%+v want top hit %s", i, res.Answers, second.ID)
		}
	}

	databases, err := filepath.Glob(filepath.Join(root, "ccx", "answers-*.sqlite"))
	if err != nil || len(databases) != 1 {
		t.Fatalf("sqlite files=%v err=%v, want 1", databases, err)
	}
	db, err := sql.Open("sqlite", databases[0])
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var gotEpoch string
	var gotSeq uint64
	if err := db.QueryRowContext(t.Context(), `SELECT epoch, seq FROM feed_cursor WHERE id = 1`).Scan(&gotEpoch, &gotSeq); err != nil {
		t.Fatal(err)
	}
	if gotEpoch != wantNext.Epoch || gotSeq != wantNext.Seq {
		t.Fatalf("stored cursor=(%s,%d), want (%s,%d)", gotEpoch, gotSeq, wantNext.Epoch, wantNext.Seq)
	}
	var docCount int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM docs`).Scan(&docCount); err != nil {
		t.Fatal(err)
	}
	if docCount != 2 {
		t.Fatalf("docs count=%d, want 2", docCount)
	}

	var followTexts []string
	followEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		followTexts = append(followTexts, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	_, _, err = runMatchAnswersCmdTest(t, followEmb, "unique_concurrent_delta",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "5",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(followTexts, []string{"unique_concurrent_delta"}) {
		t.Fatalf("post-concurrent caught-up encoded %q, want only query", followTexts)
	}
}

func TestAnswerMatchV09656StoreUpgradesInPlace(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	keep1, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Keep one", Body: "deploy freeze Monday", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}
	keep2, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Keep two", Body: "deploy freeze Tuesday", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}
	edited, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Edited rule", Body: "deploy freeze Wednesday", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	_, _, err = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only")
	if err != nil {
		t.Fatal(err)
	}

	databases, err := filepath.Glob(filepath.Join(root, "ccx", "answers-*.sqlite"))
	if err != nil || len(databases) != 1 {
		t.Fatalf("sqlite files=%v err=%v, want 1", databases, err)
	}
	dbPath := databases[0]
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP TABLE feed_cursor`,
		`CREATE TABLE docs_old (id TEXT PRIMARY KEY, path TEXT NOT NULL, digest TEXT NOT NULL)`,
		`INSERT INTO docs_old (id, path, digest) SELECT substr(id, 1, 7), path, digest FROM docs`,
		`DROP TABLE docs`,
		`ALTER TABLE docs_old RENAME TO docs`,
		`CREATE TABLE corpus_stats_old (id INTEGER PRIMARY KEY CHECK (id = 1), chunk_count INTEGER NOT NULL, total_tokens INTEGER NOT NULL)`,
		`INSERT INTO corpus_stats_old (id, chunk_count, total_tokens) SELECT id, chunk_count, total_tokens FROM corpus_stats`,
		`DROP TABLE corpus_stats`,
		`ALTER TABLE corpus_stats_old RENAME TO corpus_stats`,
		`UPDATE chunks SET doc_id = substr(doc_id, 1, 7)`,
	} {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			_ = db.Close()
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	newBody := "deploy freeze Thursday"
	if _, err := writer.EditAnswer(t.Context(), edited.ID, notes.AnswerEdit{Body: &newBody}); err != nil {
		t.Fatal(err)
	}

	var upgradeTexts []string
	upgradeEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		upgradeTexts = append(upgradeTexts, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	res, _, err := runMatchAnswersCmdTest(t, upgradeEmb, "deploy freeze",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "10",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(upgradeTexts) != 2 {
		t.Fatalf("v0.96.56 upgrade encoded %d texts (%q), want 1 edited doc + 1 query (unchanged docs skipped)", len(upgradeTexts), upgradeTexts)
	}
	byID := map[string]answerMatchAnswer{}
	for _, a := range res.Answers {
		byID[a.ID] = a
	}
	if len(byID) != 3 {
		t.Fatalf("upgraded answers=%+v, want 3", res.Answers)
	}
	if got := byID[string(keep1.ID)]; got.Title != "Keep one" || got.Body != "deploy freeze Monday" {
		t.Fatalf("keep1=%+v", got)
	}
	if got := byID[string(keep2.ID)]; got.Title != "Keep two" || got.Body != "deploy freeze Tuesday" {
		t.Fatalf("keep2=%+v", got)
	}
	if got := byID[string(edited.ID)]; got.Title != "Edited rule" || got.Body != "deploy freeze Thursday" {
		t.Fatalf("edited=%+v", got)
	}

	var followTexts []string
	followEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		followTexts = append(followTexts, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	_, _, err = runMatchAnswersCmdTest(t, followEmb, "deploy freeze",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "10",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(followTexts, []string{"deploy freeze"}) {
		t.Fatalf("post-upgrade caught-up encoded %q, want only query", followTexts)
	}
}

func TestAnswerMatchMovedBindingEmbedsNothing(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	first, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{
		Title: "Deploy freeze",
		Body:  "freeze deploys on Friday",
		Tags:  []string{"scope:durable"},
	})
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	_, _, err = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only")
	if err != nil {
		t.Fatal(err)
	}

	f.Out(t, "git", "config", "ccx.cut-move", "cut-b")

	var buildTexts []string
	buildEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		buildTexts = append(buildTexts, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	_, _, err = runMatchAnswersCmdTest(t, buildEmb, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only")
	if err != nil {
		t.Fatal(err)
	}
	if len(buildTexts) != 0 {
		t.Fatalf("--build-only after git config change encoded %q, want nothing", buildTexts)
	}

	var queryTexts []string
	queryEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		queryTexts = append(queryTexts, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	res, _, err := runMatchAnswersCmdTest(t, queryEmb, "deploy freeze Friday",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "5",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(queryTexts, []string{"deploy freeze Friday"}) {
		t.Fatalf("--no-build after git config change encoded %q, want only query", queryTexts)
	}
	if len(res.Answers) != 1 || res.Answers[0].ID != string(first.ID) {
		t.Fatalf("--no-build after git config change answers=%+v want [%s]", res.Answers, first.ID)
	}
	databases, err := filepath.Glob(filepath.Join(root, "ccx", "answers-*.sqlite"))
	if err != nil || len(databases) != 1 {
		t.Fatalf("sqlite files=%v err=%v, want 1", databases, err)
	}
}

func TestAnswerMatchNoBuildOverDeltaCapServesFilteredWithoutBackfill(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	first, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Deploy freeze 1", Body: "freeze deploys on Friday", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Deploy freeze 2", Body: "freeze deploys on Friday", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}
	third, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Deploy freeze 3", Body: "freeze deploys on Friday", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}

	warmRoot := t.TempDir()
	_, _, err = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--corpus-dir", warmRoot, "--label", "scope:durable", "--build-only")
	if err != nil {
		t.Fatal(err)
	}
	warmFiles, err := filepath.Glob(filepath.Join(warmRoot, "ccx", "answers-*.sqlite"))
	if err != nil || len(warmFiles) != 1 {
		t.Fatalf("warm sqlite files=%v err=%v", warmFiles, err)
	}
	readCursor := func() (string, uint64) {
		db, openErr := sql.Open("sqlite", warmFiles[0])
		if openErr != nil {
			t.Fatal(openErr)
		}
		defer func() { _ = db.Close() }()
		var epoch string
		var seq uint64
		if scanErr := db.QueryRowContext(t.Context(), `SELECT epoch, seq FROM feed_cursor WHERE id = 1`).Scan(&epoch, &seq); scanErr != nil {
			t.Fatal(scanErr)
		}
		return epoch, seq
	}
	beforeEpoch, beforeSeq := readCursor()

	if _, err := writer.RemoveAnswer(t.Context(), first.ID); err != nil {
		t.Fatal(err)
	}
	editedTitle, editedBody := "Deploy freeze 2 edited", "freeze deploys on Saturday"
	if _, err := writer.EditAnswer(t.Context(), second.ID, notes.AnswerEdit{Title: &editedTitle, Body: &editedBody}); err != nil {
		t.Fatal(err)
	}
	var extraID string
	for i := range engine.MaxNoBuildSyncDelta + 1 {
		created, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{
			Title: fmt.Sprintf("Extra rule %d", i),
			Body:  fmt.Sprintf("extra marker%c%c rule", 'a'+i/26, 'a'+i%26),
			Tags:  []string{"scope:durable"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			extraID = string(created.ID)
		}
	}

	coldRoot := t.TempDir()
	coldEncoded := 0
	coldEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		coldEncoded += len(texts)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	res, _, err := runMatchAnswersCmdTest(t, coldEmb, "deploy freeze",
		"--repo", f.Dir, "--corpus-dir", coldRoot, "--label", "scope:durable", "--json-session", "--no-build", "-k", "5",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Answers) != 0 || coldEncoded != 0 {
		t.Fatalf("cold over-cap --no-build answers=%+v encoded=%d, want empty and 0", res.Answers, coldEncoded)
	}
	if _, err := os.Stat(filepath.Join(coldRoot, "ccx")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cold over-cap --no-build created cache dir: %v", err)
	}

	var warmTexts []string
	warmEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		warmTexts = append(warmTexts, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	res, _, err = runMatchAnswersCmdTest(t, warmEmb, "deploy freeze Friday",
		"--repo", f.Dir, "--corpus-dir", warmRoot, "--label", "scope:durable", "--json-session", "--no-build", "-k", "10",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(warmTexts, []string{"deploy freeze Friday"}) {
		t.Fatalf("warm over-cap --no-build encoded %q, want only query", warmTexts)
	}
	afterEpoch, afterSeq := readCursor()
	if afterEpoch != beforeEpoch || afterSeq != beforeSeq {
		t.Fatalf("warm over-cap --no-build advanced cursor (%s,%d) -> (%s,%d)", beforeEpoch, beforeSeq, afterEpoch, afterSeq)
	}
	gotIDs := make([]string, len(res.Answers))
	for i, a := range res.Answers {
		gotIDs[i] = a.ID
	}
	slices.Sort(gotIDs)
	wantIDs := []string{string(third.ID)}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("warm over-cap --no-build ids=%v want=%v", gotIDs, wantIDs)
	}

	_, _, err = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--corpus-dir", warmRoot, "--label", "scope:durable", "--build-only")
	if err != nil {
		t.Fatal(err)
	}
	var afterTexts []string
	afterEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		afterTexts = append(afterTexts, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	res, _, err = runMatchAnswersCmdTest(t, afterEmb, "markeraa",
		"--repo", f.Dir, "--corpus-dir", warmRoot, "--label", "scope:durable", "--json-session", "--no-build", "-k", "5",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(afterTexts, []string{"markeraa"}) {
		t.Fatalf("after backfill --no-build encoded %q, want only query", afterTexts)
	}
	foundExtra := false
	for _, a := range res.Answers {
		if a.ID == extraID {
			foundExtra = true
			break
		}
	}
	if !foundExtra {
		t.Fatalf("after backfill answers=%+v missing %s", res.Answers, extraID)
	}
}

func TestAnswerMatchConcurrentBuildOnly(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	wantIDs := make([]string, 0, 5)
	for i := range 5 {
		answer, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{
			Title: fmt.Sprintf("Policy %d", i),
			Body:  fmt.Sprintf("durable rule %d for deploy freeze", i),
			Tags:  []string{"scope:durable"},
		})
		if err != nil {
			t.Fatal(err)
		}
		wantIDs = append(wantIDs, string(answer.ID))
	}

	root := t.TempDir()
	var encoded atomic.Int64
	emb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		encoded.Add(int64(len(texts)))
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	var group errgroup.Group
	for range 2 {
		group.Go(func() error {
			_, stdout, err := runMatchAnswersCmdTest(t, emb, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only")
			if err != nil {
				return err
			}
			if stdout != "" {
				return fmt.Errorf("build-only stdout=%q want empty", stdout)
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		t.Fatal(err)
	}
	if encoded.Load() < 5 {
		t.Fatalf("concurrent --build-only encoded %d chunks, want >= 5", encoded.Load())
	}

	var queryTexts []string
	queryEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		queryTexts = append(queryTexts, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	res, _, err := runMatchAnswersCmdTest(t, queryEmb, "deploy freeze",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "10",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(queryTexts, []string{"deploy freeze"}) {
		t.Fatalf("post-concurrent --no-build encoded %q, want only query", queryTexts)
	}
	gotIDs := make([]string, len(res.Answers))
	for i, a := range res.Answers {
		gotIDs[i] = a.ID
	}
	slices.Sort(gotIDs)
	slices.Sort(wantIDs)
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("concurrent build answers=%v want=%v", gotIDs, wantIDs)
	}
}

func TestAnswerMatchConcurrentInsertDoesNotBreakHydration(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	first, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{
		Title: "Keep rule",
		Body:  "alpha beta",
		Tags:  []string{"scope:durable"},
	})
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	_, _, err = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only")
	if err != nil {
		t.Fatal(err)
	}

	second, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{
		Title: "Second rule",
		Body:  "alpha gamma",
		Tags:  []string{"scope:durable"},
	})
	if err != nil {
		t.Fatal(err)
	}

	var concurrentID string
	var hookErr error
	inserted := false
	emb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		if !inserted {
			inserted = true
			created, _, createErr := writer.CreateAnswer(t.Context(), notes.AnswerSpec{
				Title: "Concurrent rule",
				Body:  "alpha alpha alpha alpha",
				Tags:  []string{"scope:durable"},
			})
			if createErr != nil {
				hookErr = createErr
			} else {
				concurrentID = string(created.ID)
				_, _, hookErr = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only")
			}
		}
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}

	res, _, err := runMatchAnswersCmdTest(t, emb, "alpha",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "-k", "5",
	)
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !inserted || concurrentID == "" {
		t.Fatal("concurrent insert hook did not run")
	}
	gotIDs := make([]string, len(res.Answers))
	for i, a := range res.Answers {
		gotIDs[i] = a.ID
		if a.Title == "" || a.Body == "" {
			t.Fatalf("missing hydrated metadata: %+v", a)
		}
	}
	slices.Sort(gotIDs)
	wantIDs := []string{string(first.ID), string(second.ID), concurrentID}
	slices.Sort(wantIDs)
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("concurrent insert ids=%v want=%v", gotIDs, wantIDs)
	}
}

func TestAnswerMatchNoBuildSyncsEmptyAndBlankSessions(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	createdIDs := make([]model.EntityID, 0, engine.MaxNoBuildSyncDelta)
	for i := range engine.MaxNoBuildSyncDelta {
		created, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{
			Title: fmt.Sprintf("Rule %d", i),
			Body:  fmt.Sprintf("deploy freeze policy %d", i),
			Tags:  []string{"scope:durable"},
		})
		if err != nil {
			t.Fatal(err)
		}
		createdIDs = append(createdIDs, created.ID)
	}

	root := t.TempDir()
	_, _, err := runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only")
	if err != nil {
		t.Fatal(err)
	}

	for _, id := range createdIDs {
		if _, err := writer.RemoveAnswer(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}

	failEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		t.Fatalf("Encode unexpectedly called with %q", texts)
		return nil
	}}
	res, _, err := runMatchAnswersCmdTest(t, failEmb, "deploy freeze",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "5",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Answers) != 0 {
		t.Fatalf("empty session answers=%+v want empty", res.Answers)
	}

	added, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{
		Title: "Fresh rule",
		Body:  "deploy freeze Saturday",
		Tags:  []string{"scope:durable"},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, _, err = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "deploy freeze Saturday",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "5",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Answers) != 1 || res.Answers[0].ID != string(added.ID) {
		t.Fatalf("post-empty add answers=%+v want [%s]", res.Answers, added.ID)
	}

	if _, err := writer.RemoveAnswer(t.Context(), added.ID); err != nil {
		t.Fatal(err)
	}
	res, _, err = runMatchAnswersCmdTest(t, failEmb, "   ",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "5",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Answers) != 0 {
		t.Fatalf("blank query answers=%+v want empty", res.Answers)
	}

	second, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{
		Title: "Blank synced rule",
		Body:  "deploy freeze Sunday",
		Tags:  []string{"scope:durable"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var blankTexts []string
	blankEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		blankTexts = append(blankTexts, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	res, _, err = runMatchAnswersCmdTest(t, blankEmb, "   ",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "5",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Answers) != 0 || len(blankTexts) != 1 {
		t.Fatalf("blank sync answers=%+v encoded=%q, want empty answers and 1 doc", res.Answers, blankTexts)
	}

	var followTexts []string
	followEmb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		followTexts = append(followTexts, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	res, _, err = runMatchAnswersCmdTest(t, followEmb, "deploy freeze Sunday",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "5",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(followTexts, []string{"deploy freeze Sunday"}) || len(res.Answers) != 1 || res.Answers[0].ID != string(second.ID) {
		t.Fatalf("post-blank query encoded=%q answers=%+v, want only query and [%s]", followTexts, res.Answers, second.ID)
	}
}

func TestAnswerMatchColdPrimedBuildCannotRewindCursor(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	if _, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "First", Body: "alpha first", Tags: []string{"scope:durable"}}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	filter := notes.AnswerCorpusFilter{Labels: []string{"scope:durable"}, CacheDir: root}
	feed := index.OnlineAnswerFeed{Filter: answerCorpusFilterKey(filter), Source: notesAnswerFeed{client: writer, filter: filter}}
	primed, skip, err := primeColdAnswerFeed(t.Context(), feed, root, -1)
	if err != nil || skip {
		t.Fatalf("prime skip=%v err=%v", skip, err)
	}
	second, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Second", Body: "alpha second", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.SyncOwnedAnswers(t.Context(), testAnswerEmbedder{}, feed, root); err != nil {
		t.Fatal(err)
	}
	_, want, _, err := feed.Source.AnswerChanges(t.Context(), index.AnswerFeedCursor{})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.SyncOwnedAnswers(t.Context(), testAnswerEmbedder{}, primed, root); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(root, "ccx", "answers-*.sqlite"))
	if err != nil || len(files) != 1 {
		t.Fatalf("files=%v err=%v", files, err)
	}
	db, err := sql.Open("sqlite", files[0])
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var epoch string
	var seq uint64
	if err := db.QueryRowContext(t.Context(), `SELECT epoch, seq FROM feed_cursor WHERE id = 1`).Scan(&epoch, &seq); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM docs WHERE id = ?`, second.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if epoch != want.Epoch || seq != want.Seq || count != 1 {
		t.Fatalf("primed build rewound: cursor=(%s,%d) want=(%s,%d), second row count=%d want=1", epoch, seq, want.Epoch, want.Seq, count)
	}
}

func TestAnswerMatchConcurrentV09656Upgrade(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	keep1, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Keep one", Body: "deploy freeze Monday", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}
	keep2, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Keep two", Body: "deploy freeze Tuesday", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	_, _, err = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only")
	if err != nil {
		t.Fatal(err)
	}
	databases, err := filepath.Glob(filepath.Join(root, "ccx", "answers-*.sqlite"))
	if err != nil || len(databases) != 1 {
		t.Fatalf("sqlite files=%v err=%v, want 1", databases, err)
	}
	db, err := sql.Open("sqlite", databases[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP TABLE feed_cursor`,
		`CREATE TABLE docs_old (id TEXT PRIMARY KEY, path TEXT NOT NULL, digest TEXT NOT NULL)`,
		`INSERT INTO docs_old (id, path, digest) SELECT substr(id, 1, 7), path, digest FROM docs`,
		`DROP TABLE docs`,
		`ALTER TABLE docs_old RENAME TO docs`,
		`CREATE TABLE corpus_stats_old (id INTEGER PRIMARY KEY CHECK (id = 1), chunk_count INTEGER NOT NULL, total_tokens INTEGER NOT NULL)`,
		`INSERT INTO corpus_stats_old (id, chunk_count, total_tokens) SELECT id, chunk_count, total_tokens FROM corpus_stats`,
		`DROP TABLE corpus_stats`,
		`ALTER TABLE corpus_stats_old RENAME TO corpus_stats`,
		`UPDATE chunks SET doc_id = substr(doc_id, 1, 7)`,
	} {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			_ = db.Close()
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var encodedTexts []string
	emb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		mu.Lock()
		encodedTexts = append(encodedTexts, texts...)
		mu.Unlock()
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}

	filter := notes.AnswerCorpusFilter{Labels: []string{"scope:durable"}, CacheDir: root}
	clients := make([]*notes.Client, 2)
	for i := range clients {
		c, openErr := notes.Open(f.Dir)
		if openErr != nil {
			t.Fatal(openErr)
		}
		t.Cleanup(func() { _ = c.Close() })
		clients[i] = c
	}

	start := make(chan struct{})
	results := make([][]index.OnlineAnswer, 2)
	var group errgroup.Group
	for i := range 2 {
		group.Go(func() error {
			cache := index.NewOnlineAnswerCache()
			defer func() { _ = cache.Close() }()
			<-start
			feed := index.OnlineAnswerFeed{
				Filter: answerCorpusFilterKey(filter),
				Source: notesAnswerFeed{client: clients[i], filter: filter},
			}
			got, runErr := engine.MatchAnswersNoBuildCached(t.Context(), cache, emb, feed, root, "deploy freeze", nil, 10)
			results[i] = got
			return runErr
		})
	}
	close(start)
	if err := group.Wait(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(encodedTexts, []string{"deploy freeze", "deploy freeze"}) {
		t.Fatalf("concurrent v0.96.56 upgrade encoded %q, want only the two queries", encodedTexts)
	}
	for i, answers := range results {
		byID := map[string]index.OnlineAnswer{}
		for _, a := range answers {
			byID[a.ID] = a
		}
		if got := byID[string(keep1.ID)]; got.Title != "Keep one" || got.Body != "deploy freeze Monday" {
			t.Fatalf("worker %d keep1=%+v", i, got)
		}
		if got := byID[string(keep2.ID)]; got.Title != "Keep two" || got.Body != "deploy freeze Tuesday" {
			t.Fatalf("worker %d keep2=%+v", i, got)
		}
	}
}

func TestAnswerMatchEditNeverReturnsStaleTitleOrBody(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	answer, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Old heading", Body: "deploy freeze Monday", Tags: []string{"scope:durable"}})
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	_, _, err = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only")
	if err != nil {
		t.Fatal(err)
	}

	newTitle, newBody := "Updated heading", "deploy freeze Friday"
	if _, err := writer.EditAnswer(t.Context(), answer.ID, notes.AnswerEdit{Title: &newTitle, Body: &newBody}); err != nil {
		t.Fatal(err)
	}
	res, _, err := runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "deploy freeze",
		"--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build", "-k", "5",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Answers) != 1 || res.Answers[0].ID != string(answer.ID) || res.Answers[0].Title != newTitle || res.Answers[0].Body != newBody {
		t.Fatalf("post-edit --no-build answers=%+v, want updated title/body", res.Answers)
	}
}

func TestAnswerMatchPropagatesNotesAndSQLiteErrors(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	if _, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "Rule", Body: "deploy freeze", Tags: []string{"scope:durable"}}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	_, _, err := runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only")
	if err != nil {
		t.Fatal(err)
	}

	databases, err := filepath.Glob(filepath.Join(root, "ccx", "answers-*.sqlite"))
	if err != nil || len(databases) != 1 {
		t.Fatalf("sqlite files=%v err=%v", databases, err)
	}
	if err := os.WriteFile(databases[0], []byte("corrupt sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "deploy freeze", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--json-session", "--no-build"); err == nil {
		t.Fatal("--json-session swallowed corrupt sqlite error")
	}
	if _, _, err := runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only"); err == nil {
		t.Fatal("--build-only swallowed corrupt sqlite error")
	}
	if _, _, err := runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", t.TempDir(), "--corpus-dir", t.TempDir(), "--label", "scope:durable", "--build-only"); err == nil {
		t.Fatal("--build-only swallowed notes.Open error")
	}
}
