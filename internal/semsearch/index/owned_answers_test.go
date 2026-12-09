package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/sync/errgroup"
	"modernc.org/sqlite"

	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/semsearch"
	"github.com/yasyf/cc-context/internal/semsearch/rank"
)

type ownedAnswerTexts struct {
	texts map[string]string
	reads atomic.Int64
	err   error
}

func (s *ownedAnswerTexts) Text(ctx context.Context, id string) (string, error) {
	s.reads.Add(1)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return s.texts[id], s.err
}

type ownedAnswerChunker struct{ calls atomic.Int64 }

func (c *ownedAnswerChunker) ID() string { return "owned-test-v1" }

func (c *ownedAnswerChunker) ChunkFile(_ context.Context, path, _, text string) []semsearch.Chunk {
	c.calls.Add(1)
	return []semsearch.Chunk{{Path: path, StartLine: 1, EndLine: 3, Content: text}}
}

func ownedAnswerFixture(n int) (OwnedAnswerCorpus, *ownedAnswerTexts) {
	source := &ownedAnswerTexts{texts: map[string]string{}}
	corpus := OwnedAnswerCorpus{Binding: "records-epoch-A", Generation: "generation-A", Source: source}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("%07x", i)
		text := fmt.Sprintf("# Answer %d\n\nalpha beta Unicode é κόσμος %d", i, i%3)
		source.texts[id] = text
		corpus.Documents = append(corpus.Documents, OwnedAnswerDocument{ID: id, Path: id + ".md", TextDigest: contentHash(text)})
	}
	slices.Reverse(corpus.Documents)
	return corpus, source
}

func loadOwnedAnswersTest(ctx context.Context, t *testing.T, emb Embedder, corpus OwnedAnswerCorpus, root string, chunker Chunker, model string) (*OwnedAnswerIndex, error) {
	t.Helper()
	idx, err := LoadOwnedAnswers(ctx, emb, corpus, root, chunker, model)
	if err == nil {
		t.Cleanup(func() {
			if err := idx.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	return idx, err
}

func TestOwnedAnswersWorkCounts(t *testing.T) {
	for _, n := range []int{32, 10000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			corpus, source := ownedAnswerFixture(n)
			chunker := &ownedAnswerChunker{}
			emb := &countingEmbedder{}
			root := t.TempDir()
			published := map[string]bool{}
			load := func(reads, chunks, texts int) {
				t.Helper()
				source.reads.Store(0)
				chunker.calls.Store(0)
				emb.encoded = 0
				idx, err := loadOwnedAnswersTest(t.Context(), t, emb, corpus, root, chunker, "test-model")
				if err != nil {
					t.Fatal(err)
				}
				if source.reads.Load() != int64(reads) || chunker.calls.Load() != int64(chunks) || emb.encoded != texts {
					t.Fatalf("reads/chunks/texts=%d/%d/%d, want %d/%d/%d", source.reads.Load(), chunker.calls.Load(), emb.encoded, reads, chunks, texts)
				}
				t.Logf("OWNED_ANSWER_WORK n=%d generation=%s canonical_text_reads=%d chunker_inputs=%d embedded_texts=%d numeric_chunks=%d vector_values=%d", n, corpus.Generation, source.reads.Load(), chunker.calls.Load(), emb.encoded, idx.Len(), idx.Len()*emb.Dims())
				if published[corpus.Generation] {
					if idx.Work.MaterializationSQLRows != 0 || idx.Work.MaterializedChunks != 0 || idx.Work.DecodedValues != 0 || idx.Work.PublishedBytes != 0 {
						t.Fatalf("warm mapping materialized data: %+v", idx.Work)
					}
				} else if idx.Work.MaterializedChunks != idx.Len() || idx.Work.DecodedValues != idx.Len()*emb.Dims() || idx.Work.MaterializationSQLRows == 0 || idx.Work.PublishedBytes == 0 {
					t.Fatalf("generation publication work missing: %+v", idx.Work)
				}
				published[corpus.Generation] = true
				files, err := filepath.Glob(filepath.Join(root, "ccx", "*", "*"))
				if err != nil {
					t.Fatal(err)
				}
				var stored int64
				for _, path := range files {
					info, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					if info.Mode().IsRegular() {
						stored += info.Size()
					}
				}
				t.Logf("OWNED_ANSWER_MATRIX_STORAGE n=%d generation=%s derived_bytes=%d", n, corpus.Generation, stored)
				t.Logf("OWNED_ANSWER_MATRIX_WORK n=%d generation=%s materialization_sql_rows=%d materialized_chunks=%d decoded_values=%d published_bytes=%d mapped_bytes=%d dense_rows=%d dense_values=%d", n, corpus.Generation, idx.Work.MaterializationSQLRows, idx.Work.MaterializedChunks, idx.Work.DecodedValues, idx.Work.PublishedBytes, idx.Work.MappedBytes, idx.Len(), idx.Len()*emb.Dims())
				for i := 0; i < idx.Len(); i++ {
					c := idx.Chunk(i)
					if c.Content != "" {
						t.Fatal("loaded index retained body content")
					}
				}
			}
			load(n, n, n)
			load(0, 0, 0)
			corpus.Generation = "body-edit"
			document := &corpus.Documents[0]
			source.texts[document.ID] += " changed"
			document.TextDigest = contentHash(source.texts[document.ID])
			load(1, 1, 1)
			corpus.Generation = "metadata-only-tip-edit"
			load(0, 0, 0)
			removed := corpus.Documents[0]
			corpus.Documents = corpus.Documents[1:]
			corpus.Generation = "delete"
			load(0, 0, 0)
			corpus.Documents = append(corpus.Documents, removed)
			corpus.Generation = "restore"
			load(0, 0, 0)
		})
	}
}

func TestOwnedAnswersExactRankParity(t *testing.T) {
	corpus, source := ownedAnswerFixture(32)
	emb := &countingEmbedder{}
	chunker := &ownedAnswerChunker{}
	chunks := make([]semsearch.Chunk, 0, len(corpus.Documents))
	documents := slices.Clone(corpus.Documents)
	slices.SortFunc(documents, func(a, b OwnedAnswerDocument) int { return strings.Compare(a.Path, b.Path) })
	vectors := make([][]float32, 0, len(documents))
	for _, doc := range documents {
		chunks = append(chunks, chunker.ChunkFile(t.Context(), doc.Path, "markdown", source.texts[doc.ID])...)
		vectors = append(vectors, detVec(source.texts[doc.ID], emb.Dims()))
	}
	root := t.TempDir()
	for _, query := range []string{"alpha beta alpha", "0000001", "é κόσμος", "nomatch", ""} {
		for _, k := range []int{1, 5, 40} {
			idx, err := loadOwnedAnswersTest(t.Context(), t, emb, corpus, root, chunker, "test-model")
			if err != nil {
				t.Fatal(err)
			}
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
}

func TestOwnedAnswersConcurrentCold(t *testing.T) {
	corpus, source := ownedAnswerFixture(32)
	chunker := &ownedAnswerChunker{}
	root := t.TempDir()
	var group errgroup.Group
	for range 2 {
		group.Go(func() error {
			_, err := loadOwnedAnswersTest(t.Context(), t, &countingEmbedder{}, corpus, root, chunker, "test-model")
			return err
		})
	}
	if err := group.Wait(); err != nil {
		t.Fatal(err)
	}
	if source.reads.Load() != 32 || chunker.calls.Load() != 32 {
		t.Fatalf("duplicate cold work: reads=%d chunks=%d", source.reads.Load(), chunker.calls.Load())
	}
}

func TestBuildOwnedAnswersConcurrentCold(t *testing.T) {
	corpus, source := ownedAnswerFixture(32)
	chunker := &ownedAnswerChunker{}
	root := t.TempDir()
	var group errgroup.Group
	for range 2 {
		group.Go(func() error {
			return BuildOwnedAnswers(t.Context(), &countingEmbedder{}, corpus, root, chunker, "test-model")
		})
	}
	if err := group.Wait(); err != nil {
		t.Fatal(err)
	}
	if source.reads.Load() != 32 || chunker.calls.Load() != 32 {
		t.Fatalf("duplicate cold build work: reads=%d chunks=%d", source.reads.Load(), chunker.calls.Load())
	}
	idx, found, err := LoadPublishedOwnedAnswers(t.Context(), corpus, root, chunker, "test-model", 8)
	if err != nil || !found {
		t.Fatalf("published generation missing after concurrent build: found=%v err=%v", found, err)
	}
	defer func() {
		if err := idx.Close(); err != nil {
			t.Error(err)
		}
	}()
	if idx.Generation != corpus.Generation || idx.TotalFiles != 32 {
		t.Fatalf("published generation=%q files=%d, want %q and 32", idx.Generation, idx.TotalFiles, corpus.Generation)
	}
}

func TestLoadPublishedOwnedAnswers(t *testing.T) {
	corpus, source := ownedAnswerFixture(32)
	chunker := &ownedAnswerChunker{}
	root := t.TempDir()
	published, err := HasPublishedOwnedAnswers(root)
	if err != nil || published {
		t.Fatalf("cold HasPublishedOwnedAnswers=(%v, %v), want (false, nil)", published, err)
	}
	idx, found, err := LoadPublishedOwnedAnswers(t.Context(), corpus, root, chunker, "test-model", 8)
	if err != nil || found || idx != nil {
		t.Fatalf("cold LoadPublishedOwnedAnswers=(%v, %v, %v), want (nil, false, nil)", idx, found, err)
	}
	if _, err := os.Stat(filepath.Join(root, "ccx")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cold LoadPublishedOwnedAnswers created cache dir: %v", err)
	}
	if err := BuildOwnedAnswers(t.Context(), &countingEmbedder{}, corpus, root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}
	published, err = HasPublishedOwnedAnswers(root)
	if err != nil || !published {
		t.Fatalf("warm HasPublishedOwnedAnswers=(%v, %v), want (true, nil)", published, err)
	}
	builtGeneration := corpus.Generation
	source.reads.Store(0)
	chunker.calls.Store(0)
	idx, found, err = LoadPublishedOwnedAnswers(t.Context(), corpus, root, chunker, "test-model", 8)
	if err != nil || !found {
		t.Fatalf("warm LoadPublishedOwnedAnswers: found=%v err=%v", found, err)
	}
	if idx.Generation != builtGeneration || idx.TotalFiles != 32 {
		t.Fatalf("warm generation=%q files=%d, want %q and 32", idx.Generation, idx.TotalFiles, builtGeneration)
	}
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}

	corpus.Generation = "generation-B"
	extraID := "0000099"
	extraText := "# Extra answer\n\nadded after build"
	source.texts[extraID] = extraText
	corpus.Documents = append(slices.Clone(corpus.Documents), OwnedAnswerDocument{ID: extraID, Path: extraID + ".md", TextDigest: contentHash(extraText)})
	idx, found, err = LoadPublishedOwnedAnswers(t.Context(), corpus, root, chunker, "test-model", 8)
	if err != nil || !found {
		t.Fatalf("stale LoadPublishedOwnedAnswers: found=%v err=%v", found, err)
	}
	defer func() {
		if err := idx.Close(); err != nil {
			t.Error(err)
		}
	}()
	if idx.Generation != builtGeneration || idx.TotalFiles != 32 {
		t.Fatalf("stale generation=%q files=%d, want %q and 32", idx.Generation, idx.TotalFiles, builtGeneration)
	}
	if source.reads.Load() != 0 || chunker.calls.Load() != 0 {
		t.Fatalf("LoadPublishedOwnedAnswers rebuilt: reads=%d chunks=%d", source.reads.Load(), chunker.calls.Load())
	}

	movedBinding := corpus
	movedBinding.Binding = "records-epoch-B"
	movedBinding.Generation = "generation-C"
	movedIdx, found, err := LoadPublishedOwnedAnswers(t.Context(), movedBinding, root, chunker, "test-model", 8)
	if err != nil || !found {
		t.Fatalf("moved-binding LoadPublishedOwnedAnswers: found=%v err=%v", found, err)
	}
	if movedIdx.Binding != "records-epoch-A" || movedIdx.Generation != builtGeneration || movedIdx.TotalFiles != 32 {
		t.Fatalf("moved-binding=(%q, %q, %d), want (%q, %q, 32)", movedIdx.Binding, movedIdx.Generation, movedIdx.TotalFiles, "records-epoch-A", builtGeneration)
	}
	if err := movedIdx.Close(); err != nil {
		t.Fatal(err)
	}
	if source.reads.Load() != 0 || chunker.calls.Load() != 0 {
		t.Fatalf("moved-binding LoadPublishedOwnedAnswers rebuilt: reads=%d chunks=%d", source.reads.Load(), chunker.calls.Load())
	}
	_, movedDir := ownedAnswerDir(root, movedBinding.Binding, movedBinding.Filter, "test-model", chunker, 8)
	if _, err := os.Stat(movedDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("moved-binding LoadPublishedOwnedAnswers created dir %s: %v", movedDir, err)
	}

	otherFilter := movedBinding
	otherFilter.Filter = `{"labels":["scope:other"]}`
	otherIdx, found, err := LoadPublishedOwnedAnswers(t.Context(), otherFilter, root, chunker, "test-model", 8)
	if err != nil || found || otherIdx != nil {
		t.Fatalf("other-filter LoadPublishedOwnedAnswers=(%v, %v, %v), want (nil, false, nil)", otherIdx, found, err)
	}

	if err := BuildOwnedAnswers(t.Context(), &countingEmbedder{}, movedBinding, root, chunker, "test-model"); err != nil {
		t.Fatal(err)
	}
	source.reads.Store(0)
	chunker.calls.Store(0)
	thirdBinding := movedBinding
	thirdBinding.Binding = "records-epoch-C"
	thirdBinding.Generation = "generation-D"
	newestIdx, found, err := LoadPublishedOwnedAnswers(t.Context(), thirdBinding, root, chunker, "test-model", 8)
	if err != nil || !found {
		t.Fatalf("newest LoadPublishedOwnedAnswers: found=%v err=%v", found, err)
	}
	if newestIdx.Binding != "records-epoch-B" || newestIdx.Generation != "generation-C" || newestIdx.TotalFiles != 33 {
		t.Fatalf("newest=(%q, %q, %d), want (%q, %q, 33)", newestIdx.Binding, newestIdx.Generation, newestIdx.TotalFiles, "records-epoch-B", "generation-C")
	}
	if err := newestIdx.Close(); err != nil {
		t.Fatal(err)
	}
	if source.reads.Load() != 0 || chunker.calls.Load() != 0 {
		t.Fatalf("newest LoadPublishedOwnedAnswers rebuilt: reads=%d chunks=%d", source.reads.Load(), chunker.calls.Load())
	}
}

func TestOwnedAnswersHeldReaderAllowsGenerationAdvance(t *testing.T) {
	corpus, _ := ownedAnswerFixture(2)
	root := t.TempDir()
	chunker := &ownedAnswerChunker{}
	if _, err := loadOwnedAnswersTest(t.Context(), t, &countingEmbedder{}, corpus, root, chunker, "model"); err != nil {
		t.Fatal(err)
	}
	paths, err := filepath.Glob(filepath.Join(root, "ccx", "*", "index.sqlite"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("cache paths=%v %v", paths, err)
	}
	db, err := ownedAnswerDB(paths[0], "ro")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	reader, err := db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback() }()
	oldGeneration := corpus.Generation
	var documents int
	if err := reader.QueryRowContext(t.Context(), "SELECT documents FROM cut WHERE generation=?", oldGeneration).Scan(&documents); err != nil {
		t.Fatal(err)
	}
	if documents != 2 {
		t.Fatalf("old documents=%d", documents)
	}
	corpus.Generation = "metadata-advance-with-held-reader"
	if _, err := loadOwnedAnswersTest(t.Context(), t, &countingEmbedder{}, corpus, root, chunker, "model"); err != nil {
		var sqliteError *sqlite.Error
		if errors.As(err, &sqliteError) && sqliteError.Code() == 5 {
			t.Fatalf("generation advance blocked by held reader: SQLITE_BUSY (5): %v", err)
		}
		t.Fatalf("generation advance returned unexpected error: %v", err)
	}
	var advanced int
	if err := reader.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM cut WHERE generation=?", corpus.Generation).Scan(&advanced); err != nil {
		t.Fatal(err)
	}
	if advanced != 0 {
		t.Fatal("held reader changed snapshots during publication")
	}
	if err := reader.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOwnedAnswersTest(t.Context(), t, &countingEmbedder{}, corpus, root, chunker, "model"); err != nil {
		t.Fatalf("next reader did not see advanced generation: %v", err)
	}
}

func TestOwnedAnswersPublishedMainFileNeedsNoSidecars(t *testing.T) {
	corpus, source := ownedAnswerFixture(2)
	root := t.TempDir()
	chunker := &ownedAnswerChunker{}
	if _, err := loadOwnedAnswersTest(t.Context(), t, &countingEmbedder{}, corpus, root, chunker, "model"); err != nil {
		t.Fatal(err)
	}
	paths, err := filepath.Glob(filepath.Join(root, "ccx", "*", "index.sqlite"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("cache paths=%v %v", paths, err)
	}
	relative, err := filepath.Rel(root, paths[0])
	if err != nil {
		t.Fatal(err)
	}
	copyRoot := t.TempDir()
	copyPath := filepath.Join(copyRoot, relative)
	if err := os.MkdirAll(filepath.Dir(copyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copyPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	source.err = errors.New("copied cache attempted source fallback")
	source.reads.Store(0)
	if _, err := loadOwnedAnswersTest(t.Context(), t, &countingEmbedder{}, corpus, copyRoot, chunker, "model"); err != nil {
		t.Fatalf("published main file requires missing sidecar: %v", err)
	}
	if source.reads.Load() != 0 {
		t.Fatal("copied cache read canonical source")
	}
}

func TestOwnedAnswersFailureAtomicityAndCorruption(t *testing.T) {
	corpus, source := ownedAnswerFixture(2)
	root := t.TempDir()
	chunker := &ownedAnswerChunker{}
	emb := &countingEmbedder{}
	sentinel := errors.New("source failure")
	source.err = sentinel
	if _, err := loadOwnedAnswersTest(t.Context(), t, emb, corpus, root, chunker, "model"); !errors.Is(err, sentinel) {
		t.Fatalf("source failure=%v", err)
	}
	paths, err := filepath.Glob(filepath.Join(root, "ccx", "*", "index.sqlite"))
	if err != nil || len(paths) != 0 {
		t.Fatalf("partial published cache: %v %v", paths, err)
	}
	source.err = nil
	if _, err := loadOwnedAnswersTest(t.Context(), t, emb, corpus, root, chunker, "model"); err != nil {
		t.Fatal(err)
	}
	paths, err = filepath.Glob(filepath.Join(root, "ccx", "*", "index.sqlite"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("cache paths=%v %v", paths, err)
	}
	matrices, err := filepath.Glob(filepath.Join(filepath.Dir(paths[0]), "*.matrix"))
	if err != nil || len(matrices) != 1 {
		t.Fatalf("matrix paths=%v %v", matrices, err)
	}
	if err := os.Rename(matrices[0], matrices[0]+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(matrices[0], make([]byte, ownedMatrixHeader), 0o600); err != nil {
		t.Fatal(err)
	}
	source.reads.Store(0)
	if _, err := loadOwnedAnswersTest(t.Context(), t, emb, corpus, root, chunker, "model"); err == nil {
		t.Fatal("corrupt selected matrix accepted")
	}
	if source.reads.Load() != 0 {
		t.Fatal("corruption triggered a source fallback")
	}
}

func TestOwnedAnswersCancellation(t *testing.T) {
	corpus, _ := ownedAnswerFixture(2)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := loadOwnedAnswersTest(ctx, t, &countingEmbedder{}, corpus, t.TempDir(), &ownedAnswerChunker{}, "model"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation=%v", err)
	}
}

func TestOwnedAnswersSourceAndModelIdentity(t *testing.T) {
	corpus, source := ownedAnswerFixture(2)
	root := t.TempDir()
	emb := &countingEmbedder{}
	chunker := &ownedAnswerChunker{}
	for _, identity := range []struct{ binding, model string }{{"epoch-A", "model-A"}, {"epoch-B", "model-A"}, {"epoch-B", "model-B"}} {
		corpus.Binding = identity.binding
		source.reads.Store(0)
		emb.encoded = 0
		if _, err := loadOwnedAnswersTest(t.Context(), t, emb, corpus, root, chunker, identity.model); err != nil {
			t.Fatal(err)
		}
		if source.reads.Load() != 2 || emb.encoded != 2 {
			t.Fatalf("reused another identity: reads=%d texts=%d", source.reads.Load(), emb.encoded)
		}
	}
}

func TestOwnedAnswersFailedAdvanceRetainsPublishedGeneration(t *testing.T) {
	corpus, source := ownedAnswerFixture(2)
	root := t.TempDir()
	emb := &countingEmbedder{}
	chunker := &ownedAnswerChunker{}
	if _, err := loadOwnedAnswersTest(t.Context(), t, emb, corpus, root, chunker, "model"); err != nil {
		t.Fatal(err)
	}
	old := corpus
	corpus.Documents = slices.Clone(corpus.Documents)
	corpus.Generation = "failed-advance"
	corpus.Documents[0].TextDigest = contentHash("changed")
	sentinel := errors.New("changed source failure")
	source.err = sentinel
	if _, err := loadOwnedAnswersTest(t.Context(), t, emb, corpus, root, chunker, "model"); !errors.Is(err, sentinel) {
		t.Fatalf("advance error=%v", err)
	}
	source.reads.Store(0)
	emb.encoded = 0
	if _, err := loadOwnedAnswersTest(t.Context(), t, emb, old, root, chunker, "model"); err != nil {
		t.Fatal(err)
	}
	if source.reads.Load() != 0 || emb.encoded != 0 {
		t.Fatal("failed advance changed the published generation")
	}
}

func TestOwnedAnswersDefaultChunkerLegacyParity(t *testing.T) {
	corpus, source := ownedAnswerFixture(3)
	first := &corpus.Documents[0]
	source.texts[first.ID] += strings.Repeat("\n\n## Heading\n\nalpha é κόσμος text across chunk boundaries.\n", 500)
	first.TextDigest = contentHash(source.texts[first.ID])
	last := &corpus.Documents[2]
	source.texts[last.ID] = strings.Repeat("x", maxFileBytes+1)
	last.TextDigest = contentHash(source.texts[last.ID])
	repo := t.TempDir()
	for _, document := range corpus.Documents {
		if err := os.WriteFile(filepath.Join(repo, document.Path), []byte(source.texts[document.ID]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := render.WithEnv(t.Context(), "CLAUDE_PLUGIN_DATA="+t.TempDir())
	legacy, err := Load(ctx, &countingEmbedder{}, repo, []ContentType{ContentDocs}, DefaultChunker(), "model")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for _, query := range []string{"alpha alpha", "é κόσμος", "Heading", "absent"} {
		owned, err := loadOwnedAnswersTest(ctx, t, &countingEmbedder{}, corpus, root, DefaultChunker(), "model")
		if err != nil {
			t.Fatal(err)
		}
		if owned.Len() != len(legacy.Chunks) {
			t.Fatal("default chunker corpus differs from legacy")
		}
		for i, vector := range legacy.Vectors {
			if !reflect.DeepEqual(owned.Vector(i), vector) {
				t.Fatal("default chunker vector differs from legacy")
			}
		}
		for _, k := range []int{1, 5, 20} {
			vector := detVec(query, 8)
			want := rank.Rank(query, vector, legacy.Chunks, legacy.Vectors, rank.Options{TopK: k, BM25: legacy.BM25})
			got := rank.Answers(query, vector, owned, k)
			for i := range want {
				want[i].Content = ""
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("legacy rank differs query=%q k=%d", query, k)
			}
		}
	}
}
