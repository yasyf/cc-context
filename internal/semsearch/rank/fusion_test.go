package rank

import (
	"math"
	"slices"
	"testing"

	"github.com/yasyf/cc-context/internal/semsearch"
)

func TestCosine(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		a, b []float32
		want float64
	}{
		{"identical", []float32{1, 0}, []float32{1, 0}, 1.0},
		{"orthogonal", []float32{1, 0}, []float32{0, 1}, 0.0},
		{"opposite", []float32{1, 0}, []float32{-1, 0}, -1.0},
		{"45 degrees", []float32{1, 1}, []float32{1, 0}, 1.0 / math.Sqrt2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Cosine(tt.a, tt.b); !almostEqual(got, tt.want) {
				t.Errorf("Cosine(%v,%v) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

func TestRRFScores(t *testing.T) {
	t.Parallel()
	chunks := []semsearch.Chunk{
		mkChunk("a.py", 1, ""), // 0
		mkChunk("b.py", 2, ""), // 1
		mkChunk("c.py", 3, ""), // 2
	}
	// scores 0.9/0.5/0.7 → ranks c0=1, c2=2, c1=3.
	got := rrfScores([]scored{{0, 0.9}, {1, 0.5}, {2, 0.7}}, denseCorpus{chunks: chunks}.Chunk)
	want := map[int]float64{0: 1.0 / 61, 2: 1.0 / 62, 1: 1.0 / 63}
	for idx, w := range want {
		if !almostEqual(got[idx], w) {
			t.Errorf("rrf[%d] = %v, want %v", idx, got[idx], w)
		}
	}
}

func TestRRFScoresTieBrokenByStartLine(t *testing.T) {
	t.Parallel()
	chunks := []semsearch.Chunk{
		mkChunk("a.py", 2, ""), // 0
		mkChunk("b.py", 1, ""), // 1
	}
	// equal scores → tie broken by (start_line, path): c1 (line 1) ranks first.
	got := rrfScores([]scored{{0, 0.5}, {1, 0.5}}, denseCorpus{chunks: chunks}.Chunk)
	want := map[int]float64{1: 1.0 / 61, 0: 1.0 / 62}
	for idx, w := range want {
		if !almostEqual(got[idx], w) {
			t.Errorf("rrf[%d] = %v, want %v", idx, got[idx], w)
		}
	}
}

func TestRankBM25StopWords(t *testing.T) {
	t.Parallel()
	chunks := []semsearch.Chunk{
		mkChunk("wal.go", 1, "fsync the log before ack"),
		mkChunk("notes.go", 2, "one of many items after a pause"),
	}
	vectors := [][]float32{{1, 0}, {0, 1}}
	queryVec := []float32{1, 0}
	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{"plain-language query ignores stop words", "durability of writes after a crash", []string{"wal.go", "notes.go"}},
		{"symbol query matches a stop-word token", "listOf", []string{"notes.go", "wal.go"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := Rank(tt.query, queryVec, chunks, vectors, Options{TopK: 2})
			paths := make([]string, len(got))
			for i, r := range got {
				paths[i] = r.FilePath
			}
			if !slices.Equal(paths, tt.want) {
				t.Errorf("Rank(%q) order = %v, want %v", tt.query, paths, tt.want)
			}
		})
	}
}

func TestFusionAlphaBlend(t *testing.T) {
	t.Parallel()
	chunks := []semsearch.Chunk{
		mkChunk("a.py", 1, ""), // 0 — semantic only
		mkChunk("b.py", 2, ""), // 1 — both legs
		mkChunk("c.py", 3, ""), // 2 — bm25 only
	}
	// semantic leg: c0 rank1, c1 rank2. bm25 leg: c1 rank1, c2 rank2.
	normSem := rrfScores([]scored{{0, 0.9}, {1, 0.4}}, denseCorpus{chunks: chunks}.Chunk)
	normBM := rrfScores([]scored{{1, 0.9}, {2, 0.4}}, denseCorpus{chunks: chunks}.Chunk)

	const alpha = 0.5
	want := map[int]float64{
		0: alpha * (1.0 / 61),                  // semantic only
		1: alpha*(1.0/62) + (1-alpha)*(1.0/61), // both
		2: (1 - alpha) * (1.0 / 62),            // bm25 only
	}
	for idx, w := range want {
		got := alpha*normSem[idx] + (1-alpha)*normBM[idx]
		if !almostEqual(got, w) {
			t.Errorf("combined[%d] = %v, want %v", idx, got, w)
		}
	}
}
