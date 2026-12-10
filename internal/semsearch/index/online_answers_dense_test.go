package index

import (
	"cmp"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/yasyf/cc-context/internal/semsearch"
	"github.com/yasyf/cc-context/internal/semsearch/rank"
)

type testRNG uint64

func (r *testRNG) next() uint64 {
	*r += 0x9e3779b97f4a7c15
	z := uint64(*r)
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

func (r *testRNG) float64() float64 {
	return float64(r.next()>>11) * (1.0 / (1 << 53))
}

func (r *testRNG) normFloat32() float32 {
	u1 := r.float64()
	for u1 == 0 {
		u1 = r.float64()
	}
	u2 := r.float64()
	return float32(math.Sqrt(-2*math.Log(u1)) * math.Cos(2*math.Pi*u2))
}

func (r *testRNG) unitVec(dims int) []float32 {
	v := make([]float32, dims)
	for i := range v {
		v[i] = r.normFloat32()
	}
	nv := vectorNorm(v)
	if nv == 0 {
		v[0] = 1
		return v
	}
	for i := range v {
		v[i] = float32(float64(v[i]) / nv)
	}
	return v
}

func (r *testRNG) scaledVec(dims int, scale float64) []float32 {
	v := r.unitVec(dims)
	for i := range v {
		v[i] = float32(float64(v[i]) * scale)
	}
	return v
}

func makeTestChunks(n int) []semsearch.Chunk {
	chunks := make([]semsearch.Chunk, n)
	for i := range chunks {
		start := ((n - i) % 7) + 1
		chunks[i] = semsearch.Chunk{
			Path:      fmt.Sprintf("doc-%02d.md", (i*3)%11),
			StartLine: start,
			EndLine:   start + 2,
		}
	}
	return chunks
}

func canonicalDenseLeg(chunks []semsearch.Chunk, hits []rank.DenseHit, n int) []rank.DenseHit {
	if n < 1 || len(hits) == 0 {
		return nil
	}
	out := slices.Clone(hits)
	slices.SortFunc(out, func(a, b rank.DenseHit) int {
		if a.Score != b.Score {
			if a.Score > b.Score {
				return -1
			}
			return 1
		}
		ca, cb := chunks[a.Index], chunks[b.Index]
		if ca.StartLine != cb.StartLine {
			return cmp.Compare(ca.StartLine, cb.StartLine)
		}
		if ca.Path != cb.Path {
			return cmp.Compare(ca.Path, cb.Path)
		}
		return cmp.Compare(a.Index, b.Index)
	})
	if n < len(out) {
		return out[:n]
	}
	return out
}

func fullScanDenseLeg(chunks []semsearch.Chunk, vectors [][]float32, query []float32, n int) []rank.DenseHit {
	if n < 1 || len(vectors) == 0 {
		return nil
	}
	all := make([]rank.DenseHit, len(vectors))
	for i, v := range vectors {
		all[i] = rank.DenseHit{Index: i, Score: rank.Cosine(query, v)}
	}
	return canonicalDenseLeg(chunks, all, n)
}

func assertDenseTopParity(t *testing.T, idx *OnlineAnswerIndex, query []float32, n int) {
	t.Helper()
	idx.buildDenseCodes()
	raw := idx.DenseTop(query, n)
	want := fullScanDenseLeg(idx.chunks, idx.vectors, query, n)
	if n < 1 || idx.Len() == 0 {
		if len(raw) != 0 {
			t.Fatalf("DenseTop(n=%d, len=%d) returned %d hits, want 0", n, idx.Len(), len(raw))
		}
		return
	}

	seen := make([]bool, idx.Len())
	scores := make([]float64, len(raw))
	for i, h := range raw {
		if h.Index < 0 || h.Index >= idx.Len() {
			t.Fatalf("hit index %d out of range [0, %d)", h.Index, idx.Len())
		}
		if seen[h.Index] {
			t.Fatalf("duplicate hit index %d", h.Index)
		}
		seen[h.Index] = true
		exact := rank.Cosine(query, idx.vectors[h.Index])
		if h.Score != exact {
			t.Fatalf("hit[%d] score = %.17g, want exact %.17g", h.Index, h.Score, exact)
		}
		scores[i] = h.Score
	}
	if idx.Len() <= n {
		if len(raw) != idx.Len() {
			t.Fatalf("DenseTop(n=%d, len=%d) returned %d hits, want all %d", n, idx.Len(), len(raw), idx.Len())
		}
	} else {
		if len(raw) < n {
			t.Fatalf("DenseTop(n=%d, len=%d) returned %d hits, want at least %d", n, idx.Len(), len(raw), n)
		}
		slices.Sort(scores)
		nth := scores[len(scores)-n]
		for i, hit := range seen {
			if hit {
				continue
			}
			if sc := rank.Cosine(query, idx.vectors[i]); sc >= nth {
				t.Fatalf("omitted chunk %d has Cosine=%.17g >= n-th score %.17g (n=%d)", i, sc, nth, n)
			}
		}
	}

	got := canonicalDenseLeg(idx.chunks, raw, n)
	if len(got) != len(want) {
		t.Fatalf("canonical leg len = %d, want %d (n=%d)", len(got), len(want), n)
	}
	for i := range want {
		if got[i].Index != want[i].Index || got[i].Score != want[i].Score {
			t.Fatalf("leg[%d] = {%d, %.17g}, want {%d, %.17g} (n=%d)", i, got[i].Index, got[i].Score, want[i].Index, want[i].Score, n)
		}
	}
}

func TestOnlineAnswerIndexDenseTopParity(t *testing.T) {
	t.Parallel()

	t.Run("random dims 256", func(t *testing.T) {
		t.Parallel()
		rng := testRNG(101)
		const total, dims = 300, 256
		vectors := make([][]float32, total)
		for i := range vectors {
			vectors[i] = rng.unitVec(dims)
		}
		idx := &OnlineAnswerIndex{chunks: makeTestChunks(total), vectors: vectors}

		queries := make([][]float32, 6)
		queries[0] = slices.Clone(vectors[0])
		for i := 1; i < len(queries); i++ {
			queries[i] = rng.unitVec(dims)
		}
		for _, q := range queries {
			for _, n := range []int{1, 25, 50, total, total + 40} {
				assertDenseTopParity(t, idx, q, n)
			}
		}
		if pruned := idx.DenseTop(vectors[0], 1); len(pruned) >= total {
			t.Fatalf("DenseTop did not prune on exact match: visited %d of %d", len(pruned), total)
		}
	})

	t.Run("random small dims", func(t *testing.T) {
		t.Parallel()
		for _, cfg := range []struct {
			dims int
			seed uint64
		}{
			{dims: 1, seed: 201},
			{dims: 5, seed: 205},
			{dims: 8, seed: 208},
		} {
			rng := testRNG(cfg.seed)
			const total = 120
			vectors := make([][]float32, total)
			for i := range vectors {
				vectors[i] = rng.unitVec(cfg.dims)
			}
			idx := &OnlineAnswerIndex{chunks: makeTestChunks(total), vectors: vectors}
			for range 5 {
				q := rng.unitVec(cfg.dims)
				for _, n := range []int{1, 25, 50, total + 30} {
					assertDenseTopParity(t, idx, q, n)
				}
			}
		}
	})

	t.Run("duplicate vectors tying at cut", func(t *testing.T) {
		t.Parallel()
		rng := testRNG(404)
		const total, dims = 90, 256
		topVec := rng.unitVec(dims)
		rawOrth := rng.unitVec(dims)
		var dot float64
		for j := range dims {
			dot += float64(rawOrth[j]) * float64(topVec[j])
		}
		for j := range dims {
			rawOrth[j] = float32(float64(rawOrth[j]) - dot*float64(topVec[j]))
		}
		orthNorm := vectorNorm(rawOrth)
		tieVec := make([]float32, dims)
		for j := range dims {
			tieVec[j] = float32(0.6*float64(topVec[j]) + 0.8*float64(rawOrth[j])/orthNorm)
		}

		vectors := make([][]float32, total)
		for i := range total {
			switch {
			case i%9 == 0:
				vectors[i] = slices.Clone(topVec)
			case i%2 == 0 || i < 65:
				vectors[i] = slices.Clone(tieVec)
			default:
				r := rng.unitVec(dims)
				v := make([]float32, dims)
				for j := range dims {
					v[j] = float32(-0.5*float64(topVec[j]) + 0.5*float64(r[j]))
				}
				vectors[i] = v
			}
		}
		idx := &OnlineAnswerIndex{chunks: makeTestChunks(total), vectors: vectors}
		for _, n := range []int{1, 25, 50, total + 10} {
			assertDenseTopParity(t, idx, topVec, n)
		}
	})

	t.Run("all-zero chunk vectors", func(t *testing.T) {
		t.Parallel()
		rng := testRNG(505)
		const total, dims = 70, 256
		vectors := make([][]float32, total)
		for i := range vectors {
			vectors[i] = make([]float32, dims)
		}
		idx := &OnlineAnswerIndex{chunks: makeTestChunks(total), vectors: vectors}
		q := rng.unitVec(dims)
		for _, n := range []int{1, 25, 50, total + 10} {
			assertDenseTopParity(t, idx, q, n)
		}
	})

	t.Run("mixed zero and non-zero chunk vectors", func(t *testing.T) {
		t.Parallel()
		rng := testRNG(606)
		const total, dims = 80, 256
		q := rng.unitVec(dims)
		negQ := make([]float32, dims)
		for j, x := range q {
			negQ[j] = -x
		}
		vectors := make([][]float32, total)
		for i := range total {
			switch {
			case i < 30:
				vectors[i] = make([]float32, dims)
			case i < 55:
				r := rng.unitVec(dims)
				v := make([]float32, dims)
				for j := range dims {
					v[j] = float32(0.4*float64(q[j]) + 0.6*float64(r[j]))
				}
				vectors[i] = v
			default:
				r := rng.unitVec(dims)
				v := make([]float32, dims)
				for j := range dims {
					v[j] = float32(-0.4*float64(q[j]) + 0.6*float64(r[j]))
				}
				vectors[i] = v
			}
		}
		idx := &OnlineAnswerIndex{chunks: makeTestChunks(total), vectors: vectors}
		for _, query := range [][]float32{q, negQ} {
			for _, n := range []int{1, 25, 50, total + 20} {
				assertDenseTopParity(t, idx, query, n)
			}
		}
	})

	t.Run("zero query", func(t *testing.T) {
		t.Parallel()
		for _, cfg := range []struct {
			dims int
			seed uint64
		}{
			{dims: 5, seed: 705},
			{dims: 256, seed: 756},
		} {
			rng := testRNG(cfg.seed)
			const total = 80
			vectors := make([][]float32, total)
			for i := range vectors {
				vectors[i] = rng.unitVec(cfg.dims)
			}
			idx := &OnlineAnswerIndex{chunks: makeTestChunks(total), vectors: vectors}
			q := make([]float32, cfg.dims)
			for _, n := range []int{1, 25, 50, total + 20} {
				raw := idx.DenseTop(q, n)
				if len(raw) != total {
					t.Fatalf("zero query dims=%d n=%d returned %d hits, want all %d", cfg.dims, n, len(raw), total)
				}
				assertDenseTopParity(t, idx, q, n)
			}
		}
	})

	t.Run("n larger than Len and empty index", func(t *testing.T) {
		t.Parallel()
		rng := testRNG(808)
		const total, dims = 10, 256
		vectors := make([][]float32, total)
		for i := range vectors {
			vectors[i] = rng.unitVec(dims)
		}
		idx := &OnlineAnswerIndex{chunks: makeTestChunks(total), vectors: vectors}
		q := rng.unitVec(dims)
		for _, n := range []int{0, 1, total, 25, 50} {
			assertDenseTopParity(t, idx, q, n)
		}

		empty := &OnlineAnswerIndex{}
		for _, n := range []int{0, 1, 25, 50} {
			assertDenseTopParity(t, empty, q, n)
		}
	})

	t.Run("non-unit-norm vectors", func(t *testing.T) {
		t.Parallel()
		rng := testRNG(909)
		const total, dims = 120, 256
		scales := []float64{1e-20, 1e-6, 0.01, 0.5, 3.7, 1e4, 1e20}
		tieDir := rng.unitVec(dims)
		pow2Scales := []float64{0.25, 1, 16, 1024}

		vectors := make([][]float32, total)
		for i := range total {
			if i < 40 {
				v := make([]float32, dims)
				sc := pow2Scales[i%len(pow2Scales)]
				for j, x := range tieDir {
					v[j] = float32(float64(x) * sc)
				}
				vectors[i] = v
				continue
			}
			vectors[i] = rng.scaledVec(dims, scales[i%len(scales)])
		}
		idx := &OnlineAnswerIndex{chunks: makeTestChunks(total), vectors: vectors}
		for _, qScale := range []float64{1e-18, 0.005, 73, 1e18} {
			q := rng.scaledVec(dims, qScale)
			for _, n := range []int{1, 25, 50, total + 30} {
				assertDenseTopParity(t, idx, q, n)
			}
		}
		scaledTieQ := make([]float32, dims)
		for j, x := range tieDir {
			scaledTieQ[j] = float32(float64(x) * 32)
		}
		for _, n := range []int{1, 25, 50, total + 30} {
			assertDenseTopParity(t, idx, scaledTieQ, n)
		}
	})

	t.Run("residual-aligned query", func(t *testing.T) {
		t.Parallel()
		const total, dims = 80, 256
		vectors := make([][]float32, total)
		for i := range total {
			v := make([]float32, dims)
			v[0] = 1
			if i < 20 {
				for j := 1; j < dims; j++ {
					v[j] = 1e-3
				}
			} else if i < 50 {
				for j := 1; j < dims; j++ {
					v[j] = 5e-4
				}
			}
			vectors[i] = v
		}
		q := make([]float32, dims)
		for j := 1; j < dims; j++ {
			q[j] = 1
		}
		idx := &OnlineAnswerIndex{chunks: makeTestChunks(total), vectors: vectors}
		for _, n := range []int{1, 10, 25, 50, total + 10} {
			assertDenseTopParity(t, idx, q, n)
		}
	})
}

func TestOnlineAnswerIndexDenseTopConcurrent(t *testing.T) {
	t.Parallel()
	rng := testRNG(1234)
	const total, dims = 200, 256
	vectors := make([][]float32, total)
	for i := range vectors {
		vectors[i] = rng.unitVec(dims)
	}
	idx := &OnlineAnswerIndex{chunks: makeTestChunks(total), vectors: vectors}

	type queryCase struct {
		q    []float32
		n    int
		want []rank.DenseHit
	}
	ns := []int{1, 25, 50, total + 25}
	cases := make([]queryCase, 0, 8*len(ns))
	for range 8 {
		q := rng.unitVec(dims)
		for _, n := range ns {
			cases = append(cases, queryCase{
				q:    q,
				n:    n,
				want: fullScanDenseLeg(idx.chunks, idx.vectors, q, n),
			})
		}
	}

	var wg sync.WaitGroup
	wg.Go(idx.buildDenseCodes)
	for g := range 16 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for step := range len(cases) {
				tc := cases[(step+worker)%len(cases)]
				got := canonicalDenseLeg(idx.chunks, idx.DenseTop(tc.q, tc.n), tc.n)
				if len(got) != len(tc.want) {
					t.Errorf("worker %d n=%d len=%d want=%d", worker, tc.n, len(got), len(tc.want))
					return
				}
				for i := range tc.want {
					if got[i].Index != tc.want[i].Index || got[i].Score != tc.want[i].Score {
						t.Errorf("worker %d n=%d leg[%d]=%v want=%v", worker, tc.n, i, got[i], tc.want[i])
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	if idx.dense.Load() == nil {
		t.Fatal("codes were not built")
	}
}

func TestOnlineAnswerIndexDenseTopScoresExactlyUntilCodesAreBuilt(t *testing.T) {
	rng := testRNG(4321)
	const total, dims, n = 200, 256, 25
	vectors := make([][]float32, total)
	for i := range vectors {
		vectors[i] = rng.unitVec(dims)
	}
	idx := &OnlineAnswerIndex{chunks: makeTestChunks(total), vectors: vectors}
	q := rng.unitVec(dims)
	hits := idx.DenseTop(q, n)
	if len(hits) != total {
		t.Fatalf("DenseTop before codes returned %d hits, want every one of %d scored exactly", len(hits), total)
	}
	if idx.dense.Load() != nil {
		t.Fatal("DenseTop built the codes on the query path")
	}
	got, want := canonicalDenseLeg(idx.chunks, hits, n), fullScanDenseLeg(idx.chunks, idx.vectors, q, n)
	if !slices.Equal(got, want) {
		t.Fatalf("exact leg = %v, want %v", got, want)
	}
	idx.buildDenseCodes()
	if pruned := idx.DenseTop(vectors[0], 1); len(pruned) >= total {
		t.Fatalf("DenseTop after codes visited %d of %d, want it pruned", len(pruned), total)
	}
}

type fullScanAnswerCorpus struct {
	idx *OnlineAnswerIndex
}

func (c fullScanAnswerCorpus) Len() int                       { return c.idx.Len() }
func (c fullScanAnswerCorpus) Chunk(i int) semsearch.Chunk    { return c.idx.Chunk(i) }
func (c fullScanAnswerCorpus) GetScores(t []string) []float64 { return c.idx.GetScores(t) }
func (c fullScanAnswerCorpus) DenseTop(q []float32, n int) []rank.DenseHit {
	if n < 1 || c.idx.Len() == 0 {
		return nil
	}
	hits := make([]rank.DenseHit, c.idx.Len())
	for i, v := range c.idx.vectors {
		hits[i] = rank.DenseHit{Index: i, Score: rank.Cosine(q, v)}
	}
	return hits
}

var _ rank.AnswerCorpus = fullScanAnswerCorpus{}

func TestOnlineAnswersDenseEndToEndParityWithChurn(t *testing.T) {
	t.Parallel()
	embedders := []struct {
		name        string
		newEmbedder func() Embedder
	}{
		{name: "counting-8d", newEmbedder: func() Embedder { return &countingEmbedder{} }},
		{name: "dims-256d", newEmbedder: func() Embedder { return &dimsEmbedder{dims: 256} }},
	}

	for _, tc := range embedders {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			corpus, source := onlineAnswerFixture(80)
			chunker := &onlineAnswerChunker{}
			emb := tc.newEmbedder()
			root := t.TempDir()
			queries := []string{
				"alpha beta alpha",
				"0000005",
				"é κόσμος",
				"the alpha of beta",
				"churn_token",
				"readded_token",
				"nomatch",
				"",
			}

			assertParity := func(stage string) {
				t.Helper()
				chunks, vectors := inMemoryAnswerCorpus(t.Context(), corpus, source, chunker, emb.Dims())
				for _, query := range queries {
					idx, err := LoadOnlineAnswers(t.Context(), emb, corpus, root, chunker, "test-model", query, -1)
					if err != nil {
						t.Fatalf("%s query=%q: %v", stage, query, err)
					}
					if idx.Len() != len(chunks) {
						t.Fatalf("%s query=%q len=%d want=%d", stage, query, idx.Len(), len(chunks))
					}
					ref := fullScanAnswerCorpus{idx: idx}
					for _, k := range []int{1, 5, 10, 100} {
						for _, qvec := range [][]float32{detVec(query, emb.Dims()), make([]float32, emb.Dims())} {
							got := rank.Answers(query, qvec, idx, k)
							wantRef := rank.Answers(query, qvec, ref, k)
							if !reflect.DeepEqual(got, wantRef) {
								t.Fatalf("%s query=%q k=%d differs from full-scan AnswerCorpus:\ngot  = %+v\nwant = %+v", stage, query, k, got, wantRef)
							}
							wantRank := rank.Rank(query, qvec, chunks, vectors, rank.Options{TopK: k})
							for i := range wantRank {
								wantRank[i].Content = ""
							}
							if !reflect.DeepEqual(got, wantRank) {
								t.Fatalf("%s query=%q k=%d differs from rank.Rank:\ngot  = %+v\nwant = %+v", stage, query, k, got, wantRank)
							}
						}
					}
				}
			}

			assertParity("initial")

			for i := range 3 {
				doc := &corpus.Documents[i]
				text := fmt.Sprintf("# Updated %d\n\nchurn_token alpha gamma %d", i, i)
				source.texts[doc.ID] = text
				doc.TextDigest = contentHash(text)
			}
			for i := range 5 {
				id := fmt.Sprintf("add%04x", i)
				text := fmt.Sprintf("# Inserted %d\n\nchurn_token alpha beta %d", i, i)
				source.texts[id] = text
				corpus.Documents = append(corpus.Documents, OwnedAnswerDocument{
					ID:         id,
					Path:       id + ".md",
					TextDigest: contentHash(text),
				})
			}
			assertParity("after-upsert")

			deleted := slices.Clone(corpus.Documents[5:11])
			corpus.Documents = append(slices.Clone(corpus.Documents[:5]), corpus.Documents[11:]...)
			assertParity("after-delete")

			for i, doc := range deleted {
				if i >= 3 {
					text := fmt.Sprintf("# Readded %d\n\nreadded_token churn_token alpha %d", i, i)
					source.texts[doc.ID] = text
					doc.TextDigest = contentHash(text)
				}
				corpus.Documents = append(corpus.Documents, doc)
			}
			assertParity("after-readd")
		})
	}
}
