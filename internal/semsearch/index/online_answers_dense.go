package index

import (
	"math"

	"github.com/yasyf/cc-context/internal/semsearch/rank"
)

const denseBoundSlack = 3e-5

type denseBound struct {
	ub  float32
	idx int
}

// DenseTop returns exact cosine hits sufficient to reproduce the top-n dense leg.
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
	if total <= n {
		hits := make([]rank.DenseHit, total)
		for i, v := range m.vectors {
			hits[i] = rank.DenseHit{Index: i, Score: rank.Cosine(queryVec, v)}
		}
		return hits
	}

	m.ensureDenseCodes()
	dims := m.denseDims
	qhat := make([]float32, dims)
	for i, x := range queryVec {
		qhat[i] = float32(float64(x) / qn)
	}

	codes := m.denseCode
	scales := m.denseSc
	errs := m.denseErr
	ubs := make([]float32, total)
	topUB := make([]denseBound, 0, n)
	for i := range total {
		off := i * dims
		ub := scales[i]*dotF32I8(qhat, codes[off:off+dims]) + errs[i] + denseBoundSlack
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
	negInf := float32(math.Inf(-1))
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
		if float64(ub) >= thr {
			cands = append(cands, denseBound{ub: ub, idx: i})
		}
	}
	for i := len(cands)/2 - 1; i >= 0; i-- {
		siftDownMaxBound(cands, i)
	}

	for len(cands) > 0 && float64(cands[0].ub) >= topScores[0] {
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

func (m *OnlineAnswerIndex) ensureDenseCodes() {
	m.denseOnce.Do(func() {
		total := len(m.vectors)
		dims := len(m.vectors[0])
		m.denseDims = dims
		m.denseCode = make([]int8, total*dims)
		m.denseSc = make([]float32, total)
		m.denseErr = make([]float32, total)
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
			code := m.denseCode[i*dims : (i+1)*dims]
			var errSq float64
			for j, x := range v {
				w := float64(x) / nv
				c := int8(max(-127, min(127, math.Round(w/sc64))))
				code[j] = c
				d := w - sc64*float64(c)
				errSq += d * d
			}
			m.denseSc[i] = sc
			m.denseErr[i] = math.Nextafter32(float32(math.Sqrt(errSq)), posInf)
		}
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

func dotF32I8(q []float32, code []int8) float32 {
	code = code[:len(q)]
	var s0, s1, s2, s3 float32
	i := 0
	for ; i+3 < len(q); i += 4 {
		q4, c4 := q[i:i+4], code[i:i+4]
		s0 += q4[0] * float32(c4[0])
		s1 += q4[1] * float32(c4[1])
		s2 += q4[2] * float32(c4[2])
		s3 += q4[3] * float32(c4[3])
	}
	for ; i < len(q); i++ {
		s0 += q[i] * float32(code[i])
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
