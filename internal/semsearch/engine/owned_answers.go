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

// SyncOwnedAnswers reconciles the online answer index from a zero cursor without ranking a query.
func SyncOwnedAnswers(ctx context.Context, emb index.Embedder, feed index.OnlineAnswerFeed, root string) error {
	return index.SyncOnlineAnswers(ctx, emb, feed, root, index.DefaultChunker(), ModelID)
}

// MatchAnswersCached preserves chunk top-k and file deduplication before answer exclusions, reusing SQLite handles and ranking snapshots from cache.
func MatchAnswersCached(ctx context.Context, cache *index.OnlineAnswerCache, emb index.Embedder, feed index.OnlineAnswerFeed, root, query string, excluded []string, k int) ([]index.OnlineAnswer, error) {
	return matchAnswers(ctx, cache, emb, feed, root, query, excluded, k, -1)
}

// MatchAnswersNoBuildCached syncs inline up to MaxNoBuildSyncDelta changed answers, otherwise ranks stored rows filtered to current members, reusing SQLite handles and ranking snapshots from cache.
func MatchAnswersNoBuildCached(ctx context.Context, cache *index.OnlineAnswerCache, emb index.Embedder, feed index.OnlineAnswerFeed, root, query string, excluded []string, k int) ([]index.OnlineAnswer, error) {
	return matchAnswers(ctx, cache, emb, feed, root, query, excluded, k, MaxNoBuildSyncDelta)
}

func matchAnswers(ctx context.Context, cache *index.OnlineAnswerCache, emb index.Embedder, feed index.OnlineAnswerFeed, root, query string, excluded []string, k, maxInlineDelta int) ([]index.OnlineAnswer, error) {
	if strings.TrimSpace(query) == "" {
		return nil, cache.SyncCapped(ctx, emb, feed, root, index.DefaultChunker(), ModelID, maxInlineDelta)
	}
	idx, err := cache.Load(ctx, emb, feed, root, index.DefaultChunker(), ModelID, query, maxInlineDelta)
	if err != nil || idx.Len() == 0 {
		return nil, err
	}
	if !idx.HasUnexcluded(excluded) {
		return nil, nil
	}
	ids, err := rankOwnedAnswerIndex(ctx, emb, idx, query, excluded, k)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	return idx.Hydrate(ids)
}

func rankOwnedAnswerIndex(ctx context.Context, emb index.Embedder, idx *index.OnlineAnswerIndex, query string, excluded []string, k int) ([]string, error) {
	vecs, err := emb.Encode(ctx, []string{query})
	if err != nil {
		return nil, fmt.Errorf("embed query: %w", err)
	}
	hits := rank.Answers(query, vecs[0], idx, topK(k))
	skip := make(map[string]bool, len(excluded))
	for _, id := range excluded {
		skip[id] = true
	}
	seen := make(map[string]bool, len(hits))
	ids := make([]string, 0, len(hits))
	for _, hit := range hits {
		id := strings.TrimSuffix(hit.FilePath, ".md")
		if seen[id] || skip[id] || skip[index.ShortAnswerID(id)] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, nil
}
