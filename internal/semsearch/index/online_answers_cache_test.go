package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/yasyf/cc-context/internal/semsearch/rank"
)

func cachedStoreForTest(t *testing.T, cache *OnlineAnswerCache, root, filter, model string, chunker Chunker, dims int) *cachedOnlineStore {
	t.Helper()
	path := onlineAnswerPath(root, filter, model, chunker, dims)
	s, err := cache.storeFor(path)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestOnlineAnswerCacheReusesSnapshotAndMemoizesPostings(t *testing.T) {
	corpus, _ := onlineAnswerFixture(24)
	chunker := &onlineAnswerChunker{}
	root := t.TempDir()
	cache := NewOnlineAnswerCache()
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Fatal(err)
		}
	})

	emb := &countingEmbedder{}
	idx1, err := cache.Load(t.Context(), emb, corpus, root, chunker, "test-model", "alpha beta", -1)
	if err != nil {
		t.Fatal(err)
	}
	store := cachedStoreForTest(t, cache, root, corpus.Filter, "test-model", chunker, emb.Dims())
	if got := store.rebuilds.Load(); got != 1 {
		t.Fatalf("cold rebuilds=%d, want 1", got)
	}
	if got := store.postingsQueries.Load(); got != 2 {
		t.Fatalf("cold postingsQueries=%d, want 2", got)
	}

	idx2, err := cache.Load(t.Context(), emb, corpus, root, chunker, "test-model", "alpha beta", -1)
	if err != nil {
		t.Fatal(err)
	}
	if idx2 != idx1 {
		t.Fatalf("repeat load rebuilt snapshot instead of reusing")
	}
	if got := store.rebuilds.Load(); got != 1 {
		t.Fatalf("repeat rebuilds=%d, want 1", got)
	}
	if got := store.postingsQueries.Load(); got != 2 {
		t.Fatalf("repeat postingsQueries=%d, want 2", got)
	}

	idx3, err := cache.Load(t.Context(), emb, corpus, root, chunker, "test-model", "alpha foo_bar", -1)
	if err != nil {
		t.Fatal(err)
	}
	if idx3 != idx1 {
		t.Fatalf("missing-term load rebuilt snapshot instead of memoizing")
	}
	if got := store.rebuilds.Load(); got != 1 {
		t.Fatalf("missing-term rebuilds=%d, want 1", got)
	}
	if got := store.postingsQueries.Load(); got != 3 {
		t.Fatalf("missing-term postingsQueries=%d, want 3", got)
	}

	idx4, err := cache.Load(t.Context(), emb, corpus, root, chunker, "test-model", "foo_bar absent_term", -1)
	if err != nil {
		t.Fatal(err)
	}
	if idx4 != idx1 {
		t.Fatalf("absent-term load rebuilt snapshot")
	}
	if got := store.postingsQueries.Load(); got != 4 {
		t.Fatalf("absent-term postingsQueries=%d, want 4", got)
	}

	idx5, err := cache.Load(t.Context(), emb, corpus, root, chunker, "test-model", "absent_term", -1)
	if err != nil {
		t.Fatal(err)
	}
	if idx5 != idx1 || store.postingsQueries.Load() != 4 {
		t.Fatalf("repeat absent-term reused=%v postingsQueries=%d, want true/4", idx5 == idx1, store.postingsQueries.Load())
	}

	queries := []string{"alpha", "beta", "foo_bar", "0000001", "é κόσμος", "absent_term", "other_miss"}
	var group errgroup.Group
	for _, q := range queries {
		group.Go(func() error {
			localEmb := &countingEmbedder{}
			idx, err := cache.Load(t.Context(), localEmb, corpus, root, chunker, "test-model", q, -1)
			if err != nil {
				return err
			}
			if idx != idx1 {
				return fmt.Errorf("concurrent load for %q rebuilt snapshot", q)
			}
			_ = rank.Answers(q, detVec(q, localEmb.Dims()), idx, 5)
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := store.rebuilds.Load(); got != 1 {
		t.Fatalf("concurrent warm rebuilds=%d, want 1", got)
	}
}

func TestOnlineAnswerCacheInvalidatesOnExternalAndInternalCommits(t *testing.T) {
	t.Run("another sql.DB commit", func(t *testing.T) {
		corpus, _ := onlineAnswerFixture(8)
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		cache := NewOnlineAnswerCache()
		t.Cleanup(func() { _ = cache.Close() })

		emb := &countingEmbedder{}
		idx1, err := cache.Load(t.Context(), emb, corpus, root, chunker, "test-model", "alpha", -1)
		if err != nil {
			t.Fatal(err)
		}
		store := cachedStoreForTest(t, cache, root, corpus.Filter, "test-model", chunker, emb.Dims())
		if store.rebuilds.Load() != 1 {
			t.Fatalf("initial rebuilds=%d, want 1", store.rebuilds.Load())
		}

		dbPath := onlineAnswerPath(root, corpus.Filter, "test-model", chunker, emb.Dims())
		dsn, err := onlineAnswerDSN(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		other, err := sql.Open("sqlite", dsn)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := other.ExecContext(t.Context(), `UPDATE corpus_stats SET chunk_count = chunk_count + 1 WHERE id = 1`); err != nil {
			_ = other.Close()
			t.Fatal(err)
		}
		if _, err := other.ExecContext(t.Context(), `UPDATE corpus_stats SET chunk_count = chunk_count - 1 WHERE id = 1`); err != nil {
			_ = other.Close()
			t.Fatal(err)
		}
		if err := other.Close(); err != nil {
			t.Fatal(err)
		}

		idx2, err := cache.Load(t.Context(), emb, corpus, root, chunker, "test-model", "alpha", -1)
		if err != nil {
			t.Fatal(err)
		}
		if idx2 == idx1 || store.rebuilds.Load() != 2 {
			t.Fatalf("external sql.DB commit did not invalidate snapshot: same=%v rebuilds=%d", idx2 == idx1, store.rebuilds.Load())
		}
	})

	t.Run("external one-shot SyncOnlineAnswers", func(t *testing.T) {
		corpusV1, source := onlineAnswerFixture(8)
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		cache := NewOnlineAnswerCache()
		t.Cleanup(func() { _ = cache.Close() })

		emb := &countingEmbedder{}
		idx1, err := cache.Load(t.Context(), emb, corpusV1, root, chunker, "test-model", "alpha", -1)
		if err != nil {
			t.Fatal(err)
		}
		store := cachedStoreForTest(t, cache, root, corpusV1.Filter, "test-model", chunker, emb.Dims())

		newID := "ext0001"
		source.texts[newID] = "# External\n\nalpha external_only_term"
		corpusV2 := corpusV1
		corpusV2.Documents = append(slices.Clone(corpusV1.Documents), OwnedAnswerDocument{
			ID:         newID,
			Path:       newID + ".md",
			TextDigest: contentHash(source.texts[newID]),
		})
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, corpusV2, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		checkEmb := &countingEmbedder{}
		idx2, err := cache.Load(t.Context(), checkEmb, corpusV2, root, chunker, "test-model", "external_only_term", -1)
		if err != nil {
			t.Fatal(err)
		}
		if idx2 == idx1 || store.rebuilds.Load() != 2 {
			t.Fatalf("external sync did not invalidate snapshot: same=%v rebuilds=%d", idx2 == idx1, store.rebuilds.Load())
		}
		if checkEmb.encoded != 0 {
			t.Fatalf("cache re-embedded externally synced doc: encoded=%d", checkEmb.encoded)
		}
		if idx2.Len() != 9 {
			t.Fatalf("post-external-sync len=%d, want 9", idx2.Len())
		}
		hits := rank.Answers("external_only_term", detVec("external_only_term", checkEmb.Dims()), idx2, 5)
		if len(hits) == 0 || hits[0].FilePath != newID+".md" {
			t.Fatalf("post-external-sync top hit=%v, want %s.md", hits, newID)
		}
	})

	t.Run("own cache sync via Load and SyncCapped", func(t *testing.T) {
		corpusV1, source := onlineAnswerFixture(8)
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		cache := NewOnlineAnswerCache()
		t.Cleanup(func() { _ = cache.Close() })

		emb := &countingEmbedder{}
		idx1, err := cache.Load(t.Context(), emb, corpusV1, root, chunker, "test-model", "alpha", -1)
		if err != nil {
			t.Fatal(err)
		}
		store := cachedStoreForTest(t, cache, root, corpusV1.Filter, "test-model", chunker, emb.Dims())

		newID := "own0001"
		source.texts[newID] = "# Own\n\nalpha own_added_token"
		corpusV2 := corpusV1
		corpusV2.Documents = append(slices.Clone(corpusV1.Documents), OwnedAnswerDocument{
			ID:         newID,
			Path:       newID + ".md",
			TextDigest: contentHash(source.texts[newID]),
		})
		idx2, err := cache.Load(t.Context(), emb, corpusV2, root, chunker, "test-model", "own_added_token", -1)
		if err != nil {
			t.Fatal(err)
		}
		if idx2 == idx1 || store.rebuilds.Load() != 2 || idx2.Len() != 9 {
			t.Fatalf("own Load sync did not invalidate: same=%v rebuilds=%d len=%d", idx2 == idx1, store.rebuilds.Load(), idx2.Len())
		}

		source.texts[newID] = "# Own edited\n\nalpha own_edited_token"
		corpusV3 := corpusV2
		corpusV3.Documents = slices.Clone(corpusV2.Documents)
		corpusV3.Documents[len(corpusV3.Documents)-1].TextDigest = contentHash(source.texts[newID])
		if err := cache.SyncCapped(t.Context(), emb, corpusV3, root, chunker, "test-model", -1); err != nil {
			t.Fatal(err)
		}

		idx3, err := cache.Load(t.Context(), emb, corpusV3, root, chunker, "test-model", "own_edited_token", -1)
		if err != nil {
			t.Fatal(err)
		}
		if idx3 == idx2 || store.rebuilds.Load() != 3 {
			t.Fatalf("own SyncCapped did not invalidate: same=%v rebuilds=%d", idx3 == idx2, store.rebuilds.Load())
		}
		if hits := rank.Answers("own_edited_token", detVec("own_edited_token", emb.Dims()), idx3, 5); len(hits) == 0 || hits[0].FilePath != newID+".md" {
			t.Fatalf("post-SyncCapped top hit=%v, want %s.md", hits, newID)
		}
	})
}

func TestOnlineAnswerCacheInvalidatesWhenAllowedSetChanges(t *testing.T) {
	corpus, _ := onlineAnswerFixture(40)
	chunker := &onlineAnswerChunker{}
	root := t.TempDir()
	cache := NewOnlineAnswerCache()
	t.Cleanup(func() { _ = cache.Close() })

	emb := &countingEmbedder{}
	idx1, err := cache.Load(t.Context(), emb, corpus, root, chunker, "test-model", "alpha", -1)
	if err != nil {
		t.Fatal(err)
	}
	store := cachedStoreForTest(t, cache, root, corpus.Filter, "test-model", chunker, emb.Dims())
	if store.rebuilds.Load() != 1 || idx1.Len() != 40 {
		t.Fatalf("initial rebuilds=%d len=%d, want 1/40", store.rebuilds.Load(), idx1.Len())
	}

	subset := corpus
	subset.Documents = slices.Clone(corpus.Documents[:5])
	idx2, err := cache.Load(t.Context(), emb, subset, root, chunker, "test-model", "alpha", 32)
	if err != nil {
		t.Fatal(err)
	}
	if idx2 == idx1 || store.rebuilds.Load() != 2 || idx2.Len() != 5 {
		t.Fatalf("membership change same=%v rebuilds=%d len=%d, want false/2/5", idx2 == idx1, store.rebuilds.Load(), idx2.Len())
	}

	idx3, err := cache.Load(t.Context(), emb, subset, root, chunker, "test-model", "alpha", 32)
	if err != nil {
		t.Fatal(err)
	}
	if idx3 != idx2 || store.rebuilds.Load() != 2 {
		t.Fatalf("repeat subset did not reuse: same=%v rebuilds=%d", idx3 == idx2, store.rebuilds.Load())
	}

	digestChanged := subset
	digestChanged.Documents = slices.Clone(subset.Documents)
	digestChanged.Documents[0].TextDigest = contentHash("different digest")
	idx4, err := cache.Load(t.Context(), emb, digestChanged, root, chunker, "test-model", "alpha", 32)
	if err != nil {
		t.Fatal(err)
	}
	if idx4 == idx3 || store.rebuilds.Load() != 3 || idx4.Len() != 4 {
		t.Fatalf("digest change same=%v rebuilds=%d len=%d, want false/3/4", idx4 == idx3, store.rebuilds.Load(), idx4.Len())
	}

	pathChanged := subset
	pathChanged.Documents = slices.Clone(subset.Documents)
	pathChanged.Documents[0].Path = "renamed.md"
	idx5, err := cache.Load(t.Context(), emb, pathChanged, root, chunker, "test-model", "alpha", 32)
	if err != nil {
		t.Fatal(err)
	}
	if idx5 == idx4 || store.rebuilds.Load() != 4 || idx5.Len() != 4 {
		t.Fatalf("path change same=%v rebuilds=%d len=%d, want false/4/4", idx5 == idx4, store.rebuilds.Load(), idx5.Len())
	}
}

func TestOnlineAnswerCachePostingsNeverMixDatabaseStates(t *testing.T) {
	corpusV1, source := onlineAnswerFixture(6)
	targetID := corpusV1.Documents[0].ID
	source.texts[targetID] = "# Target\n\nalpha old_only_term"
	corpusV1.Documents[0].TextDigest = contentHash(source.texts[targetID])

	chunker := &onlineAnswerChunker{}
	root := t.TempDir()
	cache := NewOnlineAnswerCache()
	t.Cleanup(func() { _ = cache.Close() })

	emb := &countingEmbedder{}
	idx1, err := cache.Load(t.Context(), emb, corpusV1, root, chunker, "test-model", "old_only_term", -1)
	if err != nil {
		t.Fatal(err)
	}
	store := cachedStoreForTest(t, cache, root, corpusV1.Filter, "test-model", chunker, emb.Dims())

	corpusV2 := corpusV1
	corpusV2.Documents = slices.Clone(corpusV1.Documents)
	source.texts[targetID] = "# Target\n\nnew_only_term"
	corpusV2.Documents[0].TextDigest = contentHash(source.texts[targetID])
	if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, corpusV2, root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}

	idx2, err := cache.Load(t.Context(), emb, corpusV2, root, chunker, "test-model", "old_only_term new_only_term", -1)
	if err != nil {
		t.Fatal(err)
	}
	if idx2 == idx1 || store.rebuilds.Load() != 2 {
		t.Fatalf("postings check did not rebuild on data_version change: same=%v rebuilds=%d", idx2 == idx1, store.rebuilds.Load())
	}

	freshRoot := t.TempDir()
	wantIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, corpusV2, freshRoot, chunker, "test-model", "old_only_term new_only_term", -1)
	if err != nil {
		t.Fatal(err)
	}
	qvec := detVec("old_only_term new_only_term", emb.Dims())
	if got, want := rank.Answers("old_only_term new_only_term", qvec, idx2, 10), rank.Answers("old_only_term new_only_term", qvec, wantIdx, 10); !reflect.DeepEqual(got, want) {
		t.Fatalf("post-commit postings mismatch:\ngot=%v\nwant=%v", got, want)
	}
	if idx2.Postings("old_only_term").Len() != 0 {
		t.Fatalf("stale postings for old_only_term survived rebuild: len=%d", idx2.Postings("old_only_term").Len())
	}
}

func TestOnlineAnswerCacheOtherStoreDoesNotBlockOnRebuild(t *testing.T) {
	corpusA, sourceA := onlineAnswerFixture(6)
	corpusB, _ := onlineAnswerFixture(6)
	chunker := &onlineAnswerChunker{}
	rootA := t.TempDir()
	rootB := t.TempDir()
	pathA := onlineAnswerPath(rootA, corpusA.Filter, "test-model", chunker, 8)

	var armed atomic.Bool
	rebuildingA := make(chan struct{})
	releaseA := make(chan struct{})

	cache := NewOnlineAnswerCache()
	cache.onRebuild = func(path string) {
		if armed.Load() && path == pathA {
			close(rebuildingA)
			<-releaseA
		}
	}
	t.Cleanup(func() { _ = cache.Close() })

	if _, err := cache.Load(t.Context(), &countingEmbedder{}, corpusA, rootA, chunker, "test-model", "alpha", -1); err != nil {
		t.Fatal(err)
	}
	idxB1, err := cache.Load(t.Context(), &countingEmbedder{}, corpusB, rootB, chunker, "test-model", "alpha", -1)
	if err != nil {
		t.Fatal(err)
	}

	extraID := "add0001"
	sourceA.texts[extraID] = "# Added A\n\nalpha store_a_only"
	corpusA2 := corpusA
	corpusA2.Documents = append(slices.Clone(corpusA.Documents), OwnedAnswerDocument{
		ID:         extraID,
		Path:       extraID + ".md",
		TextDigest: contentHash(sourceA.texts[extraID]),
	})
	if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, corpusA2, rootA, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}

	armed.Store(true)
	errCh := make(chan error, 1)
	go func() {
		idxA2, err := cache.Load(t.Context(), &countingEmbedder{}, corpusA2, rootA, chunker, "test-model", "store_a_only", -1)
		if err == nil && idxA2.Len() != 7 {
			err = fmt.Errorf("store A len=%d, want 7", idxA2.Len())
		}
		errCh <- err
	}()

	<-rebuildingA

	idxB2, err := cache.Load(t.Context(), &countingEmbedder{}, corpusB, rootB, chunker, "test-model", "alpha", -1)
	close(releaseA)
	if err != nil {
		t.Fatal(err)
	}
	if idxB2 != idxB1 {
		t.Fatalf("store B did not reuse cached snapshot while store A rebuilt")
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
}

func TestOnlineAnswerCacheParityWithOneShotAcrossChurn(t *testing.T) {
	corpus, source := onlineAnswerFixture(24)
	root := t.TempDir()
	cache := NewOnlineAnswerCache()
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Fatal(err)
		}
	})

	queries := []string{"alpha beta alpha", "foo_bar", "é κόσμος", "added_unique", "edited_unique", "deleted_unique", "ext_unique", "nomatch", ""}
	assertParity := func(step string, cur OwnedAnswerCorpus, maxInlineDelta int) {
		t.Helper()
		freshRoot := t.TempDir()
		if maxInlineDelta >= 0 {
			if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, corpus, freshRoot, DefaultChunker(), "test-model"); err != nil {
				t.Fatal(err)
			}
		}
		for _, query := range queries {
			embCached := &countingEmbedder{}
			gotIdx, err := cache.Load(t.Context(), embCached, cur, root, DefaultChunker(), "test-model", query, maxInlineDelta)
			if err != nil {
				t.Fatalf("%s cached load query=%q: %v", step, query, err)
			}
			wantIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, cur, freshRoot, DefaultChunker(), "test-model", query, maxInlineDelta)
			if err != nil {
				t.Fatalf("%s fresh load query=%q: %v", step, query, err)
			}
			for _, k := range []int{1, 5, 40} {
				qvec := detVec(query, embCached.Dims())
				got := rank.Answers(query, qvec, gotIdx, k)
				want := rank.Answers(query, qvec, wantIdx, k)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s parity mismatch query=%q k=%d\ngot=%v\nwant=%v", step, query, k, got, want)
				}
			}
		}
	}

	assertParity("initial", corpus, -1)

	for i := range 5 {
		id := fmt.Sprintf("add%04x", i)
		text := fmt.Sprintf("# Added %d\n\nalpha added_unique added_%d", i, i)
		source.texts[id] = text
		corpus.Documents = append(corpus.Documents, OwnedAnswerDocument{ID: id, Path: id + ".md", TextDigest: contentHash(text)})
	}
	assertParity("after-add", corpus, -1)

	for i := range 3 {
		doc := &corpus.Documents[i]
		text := fmt.Sprintf("# Edited %d\n\nedited_unique gamma %d", i, i)
		source.texts[doc.ID] = text
		doc.TextDigest = contentHash(text)
	}
	assertParity("after-edit", corpus, -1)

	delDoc := corpus.Documents[5]
	source.texts[delDoc.ID] = "# Doomed\n\ndeleted_unique"
	corpus.Documents[5].TextDigest = contentHash(source.texts[delDoc.ID])
	if err := cache.SyncCapped(t.Context(), &countingEmbedder{}, corpus, root, DefaultChunker(), "test-model", -1); err != nil {
		t.Fatal(err)
	}
	corpus.Documents = slices.Delete(corpus.Documents, 5, 11)
	assertParity("after-delete", corpus, -1)

	for i := range 4 {
		id := fmt.Sprintf("ext%04x", i)
		text := fmt.Sprintf("# External %d\n\next_unique alpha %d", i, i)
		source.texts[id] = text
		corpus.Documents = append(corpus.Documents, OwnedAnswerDocument{ID: id, Path: id + ".md", TextDigest: contentHash(text)})
	}
	if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, corpus, root, DefaultChunker(), "test-model"); err != nil {
		t.Fatal(err)
	}
	assertParity("after-external-sync", corpus, -1)

	filtered := corpus
	filtered.Documents = slices.Clone(corpus.Documents[:4])
	assertParity("after-overcap-filter", filtered, 1)
}

func makeOnlineAnswerCorpus(docs map[string]string) OwnedAnswerCorpus {
	source := &onlineAnswerTexts{texts: docs}
	ids := make([]string, 0, len(docs))
	for id := range docs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]OwnedAnswerDocument, 0, len(ids))
	for _, id := range ids {
		out = append(out, OwnedAnswerDocument{
			ID:         id,
			Path:       id + ".md",
			TextDigest: contentHash(docs[id]),
		})
	}
	return OwnedAnswerCorpus{Binding: "records-epoch-A", Generation: "generation-A", Documents: out, Source: source}
}

func removeSQLiteFiles(t *testing.T, dbPath string) {
	t.Helper()
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

func TestOnlineAnswerCacheReopensReplacedOrDeletedStore(t *testing.T) {
	corpus1 := makeOnlineAnswerCorpus(map[string]string{
		"old0001": "# Old One\n\nalpha store_one_only first",
		"old0002": "# Old Two\n\nalpha store_one_only second",
	})
	corpus2 := makeOnlineAnswerCorpus(map[string]string{
		"new0001": "# New One\n\nalpha store_two_only first",
		"new0002": "# New Two\n\nalpha store_two_only second",
		"new0003": "# New Three\n\nalpha store_two_only third",
	})

	t.Run("deleted and rebuilt at same path", func(t *testing.T) {
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		cache := NewOnlineAnswerCache()
		t.Cleanup(func() {
			if err := cache.Close(); err != nil {
				t.Fatal(err)
			}
		})

		emb := &countingEmbedder{}
		idx1, err := cache.Load(t.Context(), emb, corpus1, root, chunker, "test-model", "store_one_only", -1)
		if err != nil {
			t.Fatal(err)
		}
		if idx1.Len() != 2 {
			t.Fatalf("initial len=%d, want 2", idx1.Len())
		}

		dbPath := onlineAnswerPath(root, corpus1.Filter, "test-model", chunker, emb.Dims())
		removeSQLiteFiles(t, dbPath)
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, corpus2, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		checkEmb := &countingEmbedder{}
		idx2, err := cache.Load(t.Context(), checkEmb, corpus2, root, chunker, "test-model", "store_two_only", 0)
		if err != nil {
			t.Fatal(err)
		}
		if checkEmb.encoded != 0 {
			t.Fatalf("reopened store re-embedded docs: encoded=%d", checkEmb.encoded)
		}
		if idx2.Len() != 3 {
			t.Fatalf("reopened len=%d, want 3", idx2.Len())
		}
		gotPaths := make([]string, idx2.Len())
		for i := range idx2.Len() {
			gotPaths[i] = idx2.Chunk(i).Path
		}
		if want := []string{"new0001.md", "new0002.md", "new0003.md"}; !slices.Equal(gotPaths, want) {
			t.Fatalf("reopened chunk paths=%v, want %v", gotPaths, want)
		}
		hits := rank.Answers("store_two_only", detVec("store_two_only", checkEmb.Dims()), idx2, 5)
		if len(hits) != 3 {
			t.Fatalf("reopened hits=%v, want 3", hits)
		}
	})

	t.Run("renamed into place", func(t *testing.T) {
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		cache := NewOnlineAnswerCache()
		t.Cleanup(func() {
			if err := cache.Close(); err != nil {
				t.Fatal(err)
			}
		})

		emb := &countingEmbedder{}
		if _, err := cache.Load(t.Context(), emb, corpus1, root, chunker, "test-model", "store_one_only", -1); err != nil {
			t.Fatal(err)
		}

		altRoot := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, corpus2, altRoot, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		dbPath := onlineAnswerPath(root, corpus1.Filter, "test-model", chunker, emb.Dims())
		altPath := onlineAnswerPath(altRoot, corpus2.Filter, "test-model", chunker, emb.Dims())
		for _, p := range []string{dbPath + "-wal", dbPath + "-shm"} {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
		}
		if err := os.Rename(altPath, dbPath); err != nil {
			t.Fatal(err)
		}

		checkEmb := &countingEmbedder{}
		idx2, err := cache.Load(t.Context(), checkEmb, corpus2, root, chunker, "test-model", "store_two_only", 0)
		if err != nil {
			t.Fatal(err)
		}
		if checkEmb.encoded != 0 || idx2.Len() != 3 {
			t.Fatalf("renamed store encoded=%d len=%d, want 0/3", checkEmb.encoded, idx2.Len())
		}
		gotPaths := make([]string, idx2.Len())
		for i := range idx2.Len() {
			gotPaths[i] = idx2.Chunk(i).Path
		}
		if want := []string{"new0001.md", "new0002.md", "new0003.md"}; !slices.Equal(gotPaths, want) {
			t.Fatalf("renamed chunk paths=%v, want %v", gotPaths, want)
		}
	})

	t.Run("deleted without replacement", func(t *testing.T) {
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		cache := NewOnlineAnswerCache()
		t.Cleanup(func() {
			if err := cache.Close(); err != nil {
				t.Fatal(err)
			}
		})

		emb := &countingEmbedder{}
		if _, err := cache.Load(t.Context(), emb, corpus1, root, chunker, "test-model", "store_one_only", -1); err != nil {
			t.Fatal(err)
		}

		dbPath := onlineAnswerPath(root, corpus1.Filter, "test-model", chunker, emb.Dims())
		removeSQLiteFiles(t, dbPath)

		idxMissing, err := cache.Load(t.Context(), &countingEmbedder{}, corpus1, root, chunker, "test-model", "store_one_only", 0)
		if err != nil {
			t.Fatal(err)
		}
		if idxMissing.Len() != 0 {
			t.Fatalf("deleted store still returned %d chunks", idxMissing.Len())
		}
		if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("over-cap load recreated deleted store: %v", err)
		}

		idxRebuilt, err := cache.Load(t.Context(), &countingEmbedder{}, corpus1, root, chunker, "test-model", "store_one_only", -1)
		if err != nil {
			t.Fatal(err)
		}
		if idxRebuilt.Len() != 2 {
			t.Fatalf("rebuilt len=%d, want 2", idxRebuilt.Len())
		}
		if _, err := os.Stat(dbPath); err != nil {
			t.Fatalf("rebuilt store missing on disk: %v", err)
		}
	})
}

func TestOnlineAnswerCacheLoadCancelsWhileGateHeld(t *testing.T) {
	corpus, _ := onlineAnswerFixture(4)
	chunker := &onlineAnswerChunker{}
	root := t.TempDir()

	rebuilding := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseGate()

	cache := NewOnlineAnswerCache()
	cache.onRebuild = func(string) {
		close(rebuilding)
		<-release
	}
	t.Cleanup(func() {
		releaseGate()
		if err := cache.Close(); err != nil {
			t.Fatal(err)
		}
	})

	holderErr := make(chan error, 1)
	go func() {
		_, err := cache.Load(t.Context(), &countingEmbedder{}, corpus, root, chunker, "test-model", "alpha", -1)
		holderErr <- err
	}()
	<-rebuilding

	reqCtx, cancel := context.WithCancel(t.Context())
	waiterErr := make(chan error, 1)
	go func() {
		_, err := cache.Load(reqCtx, &countingEmbedder{}, corpus, root, chunker, "test-model", "alpha", -1)
		waiterErr <- err
	}()

	select {
	case err := <-waiterErr:
		t.Fatalf("Load returned before context cancel while gate held: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	cancel()

	select {
	case err := <-waiterErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Load err=%v, want context.Canceled", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Load did not return promptly after context cancel while gate was still held")
	}

	releaseGate()
	if err := <-holderErr; err != nil {
		t.Fatalf("holder Load err=%v", err)
	}
}
