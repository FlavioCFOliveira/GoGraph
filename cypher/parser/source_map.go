package parser

// sourceMap recovers the text a query wrote from positions in the text the
// parser read.
//
// The parser does not read the query as written: [rewriteShortestPath] and
// [applyNormalizers] rewrite it first — `'x'` becomes `"x"`, `a-1` becomes
// `a - 1`, `-0x1A` becomes `(-26)` — and every token position the parse tree
// carries is a position in that rewritten text. An unaliased projection item
// is named by its source text as written (openCypher TCK Return4 [4]–[6],
// Return6 [6], Graph5 [5]; rmp #3213), so the visitor maps the item's span
// back through this map.
//
// The rewrites are local edits — insertions, deletions and replacements of a
// few characters — so the two texts are aligned by a minimal edit script
// (Myers' O(ND) difference algorithm, bounded at [sourceMapMaxEdits] edits).
// A parsed span is mapped to the written text from just after the last
// written character the span's predecessor accounts for, to just before the
// first one its successor accounts for, so text the rewrites deleted or
// replaced at the span's edges belongs to the span: `NOT NOT true` (rewritten
// to `true`), `0.5` (rewritten to `.5`) and `-0x1A` (rewritten to `(-26)`) all
// come back whole. When the texts differ by more than the bound the map gives
// up and [sourceMap.text] returns "", and the caller names the column by
// rendering the expression instead.
//
// The alignment is computed on first use, so a statement with no unaliased
// non-variable projection pays nothing, and a query the rewrites left
// unchanged is sliced directly.
//
// A sourceMap belongs to one parse; it is not safe for concurrent use.
type sourceMap struct {
	orig, norm []rune
	same       bool
	built      bool
	failed     bool
	// startI[j] is the written index just after the last written character
	// accounted for by parsed characters before j; endI[j] is the written index
	// of the first written character not accounted for by parsed characters
	// before j and not deleted before parsed character j. Both have
	// len(norm)+1 entries.
	startI, endI []int
}

// sourceMapMaxEdits bounds the edit distance the alignment searches; a query
// the rewrites changed by more characters than this is not mapped.
const sourceMapMaxEdits = 256

// newSourceMap returns the map from norm (the text parsed) to orig (the text
// written).
func newSourceMap(orig, norm string) *sourceMap {
	s := &sourceMap{same: orig == norm}
	s.norm = []rune(norm)
	if !s.same {
		s.orig = []rune(orig)
	}
	return s
}

// text returns the written text of the parsed span [start, stop] (inclusive
// rune indexes into the parsed text, as ANTLR tokens report them), or "" when
// the span cannot be mapped.
func (s *sourceMap) text(start, stop int) string {
	if start < 0 || stop < start || stop >= len(s.norm) {
		return ""
	}
	if s.same {
		return string(s.norm[start : stop+1])
	}
	if !s.built {
		s.build()
	}
	if s.failed {
		return ""
	}
	from, to := s.startI[start], s.endI[stop+1]
	if from < 0 || to > len(s.orig) || from >= to {
		return ""
	}
	return string(s.orig[from:to])
}

// edit operations of an alignment script.
const (
	editMatch  = iota // a written character kept in the parsed text
	editInsert        // a parsed character the rewrites added
	editDelete        // a written character the rewrites removed
)

// build aligns norm against orig and fills startI and endI.
func (s *sourceMap) build() {
	s.built = true
	ops, ok := myersScript(s.orig, s.norm, sourceMapMaxEdits)
	if !ok {
		s.failed = true
		return
	}
	s.startI = make([]int, len(s.norm)+1)
	s.endI = make([]int, len(s.norm)+1)
	i, j := 0, 0
	for _, op := range ops {
		switch op {
		case editMatch:
			s.endI[j] = i
			i++
			j++
			s.startI[j] = i
		case editInsert:
			s.endI[j] = i
			j++
			s.startI[j] = i
		case editDelete:
			i++
		}
	}
	s.endI[len(s.norm)] = len(s.orig)
}

// myersScript returns a shortest edit script turning a into b — Myers, "An
// O(ND) Difference Algorithm and Its Variations", Algorithmica 1 (1986) — or
// false when it needs more than maxD insertions and deletions.
func myersScript(a, b []rune, maxD int) ([]uint8, bool) {
	n, m := len(a), len(b)
	limit := min(n+m, maxD)
	off := limit + 1
	v := make([]int, 2*limit+3)
	var trace [][]int
	final := -1
	for d := 0; d <= limit && final < 0; d++ {
		trace = append(trace, append([]int(nil), v...))
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[off+k-1] < v[off+k+1]) {
				x = v[off+k+1]
			} else {
				x = v[off+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[off+k] = x
			if x >= n && y >= m {
				final = d
				break
			}
		}
	}
	if final < 0 {
		return nil, false
	}
	ops := make([]uint8, 0, n+m)
	x, y := n, m
	for d := final; d > 0; d-- {
		pv := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && pv[off+k-1] < pv[off+k+1]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := pv[off+prevK]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			ops = append(ops, editMatch)
			x--
			y--
		}
		if x == prevX {
			ops = append(ops, editInsert)
			y--
		} else {
			ops = append(ops, editDelete)
			x--
		}
	}
	for x > 0 && y > 0 {
		ops = append(ops, editMatch)
		x--
		y--
	}
	for i, j := 0, len(ops)-1; i < j; i, j = i+1, j-1 {
		ops[i], ops[j] = ops[j], ops[i]
	}
	return ops, true
}
