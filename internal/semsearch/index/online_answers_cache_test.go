package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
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

func waitForDenseCodes(t *testing.T, idx *OnlineAnswerIndex) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if idx.dense.Load() != nil {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("dense codes were not built asynchronously after snapshot install")
}

func TestOnlineAnswerCacheCursorlessOverCapReset(t *testing.T) {
	for _, edited := range []int{0, 33} {
		t.Run(fmt.Sprintf("edited=%d", edited), func(t *testing.T) {
			feed, ids := onlineAnswerFixture(34)
			chunker := &onlineAnswerChunker{}
			root := t.TempDir()
			if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
				t.Fatal(err)
			}
			path := onlineAnswerPath(root, "", "test-model", chunker, 8)
			writer, err := openOnlineAnswers(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			err = writer.write(t.Context(), func(conn *sql.Conn) error {
				if _, err := conn.ExecContext(t.Context(), `DELETE FROM feed_cursor`); err != nil {
					return err
				}
				_, err := conn.ExecContext(t.Context(), `UPDATE corpus_stats SET rev = rev + 1 WHERE id = 1`)
				return err
			})
			if err := errors.Join(err, writer.close()); err != nil {
				t.Fatal(err)
			}
			for _, id := range ids[:edited] {
				feed.upsert(id, "Edited", "edited alpha", "# Edited\n\nedited alpha")
			}
			feed.resetCalls()
			cut := feed.cursor()
			cache := NewOnlineAnswerCache()
			t.Cleanup(func() { _ = cache.Close() })
			emb := &countingEmbedder{}
			var first *OnlineAnswerIndex
			for i := range 2 {
				idx, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32)
				if err != nil {
					t.Fatal(err)
				}
				if idx.Len() != 34-edited {
					t.Fatalf("query %d len=%d, want %d", i, idx.Len(), 34-edited)
				}
				if i == 0 {
					first = idx
				} else if idx != first {
					t.Fatal("unchanged query rebuilt its snapshot")
				}
			}
			if calls := feed.recordedCalls(); !slices.Equal(calls, []AnswerFeedCursor{{}, cut}) {
				t.Fatalf("feed cursors=%v, want [zero %v]", calls, cut)
			}
			store := cachedStoreForTest(t, cache, root, "", "test-model", chunker, 8)
			if got := store.fullDocDiffs.Load(); got != 1 {
				t.Fatalf("full doc diffs=%d, want 1", got)
			}
			if emb.encoded != 0 {
				t.Fatalf("capped queries embedded %d chunks, want 0", emb.encoded)
			}
			waitForDenseCodes(t, first)
			cursor, has := readStoredCursor(t, path)
			if edited == 0 {
				if !has || cursor != cut {
					t.Fatalf("matching reset cursor=(%v, %v), want (%v, true)", cursor, has, cut)
				}
				return
			}
			if has {
				t.Fatalf("advanced applied cursor past deferred edits: %v", cursor)
			}
			feed.remove(ids[0])
			feed.remove(ids[33])
			idx, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32)
			if err != nil {
				t.Fatal(err)
			}
			if idx.Len() != 32 || emb.encoded != 32 {
				t.Fatalf("merged deferred delta len=%d encoded=%d, want 32/32", idx.Len(), emb.encoded)
			}
			cursor, has = readStoredCursor(t, path)
			if !has || cursor != feed.cursor() {
				t.Fatalf("applied cursor=(%v, %v), want (%v, true)", cursor, has, feed.cursor())
			}
			if idx.HasUnexcluded(ids[1:33]) {
				t.Fatal("deleted answer survived deferred delta")
			}
			waitForDenseCodes(t, idx)
		})
	}
}

func TestOnlineAnswerCacheReusesSnapshotAndMemoizesPostings(t *testing.T) {
	feed, ids := onlineAnswerFixture(24)
	chunker := &onlineAnswerChunker{}
	root := t.TempDir()
	cache := NewOnlineAnswerCache()
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Fatal(err)
		}
	})

	emb := &countingEmbedder{}
	idx1, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha beta", -1)
	if err != nil {
		t.Fatal(err)
	}
	waitForDenseCodes(t, idx1)
	store := cachedStoreForTest(t, cache, root, "", "test-model", chunker, emb.Dims())
	if got := store.rebuilds.Load(); got != 1 {
		t.Fatalf("cold rebuilds=%d, want 1", got)
	}
	if got := store.postingsQueries.Load(); got != 2 {
		t.Fatalf("cold postingsQueries=%d, want 2", got)
	}
	hydrated, err := idx1.Hydrate([]string{ids[0]})
	if err != nil || len(hydrated) != 1 || hydrated[0].ID != ids[0] || hydrated[0].Title != "Answer 0" {
		t.Fatalf("cold hydrate=(%+v, %v), want Answer 0", hydrated, err)
	}

	idx2, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha beta", -1)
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
	if got := store.fullDocDiffs.Load(); got != 0 {
		t.Fatalf("repeat fullDocDiffs=%d, want 0", got)
	}

	idx3, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha foo_bar", -1)
	if err != nil {
		t.Fatal(err)
	}
	if idx3 != idx1 {
		t.Fatalf("missing-term load rebuilt snapshot instead of memoizing")
	}
	if got := store.rebuilds.Load(); got != 1 {
		t.Fatalf("missing-term rebuilds=%d, want 1", got)
	}
	if got := store.postingsQueries.Load(); got != 5 {
		t.Fatalf("missing-term postingsQueries=%d, want 5", got)
	}

	idx4, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "foo_bar absent_term", -1)
	if err != nil {
		t.Fatal(err)
	}
	if idx4 != idx1 {
		t.Fatalf("absent-term load rebuilt snapshot")
	}
	if got := store.postingsQueries.Load(); got != 8 {
		t.Fatalf("absent-term postingsQueries=%d, want 8", got)
	}

	idx5, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "absent_term", -1)
	if err != nil {
		t.Fatal(err)
	}
	if idx5 != idx1 || store.postingsQueries.Load() != 8 {
		t.Fatalf("repeat absent-term reused=%v postingsQueries=%d, want true/8", idx5 == idx1, store.postingsQueries.Load())
	}

	queries := []string{"alpha", "beta", "foo_bar", "0000001", "é κόσμος", "absent_term", "other_miss"}
	var group errgroup.Group
	for _, q := range queries {
		group.Go(func() error {
			localEmb := &countingEmbedder{}
			idx, err := cache.Load(t.Context(), localEmb, feed.onlineFeed(""), root, chunker, "test-model", q, -1)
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
	if got := store.fullDocDiffs.Load(); got != 0 {
		t.Fatalf("caught-up fullDocDiffs=%d, want 0", got)
	}
}

func TestOnlineAnswerCacheInvalidatesOnExternalAndInternalCommits(t *testing.T) {
	t.Run("another sql.DB commit", func(t *testing.T) {
		feed, _ := onlineAnswerFixture(8)
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		cache := NewOnlineAnswerCache()
		t.Cleanup(func() { _ = cache.Close() })

		emb := &countingEmbedder{}
		idx1, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", -1)
		if err != nil {
			t.Fatal(err)
		}
		store := cachedStoreForTest(t, cache, root, "", "test-model", chunker, emb.Dims())
		if store.rebuilds.Load() != 1 {
			t.Fatalf("initial rebuilds=%d, want 1", store.rebuilds.Load())
		}

		dbPath := onlineAnswerPath(root, "", "test-model", chunker, emb.Dims())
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

		idx2, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", -1)
		if err != nil {
			t.Fatal(err)
		}
		if idx2 == idx1 || store.rebuilds.Load() != 2 {
			t.Fatalf("external sql.DB commit did not invalidate snapshot: same=%v rebuilds=%d", idx2 == idx1, store.rebuilds.Load())
		}
		waitForDenseCodes(t, idx2)
	})

	t.Run("external one-shot SyncOnlineAnswers", func(t *testing.T) {
		feed, _ := onlineAnswerFixture(8)
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		cache := NewOnlineAnswerCache()
		t.Cleanup(func() { _ = cache.Close() })

		emb := &countingEmbedder{}
		idx1, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", -1)
		if err != nil {
			t.Fatal(err)
		}
		store := cachedStoreForTest(t, cache, root, "", "test-model", chunker, emb.Dims())

		newID := "ext0001"
		feed.upsert(newID, "External", "alpha external_only_term", "# External\n\nalpha external_only_term")
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		checkEmb := &countingEmbedder{}
		idx2, err := cache.Load(t.Context(), checkEmb, feed.onlineFeed(""), root, chunker, "test-model", "external_only_term", -1)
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
		waitForDenseCodes(t, idx2)
	})

	t.Run("own cache sync via Load and SyncCapped", func(t *testing.T) {
		feed, _ := onlineAnswerFixture(8)
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		cache := NewOnlineAnswerCache()
		t.Cleanup(func() { _ = cache.Close() })

		emb := &countingEmbedder{}
		idx1, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", -1)
		if err != nil {
			t.Fatal(err)
		}
		store := cachedStoreForTest(t, cache, root, "", "test-model", chunker, emb.Dims())

		newID := "own0001"
		feed.upsert(newID, "Own", "alpha own_added_token", "# Own\n\nalpha own_added_token")
		idx2, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "own_added_token", -1)
		if err != nil {
			t.Fatal(err)
		}
		if idx2 == idx1 || store.rebuilds.Load() != 2 || idx2.Len() != 9 {
			t.Fatalf("own Load sync did not invalidate: same=%v rebuilds=%d len=%d", idx2 == idx1, store.rebuilds.Load(), idx2.Len())
		}
		if store.fullDocDiffs.Load() != 0 {
			t.Fatalf("delta Load ran fullDocDiffs=%d, want 0", store.fullDocDiffs.Load())
		}
		waitForDenseCodes(t, idx2)

		feed.upsert(newID, "Own edited", "alpha own_edited_token", "# Own edited\n\nalpha own_edited_token")
		if err := cache.SyncCapped(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", -1); err != nil {
			t.Fatal(err)
		}

		idx3, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "own_edited_token", -1)
		if err != nil {
			t.Fatal(err)
		}
		if idx3 == idx2 || store.rebuilds.Load() != 3 {
			t.Fatalf("own SyncCapped did not invalidate: same=%v rebuilds=%d", idx3 == idx2, store.rebuilds.Load())
		}
		if hits := rank.Answers("own_edited_token", detVec("own_edited_token", emb.Dims()), idx3, 5); len(hits) == 0 || hits[0].FilePath != newID+".md" {
			t.Fatalf("post-SyncCapped top hit=%v, want %s.md", hits, newID)
		}
		waitForDenseCodes(t, idx3)
	})

	t.Run("feed reset rebuilds snapshot and dense codes", func(t *testing.T) {
		feed, ids := onlineAnswerFixture(8)
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		cache := NewOnlineAnswerCache()
		t.Cleanup(func() { _ = cache.Close() })

		emb := &countingEmbedder{}
		idx1, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", -1)
		if err != nil {
			t.Fatal(err)
		}
		waitForDenseCodes(t, idx1)
		store := cachedStoreForTest(t, cache, root, "", "test-model", chunker, emb.Dims())

		feed.rotateEpoch("epoch-B")
		feed.remove(ids[0])
		feed.upsert("rst0001", "Reset added", "alpha reset_only_token", "# Reset added\n\nalpha reset_only_token")

		resetEmb := &countingEmbedder{}
		idx2, err := cache.Load(t.Context(), resetEmb, feed.onlineFeed(""), root, chunker, "test-model", "reset_only_token", -1)
		if err != nil {
			t.Fatal(err)
		}
		if idx2 == idx1 || store.rebuilds.Load() != 2 || store.fullDocDiffs.Load() != 1 {
			t.Fatalf("reset rebuild same=%v rebuilds=%d fullDocDiffs=%d, want false/2/1", idx2 == idx1, store.rebuilds.Load(), store.fullDocDiffs.Load())
		}
		if resetEmb.encoded != 1 {
			t.Fatalf("reset embedded %d docs, want 1", resetEmb.encoded)
		}
		if idx2.Len() != 8 {
			t.Fatalf("reset len=%d, want 8", idx2.Len())
		}
		if hits := rank.Answers("reset_only_token", detVec("reset_only_token", resetEmb.Dims()), idx2, 5); len(hits) == 0 || hits[0].FilePath != "rst0001.md" {
			t.Fatalf("post-reset top hit=%v, want rst0001.md", hits)
		}
		waitForDenseCodes(t, idx2)
	})
}

func TestOnlineAnswerCacheInvalidatesWhenAllowedSetChanges(t *testing.T) {
	t.Run("over-cap reset filter", func(t *testing.T) {
		feed, ids := onlineAnswerFixture(10)
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		cache := NewOnlineAnswerCache()
		t.Cleanup(func() { _ = cache.Close() })

		emb := &countingEmbedder{}
		idx1, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", -1)
		if err != nil {
			t.Fatal(err)
		}
		store := cachedStoreForTest(t, cache, root, "", "test-model", chunker, emb.Dims())
		if store.rebuilds.Load() != 1 || idx1.Len() != 10 {
			t.Fatalf("initial rebuilds=%d len=%d, want 1/10", store.rebuilds.Load(), idx1.Len())
		}

		feed.rotateEpoch("epoch-overcap")
		for _, id := range ids[5:] {
			feed.remove(id)
		}
		for i := range 35 {
			id := fmt.Sprintf("ovr%04x", i)
			feed.upsert(id, fmt.Sprintf("Over %d", i), "alpha overcap", fmt.Sprintf("# Over %d\n\nalpha overcap", i))
		}

		overEmb := &countingEmbedder{}
		idx2, err := cache.Load(t.Context(), overEmb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32)
		if err != nil {
			t.Fatal(err)
		}
		if idx2 == idx1 || store.rebuilds.Load() != 2 || idx2.Len() != 5 || overEmb.encoded != 0 {
			t.Fatalf("membership change same=%v rebuilds=%d len=%d encoded=%d, want false/2/5/0", idx2 == idx1, store.rebuilds.Load(), idx2.Len(), overEmb.encoded)
		}

		idx3, err := cache.Load(t.Context(), overEmb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32)
		if err != nil {
			t.Fatal(err)
		}
		if idx3 != idx2 || store.rebuilds.Load() != 2 {
			t.Fatalf("repeat subset did not reuse: same=%v rebuilds=%d", idx3 == idx2, store.rebuilds.Load())
		}

		feed.upsert(ids[0], "Answer 0", "different digest", "# Answer 0\n\ndifferent digest")
		idx4, err := cache.Load(t.Context(), overEmb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32)
		if err != nil {
			t.Fatal(err)
		}
		if idx4 == idx3 || store.rebuilds.Load() != 3 || idx4.Len() != 4 {
			t.Fatalf("digest change same=%v rebuilds=%d len=%d, want false/3/4", idx4 == idx3, store.rebuilds.Load(), idx4.Len())
		}

		sameText := feed.members[ids[1]].Text
		feed.upsert(ids[1], "Updated Title 1", "updated body 1", sameText)
		idx5, err := cache.Load(t.Context(), overEmb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32)
		if err != nil {
			t.Fatal(err)
		}
		if idx5 == idx4 || store.rebuilds.Load() != 4 || idx5.Len() != 4 {
			t.Fatalf("metadata change same=%v rebuilds=%d len=%d, want false/4/4", idx5 == idx4, store.rebuilds.Load(), idx5.Len())
		}
		gotMeta, err := idx5.Hydrate([]string{ids[1]})
		if err != nil || len(gotMeta) != 1 || gotMeta[0].Title != "Updated Title 1" || gotMeta[0].Body != "updated body 1" {
			t.Fatalf("metadata hydrate=(%+v, %v), want updated title/body", gotMeta, err)
		}
	})

	t.Run("over-cap delta filter", func(t *testing.T) {
		feed, ids := onlineAnswerFixture(6)
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		cache := NewOnlineAnswerCache()
		t.Cleanup(func() { _ = cache.Close() })

		idx1, err := cache.Load(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model", "alpha", -1)
		if err != nil {
			t.Fatal(err)
		}
		store := cachedStoreForTest(t, cache, root, "", "test-model", chunker, 8)

		feed.remove(ids[0])
		sameText := feed.members[ids[1]].Text
		feed.upsert(ids[1], "Overlay Title", "overlay body", sameText)
		for i := range 35 {
			id := fmt.Sprintf("dlt%04x", i)
			feed.upsert(id, fmt.Sprintf("Delta %d", i), "alpha delta", fmt.Sprintf("# Delta %d\n\nalpha delta", i))
		}

		overEmb := &countingEmbedder{}
		idx2, err := cache.Load(t.Context(), overEmb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32)
		if err != nil {
			t.Fatal(err)
		}
		if idx2 == idx1 || store.rebuilds.Load() != 2 || idx2.Len() != 5 || overEmb.encoded != 0 {
			t.Fatalf("over-cap delta same=%v rebuilds=%d len=%d encoded=%d, want false/2/5/0", idx2 == idx1, store.rebuilds.Load(), idx2.Len(), overEmb.encoded)
		}
		gotMeta, err := idx2.Hydrate([]string{ids[1]})
		if err != nil || len(gotMeta) != 1 || gotMeta[0].Title != "Overlay Title" || gotMeta[0].Body != "overlay body" {
			t.Fatalf("over-cap delta overlay=(%+v, %v), want Overlay Title", gotMeta, err)
		}

		idx3, err := cache.Load(t.Context(), overEmb, feed.onlineFeed(""), root, chunker, "test-model", "alpha", 32)
		if err != nil {
			t.Fatal(err)
		}
		if idx3 != idx2 || store.rebuilds.Load() != 2 {
			t.Fatalf("repeat over-cap delta did not reuse: same=%v rebuilds=%d", idx3 == idx2, store.rebuilds.Load())
		}
	})
}

func TestOnlineAnswerCachePostingsNeverMixDatabaseStates(t *testing.T) {
	feed, ids := onlineAnswerFixture(6)
	targetID := ids[0]
	feed.upsert(targetID, "Target", "alpha old_only_term", "# Target\n\nalpha old_only_term")

	chunker := &onlineAnswerChunker{}
	root := t.TempDir()
	cache := NewOnlineAnswerCache()
	t.Cleanup(func() { _ = cache.Close() })

	emb := &countingEmbedder{}
	idx1, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "old_only_term", -1)
	if err != nil {
		t.Fatal(err)
	}
	store := cachedStoreForTest(t, cache, root, "", "test-model", chunker, emb.Dims())

	feed.upsert(targetID, "Target", "new_only_term", "# Target\n\nnew_only_term")
	if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}

	idx2, err := cache.Load(t.Context(), emb, feed.onlineFeed(""), root, chunker, "test-model", "old_only_term new_only_term", -1)
	if err != nil {
		t.Fatal(err)
	}
	if idx2 == idx1 || store.rebuilds.Load() != 2 {
		t.Fatalf("postings check did not rebuild on data_version change: same=%v rebuilds=%d", idx2 == idx1, store.rebuilds.Load())
	}

	freshRoot := t.TempDir()
	wantIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), freshRoot, chunker, "test-model", "old_only_term new_only_term", -1)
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
	feedA, _ := onlineAnswerFixture(6)
	feedB, _ := onlineAnswerFixture(6)
	chunker := &onlineAnswerChunker{}
	rootA := t.TempDir()
	rootB := t.TempDir()
	pathA := onlineAnswerPath(rootA, "", "test-model", chunker, 8)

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

	if _, err := cache.Load(t.Context(), &countingEmbedder{}, feedA.onlineFeed(""), rootA, chunker, "test-model", "alpha", -1); err != nil {
		t.Fatal(err)
	}
	idxB1, err := cache.Load(t.Context(), &countingEmbedder{}, feedB.onlineFeed(""), rootB, chunker, "test-model", "alpha", -1)
	if err != nil {
		t.Fatal(err)
	}

	feedA.upsert("add0001", "Added A", "alpha store_a_only", "# Added A\n\nalpha store_a_only")
	if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feedA.onlineFeed(""), rootA, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}

	armed.Store(true)
	errCh := make(chan error, 1)
	go func() {
		idxA2, err := cache.Load(t.Context(), &countingEmbedder{}, feedA.onlineFeed(""), rootA, chunker, "test-model", "store_a_only", -1)
		if err == nil && idxA2.Len() != 7 {
			err = fmt.Errorf("store A len=%d, want 7", idxA2.Len())
		}
		errCh <- err
	}()

	<-rebuildingA

	idxB2, err := cache.Load(t.Context(), &countingEmbedder{}, feedB.onlineFeed(""), rootB, chunker, "test-model", "alpha", -1)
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
	feed, ids := onlineAnswerFixture(24)
	root := t.TempDir()
	cache := NewOnlineAnswerCache()
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Fatal(err)
		}
	})

	queries := []string{"alpha beta alpha", "foo_bar", "é κόσμος", "added_unique", "edited_unique", "deleted_unique", "ext_unique", "reset_unique", "nomatch", ""}
	assertParity := func(step string, cur *onlineAnswerFeed, seedBeforeOverCap *onlineAnswerFeed, maxInlineDelta int) {
		t.Helper()
		freshRoot := t.TempDir()
		if seedBeforeOverCap != nil {
			if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, seedBeforeOverCap.onlineFeed(""), freshRoot, DefaultChunker(), "test-model"); err != nil {
				t.Fatal(err)
			}
		}
		for _, query := range queries {
			embCached := &countingEmbedder{}
			gotIdx, err := cache.Load(t.Context(), embCached, cur.onlineFeed(""), root, DefaultChunker(), "test-model", query, maxInlineDelta)
			if err != nil {
				t.Fatalf("%s cached load query=%q: %v", step, query, err)
			}
			wantIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, cur.onlineFeed(""), freshRoot, DefaultChunker(), "test-model", query, maxInlineDelta)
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
				hitIDs := make([]string, 0, len(got))
				seen := map[string]bool{}
				for _, hit := range got {
					id := strings.TrimSuffix(hit.FilePath, ".md")
					if !seen[id] {
						seen[id] = true
						hitIDs = append(hitIDs, id)
					}
				}
				gotHydrated, err := gotIdx.Hydrate(hitIDs)
				if err != nil {
					t.Fatalf("%s cached hydrate: %v", step, err)
				}
				wantHydrated, err := wantIdx.Hydrate(hitIDs)
				if err != nil {
					t.Fatalf("%s fresh hydrate: %v", step, err)
				}
				if !reflect.DeepEqual(gotHydrated, wantHydrated) {
					t.Fatalf("%s hydrated mismatch query=%q k=%d\ngot=%+v\nwant=%+v", step, query, k, gotHydrated, wantHydrated)
				}
			}
		}
	}

	assertParity("initial", feed, nil, -1)

	for i := range 5 {
		id := fmt.Sprintf("add%04x", i)
		title := fmt.Sprintf("Added %d", i)
		body := fmt.Sprintf("alpha added_unique added_%d", i)
		feed.upsert(id, title, body, fmt.Sprintf("# %s\n\n%s", title, body))
	}
	assertParity("after-add", feed, nil, -1)

	for i := range 3 {
		title := fmt.Sprintf("Edited %d", i)
		body := fmt.Sprintf("edited_unique gamma %d", i)
		feed.upsert(ids[i], title, body, fmt.Sprintf("# %s\n\n%s", title, body))
	}
	assertParity("after-edit", feed, nil, -1)

	feed.upsert(ids[5], "Doomed", "deleted_unique", "# Doomed\n\ndeleted_unique")
	if err := cache.SyncCapped(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, DefaultChunker(), "test-model", -1); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids[5:11] {
		feed.remove(id)
	}
	assertParity("after-delete", feed, nil, -1)

	for i := range 4 {
		id := fmt.Sprintf("ext%04x", i)
		title := fmt.Sprintf("External %d", i)
		body := fmt.Sprintf("ext_unique alpha %d", i)
		feed.upsert(id, title, body, fmt.Sprintf("# %s\n\n%s", title, body))
	}
	if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, DefaultChunker(), "test-model"); err != nil {
		t.Fatal(err)
	}
	assertParity("after-external-sync", feed, nil, -1)

	feed.rotateEpoch("epoch-reset")
	feed.upsert("rst0001", "Reset item", "reset_unique alpha", "# Reset item\n\nreset_unique alpha")
	assertParity("after-reset", feed, nil, -1)

	beforeOverCap := newOnlineAnswerFeed(feed.epoch)
	for _, m := range feed.snapshotMembers() {
		beforeOverCap.upsert(m.ID, m.Title, m.Body, m.Text)
	}
	beforeOverCap.seq = feed.seq

	feed.remove(ids[0])
	for i := range 3 {
		id := fmt.Sprintf("cap%04x", i)
		feed.upsert(id, fmt.Sprintf("Cap %d", i), "alpha overcap", fmt.Sprintf("# Cap %d\n\nalpha overcap", i))
	}
	assertParity("after-overcap-filter", feed, beforeOverCap, 1)
}

func makeOnlineAnswerFeed(epoch string, docs map[string]string) *onlineAnswerFeed {
	feed := newOnlineAnswerFeed(epoch)
	ids := make([]string, 0, len(docs))
	for id := range docs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		feed.upsert(id, id, docs[id], docs[id])
	}
	return feed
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
	feed1 := makeOnlineAnswerFeed("epoch-1", map[string]string{
		"old0001": "# Old One\n\nalpha store_one_only first",
		"old0002": "# Old Two\n\nalpha store_one_only second",
	})
	feed2 := makeOnlineAnswerFeed("epoch-2", map[string]string{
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
		idx1, err := cache.Load(t.Context(), emb, feed1.onlineFeed(""), root, chunker, "test-model", "store_one_only", -1)
		if err != nil {
			t.Fatal(err)
		}
		if idx1.Len() != 2 {
			t.Fatalf("initial len=%d, want 2", idx1.Len())
		}

		dbPath := onlineAnswerPath(root, "", "test-model", chunker, emb.Dims())
		removeSQLiteFiles(t, dbPath)
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed2.onlineFeed(""), root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		checkEmb := &countingEmbedder{}
		idx2, err := cache.Load(t.Context(), checkEmb, feed2.onlineFeed(""), root, chunker, "test-model", "store_two_only", 0)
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
		if _, err := cache.Load(t.Context(), emb, feed1.onlineFeed(""), root, chunker, "test-model", "store_one_only", -1); err != nil {
			t.Fatal(err)
		}

		altRoot := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, feed2.onlineFeed(""), altRoot, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		dbPath := onlineAnswerPath(root, "", "test-model", chunker, emb.Dims())
		altPath := onlineAnswerPath(altRoot, "", "test-model", chunker, emb.Dims())
		for _, p := range []string{dbPath + "-wal", dbPath + "-shm"} {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
		}
		if err := os.Rename(altPath, dbPath); err != nil {
			t.Fatal(err)
		}

		checkEmb := &countingEmbedder{}
		idx2, err := cache.Load(t.Context(), checkEmb, feed2.onlineFeed(""), root, chunker, "test-model", "store_two_only", 0)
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
		if _, err := cache.Load(t.Context(), emb, feed1.onlineFeed(""), root, chunker, "test-model", "store_one_only", -1); err != nil {
			t.Fatal(err)
		}

		dbPath := onlineAnswerPath(root, "", "test-model", chunker, emb.Dims())
		removeSQLiteFiles(t, dbPath)

		idxMissing, err := cache.Load(t.Context(), &countingEmbedder{}, feed1.onlineFeed(""), root, chunker, "test-model", "store_one_only", 0)
		if err != nil {
			t.Fatal(err)
		}
		if idxMissing.Len() != 0 {
			t.Fatalf("deleted store still returned %d chunks", idxMissing.Len())
		}
		if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("over-cap load recreated deleted store: %v", err)
		}

		idxRebuilt, err := cache.Load(t.Context(), &countingEmbedder{}, feed1.onlineFeed(""), root, chunker, "test-model", "store_one_only", -1)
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
	feed, _ := onlineAnswerFixture(4)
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
		_, err := cache.Load(t.Context(), &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model", "alpha", -1)
		holderErr <- err
	}()
	<-rebuilding

	reqCtx, cancel := context.WithCancel(t.Context())
	waiterErr := make(chan error, 1)
	go func() {
		_, err := cache.Load(reqCtx, &countingEmbedder{}, feed.onlineFeed(""), root, chunker, "test-model", "alpha", -1)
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
