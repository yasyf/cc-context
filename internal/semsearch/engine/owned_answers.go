package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/yasyf/cc-context/internal/semsearch/index"
	"github.com/yasyf/cc-context/internal/semsearch/rank"
)

// BuildOwnedAnswers builds and publishes one answer corpus generation without ranking a query.
func BuildOwnedAnswers(ctx context.Context, emb index.Embedder, corpus index.OwnedAnswerCorpus, root string) error {
	if len(corpus.Documents) == 0 {
		return nil
	}
	return index.BuildOwnedAnswers(ctx, emb, corpus, root, index.DefaultChunker(), ModelID)
}

// MatchAnswers preserves chunk top-k and file deduplication before answer exclusions.
func MatchAnswers(ctx context.Context, emb index.Embedder, corpus index.OwnedAnswerCorpus, root, query string, excluded []string, k int) (ids []string, err error) {
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	idx, err := index.LoadOwnedAnswers(ctx, emb, corpus, root, index.DefaultChunker(), ModelID)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, idx.Close()) }()
	return rankOwnedAnswerIndex(ctx, emb, idx, nil, query, excluded, k)
}

// MatchAnswersPublished ranks against the last published generation without building or refreshing.
func MatchAnswersPublished(ctx context.Context, emb index.Embedder, corpus index.OwnedAnswerCorpus, root, query string, excluded []string, k int) (ids []string, err error) {
	if strings.TrimSpace(query) == "" || len(corpus.Documents) == 0 {
		return nil, nil
	}
	idx, found, err := index.LoadPublishedOwnedAnswers(ctx, corpus, root, index.DefaultChunker(), ModelID, emb.Dims())
	if err != nil || !found {
		return nil, err
	}
	defer func() { err = errors.Join(err, idx.Close()) }()
	var allowed map[string]bool
	if idx.Binding != corpus.Binding || idx.Generation != corpus.Generation {
		allowed = make(map[string]bool, len(corpus.Documents))
		for _, doc := range corpus.Documents {
			allowed[doc.ID] = true
		}
	}
	return rankOwnedAnswerIndex(ctx, emb, idx, allowed, query, excluded, k)
}

func rankOwnedAnswerIndex(ctx context.Context, emb index.Embedder, idx *index.OwnedAnswerIndex, allowed map[string]bool, query string, excluded []string, k int) ([]string, error) {
	vecs, err := emb.Encode(ctx, []string{query})
	if err != nil {
		return nil, fmt.Errorf("embed query: %w", err)
	}
	hits := rank.Answers(query, vecs[0], idx, topK(k))
	seen := map[string]bool{}
	for _, id := range excluded {
		seen[id] = true
	}
	ids := make([]string, 0, len(hits))
	for _, hit := range hits {
		id := strings.Clone(strings.TrimSuffix(hit.FilePath, ".md"))
		if allowed != nil && !allowed[id] {
			continue
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, nil
}
