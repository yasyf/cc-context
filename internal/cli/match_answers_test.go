package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yasyf/cc-notes/model"
	"github.com/yasyf/cc-notes/notes"
	"golang.org/x/sync/errgroup"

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

func hydrateFromCut(cut *notes.AnswerCorpusCut) answerHydrator {
	return func(ctx context.Context, ids []string) ([]answerMatchAnswer, error) {
		answers, err := cut.Pick(ctx, ids)
		if err != nil {
			return nil, err
		}
		out := make([]answerMatchAnswer, 0, len(answers))
		for _, answer := range answers {
			out = append(out, answerMatchAnswer{ID: string(answer.ID), Title: answer.Title, Body: answer.Body})
		}
		return out, nil
	}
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
			search := func(context.Context, index.OwnedAnswerCorpus, string, string, []string, int) ([]string, error) {
				called = true
				return nil, nil
			}
			err := answerMatchSession(t.Context(), strings.NewReader(tc.input), &output, index.OwnedAnswerCorpus{}, t.TempDir(), 5, search, nil)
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
		cut := &notes.AnswerCorpusCut{Binding: "binding", Generation: "generation", Records: []notes.AnswerCorpusRecord{{ShortID: "bbbbbbb", Path: "bbbbbbb.md", TextDigest: "digest"}}}
		var output bytes.Buffer
		sentinel := errors.New("rank boundary")
		called := false
		search := func(_ context.Context, corpus index.OwnedAnswerCorpus, _, got string, excludes []string, k int) ([]string, error) {
			called = true
			if got != query || fmt.Sprint(excludes) != fmt.Sprint(excluded) || k != 9 || len(corpus.Documents) != 1 {
				t.Fatalf("policy input changed: %q %v %d", got, excludes, k)
			}
			return nil, sentinel
		}
		root := t.TempDir()
		corpus := ownedAnswerCorpusFromCut(cut, notes.AnswerCorpusFilter{CacheDir: root})
		if err := answerMatchSession(t.Context(), bytes.NewReader(input), &output, corpus, root, 9, search, nil); !errors.Is(err, sentinel) {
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

func TestAnswerMatchHeldCutOldWriter(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	answer, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{Title: "old title", Body: "old body", Tags: []string{"scope:durable", "program:p"}})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := notes.Open(f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	filter := notes.AnswerCorpusFilter{Program: "p", CacheDir: t.TempDir()}
	cut, err := reader.OpenAnswerCorpus(t.Context(), filter)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cut.Close() }()
	if len(cut.Records) != 1 {
		t.Fatalf("records=%v", cut.Records)
	}
	id := cut.Records[0].ShortID
	var output bytes.Buffer
	search := func(ctx context.Context, corpus index.OwnedAnswerCorpus, _, _ string, _ []string, _ int) ([]string, error) {
		text, err := corpus.Source.Text(ctx, id)
		if err != nil {
			return nil, err
		}
		if text != "# old title\n\nold body\n" {
			return nil, fmt.Errorf("old text=%q", text)
		}
		title, body := "new title", "new body"
		if _, err := writer.EditAnswer(ctx, answer.ID, notes.AnswerEdit{Title: &title, Body: &body}); err != nil {
			return nil, err
		}
		return []string{id}, nil
	}
	if err := answerMatchSession(t.Context(), strings.NewReader(`{"type":"query","query":"old","exclude":[]}`), &output, ownedAnswerCorpusFromCut(cut, filter), filter.CacheDir, 5, search, hydrateFromCut(cut)); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(&output)
	var ready map[string]any
	var result answerMatchResult
	if err := decoder.Decode(&ready); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&result); err != nil {
		t.Fatal(err)
	}
	if len(result.Answers) != 1 || result.Answers[0].ID != string(answer.ID) || result.Answers[0].Title != "old title" || result.Answers[0].Body != "old body" {
		t.Fatalf("mixed cut: %+v", result)
	}
	next, err := reader.OpenAnswerCorpus(t.Context(), filter)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	if next.Generation == cut.Generation {
		t.Fatal("old writer edit did not advance generation")
	}
	picked, err := next.Pick(t.Context(), []string{id})
	if err != nil {
		t.Fatal(err)
	}
	if len(picked) != 1 || picked[0].Title != "new title" || picked[0].Body != "new body" {
		t.Fatalf("next cut stale: %+v", picked)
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
	runSession := func(ctx context.Context, input io.Reader, output io.Writer, repo string, filter notes.AnswerCorpusFilter, k int, noBuild bool) error {
		return runAnswerSessionOnTestServer(ctx, t, emb, input, output, repo, filter, k, noBuild)
	}
	build := func(ctx context.Context, corpus index.OwnedAnswerCorpus, root string) error {
		return engine.SyncOwnedAnswers(ctx, emb, corpus, root)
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
	if len(res.Answers) != 1 || res.Answers[0].ID != string(answer.ID) {
		t.Fatalf("warm session answers=%+v want [%s]", res.Answers, answer.ID)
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
	if len(res.Answers) == 0 || res.Answers[0].ID != string(second.ID) {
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
	openBinding := func() string {
		t.Helper()
		reader, err := notes.Open(f.Dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = reader.Close() }()
		cut, err := reader.OpenAnswerCorpus(t.Context(), notes.AnswerCorpusFilter{Labels: []string{"scope:durable"}, CacheDir: root})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cut.Close() }()
		return cut.Binding
	}

	bindingA := openBinding()
	_, _, err = runMatchAnswersCmdTest(t, testAnswerEmbedder{}, "", "--repo", f.Dir, "--corpus-dir", root, "--label", "scope:durable", "--build-only")
	if err != nil {
		t.Fatal(err)
	}

	f.Out(t, "git", "config", "ccx.cut-move", "cut-b")
	bindingB := openBinding()
	if bindingB == bindingA {
		t.Fatalf("git config did not move binding: A=%s B=%s", bindingA, bindingB)
	}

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
		t.Fatalf("--build-only after binding move encoded %q, want nothing", buildTexts)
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
		t.Fatalf("--no-build after binding move encoded %q, want only query", queryTexts)
	}
	if len(res.Answers) != 1 || res.Answers[0].ID != string(first.ID) {
		t.Fatalf("--no-build after binding move answers=%+v want [%s]", res.Answers, first.ID)
	}
	databases, err := filepath.Glob(filepath.Join(root, "ccx", "answers-*.sqlite"))
	if err != nil || len(databases) != 1 {
		t.Fatalf("sqlite files after binding move=%v err=%v, want 1", databases, err)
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

	if _, err := writer.RemoveAnswer(t.Context(), first.ID); err != nil {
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
	gotIDs := make([]string, len(res.Answers))
	for i, a := range res.Answers {
		gotIDs[i] = a.ID
	}
	slices.Sort(gotIDs)
	wantIDs := []string{string(second.ID), string(third.ID)}
	slices.Sort(wantIDs)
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

func TestAnswerMatchConcurrentInsertDoesNotBreakPick(t *testing.T) {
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
	}
	slices.Sort(gotIDs)
	wantIDs := []string{string(first.ID), string(second.ID)}
	slices.Sort(wantIDs)
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("concurrent insert ids=%v want=%v (concurrent=%s)", gotIDs, wantIDs, concurrentID)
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
