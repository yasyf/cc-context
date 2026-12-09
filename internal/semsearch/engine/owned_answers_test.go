package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/yasyf/cc-context/internal/semsearch/index"
)

type matchAnswerTexts map[string]string

func (s matchAnswerTexts) Text(_ context.Context, id string) (string, error) { return s[id], nil }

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

func makeMatchAnswerDoc(source matchAnswerTexts, id, text string) index.OwnedAnswerDocument {
	source[id] = text
	digest := sha256.Sum256([]byte(text))
	return index.OwnedAnswerDocument{ID: id, Path: id + ".md", TextDigest: hex.EncodeToString(digest[:])}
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
	source := matchAnswerTexts{}
	corpus := index.OwnedAnswerCorpus{Binding: "binding", Generation: "generation", Source: source}
	for _, id := range []string{"aaaaaaa", "bbbbbbb", "ccccccc"} {
		corpus.Documents = append(corpus.Documents, makeMatchAnswerDoc(source, id, "# Identical title\n\nalpha beta"))
	}
	root := t.TempDir()
	cache := newTestOnlineAnswerCache(t)
	got, err := MatchAnswersCached(t.Context(), cache, &matchAnswerEmbedder{}, corpus, root, "alpha", []string{"aaaaaaa"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"bbbbbbb"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("postfilter got=%v want=%v", got, want)
	}
	got, err = MatchAnswersCached(t.Context(), cache, &matchAnswerEmbedder{}, corpus, root, "alpha", []string{" AAAAAAA ", "aaaaaaa-extra", "aaaaaaa1"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"aaaaaaa", "bbbbbbb"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("literal excludes got=%v want=%v", got, want)
	}
}

func TestMatchAnswersNonPositiveKUsesExistingDefault(t *testing.T) {
	source := matchAnswerTexts{}
	corpus := index.OwnedAnswerCorpus{Binding: "default-k", Generation: "generation", Source: source}
	for _, id := range []string{"aaaaaaa", "bbbbbbb", "ccccccc", "ddddddd", "eeeeeee", "fffffff"} {
		corpus.Documents = append(corpus.Documents, makeMatchAnswerDoc(source, id, "# Identical title\n\nalpha beta\n"))
	}
	root := t.TempDir()
	cache := newTestOnlineAnswerCache(t)
	want, err := MatchAnswersCached(t.Context(), cache, &matchAnswerEmbedder{}, corpus, root, "alpha", nil, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) != 5 {
		t.Fatalf("default top-k got=%v", want)
	}
	for _, k := range []int{0, -1} {
		got, err := MatchAnswersCached(t.Context(), cache, &matchAnswerEmbedder{}, corpus, root, "alpha", nil, k)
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
	source := matchAnswerTexts{}
	coldDocs := make([]index.OwnedAnswerDocument, 0, MaxNoBuildSyncDelta+3)
	for i := range MaxNoBuildSyncDelta + 3 {
		coldDocs = append(coldDocs, makeMatchAnswerDoc(source, fmt.Sprintf("cold%03d", i), "# Title\n\nalpha beta"))
	}
	coldCorpus := index.OwnedAnswerCorpus{Binding: "cold", Generation: "gen-1", Documents: coldDocs, Source: source}
	coldRoot := t.TempDir()
	got, err := MatchAnswersNoBuildCached(t.Context(), cache, failOnEncodeEmbedder{}, coldCorpus, coldRoot, "alpha", nil, 5)
	if err != nil || len(got) != 0 {
		t.Fatalf("cold over-cap MatchAnswersNoBuildCached = (%v, %v), want (nil, nil)", got, err)
	}

	smallSource := matchAnswerTexts{}
	corpus := index.OwnedAnswerCorpus{
		Binding:    "online",
		Generation: "gen-1",
		Documents: []index.OwnedAnswerDocument{
			makeMatchAnswerDoc(smallSource, "aaaaaaa", "# Title\n\nalpha beta"),
			makeMatchAnswerDoc(smallSource, "bbbbbbb", "# Title\n\nalpha beta"),
		},
		Source: smallSource,
	}
	root := t.TempDir()

	got, err = MatchAnswersNoBuildCached(t.Context(), cache, &matchAnswerEmbedder{}, corpus, root, "alpha", nil, 5)
	if err != nil || !reflect.DeepEqual(got, []string{"aaaaaaa", "bbbbbbb"}) {
		t.Fatalf("cold inline-sync MatchAnswersNoBuildCached = (%v, %v), want [aaaaaaa bbbbbbb]", got, err)
	}

	afterAdd := index.OwnedAnswerCorpus{
		Binding:    corpus.Binding,
		Generation: "gen-2",
		Documents:  append(slices.Clone(corpus.Documents), makeMatchAnswerDoc(smallSource, "ccccccc", "# Added\n\nalpha beta")),
		Source:     smallSource,
	}
	addEmb := &matchAnswerEmbedder{}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, addEmb, afterAdd, root, "alpha", nil, 5)
	if err != nil || !reflect.DeepEqual(got, []string{"aaaaaaa", "bbbbbbb", "ccccccc"}) {
		t.Fatalf("after-add MatchAnswersNoBuildCached = (%v, %v), want [aaaaaaa bbbbbbb ccccccc]", got, err)
	}
	if len(addEmb.texts) != 2 {
		t.Fatalf("after-add encoded %d texts (%q), want 1 doc + 1 query", len(addEmb.texts), addEmb.texts)
	}

	afterDelete := index.OwnedAnswerCorpus{
		Binding:    corpus.Binding,
		Generation: "gen-3",
		Documents:  []index.OwnedAnswerDocument{afterAdd.Documents[1], afterAdd.Documents[2]},
		Source:     smallSource,
	}
	delEmb := &matchAnswerEmbedder{}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, delEmb, afterDelete, root, "alpha", nil, 5)
	if err != nil || !reflect.DeepEqual(got, []string{"bbbbbbb", "ccccccc"}) {
		t.Fatalf("after-delete MatchAnswersNoBuildCached = (%v, %v), want [bbbbbbb ccccccc]", got, err)
	}
	if !slices.Equal(delEmb.texts, []string{"alpha"}) {
		t.Fatalf("after-delete encoded %q, want only query", delEmb.texts)
	}

	movedBinding := index.OwnedAnswerCorpus{
		Binding:    "online-next",
		Generation: "gen-99",
		Documents:  afterDelete.Documents,
		Source:     smallSource,
	}
	movedEmb := &matchAnswerEmbedder{}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, movedEmb, movedBinding, root, "alpha", nil, 5)
	if err != nil || !reflect.DeepEqual(got, []string{"bbbbbbb", "ccccccc"}) {
		t.Fatalf("moved-binding MatchAnswersNoBuildCached = (%v, %v), want [bbbbbbb ccccccc]", got, err)
	}
	if !slices.Equal(movedEmb.texts, []string{"alpha"}) {
		t.Fatalf("moved-binding encoded %q, want only query", movedEmb.texts)
	}

	bulkDocs := make([]index.OwnedAnswerDocument, 0, MaxNoBuildSyncDelta+3)
	bulkDocs = append(bulkDocs, afterDelete.Documents[1])
	for i := range MaxNoBuildSyncDelta + 2 {
		bulkDocs = append(bulkDocs, makeMatchAnswerDoc(smallSource, fmt.Sprintf("bulk%03d", i), fmt.Sprintf("# Bulk %d\n\nalpha beta unique%03d", i, i)))
	}
	overCap := index.OwnedAnswerCorpus{
		Binding:    "online-next",
		Generation: "gen-100",
		Documents:  bulkDocs,
		Source:     smallSource,
	}
	overCapEmb := &matchAnswerEmbedder{}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, overCapEmb, overCap, root, "alpha", nil, 10)
	if err != nil || !reflect.DeepEqual(got, []string{"ccccccc"}) {
		t.Fatalf("warm over-cap MatchAnswersNoBuildCached = (%v, %v), want [ccccccc]", got, err)
	}
	if !slices.Equal(overCapEmb.texts, []string{"alpha"}) {
		t.Fatalf("warm over-cap encoded %q, want only query", overCapEmb.texts)
	}

	if err := SyncOwnedAnswers(t.Context(), &matchAnswerEmbedder{}, overCap, root); err != nil {
		t.Fatal(err)
	}
	afterBackfillEmb := &matchAnswerEmbedder{}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, afterBackfillEmb, overCap, root, "unique000", nil, 5)
	if err != nil || !slices.Contains(got, "bulk000") {
		t.Fatalf("after-backfill MatchAnswersNoBuildCached = (%v, %v), want bulk000", got, err)
	}
	if !slices.Equal(afterBackfillEmb.texts, []string{"unique000"}) {
		t.Fatalf("after-backfill encoded %q, want only query", afterBackfillEmb.texts)
	}

	otherFilter := index.OwnedAnswerCorpus{
		Binding:    "online-next",
		Filter:     `{"labels":["scope:other"]}`,
		Generation: "gen-101",
		Documents:  coldDocs,
		Source:     source,
	}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, failOnEncodeEmbedder{}, otherFilter, root, "alpha", nil, 5)
	if err != nil || len(got) != 0 {
		t.Fatalf("other-filter over-cap MatchAnswersNoBuildCached = (%v, %v), want (nil, nil)", got, err)
	}
}

func TestMatchAnswersSyncsEmptyAndBlankSessions(t *testing.T) {
	cache := newTestOnlineAnswerCache(t)
	source := matchAnswerTexts{}
	docs := make([]index.OwnedAnswerDocument, 0, MaxNoBuildSyncDelta)
	for i := range MaxNoBuildSyncDelta {
		docs = append(docs, makeMatchAnswerDoc(source, fmt.Sprintf("init%03d", i), fmt.Sprintf("# Answer %d\n\nalpha beta", i)))
	}
	corpus := index.OwnedAnswerCorpus{Binding: "empty-sync", Generation: "gen-1", Documents: docs, Source: source}
	root := t.TempDir()
	if err := SyncOwnedAnswers(t.Context(), &matchAnswerEmbedder{}, corpus, root); err != nil {
		t.Fatal(err)
	}

	empty := index.OwnedAnswerCorpus{Binding: "empty-sync", Generation: "gen-2", Source: source}
	got, err := MatchAnswersNoBuildCached(t.Context(), cache, failOnEncodeEmbedder{}, empty, root, "alpha", nil, 5)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty MatchAnswersNoBuildCached = (%v, %v), want (nil, nil)", got, err)
	}

	one := index.OwnedAnswerCorpus{
		Binding:    "empty-sync",
		Generation: "gen-3",
		Documents:  []index.OwnedAnswerDocument{makeMatchAnswerDoc(source, "fresh01", "# Fresh\n\nalpha fresh_only")},
		Source:     source,
	}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, &matchAnswerEmbedder{}, one, root, "fresh_only", nil, 5)
	if err != nil || !reflect.DeepEqual(got, []string{"fresh01"}) {
		t.Fatalf("post-empty add MatchAnswersNoBuildCached = (%v, %v), want [fresh01]", got, err)
	}

	two := index.OwnedAnswerCorpus{
		Binding:    "empty-sync",
		Generation: "gen-4",
		Documents:  append(slices.Clone(one.Documents), makeMatchAnswerDoc(source, "fresh02", "# Second\n\nalpha second_only")),
		Source:     source,
	}
	allExcludedEmb := &matchAnswerEmbedder{}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, allExcludedEmb, two, root, "second_only", []string{"fresh01", "fresh02"}, 5)
	if err != nil || len(got) != 0 {
		t.Fatalf("all-excluded MatchAnswersNoBuildCached = (%v, %v), want (nil, nil)", got, err)
	}
	if len(allExcludedEmb.texts) != 1 {
		t.Fatalf("all-excluded encoded %d texts (%q), want only 1 added doc", len(allExcludedEmb.texts), allExcludedEmb.texts)
	}

	blankEmb := &matchAnswerEmbedder{}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, blankEmb, one, root, "   ", nil, 5)
	if err != nil || len(got) != 0 {
		t.Fatalf("blank query MatchAnswersNoBuildCached = (%v, %v), want (nil, nil)", got, err)
	}
	if len(blankEmb.texts) != 0 {
		t.Fatalf("blank delete encoded %q, want nothing", blankEmb.texts)
	}

	verifyEmb := &matchAnswerEmbedder{}
	got, err = MatchAnswersNoBuildCached(t.Context(), cache, verifyEmb, one, root, "alpha", nil, 5)
	if err != nil || !reflect.DeepEqual(got, []string{"fresh01"}) {
		t.Fatalf("post-blank MatchAnswersNoBuildCached = (%v, %v), want [fresh01]", got, err)
	}
	if !slices.Equal(verifyEmb.texts, []string{"alpha"}) {
		t.Fatalf("post-blank encoded %q, want only query", verifyEmb.texts)
	}
}

func TestMatchAnswersCachedMatchesOneShot(t *testing.T) {
	source := matchAnswerTexts{}
	corpus := index.OwnedAnswerCorpus{
		Binding:    "cached-engine",
		Generation: "gen-1",
		Documents: []index.OwnedAnswerDocument{
			makeMatchAnswerDoc(source, "aaaaaaa", "# One\n\nalpha beta"),
			makeMatchAnswerDoc(source, "bbbbbbb", "# Two\n\nalpha gamma"),
			makeMatchAnswerDoc(source, "ccccccc", "# Three\n\ndelta epsilon"),
		},
		Source: source,
	}
	cacheRoot := t.TempDir()
	freshRoot := t.TempDir()
	cache := newTestOnlineAnswerCache(t)

	for _, query := range []string{"alpha", "gamma", "   ", "delta"} {
		got, err := MatchAnswersNoBuildCached(t.Context(), cache, &matchAnswerEmbedder{}, corpus, cacheRoot, query, []string{"aaaaaaa"}, 5)
		if err != nil {
			t.Fatal(err)
		}
		freshCache := index.NewOnlineAnswerCache()
		want, err := MatchAnswersNoBuildCached(t.Context(), freshCache, &matchAnswerEmbedder{}, corpus, freshRoot, query, []string{"aaaaaaa"}, 5)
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

	corpus.Documents = append(corpus.Documents, makeMatchAnswerDoc(source, "ddddddd", "# Four\n\nzeta_only"))
	got, err := MatchAnswersCached(t.Context(), cache, &matchAnswerEmbedder{}, corpus, cacheRoot, "zeta_only", nil, 5)
	if err != nil {
		t.Fatal(err)
	}
	freshCache := index.NewOnlineAnswerCache()
	want, err := MatchAnswersCached(t.Context(), freshCache, &matchAnswerEmbedder{}, corpus, freshRoot, "zeta_only", nil, 5)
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
