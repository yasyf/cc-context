package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/yasyf/cc-context/internal/semsearch/index"
)

type matchAnswerFeed struct {
	epoch   string
	seq     uint64
	members map[string]index.AnswerChange
	log     []struct {
		seq uint64
		id  string
	}
}

func newMatchAnswerFeed(epoch string) *matchAnswerFeed {
	return &matchAnswerFeed{epoch: epoch, members: map[string]index.AnswerChange{}}
}

func (f *matchAnswerFeed) upsert(id, title, body, text string) {
	f.seq++
	digest := sha256.Sum256([]byte(text))
	f.members[id] = index.AnswerChange{
		ID:         id,
		Member:     true,
		TextDigest: hex.EncodeToString(digest[:]),
		Title:      title,
		Body:       body,
		Text:       text,
	}
	f.log = append(f.log, struct {
		seq uint64
		id  string
	}{seq: f.seq, id: id})
}

func (f *matchAnswerFeed) remove(id string) {
	f.seq++
	delete(f.members, id)
	f.log = append(f.log, struct {
		seq uint64
		id  string
	}{seq: f.seq, id: id})
}

func (f *matchAnswerFeed) rotateEpoch(epoch string) {
	f.epoch = epoch
	f.seq = 0
	f.log = nil
}

func (f *matchAnswerFeed) AnswerChanges(_ context.Context, since index.AnswerFeedCursor) ([]index.AnswerChange, index.AnswerFeedCursor, bool, error) {
	next := index.AnswerFeedCursor{Epoch: f.epoch, Seq: f.seq}
	if since.Epoch == "" || since.Epoch != f.epoch || since.Seq > f.seq {
		out := make([]index.AnswerChange, 0, len(f.members))
		for _, m := range f.members {
			out = append(out, m)
		}
		slices.SortFunc(out, func(a, b index.AnswerChange) int { return strings.Compare(a.ID, b.ID) })
		return out, next, true, nil
	}
	if since.Seq == f.seq {
		return nil, next, false, nil
	}
	seen := map[string]bool{}
	var changes []index.AnswerChange
	for _, entry := range f.log {
		if entry.seq <= since.Seq || seen[entry.id] {
			continue
		}
		seen[entry.id] = true
		if m, ok := f.members[entry.id]; ok {
			changes = append(changes, m)
		} else {
			changes = append(changes, index.AnswerChange{ID: entry.id, Member: false})
		}
	}
	return changes, next, false, nil
}

func (f *matchAnswerFeed) feed(filter string) index.OnlineAnswerFeed {
	return index.OnlineAnswerFeed{Filter: filter, Source: f}
}

type matchAnswerEmbedder struct {
	texts []string
}

func (*matchAnswerEmbedder) Dims() int { return 2 }

func (e *matchAnswerEmbedder) Encode(_ context.Context, texts []string) ([][]float32, error) {
	e.texts = append(e.texts, texts...)
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = []float32{1, 0}
	}
	return vectors, nil
}

func answerIDs(answers []index.OnlineAnswer) []string {
	ids := make([]string, len(answers))
	for i, a := range answers {
		ids[i] = a.ID
	}
	return ids
}

func newTestOnlineAnswerCache(t *testing.T) *index.OnlineAnswerCache {
	t.Helper()
	cache := index.NewOnlineAnswerCache()
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Fatal(err)
		}
	})
	return cache
}

func TestMatchAnswersExcludesAfterChunkTopK(t *testing.T) {
	f := newMatchAnswerFeed("epoch-1")
	for _, id := range []string{"aaaaaaa", "bbbbbbb", "ccccccc"} {
		f.upsert(id, "Identical title", "alpha beta", "# Identical title\n\nalpha beta")
	}
	root := t.TempDir()
	cache := newTestOnlineAnswerCache(t)
	got, err := MatchAnswersCached(t.Context(), cache, &matchAnswerEmbedder{}, f.feed(""), root, "alpha", []string{"aaaaaaa"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"bbbbbbb"}; !reflect.DeepEqual(answerIDs(got), want) {
		t.Fatalf("postfilter got=%v want=%v", got, want)
	}
	got, err = MatchAnswersCached(t.Context(), cache, &matchAnswerEmbedder{}, f.feed(""), root, "alpha", []string{" AAAAAAA ", "aaaaaaa-extra", "aaaaaaa1"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"aaaaaaa", "bbbbbbb"}; !reflect.DeepEqual(answerIDs(got), want) {
		t.Fatalf("literal excludes got=%v want=%v", got, want)
	}
}

func TestMatchAnswersNonPositiveKUsesExistingDefault(t *testing.T) {
	f := newMatchAnswerFeed("epoch-1")
	for _, id := range []string{"aaaaaaa", "bbbbbbb", "ccccccc", "ddddddd", "eeeeeee", "fffffff"} {
		f.upsert(id, "Identical title", "alpha beta", "# Identical title\n\nalpha beta\n")
	}
	root := t.TempDir()
	cache := newTestOnlineAnswerCache(t)
	want, err := MatchAnswersCached(t.Context(), cache, &matchAnswerEmbedder{}, f.feed(""), root, "alpha", nil, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) != 5 {
		t.Fatalf("default top-k got=%v", want)
	}
	for _, k := range []int{0, -1} {
		got, err := MatchAnswersCached(t.Context(), cache, &matchAnswerEmbedder{}, f.feed(""), root, "alpha", nil, k)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("k=%d got=%v want=%v error=%v", k, got, want, err)
		}
	}
}

type failOnEncodeEmbedder struct{}

func (failOnEncodeEmbedder) Dims() int { return 2 }

func (failOnEncodeEmbedder) Encode(context.Context, []string) ([][]float32, error) {
	panic("Encode called when no online answers can be synced or ranked")
}

func TestMatchAnswersNoBuild(t *testing.T) {
	cache := newTestOnlineAnswerCache(t)
	coldFeed := newMatchAnswerFeed("cold")
	for i := range MaxNoBuildSyncDelta + 3 {
		coldFeed.upsert(fmt.Sprintf("cold%03d", i), "Title", "alpha beta", "# Title\n\nalpha beta")
	}
	coldRoot := t.TempDir()
	got, err := MatchAnswersNoBuildCached(t.Context(), cache, failOnEncodeEmbedder{}, coldFeed.feed(""), coldRoot, "alpha", nil, 5)
	if err != nil || len(got) != 0 {
		t.Fatalf("cold over-cap MatchAnswersNoBuildCached = (%v, %v), want (nil, nil)", got, err)
	}

	f := newMatchAnswerFeed("online")
	f.upsert("aaaaaaa", "Title", "alpha beta", "# Title\n\nalpha beta")
	f.upsert("bbbbbbb", "Title", "alpha beta", "# Title\n\nalpha beta")
	root := t.TempDir()

	got, err = MatchAnswersNoBuildCached(t.Context(), cache, &matchAnswerEmbedder{}, f.feed(""), root, "alpha", nil, 5)
	if err != nil || !reflect.DeepEqual(answerIDs(got), []string{"aaaaaaa", "bbbbbbb"}) {
		t.Fatalf("cold inline-sync MatchAnswersNoBuildCached = (%v, %v), want [aaaaaaa bbbbbbb]", got, err)
	}

	f.upsert("ccccccc", "Added", "alpha beta", "# Added\n\nalpha beta")
	addEmb := &matchAnswerEmbedder{}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, addEmb, f.feed(""), root, "alpha", nil, 5)
	if err != nil || !reflect.DeepEqual(answerIDs(got), []string{"aaaaaaa", "bbbbbbb", "ccccccc"}) {
		t.Fatalf("after-add MatchAnswersNoBuildCached = (%v, %v), want [aaaaaaa bbbbbbb ccccccc]", got, err)
	}
	if len(addEmb.texts) != 2 {
		t.Fatalf("after-add encoded %d texts (%q), want 1 doc + 1 query", len(addEmb.texts), addEmb.texts)
	}

	f.remove("aaaaaaa")
	delEmb := &matchAnswerEmbedder{}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, delEmb, f.feed(""), root, "alpha", nil, 5)
	if err != nil || !reflect.DeepEqual(answerIDs(got), []string{"bbbbbbb", "ccccccc"}) {
		t.Fatalf("after-delete MatchAnswersNoBuildCached = (%v, %v), want [bbbbbbb ccccccc]", got, err)
	}
	if !slices.Equal(delEmb.texts, []string{"alpha"}) {
		t.Fatalf("after-delete encoded %q, want only query", delEmb.texts)
	}

	f.rotateEpoch("online-next")
	movedEmb := &matchAnswerEmbedder{}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, movedEmb, f.feed(""), root, "alpha", nil, 5)
	if err != nil || !reflect.DeepEqual(answerIDs(got), []string{"bbbbbbb", "ccccccc"}) {
		t.Fatalf("rotated-epoch MatchAnswersNoBuildCached = (%v, %v), want [bbbbbbb ccccccc]", got, err)
	}
	if !slices.Equal(movedEmb.texts, []string{"alpha"}) {
		t.Fatalf("rotated-epoch encoded %q, want only query", movedEmb.texts)
	}

	f.remove("bbbbbbb")
	for i := range MaxNoBuildSyncDelta + 2 {
		f.upsert(fmt.Sprintf("bulk%03d", i), fmt.Sprintf("Bulk %d", i), fmt.Sprintf("alpha beta unique%03d", i), fmt.Sprintf("# Bulk %d\n\nalpha beta unique%03d", i, i))
	}
	overCapEmb := &matchAnswerEmbedder{}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, overCapEmb, f.feed(""), root, "alpha", nil, 10)
	if err != nil || !reflect.DeepEqual(answerIDs(got), []string{"ccccccc"}) {
		t.Fatalf("warm over-cap MatchAnswersNoBuildCached = (%v, %v), want [ccccccc]", got, err)
	}
	if !slices.Equal(overCapEmb.texts, []string{"alpha"}) {
		t.Fatalf("warm over-cap encoded %q, want only query", overCapEmb.texts)
	}

	if err := SyncOwnedAnswers(t.Context(), &matchAnswerEmbedder{}, f.feed(""), root); err != nil {
		t.Fatal(err)
	}
	afterBackfillEmb := &matchAnswerEmbedder{}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, afterBackfillEmb, f.feed(""), root, "unique000", nil, 5)
	if err != nil || !slices.Contains(answerIDs(got), "bulk000") {
		t.Fatalf("after-backfill MatchAnswersNoBuildCached = (%v, %v), want bulk000", got, err)
	}
	if !slices.Equal(afterBackfillEmb.texts, []string{"unique000"}) {
		t.Fatalf("after-backfill encoded %q, want only query", afterBackfillEmb.texts)
	}

	got, err = MatchAnswersNoBuildCached(t.Context(), cache, failOnEncodeEmbedder{}, coldFeed.feed(`{"labels":["scope:other"]}`), root, "alpha", nil, 5)
	if err != nil || len(got) != 0 {
		t.Fatalf("other-filter over-cap MatchAnswersNoBuildCached = (%v, %v), want (nil, nil)", got, err)
	}
}

func TestMatchAnswersSyncsEmptyAndBlankSessions(t *testing.T) {
	cache := newTestOnlineAnswerCache(t)
	f := newMatchAnswerFeed("empty-sync")
	for i := range MaxNoBuildSyncDelta {
		f.upsert(fmt.Sprintf("init%03d", i), fmt.Sprintf("Answer %d", i), "alpha beta", fmt.Sprintf("# Answer %d\n\nalpha beta", i))
	}
	root := t.TempDir()
	if err := SyncOwnedAnswers(t.Context(), &matchAnswerEmbedder{}, f.feed(""), root); err != nil {
		t.Fatal(err)
	}

	for i := range MaxNoBuildSyncDelta {
		f.remove(fmt.Sprintf("init%03d", i))
	}
	got, err := MatchAnswersNoBuildCached(t.Context(), cache, failOnEncodeEmbedder{}, f.feed(""), root, "alpha", nil, 5)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty MatchAnswersNoBuildCached = (%v, %v), want (nil, nil)", got, err)
	}

	f.upsert("fresh01", "Fresh", "alpha fresh_only", "# Fresh\n\nalpha fresh_only")
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, &matchAnswerEmbedder{}, f.feed(""), root, "fresh_only", nil, 5)
	if err != nil || !reflect.DeepEqual(answerIDs(got), []string{"fresh01"}) {
		t.Fatalf("post-empty add MatchAnswersNoBuildCached = (%v, %v), want [fresh01]", got, err)
	}

	f.upsert("fresh02", "Second", "alpha second_only", "# Second\n\nalpha second_only")
	allExcludedEmb := &matchAnswerEmbedder{}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, allExcludedEmb, f.feed(""), root, "second_only", []string{"fresh01", "fresh02"}, 5)
	if err != nil || len(got) != 0 {
		t.Fatalf("all-excluded MatchAnswersNoBuildCached = (%v, %v), want (nil, nil)", got, err)
	}
	if len(allExcludedEmb.texts) != 1 {
		t.Fatalf("all-excluded encoded %d texts (%q), want only 1 added doc", len(allExcludedEmb.texts), allExcludedEmb.texts)
	}

	f.remove("fresh02")
	blankEmb := &matchAnswerEmbedder{}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, blankEmb, f.feed(""), root, "   ", nil, 5)
	if err != nil || len(got) != 0 {
		t.Fatalf("blank query MatchAnswersNoBuildCached = (%v, %v), want (nil, nil)", got, err)
	}
	if len(blankEmb.texts) != 0 {
		t.Fatalf("blank delete encoded %q, want nothing", blankEmb.texts)
	}

	verifyEmb := &matchAnswerEmbedder{}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, verifyEmb, f.feed(""), root, "alpha", nil, 5)
	if err != nil || !reflect.DeepEqual(answerIDs(got), []string{"fresh01"}) {
		t.Fatalf("post-blank MatchAnswersNoBuildCached = (%v, %v), want [fresh01]", got, err)
	}
	if !slices.Equal(verifyEmb.texts, []string{"alpha"}) {
		t.Fatalf("post-blank encoded %q, want only query", verifyEmb.texts)
	}
}

func TestMatchAnswersCachedMatchesOneShot(t *testing.T) {
	f := newMatchAnswerFeed("cached-engine")
	f.upsert("aaaaaaa", "One", "alpha beta", "# One\n\nalpha beta")
	f.upsert("bbbbbbb", "Two", "alpha gamma", "# Two\n\nalpha gamma")
	f.upsert("ccccccc", "Three", "delta epsilon", "# Three\n\ndelta epsilon")
	cacheRoot := t.TempDir()
	freshRoot := t.TempDir()
	cache := newTestOnlineAnswerCache(t)

	for _, query := range []string{"alpha", "gamma", "   ", "delta"} {
		got, err := MatchAnswersNoBuildCached(t.Context(), cache, &matchAnswerEmbedder{}, f.feed(""), cacheRoot, query, []string{"aaaaaaa"}, 5)
		if err != nil {
			t.Fatal(err)
		}
		freshCache := index.NewOnlineAnswerCache()
		want, err := MatchAnswersNoBuildCached(t.Context(), freshCache, &matchAnswerEmbedder{}, f.feed(""), freshRoot, query, []string{"aaaaaaa"}, 5)
		closeErr := freshCache.Close()
		if err != nil {
			t.Fatal(err)
		}
		if closeErr != nil {
			t.Fatal(closeErr)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("query=%q cached=%v fresh=%v", query, got, want)
		}
	}

	f.upsert("ddddddd", "Four", "zeta_only", "# Four\n\nzeta_only")
	got, err := MatchAnswersCached(t.Context(), cache, &matchAnswerEmbedder{}, f.feed(""), cacheRoot, "zeta_only", nil, 5)
	if err != nil {
		t.Fatal(err)
	}
	freshCache := index.NewOnlineAnswerCache()
	want, err := MatchAnswersCached(t.Context(), freshCache, &matchAnswerEmbedder{}, f.feed(""), freshRoot, "zeta_only", nil, 5)
	closeErr := freshCache.Close()
	if err != nil {
		t.Fatal(err)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("after-add cached=%v fresh=%v", got, want)
	}
}
