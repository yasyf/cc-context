package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/yasyf/cc-context/internal/semsearch/index"
	"github.com/yasyf/cc-context/internal/semsearch/rank"
)

// MaxNoBuildSyncDelta caps inline syncs performed under --no-build.
const MaxNoBuildSyncDelta = 32

// SyncOwnedAnswers brings the online answer index into sync with corpus without ranking a query.
func SyncOwnedAnswers(ctx context.Context, emb index.Embedder, corpus index.OwnedAnswerCorpus, root string) error {
	return index.SyncOnlineAnswers(ctx, emb, corpus, root, index.DefaultChunker(), ModelID)
}

// MatchAnswers preserves chunk top-k and file deduplication before answer exclusions.
func MatchAnswers(ctx context.Context, emb index.Embedder, corpus index.OwnedAnswerCorpus, root, query string, excluded []string, k int) ([]string, error) {
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	idx, err := index.LoadOnlineAnswers(ctx, emb, corpus, root, index.DefaultChunker(), ModelID, query, -1)
	if err != nil || idx.Len() == 0 {
		return nil, err
	}
	return rankOwnedAnswerIndex(ctx, emb, idx, query, excluded, k)
}

// MatchAnswersNoBuild syncs inline up to MaxNoBuildSyncDelta changed answers, otherwise ranks stored rows filtered to current members.
func MatchAnswersNoBuild(ctx context.Context, emb index.Embedder, corpus index.OwnedAnswerCorpus, root, query string, excluded []string, k int) ([]string, error) {
	if strings.TrimSpace(query) == "" || len(corpus.Documents) == 0 {
		return nil, nil
	}
	idx, err := index.LoadOnlineAnswers(ctx, emb, corpus, root, index.DefaultChunker(), ModelID, query, MaxNoBuildSyncDelta)
	if err != nil || idx.Len() == 0 {
		return nil, err
	}
	return rankOwnedAnswerIndex(ctx, emb, idx, query, excluded, k)
}

func rankOwnedAnswerIndex(ctx context.Context, emb index.Embedder, idx *index.OnlineAnswerIndex, query string, excluded []string, k int) ([]string, error) {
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
		id := strings.TrimSuffix(hit.FilePath, ".md")
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, nil
}
