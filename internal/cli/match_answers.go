package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/yasyf/cc-notes/notes"

	"github.com/yasyf/cc-context/internal/semsearch/embed"
	"github.com/yasyf/cc-context/internal/semsearch/engine"
	"github.com/yasyf/cc-context/internal/semsearch/index"
)

type answerMatchQuery struct {
	Type    string   `json:"type"`
	Query   *string  `json:"query"`
	Exclude []string `json:"exclude"`
}

type answerMatchAnswer struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Body  string `json:"body"`
}

type answerMatchResult struct {
	Type    string              `json:"type"`
	Answers []answerMatchAnswer `json:"answers"`
}

type (
	answerMatchSearcher func(context.Context, index.OwnedAnswerCorpus, string, string, []string, int) ([]string, error)
	answerMatchBuilder  func(context.Context, index.OwnedAnswerCorpus, string) error
)

func newMatchAnswersCmd() *cobra.Command {
	return newMatchAnswersCmdWith(rankAnswerMatch, rankAnswerMatchNoBuild, buildAnswerMatch)
}

func newMatchAnswersCmdWith(search, searchNoBuild answerMatchSearcher, build answerMatchBuilder) *cobra.Command {
	var repo, program, branch, directory string
	var labels []string
	var k int
	var session, buildOnly, noBuild bool
	cmd := &cobra.Command{
		Use:   "match-answers",
		Short: "Rank canonical answers from one held source cut",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if buildOnly && session {
				return fmt.Errorf("match-answers: --build-only cannot combine with --json-session")
			}
			if buildOnly && noBuild {
				return fmt.Errorf("match-answers: --no-build cannot combine with --build-only")
			}
			if !session && !buildOnly {
				return fmt.Errorf("match-answers requires --json-session or --build-only")
			}
			filter := notes.AnswerCorpusFilter{Program: program, Branch: branch, Labels: labels, CacheDir: directory}
			if buildOnly {
				return runAnswerBuildWith(cmd.Context(), repo, filter, build)
			}
			rank := search
			if noBuild {
				rank = searchNoBuild
			}
			return runAnswerMatchWith(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), repo, filter, k, rank)
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "source repository")
	cmd.Flags().StringVar(&program, "program", "", "program label")
	cmd.Flags().StringVar(&branch, "branch", "", "additional branch anchor")
	cmd.Flags().StringArrayVar(&labels, "label", nil, "required answer label (repeatable)")
	cmd.Flags().StringVar(&directory, "corpus-dir", "", "native-owned corpus cache root")
	cmd.Flags().IntVarP(&k, "k", "k", 5, "maximum ranked chunks before deduplication")
	cmd.Flags().BoolVar(&session, "json-session", false, "exchange one ready/query/result JSON session")
	cmd.Flags().BoolVar(&buildOnly, "build-only", false, "sync the answer index without starting a query session")
	cmd.Flags().BoolVar(&noBuild, "no-build", false, "sync inline up to 32 changed answers, otherwise rank stored rows without backfilling")
	for _, name := range []string{"repo", "corpus-dir"} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}

func validateAnswerCorpusFilter(filter notes.AnswerCorpusFilter) error {
	if len(filter.Labels) > 0 && (filter.Program != "" || filter.Branch != "") {
		return fmt.Errorf("match-answers: --label cannot combine with --program or --branch")
	}
	return nil
}

func answerCorpusFilterKey(filter notes.AnswerCorpusFilter) string {
	labels := slices.Clone(filter.Labels)
	slices.Sort(labels)
	labels = slices.Compact(labels)
	data, err := json.Marshal(struct {
		Program string   `json:"program,omitempty"`
		Branch  string   `json:"branch,omitempty"`
		Labels  []string `json:"labels,omitempty"`
	}{Program: filter.Program, Branch: filter.Branch, Labels: labels})
	if err != nil {
		panic(err)
	}
	return string(data)
}

func ownedAnswerCorpusFromCut(cut *notes.AnswerCorpusCut, filter notes.AnswerCorpusFilter) index.OwnedAnswerCorpus {
	docs := make([]index.OwnedAnswerDocument, len(cut.Records))
	for i, record := range cut.Records {
		docs[i] = index.OwnedAnswerDocument{ID: record.ShortID, Path: record.Path, TextDigest: record.TextDigest}
	}
	return index.OwnedAnswerCorpus{Binding: cut.Binding, Filter: answerCorpusFilterKey(filter), Generation: cut.Generation, Documents: docs, Source: cut}
}

func runAnswerMatch(ctx context.Context, input io.Reader, output io.Writer, repo string, filter notes.AnswerCorpusFilter, k int) error {
	return runAnswerMatchWith(ctx, input, output, repo, filter, k, rankAnswerMatch)
}

func runAnswerMatchWith(ctx context.Context, input io.Reader, output io.Writer, repo string, filter notes.AnswerCorpusFilter, k int, search answerMatchSearcher) (err error) {
	if err = validateAnswerCorpusFilter(filter); err != nil {
		return err
	}
	client, err := notes.Open(repo)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	cut, err := client.OpenAnswerCorpus(ctx, filter)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, cut.Close()) }()
	return answerMatchSession(ctx, input, output, cut, filter, k, search)
}

func runAnswerBuildWith(ctx context.Context, repo string, filter notes.AnswerCorpusFilter, build answerMatchBuilder) (err error) {
	if err = validateAnswerCorpusFilter(filter); err != nil {
		return err
	}
	client, err := notes.Open(repo)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	cut, err := client.OpenAnswerCorpus(ctx, filter)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, cut.Close()) }()
	corpus := ownedAnswerCorpusFromCut(cut, filter)
	return build(ctx, corpus, filter.CacheDir)
}

func answerMatchSession(ctx context.Context, input io.Reader, output io.Writer, cut *notes.AnswerCorpusCut, filter notes.AnswerCorpusFilter, k int, search answerMatchSearcher) error {
	encoder := json.NewEncoder(output)
	if err := encoder.Encode(struct {
		Type     string `json:"type"`
		Protocol int    `json:"protocol"`
	}{Type: "ready", Protocol: 1}); err != nil {
		return err
	}
	data, err := bufio.NewReader(input).ReadBytes('\n')
	if errors.Is(err, io.EOF) && len(data) == 0 {
		return nil
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if !utf8.Valid(data) {
		return fmt.Errorf("match-answers query frame is not UTF-8")
	}
	var request answerMatchQuery
	if err := json.Unmarshal(data, &request); err != nil {
		return fmt.Errorf("decode match-answers query: %w", err)
	}
	if request.Type != "query" || request.Query == nil {
		return fmt.Errorf("match-answers requires a query frame")
	}
	excluded := map[string]bool{}
	for _, id := range request.Exclude {
		excluded[id] = true
	}
	corpus := ownedAnswerCorpusFromCut(cut, filter)
	candidate := false
	for _, record := range cut.Records {
		if !excluded[record.ShortID] {
			candidate = true
			break
		}
	}
	result := answerMatchResult{Type: "result", Answers: []answerMatchAnswer{}}
	if !candidate || strings.TrimSpace(*request.Query) == "" {
		return encoder.Encode(result)
	}
	ids, err := search(ctx, corpus, filter.CacheDir, *request.Query, request.Exclude, k)
	if err != nil {
		return err
	}
	answers, err := cut.Pick(ctx, ids)
	if err != nil {
		return err
	}
	for _, answer := range answers {
		result.Answers = append(result.Answers, answerMatchAnswer{ID: string(answer.ID), Title: answer.Title, Body: answer.Body})
	}
	return encoder.Encode(result)
}

func buildAnswerMatch(ctx context.Context, corpus index.OwnedAnswerCorpus, root string) (err error) {
	if len(corpus.Documents) == 0 {
		has, err := index.HasOnlineAnswers(root)
		if err != nil || !has {
			return err
		}
	}
	emb, err := embed.New(ctx, embed.CodePin)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, emb.Close(ctx)) }()
	return engine.SyncOwnedAnswers(ctx, emb, corpus, root)
}

func rankAnswerMatch(ctx context.Context, corpus index.OwnedAnswerCorpus, root, query string, excluded []string, k int) (ids []string, err error) {
	emb, err := embed.New(ctx, embed.CodePin)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, emb.Close(ctx)) }()
	return engine.MatchAnswers(ctx, emb, corpus, root, query, excluded, k)
}

func rankAnswerMatchNoBuild(ctx context.Context, corpus index.OwnedAnswerCorpus, root, query string, excluded []string, k int) (ids []string, err error) {
	if len(corpus.Documents) > engine.MaxNoBuildSyncDelta {
		has, err := index.HasOnlineAnswers(root)
		if err != nil || !has {
			return nil, err
		}
	}
	emb, err := embed.New(ctx, embed.CodePin)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, emb.Close(ctx)) }()
	return engine.MatchAnswersNoBuild(ctx, emb, corpus, root, query, excluded, k)
}
