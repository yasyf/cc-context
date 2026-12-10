package index

import (
	"math"

	"github.com/yasyf/cc-context/internal/semsearch/rank"
)

const denseBoundSlack = 3e-5

type denseCodes struct {
	dims   int
	code   []int8
	scales []float32
	errs   []float32
}

type denseBound struct {
	ub  float64
	idx int
}

// DenseTop returns exact cosine hits sufficient to reproduce the top-n dense leg.
// Until the index's int8 codes are built it scores every chunk exactly, so no
// query pays for building them.
func (m *OnlineAnswerIndex) DenseTop(queryVec []float32, n int) []rank.DenseHit {
	total := len(m.vectors)
	if n < 1 || total == 0 {
		return nil
	}
	qn := vectorNorm(queryVec)
	if qn == 0 {
		hits := make([]rank.DenseHit, total)
		for i := range hits {
			hits[i] = rank.DenseHit{Index: i}
		}
		return hits
	}
	dense := m.dense.Load()
	if total <= n || dense == nil {
		hits := make([]rank.DenseHit, total)
		for i, v := range m.vectors {
			hits[i] = rank.DenseHit{Index: i, Score: rank.Cosine(queryVec, v)}
		}
		return hits
	}

	dims := dense.dims
	qhat := make([]float64, dims)
	for i, x := range queryVec {
		qhat[i] = float64(x) / qn
	}

	codes := dense.code
	scales := dense.scales
	errs := dense.errs
	ubs := make([]float64, total)
	topUB := make([]denseBound, 0, n)
	for i := range total {
		off := i * dims
		ub := float64(scales[i])*dotF64I8(qhat, codes[off:off+dims]) + float64(errs[i]) + denseBoundSlack
		ubs[i] = ub
		if len(topUB) < n {
			topUB = append(topUB, denseBound{ub: ub, idx: i})
			siftUpMinBound(topUB, len(topUB)-1)
		} else if ub > topUB[0].ub {
			topUB[0] = denseBound{ub: ub, idx: i}
			siftDownMinBound(topUB, 0)
		}
	}

	hits := make([]rank.DenseHit, n)
	topScores := make([]float64, n)
	negInf := math.Inf(-1)
	for i, item := range topUB {
		ubs[item.idx] = negInf
		sc := rank.Cosine(queryVec, m.vectors[item.idx])
		hits[i] = rank.DenseHit{Index: item.idx, Score: sc}
		topScores[i] = sc
	}
	for i := n/2 - 1; i >= 0; i-- {
		siftDownMinF64(topScores, i)
	}

	thr := topScores[0]
	var cands []denseBound
	for i, ub := range ubs {
		if ub >= thr {
			cands = append(cands, denseBound{ub: ub, idx: i})
		}
	}
	for i := len(cands)/2 - 1; i >= 0; i-- {
		siftDownMaxBound(cands, i)
	}

	for len(cands) > 0 && cands[0].ub >= topScores[0] {
		item := popMaxBound(&cands)
		sc := rank.Cosine(queryVec, m.vectors[item.idx])
		hits = append(hits, rank.DenseHit{Index: item.idx, Score: sc})
		if sc > topScores[0] {
			topScores[0] = sc
			siftDownMinF64(topScores, 0)
		}
	}
	return hits
}

func (m *OnlineAnswerIndex) buildDenseCodes() {
	m.denseOnce.Do(func() {
		total := len(m.vectors)
		if total == 0 {
			return
		}
		dims := len(m.vectors[0])
		d := &denseCodes{dims: dims, code: make([]int8, total*dims), scales: make([]float32, total), errs: make([]float32, total)}
		posInf := float32(math.Inf(1))
		for i, v := range m.vectors {
			nv := vectorNorm(v)
			if nv == 0 {
				continue
			}
			var maxAbs float64
			for _, x := range v {
				maxAbs = max(maxAbs, math.Abs(float64(x)))
			}
			sc := float32((maxAbs / nv) / 127)
			sc64 := float64(sc)
			code := d.code[i*dims : (i+1)*dims]
			var errSq float64
			for j, x := range v {
				w := float64(x) / nv
				c := int8(max(-127, min(127, math.Round(w/sc64))))
				code[j] = c
				d := w - sc64*float64(c)
				errSq += d * d
			}
			d.scales[i] = sc
			d.errs[i] = math.Nextafter32(float32(math.Sqrt(errSq)), posInf)
		}
		m.dense.Store(d)
	})
}

func vectorNorm(v []float32) float64 {
	var sum float64
	for _, x := range v {
		fx := float64(x)
		sum += fx * fx
	}
	return math.Sqrt(sum)
}

func dotF64I8(q []float64, code []int8) float64 {
	code = code[:len(q)]
	var s0, s1, s2, s3 float64
	i := 0
	for ; i+3 < len(q); i += 4 {
		q4, c4 := q[i:i+4], code[i:i+4]
		s0 += q4[0] * float64(c4[0])
		s1 += q4[1] * float64(c4[1])
		s2 += q4[2] * float64(c4[2])
		s3 += q4[3] * float64(c4[3])
	}
	for ; i < len(q); i++ {
		s0 += q[i] * float64(code[i])
	}
	return s0 + s1 + s2 + s3
}

func siftUpMinBound(h []denseBound, i int) {
	for i > 0 {
		p := (i - 1) / 2
		if h[i].ub >= h[p].ub {
			return
		}
		h[i], h[p] = h[p], h[i]
		i = p
	}
}

func siftDownMinBound(h []denseBound, i int) {
	n := len(h)
	for {
		l := 2*i + 1
		if l >= n {
			return
		}
		m := l
		if r := l + 1; r < n && h[r].ub < h[l].ub {
			m = r
		}
		if h[i].ub <= h[m].ub {
			return
		}
		h[i], h[m] = h[m], h[i]
		i = m
	}
}

func siftDownMinF64(h []float64, i int) {
	n := len(h)
	for {
		l := 2*i + 1
		if l >= n {
			return
		}
		m := l
		if r := l + 1; r < n && h[r] < h[l] {
			m = r
		}
		if h[i] <= h[m] {
			return
		}
		h[i], h[m] = h[m], h[i]
		i = m
	}
}

func siftDownMaxBound(h []denseBound, i int) {
	n := len(h)
	for {
		l := 2*i + 1
		if l >= n {
			return
		}
		m := l
		if r := l + 1; r < n && h[r].ub > h[l].ub {
			m = r
		}
		if h[i].ub >= h[m].ub {
			return
		}
		h[i], h[m] = h[m], h[i]
		i = m
	}
}

func popMaxBound(h *[]denseBound) denseBound {
	items := *h
	top := items[0]
	last := len(items) - 1
	items[0] = items[last]
	items = items[:last]
	*h = items
	if last > 0 {
		siftDownMaxBound(items, 0)
	}
	return top
}
