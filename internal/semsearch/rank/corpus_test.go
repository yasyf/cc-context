package rank

import (
	"reflect"
	"testing"

	"github.com/yasyf/cc-context/internal/semsearch"
)

type testAnswerCorpus struct {
	chunks   []semsearch.Chunk
	vectors  [][]float32
	bm       *BM25
	denseTop func(queryVec []float32, n int) []DenseHit
}

func (c testAnswerCorpus) Len() int                       { return len(c.chunks) }
func (c testAnswerCorpus) Chunk(i int) semsearch.Chunk    { return c.chunks[i] }
func (c testAnswerCorpus) GetScores(t []string) []float64 { return c.bm.GetScores(t) }
func (c testAnswerCorpus) DenseTop(q []float32, n int) []DenseHit {
	return c.denseTop(q, n)
}

var _ AnswerCorpus = testAnswerCorpus{}

func TestAnswersDenseTopCanonicalTieAndTruncation(t *testing.T) {
	t.Parallel()
	chunks := []semsearch.Chunk{
		mkChunk("b.go", 10, "filler zero"),
		mkChunk("a.go", 5, "filler one"),
		mkChunk("c.go", 2, "filler two"),
		mkChunk("a.go", 2, "filler three"),
		mkChunk("a.go", 2, "filler four"),
		mkChunk("d.go", 1, "filler five"),
		mkChunk("z.go", 50, "UniqueSym"),
		mkChunk("e.go", 20, "filler seven"),
		mkChunk("f.go", 30, "filler eight"),
		mkChunk("g.go", 40, "filler nine"),
	}
	vectors := [][]float32{
		{0.5, 0.5},
		{0.5, 0.5},
		{0.5, 0.5},
		{0.5, 0.5},
		{0.5, 0.5},
		{0.5, 0.5},
		{0.5, 0.5},
		{0.5, 0.5},
		{0, 1},
		{-1, 0},
	}
	queryVec := []float32{1, 0}

	source := testAnswerCorpus{
		chunks:  chunks,
		vectors: vectors,
		bm:      BuildBM25(chunks),
		denseTop: func(q []float32, n int) []DenseHit {
			if len(chunks) <= n {
				hits := make([]DenseHit, len(chunks))
				for i := range chunks {
					idx := len(chunks) - 1 - i
					hits[i] = DenseHit{Index: idx, Score: Cosine(q, vectors[idx])}
				}
				return hits
			}
			var hits []DenseHit
			for idx := len(chunks) - 1; idx >= 0; idx-- {
				sc := Cosine(q, vectors[idx])
				if sc > 0 {
					hits = append(hits, DenseHit{Index: idx, Score: sc})
				}
			}
			return hits
		},
	}

	for _, topK := range []int{1, 2, 5} {
		for _, query := range []string{"UniqueSym", "filler", "nomatch"} {
			got := Answers(query, queryVec, source, topK)
			want := Rank(query, queryVec, chunks, vectors, Options{TopK: topK})
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("Answers(%q, topK=%d) differs:\ngot  = %+v\nwant = %+v", query, topK, got, want)
			}
		}
	}

	got := Answers("UniqueSym", queryVec, source, 1)
	if len(got) != 1 || got[0].FilePath != "z.go" || got[0].SemanticScore != nil {
		t.Fatalf("Answers(UniqueSym, topK=1) = %+v, want z.go with nil SemanticScore after canonical truncation", got)
	}
}

func TestAnswersEmptyAndZeroTopKSkipDenseTop(t *testing.T) {
	t.Parallel()
	chunks := []semsearch.Chunk{
		mkChunk("a.go", 1, "alpha"),
		mkChunk("b.go", 2, "beta"),
	}
	panicDense := func([]float32, int) []DenseHit {
		panic("DenseTop must not be called")
	}

	empty := testAnswerCorpus{
		bm:       BuildBM25(nil),
		denseTop: panicDense,
	}
	if got := Answers("alpha", []float32{1, 0}, empty, 5); len(got) != 0 {
		t.Fatalf("empty corpus returned %+v, want empty", got)
	}

	nonEmpty := testAnswerCorpus{
		chunks:   chunks,
		bm:       BuildBM25(chunks),
		denseTop: panicDense,
	}
	if got := Answers("alpha", []float32{1, 0}, nonEmpty, 0); len(got) != 0 {
		t.Fatalf("topK=0 returned %+v, want empty", got)
	}
}
