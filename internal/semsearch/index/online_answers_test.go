package index

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/yasyf/cc-context/internal/semsearch"
	"github.com/yasyf/cc-context/internal/semsearch/rank"
)

type onlineAnswerTexts struct {
	texts map[string]string
	reads atomic.Int64
	err   error
}

func (s *onlineAnswerTexts) Text(ctx context.Context, id string) (string, error) {
	s.reads.Add(1)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return s.texts[id], s.err
}

type onlineAnswerChunker struct{ calls atomic.Int64 }

func (c *onlineAnswerChunker) ID() string { return "online-test-v1" }

func (c *onlineAnswerChunker) ChunkFile(_ context.Context, path, _, text string) []semsearch.Chunk {
	c.calls.Add(1)
	return []semsearch.Chunk{{Path: path, StartLine: 1, EndLine: 3, Content: text}}
}

type onlineAltChunker struct{}

func (onlineAltChunker) ID() string { return "online-alt-v1" }

func (onlineAltChunker) ChunkFile(_ context.Context, path, _, text string) []semsearch.Chunk {
	return []semsearch.Chunk{{Path: path, StartLine: 1, EndLine: 3, Content: text}}
}

type barrierEmbedder struct {
	dims    int
	mu      sync.Mutex
	waiting int
	target  int
	ready   chan struct{}
}

func newBarrierEmbedder(dims, target int) *barrierEmbedder {
	return &barrierEmbedder{dims: dims, target: target, ready: make(chan struct{})}
}

func (b *barrierEmbedder) Dims() int { return b.dims }

func (b *barrierEmbedder) Encode(ctx context.Context, texts []string) ([][]float32, error) {
	b.mu.Lock()
	b.waiting++
	if b.waiting == b.target {
		close(b.ready)
	}
	b.mu.Unlock()
	select {
	case <-b.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = detVec(text, b.dims)
	}
	return out, nil
}

type hookEmbedder struct {
	dims     int
	onEncode func(ctx context.Context) error
}

func (h *hookEmbedder) Dims() int { return h.dims }

func (h *hookEmbedder) Encode(ctx context.Context, texts []string) ([][]float32, error) {
	if h.onEncode != nil {
		if err := h.onEncode(ctx); err != nil {
			return nil, err
		}
	}
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = detVec(text, h.dims)
	}
	return out, nil
}

func onlineAnswerFixture(n int) (OwnedAnswerCorpus, *onlineAnswerTexts) {
	source := &onlineAnswerTexts{texts: map[string]string{}}
	corpus := OwnedAnswerCorpus{Binding: "records-epoch-A", Generation: "generation-A", Source: source}
	for i := range n {
		id := fmt.Sprintf("%07x", i)
		text := fmt.Sprintf("# Answer %d\n\nalpha beta foo_bar Unicode é κόσμος %d", i, i%3)
		source.texts[id] = text
		corpus.Documents = append(corpus.Documents, OwnedAnswerDocument{ID: id, Path: id + ".md", TextDigest: contentHash(text)})
	}
	slices.Reverse(corpus.Documents)
	return corpus, source
}

func inMemoryAnswerCorpus(ctx context.Context, corpus OwnedAnswerCorpus, source *onlineAnswerTexts, chunker Chunker, dims int) ([]semsearch.Chunk, [][]float32) {
	documents := slices.Clone(corpus.Documents)
	slices.SortFunc(documents, func(a, b OwnedAnswerDocument) int { return strings.Compare(a.Path, b.Path) })
	var chunks []semsearch.Chunk
	var vectors [][]float32
	for _, doc := range documents {
		text := source.texts[doc.ID]
		if len(text) > maxFileBytes || (len(text) < emptyFileBytes && strings.TrimSpace(text) == "") {
			continue
		}
		docChunks := chunker.ChunkFile(ctx, doc.Path, DetectLanguage(doc.Path), text)
		for _, c := range docChunks {
			chunks = append(chunks, c)
			vectors = append(vectors, detVec(c.Content, dims))
		}
	}
	return chunks, vectors
}

func TestOnlineAnswersSyncFromEmptyRankParity(t *testing.T) {
	corpus, source := onlineAnswerFixture(32)
	chunker := &onlineAnswerChunker{}
	emb := &countingEmbedder{}
	chunks, vectors := inMemoryAnswerCorpus(t.Context(), corpus, source, chunker, emb.Dims())
	root := t.TempDir()

	queries := []string{"alpha beta alpha", "0000001", "é κόσμος", "the alpha of beta", "foo_bar", "nomatch", ""}
	for _, query := range queries {
		idx, err := LoadOnlineAnswers(t.Context(), emb, corpus, root, chunker, "test-model", query, -1)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []int{1, 5, 40} {
			for _, qvec := range [][]float32{detVec(query, emb.Dims()), make([]float32, emb.Dims())} {
				want := rank.Rank(query, qvec, chunks, vectors, rank.Options{TopK: k})
				got := rank.Answers(query, qvec, idx, k)
				for i := range want {
					want[i].Content = ""
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("rank differs query=%q k=%d\ngot=%v\nwant=%v", query, k, got, want)
				}
			}
		}
	}

	files, err := filepath.Glob(filepath.Join(root, "ccx", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || !strings.HasPrefix(filepath.Base(files[0]), "answers-") || !strings.HasSuffix(files[0], ".sqlite") {
		t.Fatalf("cache files=%v, want one answers-<identity>.sqlite", files)
	}
}

func TestOnlineAnswersDefaultChunkerParityWithMultiChunkAndOversized(t *testing.T) {
	corpus, source := onlineAnswerFixture(4)
	first := &corpus.Documents[0]
	source.texts[first.ID] += strings.Repeat("\n\n## Heading\n\nalpha é κόσμος text across chunk boundaries.\n", 500)
	first.TextDigest = contentHash(source.texts[first.ID])
	last := &corpus.Documents[3]
	source.texts[last.ID] = strings.Repeat("x", maxFileBytes+1)
	last.TextDigest = contentHash(source.texts[last.ID])

	emb := &countingEmbedder{}
	chunks, vectors := inMemoryAnswerCorpus(t.Context(), corpus, source, DefaultChunker(), emb.Dims())
	root := t.TempDir()

	for _, query := range []string{"alpha alpha", "é κόσμος", "Heading", "absent"} {
		idx, err := LoadOnlineAnswers(t.Context(), emb, corpus, root, DefaultChunker(), "model", query, -1)
		if err != nil {
			t.Fatal(err)
		}
		if idx.Len() != len(chunks) {
			t.Fatalf("chunk count=%d want=%d", idx.Len(), len(chunks))
		}
		for i, vector := range vectors {
			if !reflect.DeepEqual(idx.vectors[i], vector) {
				t.Fatalf("vector %d differs", i)
			}
		}
		for _, k := range []int{1, 5, 20} {
			qvec := detVec(query, emb.Dims())
			want := rank.Rank(query, qvec, chunks, vectors, rank.Options{TopK: k})
			got := rank.Answers(query, qvec, idx, k)
			for i := range want {
				want[i].Content = ""
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("default chunker rank differs query=%q k=%d\ngot=%v\nwant=%v", query, k, got, want)
			}
		}
	}
}

func TestOnlineAnswersRepeatSyncEmbedsAndWritesNothing(t *testing.T) {
	corpus, source := onlineAnswerFixture(32)
	chunker := &onlineAnswerChunker{}
	emb := &countingEmbedder{}
	root := t.TempDir()

	if err := SyncOnlineAnswers(t.Context(), emb, corpus, root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}
	if source.reads.Load() != 32 || chunker.calls.Load() != 32 || emb.encoded != 32 {
		t.Fatalf("cold sync reads/chunks/embed=%d/%d/%d, want 32/32/32", source.reads.Load(), chunker.calls.Load(), emb.encoded)
	}

	dbPath := onlineAnswerPath(root, corpus.Filter, "test-model", chunker, emb.Dims())
	beforeInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	source.reads.Store(0)
	chunker.calls.Store(0)
	emb.encoded = 0
	if err := SyncOnlineAnswers(t.Context(), emb, corpus, root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}
	if source.reads.Load() != 0 || chunker.calls.Load() != 0 || emb.encoded != 0 {
		t.Fatalf("repeat sync reads/chunks/embed=%d/%d/%d, want 0/0/0", source.reads.Load(), chunker.calls.Load(), emb.encoded)
	}
	afterInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	afterBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) || !bytes.Equal(afterBytes, beforeBytes) {
		t.Fatalf("repeat sync modified sqlite file: mtime %v->%v", beforeInfo.ModTime(), afterInfo.ModTime())
	}

	dsn, err := onlineAnswerDSN(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	locker, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = locker.Close() }()
	conn, err := locker.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `BEGIN IMMEDIATE`); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	syncErr := SyncOnlineAnswers(ctx, emb, corpus, root, chunker, "test-model")
	_, _ = conn.ExecContext(t.Context(), `ROLLBACK`)
	_ = conn.Close()
	_ = locker.Close()
	if syncErr != nil {
		t.Fatalf("repeat sync failed while write lock was held: %v", syncErr)
	}
}

func TestOnlineAnswersEditReembedsOnlyChangedAndMatchesFresh(t *testing.T) {
	corpus, source := onlineAnswerFixture(32)
	target := &corpus.Documents[0]
	source.texts[target.ID] = "# Target\n\noldtoken_only alpha beta\n" + strings.Repeat("\n## Section\n\nrepeated paragraph for multi chunk edit.\n", 80)
	target.TextDigest = contentHash(source.texts[target.ID])

	emb := &countingEmbedder{}
	root := t.TempDir()
	if err := SyncOnlineAnswers(t.Context(), emb, corpus, root, DefaultChunker(), "test-model"); err != nil {
		t.Fatal(err)
	}

	editedText := "# Target updated\n\nnewtoken_only alpha gamma\n"
	source.texts[target.ID] = editedText
	target.TextDigest = contentHash(editedText)
	wantChunks := len(DefaultChunker().ChunkFile(t.Context(), target.Path, DetectLanguage(target.Path), editedText))

	source.reads.Store(0)
	emb.encoded = 0
	if err := SyncOnlineAnswers(t.Context(), emb, corpus, root, DefaultChunker(), "test-model"); err != nil {
		t.Fatal(err)
	}
	if source.reads.Load() != 1 || emb.encoded != wantChunks {
		t.Fatalf("edit sync reads/embed=%d/%d, want 1/%d", source.reads.Load(), emb.encoded, wantChunks)
	}

	freshRoot := t.TempDir()
	if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, corpus, freshRoot, DefaultChunker(), "test-model"); err != nil {
		t.Fatal(err)
	}

	for _, query := range []string{"oldtoken_only", "newtoken_only", "alpha beta", "0000001", ""} {
		gotIdx, err := LoadOnlineAnswers(t.Context(), emb, corpus, root, DefaultChunker(), "test-model", query, -1)
		if err != nil {
			t.Fatal(err)
		}
		wantIdx, err := LoadOnlineAnswers(t.Context(), emb, corpus, freshRoot, DefaultChunker(), "test-model", query, -1)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []int{1, 5, 40} {
			qvec := detVec(query, emb.Dims())
			got := rank.Answers(query, qvec, gotIdx, k)
			want := rank.Answers(query, qvec, wantIdx, k)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("edited store differs from fresh query=%q k=%d\ngot=%v\nwant=%v", query, k, got, want)
			}
		}
	}
}

func TestOnlineAnswersDeleteDisappearsAndMatchesFresh(t *testing.T) {
	corpus, source := onlineAnswerFixture(32)
	removedDocs := slices.Clone(corpus.Documents[:5])
	source.texts[removedDocs[0].ID] = "# Removed\n\nremoved_only_token unique_deleted_term"
	corpus.Documents[0].TextDigest = contentHash(source.texts[removedDocs[0].ID])
	removedDocs[0] = corpus.Documents[0]

	chunker := &onlineAnswerChunker{}
	emb := &countingEmbedder{}
	root := t.TempDir()
	if err := SyncOnlineAnswers(t.Context(), emb, corpus, root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}

	corpus.Documents = corpus.Documents[5:]
	source.reads.Store(0)
	chunker.calls.Store(0)
	emb.encoded = 0
	if err := SyncOnlineAnswers(t.Context(), emb, corpus, root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}
	if source.reads.Load() != 0 || chunker.calls.Load() != 0 || emb.encoded != 0 {
		t.Fatalf("delete sync reads/chunks/embed=%d/%d/%d, want 0/0/0", source.reads.Load(), chunker.calls.Load(), emb.encoded)
	}

	removedSet := map[string]bool{}
	for _, doc := range removedDocs {
		removedSet[doc.Path] = true
	}

	freshRoot := t.TempDir()
	if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, corpus, freshRoot, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}

	for _, query := range []string{"removed_only_token", "alpha beta", "0000001", ""} {
		gotIdx, err := LoadOnlineAnswers(t.Context(), emb, corpus, root, chunker, "test-model", query, -1)
		if err != nil {
			t.Fatal(err)
		}
		wantIdx, err := LoadOnlineAnswers(t.Context(), emb, corpus, freshRoot, chunker, "test-model", query, -1)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []int{1, 5, 40} {
			qvec := detVec(query, emb.Dims())
			got := rank.Answers(query, qvec, gotIdx, k)
			want := rank.Answers(query, qvec, wantIdx, k)
			for _, hit := range got {
				if removedSet[hit.FilePath] {
					t.Fatalf("removed member %s appeared in results for query=%q", hit.FilePath, query)
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("post-delete store differs from fresh query=%q k=%d\ngot=%v\nwant=%v", query, k, got, want)
			}
		}
	}
}

func TestOnlineAnswersConcurrentSyncs(t *testing.T) {
	t.Run("cold same corpus", func(t *testing.T) {
		corpus, _ := onlineAnswerFixture(32)
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()

		var group errgroup.Group
		for range 2 {
			group.Go(func() error {
				return SyncOnlineAnswers(t.Context(), &countingEmbedder{}, corpus, root, chunker, "test-model")
			})
		}
		if err := group.Wait(); err != nil {
			t.Fatal(err)
		}

		freshRoot := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, corpus, freshRoot, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		gotIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, corpus, root, chunker, "test-model", "alpha beta", -1)
		if err != nil {
			t.Fatal(err)
		}
		wantIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, corpus, freshRoot, chunker, "test-model", "alpha beta", -1)
		if err != nil {
			t.Fatal(err)
		}
		qvec := detVec("alpha beta", 8)
		if got, want := rank.Answers("alpha beta", qvec, gotIdx, 32), rank.Answers("alpha beta", qvec, wantIdx, 32); !reflect.DeepEqual(got, want) {
			t.Fatalf("concurrent cold sync rank differs:\ngot=%v\nwant=%v", got, want)
		}
	})

	t.Run("overlapping additions lose no writes", func(t *testing.T) {
		shared, source := onlineAnswerFixture(16)
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, shared, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		addDocs := func(prefix string, start int) []OwnedAnswerDocument {
			docs := make([]OwnedAnswerDocument, 0, 10)
			for i := range 10 {
				id := fmt.Sprintf("%s%05x", prefix, start+i)
				text := fmt.Sprintf("# Concurrent %s %d\n\nalpha concurrent_%s_%d", prefix, i, prefix, i)
				source.texts[id] = text
				docs = append(docs, OwnedAnswerDocument{ID: id, Path: id + ".md", TextDigest: contentHash(text)})
			}
			return docs
		}
		docsA := addDocs("aa", 0)
		docsB := addDocs("bb", 0)

		corpusA := shared
		corpusA.Documents = append(slices.Clone(shared.Documents), docsA...)
		corpusB := shared
		corpusB.Documents = append(slices.Clone(shared.Documents), docsB...)

		barrier := newBarrierEmbedder(8, 2)
		var group errgroup.Group
		group.Go(func() error {
			return SyncOnlineAnswers(t.Context(), barrier, corpusA, root, chunker, "test-model")
		})
		group.Go(func() error {
			return SyncOnlineAnswers(t.Context(), barrier, corpusB, root, chunker, "test-model")
		})
		if err := group.Wait(); err != nil {
			t.Fatal(err)
		}

		union := shared
		union.Documents = append(slices.Clone(shared.Documents), docsA...)
		union.Documents = append(union.Documents, docsB...)
		source.reads.Store(0)
		emb := &countingEmbedder{}
		idx, err := LoadOnlineAnswers(t.Context(), emb, union, root, chunker, "test-model", "alpha", -1)
		if err != nil {
			t.Fatal(err)
		}
		if source.reads.Load() != 0 || emb.encoded != 0 {
			t.Fatalf("union sync re-embedded missing writes: reads=%d embed=%d", source.reads.Load(), emb.encoded)
		}
		if idx.Len() != 36 {
			t.Fatalf("union chunk count=%d, want 36", idx.Len())
		}
	})
}

func TestOnlineAnswersMovedBindingOrGenerationEmbedsNothing(t *testing.T) {
	corpus, source := onlineAnswerFixture(32)
	chunker := &onlineAnswerChunker{}
	emb := &countingEmbedder{}
	root := t.TempDir()

	if err := SyncOnlineAnswers(t.Context(), emb, corpus, root, chunker, "model-A"); err != nil {
		t.Fatal(err)
	}

	corpus.Binding = "records-epoch-B"
	corpus.Generation = "generation-B"
	source.reads.Store(0)
	chunker.calls.Store(0)
	emb.encoded = 0
	if err := SyncOnlineAnswers(t.Context(), emb, corpus, root, chunker, "model-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOnlineAnswers(t.Context(), emb, corpus, root, chunker, "model-A", "alpha", -1); err != nil {
		t.Fatal(err)
	}
	if source.reads.Load() != 0 || chunker.calls.Load() != 0 || emb.encoded != 0 {
		t.Fatalf("moved binding/generation embedded work: reads=%d chunks=%d embed=%d", source.reads.Load(), chunker.calls.Load(), emb.encoded)
	}
	files, err := filepath.Glob(filepath.Join(root, "ccx", "answers-*.sqlite"))
	if err != nil || len(files) != 1 {
		t.Fatalf("sqlite files after binding move=%v err=%v, want 1", files, err)
	}

	for _, tc := range []struct {
		name    string
		filter  string
		model   string
		chunker Chunker
		emb     Embedder
	}{
		{name: "filter", filter: `{"labels":["scope:other"]}`, model: "model-A", chunker: chunker, emb: &countingEmbedder{}},
		{name: "model", filter: corpus.Filter, model: "model-B", chunker: chunker, emb: &countingEmbedder{}},
		{name: "chunker", filter: corpus.Filter, model: "model-A", chunker: onlineAltChunker{}, emb: &countingEmbedder{}},
		{name: "dims", filter: corpus.Filter, model: "model-A", chunker: chunker, emb: &dimsEmbedder{dims: 16}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := corpus
			next.Filter = tc.filter
			source.reads.Store(0)
			if err := SyncOnlineAnswers(t.Context(), tc.emb, next, root, tc.chunker, tc.model); err != nil {
				t.Fatal(err)
			}
			if source.reads.Load() != 32 {
				t.Fatalf("identity change %s reused another store: reads=%d", tc.name, source.reads.Load())
			}
		})
	}
}

func TestOnlineAnswersDeltaCapAndFilteredFallback(t *testing.T) {
	corpus, source := onlineAnswerFixture(33)
	chunker := &onlineAnswerChunker{}
	emb := &countingEmbedder{}
	root := t.TempDir()

	idx, err := LoadOnlineAnswers(t.Context(), emb, corpus, root, chunker, "test-model", "alpha", 32)
	if err != nil {
		t.Fatal(err)
	}
	if idx.Len() != 0 || emb.encoded != 0 || source.reads.Load() != 0 {
		t.Fatalf("cold over-cap load len=%d embed=%d reads=%d, want 0/0/0", idx.Len(), emb.encoded, source.reads.Load())
	}
	hasStore, err := HasOnlineAnswers(root)
	if err != nil || hasStore {
		t.Fatalf("cold over-cap HasOnlineAnswers=(%v, %v), want (false, nil)", hasStore, err)
	}
	if _, err := os.Stat(filepath.Join(root, "ccx")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cold over-cap created ccx dir: %v", err)
	}

	if err := SyncOnlineAnswers(t.Context(), emb, corpus, root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}
	hasStore, err = HasOnlineAnswers(root)
	if err != nil || !hasStore {
		t.Fatalf("warm HasOnlineAnswers=(%v, %v), want (true, nil)", hasStore, err)
	}

	removed := corpus.Documents[0]
	next := corpus
	next.Documents = slices.Clone(corpus.Documents[1:])
	for i := range 33 {
		id := fmt.Sprintf("f%06x", i)
		text := fmt.Sprintf("# Extra %d\n\nalpha extra_only_%d", i, i)
		source.texts[id] = text
		next.Documents = append(next.Documents, OwnedAnswerDocument{ID: id, Path: id + ".md", TextDigest: contentHash(text)})
	}

	source.reads.Store(0)
	chunker.calls.Store(0)
	emb.encoded = 0
	idx, err = LoadOnlineAnswers(t.Context(), emb, next, root, chunker, "test-model", "alpha", 32)
	if err != nil {
		t.Fatal(err)
	}
	if source.reads.Load() != 0 || chunker.calls.Load() != 0 || emb.encoded != 0 {
		t.Fatalf("over-cap load synced inline: reads=%d chunks=%d embed=%d", source.reads.Load(), chunker.calls.Load(), emb.encoded)
	}
	if idx.Len() != 32 {
		t.Fatalf("filtered fallback chunk count=%d, want 32", idx.Len())
	}
	hits := rank.Answers("alpha", detVec("alpha", emb.Dims()), idx, 40)
	for _, hit := range hits {
		if hit.FilePath == removed.Path {
			t.Fatalf("removed member %s leaked through filtered fallback", removed.Path)
		}
	}
}

func TestOnlineAnswersFailureAtomicityAndCancellation(t *testing.T) {
	corpus, source := onlineAnswerFixture(2)
	chunker := &onlineAnswerChunker{}
	emb := &countingEmbedder{}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := SyncOnlineAnswers(ctx, emb, corpus, t.TempDir(), chunker, "model"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation=%v, want context.Canceled", err)
	}

	root := t.TempDir()
	sentinel := errors.New("source failure")
	source.err = sentinel
	if err := SyncOnlineAnswers(t.Context(), emb, corpus, root, chunker, "model"); !errors.Is(err, sentinel) {
		t.Fatalf("cold source failure=%v, want sentinel", err)
	}
	if hasStore, err := HasOnlineAnswers(root); err != nil || hasStore {
		t.Fatalf("cold failure left store behind: has=%v err=%v", hasStore, err)
	}

	source.err = nil
	if err := SyncOnlineAnswers(t.Context(), emb, corpus, root, chunker, "model"); err != nil {
		t.Fatal(err)
	}

	edited := corpus
	edited.Documents = slices.Clone(corpus.Documents)
	edited.Documents[0].TextDigest = contentHash("changed text")
	source.err = sentinel
	if err := SyncOnlineAnswers(t.Context(), emb, edited, root, chunker, "model"); !errors.Is(err, sentinel) {
		t.Fatalf("incremental failure=%v, want sentinel", err)
	}

	source.err = nil
	source.reads.Store(0)
	emb.encoded = 0
	idx, err := LoadOnlineAnswers(t.Context(), emb, corpus, root, chunker, "model", "alpha", -1)
	if err != nil {
		t.Fatal(err)
	}
	if source.reads.Load() != 0 || emb.encoded != 0 || idx.Len() != 2 {
		t.Fatalf("failed edit corrupted existing store: reads=%d embed=%d len=%d", source.reads.Load(), emb.encoded, idx.Len())
	}
}

func TestOnlineAnswersStaleSyncDoesNotOverwriteNewerWrite(t *testing.T) {
	t.Run("edit vs newer edit", func(t *testing.T) {
		corpusV0, sourceV0 := onlineAnswerFixture(2)
		targetID := corpusV0.Documents[0].ID
		sourceV0.texts[targetID] = "# Target\n\nversion0_only alpha"
		corpusV0.Documents[0].TextDigest = contentHash(sourceV0.texts[targetID])

		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, corpusV0, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		sourceV1 := &onlineAnswerTexts{texts: map[string]string{
			targetID:                 "# Target\n\nversion1_only alpha",
			corpusV0.Documents[1].ID: sourceV0.texts[corpusV0.Documents[1].ID],
		}}
		corpusV1 := OwnedAnswerCorpus{
			Binding:    corpusV0.Binding,
			Generation: "generation-v1",
			Documents: []OwnedAnswerDocument{
				{ID: targetID, Path: targetID + ".md", TextDigest: contentHash(sourceV1.texts[targetID])},
				corpusV0.Documents[1],
			},
			Source: sourceV1,
		}

		sourceV2 := &onlineAnswerTexts{texts: map[string]string{
			targetID:                 "# Target\n\nversion2_only alpha",
			corpusV0.Documents[1].ID: sourceV0.texts[corpusV0.Documents[1].ID],
		}}
		corpusV2 := OwnedAnswerCorpus{
			Binding:    corpusV0.Binding,
			Generation: "generation-v2",
			Documents: []OwnedAnswerDocument{
				{ID: targetID, Path: targetID + ".md", TextDigest: contentHash(sourceV2.texts[targetID])},
				corpusV0.Documents[1],
			},
			Source: sourceV2,
		}

		hookCalled := false
		embA := &hookEmbedder{
			dims: 8,
			onEncode: func(ctx context.Context) error {
				hookCalled = true
				return SyncOnlineAnswers(ctx, &countingEmbedder{}, corpusV2, root, chunker, "test-model")
			},
		}
		if err := SyncOnlineAnswers(t.Context(), embA, corpusV1, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		if !hookCalled {
			t.Fatal("stale sync did not invoke embed hook")
		}

		dbPath := onlineAnswerPath(root, corpusV0.Filter, "test-model", chunker, 8)
		store, err := openOnlineAnswers(t.Context(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := store.readDocs(t.Context())
		if closeErr := store.close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil {
			t.Fatal(err)
		}
		if got, want := stored[targetID].digest, corpusV2.Documents[0].TextDigest; got != want {
			t.Fatalf("stored digest=%s, want v2 digest %s", got, want)
		}

		checkEmb := &countingEmbedder{}
		sourceV2.reads.Store(0)
		gotIdx, err := LoadOnlineAnswers(t.Context(), checkEmb, corpusV2, root, chunker, "test-model", "version2_only", -1)
		if err != nil {
			t.Fatal(err)
		}
		if checkEmb.encoded != 0 || sourceV2.reads.Load() != 0 {
			t.Fatalf("v2 load re-embedded after stale sync: embed=%d reads=%d", checkEmb.encoded, sourceV2.reads.Load())
		}
		freshRoot := t.TempDir()
		wantIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, corpusV2, freshRoot, chunker, "test-model", "version2_only", -1)
		if err != nil {
			t.Fatal(err)
		}
		qvec := detVec("version2_only", 8)
		if got, want := rank.Answers("version2_only", qvec, gotIdx, 5), rank.Answers("version2_only", qvec, wantIdx, 5); !reflect.DeepEqual(got, want) {
			t.Fatalf("post-stale-sync rank differs:\ngot=%v\nwant=%v", got, want)
		}
	})

	t.Run("edit vs concurrent delete", func(t *testing.T) {
		corpusV0, sourceV0 := onlineAnswerFixture(2)
		targetID := corpusV0.Documents[0].ID
		sourceV0.texts[targetID] = "# Target\n\nversion0_only alpha"
		corpusV0.Documents[0].TextDigest = contentHash(sourceV0.texts[targetID])

		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, corpusV0, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		sourceV1 := &onlineAnswerTexts{texts: map[string]string{
			targetID:                 "# Target\n\nversion1_only alpha",
			corpusV0.Documents[1].ID: sourceV0.texts[corpusV0.Documents[1].ID],
		}}
		corpusV1 := OwnedAnswerCorpus{
			Binding:    corpusV0.Binding,
			Generation: "generation-v1",
			Documents: []OwnedAnswerDocument{
				{ID: targetID, Path: targetID + ".md", TextDigest: contentHash(sourceV1.texts[targetID])},
				corpusV0.Documents[1],
			},
			Source: sourceV1,
		}
		corpusDeleted := OwnedAnswerCorpus{
			Binding:    corpusV0.Binding,
			Generation: "generation-deleted",
			Documents:  []OwnedAnswerDocument{corpusV0.Documents[1]},
			Source:     sourceV0,
		}

		hookCalled := false
		embA := &hookEmbedder{
			dims: 8,
			onEncode: func(ctx context.Context) error {
				hookCalled = true
				return SyncOnlineAnswers(ctx, &countingEmbedder{}, corpusDeleted, root, chunker, "test-model")
			},
		}
		if err := SyncOnlineAnswers(t.Context(), embA, corpusV1, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		if !hookCalled {
			t.Fatal("stale sync did not invoke embed hook")
		}

		dbPath := onlineAnswerPath(root, corpusV0.Filter, "test-model", chunker, 8)
		store, err := openOnlineAnswers(t.Context(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := store.readDocs(t.Context())
		if closeErr := store.close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, resurrected := stored[targetID]; resurrected {
			t.Fatalf("stale sync resurrected deleted doc %s: stored=%v", targetID, stored)
		}
		if len(stored) != 1 {
			t.Fatalf("stored count=%d, want 1", len(stored))
		}

		checkEmb := &countingEmbedder{}
		sourceV0.reads.Store(0)
		gotIdx, err := LoadOnlineAnswers(t.Context(), checkEmb, corpusDeleted, root, chunker, "test-model", "alpha", -1)
		if err != nil {
			t.Fatal(err)
		}
		if checkEmb.encoded != 0 || sourceV0.reads.Load() != 0 || gotIdx.Len() != 1 {
			t.Fatalf("post-delete load embed=%d reads=%d len=%d, want 0/0/1", checkEmb.encoded, sourceV0.reads.Load(), gotIdx.Len())
		}
	})

	t.Run("insert vs newer insert", func(t *testing.T) {
		base, baseSource := onlineAnswerFixture(1)
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, base, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		newID := "new0001"
		sourceV1 := &onlineAnswerTexts{texts: map[string]string{
			base.Documents[0].ID: baseSource.texts[base.Documents[0].ID],
			newID:                "# New\n\ninsert_v1 alpha",
		}}
		corpusV1 := OwnedAnswerCorpus{
			Binding:    base.Binding,
			Generation: "generation-v1",
			Documents: []OwnedAnswerDocument{
				base.Documents[0],
				{ID: newID, Path: newID + ".md", TextDigest: contentHash(sourceV1.texts[newID])},
			},
			Source: sourceV1,
		}

		sourceV2 := &onlineAnswerTexts{texts: map[string]string{
			base.Documents[0].ID: baseSource.texts[base.Documents[0].ID],
			newID:                "# New\n\ninsert_v2 alpha",
		}}
		corpusV2 := OwnedAnswerCorpus{
			Binding:    base.Binding,
			Generation: "generation-v2",
			Documents: []OwnedAnswerDocument{
				base.Documents[0],
				{ID: newID, Path: newID + ".md", TextDigest: contentHash(sourceV2.texts[newID])},
			},
			Source: sourceV2,
		}

		hookCalled := false
		embA := &hookEmbedder{
			dims: 8,
			onEncode: func(ctx context.Context) error {
				hookCalled = true
				return SyncOnlineAnswers(ctx, &countingEmbedder{}, corpusV2, root, chunker, "test-model")
			},
		}
		if err := SyncOnlineAnswers(t.Context(), embA, corpusV1, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}
		if !hookCalled {
			t.Fatal("stale insert did not invoke embed hook")
		}

		dbPath := onlineAnswerPath(root, base.Filter, "test-model", chunker, 8)
		store, err := openOnlineAnswers(t.Context(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := store.readDocs(t.Context())
		if closeErr := store.close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil {
			t.Fatal(err)
		}
		if got, want := stored[newID].digest, corpusV2.Documents[1].TextDigest; got != want {
			t.Fatalf("stored digest=%s, want v2 digest %s", got, want)
		}
	})
}

func TestOnlineAnswersLoadRestrictsToCallerCut(t *testing.T) {
	t.Run("concurrent insert between no-op sync and snapshot", func(t *testing.T) {
		corpusA, source := onlineAnswerFixture(2)
		chunker := &onlineAnswerChunker{}
		emb := &countingEmbedder{}
		root := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), emb, corpusA, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		extraID := "ffff001"
		source.texts[extraID] = "# Extra\n\nalpha alpha alpha beta extra_only_term"
		corpusAB := corpusA
		corpusAB.Documents = append(slices.Clone(corpusA.Documents), OwnedAnswerDocument{
			ID:         extraID,
			Path:       extraID + ".md",
			TextDigest: contentHash(source.texts[extraID]),
		})

		dbPath := onlineAnswerPath(root, corpusA.Filter, "test-model", chunker, emb.Dims())
		store, err := openAndSyncOnlineAnswers(t.Context(), emb, corpusA, dbPath, chunker, -1)
		if err != nil {
			t.Fatal(err)
		}
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, corpusAB, root, chunker, "test-model"); err != nil {
			_ = store.close()
			t.Fatal(err)
		}
		gotIdx, err := store.snapshot(t.Context(), "alpha beta", emb.Dims(), allowedOnlineDocs(corpusA.Documents))
		if closeErr := store.close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil {
			t.Fatal(err)
		}

		freshRoot := t.TempDir()
		wantIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, corpusA, freshRoot, chunker, "test-model", "alpha beta", -1)
		if err != nil {
			t.Fatal(err)
		}
		if gotIdx.Len() != wantIdx.Len() || gotIdx.TotalLength() != wantIdx.TotalLength() {
			t.Fatalf("restricted snapshot len/tokens=(%d,%d), want (%d,%d)", gotIdx.Len(), gotIdx.TotalLength(), wantIdx.Len(), wantIdx.TotalLength())
		}
		qvec := detVec("alpha beta", emb.Dims())
		if got, want := rank.Answers("alpha beta", qvec, gotIdx, 5), rank.Answers("alpha beta", qvec, wantIdx, 5); !reflect.DeepEqual(got, want) {
			t.Fatalf("restricted rank differs from fresh cut:\ngot=%v\nwant=%v", got, want)
		}
	})

	t.Run("concurrent insert during LoadOnlineAnswers sync", func(t *testing.T) {
		base, source := onlineAnswerFixture(1)
		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, base, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		idA := "aaaa001"
		source.texts[idA] = "# Cut A\n\nalpha beta"
		corpusA := base
		corpusA.Documents = append(slices.Clone(base.Documents), OwnedAnswerDocument{
			ID:         idA,
			Path:       idA + ".md",
			TextDigest: contentHash(source.texts[idA]),
		})

		idY := "yyyy001"
		source.texts[idY] = "# Concurrent Y\n\nalpha alpha alpha beta extra_only_term"
		corpusB := base
		corpusB.Documents = append(slices.Clone(base.Documents), OwnedAnswerDocument{
			ID:         idY,
			Path:       idY + ".md",
			TextDigest: contentHash(source.texts[idY]),
		})

		hookCalled := false
		embA := &hookEmbedder{
			dims: 8,
			onEncode: func(ctx context.Context) error {
				hookCalled = true
				return SyncOnlineAnswers(ctx, &countingEmbedder{}, corpusB, root, chunker, "test-model")
			},
		}
		gotIdx, err := LoadOnlineAnswers(t.Context(), embA, corpusA, root, chunker, "test-model", "alpha beta", -1)
		if err != nil {
			t.Fatal(err)
		}
		if !hookCalled {
			t.Fatal("concurrent insert hook did not run")
		}

		freshRoot := t.TempDir()
		wantIdx, err := LoadOnlineAnswers(t.Context(), &countingEmbedder{}, corpusA, freshRoot, chunker, "test-model", "alpha beta", -1)
		if err != nil {
			t.Fatal(err)
		}
		if gotIdx.Len() != wantIdx.Len() || gotIdx.TotalLength() != wantIdx.TotalLength() {
			t.Fatalf("snapshot len/tokens=(%d,%d), want (%d,%d)", gotIdx.Len(), gotIdx.TotalLength(), wantIdx.Len(), wantIdx.TotalLength())
		}
		qvec := detVec("alpha beta", 8)
		if got, want := rank.Answers("alpha beta", qvec, gotIdx, 5), rank.Answers("alpha beta", qvec, wantIdx, 5); !reflect.DeepEqual(got, want) {
			t.Fatalf("post-concurrent-insert rank differs from fresh cut:\ngot=%v\nwant=%v", got, want)
		}
	})

	t.Run("digest mismatch excluded from snapshot", func(t *testing.T) {
		corpusV0, sourceV0 := onlineAnswerFixture(2)
		targetID := corpusV0.Documents[0].ID
		keepDoc := corpusV0.Documents[1]
		sourceV0.texts[targetID] = "# Target\n\nversion0_only alpha"
		corpusV0.Documents[0].TextDigest = contentHash(sourceV0.texts[targetID])

		chunker := &onlineAnswerChunker{}
		root := t.TempDir()
		if err := SyncOnlineAnswers(t.Context(), &countingEmbedder{}, corpusV0, root, chunker, "test-model"); err != nil {
			t.Fatal(err)
		}

		sourceV1 := &onlineAnswerTexts{texts: map[string]string{
			targetID:   "# Target\n\nversion1_only alpha",
			keepDoc.ID: sourceV0.texts[keepDoc.ID],
		}}
		corpusV1 := OwnedAnswerCorpus{
			Binding:    corpusV0.Binding,
			Generation: "generation-v1",
			Documents: []OwnedAnswerDocument{
				{ID: targetID, Path: targetID + ".md", TextDigest: contentHash(sourceV1.texts[targetID])},
				keepDoc,
			},
			Source: sourceV1,
		}

		sourceV2 := &onlineAnswerTexts{texts: map[string]string{
			targetID:   "# Target\n\nversion2_only alpha",
			keepDoc.ID: sourceV0.texts[keepDoc.ID],
		}}
		corpusV2 := OwnedAnswerCorpus{
			Binding:    corpusV0.Binding,
			Generation: "generation-v2",
			Documents: []OwnedAnswerDocument{
				{ID: targetID, Path: targetID + ".md", TextDigest: contentHash(sourceV2.texts[targetID])},
				keepDoc,
			},
			Source: sourceV2,
		}

		embA := &hookEmbedder{
			dims: 8,
			onEncode: func(ctx context.Context) error {
				return SyncOnlineAnswers(ctx, &countingEmbedder{}, corpusV2, root, chunker, "test-model")
			},
		}
		gotIdx, err := LoadOnlineAnswers(t.Context(), embA, corpusV1, root, chunker, "test-model", "alpha", -1)
		if err != nil {
			t.Fatal(err)
		}
		if gotIdx.Len() != 1 || gotIdx.Chunk(0).Path != keepDoc.Path {
			t.Fatalf("digest-mismatched row leaked: len=%d first=%v want=%s", gotIdx.Len(), gotIdx.chunks, keepDoc.Path)
		}
	})
}
