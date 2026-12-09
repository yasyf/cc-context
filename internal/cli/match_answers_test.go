package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/yasyf/cc-notes/notes"

	"github.com/yasyf/cc-context/internal/semsearch/engine"
	"github.com/yasyf/cc-context/internal/semsearch/index"
	"github.com/yasyf/cc-context/internal/vcstest"
)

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
		{name: "no candidates", input: `{"type":"query","query":"alpha","exclude":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			called := false
			search := func(context.Context, index.OwnedAnswerCorpus, string, string, []string, int) ([]string, error) {
				called = true
				return nil, nil
			}
			err := answerMatchSession(t.Context(), strings.NewReader(tc.input), &output, &notes.AnswerCorpusCut{}, t.TempDir(), 5, search)
			if (err != nil) != tc.invalid {
				t.Fatalf("error=%v invalid=%v", err, tc.invalid)
			}
			if called {
				t.Fatal("search called before a candidate query")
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
		if err := answerMatchSession(t.Context(), bytes.NewReader(input), &output, cut, t.TempDir(), 9, search); !errors.Is(err, sentinel) {
			t.Fatalf("search error=%v", err)
		}
		if !called {
			t.Fatal("search skipped")
		}
	}
}

func TestAnswerMatchSourceFailureBeforeReady(t *testing.T) {
	var output bytes.Buffer
	err := runAnswerMatch(t.Context(), strings.NewReader(""), &output, t.TempDir(), notes.AnswerCorpusFilter{Program: "p", CacheDir: t.TempDir()}, 5)
	if err == nil || output.Len() != 0 {
		t.Fatalf("source failure=%v output=%q", err, output.String())
	}
}

func TestAnswerMatchHeldCutOldWriter(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer, err := notes.Open(f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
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
	if err := answerMatchSession(t.Context(), strings.NewReader(`{"type":"query","query":"old","exclude":[]}`), &output, cut, filter.CacheDir, 5, search); err != nil {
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
			want := runAnswerMatch(t.Context(), strings.NewReader(""), &direct, repo, filter, k)
			cmd := newMatchAnswersCmd()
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
	search := func(ctx context.Context, corpus index.OwnedAnswerCorpus, root, q string, excluded []string, k int) ([]string, error) {
		return engine.MatchAnswers(ctx, emb, corpus, root, q, excluded, k)
	}
	build := func(ctx context.Context, corpus index.OwnedAnswerCorpus, root string) error {
		return engine.BuildOwnedAnswers(ctx, emb, corpus, root)
	}
	cmd := newMatchAnswersCmdWith(search, build)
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
	writer, err := notes.Open(f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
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
	writer, err := notes.Open(f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			cmd := newMatchAnswersCmd()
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
	writer, err := notes.Open(f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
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
