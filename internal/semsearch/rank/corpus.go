package rank

import "github.com/yasyf/cc-context/internal/semsearch"

// DenseHit pairs a chunk's corpus index with its exact cosine similarity to a query vector.
type DenseHit struct {
	Index int
	Score float64
}

// DenseSearcher supplies exact dense candidates for a query vector.
type DenseSearcher interface {
	// DenseTop returns distinct chunk hits whose Score equals Cosine(queryVec, vector(Index)) exactly.
	// Every omitted chunk has Cosine strictly below the n-th highest returned score, and when Len() <= n
	// every chunk is returned. Sorting the result canonically and truncating to n reproduces a full scan,
	// ties included.
	DenseTop(queryVec []float32, n int) []DenseHit
}

type corpus interface {
	Chunk(int) semsearch.Chunk
}

// AnswerCorpus exposes immutable ranking storage whose owner keeps borrowed result paths alive.
type AnswerCorpus interface {
	Len() int
	Chunk(int) semsearch.Chunk
	DenseSearcher
	BM25Scorer
}

type denseCorpus struct {
	chunks  []semsearch.Chunk
	vectors [][]float32
}

func (c denseCorpus) Len() int { return len(c.vectors) }

func (c denseCorpus) Chunk(i int) semsearch.Chunk { return c.chunks[i] }

func (c denseCorpus) Vector(i int) []float32 { return c.vectors[i] }

// Answers ranks an AnswerCorpus using its dense and BM25 scorers; result paths borrow the source's storage.
func Answers(query string, queryVec []float32, source AnswerCorpus, topK int) []semsearch.Result {
	semantic := searchDense(queryVec, source, topK*5)
	return rankCorpus(query, source, semantic, nil, Options{TopK: topK}, source)
}
