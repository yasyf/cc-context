package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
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
	answerMatchSearcher func(context.Context, index.OnlineAnswerFeed, string, string, []string, int) ([]index.OnlineAnswer, error)
	answerMatchBuilder  func(context.Context, index.OnlineAnswerFeed, string) error
	answerSessionRunner func(context.Context, io.Reader, io.Writer, string, notes.AnswerCorpusFilter, int, bool) error
)

type notesAnswerFeed struct {
	client *notes.Client
	filter notes.AnswerCorpusFilter
}

func (f notesAnswerFeed) AnswerChanges(ctx context.Context, since index.AnswerFeedCursor) ([]index.AnswerChange, index.AnswerFeedCursor, bool, error) {
	raw, next, reset, err := f.client.AnswerChanges(ctx, f.filter, notes.AnswerFeedCursor{Epoch: since.Epoch, Seq: since.Seq})
	if err != nil {
		return nil, index.AnswerFeedCursor{}, false, err
	}
	changes := make([]index.AnswerChange, len(raw))
	for i, c := range raw {
		changes[i] = index.AnswerChange{
			ID:         c.ID,
			Member:     c.Member,
			TextDigest: c.TextDigest,
			Title:      c.Title,
			Body:       c.Body,
			Text:       c.Text,
		}
	}
	return changes, index.AnswerFeedCursor{Epoch: next.Epoch, Seq: next.Seq}, reset, nil
}

type primedAnswerFeed struct {
	used    bool
	changes []index.AnswerChange
	next    index.AnswerFeedCursor
	reset   bool
	source  index.AnswerFeedSource
}

func (f *primedAnswerFeed) AnswerChanges(ctx context.Context, since index.AnswerFeedCursor) ([]index.AnswerChange, index.AnswerFeedCursor, bool, error) {
	if !f.used && since == (index.AnswerFeedCursor{}) {
		f.used = true
		return f.changes, f.next, f.reset, nil
	}
	return f.source.AnswerChanges(ctx, since)
}

func newMatchAnswersCmd() *cobra.Command {
	return newMatchAnswersCmdWith(runAnswerMatchViaServer, buildAnswerMatch)
}

func newMatchAnswersCmdWith(runSession answerSessionRunner, build answerMatchBuilder) *cobra.Command {
	var repo, program, branch, directory string
	var labels []string
	var k int
	var session, buildOnly, noBuild bool
	cmd := &cobra.Command{
		Use:   "match-answers",
		Short: "Rank canonical answers from the online answer index",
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
			absRepo, err := filepath.Abs(repo)
			if err != nil {
				return err
			}
			absDir, err := filepath.Abs(directory)
			if err != nil {
				return err
			}
			filter := notes.AnswerCorpusFilter{Program: program, Branch: branch, Labels: labels, CacheDir: absDir}
			if err := validateAnswerCorpusFilter(filter); err != nil {
				return err
			}
			if buildOnly {
				return runAnswerBuildWith(cmd.Context(), absRepo, filter, build)
			}
			return runSession(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), absRepo, filter, k, noBuild)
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
	cmd.AddCommand(newMatchAnswersServeCmd())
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

func openAnswerSource(ctx context.Context, repo string, filter notes.AnswerCorpusFilter) (index.OnlineAnswerFeed, func() error, error) {
	if err := ctx.Err(); err != nil {
		return index.OnlineAnswerFeed{}, nil, err
	}
	client, err := notes.Open(repo)
	if err != nil {
		return index.OnlineAnswerFeed{}, nil, err
	}
	feed := index.OnlineAnswerFeed{Filter: answerCorpusFilterKey(filter), Source: notesAnswerFeed{client: client, filter: filter}}
	return feed, client.Close, nil
}

func runAnswerMatchWith(ctx context.Context, input io.Reader, output io.Writer, repo string, filter notes.AnswerCorpusFilter, k int, search answerMatchSearcher) (err error) {
	if err = validateAnswerCorpusFilter(filter); err != nil {
		return err
	}
	feed, closeSource, err := openAnswerSource(ctx, repo, filter)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeSource()) }()
	return answerMatchSession(ctx, input, output, feed, filter.CacheDir, k, search)
}

func runAnswerBuildWith(ctx context.Context, repo string, filter notes.AnswerCorpusFilter, build answerMatchBuilder) (err error) {
	if err = validateAnswerCorpusFilter(filter); err != nil {
		return err
	}
	feed, closeSource, err := openAnswerSource(ctx, repo, filter)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeSource()) }()
	return build(ctx, feed, filter.CacheDir)
}

func answerMatchSession(ctx context.Context, input io.Reader, output io.Writer, feed index.OnlineAnswerFeed, root string, k int, search answerMatchSearcher) error {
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
	answers, err := search(ctx, feed, root, *request.Query, request.Exclude, k)
	if err != nil {
		return err
	}
	result := answerMatchResult{Type: "result", Answers: make([]answerMatchAnswer, len(answers))}
	for i, answer := range answers {
		result.Answers[i] = answerMatchAnswer{ID: answer.ID, Title: answer.Title, Body: answer.Body}
	}
	return encoder.Encode(result)
}

func primeColdAnswerFeed(ctx context.Context, feed index.OnlineAnswerFeed, root string, maxInlineDelta int) (index.OnlineAnswerFeed, bool, error) {
	has, err := index.HasOnlineAnswers(root)
	if err != nil || has {
		return feed, false, err
	}
	changes, next, reset, err := feed.Source.AnswerChanges(ctx, index.AnswerFeedCursor{})
	if err != nil {
		return feed, false, err
	}
	members := 0
	for _, c := range changes {
		if c.Member {
			members++
		}
	}
	if members == 0 || (maxInlineDelta >= 0 && members > maxInlineDelta) {
		return feed, true, nil
	}
	feed.Source = &primedAnswerFeed{changes: changes, next: next, reset: reset, source: feed.Source}
	return feed, false, nil
}

func buildAnswerMatch(ctx context.Context, feed index.OnlineAnswerFeed, root string) (err error) {
	feed, skip, err := primeColdAnswerFeed(ctx, feed, root, -1)
	if err != nil || skip {
		return err
	}
	emb, err := embed.New(ctx, embed.CodePin)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, emb.Close(ctx)) }()
	return engine.SyncOwnedAnswers(ctx, emb, feed, root)
}
